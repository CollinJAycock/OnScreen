package middleware

import (
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/onscreen/onscreen/internal/api/respond"
)

// CSRFGuard blocks cross-site state-changing requests that ride a browser's
// auth cookie.
//
// The cookie session is protected by SameSite=Lax, but SameSite is scoped to
// the registrable SITE, not the ORIGIN: a sibling subdomain or another port on
// the same host (common on a homelab where several apps share a domain) is
// "same-site" and its script can drive a cookie-authenticated POST. This guard
// closes that by requiring positive proof the request did NOT originate cross-
// site before letting a cookie-authenticated unsafe method through.
//
// It only ever affects requests that (a) use an unsafe method and (b) carry an
// OnScreen auth cookie and (c) do NOT carry an Authorization: Bearer header.
// Native clients authenticate with Bearer (no ambient credential, no CSRF
// surface) and are untouched; safe methods are untouched; unauthenticated
// requests are untouched.
//
// Decision, for a guarded request:
//   - Sec-Fetch-Site is browser-set and unspoofable. same-origin / none → allow;
//     same-site / cross-site → block. This covers essentially all modern browsers.
//   - If Sec-Fetch-Site is absent (very old / non-browser client), fall back to
//     Origin: allow when it matches this server's own origin or a configured
//     allowlist entry, block when it is present and does not.
//   - If neither header is present, allow: a cross-site attacker's browser always
//     sends at least one of them, so their absence means a same-origin or
//     non-browser caller, which SameSite could not have protected against anyway.
//
// Native-app webview origins (the TV apps' `null` / `file://…`, the desktop
// app's `http://tauri.localhost` / `https://tauri.localhost` /
// `tauri://localhost`) get NO exemption here, unlike in CORS: they are foreign
// origins like any other. That costs those apps nothing — they send JSON
// bodies and authenticate with Bearer (the desktop fetches with
// `credentials: 'omit'`), so neither the credential-path check nor the cookie
// gate ever engages for them — and it keeps the guard from trusting `null`,
// which a sandboxed iframe on a hostile site can send.
func CSRFGuard(allowedOrigins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" && o != "*" {
			allowed[strings.ToLower(o)] = true
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Login CSRF runs the other way round: the victim has NO session
			// yet, so the cookie gate below never engages. A cross-site form
			// (enctype=text/plain can carry a JSON-shaped body) posting the
			// ATTACKER's credentials would leave the victim's browser silently
			// signed in to the attacker's account — or, on a fresh install,
			// create the first admin with a password the attacker chose.
			// Browsers can only send such a request without a CORS preflight
			// when the Content-Type is a form/text type, so refusing a
			// cross-origin non-JSON body here closes it while leaving every
			// real client alone (the web, TV and desktop apps send
			// application/json; native clients send no Sec-Fetch-Site/Origin at
			// all).
			if !isSafeMethod(r.Method) && credentialPaths[r.URL.Path] &&
				crossOriginRequest(r, allowed) && !isJSONBody(r) {
				denyCSRF(w, r)
				return
			}
			if isSafeMethod(r.Method) || hasBearer(r) || !hasAuthCookie(r) {
				next.ServeHTTP(w, r)
				return
			}

			switch strings.ToLower(r.Header.Get("Sec-Fetch-Site")) {
			case "same-origin", "none":
				next.ServeHTTP(w, r)
				return
			case "same-site", "cross-site":
				denyCSRF(w, r)
				return
			}

			// No Sec-Fetch-Site — fall back to Origin.
			if origin := r.Header.Get("Origin"); origin != "" {
				if originMatches(origin, r) || allowed[strings.ToLower(strings.TrimRight(origin, "/"))] {
					next.ServeHTTP(w, r)
					return
				}
				denyCSRF(w, r)
				return
			}

			// Neither signal present — a cross-site browser attack would have
			// carried one, so this is same-origin or a non-browser client.
			next.ServeHTTP(w, r)
		})
	}
}

