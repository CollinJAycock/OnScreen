// OnScreen desktop — entry point and IPC commands.
//
// The webview hosts the existing SvelteKit frontend (web/dist).
// Rust handles anything the browser can't:
// - Persistent server-URL + credential storage (tauri-plugin-store)
// - Bit-perfect audio output (future: cpal + WASAPI exclusive /
//   CoreAudio HOG / ALSA hw:)
// - System integration (tray, notifications, OS media controls)

mod audio;
mod dsd;
mod home;
mod now_playing;
mod tls;
mod tv_home;
mod tv_mode;
#[cfg(target_os = "windows")]
mod windows_exclusive;
#[cfg(target_os = "windows")]
mod windows_shared;

use serde::Serialize;
use tauri::{
    menu::{Menu, MenuItem, PredefinedMenuItem},
    tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent},
    webview::PageLoadEvent,
    AppHandle, Emitter, Manager, WebviewWindowBuilder,
};
use std::sync::{
    atomic::{AtomicBool, AtomicU32, Ordering},
    mpsc, Arc, OnceLock,
};
use std::time::Duration;
use tauri_plugin_store::StoreExt;

/// Returned by `get_app_version` so the frontend can branch on
/// `window.__TAURI__` and show a "Native build" badge or surface a
/// version mismatch warning when the wrapper is older than the
/// embedded web bundle.
#[derive(Serialize)]
pub struct AppVersion {
    pub version: &'static str,
    pub tauri: &'static str,
    pub target_os: &'static str,
}

#[tauri::command]
fn get_app_version() -> AppVersion {
    AppVersion {
        version: env!("CARGO_PKG_VERSION"),
        // Bumped via the tauri crate's own version each build — gives
        // ops a quick way to check which Tauri runtime is installed
        // without spelunking the bundle.
        tauri: "2.x",
        target_os: std::env::consts::OS,
    }
}

// Single JSON store file under the platform appdata dir
// (~/AppData/Roaming/com.onscreen.desktop/ on Windows,
// ~/Library/Application Support/com.onscreen.desktop/ on macOS,
// ~/.local/share/com.onscreen.desktop/ on Linux).
//
// One file rather than one per setting because tauri-plugin-store
// writes the whole file on Save — fewer files = fewer writes when
// settings change in bursts.
pub const STORE_FILE: &str = "settings.json";
pub const KEY_SERVER_URL: &str = "server_url";
// Tokens were originally co-located with server_url in the JSON
// store (a single file kept fsync churn low when both changed
// back-to-back in the setup flow). They now live in the OS
// keychain (Windows Credential Manager / macOS Keychain / Linux
// Secret Service) — the JSON store keys are retained read-only
// for one release as a migration fallback so a user upgrading
// from a previous build doesn't have to re-login.
const KEY_ACCESS_TOKEN: &str = "access_token";
const KEY_REFRESH_TOKEN: &str = "refresh_token";
// purpose=asset token. Read-only, 24 h, used in `?token=` on asset
// URLs (artwork / trickplay / subtitles / SSE) where the webview
// can't send an Authorization header. Persisted so a cold start can
// render posters before the first /auth/refresh mints a new one.
const KEY_ASSET_TOKEN: &str = "asset_token";
// The sign-in on the box at home (home.rs) has the same three with this in
// front. Who is signed in and since when isn't secret, and is in the store:
// `user`, `box_user`.
const BOX_PREFIX: &str = "box_";
const KEY_USER: &str = "user";

/// The name of one of the entries above for one of the two servers.
fn entry(slot: home::Slot, key: &str) -> String {
    match slot {
        home::Slot::Main => key.to_string(),
        home::Slot::Box => format!("{BOX_PREFIX}{key}"),
    }
}

// Keychain entry identifiers. Service is the bundle identifier so
// "OnScreen" doesn't collide with another app named OnScreen on a
// shared workstation; account is the credential name (the same
// keys as the legacy store). Linux Secret Service maps these to a
// schema entry's "service" + "username" attributes.
//
// ONSCREEN_KEYCHAIN_SERVICE, read when the app is BUILT (never at run time),
// gives a test build entries of its own: the desktop end-to-end suite
// (clients/desktop/e2e) builds "OnScreen E2E" with it, so signing in and
// uninstalling there never touch a real install's sign-in. Release builds
// don't set it.
const KEYCHAIN_SERVICE: &str = match option_env!("ONSCREEN_KEYCHAIN_SERVICE") {
    Some(service) => service,
    None => "com.onscreen.desktop",
};

/// Read a credential from the OS keychain. Returns None when the
/// entry doesn't exist (NoEntry), which is the normal "first run"
/// path. Other errors (libsecret unavailable, locked keychain) are
/// turned into None too so the caller falls back to the legacy
/// store rather than refusing to launch.
fn keychain_get(account: &str) -> Option<String> {
    let entry = keyring::Entry::new(KEYCHAIN_SERVICE, account).ok()?;
    match entry.get_password() {
        Ok(s) => Some(s),
        Err(keyring::Error::NoEntry) => None,
        Err(e) => {
            eprintln!("keychain: get {account}: {e}");
            None
        }
    }
}

/// Write a credential to the OS keychain. Logs and returns false on
/// failure (e.g. headless Linux without secret-service); the caller
/// then keeps the value in the legacy plaintext store so login
/// still works on degraded platforms.
fn keychain_set(account: &str, value: &str) -> bool {
    match keyring::Entry::new(KEYCHAIN_SERVICE, account) {
        Ok(entry) => match entry.set_password(value) {
            Ok(()) => true,
            Err(e) => {
                eprintln!("keychain: set {account}: {e}");
                false
            }
        },
        Err(e) => {
            eprintln!("keychain: open {account}: {e}");
            false
        }
    }
}

/// Delete a credential. Treats NoEntry as success — the goal is
/// "after this returns, no entry exists for this account." False: the
/// keychain kept it.
fn keychain_clear(account: &str) -> bool {
    let Ok(entry) = keyring::Entry::new(KEYCHAIN_SERVICE, account) else { return true };
    match entry.delete_credential() {
        Ok(()) | Err(keyring::Error::NoEntry) => return true,
        Err(e) => eprintln!("keychain: delete {account}: {e}"),
    }
    // An entry that can't be deleted may still be emptied. Without a keychain
    // (headless Linux) there is none, and nothing was ever stored there.
    entry.set_password("").is_ok()
        || !matches!(entry.get_password(), Ok(_) | Err(keyring::Error::NoStorageAccess(_)))
}

/// `onscreen-desktop --clear-credentials` deletes this user's stored
/// sign-in from the OS keychain and exits without opening a window. The
/// Windows uninstallers run it (the NSIS hook and the MSI custom action
/// under windows/), so uninstalling doesn't leave a 30-day refresh token
/// behind in Credential Manager.
pub const CLEAR_CREDENTIALS_ARG: &str = "--clear-credentials";

/// Whether this run is the uninstallers' credential cleanup: the flag
/// anywhere after the program path (`args` as `std::env::args()` gives it).
pub fn is_clear_credentials_run<I: IntoIterator<Item = String>>(args: I) -> bool {
    args.into_iter().skip(1).any(|a| a == CLEAR_CREDENTIALS_ARG)
}

/// What `--clear-credentials` does: the keychain half of `wipe_tokens`,
/// which needs no running app.
pub fn clear_stored_credentials() {
    for slot in [home::Slot::Main, home::Slot::Box] {
        clear_keychain_of(slot);
    }
}

/// False: some of it is still there.
fn clear_keychain_of(slot: home::Slot) -> bool {
    // All of them, whatever becomes of the first.
    let kept = [KEY_ACCESS_TOKEN, KEY_REFRESH_TOKEN, KEY_ASSET_TOKEN]
        .iter()
        .filter(|key| !keychain_clear(&entry(slot, key)))
        .count();
    kept == 0
}

/// Returns the configured OnScreen server URL, or None when the user
/// hasn't completed the first-run setup. That is the main server's, also
/// while the app plays from the box at home (`home_start` says which of the
/// two a page starts on).
#[tauri::command]
fn get_server_url(app: AppHandle) -> Result<Option<String>, String> {
    let store = app.store(STORE_FILE).map_err(|e| e.to_string())?;
    Ok(store
        .get(KEY_SERVER_URL)
        .and_then(|v| v.as_str().map(String::from)))
}

/// The box at home goes with its main server.
async fn forget_server(app: &AppHandle) -> Result<(), String> {
    with_home(app.clone(), |h| {
        h.sign_out(None);
        h.forget_all();
    })
    .await?;
    if let Some(tv) = app.try_state::<TvHome>() {
        tv.shell.forget_server();
    }
    Ok(())
}

/// Removes the stored server URL so the layout's first-run gate
/// kicks in on the next reload. Symmetric with clear_tokens — the
/// /native/server "Sign out + clear server URL" button uses both
/// to fully reset the client without the user having to delete
/// the appdata file by hand.
#[tauri::command]
async fn clear_server_url(app: AppHandle) -> Result<(), String> {
    forget_server(&app).await?;
    let store = app.store(STORE_FILE).map_err(|e| e.to_string())?;
    store.delete(KEY_SERVER_URL);
    store.save().map_err(|e| e.to_string())?;
    Ok(())
}

/// True when `host` can only be a local-network (or loopback) address:
/// RFC 1918 / CGNAT (Tailscale) / link-local / loopback IPv4, ULA /
/// link-local / loopback IPv6, single-label names and the conventional
/// local suffixes. The same rules as the TV apps' `isLocalNetworkHost`
/// (clients/webos/src/lib/api/client.ts), so every first-party client
/// agrees on which servers plain http:// is acceptable for.
fn is_local_network_host(host: &url::Host<&str>) -> bool {
    match host {
        url::Host::Ipv4(ip) => is_local_ipv4(ip),
        url::Host::Ipv6(ip) => {
            if let Some(v4) = ip.to_ipv4_mapped() {
                return is_local_ipv4(&v4);
            }
            let first = ip.segments()[0];
            ip.is_loopback()
                || (first & 0xfe00) == 0xfc00 // fc00::/7 unique local
                || (first & 0xffc0) == 0xfe80 // fe80::/10 link-local
        }
        url::Host::Domain(d) => {
            let h = d.trim_end_matches('.').to_ascii_lowercase();
            if h.is_empty() {
                return false;
            }
            if h == "localhost" || h.ends_with(".localhost") {
                return true;
            }
            if [".local", ".lan", ".home.arpa", ".internal"]
                .iter()
                .any(|suffix| h.ends_with(suffix))
            {
                return true;
            }
            // Single-label names ("nas", "plexbox") only resolve via local DNS.
            !h.contains('.')
        }
    }
}

fn is_local_ipv4(ip: &std::net::Ipv4Addr) -> bool {
    let [a, b, _, _] = ip.octets();
    a == 10
        || a == 127
        || (a == 172 && (16..=31).contains(&b))
        || (a == 192 && b == 168)
        || (a == 169 && b == 254)
        || (a == 100 && (64..=127).contains(&b))
}

/// "https://…" / "HTTP://…" / "ftp://…": the input names a scheme.
fn has_scheme(s: &str) -> bool {
    match s.find("://") {
        Some(i) if i > 0 => {
            let scheme = &s[..i];
            scheme.starts_with(|c: char| c.is_ascii_alphabetic())
                && scheme
                    .chars()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, '+' | '-' | '.'))
        }
        _ => false,
    }
}

