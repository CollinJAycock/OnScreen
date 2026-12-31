package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/secretseal"
	"github.com/onscreen/onscreen/internal/valkey"
)

// authQuerier is the DB subset needed by authService.
type authQuerier interface {
	CountUsers(ctx context.Context) (int64, error)
	GetUser(ctx context.Context, id uuid.UUID) (gen.User, error)
	GetUserByUsername(ctx context.Context, username string) (gen.User, error)
	CreateUser(ctx context.Context, arg gen.CreateUserParams) (gen.User, error)
	CreateFirstAdmin(ctx context.Context, arg gen.CreateFirstAdminParams) (gen.User, error)
	// GrantAutoLibrariesToUser inserts library_access rows for every
	// library flagged auto_grant_new_users. Called from CreateUser so
	// fresh accounts on all-private installs default into the
	// admin-chosen library set instead of seeing nothing.
	GrantAutoLibrariesToUser(ctx context.Context, userID uuid.UUID) error
	CreateSession(ctx context.Context, arg gen.CreateSessionParams) (gen.Session, error)
	// CreatePairedSession is CreateSession for a device a pair claim signed
	// in: it records the claiming session's chain, and makes no row when that
	// session is gone.
	CreatePairedSession(ctx context.Context, arg gen.CreatePairedSessionParams) (gen.Session, error)
	GetSessionByTokenHash(ctx context.Context, tokenHash string) (gen.Session, error)
	// Matches the current OR the immediately-previous hash, so a superseded
	// refresh token resolves to its session instead of looking like garbage.
	// That is what makes reuse detection reachable — see Refresh.
	GetSessionByAnyTokenHash(ctx context.Context, tokenHash string) (gen.GetSessionByAnyTokenHashRow, error)
	RotateSession(ctx context.Context, arg gen.RotateSessionParams) (gen.Session, error)
	// RotateSessionConditional is the compare-and-swap rotation used by
	// refresh-token reuse detection. Returns the rows affected (1 = ok,
	// 0 = the token was already rotated by someone else, i.e. theft).
	RotateSessionConditional(ctx context.Context, arg gen.RotateSessionConditionalParams) (int64, error)
	DeleteSession(ctx context.Context, id uuid.UUID) error
	DeleteSessionsForUser(ctx context.Context, userID uuid.UUID) error
	TouchSession(ctx context.Context, id uuid.UUID) error
	// UpdateSessionClient re-labels a session with where its latest refresh
	// came from (trusted IP, device label) — once per refresh, never per
	// request. See recordSessionClient.
	UpdateSessionClient(ctx context.Context, arg gen.UpdateSessionClientParams) error
	// BumpSessionEpoch increments the user's session_epoch so any
	// outstanding access / stream tokens get rejected by the auth
	// middleware. The refresh-theft burn calls it; Logout only for a
	// pre-sid token. Admin demote and user delete do too.
	BumpSessionEpoch(ctx context.Context, id uuid.UUID) error
	// DeleteAPIKeysForSession revokes the personal API keys one sign-in
	// minted: the API-key leg of the refresh-reuse theft response (see
	// revokeSessionAPIKeys).
	DeleteAPIKeysForSession(ctx context.Context, arg gen.DeleteAPIKeysForSessionParams) (int64, error)
	// TOTP / 2FA.
	SetUserTOTPSecret(ctx context.Context, arg gen.SetUserTOTPSecretParams) error
	ActivateUserTOTP(ctx context.Context, id uuid.UUID) error
	DisableUserTOTP(ctx context.Context, id uuid.UUID) error
	InsertTOTPRecoveryCode(ctx context.Context, arg gen.InsertTOTPRecoveryCodeParams) error
	DeleteTOTPRecoveryCodes(ctx context.Context, userID uuid.UUID) error
	ConsumeTOTPRecoveryCode(ctx context.Context, arg gen.ConsumeTOTPRecoveryCodeParams) (int64, error)
	CountUnusedTOTPRecoveryCodes(ctx context.Context, userID uuid.UUID) (int64, error)
	// AdminResetUserTOTP is an admin's two-factor reset: secret, recovery
	// codes, sign-ins and epoch in one statement.
	AdminResetUserTOTP(ctx context.Context, id uuid.UUID) (gen.AdminResetUserTOTPRow, error)
}

type authService struct {
	// main is set on an outpost: its main server knows the passwords. kept
	// stores what is needed to sign in without it.
	main   mainServer
	kept   outpostUsers
	box    *clockKeeper // on an outpost
	db     authQuerier
	tokens *auth.TokenMaker
	enc    *auth.Encryptor // at-rest encryption for the TOTP secret
	logger *slog.Logger
	// rateLimiter enforces per-username login throttling on top of
	// the per-IP /auth/login rate limit. Per-IP alone doesn't stop
	// a botnet (or CGNAT pool) credential-stuffing one account from
	// many addresses; per-username caps total failures regardless
	// of source. Optional — nil disables the per-username check
	// (used by tests that don't wire Valkey).
	rateLimiter *valkey.RateLimiter
	// usernamePepper keys the HMAC used to derive the Valkey rate-limit
	// key and any log fields that would otherwise carry the raw
	// attempted username. See auth.HashUsernameForLog. Optional — when
	// nil, the rate-limit key falls back to the lowercased username
	// (still functional, just not opaque).
	usernamePepper []byte
	// totpReplay is the shared record of spent TOTP time steps (Valkey in
	// production) that makes a code single-use across instances. Optional:
	// nil — or a Valkey error at check time — falls back to totpReplayLocal,
	// which protects this process only. Never skipped outright.
	totpReplay      auth.TOTPReplayGuard
	totpReplayLocal auth.MemoryTOTPReplayGuard
	// totpChallenges records redeemed TOTP login challenges (by jti) so one
	// challenge mints at most one session. Same shape as totpReplay: shared
	// Valkey guard when wired, totpChallengesLocal as the per-instance
	// fallback (see redeemTOTPChallenge).
	totpChallenges      auth.TOTPChallengeGuard
	totpChallengesLocal auth.MemoryTOTPChallengeGuard
	// segTokens revokes every outstanding HLS segment token for a user.
	// Used on the refresh-reuse (theft) path, which burns the whole session
	// family. Optional — nil leaves segment tokens to their idle TTL.
	segTokens segmentTokenRevoker
	// now is the clock for TOTP step matching and the refresh-reuse idle time;
	// nil = time.Now (tests pin it).
	now func() time.Time
	// reqDefaults seeds a new account's media-request auto-approval toggles
	// from Settings ▸ Requests. Optional — nil creates accounts with both off.
	reqDefaults v1.RequestDefaultsReader
	// loginSleep replaces the login throttle's per-account delay (tests);
	// nil = a real, context-aware wait.
	loginSleep func(context.Context, time.Duration)
}

// segmentTokenRevoker is satisfied by *transcode.SegmentTokenManager.
type segmentTokenRevoker interface {
	RevokeAllForUser(ctx context.Context, userID uuid.UUID) error
}

// MaxTOTPFailuresPerUser / totpFailureWindow cap second-factor (TOTP /
// recovery-code) guesses per user. The per-IP AuthLimit alone is defeated by a
// botnet/CGNAT pool, and a correct password re-mints a fresh challenge token
// without touching the per-username login counter — so without a per-USER cap
// on the verify step an attacker holding the password could grind the 10^6 code
// space. Keyed by user ID so re-minting challenges can't reset it.
//
// In-session step-up — DisableTOTP (code) and VerifyReauth (password and code;
// it gates the SECRET_KEY/DB-URL reveal and backup restore) — has its OWN
// per-user budget of the same size, shared by both endpoints so an attacker
// can't get a fresh 10 guesses per endpoint. It is deliberately separate from
// the login verify budget: step-up is reachable from any live session with no
// password, so sharing one counter let a stolen session burn it and lock the
// real user out of signing in (and so out of revoking that very session).
const (
	MaxTOTPFailuresPerUser = 10
	totpFailureWindow      = 15 * time.Minute
)

