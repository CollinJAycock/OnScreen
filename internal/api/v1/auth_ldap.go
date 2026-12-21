package v1

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/safehttp"
)

// LDAPSettingsReader is the slice of settings.Service the LDAP handler needs.
type LDAPSettingsReader interface {
	LDAP(ctx context.Context) settings.LDAPConfig
}

// LDAPDialer abstracts the LDAP connection so tests can inject a fake.
type LDAPDialer interface {
	Dial(cfg settings.LDAPConfig) (LDAPConn, error)
}

// LDAPConn is the subset of *ldap.Conn we use.
type LDAPConn interface {
	Bind(username, password string) error
	Search(req *ldap.SearchRequest) (*ldap.SearchResult, error)
	Close() error
}

// LDAPAuthService logs in or provisions a user from LDAP.
type LDAPAuthService interface {
	LoginLDAP(ctx context.Context, username, password string) (*TokenPair, error)
}

// LDAPOAuthDB is the DB subset the LDAP auth service needs.
type LDAPOAuthDB interface {
	GetUserByLDAPDN(ctx context.Context, ldapDn *string) (gen.User, error)
	GetUserByEmail(ctx context.Context, email *string) (gen.User, error)
	GetUserByUsername(ctx context.Context, username string) (gen.User, error)
	LinkLDAPAccount(ctx context.Context, arg gen.LinkLDAPAccountParams) error
	CreateLDAPUser(ctx context.Context, arg gen.CreateLDAPUserParams) (gen.User, error)
	CountUsers(ctx context.Context) (int64, error)
	SetUserAdmin(ctx context.Context, arg gen.SetUserAdminParams) error
	// Needed by syncAdminFromIdP to revoke credentials issued under the old
	// role and to re-read the user the token is minted from.
	BumpSessionEpoch(ctx context.Context, id uuid.UUID) error
	DeleteSessionsForUser(ctx context.Context, userID uuid.UUID) error
	GetUser(ctx context.Context, id uuid.UUID) (gen.User, error)
	// GrantAutoLibrariesToUser inserts library_access rows for every
	// library flagged auto_grant_new_users — called after auto-provisioning
	// an LDAP user so they don't land on a barren home page on all-private
	// installs.
	GrantAutoLibrariesToUser(ctx context.Context, userID uuid.UUID) error
}

// ── handler ─────────────────────────────────────────────────────────────────

// LDAPHandler exposes POST /api/v1/auth/ldap/login.
type LDAPHandler struct {
	cfgSrc LDAPSettingsReader
	svc    LDAPAuthService
	logger *slog.Logger
	audit  *audit.Logger // optional; nil disables LDAP login audit trail
}

// NewLDAPHandler creates a handler.
func NewLDAPHandler(cfgSrc LDAPSettingsReader, svc LDAPAuthService, logger *slog.Logger) *LDAPHandler {
	return &LDAPHandler{cfgSrc: cfgSrc, svc: svc, logger: logger}
}

// WithAudit attaches an audit logger so successful LDAP logins are
// recorded. Returns the handler for chaining.
func (h *LDAPHandler) WithAudit(a *audit.Logger) *LDAPHandler {
	h.audit = a
	return h
}

// Enabled reports whether LDAP login is configured. Drives the login form.
// GET /api/v1/auth/ldap/enabled
func (h *LDAPHandler) Enabled(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgSrc.LDAP(r.Context())
	enabled := cfg.Enabled && cfg.Host != "" && cfg.UserSearchBase != "" && cfg.UserFilter != ""
	name := cfg.DisplayName
	if name == "" {
		name = "LDAP"
	}
	respond.Success(w, r, map[string]any{
		"enabled":      enabled,
		"display_name": name,
	})
}