/// The acceptance rules for a server URL with an explicit scheme. Shared by
/// `set_server_url`, `resolve_server_input` and `probe_server_url`, so what
/// the setup screen tries can never disagree with what the save accepts.
/// Returns the normalised string that gets persisted (lower-case scheme and
/// host, default port and trailing slash dropped) plus its parsed form.
///
/// Plain http:// is accepted for local-network hosts only — the usual
/// self-hosted `http://192.168.1.50:7070` — in release and debug builds
/// alike. To anything else it is refused: the password and the 30-day
/// refresh token ride this URL, and over cleartext across the internet
/// they're readable on every hop.
fn parse_server_url(url: &str) -> Result<(String, url::Url), String> {
    let trimmed = url.trim();
    if trimmed.is_empty() {
        return Err("Enter your OnScreen server's address.".into());
    }
    if !has_scheme(trimmed) {
        return Err(format!(
            "The server address must start with https:// or http:// (got {trimmed:?})."
        ));
    }
    let parsed = url::Url::parse(trimmed)
        .map_err(|e| format!("{trimmed:?} isn't a valid server address ({e})."))?;
    let host = match parsed.host() {
        Some(h) if !matches!(h, url::Host::Domain("")) => h,
        _ => return Err(format!("{trimmed:?} has no host name or IP address.")),
    };
    match parsed.scheme() {
        "https" => {}
        "http" => {
            if !is_local_network_host(&host) {
                return Err(format!(
                    "OnScreen only connects over plain http:// to servers on your local network, \
                     and {host} isn't one — your password would cross the internet unencrypted. \
                     Use the server's https:// address, or its local IP address \
                     (for example http://192.168.1.50:7070)."
                ));
            }
        }
        other => {
            return Err(format!(
                "Unsupported address type {other}:// — the server address must start with \
                 https:// or http://."
            ))
        }
    }
    if !parsed.username().is_empty() || parsed.password().is_some() {
        return Err(
            "Leave the user name and password out of the server address — you sign in on the next screen."
                .into(),
        );
    }
    if parsed.query().is_some() || parsed.fragment().is_some() {
        return Err("The server address can't contain ? or #.".into());
    }
    let normalised = parsed.as_str().trim_end_matches('/').to_string();
    Ok((normalised, parsed))
}

/// One URL the setup screen should try for what the user typed.
#[derive(Serialize, Debug, PartialEq, Eq)]
pub struct ServerCandidate {
    /// Normalised server URL, as `set_server_url` would store it.
    pub url: String,
    /// Plain http:// — the UI flags the connection as unencrypted.
    pub cleartext: bool,
    /// The host is on the local network (loopback, RFC 1918, .local, …).
    pub local: bool,
}

/// Turns what the user typed into the server URL(s) to try, in order.
///
/// - With a scheme: exactly that URL, under `parse_server_url`'s rules (an
///   explicit https:// is never retried over http://).
/// - Without one ("onscreen.example.com", "10.0.0.66:7070", "nas:7070"):
///   https:// first, then http:// — the http:// fallback only for
///   local-network hosts, the same order as the TV apps' setup screens.
fn server_url_candidates(input: &str) -> Result<Vec<ServerCandidate>, String> {
    let typed = input.trim();
    if typed.is_empty() {
        return Err("Enter your OnScreen server's address.".into());
    }
    let candidate = |s: &str| {
        parse_server_url(s).map(|(url, parsed)| ServerCandidate {
            cleartext: parsed.scheme() == "http",
            local: parsed.host().is_some_and(|h| is_local_network_host(&h)),
            url,
        })
    };
    if has_scheme(typed) {
        return candidate(typed).map(|c| vec![c]);
    }
    // "http:/host", "https:host": a scheme with the slashes mistyped.
    let lower = typed.to_ascii_lowercase();
    if lower.starts_with("http:") || lower.starts_with("https:") {
        return Err(format!(
            "Check the address {typed:?} — it should look like https://onscreen.example.com or 192.168.1.50:7070."
        ));
    }
    let typed = typed.trim_end_matches('/');
    let https = candidate(&format!("https://{typed}")).map_err(|_| {
        format!(
            "{typed:?} isn't a valid server address — it should look like \
             https://onscreen.example.com or 192.168.1.50:7070."
        )
    })?;
    let mut out = vec![https];
    // Refused for public hosts by parse_server_url — https:// only, then.
    if let Ok(http) = candidate(&format!("http://{typed}")) {
        out.push(http);
    }
    Ok(out)
}

/// The URLs the setup screen should try for what the user typed, or a
/// user-facing reason the input can't be a server address. Persists
/// nothing. The webview probes each candidate itself (that is the request
/// path the app will actually use — CORS, certificates and all) and saves
/// the first that answers with `set_server_url`.
#[tauri::command]
fn resolve_server_input(input: String) -> Result<Vec<ServerCandidate>, String> {
    server_url_candidates(&input)
}

/// What a reachable OnScreen server says about itself.
#[derive(Serialize, Debug)]
pub struct ServerProbe {
    /// The URL that answered (an http:// URL that redirected to https://
    /// on the same host comes back as the https:// one).
    pub url: String,
    pub name: String,
    pub version: String,
}

/// Rust-side reachability check, used by the setup screen to explain WHY
/// the webview couldn't reach a server: a webview `fetch` failure is an
/// opaque "Failed to fetch", whether the host is down, the certificate is
/// bad or the server's CORS policy refused the app's origin. This request
/// isn't subject to CORS, so "Rust reached it, the webview didn't" means
/// the server is up but doesn't allow the app's origin.
///
/// Only URLs `parse_server_url` accepts are probed; the request is an
/// unauthenticated GET of the public capabilities endpoint, follows at most
/// one same-host http:// → https:// redirect, and returns nothing but the
/// server's name and version.
#[tauri::command]
async fn probe_server_url(url: String) -> Result<ServerProbe, String> {
    let (base, _) = parse_server_url(&url)?;
    tauri::async_runtime::spawn_blocking(move || probe_server_blocking(&base, true))
        .await
        .map_err(|e| format!("server check failed: {e}"))?
}

fn probe_server_blocking(base: &str, allow_upgrade: bool) -> Result<ServerProbe, String> {
    use std::time::Duration;
    let agent = tls::agent_builder()
        .max_redirects(0)
        .timeout_connect(Some(Duration::from_secs(5)))
        .timeout_global(Some(Duration::from_secs(10)))
        .build()
        .new_agent();
    let endpoint = format!("{base}/api/v1/system/capabilities");
    let resp = match agent.get(&endpoint).call() {
        Ok(r) => r,
        Err(ureq::Error::StatusCode(code)) => {
            return Err(format!(
                "{base} answered with HTTP {code} — is this an OnScreen server's address?"
            ))
        }
        Err(e) => {
            let loopback = url::Url::parse(base)
                .ok()
                .and_then(|u| u.host().map(|h| is_loopback_host(&h)))
                .unwrap_or(false);
            return Err(format!("{base}: {}", describe_request_error(&e, loopback)));
        }
    };
    if resp.status().is_redirection() {
        let location = resp
            .headers()
            .get("Location")
            .and_then(|v| v.to_str().ok())
            .unwrap_or("")
            .to_string();
        if allow_upgrade {
            if let Some(upgraded) = https_upgrade_of(&endpoint, &location) {
                return probe_server_blocking(&upgraded, false);
            }
        }
        return Err(format!("{base} redirected to {location:?} — enter that address instead."));
    }
    let body = resp
        .into_body()
        .read_to_string()
        .map_err(|e| format!("{base}: reading the reply failed: {e}"))?;
    let json: serde_json::Value = serde_json::from_str(&body).map_err(|_| {
        format!("{base} answered, but not like an OnScreen server — check the address and port.")
    })?;
    let server = json
        .get("data")
        .and_then(|d| d.get("server"))
        .filter(|s| s.is_object())
        .ok_or_else(|| {
            format!("{base} answered, but not like an OnScreen server — check the address and port.")
        })?;
    let field = |k: &str| server.get(k).and_then(|v| v.as_str()).unwrap_or("").to_string();
    Ok(ServerProbe {
        url: base.to_string(),
        name: field("name"),
        version: field("version"),
    })
}

/// The https:// server URL to adopt when probing `base` over http:// was
/// answered with a redirect to https:// on the SAME host (a reverse proxy
/// forcing TLS). Never a downgrade, never another host.
fn https_upgrade_of(endpoint: &str, location: &str) -> Option<String> {
    let from = url::Url::parse(endpoint).ok()?;
    if from.scheme() != "http" {
        return None;
    }
    let to = from.join(location).ok()?;
    if to.scheme() != "https" || to.host_str() != from.host_str() {
        return None;
    }
    // Keep any path prefix the server lives under (reverse-proxy subpath).
    let suffix = "/api/v1/system/capabilities";
    let to_path = to.path().strip_suffix(suffix)?;
    let mut upgraded = to.clone();
    upgraded.set_path(to_path);
    upgraded.set_query(None);
    upgraded.set_fragment(None);
    let (normalised, _) = parse_server_url(upgraded.as_str()).ok()?;
    Some(normalised)
}

/// This machine: `localhost` (and `*.localhost`), 127.0.0.0/8 and ::1.
fn is_loopback_host(host: &url::Host<&str>) -> bool {
    match host {
        url::Host::Domain(d) => {
            let d = d.to_ascii_lowercase();
            d == "localhost" || d.ends_with(".localhost")
        }
        url::Host::Ipv4(ip) => ip.is_loopback(),
        url::Host::Ipv6(ip) => ip.is_loopback(),
    }
}

/// Why a request got no HTTP answer, in the terms the setup screen explains.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Unreached {
    Dns,
    Tls,
    Refused,
    ConnectTimedOut,
    NoAnswerInTime,
    Closed,
    Other,
}

fn classify_request_error(e: &ureq::Error) -> Unreached {
    use ureq::{Error, Timeout};
    match e {
        Error::HostNotFound => Unreached::Dns,
        Error::Tls(_) | Error::Pem(_) | Error::Rustls(_) => Unreached::Tls,
        Error::ConnectionFailed => Unreached::Refused,
        Error::Timeout(Timeout::Resolve | Timeout::Connect) => Unreached::ConnectTimedOut,
        Error::Timeout(_) => Unreached::NoAnswerInTime,
        Error::Io(io) => classify_io_error(io),
        _ => Unreached::Other,
    }
}

fn classify_io_error(io: &std::io::Error) -> Unreached {
    use std::io::ErrorKind;
    // A failed TLS handshake (bad or expired certificate, https:// to a
    // plain-HTTP port) comes out of rustls as an io::Error carrying the
    // rustls::Error.
    if io.get_ref().is_some_and(|inner| inner.is::<rustls::Error>()) {
        return Unreached::Tls;
    }
    if is_dns_failure(io) {
        return Unreached::Dns;
    }
    match io.kind() {
        ErrorKind::ConnectionRefused => Unreached::Refused,
        ErrorKind::TimedOut => Unreached::NoAnswerInTime,
        // Something accepted the connection and closed it without a reply:
        // e.g. a stopped container's port mapping, or a proxy whose
        // upstream is down.
        ErrorKind::UnexpectedEof | ErrorKind::ConnectionReset | ErrorKind::ConnectionAborted => {
            Unreached::Closed
        }
        _ => Unreached::Other,
    }
}

/// ureq hands a failed host-name lookup back as the system resolver's own
/// io::Error: Winsock's WSAHOST_NOT_FOUND family on Windows, and std's
/// "failed to lookup address information" (getaddrinfo) elsewhere.
fn is_dns_failure(io: &std::io::Error) -> bool {
    // WSAHOST_NOT_FOUND, WSATRY_AGAIN, WSANO_RECOVERY, WSANO_DATA.
    if cfg!(windows) && matches!(io.raw_os_error(), Some(11001..=11004)) {
        return true;
    }
    io.to_string().contains("failed to lookup address information")
}