// MaxTOTPFailuresPerDay / totpDailyWindow are the long-horizon cap on
// second-factor codes, one budget per account for sign-in (VerifyTOTPLogin)
// and step-up (VerifyReauth) together. The 15-minute caps alone re-armed
// forever: someone with the password could spend ~960 guesses a day against 3
// live codes (~65% odds within a year) on each path with nothing but a WARN
// line to show for it. Past this cap a TOTP code is refused until a day
// passes without a miss; a recovery code (~49 bits, not guessable) is still
// accepted, and an admin can reset 2FA. Only someone who already has the
// password can trip it: step-up counts a code only after the password
// matched, so a session alone can't spend it. Wrong recovery codes count too.
// DisableTOTP (code only, no password) stays on the 15-minute step-up cap.
const (
	MaxTOTPFailuresPerDay = 30
	totpDailyWindow       = 24 * time.Hour
	// totpCodeDigits: anything longer, once normalised, is a recovery code.
	totpCodeDigits = 6
)

// isAuthenticatorCode reports whether code has the form of a code from an
// authenticator app: six digits, once normalised.
func isAuthenticatorCode(code string) bool {
	norm := auth.NormalizeRecoveryCode(code)
	return len(norm) == totpCodeDigits && strings.Trim(norm, "0123456789") == ""
}

// loginTOTPFailureKey is the per-user counter for the pre-session second-factor
// step of login (TOTP or recovery code). The key name predates this split, so
// counters already in Valkey carry over.
func loginTOTPFailureKey(userID uuid.UUID) string {
	return "ratelimit:totp_verify:" + userID.String()
}

// totpDailyKey is the per-user long-horizon counter (MaxTOTPFailuresPerDay)
// that sign-in and step-up share.
func totpDailyKey(userID uuid.UUID) string {
	return "ratelimit:totp_verify_day:" + userID.String()
}

// stepUpFailureKey is the per-user counter for in-session re-proofs: TOTP
// disable and step-up reauth. Kept apart from loginTOTPFailureKey — see the
// MaxTOTPFailuresPerUser note.
func stepUpFailureKey(userID uuid.UUID) string {
	return "ratelimit:stepup:" + userID.String()
}

// errStepUpLocked is returned by VerifyReauth once the per-user cap is hit.
// Callers already collapse every reauth failure into one REAUTH_FAILED
// response, so it is not distinguishable from a wrong password on the wire.
var errStepUpLocked = errors.New("too many failed verification attempts; try again in 15 minutes")

// errTOTPDailyLocked is returned by VerifyReauth when the account's daily
// second-factor budget (MaxTOTPFailuresPerDay, shared with sign-in) is spent
// and the code given is an authenticator code. Callers collapse it into
// REAUTH_FAILED like every other step-up failure.
var errTOTPDailyLocked = errors.New("too many wrong 2FA codes today; use a recovery code")

// reserveStepUp atomically takes one slot under the per-user cap held at key
// (see valkey.RateLimiter.CheckFailures). errStepUpLocked means locked out; any
// other error means that no slot could be taken, because the request has ended.
// Then nothing may be checked, but it's no lockout, which an admin would read in
// the audit log as somebody guessing.
func (s *authService) reserveStepUp(ctx context.Context, key string, userID uuid.UUID) error {
	if s.rateLimiter == nil {
		return nil
	}
	allowed, err := s.rateLimiter.CheckFailures(ctx, key, MaxTOTPFailuresPerUser)
	if err != nil {
		return err
	}
	if !allowed {
		s.logger.WarnContext(ctx, "per-user step-up / TOTP throttle hit", "user_id", userID)
		return errStepUpLocked
	}
	return nil
}

func (s *authService) recordStepUpFailure(ctx context.Context, key string) {
	if s.rateLimiter != nil {
		s.rateLimiter.IncrFailure(ctx, key, totpFailureWindow)
	}
}

func (s *authService) resetStepUpFailures(ctx context.Context, key string) {
	if s.rateLimiter != nil {
		s.rateLimiter.ResetFailures(ctx, key)
	}
}

// reserveTOTPDaily takes a slot under the account's daily second-factor
// budget (MaxTOTPFailuresPerDay, totpDailyKey). errTOTPDailyLocked = the day's
// misses are spent and code is an authenticator code: refuse it unchecked. A
// recovery code still goes through, so the owner keeps a way in. Any other
// error: the request has ended before it had a slot, and without one no
// authenticator code may be checked. Callers check the password first, and pair
// it with recordTOTPDailyFailure on a miss and resetStepUpFailures(totpDailyKey)
// on a success.
func (s *authService) reserveTOTPDaily(ctx context.Context, userID uuid.UUID, code string) error {
	if s.rateLimiter == nil {
		return nil
	}
	allowed, err := s.rateLimiter.CheckFailures(ctx, totpDailyKey(userID), MaxTOTPFailuresPerDay)
	switch {
	case allowed || len(auth.NormalizeRecoveryCode(code)) > totpCodeDigits:
		return nil
	case err != nil:
		return err
	default:
		return errTOTPDailyLocked
	}
}

// recordTOTPDailyFailure counts one wrong code against the daily budget.
func (s *authService) recordTOTPDailyFailure(ctx context.Context, userID uuid.UUID) {
	if s.rateLimiter != nil {
		s.rateLimiter.IncrFailure(ctx, totpDailyKey(userID), totpDailyWindow)
	}
}

// validateTOTPOnce reports whether code is a live TOTP code for secret AND its
// time step has not been spent by this user before; a success spends it. So an
// observed code (shoulder-surf, shared screen, phishing relay) can't be
// replayed inside its ~90 s validity window, and two concurrent submissions of
// one code can't both pass — the guard's check-and-record is atomic.
//
// The shared Valkey guard is authoritative across instances. If it is not
// wired or errors, the in-process guard still refuses replays on this
// instance rather than skipping the check. Every success is recorded locally
// too, so a later Valkey outage doesn't forget steps spent before it.
func (s *authService) validateTOTPOnce(ctx context.Context, userID uuid.UUID, code, secret string) bool {
	step, ok := auth.MatchTOTPStep(code, secret, s.clock())
	if !ok {
		return false
	}
	return s.spendTOTPStep(ctx, userID, step)
}

// spendTOTPStep consumes a matched time step for userID; false = already spent.
func (s *authService) spendTOTPStep(ctx context.Context, userID uuid.UUID, step int64) bool {
	localFresh, _ := s.totpReplayLocal.ConsumeTOTPStep(ctx, userID, step)
	if s.totpReplay != nil {
		fresh, err := s.totpReplay.ConsumeTOTPStep(ctx, userID, step)
		if err == nil {
			return fresh && localFresh
		}
		s.logger.WarnContext(ctx, "totp replay guard unavailable; using per-instance guard",
			"user_id", userID, "err", err)
	}
	return localFresh
}

// challengeBurnSlack keeps a redeemed-challenge record a little past the
// token's own expiry, so an instance whose clock runs behind the burning one
// still finds the record for as long as it would accept the token.
const challengeBurnSlack = time.Minute

// redeemTOTPChallenge burns a login challenge's jti; false = already redeemed.
// Same posture as spendTOTPStep: the shared guard is authoritative across
// instances, and a Valkey outage falls back to the in-process record rather
// than skipping the check. Every burn the shared guard grants is recorded
// locally too, so an outage later doesn't forget it. The shared guard goes
// first and a loss there returns before touching the local record — that
// ordering guarantees exactly one of several concurrent verifies wins, where
// checking both in either order could let each refuse the other.
func (s *authService) redeemTOTPChallenge(ctx context.Context, jti string, expiresAt time.Time) bool {
	ttl := time.Until(expiresAt) + challengeBurnSlack
	if s.totpChallenges != nil {
		fresh, err := s.totpChallenges.RedeemTOTPChallenge(ctx, jti, ttl)
		if err == nil && !fresh {
			return false
		}
		if err != nil {
			s.logger.WarnContext(ctx, "totp challenge guard unavailable; using per-instance guard", "err", err)
		}
	}
	localFresh, _ := s.totpChallengesLocal.RedeemTOTPChallenge(ctx, jti, ttl)
	return localFresh
}