// Login handles POST /api/v1/auth/ldap/login.
// Body: { username, password }
func (h *LDAPHandler) Login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Username == "" || body.Password == "" {
		respond.BadRequestT(w, r, "error.auth.credentialsRequired", nil)
		return
	}
	// withSSOAudit: if the IdP changed the user's admin flag, the service wipes
	// their sessions and audits that from inside syncAdminFromIdP.
	pair, err := h.svc.LoginLDAP(withSSOAudit(r.Context(), h.audit, r), body.Username, body.Password)
	if err != nil {
		if errors.Is(err, ErrLDAPDisabled) {
			ldapLoginError(w, r, http.StatusServiceUnavailable, "error.ldap.notConfigured")
			return
		}
		if errors.Is(err, ErrLoginThrottled) {
			auditLoginThrottled(r, h.audit, body.Username, err, "ldap")
		}
		if errors.Is(err, ErrLDAPInvalidCredentials) {
			ldapLoginError(w, r, http.StatusUnauthorized, "error.auth.invalidCredentials")
			return
		}
		if errors.Is(err, ErrSSOAccountConflict) {
			ldapLoginError(w, r, http.StatusConflict, "error.ldap.accountConflict")
			return
		}
		h.logger.ErrorContext(r.Context(), "ldap login", "err", err)
		ldapLoginError(w, r, http.StatusServiceUnavailable, "error.ldap.upstream")
		return
	}
	setAuthCookies(w, r, pair)
	if h.audit != nil {
		h.audit.Log(r.Context(), &pair.UserID, audit.ActionLoginSuccess, pair.Username,
			map[string]any{"method": "ldap"}, audit.ClientIP(r))
	}
	respond.Success(w, r, pair)
}

// ldapLoginError writes the LDAP login's failure body, {"error": "<text>"}
// (this route predates the error envelope, and clients read that shape),
// with the catalog text for key in the request's language.
func ldapLoginError(w http.ResponseWriter, r *http.Request, status int, key string) {
	w.Header().Add("Vary", "Accept-Language")
	respond.JSON(w, r, status, map[string]string{"error": i18n.T(i18n.FromRequest(r), key, nil)})
}

// ── service ─────────────────────────────────────────────────────────────────

// ErrLDAPDisabled is returned when LDAP isn't configured.
var ErrLDAPDisabled = errors.New("ldap not enabled")

// ErrLDAPInvalidCredentials is returned for bad username/password (any LDAP failure
// during user search or user-bind that we map to "the user got it wrong").
var ErrLDAPInvalidCredentials = errors.New("invalid credentials")

type ldapAuthService struct {
	cfgSrc      LDAPSettingsReader
	dialer      LDAPDialer
	db          LDAPOAuthDB
	issueTokens IssueTokenPairFn
	logger      *slog.Logger
	// throttle backs the brute-force guard (see LoginThrottle): a hard cap per
	// (username, source network) and a higher per-username cap with a growing
	// delay, mirroring local sign-in. nil = no throttle.
	throttle LoginFailureCounter
	// usernamePepper keys the hash the throttle is keyed by
	// (auth.HashUsernameForLog), so neither Valkey keys nor the throttle's
	// log lines carry the attempted name (sometimes a mistyped password).
	usernamePepper []byte
	sleep          func(context.Context, time.Duration) // throttle delay; nil = real wait (tests replace it)
	reqDefaults    RequestDefaultsReader                // new-account auto-approval defaults; nil = off
}

// NewLDAPAuthService creates an LDAP auth service. The dialer can be the
// default *defaultLDAPDialer or a fake for tests.
func NewLDAPAuthService(cfgSrc LDAPSettingsReader, dialer LDAPDialer, db LDAPOAuthDB, issueTokens IssueTokenPairFn, logger *slog.Logger) *ldapAuthService {
	return &ldapAuthService{cfgSrc: cfgSrc, dialer: dialer, db: db, issueTokens: issueTokens, logger: logger}
}

// WithThrottle attaches the brute-force throttle's failure counter. Returns
// the service for chaining. nil leaves LDAP login throttled only by the
// per-IP cap.
func (s *ldapAuthService) WithThrottle(t LoginFailureCounter) *ldapAuthService {
	s.throttle = t
	return s
}