/// The setup screen's text for a server check that got no HTTP answer.
/// `loopback` is whether the address is this machine.
fn describe_request_error(e: &ureq::Error, loopback: bool) -> String {
    match classify_request_error(e) {
        Unreached::Dns => "the host name couldn't be found (DNS lookup failed).".into(),
        Unreached::Tls => format!("a secure (https://) connection couldn't be set up ({e})."),
        // A failed connect to this machine means nothing listens on the
        // port. It can surface as a time-out: `localhost` is both ::1 and
        // 127.0.0.1, Windows takes about 2 s to report each one refused,
        // and the two together can outlast the connect time-out.
        Unreached::Refused | Unreached::ConnectTimedOut if loopback => {
            "nothing is listening on that port on this computer — is the server running, and is the port right?".into()
        }
        Unreached::ConnectTimedOut => {
            "the connection timed out — is the server running, and is the port right?".into()
        }
        Unreached::Refused => {
            "the connection was refused — is the server running, and is the port right?".into()
        }
        Unreached::NoAnswerInTime => "the server didn't answer in time.".into(),
        Unreached::Closed => {
            "the connection closed before the server answered — is the server running, and is the port right?".into()
        }
        Unreached::Other => e.to_string(),
    }
}

/// Persists the server URL the setup screen tested, under the same rules as
/// `resolve_server_input` (this is the authoritative check: the webview has
/// no store permission, so it can't write `settings.json` around it).
#[tauri::command]
async fn set_server_url(app: AppHandle, url: String) -> Result<(), String> {
    let (normalised, parsed) = parse_server_url(&url)?;
    let store = app.store(STORE_FILE).map_err(|e| e.to_string())?;
    // Tokens are bound to the server that issued them. When the origin
    // changes, drop them BEFORE persisting the new URL so the old
    // server's access/refresh tokens are never sent to the new host (a
    // mistyped or malicious server would otherwise harvest a 30-day
    // refresh token for the old one on the first /auth/refresh). Same
    // origin (e.g. only a trailing path/slash changed) keeps the session.
    let prev_origin = store
        .get(KEY_SERVER_URL)
        .and_then(|v| v.as_str().and_then(|s| url::Url::parse(s).ok()))
        .map(|u| u.origin());
    if prev_origin.as_ref() != Some(&parsed.origin()) {
        forget_server(&app).await?;
        wipe_tokens(&app)?;
    }
    store.set(KEY_SERVER_URL, normalised);
    store.save().map_err(|e| e.to_string())?;
    if let Some(tv) = app.try_state::<TvHome>() {
        tv.choosing.store(false, Ordering::SeqCst);
    }
    Ok(())
}

/// Tokens stored together so the frontend can hydrate the bearer
/// header + the refresh path in a single IPC round-trip on startup.
/// Both fields are Option so a partially-completed setup (URL set,
/// not yet logged in) doesn't trip a deserialise error.
#[derive(Serialize, Default)]
pub struct StoredTokens {
    pub access_token: Option<String>,
    pub refresh_token: Option<String>,
    pub asset_token: Option<String>,
}

/// The tokens for the server at `server` (the page's API base), which is where
/// the page sends them: none for one that isn't the main server or the box in
/// use. It isn't asked for "the one that is shown", since what the page and
/// home.rs take for that may differ for a moment.
#[tauri::command]
fn get_tokens(app: AppHandle, server: String) -> Result<StoredTokens, String> {
    if app.try_state::<TvHome>().is_some_and(|tv| tv.choosing.load(Ordering::SeqCst)) {
        return Ok(StoredTokens::default()); // see Home::start_on_main
    }
    match app.state::<AppHome>().slot_of(&server) {
        Some(slot) => read_tokens(&app, slot),
        None => Ok(StoredTokens::default()),
    }
}

/// Reads tokens from the OS keychain. Falls through to the legacy
/// JSON store on first launch after upgrading (one-shot migration)
/// or when the keychain is unavailable (headless Linux without
/// secret-service). On a successful migration, the values move into
/// the keychain and the store entries are wiped — subsequent reads
/// hit the keychain directly.
fn read_tokens(app: &AppHandle, slot: home::Slot) -> Result<StoredTokens, String> {
    let key_access = entry(slot, KEY_ACCESS_TOKEN);
    let key_refresh = entry(slot, KEY_REFRESH_TOKEN);
    let key_asset = entry(slot, KEY_ASSET_TOKEN);
    let access_kc = keychain_get(&key_access);
    let refresh_kc = keychain_get(&key_refresh);
    let asset_kc = keychain_get(&key_asset);
    if access_kc.is_some() || refresh_kc.is_some() {
        return Ok(StoredTokens {
            access_token: access_kc,
            refresh_token: refresh_kc,
            asset_token: asset_kc,
        });
    }
    // Legacy fallback: tokens may be in the plaintext store from a
    // pre-keychain install. Read them, migrate to the keychain, and
    // wipe the store entries. Failures during migration leave the
    // store entries intact so the next run tries again.
    let store = app.store(STORE_FILE).map_err(|e| e.to_string())?;
    let access_store = store
        .get(&key_access)
        .and_then(|v| v.as_str().map(String::from));
    let refresh_store = store
        .get(&key_refresh)
        .and_then(|v| v.as_str().map(String::from));
    let asset_store = store
        .get(&key_asset)
        .and_then(|v| v.as_str().map(String::from));
    if access_store.is_none() && refresh_store.is_none() {
        return Ok(StoredTokens::default());
    }
    let migrated_access = match access_store.as_deref() {
        Some(a) => keychain_set(&key_access, a),
        None => true, // nothing to migrate counts as success
    };
    let migrated_refresh = match refresh_store.as_deref() {
        Some(r) => keychain_set(&key_refresh, r),
        None => true,
    };
    let migrated_asset = match asset_store.as_deref() {
        Some(a) => keychain_set(&key_asset, a),
        None => true,
    };
    // Migrated, or keychain unavailable and the user has NOT opted into
    // plaintext storage: either way the on-disk plaintext copy goes.
    // The values are returned below, so this session still works.
    if (migrated_access && migrated_refresh && migrated_asset) || !plaintext_tokens_opted_in() {
        store.delete(&key_access);
        store.delete(&key_refresh);
        store.delete(&key_asset);
        let _ = store.save();
    }
    Ok(StoredTokens {
        access_token: access_store,
        refresh_token: refresh_store,
        asset_token: asset_store,
    })
}

/// New tokens from the server at `server` (the page's API base): a sign-in
/// there, or a renewal. `user` is whom they are for. The page may be about to
/// change to the other server, so it is the address that says which of the two
/// they belong to, not which one is shown.
#[tauri::command]
async fn set_tokens(
    app: AppHandle,
    access: String,
    refresh: String,
    asset: String,
    user: Option<home::User>,
    server: String,
) {
    let sign_in = home::SignIn { access, refresh, asset, user, at: home::now_ms() };
    app.state::<AppHome>().keep_from(&server, &sign_in);
}

/// Writes tokens to the OS keychain, with the legacy JSON store as
/// a degraded-platform fallback. On platforms where the keychain
/// works, the store is wiped on every set so we never have a stale
/// plaintext copy of a rotated refresh token sitting on disk.
fn store_tokens(app: &AppHandle, slot: home::Slot, access: String, refresh: String, asset: String) -> Result<(), String> {
    let key_access = entry(slot, KEY_ACCESS_TOKEN);
    let key_refresh = entry(slot, KEY_REFRESH_TOKEN);
    let key_asset = entry(slot, KEY_ASSET_TOKEN);
    let kc_access_ok = keychain_set(&key_access, &access);
    let kc_refresh_ok = keychain_set(&key_refresh, &refresh);
    // The asset token is optional (empty when talking to a pre-asset-
    // token server). Treat empty as "nothing to store, success" so a
    // missing asset token doesn't trip the keychain-degraded path.
    let kc_asset_ok = asset.is_empty() || keychain_set(&key_asset, &asset);
    let store = app.store(STORE_FILE).map_err(|e| e.to_string())?;
    if kc_access_ok && kc_refresh_ok && kc_asset_ok {
        // All landed in the keychain — strip any legacy entries.
        store.delete(&key_access);
        store.delete(&key_refresh);
        store.delete(&key_asset);
        store.save().map_err(|e| e.to_string())?;
    } else {
        // Keychain partially or fully unavailable (headless Linux
        // without Secret Service, sandboxed mac builds without keychain
        // entitlements). Previously the missing values were written
        // SILENTLY in plaintext to `appdata/settings.json` — a 30-day
        // refresh token in a file that backups / sync pick up, and
        // nothing in the UI ever told the user. Now the default is to
        // NOT persist them: the in-memory session keeps working, the
        // user signs in again next launch. Operators who accept the
        // on-disk risk can opt back in with
        // ONSCREEN_ALLOW_PLAINTEXT_TOKENS=1 (file is chmod 0600 on Unix).
        let allow_plaintext = plaintext_tokens_opted_in();
        for (ok, key, value) in [
            (kc_access_ok, &key_access, access),
            (kc_refresh_ok, &key_refresh, refresh),
            (kc_asset_ok, &key_asset, asset),
        ] {
            if !ok && allow_plaintext {
                store.set(key, value);
            } else {
                // Never leave a stale plaintext copy of a rotated token.
                store.delete(key);
                if !ok {
                    // Drop any older keychain copy too: it's a rotated
                    // (server-revoked) token and would hydrate a dead
                    // session next launch.
                    keychain_clear(key);
                }
            }
        }
        store.save().map_err(|e| e.to_string())?;
        if allow_plaintext {
            restrict_store_permissions(app, STORE_FILE);
        }
        eprintln!(
            "auth: keychain unavailable (access_ok={kc_access_ok} refresh_ok={kc_refresh_ok} asset_ok={kc_asset_ok}) — {}",
            if allow_plaintext {
                "credentials cached PLAINTEXT in settings store (ONSCREEN_ALLOW_PLAINTEXT_TOKENS=1)"
            } else {
                "credentials NOT persisted; sign-in will be required next launch"
            }
        );
        let _ = app.emit(
            "auth:keychain-degraded",
            serde_json::json!({
                "access_ok": kc_access_ok,
                "refresh_ok": kc_refresh_ok,
                "asset_ok": kc_asset_ok,
                "plaintext": allow_plaintext,
            }),
        );
        notify_keychain_degraded(app, allow_plaintext);
    }
    Ok(())
}

/// Opt-in for the old behaviour of caching tokens in the plaintext
/// settings store when the OS keychain is unavailable.
fn plaintext_tokens_opted_in() -> bool {
    matches!(
        std::env::var("ONSCREEN_ALLOW_PLAINTEXT_TOKENS").as_deref(),
        Ok("1") | Ok("true")
    )
}

/// Best-effort chmod 0600 on a store file when it holds
/// plaintext credentials, so other local users can't read them.
/// tauri-plugin-store resolves relative store paths against the app
/// data dir. No-op on Windows (per-user profile ACLs already apply).
fn restrict_store_permissions(app: &AppHandle, file: &str) {
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        if let Ok(dir) = app.path().app_data_dir() {
            let p = dir.join(file);
            if let Err(e) = std::fs::set_permissions(&p, std::fs::Permissions::from_mode(0o600)) {
                eprintln!("auth: chmod 0600 {}: {e}", p.display());
            }
        }
    }
    #[cfg(not(unix))]
    let _ = (app, file);
}

