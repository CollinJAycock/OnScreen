package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
)

// Signing in on an outpost (docs/outposts-design.md, section 4). The main server
// knows the passwords and never sends their hashes. When it says that one is right,
// the outpost keeps a hash of its own, and goes by that while the main server can't
// be reached.

var errInvalidCredentials = errors.New("invalid credentials")

// mainServer is what an outpost asks. *linkshare.Syncer satisfies it.
type mainServer interface {
	CheckPassword(ctx context.Context, user uuid.UUID, password string) (linkshare.SignIn, string, error)
	CheckCode(ctx context.Context, user uuid.UUID, challenge, code string) (linkshare.SignIn, error)
	CheckPIN(ctx context.Context, user uuid.UUID, pin string) (linkshare.SignIn, error)
}

// bcryptMax is as much of a password as bcrypt takes.
const bcryptMax = 72

// outpostUsers is what signing in on an outpost stores. *gen.Queries satisfies it.
type outpostUsers interface {
	GetOutpostPerson(ctx context.Context, user uuid.UUID) (gen.OutpostPerson, error)
	KeepOutpostPassword(ctx context.Context, arg gen.KeepOutpostPasswordParams) error
	DropOutpostPassword(ctx context.Context, user uuid.UUID) error
	KeepOutpostPIN(ctx context.Context, arg gen.KeepOutpostPINParams) error
}

// knownWait is how long somebody waits for the main server when what they entered was
// right the last time. A connection that has just dropped looks like a slow one.
const knownWait = 3 * time.Second

func waitFor(ctx context.Context, known bool) (context.Context, context.CancelFunc) {
	if known {
		return context.WithTimeout(ctx, knownWait)
	}
	return context.WithCancel(ctx)
}

// askMain checks a password on an outpost. errInvalidCredentials when it is wrong;
// v1.ErrOutpostOffline when it can't be checked, because it was never entered here
// while the main server could be reached. With two-factor sign-in it returns the main
// server's challenge, and nothing is kept: such an account can't sign in offline.
func (s *authService) askMain(ctx context.Context, user gen.User, password string) (challenge string, _ error) {
	known := user.PasswordHash != nil && bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(password)) == nil
	// Read before asking: if the password is changed meanwhile, this one isn't kept.
	person, err := s.kept.GetOutpostPerson(ctx, user.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("login: %w", err)
	}
	mctx, cancel := waitFor(ctx, known)
	res, challenge, err := s.main.CheckPassword(mctx, user.ID, password)
	cancel()
	forget := func() {
		if known {
			_ = s.kept.DropOutpostPassword(context.WithoutCancel(ctx), user.ID)
		}
	}
	switch {
	case (err != nil || res == linkshare.SignInLater) && known:
		// Right when it was last checked, and not changed since: a change drops
		// what is kept here. So wrong ones by somebody else lock nobody out.
		return "", nil
	case err != nil && user.PasswordHash == nil:
		return "", v1.ErrOutpostOffline
	case err != nil, res == linkshare.SignInLater:
		return "", errInvalidCredentials
	case res == linkshare.SignInCode:
		forget() // from before two-factor sign-in was turned on
		return challenge, nil
	case res != linkshare.SignInOK:
		forget() // it was right once, and isn't any more
		return "", errInvalidCredentials
	}
	if !known && len(password) <= bcryptMax {
		hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
		if err != nil {
			return "", fmt.Errorf("keep for signing in offline: %w", err)
		}
		if err := s.kept.KeepOutpostPassword(ctx, gen.KeepOutpostPasswordParams{ID: user.ID, PasswordHash: string(hash), Tag: person.PasswordTag}); err != nil {
			return "", fmt.Errorf("keep for signing in offline: %w", err)
		}
	}
	return "", nil
}

// askMainCode is checkSecondFactor on an outpost: the main server made the challenge,
// and checks the code. In front of it stands whose it is (LoginLocal).
func (s *authService) askMainCode(ctx context.Context, token, code string) (gen.User, error) {
	who, challenge, _ := strings.Cut(token, ".")
	id, err := uuid.Parse(who)
	if err != nil || challenge == "" || code == "" {
		return gen.User{}, v1.ErrInvalidTOTPChallenge
	}
	user, err := s.db.GetUser(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.User{}, v1.ErrInvalidTOTPChallenge
	}
	if err != nil {
		return gen.User{}, fmt.Errorf("verify totp: get user: %w", err)
	}
	res, err := s.main.CheckCode(ctx, id, challenge, code)
	if err != nil {
		return gen.User{}, v1.ErrOutpostOffline
	}
	if res != linkshare.SignInOK {
		return gen.User{}, &v1.TOTPFailedError{UserID: user.ID, Username: user.Username, Locked: res == linkshare.SignInLater}
	}
	return user, nil
}

