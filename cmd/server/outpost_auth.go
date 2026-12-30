package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/linkshare"
)

// Signing in on an outpost (docs/outposts-design.md, section 4). The main server
// knows the passwords and never sends their hashes. When it says that one is right,
// the outpost keeps a hash of its own, and goes by that while the main server can't
// be reached.

var errInvalidCredentials = errors.New("invalid credentials")

// mainServer is what an outpost asks. *linkshare.Syncer satisfies it.
type mainServer interface {
	CheckPassword(ctx context.Context, user uuid.UUID, password string) (linkshare.SignIn, error)
	CheckPIN(ctx context.Context, user uuid.UUID, pin string) (linkshare.SignIn, error)
}

// bcryptMax is as much of a password as bcrypt takes.
const bcryptMax = 72

// outpostUsers is what signing in on an outpost stores. *gen.Queries satisfies it.
type outpostUsers interface {
	SetOutpostPassword(ctx context.Context, arg gen.SetOutpostPasswordParams) error
	SetOutpostPIN(ctx context.Context, arg gen.SetOutpostPINParams) error
}

// askMain checks a password on an outpost. errInvalidCredentials when it is wrong;
// v1.ErrOutpostOffline when it can't be checked, because it was never entered here
// while the main server could be reached; v1.ErrOutpostCode when the account has
// two-factor sign-in.
func (s *authService) askMain(ctx context.Context, user gen.User, password string) error {
	known := user.PasswordHash != nil && bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(password)) == nil
	res, err := s.main.CheckPassword(ctx, user.ID, password)
	switch {
	case (err != nil || res == linkshare.SignInLater) && known:
		// Right when it was last checked, and not changed since: a change drops
		// what is kept here. So wrong ones by somebody else lock nobody out.
		return nil
	case err != nil && user.PasswordHash == nil:
		return v1.ErrOutpostOffline
	case err != nil:
		return errInvalidCredentials
	case res == linkshare.SignInLater:
		return errInvalidCredentials
	case res == linkshare.SignInCode:
		return v1.ErrOutpostCode
	case res != linkshare.SignInOK:
		if known { // it was right once, and isn't any more
			_ = s.kept.SetOutpostPassword(context.WithoutCancel(ctx), gen.SetOutpostPasswordParams{ID: user.ID})
		}
		return errInvalidCredentials
	}
	if !known && len(password) <= bcryptMax {
		hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
		if err != nil {
			return fmt.Errorf("keep for signing in offline: %w", err)
		}
		h := string(hash)
		if err := s.kept.SetOutpostPassword(ctx, gen.SetOutpostPasswordParams{ID: user.ID, PasswordHash: &h}); err != nil {
			return fmt.Errorf("keep for signing in offline: %w", err)
		}
	}
	return nil
}

// askMainPIN is askMain for the PIN of a profile.
func (s *userService) askMainPIN(ctx context.Context, user gen.User, pin string) error {
	known := user.Pin != nil && bcrypt.CompareHashAndPassword([]byte(*user.Pin), []byte(pin)) == nil
	res, err := s.main.CheckPIN(ctx, user.ID, pin)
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
		h := string(hash)
		if err := s.kept.SetOutpostPIN(ctx, gen.SetOutpostPINParams{ID: user.ID, Pin: &h}); err != nil {
			return fmt.Errorf("keep a PIN for offline: %w", err)
		}
	}
	return nil
}

// outpostAccounts answers this server's outposts about their households. It
// implements linkshare.Accounts.
type outpostAccounts struct {
	auth *authService
}

func (a outpostAccounts) CheckPassword(ctx context.Context, id uuid.UUID, password string) (linkshare.SignIn, error) {
	user, err := a.auth.db.GetUser(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return linkshare.SignInNo, nil
	}
	if err != nil {
		return linkshare.SignInNo, err
	}
	got, err := a.auth.checkPassword(ctx, user.Username, password)
	switch {
	case errors.Is(err, v1.ErrLoginThrottled):
		return linkshare.SignInLater, nil
	case errors.Is(err, errInvalidCredentials):
		return linkshare.SignInNo, nil
	case err != nil:
		return linkshare.SignInNo, err
	case got.TotpEnabled:
		return linkshare.SignInCode, nil
	}
	return linkshare.SignInOK, nil
}

func (a outpostAccounts) CheckPIN(ctx context.Context, id uuid.UUID, pin string) (linkshare.SignIn, error) {
	user, err := a.auth.db.GetUser(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return linkshare.SignInNo, nil
	}
	if err != nil {
		return linkshare.SignInNo, err
	}
	attempt, err := a.auth.loginThrottle().Begin(ctx, "pin:"+strings.ToLower(id.String()))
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