/// Surfaces keychain degradation to the user instead of failing
/// silently: a one-shot OS notification per process. The
/// `auth:keychain-degraded` event alone was invisible — nothing in the
/// web bundle listens for it — whereas a notification needs no
/// frontend change.
fn notify_keychain_degraded(app: &AppHandle, plaintext: bool) {
    use std::sync::atomic::{AtomicBool, Ordering};
    use tauri_plugin_notification::NotificationExt;
    static NOTIFIED: AtomicBool = AtomicBool::new(false);

    if NOTIFIED.swap(true, Ordering::SeqCst) {
        return;
    }
    let body = if plaintext {
        "The system keychain is unavailable, so your sign-in is stored UNENCRYPTED in the OnScreen settings file."
    } else {
        "The system keychain is unavailable, so OnScreen can't remember your sign-in. You'll need to sign in again next time you open the app."
    };
    if let Err(e) = app
        .notification()
        .builder()
        .title("OnScreen: secure credential storage unavailable")
        .body(body)
        .show()
    {
        eprintln!("auth: keychain-degraded notification failed: {e}");
    }
}

/// The main server doesn't know the sign-in any more. The one on the box at
/// home goes with it.
#[tauri::command]
fn clear_tokens(app: AppHandle) -> Result<(), String> {
    app.state::<AppHome>().drop_sign_ins();
    wipe_tokens(&app)
}

/// Signed out in TV mode, and the sign-in is still on the disk.
fn notify_sign_in_kept(app: &AppHandle) {
    use tauri_plugin_notification::NotificationExt;
    let _ = app
        .notification()
        .builder()
        .title("OnScreen: signed out, but not removed")
        .body("Your sign-in couldn't be deleted from this device. Delete the app's data to remove it.")
        .show();
}

/// Wipes tokens from both the keychain and the legacy store so a
/// logout doesn't leave a stranded copy in either place.
fn wipe_tokens(app: &AppHandle) -> Result<(), String> {
    let [main, at_home] = [home::Slot::Main, home::Slot::Box].map(|slot| wipe_tokens_of(app, slot));
    main.and(at_home)
}

fn wipe_tokens_of(app: &AppHandle, slot: home::Slot) -> Result<(), String> {
    let gone = clear_keychain_of(slot);
    let store = app.store(STORE_FILE).map_err(|e| e.to_string())?;
    for key in [KEY_ACCESS_TOKEN, KEY_REFRESH_TOKEN, KEY_ASSET_TOKEN, KEY_USER] {
        store.delete(entry(slot, key));
    }
    store.save().map_err(|e| e.to_string())?;
    if gone { Ok(()) } else { Err("The system's keychain didn't let go of the sign-in.".into()) }
}

// ── The box at home (home.rs) ───────────────────────────────────────────────

/// Where the desktop UI's two sign-ins are: the keychain, as before there were
/// two, and the settings store for the rest.
pub struct AppVault(AppHandle);

/// The one that the commands below use.
pub type AppHome = home::Home<AppVault>;

/// What the store has beside a sign-in's tokens.
#[derive(Serialize, serde::Deserialize)]
struct KeptUser {
    #[serde(flatten)]
    user: Option<home::User>,
    at: u64,
}

impl home::Vault for AppVault {
    fn main_server(&self) -> Option<String> {
        get_server_url(self.0.clone()).ok().flatten()
    }

    fn sign_in(&self, slot: home::Slot) -> Option<home::SignIn> {
        let tokens = read_tokens(&self.0, slot).ok()?;
        let kept: Option<KeptUser> = self.note(&entry(slot, KEY_USER)).and_then(|v| serde_json::from_value(v).ok());
        Some(home::SignIn {
            access: tokens.access_token.filter(|t| !t.is_empty())?,
            refresh: tokens.refresh_token.unwrap_or_default(),
            asset: tokens.asset_token.unwrap_or_default(),
            at: kept.as_ref().map(|k| k.at).unwrap_or(0),
            user: kept.and_then(|k| k.user),
        })
    }

    fn keep(&self, slot: home::Slot, sign_in: Option<&home::SignIn>) {
        let done = match sign_in {
            Some(s) => {
                let user = serde_json::to_value(KeptUser { user: s.user.clone(), at: s.at }).ok();
                self.set_note(&entry(slot, KEY_USER), user);
                store_tokens(&self.0, slot, s.access.clone(), s.refresh.clone(), s.asset.clone())
            }
            None => wipe_tokens_of(&self.0, slot),
        };
        if let Err(e) = done {
            eprintln!("auth: keep a sign-in: {e}");
        }
    }

    fn note(&self, name: &str) -> Option<serde_json::Value> {
        self.0.store(STORE_FILE).ok()?.get(name)
    }

    fn set_note(&self, name: &str, value: Option<serde_json::Value>) {
        write_note(&self.0, STORE_FILE, name, value);
    }
}

/// False: it isn't on the disk.
fn write_note(app: &AppHandle, file: &str, name: &str, value: Option<serde_json::Value>) -> bool {
    let Ok(store) = app.store(file) else { return false };
    match value {
        Some(v) => store.set(name, v),
        None => {
            store.delete(name);
        }
    }
    store.save().is_ok()
}

/// Runs something of home.rs that asks a server: off the main thread, which
/// draws the window.
async fn with_home<T: Send + 'static>(
    app: AppHandle,
    f: impl FnOnce(&AppHome) -> T + Send + 'static,
) -> Result<T, String> {
    tauri::async_runtime::spawn_blocking(move || f(&app.state::<AppHome>()))
        .await
        .map_err(|e| format!("home: {e}"))
}

/// A page starts: on which server, and as whom. Takes up to a second and a
/// half when a box at home is known and doesn't answer, and no time without
/// one.
#[tauri::command]
async fn home_start(app: AppHandle) -> Result<home::Start, String> {
    // In TV mode it is the TV app that uses the box.
    let tv = app.try_state::<TvHome>().map(|tv| tv.choosing.load(Ordering::SeqCst));
    with_home(app, move |h| match tv {
        Some(choosing) => h.start_on_main(choosing),
        None => h.start(),
    })
    .await
}

/// Is there a box at home, and can it be used? `homes` is what the main server
/// answered to the page (GET /outposts/home); null while the page shows the
/// box, and then the main server is asked here.
#[tauri::command]
async fn home_look(app: AppHandle, homes: Option<Vec<home::HomeAnswer>>) -> Result<home::Look, String> {
    if app.try_state::<TvHome>().is_some() {
        return Ok(home::Look::default());
    }
    with_home(app, move |h| match homes {
        Some(homes) => h.look(homes),
        None => h.look_from_box(),
    })
    .await
}

/// What `home_check` found.
#[derive(Serialize, Default)]
struct HomeCheck {
    /// "box" or "main": change to that now; null: stay.
    to: Option<&'static str>,
    /// The box can be used, and the main server is there as well: change when
    /// the user is on Home.
    later: bool,
}

/// The server that is shown gave no answer (`silent`), or it is time to look
/// for the box. `heard`: whether the page got an answer from the main server
/// when it asked that once more.
#[tauri::command]
async fn home_check(app: AppHandle, silent: bool, heard: Option<bool>) -> Result<HomeCheck, String> {
    if app.try_state::<TvHome>().is_some() {
        // The TV app does that, once it is shown. This is the desktop UI, and
        // it is there because the app couldn't tell whether the server is.
        match heard {
            Some(false) => tauri::async_runtime::spawn_blocking(move || tv_without_main(&app)).await.map_err(|e| e.to_string())?,
            Some(true) => app.state::<TvHome>().shell.main_is_heard(),
            None => {}
        }
        return Ok(HomeCheck::default());
    }
    with_home(app, move |h| {
        let c = h.check(silent, heard);
        let to = c.to.map(|to| if to == home::Slot::Box { "box" } else { "main" });
        HomeCheck { to, later: c.later }
    })
    .await
}

/// There is a box at home, whoever is signed in there, or nobody.
#[tauri::command]
fn home_known(app: AppHandle) -> bool {
    app.try_state::<TvHome>().is_none() && app.state::<AppHome>().known_box().is_some()
}

/// Whether the box that the page shows is still what is at its address: asked
/// before the page sends anything with a token there (web/src/lib/home.ts).
#[tauri::command]
async fn home_proven(app: AppHandle, wait_ms: u64) -> Result<bool, String> {
    with_home(app, move |h| h.proves_now(Duration::from_millis(wait_ms.min(30_000)))).await
}

/// Start over on the other server: the page reloads right after this. `why`
/// is set when it leaves the box because of the box: "refused" (it doesn't
/// know the sign-in any more) or "unusable" (the page gets no answer).
#[tauri::command]
async fn home_change(app: AppHandle, to_box: bool, why: Option<String>) -> Result<(), String> {
    if app.try_state::<TvHome>().is_some() {
        return Err("in TV mode the TV app uses the box".into());
    }
    with_home(app, move |h| {
        match why.as_deref() {
            Some("refused") => {
                h.leave_refused();
                return Ok(());
            }
            Some("unusable") => h.avoid_box(),
            _ => {}
        }
        h.change(if to_box { home::Slot::Box } else { home::Slot::Main }).map_err(String::from)
    })
    .await?
}

/// The user signed out: on both servers. The page has ended its session on the
/// one that it shows, at `server`. An error: the sign-in is still stored on
/// this computer, and the page says so.
#[tauri::command]
async fn sign_out(app: AppHandle, server: String) -> Result<(), String> {
    let handle = app.clone();
    with_home(app, move |h| h.sign_out(h.slot_of(&server))).await?;
    wipe_tokens(&handle)
}

/// Downloads a URL to a user-chosen file path. Shows a native save-as
/// dialog (default filename = `suggested_filename`); on confirm,
/// streams the HTTP response body to disk via ureq and returns the
/// chosen path. User-cancelled dialogs return `Ok(None)` so the
/// frontend can distinguish between "they backed out" and a real
/// error.
///
/// `bearer_token` is optional: web downloads on the OnScreen server
/// authenticate via the per-file stream token in the URL query
/// string, so callers leave it empty. The argument exists for the
/// future case where a download URL needs an Authorization header
/// instead.
#[tauri::command]
async fn download_to_file(
    app: AppHandle,
    url: String,
    suggested_filename: String,
    bearer_token: Option<String>,
) -> Result<Option<String>, String> {
    use std::io::{BufWriter, Read, Write};
    use tauri_plugin_dialog::DialogExt;

    // Same-origin gate as the audio engine: a download URL + bearer come from the
    // webview, so a compromised/MITM'd frontend could otherwise drive this host
    // HTTP client at any host with an attacker-chosen Authorization header (SSRF +
    // token exfil). Reject anything that isn't the configured server BEFORE we
    // prompt or fetch.
    crate::audio::enforce_url_origin(&app, &url)?;

    // The dialog API is callback-based; bridge to async with a
    // oneshot so we can `await` the user's choice. Cancel arrives as
    // None. Tauri re-exports tokio's async primitives so we don't
    // need to pull tokio in as a direct dependency.
    let (tx, mut rx) = tauri::async_runtime::channel::<Option<tauri_plugin_dialog::FilePath>>(1);
    let dialog_tx = tx.clone();
    app.dialog()
        .file()
        .set_file_name(&suggested_filename)
        .save_file(move |path| {
            // The async closure can't await — fire-and-forget the
            // send; the receiver below treats a closed channel as
            // user-cancelled.
            let _ = dialog_tx.blocking_send(path);
        });
    let chosen = match rx.recv().await {
        Some(Some(p)) => p,
        Some(None) | None => return Ok(None),
    };

    // FilePath -> std::path::PathBuf. Reject non-FS paths (e.g.
    // mobile content:// URIs) — the desktop wrapper only ever sees
    // a filesystem path on the platforms we ship.
    let dst_path = chosen
        .into_path()
        .map_err(|e| format!("save dialog returned non-filesystem path: {e}"))?;

    // ureq is blocking, so do the download on a worker thread to
    // avoid pinning the Tauri main async runtime while a multi-GB
    // movie streams. spawn_blocking is the standard idiom for
    // "blocking I/O inside an async command".
    let dst_clone = dst_path.clone();
    tauri::async_runtime::spawn_blocking(move || -> Result<(), String> {
        // No redirects: the URL was origin-checked above, but a 30x could bounce
        // the request (and its bearer) to another host. Fail fast instead.
        let agent = tls::agent_builder().max_redirects(0).build().new_agent();
        let mut req = agent.get(&url);
        if let Some(token) = bearer_token.as_ref() {
            if !token.is_empty() {
                req = req.header("Authorization", format!("Bearer {token}"));
            }
        }
        let resp = req.call().map_err(|e| format!("download request failed: {e}"))?;
        if resp.status() != 200 {
            return Err(format!("download HTTP status {}", resp.status().as_u16()));
        }
        // into_reader has no size cap (read_to_string's is 10 MB); a film
        // is many GB.
        let mut reader = resp.into_body().into_reader();
        let f = std::fs::File::create(&dst_clone)
            .map_err(|e| format!("create {}: {e}", dst_clone.display()))?;
        let mut writer = BufWriter::new(f);
        // 1 MiB copy buffer — large enough that fread/fwrite syscall
        // overhead is amortised on multi-GB downloads, small enough
        // that a torn write never holds more than a frame's worth.
        let mut buf = vec![0u8; 1 << 20];
        loop {
            let n = reader.read(&mut buf).map_err(|e| format!("read: {e}"))?;
            if n == 0 {
                break;
            }
            writer.write_all(&buf[..n]).map_err(|e| format!("write: {e}"))?;
        }
        writer.flush().map_err(|e| format!("flush: {e}"))?;
        Ok(())
    })
    .await
    .map_err(|e| format!("download task panicked: {e}"))??;

    Ok(Some(dst_path.to_string_lossy().into_owned()))
}

