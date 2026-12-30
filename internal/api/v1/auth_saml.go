package v1

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"
	"github.com/google/uuid"
	dsig "github.com/russellhaering/goxmldsig"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/safehttp"
)

// SAMLSettingsReader is the slice of settings.Service the SAML handler
// uses, kept narrow so tests can stub it without importing the full
// service.
type SAMLSettingsReader interface {
	SAML(ctx context.Context) settings.SAMLConfig
}

// SAMLAuthService logs in or provisions a user from a verified SAML
// assertion. Mirrors OIDCAuthService — the two protocols differ in
// transport but both ultimately resolve to "given a verified
// (issuer, subject, email) tuple, hand back a TokenPair."
type SAMLAuthService interface {
	LoginOrCreateSAMLUser(ctx context.Context, profile SAMLProfile) (*TokenPair, error)
}

// SAMLProfile is the subset of assertion attributes the auth service
// needs. Issuer is the IdP's entity ID; Subject is the NameID.
type SAMLProfile struct {
	Issuer    string
	Subject   string
	Email     string
	Username  string
	IsAdmin   bool
	GroupSync bool // whether AdminGroup was configured
}

// SAMLOAuthDB is the DB subset for SAML user provisioning.
type SAMLOAuthDB interface {
	GetUserBySAMLSubject(ctx context.Context, arg gen.GetUserBySAMLSubjectParams) (gen.User, error)
	GetUserByEmail(ctx context.Context, email *string) (gen.User, error)
	LinkSAMLAccount(ctx context.Context, arg gen.LinkSAMLAccountParams) error
	CreateSAMLUser(ctx context.Context, arg gen.CreateSAMLUserParams) (gen.User, error)
	CountUsers(ctx context.Context) (int64, error)
	SetUserAdmin(ctx context.Context, arg gen.SetUserAdminParams) error
	// Needed by syncAdminFromIdP to revoke credentials issued under the old
	// role and to re-read the user the token is minted from.
	BumpSessionEpoch(ctx context.Context, id uuid.UUID) error
	DeleteSessionsForUser(ctx context.Context, userID uuid.UUID) error
	GetUser(ctx context.Context, id uuid.UUID) (gen.User, error)
	// GrantAutoLibrariesToUser inserts library_access rows for every
	// library flagged auto_grant_new_users — called after auto-provisioning
	// a SAML user so they don't land on a barren home page on all-private
	// installs.
	GrantAutoLibrariesToUser(ctx context.Context, userID uuid.UUID) error
}

// ── handler ─────────────────────────────────────────────────────────────────

// SAMLHandler exposes the SAML 2.0 SP endpoints. The IdP config lives
// in DB settings — the handler lazy-loads it on each request and
// rebuilds its samlsp.Middleware when the metadata URL or SP cert
// changes (no restart needed when an admin enables the IdP).
type SAMLHandler struct {
	cfgSrc  SAMLSettingsReader
	svc     SAMLAuthService
	baseURL string
	logger  *slog.Logger
	audit   *audit.Logger // optional; nil disables SSO login audit trail

	// tracker overrides the in-memory RequestTracker built lazily in
	// buildMiddleware. cmd/server installs a Valkey-backed tracker
	// here when running in HA mode so AuthnRequest issued on one
	// instance can be validated by an ACS callback on another. Nil
	// means "use the default in-memory tracker" — fine for
	// single-instance dev / home installs.
	tracker samlsp.RequestTracker

	mu      sync.RWMutex
	cached  settings.SAMLConfig // last-built config (cache key)
	mw      *samlsp.Middleware  // lazily built per-config-change
	idPMeta *saml.EntityDescriptor
	// failed remembers the last failed build for samlBuildFailureTTL, so the
	// anonymous SAML routes don't refetch the IdP's metadata on every hit
	// while the configuration is broken.
	failed *samlBuildFailure
	// builds runs one middleware build (an IdP metadata fetch) per config at
	// a time, outside mu: concurrent requests wait for it instead of each
	// fetching, and requests served from the cache never wait on a fetch.
	builds singleflight.Group
	// now is the clock the failure cache is measured against (tests pin it);
	// nil means time.Now.
	now func() time.Time
}