// WithUsernamePepper sets the key of the attempted-name hash the throttle is
// keyed by (the server passes its SECRET_KEY-derived key, as local sign-in
// does). Without one the name is still hashed, just unkeyed. Returns the
// service for chaining.
func (s *ldapAuthService) WithUsernamePepper(pepper []byte) *ldapAuthService {
	s.usernamePepper = pepper
	return s
}

// WithRequestDefaults supplies the admin-set media-request auto-approval
// defaults that first-login LDAP accounts are created with. Returns the
// service for chaining.
func (s *ldapAuthService) WithRequestDefaults(r RequestDefaultsReader) *ldapAuthService {
	s.reqDefaults = r
	return s
}

func (s *ldapAuthService) LoginLDAP(ctx context.Context, username, password string) (*TokenPair, error) {
	cfg := s.cfgSrc.LDAP(ctx)
	if !cfg.Enabled || cfg.Host == "" || cfg.UserSearchBase == "" || cfg.UserFilter == "" {
		return nil, ErrLDAPDisabled
	}

	// Brute-force throttle (failures only), keyed by the attempted username:
	// a hard cap per (username, source network) and a higher all-sources cap.
	// A refusal still reads as invalid credentials to the client; it also
	// matches ErrLoginThrottled so the handler audits it as a lockout. The
	// key is the name's peppered hash, never the name: it lands in Valkey
	// and in the throttle's log lines, and what people type there is now and
	// then their password.
	attempt, err := NewLoginThrottle(s.throttle, "ratelimit:ldap_user", s.logger).
		WithSleep(s.sleep).
		Begin(ctx, auth.HashUsernameForLog(s.usernamePepper, username))
	if err != nil {
		return nil, errors.Join(ErrLDAPInvalidCredentials, err)
	}
	recordFailure := func() { attempt.Failed(ctx) }

	conn, err := s.dialer.Dial(cfg)
	if err != nil {
		return nil, fmt.Errorf("ldap dial: %w", err)
	}
	defer conn.Close()

	if cfg.BindDN != "" {
		if err := conn.Bind(cfg.BindDN, cfg.BindPassword); err != nil {
			return nil, fmt.Errorf("ldap service bind: %w", err)
		}
	}

	usernameAttr := cfg.UsernameAttr
	if usernameAttr == "" {
		usernameAttr = "uid"
	}
	emailAttr := cfg.EmailAttr
	if emailAttr == "" {
		emailAttr = "mail"
	}
	filter := strings.ReplaceAll(cfg.UserFilter, "{username}", ldap.EscapeFilter(username))
	attrs := []string{"dn", usernameAttr, emailAttr, "memberOf"}
	res, err := conn.Search(ldap.NewSearchRequest(
		cfg.UserSearchBase,
		ldap.ScopeWholeSubtree, ldap.NeverDerefAliases,
		2, // Size limit: catch ambiguous filters early.
		0, false,
		filter, attrs, nil,
	))
	if err != nil {
		return nil, fmt.Errorf("ldap search: %w", err)
	}
	if len(res.Entries) == 0 {
		recordFailure()
		return nil, ErrLDAPInvalidCredentials
	}
	if len(res.Entries) > 1 {
		// Ambiguous filter — log server-side, but return invalid-credentials to
		// the client so a misconfigured filter can't be used to enumerate the
		// directory via behaviour diff vs. "user not found".
		//
		// Log only the unfilled filter template, not the user-supplied
		// username. The earlier version logged both, which meant operator
		// log archives accumulated raw attempted usernames — leaking
		// exactly the credential half a brute-force attacker already
		// knows. filter_template + matches is enough for the operator
		// to diagnose a misconfigured filter; correlating to a specific
		// username can be done via access-log timestamps if needed.
		s.logger.Warn("ldap: ambiguous filter — refusing login",
			"matches", len(res.Entries),
			"filter_template", cfg.UserFilter)
		recordFailure()
		return nil, ErrLDAPInvalidCredentials
	}
	entry := res.Entries[0]

	// Re-bind as the user with the supplied password — this is the actual auth step.
	if err := conn.Bind(entry.DN, password); err != nil {
		var lerr *ldap.Error
		if errors.As(err, &lerr) && lerr.ResultCode == ldap.LDAPResultInvalidCredentials {
			recordFailure()
			return nil, ErrLDAPInvalidCredentials
		}
		return nil, fmt.Errorf("ldap user bind: %w", err)
	}
	// Correct password — clear the failure counters so a user who eventually
	// got it right starts fresh next time.
	attempt.Succeeded(ctx)

	resolvedUsername := entry.GetAttributeValue(usernameAttr)
	if resolvedUsername == "" {
		resolvedUsername = username
	}
	resolvedUsername = sanitizeUsername.ReplaceAllString(resolvedUsername, "_")
	if len(resolvedUsername) > 32 {
		resolvedUsername = resolvedUsername[:32]
	}
	email := entry.GetAttributeValue(emailAttr)
	isAdmin := false
	groupSync := cfg.AdminGroupDN != ""
	if groupSync {
		for _, g := range entry.GetAttributeValues("memberOf") {
			if strings.EqualFold(g, cfg.AdminGroupDN) {
				isAdmin = true
				break
			}
		}
	}

	return s.loginOrCreate(ctx, entry.DN, resolvedUsername, email, isAdmin, groupSync)
}