func (s *authService) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *authService) UserCount(ctx context.Context) (int64, error) {
	return s.db.CountUsers(ctx)
}

// CreateFirstAdmin atomically creates the first user as admin only if
// the users table is empty. Returns v1.ErrNotFirstUser when another
// goroutine (or operator) has already completed setup — the loser of
// the race gets a clean error instead of a spurious unique-constraint
// conflict or a silent "second admin created" incident.
func (s *authService) CreateFirstAdmin(ctx context.Context, username, email, password string) (*v1.UserInfo, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	// The PL/pgSQL function NULLIFs an empty email so the partial unique
	// index on email-when-not-null doesn't collide across blank-email
	// users — Go side stays straightforward. It doesn't take the new-account
	// request defaults: nobody can have set them before the first account
	// exists, and an admin's requests are auto-approved regardless.
	user, err := s.db.CreateFirstAdmin(ctx, gen.CreateFirstAdminParams{
		Username:     username,
		Email:        email,
		PasswordHash: string(hash),
	})
	if err != nil {
		// pgx returns ErrNoRows when the WHERE NOT EXISTS clause filters
		// out the insert — that's our "setup already done" signal.
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, v1.ErrNotFirstUser
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, v1.ErrUserExists
		}
		return nil, fmt.Errorf("create first admin: %w", err)
	}
	return &v1.UserInfo{ID: user.ID, Username: user.Username, IsAdmin: user.IsAdmin}, nil
}

func (s *authService) CreateUser(ctx context.Context, username, email, password string, isAdmin bool) (*v1.UserInfo, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return nil, fmt.Errorf("hash password: %w", err)
	}
	hashStr := string(hash)
	var emailPtr *string
	if email != "" {
		emailPtr = &email
	}
	// The new-account request defaults apply to every full account made here,
	// admin or not (an admin's own requests are auto-approved regardless, but
	// the stored toggles matter again if they are later demoted).
	autoMovies, autoTV := v1.NewAccountRequestDefaults(ctx, s.reqDefaults)
	user, err := s.db.CreateUser(ctx, gen.CreateUserParams{
		Username:          username,
		Email:             emailPtr,
		PasswordHash:      &hashStr,
		IsAdmin:           isAdmin,
		AutoApproveMovies: autoMovies,
		AutoApproveTv:     autoTV,
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, v1.ErrUserExists
		}
		return nil, fmt.Errorf("create user: %w", err)
	}
	// Auto-grant: gives the new account access to every library the
	// admin flagged for default access. Logged-but-not-fatal — a missing
	// grant degrades UX (empty home page) but doesn't break account
	// creation, and admins can backfill manually via /settings/users.
	if !isAdmin {
		if err := s.db.GrantAutoLibrariesToUser(ctx, user.ID); err != nil {
			s.logger.WarnContext(ctx, "auto-grant libraries", "user_id", user.ID, "err", err)
		}
	}
	return &v1.UserInfo{ID: user.ID, Username: user.Username, IsAdmin: user.IsAdmin}, nil
}

// dummyBcryptHash is used to make user-not-found and user-without-password
// paths take roughly the same time as the real bcrypt compare. Cost-12
// matches the cost we use for stored hashes (see cmd/server/auth_service.go
// CreateUser / SetPassword), so the dummy compare runs in the same ~100-300
// ms window as a real password check. Without this, a login attempt on a
// non-existent username returns immediately while a real account spends
// ~150 ms in bcrypt — trivially measurable, lets an attacker enumerate
// valid usernames before brute-forcing.
//
// Generated once with: bcrypt.GenerateFromPassword([]byte("not_a_real_password"), 12).
// Value is constant so we don't burn 150 ms at process start.
var dummyBcryptHash = []byte("$2a$12$L6uF.4eJ4MCJ.5J3rYY.X.D6CzQ/uCqgQRdWJq3.2Ey0Wc5DQ4XwS")

// loginThrottle is the brute-force guard for local password sign-in: a hard
// cap per (username, source network) and a higher per-username cap with a
// growing delay (see v1.LoginThrottle). nil rateLimiter = no throttle.
func (s *authService) loginThrottle() *v1.LoginThrottle {
	var counter v1.LoginFailureCounter
	if s.rateLimiter != nil {
		counter = s.rateLimiter
	}
	return v1.NewLoginThrottle(counter, "ratelimit:auth_user", s.logger).WithSleep(s.loginSleep)
}

func (s *authService) LoginLocal(ctx context.Context, username, password string) (*v1.TokenPair, error) {
	user, onMain, err := s.checkPassword(ctx, username, password)
	if err != nil {
		return nil, err
	}
	if onMain != "" { // an outpost, and its main server wants the code
		return &v1.TokenPair{
			TOTPRequired:        true,
			LoginChallengeToken: user.ID.String() + "." + onMain,
			UserID:              user.ID,
			Username:            user.Username,
		}, nil
	}
	// Second-factor gate: a TOTP-enabled local account doesn't get a
	// session from the password alone. Mint a short-lived challenge token
	// and tell the client to collect a code; /auth/totp/verify completes
	// the login. (Federated accounts never have totp_enabled set.)
	if user.TotpEnabled {
		challenge, err := s.tokens.IssueTOTPChallengeToken(user.ID, user.SessionEpoch)
		if err != nil {
			return nil, fmt.Errorf("issue totp challenge: %w", err)
		}
		return &v1.TokenPair{
			TOTPRequired:        true,
			LoginChallengeToken: challenge,
			UserID:              user.ID,
			Username:            user.Username,
		}, nil
	}
	return s.issueTokenPair(ctx, user)
}

// checkPassword returns the account that username and password belong to. Wrong
// ones count towards the limits, whoever asks: LoginLocal, or an outpost for one
// of its household (outpostAccounts). On an outpost there may be a challenge of the
// main server's as well: the account has two-factor sign-in.
func (s *authService) checkPassword(ctx context.Context, username, password string) (_ gen.User, challenge string, _ error) {
	// Brute-force throttle on top of the per-IP route limit, which a botnet
	// or CGNAT pool defeats. Failure-only: CheckFailures atomically compares
	// AND reserves a slot (so a concurrent burst can't all pass before any
	// failure is recorded), Failed commits it, Succeeded clears it — so
	// successes never count toward a lockout.
	//
	// The hard cap used to be per username alone, which let any anonymous
	// client keep a known account locked out; it is now per (username,
	// source /24 or /48), with a higher all-sources cap behind it that the
	// networks the account signed in from in the last 30 days are exempt
	// from.
	//
	// Keyed by the username the caller is *trying*, not by whether it
	// exists: an enumerator gets the same response either way. The key is
	// the peppered hash, so neither Valkey nor the logs carry raw names.
	uHash := ""
	if s.usernamePepper != nil {
		uHash = auth.HashUsernameForLog(s.usernamePepper, username)
	} else {
		// No pepper configured (test path): fall back to lowercased username.
		uHash = strings.ToLower(strings.TrimSpace(username))
	}
	var attempt *v1.LoginAttempt
	if username != "" {
		a, err := s.loginThrottle().Begin(ctx, uHash)
		if err != nil {
			return gen.User{}, "", err
		}
		attempt = a
	}
	recordFailure := func() { attempt.Failed(ctx) }

	user, err := s.db.GetUserByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Run a dummy bcrypt compare so timing matches the success
			// path. Otherwise login latency reveals whether the username
			// exists, enabling enumeration ahead of credential stuffing.
			_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(password))
			recordFailure()
			return gen.User{}, "", errInvalidCredentials
		}
		return gen.User{}, "", fmt.Errorf("login: %w", err)
	}
	if s.main != nil {
		challenge, err := s.askMain(ctx, user, password)
		if err != nil {
			if errors.Is(err, errInvalidCredentials) {
				recordFailure()
			}
			return gen.User{}, "", err
		}
		attempt.Succeeded(ctx)
		return user, challenge, nil
	}
	if user.PasswordHash == nil {
		// Federated user (OIDC/SAML/LDAP) trying to log in via password —
		// same dummy compare so this path can't be distinguished from
		// "user does not exist" or "wrong password" by timing.
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(password))
		recordFailure()
		return gen.User{}, "", errInvalidCredentials
	}
	if err := bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(password)); err != nil {
		recordFailure()
		return gen.User{}, "", errInvalidCredentials
	}
	// Success: clear the failure counters so a user who eventually got
	// their password right starts fresh next time.
	attempt.Succeeded(ctx)
	return user, "", nil
}