/// Native OK/Cancel confirmation for the webview's guarded actions
/// (deletes, revokes, …). Resolves `true` only when the user pressed OK.
///
/// The webview can't use window.confirm: tauri-plugin-dialog's init
/// script replaces it with an async invoke of `plugin:dialog|confirm`,
/// so it returns a Promise (always truthy) and `if (!confirm(…)) return`
/// never stops anything — and the webview isn't granted that plugin
/// command anyway. This app command shows the dialog through the
/// plugin's Rust API instead, which needs no capability.
///
/// Parented to the calling window so it is modal: the page can't be
/// clicked again while the question is up.
#[tauri::command]
async fn confirm_dialog(window: tauri::WebviewWindow, message: String) -> bool {
    use tauri_plugin_dialog::{DialogExt, MessageDialogButtons, MessageDialogKind};

    // Callback-based like the save dialog above. If the dialog never
    // shows, the sender is dropped and recv() yields None: fail closed.
    let (tx, mut rx) = tauri::async_runtime::channel::<bool>(1);
    window
        .dialog()
        .message(message)
        .title("OnScreen")
        .kind(MessageDialogKind::Warning)
        .buttons(MessageDialogButtons::OkCancel)
        .parent(&window)
        .show(move |ok| {
            let _ = tx.blocking_send(ok);
        });
    rx.recv().await.unwrap_or(false)
}

// ── The box at home, for the TV app (tv_home.rs) ─────────────────────────────

/// Where TV mode keeps what it knows about the box, and the two sign-ins. A
/// file and not the keychain, which gaming mode on a Steam Deck doesn't have.
/// The TV app keeps its own sign-in in the web view's storage, which is a file
/// beside this one.
const TV_STORE_FILE: &str = "tv-home.json";
/// A page of the box that says nothing in this time isn't one that can be used.
const TV_HELLO_WAIT: Duration = Duration::from_secs(15);
/// When the main server is asked while the box's page is shown: after its
/// first screen, and from then on now and again.
const TV_FIRST_LOOK: Duration = Duration::from_secs(3);
const TV_NEXT_LOOK: Duration = Duration::from_secs(6 * 60 * 60);

struct TvVault(AppHandle);

impl home::Vault for TvVault {
    fn main_server(&self) -> Option<String> {
        get_server_url(self.0.clone()).ok().flatten()
    }

    fn sign_in(&self, slot: home::Slot) -> Option<home::SignIn> {
        let kept = self.note(&entry(slot, "sign_in"))?;
        home::SignIn::from_pair(&kept, kept["at"].as_u64().unwrap_or(0))
    }

    fn keep(&self, slot: home::Slot, sign_in: Option<&home::SignIn>) {
        let kept = sign_in.map(|s| {
            let mut pair = s.to_pair();
            pair["at"] = s.at.into();
            pair
        });
        let gone = kept.is_none();
        if !write_note(&self.0, TV_STORE_FILE, &entry(slot, "sign_in"), kept) && gone {
            // A full disk, say. A file can be deleted all the same.
            let file = self.0.path().app_data_dir().map(|d| d.join(TV_STORE_FILE)).unwrap_or_default();
            if let Err(e) = std::fs::remove_file(&file) {
                if e.kind() != std::io::ErrorKind::NotFound {
                    eprintln!("tv mode: the sign-in is still in {}: {e}", file.display());
                    notify_sign_in_kept(&self.0);
                }
            }
        }
        restrict_store_permissions(&self.0, TV_STORE_FILE);
    }

    fn note(&self, name: &str) -> Option<serde_json::Value> {
        self.0.store(TV_STORE_FILE).ok()?.get(name)
    }

    fn set_note(&self, name: &str, value: Option<serde_json::Value>) {
        write_note(&self.0, TV_STORE_FILE, name, value);
    }
}

/// TV mode's side of the TV app's page. Only managed in TV mode.
pub struct TvHome {
    shell: tv_home::TvShell<TvVault>,
    /// What the page said, for the one thread that acts on it in order.
    said: mpsc::Sender<(u32, serde_json::Value)>,
    device: &'static str,
    /// The local web UI, which is what there is to show without a server.
    local: Arc<OnceLock<url::Url>>,
    /// Counts the TV app's pages, and which of them said hello.
    page: AtomicU32,
    hello: AtomicU32,
    /// The TV app asked for another server, and none was entered yet.
    choosing: AtomicBool,
}

impl TvHome {
    /// The origin of the server whose page is shown.
    fn origin(&self) -> Option<String> {
        let server = url::Url::parse(&self.shell.home.active_server()?).ok()?;
        Some(server.origin().ascii_serialization())
    }

    /// The TV app of the server that is in use now.
    fn url(&self) -> Option<url::Url> {
        tv_mode::tvapp_url(&self.shell.home.active_server()?, self.device, &self.shell.page_params())
    }

    fn on_box(&self) -> bool {
        self.shell.home.active() == home::Slot::Box
    }
}

fn manage_tv_home(app: &AppHandle, local: Arc<OnceLock<url::Url>>) {
    let (said, hear) = mpsc::channel::<(u32, serde_json::Value)>();
    app.manage(TvHome {
        shell: tv_home::TvShell::new(home::Home::new(TvVault(app.clone()), tv_device_name()), tv_mode::has_tv_app),
        said,
        device: tv_mode::device_name(&|k| std::env::var(k).ok()),
        local,
        page: AtomicU32::new(0),
        hello: AtomicU32::new(0),
        choosing: AtomicBool::new(false),
    });
    let app = app.clone();
    std::thread::spawn(move || {
        for (page, m) in hear {
            let tv = app.state::<TvHome>();
            if tv.page.load(Ordering::SeqCst) == page {
                tv.shell.hear(&m);
            }
            if tv_home::TvShell::<TvVault>::takes_long(&m) {
                let app = app.clone();
                std::thread::spawn(move || tv_handle(&app, page, &m));
            } else {
                tv_handle(&app, page, &m);
            }
        }
    });
}

/// What the box's page calls this device: "Steam Deck (steamdeck)".
fn tv_device_name() -> String {
    let named = home::device_name();
    match tv_mode::device_name(&|k| std::env::var(k).ok()) {
        "" => named,
        model => format!("{model}, {named}"),
    }
}

/// The page has something to say (onscreen-shell://home).
fn tv_listen(app: &AppHandle) {
    let (Some(tv), Some(win)) = (app.try_state::<TvHome>(), app.get_webview_window("main")) else { return };
    let Some(origin) = tv.origin() else { return };
    let (said, page) = (tv.said.clone(), tv.page.load(Ordering::SeqCst));
    let done = win.eval_with_callback(tv_home::take_script(&origin), move |result| {
        if let Ok(serde_json::Value::Array(all)) = serde_json::from_str(&result) {
            for m in all {
                let _ = said.send((page, m));
            }
        }
    });
    if let Err(e) = done {
        eprintln!("tv mode: asking the page failed: {e}");
    }
}

/// `page` is the one that said it. Another one may be shown by now, or the
/// server screen: that isn't replaced on the word of the old one. A sign-out
/// counts, though: it was of both servers.
fn tv_handle(app: &AppHandle, page: u32, m: &serde_json::Value) {
    let tv = app.state::<TvHome>();
    if tv.page.load(Ordering::SeqCst) != page {
        if m["op"] == "signedOut" && m["rejected"] != true {
            tv.shell.signed_out_late();
        }
        return;
    }
    if m["op"] == "hello" {
        let again = tv.hello.swap(page, Ordering::SeqCst) == page; // a reload of it
        if tv.on_box() && !again {
            tv_look_now_and_again(app, page);
        }
    }
    let acts = tv.shell.answer(m);
    let stays = acts.is_empty();
    tv_act(app, page, acts);
    if m["look"] == true && stays && tv.on_box() {
        tv_act(app, page, tv.shell.look_from_box());
    }
}

/// The desktop UI got no answer from the main server: the box, if it is there.
fn tv_without_main(app: &AppHandle) {
    let (tv, Some(win)) = (app.state::<TvHome>(), app.get_webview_window("main")) else { return };
    let page = tv.page.load(Ordering::SeqCst);
    if tv.choosing.load(Ordering::SeqCst) || !tv.shell.main_is_silent() {
        return;
    }
    let local = |u: &url::Url| tv.local.get().is_some_and(|l| tv_mode::hand_over(u, l));
    if tv.page.load(Ordering::SeqCst) == page && win.url().is_ok_and(|now| local(&now)) {
        if let Some(target) = tv.url() {
            tv_open(app, &win, target);
        }
    }
}

/// While this page of the box is shown.
fn tv_look_now_and_again(app: &AppHandle, page: u32) {
    let app = app.clone();
    std::thread::spawn(move || {
        let tv = app.state::<TvHome>();
        let mut wait = TV_FIRST_LOOK;
        loop {
            std::thread::sleep(wait);
            if tv.page.load(Ordering::SeqCst) != page || !tv.on_box() {
                return;
            }
            tv_act(&app, page, tv.shell.look_from_box());
            wait = TV_NEXT_LOOK;
        }
    });
}

fn tv_act(app: &AppHandle, page: u32, acts: Vec<tv_home::Act>) {
    let (tv, Some(win)) = (app.state::<TvHome>(), app.get_webview_window("main")) else { return };
    for act in acts {
        if tv.page.load(Ordering::SeqCst) != page {
            return;
        }
        match act {
            tv_home::Act::Say(what) => {
                if let Some(origin) = tv.origin() {
                    let _ = win.eval(tv_home::say_script(&origin, &what));
                }
            }
            // At once: the page is ready for it, and nothing plays there now.
            tv_home::Act::Go(_) => {
                if let Some(target) = tv.url() {
                    tv_open(app, &win, target);
                }
            }
            // It says that it can't connect, and has a "Try again".
            tv_home::Act::Local => {
                if let Some(local) = tv.local.get() {
                    tv.page.fetch_add(1, Ordering::SeqCst);
                    let _ = win.navigate(local.clone());
                }
            }
        }
    }
}