// samlBuildFailureTTL is how long a failed middleware build is reused before
// the next request tries again. Short, so an admin fixing the IdP sees it
// work within the minute; long enough that a flood of anonymous requests
// costs one metadata fetch per period, not one each.
const samlBuildFailureTTL = 30 * time.Second

// samlBuildFailure is a failed build of the middleware for cfg, at at.
type samlBuildFailure struct {
	cfg settings.SAMLConfig
	err error
	at  time.Time
}

func (h *SAMLHandler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// NewSAMLHandler creates a SAMLHandler. baseURL is the public URL used
// to construct the ACS + metadata endpoints (e.g. "https://onscreen.example.com").
func NewSAMLHandler(cfgSrc SAMLSettingsReader, svc SAMLAuthService, baseURL string, logger *slog.Logger) *SAMLHandler {
	return &SAMLHandler{cfgSrc: cfgSrc, svc: svc, baseURL: baseURL, logger: logger}
}

// WithAudit attaches an audit logger so successful SAML logins are
// recorded. Returns the handler for chaining.
func (h *SAMLHandler) WithAudit(a *audit.Logger) *SAMLHandler {
	h.audit = a
	return h
}

// WithRequestTracker installs a custom samlsp.RequestTracker in place
// of the default in-memory implementation. Used by cmd/server to wire
// the Valkey-backed tracker for HA deployments. Returns the receiver
// so it composes with the existing builder pattern.
func (h *SAMLHandler) WithRequestTracker(t samlsp.RequestTracker) *SAMLHandler {
	h.tracker = t
	return h
}

// Enabled returns whether SAML SSO is configured. UI uses this to
// decide whether to show the "Sign in with SSO" button.
//
// GET /api/v1/auth/saml/enabled
func (h *SAMLHandler) Enabled(w http.ResponseWriter, r *http.Request) {
	cfg := h.cfgSrc.SAML(r.Context())
	respond.Success(w, r, map[string]any{
		"enabled":      cfg.Enabled && cfg.IdPMetadataURL != "",
		"display_name": cfg.DisplayName,
	})
}

// Login starts an SP-initiated SAML SSO flow. The samlsp middleware
// builds the AuthnRequest, signs it with the SP private key, and
// 302-redirects the browser to the IdP's SSO URL.
//
// GET /api/v1/auth/saml
func (h *SAMLHandler) Login(w http.ResponseWriter, r *http.Request) {
	mw, err := h.middleware(r.Context())
	if err != nil {
		h.logger.WarnContext(r.Context(), "saml login: middleware build", "err", err)
		respond.Fail(w, r, http.StatusServiceUnavailable, "SAML_UNCONFIGURED", "error.saml.unconfigured", nil)
		return
	}
	mw.HandleStartAuthFlow(w, r)
}

// ACS receives the IdP's POST-back with the signed SAMLResponse,
// parses + verifies the assertion, derives a SAMLProfile, and hands
// off to the auth service to mint OnScreen session tokens.
//
// POST /api/v1/auth/saml/acs
func (h *SAMLHandler) ACS(w http.ResponseWriter, r *http.Request) {
	mw, err := h.middleware(r.Context())
	if err != nil {
		h.logger.WarnContext(r.Context(), "saml acs: middleware build", "err", err)
		respond.Fail(w, r, http.StatusServiceUnavailable, "SAML_UNCONFIGURED", "error.saml.unconfigured", nil)
		return
	}
	if err := r.ParseForm(); err != nil {
		respond.BadRequest(w, r, "could not parse SAML response")
		return
	}
	// crewjam/saml's ServiceProvider.ParseResponse verifies the IdP
	// signature, the audience, the timestamps, and the destination.
	// Returning a non-nil err means the assertion is untrustworthy
	// (replay, tampered, expired) and we MUST refuse the login.
	//
	// Look up the request ID via the RequestTracker keyed by RelayState
	// (echoed back by the IdP in the form POST). Without this the
	// possibleRequestIDs list is empty and ParseResponse rejects every
	// SP-init response with "InResponseTo does not match expected []".
	//
	// The lookup also enforces the browser binding (bindingSAMLRequestTracker):
	// the POSTing browser must carry the cookie set when THIS sign-in was
	// started, so an assertion minted for someone else's flow can't be
	// completed here (login CSRF). No RelayState → no possible IDs →
	// ParseResponse refuses (IdP-initiated SSO is not enabled).
	var possibleIDs []string
	if relay := r.Form.Get("RelayState"); relay != "" {
		tr, terr := mw.RequestTracker.GetTrackedRequest(r, relay)
		switch {
		case errors.Is(terr, errSAMLBindMissing), errors.Is(terr, errSAMLBindMismatch):
			h.logger.WarnContext(r.Context(), "saml acs: sign-in not started by this browser; refusing",
				"err", terr)
			respond.Fail(w, r, http.StatusUnauthorized, "SAML_INVALID_ASSERTION", "error.saml.invalidAssertion", nil)
			return
		case terr == nil && tr != nil:
			possibleIDs = []string{tr.SAMLRequestID}
		}
	}
	// Refuse response shapes crewjam/saml before v0.6 mishandled
	// (GO-2026-6909: foreign-namespace NameID, missing Subject) and the
	// artifact binding, before the library parses anything. See
	// auth_saml_guard.go.
	if err := checkSAMLResponseShape(r, mw.ServiceProvider.Key); err != nil {
		h.logger.WarnContext(r.Context(), "saml acs: response refused", "err", err)
		respond.Fail(w, r, http.StatusUnauthorized, "SAML_INVALID_ASSERTION", "error.saml.invalidAssertion", nil)
		return
	}
	assertion, err := mw.ServiceProvider.ParseResponse(r, possibleIDs)
	if err != nil {
		// *InvalidResponseError.Error() returns "Authentication failed"
		// by design — it deliberately masks the real reason to avoid
		// leaking attacker-useful info via user-facing channels. Log
		// the PrivateErr (and the raw response when available) server-
		// side so an admin can actually diagnose mismatch IdPs without
		// flying blind.
		var ire *saml.InvalidResponseError
		if errors.As(err, &ire) {
			h.logger.WarnContext(r.Context(), "saml acs: parse response",
				"err", ire.PrivateErr,
				"response_xml", ire.Response,
				"now", ire.Now,
			)
		} else {
			h.logger.WarnContext(r.Context(), "saml acs: parse response", "err", err)
		}
		respond.Fail(w, r, http.StatusUnauthorized, "SAML_INVALID_ASSERTION", "error.saml.invalidAssertion", nil)
		return
	}

	// Stop tracking the request — single-use prevents replay of a
	// captured assertion against the same RelayState. crewjam/saml's
	// own ServeACS does this; we have to mirror it because we call
	// ParseResponse directly. Also clears the binding cookie.
	if relay := r.Form.Get("RelayState"); relay != "" {
		_ = mw.RequestTracker.StopTrackingRequest(w, r, relay)
	}

	cfg := h.cfgSrc.SAML(r.Context())
	profile := buildSAMLProfile(assertion, cfg)
	if profile.Subject == "" {
		respond.Fail(w, r, http.StatusUnauthorized, "SAML_NO_SUBJECT", "error.saml.noSubject", nil)
		return
	}

	// withSSOAudit: if the IdP changed the user's admin flag, the service wipes
	// their sessions and audits that from inside syncAdminFromIdP.
	tokens, err := h.svc.LoginOrCreateSAMLUser(withSSOAudit(r.Context(), h.audit, r), profile)
	if err != nil {
		if errors.Is(err, ErrSSOAccountConflict) {
			respond.Fail(w, r, http.StatusConflict, "SSO_ACCOUNT_CONFLICT", "error.saml.accountConflict", nil)
			return
		}
		h.logger.ErrorContext(r.Context(), "saml acs: login", "err", err)
		respond.InternalError(w, r)
		return
	}

	// Mirror OIDC: set both the access + refresh cookies via the shared
	// helper so the cookie names (onscreen_at / onscreen_rt), path scoping,
	// SameSite mode, and Secure-flag derivation match every other auth
	// path. The earlier hand-rolled cookie used the wrong name and the
	// auth middleware never saw it — SAML logins appeared to succeed but
	// every subsequent request came back unauthenticated. The hand-rolled
	// version also discarded the refresh token, so even with the correct
	// name a SAML user would be evicted after the 1h access TTL.
	setAuthCookies(w, r, tokens)
	if h.audit != nil {
		h.audit.Log(r.Context(), &tokens.UserID, audit.ActionLoginSuccess, tokens.Username,
			map[string]any{"method": "saml"}, audit.ClientIP(r))
	}
	// Marker query param so the SPA's layout knows to bootstrap user info
	// from /api/v1/auth/refresh on first load — without it, the auth gate
	// at every page checks localStorage.onscreen_user, finds nothing
	// (cookies are httpOnly), and bounces to /login.
	http.Redirect(w, r, "/?saml_auth=1", http.StatusFound)
}

// Metadata serves the SP metadata XML the IdP admin uses to register
// OnScreen as a SAML SP. Generated from the cached middleware so the
// SP cert + ACS URL are always in sync with what's actually wired.
//
// GET /api/v1/auth/saml/metadata
func (h *SAMLHandler) Metadata(w http.ResponseWriter, r *http.Request) {
	mw, err := h.middleware(r.Context())
	if err != nil {
		respond.Fail(w, r, http.StatusServiceUnavailable, "SAML_UNCONFIGURED", "error.saml.unconfigured", nil)
		return
	}
	mw.ServeMetadata(w, r)
}

// ── Middleware build ────────────────────────────────────────────────────────

// middleware returns the cached samlsp.Middleware, rebuilding it when
// the persisted config has changed since the last build. The cache
// key is the full SAMLConfig — any field change forces a rebuild,
// which fetches fresh IdP metadata and re-parses the SP cert.
//
// The metadata and login routes are anonymous, so a broken configuration
// (IdP unreachable, metadata invalid) must not turn each hit into an outbound
// fetch: a failed build is reused for samlBuildFailureTTL, concurrent
// requests share one build (singleflight), and the fetch runs outside the
// handler's lock so requests the cache can answer never queue behind it.
func (h *SAMLHandler) middleware(ctx context.Context) (*samlsp.Middleware, error) {
	cfg := h.cfgSrc.SAML(ctx)
	if !cfg.Enabled || cfg.IdPMetadataURL == "" {
		return nil, errors.New("saml: not configured")
	}
	if mw, ok, err := h.cachedMiddleware(cfg); ok {
		return mw, err
	}
	v, err, _ := h.builds.Do(samlConfigKey(cfg), func() (any, error) {
		// A build that finished while this caller waited answers it too.
		if mw, ok, err := h.cachedMiddleware(cfg); ok {
			return mw, err
		}
		// Detached from the caller: the result serves every waiter and is
		// cached, so one client hanging up must not fail (and negatively
		// cache) the build for all of them. The metadata client's own
		// timeout bounds it.
		mw, idpMeta, err := buildSAMLMiddleware(context.WithoutCancel(ctx), cfg, h.baseURL, h.tracker, h.logger)
		h.mu.Lock()
		defer h.mu.Unlock()
		if err != nil {
			h.failed = &samlBuildFailure{cfg: cfg, err: err, at: h.clock()}
			return nil, err
		}
		h.mw, h.cached, h.idPMeta, h.failed = mw, cfg, idpMeta, nil
		return mw, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*samlsp.Middleware), nil
}

// cachedMiddleware answers from the cache: the middleware built for cfg, or
// the error its build failed with less than samlBuildFailureTTL ago. ok is
// false when a build is needed.
func (h *SAMLHandler) cachedMiddleware(cfg settings.SAMLConfig) (mw *samlsp.Middleware, ok bool, err error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if cfg == h.cached && h.mw != nil {
		return h.mw, true, nil
	}
	if f := h.failed; f != nil && f.cfg == cfg && h.clock().Sub(f.at) < samlBuildFailureTTL {
		return nil, true, f.err
	}
	return nil, false, nil
}

// samlConfigKey is the singleflight key for a build of cfg: a digest of the
// whole config, so builds of two different configs (an admin saving while one
// is in flight) don't share a result. A digest because the config carries the
// SP private key.
func samlConfigKey(cfg settings.SAMLConfig) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%#v", cfg)))
	return hex.EncodeToString(sum[:])
}

// buildSAMLMiddleware constructs a samlsp.Middleware from a SAMLConfig
// and the SP base URL. Fetches IdP metadata, parses the SP cert/key,
// and wires the ACS endpoint at /api/v1/auth/saml/acs. The optional
// tracker swaps in a non-default RequestTracker (e.g. the Valkey-
// backed one for HA installs) — pass nil to fall back to the
// memory-tracker default. Either way it is wrapped in the browser-binding
// tracker (see bindingSAMLRequestTracker).
func buildSAMLMiddleware(ctx context.Context, cfg settings.SAMLConfig, baseURL string, tracker samlsp.RequestTracker, logger *slog.Logger) (*samlsp.Middleware, *saml.EntityDescriptor, error) {
	if cfg.SPCertificatePEM == "" || cfg.SPPrivateKeyPEM == "" {
		return nil, nil, errors.New("saml: SP certificate + private key required (auto-generate via SetSAML)")
	}
	keyPair, err := tls.X509KeyPair([]byte(cfg.SPCertificatePEM), []byte(cfg.SPPrivateKeyPEM))
	if err != nil {
		return nil, nil, fmt.Errorf("saml: parse SP keypair: %w", err)
	}
	if len(keyPair.Certificate) == 0 {
		return nil, nil, errors.New("saml: SP keypair contained no certificate")
	}
	leaf, err := x509.ParseCertificate(keyPair.Certificate[0])
	if err != nil {
		return nil, nil, fmt.Errorf("saml: parse SP leaf cert: %w", err)
	}
	keyPair.Leaf = leaf

	rootURL, err := url.Parse(baseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("saml: parse base URL: %w", err)
	}

	idpMeta, err := fetchIdPMetadata(ctx, cfg.IdPMetadataURL)
	if err != nil {
		return nil, nil, fmt.Errorf("saml: fetch IdP metadata: %w", err)
	}

	// The SP keypair comes from admin-supplied settings and is parsed by
	// tls.X509KeyPair, which happily returns ECDSA or Ed25519 keys. A
	// single-value type assertion therefore PANICS on an unauthenticated
	// request whenever an admin uploads a non-RSA keypair — crewjam/saml needs
	// RSA, so the right answer is a clean configuration error, not a 500 from
	// the recover middleware on every SSO attempt.
	rsaKey, ok := keyPair.PrivateKey.(*rsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("saml: SP private key must be RSA, got %T "+
			"(re-upload an RSA keypair under Settings > SSO > SAML)", keyPair.PrivateKey)
	}

	mw, err := samlsp.New(samlsp.Options{
		EntityID:    coalesceString(cfg.EntityID, baseURL+"/api/v1/auth/saml/metadata"),
		URL:         *rootURL,
		Key:         rsaKey,
		Certificate: leaf,
		IDPMetadata: idpMeta,
		// Sign the AuthnRequest so IdPs that require it (Keycloak's
		// default "Client signature required = ON", Okta when configured
		// for "Sign AuthnRequest") accept the flow. Most IdPs reject
		// unsigned AuthnRequests with "Invalid Requester" when this
		// toggle is on; the SP keypair is auto-generated on first enable
		// so admins don't pay any setup cost. Redirect binding signs via
		// the Signature/SigAlg query params; POST binding embeds the
		// signature in the XML — crewjam/saml routes that automatically.
		SignRequest: true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("saml: build middleware: %w", err)
	}
	// Override the middleware's default ACS path so it matches the
	// OnScreen API surface (/api/v1/auth/saml/acs).
	acsURL, _ := url.Parse(baseURL + "/api/v1/auth/saml/acs")
	mw.ServiceProvider.AcsURL = *acsURL
	metaURL, _ := url.Parse(baseURL + "/api/v1/auth/saml/metadata")
	mw.ServiceProvider.MetadataURL = *metaURL
	// Upgrade signature algorithm from samlsp's RSA-SHA1 default to
	// RSA-SHA256. Modern IdPs (Keycloak default, Okta, ADFS post-2019)
	// reject SHA-1 with "Invalid Requester" — and SHA-1 is broadly
	// deprecated for digital signatures regardless. crewjam/saml uses
	// the SP's SignatureMethod field for both binding-direct (POST
	// embedded) and redirect-binding (Signature/SigAlg query param)
	// signing.
	mw.ServiceProvider.SignatureMethod = dsig.RSASHA256SignatureMethod
	// Don't compare the Address in the assertion's SubjectConfirmationData with
	// the client's IP, which crewjam/saml does since v0.6.5. The IdP writes down
	// the address IT saw, and that is often another one for the same browser: an
	// IdP on the LAN with OnScreen reached from outside, IPv4 to one and IPv6 to
	// the other, or a proxy in front of either. The address is optional in SAML,
	// and every such user would be locked out. What ties the assertion to this
	// browser is the binding cookie and InResponseTo (see ACS).
	mw.ServiceProvider.ClientAddress = func(*http.Request) string { return "" }
	// Replace the default cookie-backed RequestTracker with the
	// configured (or default in-memory) one keyed by RelayState. The
	// cookie tracker breaks on local cross-port HTTP testing because
	// Chromium drops SameSite=Lax cookies on the IdP's cross-site
	// POST-back. RelayState is echoed by every IdP and survives the
	// round-trip independent of cookies. See auth_saml_tracker.go
	// for the full reasoning. cmd/server can swap in a Valkey-backed
	// tracker via WithRequestTracker for HA installs (v2.1 Track A
	// item 2); nil falls back to single-instance memory.
	//
	// RelayState alone doesn't tie the sign-in to the browser that started
	// it, so the chosen tracker is wrapped in the binding tracker, which adds
	// a per-browser cookie the ACS must present (login-CSRF defence).
	if tracker == nil {
		tracker = newMemorySAMLRequestTracker()
	}
	mw.RequestTracker = newBindingSAMLRequestTracker(tracker, logger)
	return mw, idpMeta, nil
}

// fetchIdPMetadata GETs the IdP metadata XML and parses it into the
// crewjam EntityDescriptor that samlsp.New consumes. 30 s timeout —
// SAML setups are usually inside a corporate network where the IdP
// is fast, but a flaky link shouldn't hang the OnScreen process.
//
// Routed through safehttp so an admin who pastes a malformed IdP URL
// (or whose admin session is hijacked) can't pivot the metadata fetch
// at a cloud-metadata service. SAML IdPs commonly live inside operator
// networks, so the policy allows RFC1918 + loopback (matching LDAP and
// the OIDC path in auth_oidc.go) while keeping link-local — the
// cloud-metadata range — blocked.
func fetchIdPMetadata(ctx context.Context, idpURL string) (*saml.EntityDescriptor, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, idpURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/xml,text/xml")
	resp, err := samlMetadataClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("idp metadata GET %s: status %d", idpURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 5<<20)) // 5 MB cap
	if err != nil {
		return nil, fmt.Errorf("idp metadata read: %w", err)
	}
	return samlsp.ParseMetadata(body)
}

// samlMetadataClient is the one client every IdP metadata fetch uses, built on
// first use. One client means one connection pool, instead of a fresh
// transport (and its idle connections) per fetch.
var samlMetadataClient = sync.OnceValue(func() *http.Client {
	return safehttp.NewClient(safehttp.DialPolicy{AllowPrivate: true, AllowLoopback: true}, 30*time.Second)
})

// buildSAMLProfile pulls the user attributes out of the assertion
// using the names configured in SAMLConfig (or sensible defaults).
func buildSAMLProfile(assertion *saml.Assertion, cfg settings.SAMLConfig) SAMLProfile {
	p := SAMLProfile{Issuer: assertion.Issuer.Value}
	// A signed assertion may legitimately omit NameID; leave Subject empty so
	// ACS answers SAML_NO_SUBJECT instead of dereferencing nil.
	if assertion.Subject != nil && assertion.Subject.NameID != nil {
		p.Subject = assertion.Subject.NameID.Value
	}

	emailKey := coalesceString(cfg.EmailAttribute,
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress")
	usernameKey := coalesceString(cfg.UsernameAttribute,
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name")

	// GroupSync means "this deployment derives admin from IdP groups", which is
	// a property of the CONFIG, not of the assertion in front of us. It used to
	// be set inside the loop below, only when the groups attribute was present
	// with at least one value — so the two wire encodings of "member of no
	// groups" both left it false and maybeSyncAdmin returned early, silently
	// declining to demote. Removing someone from the admin group therefore had
	// no effect, which is precisely the operation an operator most needs to
	// work. Okta/ADFS/Entra drop a claim whose value set is empty, and the
	// alternative encoding (an empty <AttributeValue/>) is filtered by
	// samlAttrValues, so BOTH normal representations hit the bug.
	//
	// Set from config: an assertion carrying no groups now correctly means "in
	// no groups", which for an admin means demotion.
	p.GroupSync = cfg.GroupsAttribute != "" && cfg.AdminGroup != ""

	for _, stmt := range assertion.AttributeStatements {
		for _, attr := range stmt.Attributes {
			vals := samlAttrValues(attr)
			if len(vals) == 0 {
				continue
			}
			switch attr.Name {
			case emailKey, "email", "mail":
				if p.Email == "" {
					p.Email = vals[0]
				}
			case usernameKey, "username", "preferred_username", "uid":
				if p.Username == "" {
					p.Username = vals[0]
				}
			}
			if cfg.GroupsAttribute != "" && cfg.AdminGroup != "" && attr.Name == cfg.GroupsAttribute {
				for _, g := range vals {
					if g == cfg.AdminGroup {
						p.IsAdmin = true
						break
					}
				}
			}
		}
	}

	// Fallbacks — Subject NameID is often the email when the IdP
	// doesn't emit attributes.
	if p.Email == "" && strings.Contains(p.Subject, "@") {
		p.Email = p.Subject
	}
	if p.Username == "" {
		if p.Email != "" {
			p.Username = strings.SplitN(p.Email, "@", 2)[0]
		} else {
			p.Username = p.Subject
		}
	}
	// Only the JIT create uses it (sign-in finds accounts by issuer +
	// subject, then by email), so sanitising never orphans an account.
	p.Username = ssoUsername(p.Username, p.Subject)
	return p
}

func samlAttrValues(a saml.Attribute) []string {
	out := make([]string, 0, len(a.Values))
	for _, v := range a.Values {
		if v.Value != "" {
			out = append(out, v.Value)
		}
	}
	return out
}

func coalesceString(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// ── Auth service implementation ─────────────────────────────────────────────

type samlAuthService struct {
	db          SAMLOAuthDB
	issueTokens IssueTokenPairFn
	logger      *slog.Logger
	reqDefaults RequestDefaultsReader // new-account auto-approval defaults; nil = off
}

// NewSAMLAuthService creates a SAMLAuthService backed by the given DB
// and token issuer.
func NewSAMLAuthService(db SAMLOAuthDB, issueTokens IssueTokenPairFn, logger *slog.Logger) *samlAuthService {
	return &samlAuthService{db: db, issueTokens: issueTokens, logger: logger}
}

// WithRequestDefaults supplies the admin-set media-request auto-approval
// defaults that JIT-provisioned accounts are created with. Returns the service
// for chaining.
func (s *samlAuthService) WithRequestDefaults(r RequestDefaultsReader) *samlAuthService {
	s.reqDefaults = r
	return s
}

// LoginOrCreateSAMLUser signs in, links or provisions the account for a
// verified SAML assertion — the same three-step flow as OIDC, shared with it
// (loginOrCreateSSOUser): existing SAML link → email match into a stub → JIT
// create. First-ever user becomes admin (parity with local registration), and
// when GroupSync is on the is_admin flag tracks the IdP group.
func (s *samlAuthService) LoginOrCreateSAMLUser(ctx context.Context, p SAMLProfile) (*TokenPair, error) {
	issuer, subject := p.Issuer, p.Subject
	return loginOrCreateSSOUser(ctx, s.db, s.logger, s.issueTokens, s.reqDefaults, ssoLogin{
		protocol:  "saml",
		email:     p.Email,
		isAdmin:   p.IsAdmin,
		groupSync: p.GroupSync,
		username:  p.Username,
		subject:   subject,
		findLinked: func(ctx context.Context) (gen.User, error) {
			return s.db.GetUserBySAMLSubject(ctx, gen.GetUserBySAMLSubjectParams{
				SamlIssuer: &issuer, SamlSubject: &subject,
			})
		},
		link: func(ctx context.Context, userID uuid.UUID, email *string) error {
			return s.db.LinkSAMLAccount(ctx, gen.LinkSAMLAccountParams{
				ID: userID, SamlIssuer: &issuer, SamlSubject: &subject, Email: email,
			})
		},
		create: func(ctx context.Context, username string, isAdmin bool, email *string, autoMovies, autoTV bool) (gen.User, error) {
			return s.db.CreateSAMLUser(ctx, gen.CreateSAMLUserParams{
				Username:          username,
				Email:             email,
				SamlIssuer:        &issuer,
				SamlSubject:       &subject,
				IsAdmin:           isAdmin,
				AutoApproveMovies: autoMovies,
				AutoApproveTv:     autoTV,
			})
		},
	})
}

// ── SP keypair generation ───────────────────────────────────────────────────

// GenerateSPKeyPair creates a fresh RSA-2048 self-signed certificate
// + private key for the SP. Used by the admin endpoint when an
// operator first enables SAML — they don't want to learn openssl
// just to publish their SP metadata.
//
// Returns (certPEM, keyPEM) for storage in SAMLConfig. The cert
// validity is 10 years; rotating the SP cert is an explicit admin
// action, not an auto-renewal, because rotating means re-registering
// at the IdP.
func GenerateSPKeyPair(commonName string) (certPEM, keyPEM string, err error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", fmt.Errorf("generate rsa key: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", fmt.Errorf("generate serial: %w", err)
	}
	tpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tpl, &tpl, &priv.PublicKey, priv)
	if err != nil {
		return "", "", fmt.Errorf("create cert: %w", err)
	}
	certBuf := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyBytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", "", fmt.Errorf("marshal key: %w", err)
	}
	keyBuf := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
	return string(certBuf), string(keyBuf), nil
}