func (s *authService) Refresh(ctx context.Context, refreshToken string) (*v1.TokenPair, error) {
	if s.box != nil {
		if err := s.box.Settle(ctx); err != nil {
			return nil, fmt.Errorf("refresh: %w", err)
		}
	}
	hash := auth.HashToken(refreshToken)
	// Resolve by the current hash OR the immediately-previous one. Rotation
	// rewrites token_hash in place, so a SUPERSEDED token used to match no row
	// and exit here as a plain "not found" — which is exactly what the real
	// theft case looks like: the attacker refreshes first, and the victim's
	// client presents the retired token minutes later. That path returned a
	// bare 401 and left the attacker's chain untouched, so the compromise was
	// both permanent and invisible. Matching the previous hash is what makes
	// the theft branch below reachable outside a sub-millisecond race.
	//
	// Only "no row" (the query filters expired sessions, so: unknown or
	// expired) is a verdict on the token — v1.ErrRefreshInvalid, which the
	// handler answers with 401 and native clients take as "signed out". Any
	// other error means the database could not answer and is returned as-is
	// (503): mapping an outage to "not found" signed out every client that
	// refreshed through it.
	found, err := s.db.GetSessionByAnyTokenHash(ctx, hash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, v1.ErrRefreshInvalid
		}
		return nil, fmt.Errorf("refresh: look up session: %w", err)
	}
	if !found.IsCurrent {
		// A retired token was presented. Moments after its rotation that is
		// almost always one of the owner's own clients (see refreshReuseGrace):
		// refuse it without burning anything.
		if tolerated := s.toleratedRefreshReuse(ctx, found, v1.RefreshReuseSuperseded); tolerated != nil {
			return nil, tolerated
		}
		// Otherwise the legitimate client should long since hold the newest
		// token, so this is reuse: burn the family exactly as the CAS-miss
		// branch below does.
		s.logger.WarnContext(ctx, "refresh token reuse detected (superseded hash presented); invalidating session family",
			"user_id", found.UserID, "session_id", found.ID)
		derr := s.db.DeleteSessionsForUser(ctx, found.UserID)
		if derr != nil {
			s.logger.ErrorContext(ctx, "refresh reuse: failed to delete session family; thief may retain refresh access",
				"user_id", found.UserID, "err", derr)
		}
		berr := s.db.BumpSessionEpoch(ctx, found.UserID)
		if berr != nil {
			s.logger.ErrorContext(ctx, "refresh reuse: failed to bump session epoch; outstanding access tokens not invalidated",
				"user_id", found.UserID, "err", berr)
		}
		s.revokeSegmentTokens(ctx, found.UserID)
		reuse := s.refreshReuseError(found, v1.RefreshReuseSuperseded, derr == nil, berr == nil)
		reuse.APIKeysRevoked, reuse.APIKeysRevokeOK = s.revokeSessionAPIKeys(ctx, found.UserID, found.ID)
		return nil, reuse
	}
	session := found
	user, err := s.db.GetUser(ctx, session.UserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// Sessions cascade-delete with their user, so this is a user
			// deletion racing the refresh: the token is dead.
			return nil, fmt.Errorf("refresh: user gone: %w", v1.ErrRefreshInvalid)
		}
		return nil, fmt.Errorf("refresh: get user: %w", err)
	}

	// Mint everything the response needs BEFORE the rotation commits (as
	// issueTokenPair does before CreateSession). A failure after the commit
	// would answer 503 while the presented token was already retired, and the
	// client's retry with it would then trip reuse detection and sign the user
	// out everywhere. After the rotation below, nothing can fail.
	refreshClaims := auth.Claims{
		UserID:       user.ID,
		Username:     user.Username,
		IsAdmin:      user.IsAdmin,
		SessionEpoch: user.SessionEpoch,
		// Rotation keeps the session's ID, so the new tokens name the same
		// sign-in the old ones did — revoking it still reaches them.
		SessionID: session.ID,
	}
	if user.MaxContentRating != nil {
		refreshClaims.MaxContentRating = *user.MaxContentRating
	}
	refreshClaims.BlockedLabels, refreshClaims.AllowedLabels = user.BlockedLabels, user.AllowedLabels
	accessToken, err := s.tokens.IssueAccessToken(refreshClaims)
	if err != nil {
		return nil, fmt.Errorf("refresh: issue access token: %w", err)
	}
	assetToken, err := s.tokens.IssueAssetToken(refreshClaims)
	if err != nil {
		return nil, fmt.Errorf("refresh: issue asset token: %w", err)
	}
	raw, newHash, err := auth.IssueRefreshToken()
	if err != nil {
		return nil, fmt.Errorf("refresh: issue token: %w", err)
	}
	expiry := time.Now().Add(auth.RefreshTokenTTL)
	pair := &v1.TokenPair{
		AccessToken:  accessToken,
		RefreshToken: raw,
		AssetToken:   assetToken,
		ExpiresAt:    expiry,
		UserID:       user.ID,
		Username:     user.Username,
		IsAdmin:      user.IsAdmin,
	}

	// Compare-and-swap rotation: rotate ONLY if the row's current
	// token_hash still matches the one the caller presented. Refresh
	// tokens are one-shot; if the same token has already been rotated
	// (i.e. somebody else used it before us), the row count is 0 and
	// we treat this as theft.
	//
	// Reuse-detection response: invalidate the entire session family for
	// the user (DeleteSessionsForUser + BumpSessionEpoch). The legitimate
	// owner gets logged out on every device; better than a silent leak
	// where attacker + victim share refresh access. Both reuse branches
	// return a *v1.RefreshReuseError, which AuthHandler.Refresh records as
	// auth.sessions_revoked so ops can see why every device suddenly logged
	// out — except inside refreshReuseGrace, where they refuse the token
	// without the wipe.
	rows, err := s.db.RotateSessionConditional(ctx, gen.RotateSessionConditionalParams{
		ID:        session.ID,
		TokenHash: newHash,
		ExpiresAt: pgtype.Timestamptz{Time: expiry, Valid: true},
		// gen.RotateSessionConditionalParams's 4th param is the previous
		// token_hash to compare against. sqlc names it after the column;
		// we send the hash we just looked up by.
		TokenHash_2: hash,
	})
	if err != nil {
		// The UPDATE may have committed before the error reached us (a
		// connection lost after the commit). Answering 503 then would have
		// the client retry with a token that is already retired, which reads
		// as reuse and signs the user out everywhere. So look the session up
		// by the new hash: if the rotation landed, the pair minted above is
		// valid and goes back as usual. Otherwise it is not a verdict on the
		// token (503, the client retries). A response lost after this point
		// is still the same as any response lost in transit.
		landed, lerr := s.db.GetSessionByAnyTokenHash(ctx, newHash)
		if lerr == nil && landed.IsCurrent && landed.ID == session.ID {
			s.logger.WarnContext(ctx, "refresh: rotation reported an error but committed; returning the new pair",
				"session_id", session.ID, "err", err)
			return pair, nil
		}
		return nil, fmt.Errorf("refresh: rotate session: %w", err)
	}
	if rows == 0 {
		// The token we just verified stopped being current between our lookup
		// and our rotate. Usually another request rotated it — and it did so
		// during this one, i.e. inside the grace window, so that is tolerated
		// like a superseded token presented moments after its rotation: two
		// of the owner's own requests racing. Look the token up again to tell
		// that from the row having gone (deleted by a sign-out or another
		// request's wipe) or having moved on twice; those, and a lookup that
		// fails, keep the wipe below. The row read here carries the competing
		// rotation's last_seen, so the window check is the same one.
		if raced, rerr := s.db.GetSessionByAnyTokenHash(ctx, hash); rerr == nil && !raced.IsCurrent && raced.ID == session.ID {
			if tolerated := s.toleratedRefreshReuse(ctx, raced, v1.RefreshReuseRotationRace); tolerated != nil {
				return nil, tolerated
			}
		}
		// Theft path: burn the whole session family so the thief and the
		// legitimate owner BOTH get logged out — neither side can keep
		// refreshing from this point.
		s.logger.WarnContext(ctx, "refresh token reuse detected; invalidating session family",
			"user_id", session.UserID, "session_id", session.ID)
		// These two steps ARE the theft response: DeleteSessionsForUser kills
		// every refresh session, BumpSessionEpoch invalidates already-issued
		// access tokens. If either fails the family is NOT fully revoked and a
		// thief may retain access — that's a security incident, not a swallow-
		// and-move-on, so log each at ERROR so monitoring can page ops, and
		// report each outcome in the returned error so the audit entry says
		// whether the revocation actually landed. The reused token is rejected
		// regardless via the error return below.
		derr := s.db.DeleteSessionsForUser(ctx, session.UserID)
		if derr != nil {
			s.logger.ErrorContext(ctx, "refresh reuse: failed to delete session family; thief may retain refresh access",
				"user_id", session.UserID, "err", derr)
		}
		berr := s.db.BumpSessionEpoch(ctx, session.UserID)
		if berr != nil {
			s.logger.ErrorContext(ctx, "refresh reuse: failed to bump session epoch; outstanding access tokens not invalidated",
				"user_id", session.UserID, "err", berr)
		}
		s.revokeSegmentTokens(ctx, session.UserID)
		reuse := s.refreshReuseError(session, v1.RefreshReuseRotationRace, derr == nil, berr == nil)
		reuse.APIKeysRevoked, reuse.APIKeysRevokeOK = s.revokeSessionAPIKeys(ctx, session.UserID, session.ID)
		return nil, reuse
	}

	s.recordSessionClient(ctx, session.ID)
	return pair, nil
}