/// Loads the TV app of the server in use. If that is the box and its page says
/// nothing, it's back to the main server.
fn tv_open(app: &AppHandle, win: &tauri::WebviewWindow, target: url::Url) {
    let tv = app.state::<TvHome>();
    let page = tv.page.fetch_add(1, Ordering::SeqCst) + 1;
    if let Err(e) = win.navigate(target) {
        eprintln!("tv mode: opening the TV app failed: {e}");
    }
    if !tv.on_box() {
        return;
    }
    let app = app.clone();
    std::thread::spawn(move || {
        std::thread::sleep(TV_HELLO_WAIT);
        let tv = app.state::<TvHome>();
        if tv.page.load(Ordering::SeqCst) == page && tv.hello.load(Ordering::SeqCst) != page {
            eprintln!("tv mode: the box's TV app says nothing; back to the main server");
            tv_act(&app, page, tv.shell.unusable());
        }
    });
}

/// Whether a new-window request (`target="_blank"`, window.open()) goes to
/// the default browser: web pages only. Anything else — file:, javascript:,
/// the TV app's shell scheme, custom protocols — is never handed to the OS.
fn opens_in_browser(url: &url::Url) -> bool {
    matches!(url.scheme(), "http" | "https")
}

/// Whether the close button hides `label`'s window to the tray instead of
/// quitting: only the main window, and only while there is a tray to bring
/// it back from (TV mode has none).
#[cfg_attr(not(target_os = "windows"), allow(dead_code))]
fn hides_on_close(label: &str, has_tray: bool) -> bool {
    label == "main" && has_tray
}

/// Builds the "main" window from its tauri.conf.json entry (which has
/// "create": false), with the TV app's shell requests wired up and, in TV
/// mode, full screen with the local web UI handed over to the TV app
/// (tv_mode.rs).
fn build_main_window(app: &tauri::App, tv: bool) -> Result<(), Box<dyn std::error::Error>> {
    let config = app
        .config()
        .app
        .windows
        .iter()
        .find(|w| w.label == "main")
        .cloned()
        .ok_or("tauri.conf.json has no \"main\" window")?;
    // The local web UI's own URL (tauri://localhost, http://tauri.localhost
    // on Windows, the dev server under `tauri dev`): the first page the
    // window loads, recorded in TV mode's page-load hook. (Right after
    // build() the window's URL is still about:blank.)
    let local: Arc<OnceLock<url::Url>> = Arc::new(OnceLock::new());

    /// Whatever page comes next.
    fn new_page(win: &tauri::WebviewWindow) {
        audio::stop_for_new_page();
        if let Some(Err(e)) = win.try_state::<now_playing::NowPlayingState>().map(|s| now_playing::clear(&s)) {
            eprintln!("{e}");
        }
    }

    let nav_app = app.handle().clone();
    let nav_local = local.clone();
    let mut builder = WebviewWindowBuilder::from_config(app, &config)?.on_navigation(move |url| {
        if url.scheme() != tv_mode::SHELL_SCHEME {
            return true;
        }
        // Acted on after the webview's navigation callback returns.
        match tv_mode::shell_request(url) {
            Some(tv_mode::ShellRequest::Exit) => {
                let app = nav_app.clone();
                std::thread::spawn(move || app.exit(0));
            }
            Some(tv_mode::ShellRequest::Home) => {
                let app = nav_app.clone();
                std::thread::spawn(move || tv_listen(&app));
            }
            Some(tv_mode::ShellRequest::ChangeServer) => {
                if let Some(target) = nav_local.get().and_then(|l| l.join("native/server").ok()) {
                    let app = nav_app.clone();
                    std::thread::spawn(move || {
                        if let Some(tv) = app.try_state::<TvHome>() {
                            // Whatever its page still says isn't acted on.
                            tv.page.fetch_add(1, Ordering::SeqCst);
                            tv.choosing.store(true, Ordering::SeqCst);
                            tv.shell.forget_server();
                        }
                        if let Some(win) = app.get_webview_window("main") {
                            let _ = win.navigate(target);
                        }
                    });
                }
            }
            None => eprintln!("tv mode: unknown shell request {url}"),
        }
        false
    })
    // `target="_blank"` links and window.open(): web pages open in the
    // user's browser. Without a handler the webview drops the request, so
    // links such as the API-key pages in Settings did nothing. No other
    // scheme (file:, custom protocols) is handed to the OS.
    .on_new_window(|url, _features| {
        if opens_in_browser(&url) {
            if let Err(e) = open::that_detached(url.as_str()) {
                eprintln!("open {url}: {e}");
            }
        }
        tauri::webview::NewWindowResponse::Deny
    });

    if tv {
        manage_tv_home(app.handle(), local.clone());
        let load_app = app.handle().clone();
        let load_local = local.clone();
        builder = builder.fullscreen(true).on_page_load(move |win, payload| {
            if payload.event() == PageLoadEvent::Started {
                new_page(&win);
            }
            if payload.url().scheme() != "about" {
                let _ = load_local.set(payload.url().clone());
            }
            if payload.event() != PageLoadEvent::Finished {
                return;
            }
            let Some(local) = load_local.get() else { return };
            if !tv_mode::hand_over(payload.url(), local) {
                return;
            }
            if !matches!(get_server_url(load_app.clone()), Ok(Some(_))) {
                return;
            }
            let local = local.clone();
            let app = load_app.clone();
            // Probe off the main thread; hand over only if the user is
            // still on a local page that may be handed over when it answers.
            std::thread::spawn(move || {
                let tv = app.state::<TvHome>();
                // The box, if one is known and answers within a second and a
                // half; otherwise the main server.
                tv.shell.decide();
                let Some(target) = tv.url() else { return };
                // A router's page says 200 as well, while the internet is down.
                let there = || tv.on_box() || tv.shell.home.main_state() == home::MainServer::There;
                if !(there() && tv_mode::tvapp_answers(&target)) {
                    eprintln!("tv mode: the server's TV app doesn't answer; keeping the desktop UI");
                    return;
                }
                if win.url().is_ok_and(|now| tv_mode::hand_over(&now, &local)) {
                    tv_open(&app, &win, target);
                }
            });
        });
    }

    if !tv {
        builder = builder.on_page_load(|win, payload| {
            if payload.event() == PageLoadEvent::Started {
                new_page(&win);
            }
        });
    }

    builder.build()?;
    Ok(())
}

/// Brings the main window forward — used by the tray icon's left-click,
/// the "Show OnScreen" menu item and a second launch. Shows and
/// unminimises before focusing, so it recovers a window hidden to the tray
/// or minimized. Errors are ignored: the worst case is the user has to
/// click the tray icon instead.
fn focus_main_window(app: &AppHandle) {
    if let Some(win) = app.get_webview_window("main") {
        let _ = win.unminimize();
        let _ = win.show();
        let _ = win.set_focus();
    }
}

/// Store key: the "still running in the tray" notification was shown.
#[cfg(target_os = "windows")]
const KEY_TRAY_HINT_SHOWN: &str = "close_to_tray_hint_shown";

/// Windows: the close button hides OnScreen to the tray instead of
/// quitting, so music keeps playing and the tray's transport controls stay
/// reachable; Quit OnScreen in the tray menu exits, and launching the app
/// again brings the window back (single-instance plugin). Only while the
/// tray exists: TV mode has none, and there the close button still quits.
#[cfg(target_os = "windows")]
fn close_to_tray(window: &tauri::Window, api: &tauri::CloseRequestApi) {
    let app = window.app_handle();
    if !hides_on_close(window.label(), app.tray_by_id("main").is_some()) {
        return;
    }
    api.prevent_close();
    let _ = window.hide();
    // A video in the player would otherwise keep playing with no window to
    // stop it from; the web UI pauses it. Music carries on.
    let _ = app.emit("close-to-tray", ());
    notify_close_to_tray_once(app);
}

/// The first time the window hides to the tray, says so: otherwise the app
/// looks closed while music keeps playing.
#[cfg(target_os = "windows")]
fn notify_close_to_tray_once(app: &AppHandle) {
    use tauri_plugin_notification::NotificationExt;
    let Ok(store) = app.store(STORE_FILE) else { return };
    if store.get(KEY_TRAY_HINT_SHOWN).and_then(|v| v.as_bool()) == Some(true) {
        return;
    }
    store.set(KEY_TRAY_HINT_SHOWN, true);
    let _ = store.save();
    if let Err(e) = app
        .notification()
        .builder()
        .title("OnScreen is still running")
        .body("It's in the notification area, so music keeps playing. To quit, right-click its icon and choose Quit OnScreen.")
        .show()
    {
        eprintln!("close to tray: notification failed: {e}");
    }
}