// loginOrCreate handles the lookup → link → create flow. Mirrors the OIDC
// service: dn first, then email, finally a fresh row.
//
// Both the email and username link paths require the matched local row to be
// a stub (no password, no other identity binding). Without that gate any
// remote LDAP user could hijack a local account that happens to share an
// email or username — see auth_sso.go:isStubUser for the full rationale.
func (s *ldapAuthService) loginOrCreate(ctx context.Context, dn, username, email string, isAdmin, groupSync bool) (*TokenPair, error) {
	dnPtr := dn
	user, err := s.db.GetUserByLDAPDN(ctx, &dnPtr)
	if err == nil {
		user = s.maybeSyncAdmin(ctx, user, isAdmin, groupSync)
		return s.issueTokens(ctx, user)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("get user by ldap dn: %w", err)
	}

	// Try linking by email — only into a stub row.
	if email != "" {
		emailPtr := email
		user, err = s.db.GetUserByEmail(ctx, &emailPtr)
		if err == nil {
			if !isStubUser(user) {
				return nil, ErrSSOAccountConflict
			}
			if linkErr := s.db.LinkLDAPAccount(ctx, gen.LinkLDAPAccountParams{
				ID: user.ID, LdapDn: &dnPtr, Email: &emailPtr,
			}); linkErr != nil {
				s.logger.Warn("ldap: link existing account", "user_id", user.ID, "err", linkErr)
			}
			user = s.maybeSyncAdmin(ctx, user, isAdmin, groupSync)
			return s.issueTokens(ctx, user)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("get user by email: %w", err)
		}
	}

	// Try linking by exact username — only into a stub the admin pre-created.
	// A non-stub username match is treated as a conflict, not a free takeover.
	user, err = s.db.GetUserByUsername(ctx, username)
	if err == nil {
		if !isStubUser(user) {
			return nil, ErrSSOAccountConflict
		}
		var emailPtr *string
		if email != "" {
			e := email
			emailPtr = &e
		}
		if linkErr := s.db.LinkLDAPAccount(ctx, gen.LinkLDAPAccountParams{
			ID: user.ID, LdapDn: &dnPtr, Email: emailPtr,
		}); linkErr != nil {
			s.logger.Warn("ldap: link by username", "user_id", user.ID, "err", linkErr)
		}
		user = s.maybeSyncAdmin(ctx, user, isAdmin, groupSync)
		return s.issueTokens(ctx, user)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("get user by username: %w", err)
	}

	// Create a fresh user.
	count, err := s.db.CountUsers(ctx)
	if err != nil {
		return nil, fmt.Errorf("count users: %w", err)
	}
	createAdmin := isAdmin || count == 0
	var emailPtr *string
	if email != "" {
		e := email
		emailPtr = &e
	}
	autoMovies, autoTV := NewAccountRequestDefaults(ctx, s.reqDefaults)
	user, err = s.db.CreateLDAPUser(ctx, gen.CreateLDAPUserParams{
		Username:          username,
		Email:             emailPtr,
		LdapDn:            &dnPtr,
		IsAdmin:           createAdmin,
		AutoApproveMovies: autoMovies,
		AutoApproveTv:     autoTV,
	})
	if err != nil {
		return nil, fmt.Errorf("create ldap user: %w", err)
	}
	if !createAdmin {
		// Non-fatal: a freshly-provisioned non-admin should default into the
		// admin-chosen library set so first sign-in isn't a barren home page.
		if err := s.db.GrantAutoLibrariesToUser(ctx, user.ID); err != nil {
			s.logger.Warn("ldap: auto-grant libraries", "user_id", user.ID, "err", err)
		}
	}
	return s.issueTokens(ctx, user)
}