// recordSessionClient stamps the session with the refreshing request's trusted
// IP and device label, so the signed-in devices list shows where each sign-in
// was last used. It piggybacks on refresh (about hourly per active device)
// rather than touching the row on every API request. Best-effort and AFTER
// the rotation committed: a failure here must never turn a good refresh into
// an error the client would retry with its now-retired token (which reads as
// reuse and signs the user out everywhere).
func (s *authService) recordSessionClient(ctx context.Context, sessionID uuid.UUID) {
	c, ok := v1.SessionClientFromContext(ctx)
	if !ok {
		return
	}
	if err := s.db.UpdateSessionClient(ctx, gen.UpdateSessionClientParams{
		ID:         sessionID,
		IpAddr:     c.IP,
		ClientName: nonEmpty(c.ClientName),
		Platform:   nonEmpty(c.Platform),
	}); err != nil {
		s.logger.WarnContext(ctx, "refresh: record session client", "session_id", sessionID, "err", err)
	}
}

// nonEmpty maps "" to nil for COALESCE-style "keep the stored value" params.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *authService) Logout(ctx context.Context, refreshToken string) error {
	hash := auth.HashToken(refreshToken)
	session, err := s.db.GetSessionByTokenHash(ctx, hash)
	if err != nil {
		return nil // already gone
	}
	if err := s.db.DeleteSession(ctx, session.ID); err != nil {
		return err
	}
	// Deleting the session is what ends this device's access, asset and
	// stream tokens: each carries the session's ID (sid), and the auth
	// middleware refuses a token whose session is gone (GetSessionState).
	//
	// The user's session_epoch is NOT bumped any more. A bump revokes every
	// token of the user, so signing out on one device killed the others' too:
	// a direct-play stream (24 h stream token; native players can't refresh
	// it) died mid-film, and every other device had to refresh at once into
	// the household IP's shared 10/min auth limit.
	//
	// The one exception is a device still holding a token minted before
	// tokens carried a sid (a server upgraded from before v2.6.0, within
	// that token's 24 h TTL). Only the epoch can cut it, so when the
	// signing-out device presents one (Optional auth on the route), the
	// epoch is bumped as before. Best-effort: the session is already gone.
	if c := middleware.ClaimsFromContext(ctx); c != nil && c.UserID == session.UserID &&
		c.SessionID == uuid.Nil && c.APIKeyID == uuid.Nil && !c.Switched {
		if err := s.db.BumpSessionEpoch(ctx, session.UserID); err != nil {
			s.logger.WarnContext(ctx, "logout: bump session epoch", "err", err, "user_id", session.UserID)
		}
	}
	// HLS segment tokens are deliberately NOT revoked here. They are indexed
	// per user only — nothing ties a segment token to the refresh session
	// being logged out — so the only revoke available (RevokeAllForUser)
	// would cut playback mid-stream on every OTHER device of this user, and
	// unlike access tokens those players have no refresh path to recover.
	// Segment tokens are revoked on the paths that mean "every device":
	// refresh-token theft (Refresh above), password reset / admin password
	// change / demote / delete (UserHandler, PasswordResetHandler).
	return nil
}

// revokeSegmentTokens is the HLS leg of a session-family burn. Best-effort:
// the epoch bump already cut API access; a failure here only leaves segment
// tokens to their idle TTL, so it is logged at ERROR for ops, not returned.
func (s *authService) revokeSegmentTokens(ctx context.Context, userID uuid.UUID) {
	if s.segTokens == nil {
		return
	}
	if err := s.segTokens.RevokeAllForUser(ctx, userID); err != nil {
		s.logger.ErrorContext(ctx, "revoke segment tokens after session family burn",
			"user_id", userID, "err", err)
	}
}

// revokeSessionAPIKeys is the API-key leg of a session-family burn: it deletes
// the personal API keys the burned session minted, and those minted by any
// device it signed in through a pair claim (directly or via other paired
// devices; the chain is on each key, so a paired device signed out first
// doesn't hide its keys). Whoever replayed the stolen refresh token held a
// full access token for that session and could have minted a key with it, or
// paired a device of their own and minted one there; a key reads the user's
// live epoch on every request, so the epoch bump never reaches it and it would
// outlive the theft response. Devices the burned session paired lose their
// sessions with everything else (DeleteSessionsForUser), and a claim it made
// that a device hasn't collected yet is refused at the poll (the session is
// gone, see issuePairedTokenPair).
// Keys minted from the owner's other sign-ins are kept, because most reuse
// wipes are the owner's own clients (see refreshReuseGrace). Returns how many
// keys went and whether the delete landed; a failure is logged at ERROR like
// the other legs and recorded in the audit entry.
func (s *authService) revokeSessionAPIKeys(ctx context.Context, userID, sessionID uuid.UUID) (int64, bool) {
	n, err := s.db.DeleteAPIKeysForSession(ctx, gen.DeleteAPIKeysForSessionParams{UserID: userID, SessionID: sessionID})
	if err != nil {
		s.logger.ErrorContext(ctx, "refresh reuse: failed to revoke API keys minted by the burned session; a thief may retain a key",
			"user_id", userID, "session_id", sessionID, "err", err)
		return 0, false
	}
	if n > 0 {
		s.logger.WarnContext(ctx, "refresh reuse: revoked API keys minted by the burned session",
			"user_id", userID, "session_id", sessionID, "keys_revoked", n)
	}
	return n, true
}