// SameOriginCookieRead refuses a cookie-authenticated request that a browser
// marked as sent from another site or origin (Sec-Fetch-Site same-site or
// cross-site), whatever its method. CSRFGuard lets safe methods through and
// the access cookie is SameSite=Lax, so a top-level cross-site navigation to
// a GET carries an admin's cookie. Mount it on a GET whose handler reaches
// outside the server: GET /fs/browse opens the path it is given, and on
// Windows a UNC path there makes the server authenticate to that SMB host.
//
// Sec-Fetch-Site same-origin or none (typed into the address bar), or absent
// (an old browser or a non-browser client), passes. Bearer and API-key
// requests carry no ambient credential and pass.
func SameOriginCookieRead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, key := presentedAPIKey(r); !key && !hasBearer(r) && hasAuthCookie(r) {
			switch strings.ToLower(r.Header.Get("Sec-Fetch-Site")) {
			case "same-site", "cross-site":
				denyCSRF(w, r)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// credentialPaths are the unauthenticated endpoints that establish a session
// (or, for register on a fresh install, the admin account).
//
// /auth/refresh belongs here: it accepts a refresh token in the body and sets
// the session cookies from it. A cross-site POST carries neither auth cookie
// (onscreen_at is Lax, onscreen_rt Strict), so the cookie gate never ran, and a
// text/plain form holding the ATTACKER's refresh token signed the victim's
// browser into the attacker's account — their watch history, requests and
// linked scrobbler accounts then landed where the attacker could read them.
// Every web-view client (web, desktop, webOS, Tizen, Xbox) refreshes with an
// application/json body; native clients send no Origin / Sec-Fetch-Site.
var credentialPaths = map[string]bool{
	"/api/v1/auth/login":       true,
	"/api/v1/auth/ldap/login":  true,
	"/api/v1/auth/totp/verify": true,
	"/api/v1/auth/register":    true,
	"/api/v1/invites/accept":   true,
	"/api/v1/auth/refresh":     true,
}

// crossOriginRequest reports whether a browser marked the request as coming
// from another origin: Sec-Fetch-Site when present, else a foreign Origin.
func crossOriginRequest(r *http.Request, allowed map[string]bool) bool {
	switch strings.ToLower(r.Header.Get("Sec-Fetch-Site")) {
	case "same-origin", "none":
		return false
	case "same-site", "cross-site":
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	return !originMatches(origin, r) && !allowed[strings.ToLower(strings.TrimRight(origin, "/"))]
}

// CrossOriginBrowserRequest reports whether a browser marked r as sent from a
// page on another origin: Sec-Fetch-Site same-site / cross-site, or, from a
// browser that sends no Sec-Fetch-Site, an Origin that isn't this server's own.
// `Origin: null` (a sandboxed iframe, a file:// page) and file:// origins count
// as foreign, and no configured CORS origin is exempt. A request carrying
// neither header — a non-browser client — is not cross-origin.
//
// First-run registration uses it to refuse a third-party page driving setup
// (see v1.firstRunOriginAllowed).
func CrossOriginBrowserRequest(r *http.Request) bool {
	return crossOriginRequest(r, nil)
}

// isJSONBody reports whether the request declares a JSON body — a type a
// browser will only send cross-origin after a CORS preflight.
func isJSONBody(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && (mt == "application/json" || strings.HasSuffix(mt, "+json"))
}

func isSafeMethod(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	}
	return false
}

func hasBearer(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// hasAuthCookie reports whether the request carries an OnScreen auth cookie —
// the access-token cookie or the refresh cookie (the refresh cookie is
// SameSite=Strict and scoped to /api/v1/auth, but a same-site sibling can still
// send it, so guard it too).
func hasAuthCookie(r *http.Request) bool {
	for _, name := range []string{"onscreen_at", "onscreen_rt"} {
		if c, err := r.Cookie(name); err == nil && c.Value != "" {
			return true
		}
	}
	return false
}

// originMatches reports whether the Origin header names this server's own
// origin, comparing host:port (the scheme a TLS-terminating proxy presents can
// differ from what the app sees, so the host comparison is the reliable part).
//
// A reverse proxy commonly rewrites Host without the port (nginx `$host`), so
// a site published on a non-default port would never match on r.Host alone and
// every cookie write from an old browser would be refused. X-Forwarded-Host
// (first entry) is accepted as the addressed host too: a cross-site page cannot
// add that header to a form post or other preflight-free request, so the only
// value it can carry is the one the proxy set from what the browser addressed.
func originMatches(origin string, r *http.Request) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
		first, _, _ := strings.Cut(fwd, ",")
		return strings.EqualFold(u.Host, strings.TrimSpace(first))
	}
	return false
}

func denyCSRF(w http.ResponseWriter, r *http.Request) {
	respond.Fail(w, r, http.StatusForbidden, "CSRF_BLOCKED", "error.csrfBlocked", nil)
}