#[cfg_attr(mobile, tauri::mobile_entry_point)]
pub fn run() {
    tauri::Builder::default()
        // First plugin, as the plugin requires: launching OnScreen while
        // it's already running (the Start-menu shortcut again, or after the
        // window was closed to the tray) brings the running copy to the
        // front instead of starting a second one with its own window, tray
        // icon and audio engine.
        .plugin(tauri_plugin_single_instance::init(|app, _argv, _cwd| focus_main_window(app)))
        // Persistent key/value store — used to hold the OnScreen
        // server URL the user picked at first launch and (later)
        // any locally-cached preferences. Backed by JSON in the
        // platform appdata dir, so it survives reinstalls and is
        // backupable like any other config file.
        .plugin(tauri_plugin_store::Builder::new().build())
        // OS notifications — surfaces "Now playing X by Y" to the
        // notification shell when a new track starts. Frontend
        // gates this behind a user pref so it doesn't spam during
        // album playback.
        .plugin(tauri_plugin_notification::init())
        // Native dialogs, driven from Rust only: the save-as dialog
        // behind the watch page's Download button (the webview's
        // <a download> doesn't fire the OS save flow on its own) and
        // the OK/Cancel box behind `confirm_dialog`.
        .plugin(tauri_plugin_dialog::init())
        // Keyboard media keys (Play/Pause, Next, Previous, Stop) come in
        // through the OS media controls in now_playing.rs: Windows routes
        // them to the active SMTC session and Linux desktops to the active
        // MPRIS player, so they reach OnScreen while it's the one playing
        // and other players otherwise. They used to be registered as global
        // hotkeys as well, which on Windows took them away from every other
        // app (Spotify, a browser tab) for as long as OnScreen was open,
        // even idle.
        .on_window_event(|window, event| {
            #[cfg(target_os = "windows")]
            if let tauri::WindowEvent::CloseRequested { api, .. } = event {
                close_to_tray(window, api);
            }
            #[cfg(not(target_os = "windows"))]
            let _ = (window, event);
        })
        .setup(|app| {
            // The main window, built here rather than from tauri.conf.json
            // ("create": false) so it can take the TV app's shell requests
            // and, in TV mode (tv_mode.rs: Steam Deck gaming mode), start
            // full screen and hand the local web UI over to the TV app.
            let tv = tv_mode::detect(&|k| std::env::var(k).ok(), &std::env::args().collect::<Vec<_>>());
            // Before the window: its page asks for this at once.
            app.manage(AppHome::new(AppVault(app.handle().clone()), home::device_name()));
            // The music engine's requests, which it repeats by itself.
            let asks = app.handle().clone();
            audio::ask_before_requests(move |url| asks.state::<AppHome>().may_ask(url));
            build_main_window(app, tv)?;

            // No tray in TV mode: gamescope has no panel to show one, and
            // the controller is the only input there anyway.
            if !tv {
                // System tray: keeps the app reachable while the window is
                // closed (on Windows the close button hides to the tray —
                // close_to_tray — and Quit OnScreen here exits; elsewhere
                // it quits). Menu items emit the same `media-key` event the
                // OS media controls do (now_playing.rs), so the
                // AudioPlayer's listener handles both paths uniformly.
                let show_item = MenuItem::with_id(app, "show", "Show OnScreen", true, None::<&str>)?;
                // Escape hatch to the server setting from any screen (the setup
                // wizard and error pages have no sidebar link to it).
                let server_item =
                    MenuItem::with_id(app, "server", "Change server…", true, None::<&str>)?;
                let play_item = MenuItem::with_id(app, "play-pause", "Play / Pause", true, None::<&str>)?;
                let next_item = MenuItem::with_id(app, "next", "Next", true, None::<&str>)?;
                let prev_item = MenuItem::with_id(app, "previous", "Previous", true, None::<&str>)?;
                let sep = PredefinedMenuItem::separator(app)?;
                let quit_item = MenuItem::with_id(app, "quit", "Quit OnScreen", true, None::<&str>)?;
                let menu = Menu::with_items(
                    app,
                    &[
                        &show_item,
                        &server_item,
                        &sep,
                        &play_item,
                        &next_item,
                        &prev_item,
                        &sep,
                        &quit_item,
                    ],
                )?;
                let _tray = TrayIconBuilder::with_id("main")
                    .tooltip("OnScreen")
                    .icon(app.default_window_icon().cloned().unwrap_or_else(|| {
                        // No app icon configured — Tauri builds a 1x1
                        // transparent PNG by default. The tray will
                        // still be present, just blank.
                        tauri::image::Image::new_owned(vec![0u8; 4], 1, 1)
                    }))
                    .menu(&menu)
                    .on_menu_event(|app, event| match event.id.as_ref() {
                        "show" => focus_main_window(app),
                        "server" => {
                            focus_main_window(app);
                            let _ = app.emit("open-server-settings", ());
                        }
                        "play-pause" | "next" | "previous" => {
                            let _ = app.emit("media-key", event.id.as_ref());
                        }
                        "quit" => app.exit(0),
                        _ => {}
                    })
                    .on_tray_icon_event(|tray, event| {
                        // Left-click brings the window to the front.
                        // Right-click is reserved for the OS menu (the
                        // tray plugin handles that automatically).
                        if let TrayIconEvent::Click {
                            button: MouseButton::Left,
                            button_state: MouseButtonState::Up,
                            ..
                        } = event
                        {
                            focus_main_window(tray.app_handle());
                        }
                    })
                    .build(app)?;
            }

            // OS now-playing widget. Builds once at setup-time, after
            // the main window exists (Windows needs its HWND). Failure
            // is non-fatal — the manage() call still installs the
            // empty NowPlayingState so the frontend's commands no-op
            // gracefully on a headless container or a Linux box
            // without a session bus.
            app.manage(now_playing::NowPlayingState::default());
            if let Err(e) = now_playing::init(app.handle()) {
                eprintln!("now-playing widget: init failed: {e}");
            }
            Ok(())
        })
        .invoke_handler(tauri::generate_handler![
            get_app_version,
            get_server_url,
            resolve_server_input,
            probe_server_url,
            set_server_url,
            clear_server_url,
            get_tokens,
            set_tokens,
            clear_tokens,
            sign_out,
            home_start,
            home_look,
            home_check,
            home_known,
            home_proven,
            home_change,
            download_to_file,
            confirm_dialog,
            audio::list_audio_devices,
            audio::play_test_tone,
            audio::stop_audio,
            audio::audio_play_url,
            audio::audio_preload_url,
            audio::audio_seek,
            audio::audio_state,
            audio::audio_sounds,
            audio::audio_pause,
            audio::audio_resume,
            audio::replay_gain_set_mode,
            audio::replay_gain_set_preamp,
            audio::audio_set_exclusive_mode,
            audio::audio_set_volume,
            audio::audio_get_exclusive_mode,
            audio::audio_set_dsd_dop,
            audio::audio_get_dsd_dop,
            audio::audio_get_active_backend,
            audio::audio_get_output_is_bluetooth,
            audio::audio_set_bluetooth_override,
            now_playing::now_playing_set_metadata,
            now_playing::now_playing_set_playback,
            now_playing::now_playing_clear,
        ])
        .build(tauri::generate_context!())
        .expect("error while running OnScreen desktop")
        .run(|app, event| {
            // Not in the middle of renewing a sign-in: with the answer lost,
            // the token that is left is of no use any more.
            if matches!(event, tauri::RunEvent::ExitRequested { .. } | tauri::RunEvent::Exit) {
                if let Some(h) = app.try_state::<AppHome>() {
                    h.close();
                }
                if let Some(tv) = app.try_state::<TvHome>() {
                    tv.shell.home.close();
                }
            }
        });
}


#[cfg(test)]
mod server_url_tests {
    use super::*;

    fn ok(input: &str) -> String {
        parse_server_url(input).unwrap_or_else(|e| panic!("{input:?} rejected: {e}")).0
    }

    fn err(input: &str) -> String {
        match parse_server_url(input) {
            Ok((u, _)) => panic!("{input:?} accepted as {u:?}"),
            Err(e) => e,
        }
    }

    fn urls(input: &str) -> Vec<String> {
        server_url_candidates(input)
            .unwrap_or_else(|e| panic!("{input:?} rejected: {e}"))
            .into_iter()
            .map(|c| c.url)
            .collect()
    }

    #[test]
    fn https_is_accepted_for_any_host() {
        assert_eq!(ok("https://onscreen.wolverscreen.com"), "https://onscreen.wolverscreen.com");
        assert_eq!(ok("https://8.8.8.8:7070"), "https://8.8.8.8:7070");
        assert_eq!(ok("https://10.0.0.66:7070"), "https://10.0.0.66:7070");
    }

    #[test]
    fn plaintext_http_is_accepted_for_local_network_hosts() {
        // The examples the setup screen prints, the NAS, and every range the
        // TV apps' isLocalNetworkHost treats as local.
        for u in [
            "http://192.168.1.50:7070",
            "http://10.0.0.66:7070",
            "http://172.16.0.1:7070",
            "http://172.31.255.254",
            "http://100.64.0.1:7070",
            "http://100.127.255.1",
            "http://169.254.10.20:7070",
            "http://127.0.0.1:7070",
            "http://127.0.0.2:7070",
            "http://localhost:7070",
            "http://onscreen.localhost:7070",
            "http://nas.local:7070",
            "http://nas.lan",
            "http://media.home.arpa",
            "http://onscreen.internal",
            "http://nas:7070",
            "http://NAS.LOCAL.:7070",
            "http://[::1]:7070",
            "http://[fd12:3456::1]:7070",
            "http://[fe80::1]:7070",
            "http://[::ffff:192.168.1.5]:7070",
        ] {
            ok(u);
        }
    }

    #[test]
    fn plaintext_http_is_refused_for_public_hosts() {
        for u in [
            "http://onscreen.wolverscreen.com",
            "http://8.8.8.8:7070",
            "http://172.32.0.1",
            "http://172.15.0.1",
            "http://100.128.0.1",
            "http://192.169.1.1",
            "http://11.0.0.1",
            "http://[2001:db8::1]:7070",
            "http://[::ffff:8.8.8.8]",
            "http://example.local.evil.com",
        ] {
            let e = err(u);
            assert!(e.contains("local network"), "{u}: {e}");
            assert!(e.contains("https://"), "{u}: {e}");
        }
    }

    #[test]
    fn normalises_what_it_stores() {
        assert_eq!(ok("  HTTPS://OnScreen.Example.COM:443/  "), "https://onscreen.example.com");
        assert_eq!(ok("http://192.168.1.50:7070/"), "http://192.168.1.50:7070");
        assert_eq!(ok("http://localhost:80"), "http://localhost");
        // A reverse-proxy subpath is kept (api.ts appends /api/v1 to it).
        assert_eq!(ok("https://example.com/onscreen/"), "https://example.com/onscreen");
    }

    #[test]
    fn rejects_what_cannot_be_a_server_address() {
        assert!(err("").contains("Enter"));
        assert!(err("   ").contains("Enter"));
        assert!(err("ftp://nas.local").contains("ftp://"));
        assert!(err("onscreen.example.com").contains("https://"));
        assert!(err("https://").contains("valid") || err("https://").contains("host"));
        assert!(err("https://user:secret@example.com").contains("user name and password"));
        assert!(err("https://example.com/?x=1").contains("?"));
        assert!(err("https://example.com/#top").contains("#"));
        assert!(err("https://exa mple.com").contains("valid"));
    }

    #[test]
    fn a_bare_local_host_tries_https_then_http() {
        assert_eq!(urls("10.0.0.66:7070"), ["https://10.0.0.66:7070", "http://10.0.0.66:7070"]);
        assert_eq!(urls("192.168.1.50:7070/"), ["https://192.168.1.50:7070", "http://192.168.1.50:7070"]);
        // "nas:7070" used to parse as scheme "nas" and be rejected.
        assert_eq!(urls("nas:7070"), ["https://nas:7070", "http://nas:7070"]);
        assert_eq!(urls("localhost:7070"), ["https://localhost:7070", "http://localhost:7070"]);
        assert_eq!(urls("[::1]:7070"), ["https://[::1]:7070", "http://[::1]:7070"]);
        let c = server_url_candidates("nas.local:7070").unwrap();
        assert!(!c[0].cleartext && c[0].local);
        assert!(c[1].cleartext && c[1].local);
    }

    #[test]
    fn a_bare_public_host_tries_https_only() {
        assert_eq!(urls("onscreen.wolverscreen.com"), ["https://onscreen.wolverscreen.com"]);
        let c = server_url_candidates("onscreen.wolverscreen.com").unwrap();
        assert_eq!(
            c,
            [ServerCandidate {
                url: "https://onscreen.wolverscreen.com".into(),
                cleartext: false,
                local: false
            }]
        );
    }

    #[test]
    fn an_explicit_scheme_is_used_as_typed() {
        assert_eq!(urls("https://10.0.0.66:7070"), ["https://10.0.0.66:7070"]);
        assert_eq!(urls("http://10.0.0.66:7070"), ["http://10.0.0.66:7070"]);
        assert_eq!(urls("HTTP://localhost:7070"), ["http://localhost:7070"]);
        let e = server_url_candidates("http://onscreen.wolverscreen.com").unwrap_err();
        assert!(e.contains("local network"), "{e}");
    }

    #[test]
    fn malformed_bare_input_gets_a_readable_error() {
        for bad in ["", "http:/10.0.0.66", "https:example.com", "exa mple.com", "ftp://x"] {
            let e = server_url_candidates(bad).unwrap_err();
            assert!(!e.is_empty(), "{bad:?}");
        }
        assert!(server_url_candidates("http:/10.0.0.66").unwrap_err().contains("should look like"));
    }

    #[test]
    fn https_upgrade_is_same_host_only() {
        let ep = "http://nas.local:7070/api/v1/system/capabilities";
        assert_eq!(
            https_upgrade_of(ep, "https://nas.local/api/v1/system/capabilities").as_deref(),
            Some("https://nas.local")
        );
        assert_eq!(
            https_upgrade_of(
                "http://example.lan/onscreen/api/v1/system/capabilities",
                "https://example.lan/onscreen/api/v1/system/capabilities"
            )
            .as_deref(),
            Some("https://example.lan/onscreen")
        );
        // Another host, a downgrade, or an unrelated path: not adopted.
        assert_eq!(https_upgrade_of(ep, "https://evil.example/api/v1/system/capabilities"), None);
        assert_eq!(https_upgrade_of(ep, "http://nas.local:8080/api/v1/system/capabilities"), None);
        assert_eq!(https_upgrade_of(ep, "https://nas.local/login"), None);
        assert_eq!(
            https_upgrade_of(
                "https://nas.local/api/v1/system/capabilities",
                "https://nas.local:8443/api/v1/system/capabilities"
            ),
            None
        );
    }