// refreshReuseGrace is how soon after a refresh token was rotated away that
// presenting it again is refused WITHOUT the reuse response (wiping the
// user's whole session family, i.e. signing them out on every device).
//
// Why: almost every reuse seen in practice is one of the user's own clients
// moments after the rotation — two requests or tabs refreshing at once, or a
// client re-sending a refresh whose response it lost (okhttp's retry on a
// dropped connection does exactly that). On the QA server 4 of 5 wipes in 9
// days came 0–80 s after the rotation, each signing the user out everywhere
// for one device's hiccup. Inside the window the request still gets a 401 and
// no tokens; only the wipe is skipped.
//
// The trade-off: a thief who presents a stolen token within 2 minutes of the
// real client's refresh is no longer punished by the wipe — but still gets
// nothing. And when the thief refreshes FIRST and the real client follows
// within the window, the real client is refused on that device while the
// thief's chain lives on, where the wipe would have ended both. Outside the
// window reuse is answered as before. Auth0 and Okta offer the same knob as a
// refresh-token "reuse interval".
//
// Measured from sessions.last_seen, which the rotation that retired the token
// sets (nothing else moves it after sign-in). A session with no last_seen is
// never tolerated: unknown is treated as outside the window.
const refreshReuseGrace = 120 * time.Second

// toleratedRefreshReuse returns the error that refuses a spent token without
// the reuse wipe when row — the session the token resolved to, read AFTER the
// rotation that retired it — was rotated less than refreshReuseGrace ago, and
// nil when the full reuse response applies. Logged here because the handler
// only sees the error; the token and its hash are never logged.
func (s *authService) toleratedRefreshReuse(ctx context.Context, row gen.GetSessionByAnyTokenHashRow, trigger string) *v1.RefreshReuseToleratedError {
	if !row.LastSeen.Valid {
		return nil
	}
	since := s.clock().Sub(row.LastSeen.Time)
	// A database clock slightly ahead of ours reads as a rotation slightly in
	// the future: "just now". A stamp further ahead than the window itself is
	// not a clock difference to trust, so it gets the full response.
	if since >= refreshReuseGrace || since <= -refreshReuseGrace {
		return nil
	}
	secs := max(int64(since/time.Second), 0)
	s.logger.WarnContext(ctx, "refresh token reuse within the grace window; refused without revoking the session family",
		"user_id", row.UserID, "session_id", row.ID, "trigger", trigger,
		"seconds_since_rotation", secs)
	e := &v1.RefreshReuseToleratedError{
		UserID: row.UserID, SessionID: row.ID, Trigger: trigger,
		SecondsSinceLastSeen: secs,
	}
	if row.ClientName != nil {
		e.ClientName = *row.ClientName
	}
	if row.Platform != nil {
		e.Platform = *row.Platform
	}
	return e
}

// refreshReuseError describes a reuse-triggered session-family burn for
// AuthHandler.Refresh to audit. row is the session the spent token resolved
// to; deleted / bumped are whether DeleteSessionsForUser / BumpSessionEpoch
// succeeded. The idle time is computed here, at detection, from the row's
// last_seen (rotation sets it to NOW()); client_name / platform are copied
// when set (issueTokenPair / refresh record them; see v1.RefreshReuseError);
// the token hashes on the row are deliberately not copied.
func (s *authService) refreshReuseError(row gen.GetSessionByAnyTokenHashRow, trigger string, deleted, bumped bool) *v1.RefreshReuseError {
	e := &v1.RefreshReuseError{
		UserID: row.UserID, SessionID: row.ID, Trigger: trigger,
		SessionsDeleted: deleted, EpochBumped: bumped,
	}
	if row.ClientName != nil {
		e.ClientName = *row.ClientName
	}
	if row.Platform != nil {
		e.Platform = *row.Platform
	}
	if row.LastSeen.Valid {
		// Clamped: a database clock slightly ahead of ours means "just now",
		// not a negative idle time.
		secs := max(int64(s.clock().Sub(row.LastSeen.Time)/time.Second), 0)
		e.SecondsSinceLastSeen = &secs
	}
	return e
}

// ── TOTP / 2FA ──────────────────────────────────────────────────────────────

// SetupTOTP stages a fresh encrypted secret (totp_enabled stays false)
// and returns the otpauth URI + base32 secret for the client to render.
func (s *authService) SetupTOTP(ctx context.Context, userID uuid.UUID, accountName string) (string, string, error) {
	user, err := s.db.GetUser(ctx, userID)
	if err != nil {
		return "", "", fmt.Errorf("setup totp: get user: %w", err)
	}
	if user.TotpEnabled {
		return "", "", v1.ErrTOTPAlreadyEnabled
	}
	// Federated (OIDC/SAML/LDAP) accounts have no password and never run
	// LoginLocal, so a local TOTP secret would never be checked. Refuse
	// rather than hand them a false sense of protection.
	if user.PasswordHash == nil {
		return "", "", v1.ErrTOTPLocalOnly
	}
	secret, url, err := auth.GenerateTOTPSecret(accountName)
	if err != nil {
		return "", "", err
	}
	ciphertext, err := secretseal.Seal(s.enc, secret, secretseal.TOTPContext(userID))
	if err != nil {
		return "", "", fmt.Errorf("setup totp: encrypt secret: %w", err)
	}
	if err := s.db.SetUserTOTPSecret(ctx, gen.SetUserTOTPSecretParams{ID: userID, TotpSecret: &ciphertext}); err != nil {
		return "", "", fmt.Errorf("setup totp: store secret: %w", err)
	}
	return url, secret, nil
}

// ActivateTOTP confirms the staged secret with a live code, enables 2FA,
// and returns fresh single-use recovery codes.
func (s *authService) ActivateTOTP(ctx context.Context, userID uuid.UUID, code string) ([]string, error) {
	user, err := s.db.GetUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("activate totp: get user: %w", err)
	}
	if user.TotpSecret == nil || *user.TotpSecret == "" {
		return nil, v1.ErrTOTPNotPending
	}
	secret, err := secretseal.Open(s.enc, *user.TotpSecret, secretseal.TOTPContext(userID))
	if err != nil {
		return nil, fmt.Errorf("activate totp: decrypt secret: %w", err)
	}
	// Spend the step even here: the enrolment code is otherwise still live
	// for ~90 s and could be replayed as the first login second factor.
	if !s.validateTOTPOnce(ctx, userID, code, secret) {
		return nil, v1.ErrBadTOTPCode
	}
	if err := s.db.ActivateUserTOTP(ctx, userID); err != nil {
		return nil, fmt.Errorf("activate totp: enable: %w", err)
	}
	// Fresh codes — clear any leftovers from a prior enrolment.
	if err := s.db.DeleteTOTPRecoveryCodes(ctx, userID); err != nil {
		return nil, fmt.Errorf("activate totp: clear old codes: %w", err)
	}
	display, hashes, err := auth.GenerateRecoveryCodes(auth.RecoveryCodeCount)
	if err != nil {
		return nil, err
	}
	for _, h := range hashes {
		if err := s.db.InsertTOTPRecoveryCode(ctx, gen.InsertTOTPRecoveryCodeParams{UserID: userID, CodeHash: h}); err != nil {
			return nil, fmt.Errorf("activate totp: store recovery code: %w", err)
		}
	}
	return display, nil
}

// DisableTOTP turns 2FA off after re-proving possession (a current code
// or recovery code) and wipes the secret + recovery codes.
func (s *authService) DisableTOTP(ctx context.Context, userID uuid.UUID, code string) error {
	user, err := s.db.GetUser(ctx, userID)
	if err != nil {
		return fmt.Errorf("disable totp: get user: %w", err)
	}
	if !user.TotpEnabled {
		return nil // already off — idempotent
	}
	secret, uncheckable := s.openTOTPSecret(ctx, user, code)
	if uncheckable {
		return &v1.TOTPFailedError{UserID: userID, Username: user.Username, SecretUnreadable: true}
	}
	// Same per-user cap as the login verify step: a stolen session must not
	// be able to grind the code space here, where only the general
	// per-session API limit applied before. Locked out → the same
	// ErrBadTOTPCode the verify path returns.
	if s.reserveStepUp(ctx, stepUpFailureKey(userID), userID) != nil {
		return v1.ErrBadTOTPCode
	}
	ok, err := s.validateSecondFactor(ctx, userID, secret, code)
	if err != nil {
		return err
	}
	if !ok {
		s.recordStepUpFailure(ctx, stepUpFailureKey(userID))
		return v1.ErrBadTOTPCode
	}
	s.resetStepUpFailures(ctx, stepUpFailureKey(userID))
	if err := s.db.DisableUserTOTP(ctx, userID); err != nil {
		return fmt.Errorf("disable totp: %w", err)
	}
	if err := s.db.DeleteTOTPRecoveryCodes(ctx, userID); err != nil {
		return fmt.Errorf("disable totp: clear codes: %w", err)
	}
	return nil
}