// maybeSyncAdmin returns the user the caller must mint tokens from — see
// syncAdminFromIdP.
func (s *ldapAuthService) maybeSyncAdmin(ctx context.Context, user gen.User, isAdmin, groupSync bool) gen.User {
	return syncAdminFromIdP(ctx, s.db, s.logger, user, isAdmin, groupSync, "ldap")
}

// ── default dialer ──────────────────────────────────────────────────────────

// DefaultLDAPDialer dials a real LDAP server using the go-ldap library.
type DefaultLDAPDialer struct{}

// Dial implements LDAPDialer.
func (DefaultLDAPDialer) Dial(cfg settings.LDAPConfig) (LDAPConn, error) {
	scheme := "ldap"
	if cfg.UseLDAPS {
		scheme = "ldaps"
	}
	url := scheme + "://" + cfg.Host

	// SSRF guard: LDAP is a typical corporate-LAN service, so we
	// permit RFC1918 + loopback (that's where real LDAP servers live).
	// Link-local is NOT allowed — the canonical link-local address an
	// attacker would target is 169.254.169.254, the AWS/GCP/Azure
	// metadata endpoint that returns IAM credentials. Real LDAP
	// servers don't live on link-local; if an operator has one that
	// does, they can run a reverse proxy in front. 0.0.0.0/multicast
	// stay blocked by the default policy.
	var opts []ldap.DialOpt
	opts = append(opts, ldap.DialWithDialer(safehttp.NewDialer(safehttp.DialPolicy{
		AllowPrivate: true, AllowLoopback: true,
	})))
	if cfg.UseLDAPS || cfg.StartTLS {
		opts = append(opts, ldap.DialWithTLSConfig(ldapTLSConfig(cfg)))
	}
	conn, err := ldap.DialURL(url, opts...)
	if err != nil {
		return nil, err
	}
	if cfg.StartTLS && !cfg.UseLDAPS {
		if err := conn.StartTLS(ldapTLSConfig(cfg)); err != nil {
			conn.Close()
			return nil, fmt.Errorf("starttls: %w", err)
		}
	}
	return conn, nil
}

// ldapTLSConfig is the TLS configuration for LDAPS and StartTLS. ServerName
// is the configured host without its port: the certificate is verified
// against it. StartTLS upgrades an already-open connection (tls.Client), and
// unlike a TLS dial that never fills ServerName in from the address, so
// without it every StartTLS handshake failed ("either ServerName or
// InsecureSkipVerify must be specified") and StartTLS only worked with
// skip_tls_verify on. Each connection gets its own config (crypto/tls may
// cache state on one).
func ldapTLSConfig(cfg settings.LDAPConfig) *tls.Config {
	host := strings.TrimSpace(cfg.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	// #nosec G402 — InsecureSkipVerify is the admin's skip_tls_verify opt-in
	// for self-signed dev directories (documented as a residual risk).
	return &tls.Config{
		ServerName:         host,
		InsecureSkipVerify: cfg.SkipTLSVerify,
		MinVersion:         tls.VersionTLS12,
	}
}