    fn io_err(kind: std::io::ErrorKind, inner: impl Into<Box<dyn std::error::Error + Send + Sync>>) -> ureq::Error {
        ureq::Error::Io(std::io::Error::new(kind, inner))
    }

    #[test]
    fn a_failed_tls_handshake_is_not_reported_as_refused() {
        use rustls::{CertificateError, InvalidMessage};
        use std::io::ErrorKind;
        // A failed handshake: https:// to a plain-HTTP port, and a bad or
        // expired certificate, as rustls' stream hands them to ureq and as
        // ureq's own error.
        for e in [
            io_err(
                ErrorKind::InvalidData,
                rustls::Error::InvalidMessage(InvalidMessage::InvalidContentType),
            ),
            io_err(
                ErrorKind::InvalidData,
                rustls::Error::InvalidCertificate(CertificateError::Expired),
            ),
            ureq::Error::Rustls(rustls::Error::InvalidCertificate(CertificateError::UnknownIssuer)),
        ] {
            let m = describe_request_error(&e, false);
            assert!(m.contains("secure (https://)"), "{e:?}: {m}");
            assert!(m.contains(&e.to_string()), "{e:?}: {m}");
        }
        let refused = describe_request_error(&io_err(ErrorKind::ConnectionRefused, "refused"), false);
        assert!(refused.contains("refused"), "{refused}");
        let timed_out = describe_request_error(&ureq::Error::Timeout(ureq::Timeout::Connect), false);
        assert!(timed_out.contains("timed out"), "{timed_out}");
        let slow = describe_request_error(&ureq::Error::Timeout(ureq::Timeout::Global), false);
        assert!(slow.contains("didn't answer in time"), "{slow}");
    }

    #[test]
    fn a_failed_host_name_lookup_is_reported_as_dns() {
        let mut lookups = vec![
            ureq::Error::HostNotFound,
            // What std's getaddrinfo lookup returns off Windows.
            io_err(
                std::io::ErrorKind::Other,
                "failed to lookup address information: Name or service not known",
            ),
        ];
        if cfg!(windows) {
            // WSAHOST_NOT_FOUND: "No such host is known."
            lookups.push(ureq::Error::Io(std::io::Error::from_raw_os_error(11001)));
        }
        for e in lookups {
            let m = describe_request_error(&e, false);
            assert!(m.contains("DNS"), "{e:?}: {m}");
        }
        let other = io_err(std::io::ErrorKind::Other, "something else");
        assert_eq!(describe_request_error(&other, false), other.to_string());
    }

    #[test]
    fn a_closed_port_on_this_computer_is_not_reported_as_a_time_out() {
        // What ureq gives for http://localhost:<closed port> on Windows: both
        // ::1 and 127.0.0.1 are refused after ~2 s each, which can outlast
        // the connect time-out.
        for e in [
            ureq::Error::Timeout(ureq::Timeout::Connect),
            io_err(std::io::ErrorKind::ConnectionRefused, "refused"),
            ureq::Error::ConnectionFailed,
        ] {
            let m = describe_request_error(&e, true);
            assert!(m.contains("nothing is listening"), "{e:?}: {m}");
            assert!(!m.contains("timed out"), "{e:?}: {m}");
        }
        for (host, loopback) in [
            ("localhost", true),
            ("LOCALHOST", true),
            ("onscreen.localhost", true),
            ("127.0.0.1", true),
            ("127.8.9.10", true),
            ("[::1]", true),
            ("10.0.0.5", false),
            ("nas.local", false),
            ("localhost.example.com", false),
        ] {
            let u = url::Url::parse(&format!("http://{host}:7070")).unwrap();
            assert_eq!(is_loopback_host(&u.host().unwrap()), loopback, "{host}");
        }
    }

    #[test]
    fn a_connection_closed_without_a_reply_is_explained() {
        use std::io::ErrorKind;
        // A stopped container behind Docker's port proxy: the connection is
        // accepted, then closed.
        for kind in [ErrorKind::UnexpectedEof, ErrorKind::ConnectionReset, ErrorKind::ConnectionAborted] {
            let m = describe_request_error(&io_err(kind, "closed"), false);
            assert!(m.contains("closed before the server answered"), "{kind:?}: {m}");
        }
    }

    /// A one-connection server on 127.0.0.1 that reads the request head (or
    /// whatever the client sends first) and answers with `reply`; an empty
    /// reply closes the connection without a word.
    fn serve_probe_once(reply: &'static [u8]) -> String {
        use std::io::{Read, Write};
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        std::thread::spawn(move || {
            let (mut conn, _) = listener.accept().unwrap();
            conn.set_read_timeout(Some(std::time::Duration::from_secs(5))).unwrap();
            let mut buf = [0u8; 4096];
            let _ = conn.read(&mut buf);
            if !reply.is_empty() {
                let _ = conn.write_all(reply);
            }
        });
        addr.to_string()
    }

    // The server check end to end, through ureq, against local servers: the
    // error texts above are only as good as the errors ureq really gives.
    #[test]
    fn the_server_check_explains_real_failures() {
        // https:// to a plain-HTTP port.
        let addr = serve_probe_once(b"HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n");
        let m = probe_server_blocking(&format!("https://{addr}"), false).unwrap_err();
        assert!(m.contains("secure (https://)"), "{m}");

        // Accepted, then closed without a reply.
        let addr = serve_probe_once(b"");
        let m = probe_server_blocking(&format!("http://{addr}"), false).unwrap_err();
        assert!(m.contains("closed before the server answered"), "{m}");

        // Nothing listening: bind a port, then free it.
        let addr = std::net::TcpListener::bind("127.0.0.1:0").unwrap().local_addr().unwrap();
        let m = probe_server_blocking(&format!("http://{addr}"), false).unwrap_err();
        assert!(m.contains("nothing is listening"), "{m}");

        // An HTTP error status.
        let addr = serve_probe_once(b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n");
        let m = probe_server_blocking(&format!("http://{addr}"), false).unwrap_err();
        assert!(m.contains("answered with HTTP 404"), "{m}");
    }

    /// The resolver's real answer for a name that can't exist (`.invalid` is
    /// reserved). Needs a DNS server, so run by hand after a ureq bump:
    ///   cargo test --locked server_url_tests::a_missing_host_name_is_reported_as_dns -- --ignored
    #[test]
    #[ignore = "network"]
    fn a_missing_host_name_is_reported_as_dns() {
        let m = probe_server_blocking("http://onscreen-probe.invalid:7070", false).unwrap_err();
        assert!(m.contains("DNS"), "{m}");
    }

    #[test]
    fn the_server_check_reports_a_redirect_instead_of_following_it() {
        let addr = serve_probe_once(
            b"HTTP/1.1 301 Moved Permanently\r\nLocation: https://elsewhere.example/\r\nContent-Length: 0\r\n\r\n",
        );
        let m = probe_server_blocking(&format!("http://{addr}"), true).unwrap_err();
        assert!(m.contains("redirected to \"https://elsewhere.example/\""), "{m}");
    }

    #[test]
    fn the_server_check_reads_an_onscreen_server() {
        let addr = serve_probe_once(
            b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 56\r\n\r\n\
              {\"data\":{\"server\":{\"name\":\"Den NAS\",\"version\":\"3.1.0\"}}}",
        );
        let probe = probe_server_blocking(&format!("http://{addr}"), false).unwrap();
        assert_eq!(probe.name, "Den NAS");
        assert_eq!(probe.version, "3.1.0");
    }
}

#[cfg(test)]
mod shell_tests {
    use super::*;

    #[test]
    fn only_web_pages_open_in_the_browser() {
        for (u, browser) in [
            ("https://www.themoviedb.org/settings/api", true),
            ("http://10.0.0.66:7070/web/", true),
            ("file:///C:/Windows/System32/calc.exe", false),
            ("javascript:alert(1)", false),
            ("onscreen-shell://exit", false),
            ("ms-settings:privacy", false),
            ("data:text/html,hi", false),
            ("mailto:someone@example.com", false),
        ] {
            assert_eq!(opens_in_browser(&url::Url::parse(u).unwrap()), browser, "{u}");
        }
    }

    #[test]
    fn the_close_button_hides_only_the_main_window_and_only_with_a_tray() {
        assert!(hides_on_close("main", true));
        assert!(!hides_on_close("main", false), "TV mode has no tray: close quits");
        assert!(!hides_on_close("other", true));
    }

    #[test]
    fn the_credential_cleanup_run_is_recognised_after_the_program_path_only() {
        let run = |a: &[&str]| is_clear_credentials_run(a.iter().map(|s| s.to_string()));
        assert!(run(&["onscreen-desktop.exe", "--clear-credentials"]));
        assert!(run(&["onscreen-desktop.exe", "--tv-mode", "--clear-credentials"]));
        assert!(!run(&["onscreen-desktop.exe"]));
        assert!(!run(&["onscreen-desktop.exe", "--tv-mode"]));
        assert!(!run(&["--clear-credentials"]), "argv[0] is the program path, not a flag");
        assert!(!run(&[]));
    }

    /// The uninstallers reach the cleanup only through tauri.conf.json, the
    /// NSIS hook and the WiX fragment; a renamed flag, moved file or dropped
    /// guard would otherwise fail silently (sign-ins left behind, or wiped on
    /// every upgrade).
    #[test]
    fn both_installers_run_the_credential_cleanup_on_a_real_uninstall_only() {
        let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR"));
        let conf: serde_json::Value =
            serde_json::from_str(&std::fs::read_to_string(dir.join("tauri.conf.json")).unwrap()).unwrap();
        let windows = &conf["bundle"]["windows"];

        let hooks = windows["nsis"]["installerHooks"].as_str().expect("nsis.installerHooks");
        let nsh = std::fs::read_to_string(dir.join(hooks)).expect("NSIS hooks file");
        assert!(nsh.contains("!macro NSIS_HOOK_PREUNINSTALL"), "runs before the files are removed");
        assert!(nsh.contains(&format!(r#""$INSTDIR\${{MAINBINARYNAME}}.exe" {CLEAR_CREDENTIALS_ARG}"#)));
        assert!(nsh.contains("${If} $UpdateMode <> 1"), "Tauri's updater (/UPDATE) keeps the sign-in");
        assert!(
            nsh.contains(r#"StrCpy $R9 "$EXEPATH" $R8"#) && nsh.contains(r#"${If} $R9 != "$INSTDIR""#),
            "setup.exe's in-place uninstall (an upgrade) keeps the sign-in"
        );

        let fragments: Vec<&str> = windows["wix"]["fragmentPaths"]
            .as_array()
            .expect("wix.fragmentPaths")
            .iter()
            .filter_map(|v| v.as_str())
            .collect();
        let wxs = fragments
            .iter()
            .map(|f| std::fs::read_to_string(dir.join(f)).expect("WiX fragment"))
            .find(|x| x.contains("ClearOnScreenCredentials"))
            .expect("a fragment with the cleanup action");
        let refs: Vec<&str> = windows["wix"]["componentGroupRefs"]
            .as_array()
            .expect("wix.componentGroupRefs")
            .iter()
            .filter_map(|v| v.as_str())
            .collect();
        assert!(
            refs.iter().any(|r| wxs.contains(&format!(r#"<ComponentGroup Id="{r}""#))),
            "componentGroupRefs pulls the fragment into the MSI"
        );
        // "Path" is the File Id Tauri's WiX template gives the main binary.
        assert!(wxs.contains(&format!(r#"FileKey="Path" ExeCommand="{CLEAR_CREDENTIALS_ARG}""#)));
        assert!(wxs.contains(r#"Execute="deferred" Impersonate="yes""#), "runs as the uninstalling user");
        assert!(wxs.contains(r#"Before="RemoveFiles">REMOVE="ALL" AND NOT UPGRADINGPRODUCTCODE</Custom>"#));
    }
}