// AdminResetTOTP is an admin's "reset two-factor" for another account: one
// statement clears the secret and recovery codes, ends every sign-in and bumps
// the session epoch (AdminResetUserTOTP). The account's HLS segment tokens go
// too, as on every other full sign-out. The handler does the acting admin's
// step-up and the audit entry.
func (s *authService) AdminResetTOTP(ctx context.Context, userID uuid.UUID) (v1.TOTPResetResult, error) {
	row, err := s.db.AdminResetUserTOTP(ctx, userID)
	if err != nil {
		return v1.TOTPResetResult{}, fmt.Errorf("admin reset totp: %w", err)
	}
	if row.UserExists {
		s.revokeSegmentTokens(ctx, userID)
	}
	return v1.TOTPResetResult{
		UserExists:      row.UserExists,
		WasEnabled:      row.WasEnabled,
		SessionsRevoked: row.SessionsRevoked,
	}, nil
}

// VerifyTOTPLogin validates the login challenge token + second factor and
// issues the real token pair. A challenge is single-use and dies with the
// user's session epoch — see the checks below.
func (s *authService) VerifyTOTPLogin(ctx context.Context, challengeToken, code string) (*v1.TokenPair, error) {
	check := s.checkSecondFactor
	if s.main != nil {
		check = s.askMainCode
	}
	user, err := check(ctx, challengeToken, code)
	if err != nil {
		return nil, err
	}
	return s.issueTokenPair(ctx, user)
}

// checkSecondFactor returns the account that a challenge and its code belong to, once.
func (s *authService) checkSecondFactor(ctx context.Context, challengeToken, code string) (gen.User, error) {
	claims, err := s.tokens.ValidateAccessToken(challengeToken)
	// No jti = minted before challenges became single-use; refuse rather
	// than let it bypass the burn below (it ages out in TOTPChallengeTTL).
	if err != nil || claims == nil || claims.Purpose != "totp_challenge" || claims.TokenID == "" {
		return gen.User{}, v1.ErrInvalidTOTPChallenge
	}
	user, err := s.db.GetUser(ctx, claims.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.User{}, v1.ErrInvalidTOTPChallenge // deleted since the password step
	}
	if err != nil {
		return gen.User{}, fmt.Errorf("verify totp: get user: %w", err)
	}
	// 2FA disabled between password and verify → the challenge is stale.
	if !user.TotpEnabled {
		return gen.User{}, v1.ErrInvalidTOTPChallenge
	}
	// Session epoch moved since the password step (password reset, admin
	// force-logout, demote, refresh-theft burn) → the challenge is revoked
	// along with every other credential. Without this, whoever got past the
	// password step (a real-time phishing relay, say) could still finish the
	// login for the challenge's full TTL after the victim reset the password.
	if claims.SessionEpoch != user.SessionEpoch {
		return gen.User{}, v1.ErrInvalidTOTPChallenge
	}

	secret, uncheckable := s.openTOTPSecret(ctx, user, code)
	if uncheckable {
		return gen.User{}, &v1.TOTPFailedError{UserID: user.ID, Username: user.Username, SecretUnreadable: true}
	}

	// Per-user second-factor brute-force throttle. Keyed by user ID (not
	// username, not IP) so neither a distributed IP pool nor re-minting fresh
	// challenge tokens lets an attacker exceed the cap on TOTP/recovery-code
	// guesses for a single account.
	failed := func(locked bool) error {
		return &v1.TOTPFailedError{UserID: user.ID, Username: user.Username, Locked: locked}
	}
	if err := s.reserveStepUp(ctx, loginTOTPFailureKey(claims.UserID), claims.UserID); errors.Is(err, errStepUpLocked) {
		return gen.User{}, failed(true)
	} else if err != nil {
		return gen.User{}, fmt.Errorf("verify totp: %w", err)
	}
	// Long-horizon cap, shared with step-up: past it only a recovery code is
	// checked.
	if err := s.reserveTOTPDaily(ctx, user.ID, code); errors.Is(err, errTOTPDailyLocked) {
		// Said here and not at a step-up: there the line would tell whoever has
		// stolen an admin's session, and with it the log, that the password was
		// right.
		s.logger.WarnContext(ctx, "daily TOTP cap hit; recovery code or admin reset required", "user_id", user.ID)
		return gen.User{}, &v1.TOTPFailedError{UserID: user.ID, Username: user.Username, Locked: true, DailyCap: true}
	} else if err != nil {
		return gen.User{}, fmt.Errorf("verify totp: %w", err)
	}

	ok, err := s.validateSecondFactor(ctx, user.ID, secret, code)
	if err != nil {
		return gen.User{}, err
	}
	if !ok {
		s.recordStepUpFailure(ctx, loginTOTPFailureKey(claims.UserID))
		s.recordTOTPDailyFailure(ctx, user.ID)
		return gen.User{}, failed(false)
	}
	s.resetStepUpFailures(ctx, loginTOTPFailureKey(claims.UserID))
	s.resetStepUpFailures(ctx, totpDailyKey(user.ID))
	// Burn the challenge only now: a wrong code must leave it usable (the
	// per-user failure cap above bounds guessing), but a redeemed one must
	// never mint a second session, even with a fresh code. Atomic, so two
	// concurrent verifies of one challenge can't both get here and pass.
	if !s.redeemTOTPChallenge(ctx, claims.TokenID, claims.ExpiresAt) {
		return gen.User{}, v1.ErrInvalidTOTPChallenge
	}
	return user, nil
}

// TOTPStatus reports enablement + how many unused recovery codes remain.
func (s *authService) TOTPStatus(ctx context.Context, userID uuid.UUID) (bool, int, error) {
	user, err := s.db.GetUser(ctx, userID)
	if err != nil {
		return false, 0, fmt.Errorf("totp status: get user: %w", err)
	}
	if !user.TotpEnabled {
		return false, 0, nil
	}
	n, err := s.db.CountUnusedTOTPRecoveryCodes(ctx, userID)
	if err != nil {
		return true, 0, fmt.Errorf("totp status: count codes: %w", err)
	}
	return true, int(n), nil
}

// VerifyReauth re-checks a user's password (and second factor, if 2FA is
// enabled) for step-up auth before revealing sensitive data such as the
// worker connection credentials. Returns nil only on a full match.
func (s *authService) VerifyReauth(ctx context.Context, userID uuid.UUID, password, totpCode string) error {
	user, err := s.db.GetUser(ctx, userID)
	if err != nil {
		return fmt.Errorf("reauth: get user: %w", err)
	}
	if user.PasswordHash == nil {
		// Federated (OIDC/SAML/LDAP) accounts have no local password to
		// re-verify against; their IdP owns the credential. Return the sentinel
		// so callers can distinguish "no local step-up is possible" from "wrong
		// password".
		return v1.ErrReauthNoLocalPassword
	}
	// Per-user failure cap, shared with TOTP disable (not with sign-in: see
	// MaxTOTPFailuresPerUser). Step-up guards the SECRET_KEY / DATABASE_URL
	// reveal, backup download and restore, 2FA enrolment and an admin's 2FA
	// reset, so a stolen session must not get to grind the password (or code)
	// here under nothing but the general per-session API limit. Wrong password
	// and wrong code both count.
	if err := s.reserveStepUp(ctx, stepUpFailureKey(userID), userID); err != nil {
		return err
	}
	// From here on every refusal counts once, whatever the reason. If some of
	// those that need the right password didn't, the moment the cap is hit
	// would tell a stolen session that the password was right.
	refuse := func(err error) error {
		s.recordStepUpFailure(ctx, stepUpFailureKey(userID))
		return err
	}
	// Opened before the password is compared: a secret that doesn't open is
	// logged, an admin session can read the log, and a line that only follows
	// the right password would confirm it to whoever stole the session.
	secret, uncheckable := "", false
	if user.TotpEnabled {
		secret, uncheckable = s.openTOTPSecret(ctx, user, totpCode)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(password)); err != nil {
		return refuse(fmt.Errorf("invalid password"))
	}
	if user.TotpEnabled {
		if uncheckable {
			// It was no guess, so the daily budget stays as it is.
			return refuse(fmt.Errorf("2FA code can't be checked"))
		}
		// The code also spends the account's daily second-factor budget, the
		// one sign-in uses: the 15-minute cap above re-arms forever, so with
		// the password and a live session it alone allowed ~960 code guesses
		// a day. Only reached once the password matched, so a stolen session
		// without it can't spend the budget and lock the owner's sign-in.
		if err := s.reserveTOTPDaily(ctx, userID, totpCode); err != nil {
			return refuse(err)
		}
		ok, err := s.validateSecondFactor(ctx, userID, secret, totpCode)
		if err != nil {
			return refuse(err)
		}
		if !ok {
			s.recordTOTPDailyFailure(ctx, userID)
			return refuse(fmt.Errorf("invalid 2FA code"))
		}
		s.resetStepUpFailures(ctx, totpDailyKey(userID))
	}
	s.resetStepUpFailures(ctx, stepUpFailureKey(userID))
	return nil
}