// askMainPIN is askMain for the PIN of a profile.
func (s *userService) askMainPIN(ctx context.Context, user gen.User, pin string) error {
	known := user.Pin != nil && bcrypt.CompareHashAndPassword([]byte(*user.Pin), []byte(pin)) == nil
	person, err := s.kept.GetOutpostPerson(ctx, user.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check a PIN: %w", err)
	}
	mctx, cancel := waitFor(ctx, known)
	res, err := s.main.CheckPIN(mctx, user.ID, pin)
	cancel()
	switch {
	case (err != nil || res == linkshare.SignInLater) && known:
		return nil
	case err != nil || res != linkshare.SignInOK:
		return v1.ErrInvalidCredentials
	}
	if !known {
		hash, err := bcrypt.GenerateFromPassword([]byte(pin), 12)
		if err != nil {
			return fmt.Errorf("keep a PIN for offline: %w", err)
		}
		if err := s.kept.KeepOutpostPIN(ctx, gen.KeepOutpostPINParams{ID: user.ID, Pin: string(hash), Tag: person.PinTag}); err != nil {
			return fmt.Errorf("keep a PIN for offline: %w", err)
		}
	}
	return nil
}

// outpostAccounts answers this server's outposts about their households. It
// implements linkshare.Accounts.
type outpostAccounts struct {
	auth  *authService
	audit *audit.Logger
}

// from has the limits on wrong ones count each outpost by itself, as they do each
// network, so that one can't use up another's tries.
func from(ctx context.Context, p link.Peer) context.Context {
	return v1.WithLoginSource(ctx, "outpost:"+p.ID.String())
}

func (a outpostAccounts) log(ctx context.Context, p link.Peer, action string, user gen.User, detail map[string]any) {
	if a.audit == nil {
		return
	}
	detail["outpost"], detail["outpost_id"] = p.DisplayName(), p.ID.String()
	a.audit.Log(ctx, &user.ID, action, user.Username, detail, "")
}

// person returns somebody's account, and false when it is gone.
func (a outpostAccounts) person(ctx context.Context, id uuid.UUID) (gen.User, bool, error) {
	user, err := a.auth.db.GetUser(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.User{}, false, nil
	}
	return user, err == nil, err
}

func (a outpostAccounts) CheckPassword(ctx context.Context, p link.Peer, id uuid.UUID, password string) (linkshare.SignIn, string, error) {
	user, ok, err := a.person(ctx, id)
	if !ok {
		return linkshare.SignInNo, "", err
	}
	got, _, err := a.auth.checkPassword(from(ctx, p), user.Username, password)
	switch {
	case errors.Is(err, v1.ErrLoginThrottled):
		a.log(ctx, p, audit.ActionLoginFailed, user, map[string]any{"reason": "throttled"})
		return linkshare.SignInLater, "", nil
	case errors.Is(err, errInvalidCredentials):
		a.log(ctx, p, audit.ActionLoginFailed, user, map[string]any{})
		return linkshare.SignInNo, "", nil
	case err != nil:
		return linkshare.SignInNo, "", err
	case got.TotpEnabled:
		challenge, err := a.auth.tokens.IssueTOTPChallengeToken(got.ID, got.SessionEpoch)
		return linkshare.SignInCode, challenge, err
	}
	a.log(ctx, p, audit.ActionLoginSuccess, user, map[string]any{})
	return linkshare.SignInOK, "", nil
}

func (a outpostAccounts) CheckCode(ctx context.Context, p link.Peer, id uuid.UUID, challenge, code string) (linkshare.SignIn, error) {
	// Whose it is comes first: an outpost may ask for its own people only.
	if claims, err := a.auth.tokens.ValidateAccessToken(challenge); err != nil || claims.UserID != id {
		return linkshare.SignInNo, nil
	}
	user, err := a.auth.checkSecondFactor(ctx, challenge, code)
	var failed *v1.TOTPFailedError
	switch {
	case errors.As(err, &failed):
		a.log(ctx, p, audit.ActionTOTPFailed, gen.User{ID: failed.UserID, Username: failed.Username}, map[string]any{"locked": failed.Locked})
		if failed.Locked {
			return linkshare.SignInLater, nil
		}
		return linkshare.SignInNo, nil
	case errors.Is(err, v1.ErrInvalidTOTPChallenge):
		return linkshare.SignInNo, nil
	case err != nil:
		return linkshare.SignInNo, err
	}
	a.log(ctx, p, audit.ActionLoginSuccess, user, map[string]any{"two_factor": true})
	return linkshare.SignInOK, nil
}

func (a outpostAccounts) CheckPIN(ctx context.Context, p link.Peer, id uuid.UUID, pin string) (linkshare.SignIn, error) {
	user, ok, err := a.person(ctx, id)
	if !ok {
		return linkshare.SignInNo, err
	}
	attempt, err := a.auth.loginThrottle().Begin(from(ctx, p), "pin:"+strings.ToLower(id.String()))
	if errors.Is(err, v1.ErrLoginThrottled) {
		return linkshare.SignInLater, nil
	}
	if err != nil {
		return linkshare.SignInNo, err
	}
	// As for switching to a profile here: a PIN is never enough for an admin or an
	// account with a second factor.
	if user.Pin == nil || user.IsAdmin || user.TotpEnabled || bcrypt.CompareHashAndPassword([]byte(*user.Pin), []byte(pin)) != nil {
		attempt.Failed(ctx)
		return linkshare.SignInNo, nil
	}
	attempt.Succeeded(ctx)
	return linkshare.SignInOK, nil
}