// openTOTPSecret opens the account's stored TOTP secret to check code against:
// "" when there is none, or when it doesn't open. It doesn't after SECRET_KEY
// was changed without rotate-key, or on a server that got the database of
// another one. No authenticator code can be checked then, the right one
// included; uncheckable says that code is one. A recovery code can: those are
// stored as hashes that don't depend on the key, and they are the owner's way
// back in, so a secret that doesn't open must not fail the whole check.
//
// An uncheckable code is refused, but it is no guess, so callers don't count it
// as one: ten tries with the right code would lock out the recovery code too,
// and thirty the right code after the key is repaired. (A step-up still counts
// it against its 15-minute cap, where every refusal has to look the same.)
func (s *authService) openTOTPSecret(ctx context.Context, user gen.User, code string) (secret string, uncheckable bool) {
	if user.TotpSecret == nil || *user.TotpSecret == "" {
		return "", false
	}
	secret, err := secretseal.Open(s.enc, *user.TotpSecret, secretseal.TOTPContext(user.ID))
	if err != nil {
		s.logger.ErrorContext(ctx, "a stored 2FA secret doesn't open with the current SECRET_KEY: "+
			"codes from the account's authenticator app can't be checked, its recovery codes still work; "+
			"the key was changed, or the database comes from a server with another one (docs/key-rotation.md)",
			"user_id", user.ID, "err", err)
		return "", isAuthenticatorCode(code)
	}
	return secret, false
}

// validateSecondFactor accepts EITHER a live, not-yet-spent code for secret
// (see openTOTPSecret; "" matches none) OR an unused recovery code (consumed
// on success). A valid TOTP code never consumes a recovery code; a TOTP step
// and a recovery code are each single-use and burned atomically.
func (s *authService) validateSecondFactor(ctx context.Context, userID uuid.UUID, secret, code string) (bool, error) {
	if secret != "" {
		if step, live := auth.MatchTOTPStep(code, secret, s.clock()); live {
			// A live code decides the outcome by itself: spent before (a
			// replay) is a failure, not a cue to try it as a recovery code.
			return s.spendTOTPStep(ctx, userID, step), nil
		}
	}
	// Too short for a recovery code, so it isn't looked up as one. Besides, that
	// lookup fails if the client has left meanwhile, and the code has already
	// been compared: a wrong one has to come back as wrong, to be counted.
	norm := auth.NormalizeRecoveryCode(code)
	if len(norm) <= totpCodeDigits {
		return false, nil
	}
	rows, err := s.db.ConsumeTOTPRecoveryCode(ctx, gen.ConsumeTOTPRecoveryCodeParams{
		UserID:   userID,
		CodeHash: auth.HashToken(norm),
	})
	if err != nil {
		return false, fmt.Errorf("validate 2fa: consume recovery code: %w", err)
	}
	return rows == 1, nil
}

// issueTokenPair creates an access + refresh token and persists the session.
//
// The session row is written first so the access / asset tokens can carry its
// ID (the sid claim) — what lets one sign-in be revoked on its own. The row is
// labelled with the requesting device (v1.CaptureSessionClient) for the
// signed-in devices list. A mint failure after the insert deletes the row
// again; the raw refresh token never left this function, so nothing could
// have used it.
func (s *authService) issueTokenPair(ctx context.Context, user gen.User) (*v1.TokenPair, error) {
	return s.mintTokenPair(ctx, user, uuid.Nil)
}

// issuePairedTokenPair is issueTokenPair for a device a pair claim signed in:
// the new session records claimedBy (the sign-in that claimed the code) and
// that sign-in's own pairing chain, so refresh-token reuse detection on any of
// them also revokes the API keys this device mints. v1.ErrPairClaimRevoked
// when claimedBy can no longer refresh (signed out, revoked, burned by the
// theft response since the claim) or the chain is too deep: no session then.
func (s *authService) issuePairedTokenPair(ctx context.Context, user gen.User, claimedBy uuid.UUID) (*v1.TokenPair, error) {
	return s.mintTokenPair(ctx, user, claimedBy)
}

// mintTokenPair is issueTokenPair / issuePairedTokenPair (claimedBy !=
// uuid.Nil).
func (s *authService) mintTokenPair(ctx context.Context, user gen.User, claimedBy uuid.UUID) (*v1.TokenPair, error) {
	raw, hash, err := auth.IssueRefreshToken()
	if err != nil {
		return nil, fmt.Errorf("issue refresh token: %w", err)
	}

	expiry := time.Now().Add(auth.RefreshTokenTTL)
	params := gen.CreateSessionParams{
		UserID:    user.ID,
		TokenHash: hash,
		ExpiresAt: pgtype.Timestamptz{Time: expiry, Valid: true},
	}
	if c, ok := v1.SessionClientFromContext(ctx); ok {
		params.ClientName = nonEmpty(c.ClientName)
		params.Platform = nonEmpty(c.Platform)
		params.IpAddr = c.IP
	}
	var session gen.Session
	if claimedBy == uuid.Nil {
		session, err = s.db.CreateSession(ctx, params)
	} else {
		session, err = s.db.CreatePairedSession(ctx, gen.CreatePairedSessionParams{
			TokenHash:  params.TokenHash,
			ClientName: params.ClientName,
			Platform:   params.Platform,
			IpAddr:     params.IpAddr,
			ExpiresAt:  params.ExpiresAt,
			PairedBy:   claimedBy,
			UserID:     user.ID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, v1.ErrPairClaimRevoked
		}
	}
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}

	claims := auth.Claims{
		UserID:       user.ID,
		Username:     user.Username,
		IsAdmin:      user.IsAdmin,
		SessionEpoch: user.SessionEpoch,
		SessionID:    session.ID,
	}
	if user.MaxContentRating != nil {
		claims.MaxContentRating = *user.MaxContentRating
	}
	claims.BlockedLabels, claims.AllowedLabels = user.BlockedLabels, user.AllowedLabels
	accessToken, err := s.tokens.IssueAccessToken(claims)
	if err == nil {
		var assetToken string
		if assetToken, err = s.tokens.IssueAssetToken(claims); err == nil {
			return &v1.TokenPair{
				AccessToken:  accessToken,
				RefreshToken: raw,
				AssetToken:   assetToken,
				ExpiresAt:    expiry,
				UserID:       user.ID,
				Username:     user.Username,
				IsAdmin:      user.IsAdmin,
			}, nil
		}
	}
	if derr := s.db.DeleteSession(ctx, session.ID); derr != nil {
		s.logger.WarnContext(ctx, "issue token pair: delete orphaned session", "session_id", session.ID, "err", derr)
	}
	return nil, fmt.Errorf("issue access/asset token: %w", err)
}
