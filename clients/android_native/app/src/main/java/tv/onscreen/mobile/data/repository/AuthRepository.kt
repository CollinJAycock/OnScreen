package tv.onscreen.mobile.data.repository

import android.util.Log
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.async
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import tv.onscreen.mobile.data.IdentityCaches
import tv.onscreen.mobile.data.api.AuthInterceptor
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.downloads.DownloadOwner
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.model.AuthProviders
import tv.onscreen.mobile.data.model.AuthProviderStatus
import tv.onscreen.mobile.data.model.LoginRequest
import tv.onscreen.mobile.data.model.PairCodeResponse
import tv.onscreen.mobile.data.model.TokenPair
import tv.onscreen.mobile.data.model.TotpActivateResponse
import tv.onscreen.mobile.data.model.TotpCodeRequest
import tv.onscreen.mobile.data.model.TotpSetupRequest
import tv.onscreen.mobile.data.model.TotpSetupResponse
import tv.onscreen.mobile.data.model.TotpStatusResponse
import tv.onscreen.mobile.data.model.TotpVerifyRequest
import tv.onscreen.mobile.data.prefs.ReadingPositionStore
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.playback.StreamTokenVault
import java.io.IOException
import javax.inject.Inject
import javax.inject.Singleton
import tv.onscreen.mobile.data.api.TokenRefresher
import tv.onscreen.mobile.data.backgroundScope
import tv.onscreen.mobile.data.home.HomeRepository
import tv.onscreen.mobile.data.home.Slot

@Singleton
open class AuthRepository @Inject constructor(
    private val api: OnScreenApi,
    private val prefs: ServerPrefs,
    // Process-lifetime @Singleton cache keyed to nothing. Every identity
    // transition below has to clear it or the next user on this phone
    // inherits the previous one's hub layout, language preferences and
    // content-rating ceiling. Mirrors the TV client's
    // invalidateIdentityCaches(). PreferencesRepository doesn't depend on
    // AuthRepository, so there's no Hilt cycle.
    private val preferences: PreferencesRepository,
    // The bearer cache has a 5 s TTL for throughput; an identity change must
    // drop it immediately or the requests right after sign-in carry the
    // PREVIOUS user's token (and right after sign-out, a revoked one).
    private val authInterceptor: AuthInterceptor,
    // This device's reading positions (v2.6 reading sync) are the signed-in
    // user's: the next one on this phone must not open books where they were.
    private val readingPositions: ReadingPositionStore,
    // Artwork, car art, EPUBs and recent items: see IdentityCaches.
    private val identityCaches: IdentityCaches,
    // A sign-in claims the downloads an involuntary sign-out locked, or
    // wipes them when they are someone else's (see claimDownloads).
    private val downloads: OnScreenDownloadManager,
    // The server half of a sign-out, on the main server and on the box at home.
    private val refresher: TokenRefresher,
    private val home: HomeRepository,
) {
    /** App-lifetime scope for teardown writes that must outlive the caller —
     *  see [logoutDetached]. Never cancelled. */
    private val detachedScope = backgroundScope("AuthRepository")

    /** Clear per-identity caches. Called from every sign-in, sign-out and
     *  pairing completion — the points where "who is signed in" changes. */
    private fun invalidateIdentityCaches() {
        preferences.invalidate()
        authInterceptor.invalidateCache()
        readingPositions.clear()
        runCatching { identityCaches.clear() }
    }

    /** Before a sign-in's tokens are stored: the downloads become [userId]'s
     *  on the current server. Locked ones of the same identity (an
     *  involuntary sign-out) come back; anyone else's are erased. */
    private suspend fun claimDownloads(userId: String) {
        runCatching { downloads.claimFor(DownloadOwner.of(prefs.getServerUrl(), userId)) }
    }

    open suspend fun login(username: String, password: String): TokenPair {
        ensureTlsUpgradedOrigin()
        val pair = api.login(LoginRequest(username, password)).data
        persistIfComplete(pair)
        return pair
    }

    /** LDAP login — same shape as local but hits the alternate
     *  endpoint. Server JIT-provisions a user row on first success
     *  and returns the same TokenPair. Persistence side-effect mirrors
     *  [login] so the UI is unchanged downstream. */
    open suspend fun loginLdap(username: String, password: String): TokenPair {
        ensureTlsUpgradedOrigin()
        val pair = api.loginLdap(LoginRequest(username, password)).data
        persistIfComplete(pair)
        return pair
    }

    /** Second step of a two-factor login: exchange the challenge token +
     *  code (or recovery code) for a real token pair, then persist it. */
    open suspend fun verifyTotp(challengeToken: String, code: String): TokenPair {
        val pair = api.verifyTotp(TotpVerifyRequest(challengeToken, code)).data
        persistIfComplete(pair)
        return pair
    }

    /** A TOTP-gated login returns totp_required with no tokens — don't
     *  persist empties; the caller drives the second factor. */
    private suspend fun persistIfComplete(pair: TokenPair) {
        if (pair.totp_required) return
        invalidateIdentityCaches()
        claimDownloads(pair.user_id)
        prefs.setTokens(pair.access_token, pair.refresh_token, pair.asset_token)
        prefs.setUser(pair.user_id, pair.username)
        // Again after the write: a request that went out meanwhile has loaded
        // it as it was before, and the next ones would go without the token.
        authInterceptor.invalidateCache()
    }

    // ── 2FA self-management ───────────────────────────────────────────────────
    open suspend fun totpStatus(): TotpStatusResponse = api.totpStatus().data
    open suspend fun totpSetup(password: String): TotpSetupResponse =
        api.totpSetup(TotpSetupRequest(password)).data
    open suspend fun totpActivate(code: String): TotpActivateResponse =
        api.totpActivate(TotpCodeRequest(code)).data
    open suspend fun totpDisable(code: String): TotpStatusResponse =
        api.totpDisable(TotpCodeRequest(code)).data

    /** Discover which federated auth providers the server has
     *  enabled. Fans out the three /enabled endpoints in parallel —
     *  each is independent and one failing shouldn't fail the rest.
     *  Failed individual probes return null in the aggregate so the
     *  UI hides the corresponding row instead of misreporting. */
    open suspend fun getAuthProviders(): AuthProviders = coroutineScope {
        val ldapDeferred = async { safeProbe { api.getLdapEnabled().data } }
        val oidcDeferred = async { safeProbe { api.getOidcEnabled().data } }
        val samlDeferred = async { safeProbe { api.getSamlEnabled().data } }
        AuthProviders(
            ldap = ldapDeferred.await(),
            oidc = oidcDeferred.await(),
            saml = samlDeferred.await(),
        )
    }

    private suspend fun safeProbe(block: suspend () -> AuthProviderStatus): AuthProviderStatus? =
        try { block() } catch (_: Exception) { null }

    /** Current server URL (no trailing slash). Used by the SSO bridge
     *  to build the Custom-Tabs target URL. Returns null when not yet
     *  set — caller skips the launch. */
    open suspend fun getServerUrl(): String? = prefs.getServerUrl()?.trimEnd('/')

    /** Sign out: wipe locally FIRST, then revoke server-side.
     *
     *  The revoke used to run first, which made the local wipe hostage to a
     *  network attempt (15 s connect / 60 s read). "Forget server" exists
     *  precisely for servers that are gone, so the common case was: tap,
     *  nothing visibly happens for up to a minute, user force-kills the app —
     *  and because the detached scope dies with the process, the phone
     *  relaunches still signed in to the dead server. Clearing first means
     *  sign-out is immediate and durable; the revoke is best-effort after.
     *
     *  On the main server and on the box at home, whichever is in use, each
     *  with the tokens and the address read before the wipe
     *  ([TokenRefresher.revoke]). */
    suspend fun logout() {
        logoutFromOrigin()
    }

    /** [logout], returning the main server's origin (captured BEFORE the
     *  wipe). Every server call below is pinned to the origin that its session
     *  belonged to via an absolute URL: this runs detached after local auth is
     *  cleared, the user can be on the pair screen entering a NEW server while
     *  a slow or dead old server times out, and the placeholder-base route
     *  re-reads the server URL per request — which would have sent the old
     *  server's refresh and access tokens to the new host. */
    private suspend fun logoutFromOrigin(): String? {
        val was = prefs.servers()
        invalidateIdentityCaches()
        prefs.clearAuth()
        authInterceptor.invalidateCache()
        coroutineScope {
            launch { refresher.revoke(Slot.MAIN, was.main) }
            // Only if it is here: away from home its address can be somebody
            // else's, who would be handed the token.
            if (was.box.signedIn) launch { refresher.revoke(Slot.BOX, was.box) { home.isThere(was) != null } }
        }
        return was.main.origin
    }

    /** Local half of an INVOLUNTARY sign-out — TokenAuthenticator cleared the
     *  tokens because the refresh was definitively rejected (remote revoke of
     *  a lost/sold phone, expiry, reuse detection). Nothing is left to revoke
     *  server-side, but the in-process identity state voluntary [logout] drops
     *  must go too, or the next account on this phone inherits the previous
     *  one's cached preferences / rating ceiling and stream credentials.
     *  Idempotent (plain cache clears), so the extra run after a voluntary
     *  logout — whose logged-in → logged-out edge also fires the watcher — is
     *  harmless. Device surfaces (background audio) are handled by
     *  [tv.onscreen.mobile.playback.SignOutTeardown], which calls this.
     *  Mirrors the TV client's AuthRepository.onInvoluntarySignOut. */
    fun onInvoluntarySignOut() {
        invalidateIdentityCaches()
        StreamTokenVault.clear()
    }

    /** Fire-and-forget [logout] on the app-lifetime scope, with an optional
     *  follow-up that runs only after the revocation attempt completes.
     *
     *  Sign-out flips `isLoggedIn`, which makes AppNav rebuild the graph and
     *  clear the settings ViewModel — a viewModelScope.launch would be
     *  cancelled before the revoke POST lands (the same trap ItemRepository
     *  documents for the terminal progress event). */
    fun logoutDetached(
        /** The phone couldn't store that: it is still signed in, and nothing
         *  was revoked. */
        onFailed: suspend () -> Unit = {},
        andThen: (suspend (origin: String?) -> Unit)? = null,
    ) {
        detachedScope.launch {
            // The follow-up receives the origin captured at the START of the
            // sign-out, so it can compare-and-clear (see
            // ServerPrefs.clearAllIfUnchanged) instead of acting on whatever
            // server the user may have configured while the revoke ran.
            try {
                val origin = logoutFromOrigin()
                andThen?.invoke(origin)
            } catch (e: IOException) {
                Log.w("AuthRepository", "can't store the sign-out", e)
                onFailed()
            }
        }
    }

    /** Result of [checkServer]. Carries the actual failure reason so
     *  the UI can show "DNS could not resolve" vs "TLS handshake
     *  failed" vs "HTTP 503" instead of the generic "server
     *  unreachable" — that masking ate too many round-trips of "is
     *  the server up? is the URL right? is wifi working?" the last
     *  time someone hit a first-launch failure. */
    sealed class CheckResult {
        data object Ok : CheckResult()
        data class HttpError(val code: Int) : CheckResult()
        data class Failed(val message: String) : CheckResult()
    }

    /** Check server reachability by hitting the health endpoint.
     *
     *  Adopts the origin the server actually ANSWERED on. The setup screen
     *  defaults private hosts (and any address typed with an explicit
     *  `http://`) to cleartext, and this probe is a safe GET that OkHttp
     *  happily follows across a 301 to TLS — so the check "succeeds" while
     *  the PERSISTED origin stays http. Every later POST then dies: a 301
     *  makes OkHttp rewrite POST→GET per RFC, the API 405s, and login /
     *  pairing / token refresh fail with no useful error. Adopting the
     *  answered origin here is what makes the stored value truthful.
     *
     *  Upgrade-only and same-host: a hostile redirect from https down to
     *  http, or off to another host, is ignored.
     *
     *  The URL has to be written before the probe (BaseUrlInterceptor routes
     *  the request by it) but must not outlive a failed or abandoned one, as
     *  on the TV client: a typo'd address used to stay stored, so the next
     *  launch resumed it and probed it again. The previous URL is put back
     *  unless the probe succeeds. */
    suspend fun checkServer(url: String): CheckResult {
        val previous = prefs.getServerUrl()
        prefs.setServerUrl(url)
        var ok = false
        try {
            val resp = api.healthCheck()
            if (!resp.isSuccessful) return CheckResult.HttpError(resp.code())
            ok = true
            adoptRedirectedOrigin(url, resp.raw().request.url)
            return CheckResult.Ok
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            return CheckResult.Failed(e.javaClass.simpleName + ": " + (e.message ?: "unknown"))
        } finally {
            if (!ok) withContext(NonCancellable) { prefs.restoreServerUrl(url, previous) }
        }
    }

    /** Persist [finalUrl]'s origin when a request was upgraded to TLS. */
    private suspend fun adoptRedirectedOrigin(requested: String?, finalUrl: HttpUrl) {
        val asked = requested?.toHttpUrlOrNull() ?: return
        if (asked.isHttps || !finalUrl.isHttps) return
        if (!asked.host.equals(finalUrl.host, ignoreCase = true)) return
        prefs.moveMainServer(from = requested, to = "https://" + finalUrl.host + portSuffix(finalUrl))
        authInterceptor.invalidateCache()
    }

    private fun portSuffix(u: HttpUrl): String =
        if (u.port == HttpUrl.defaultPort(u.scheme)) "" else ":" + u.port

    /** Upgrade a stale cleartext origin to TLS before an unauthenticated
     *  POST. [checkServer] adopts the answered origin during setup, but an
     *  install that persisted http BEFORE that fix landed — or whose server
     *  moved behind TLS later (reverse proxy, Tailscale cert) — never
     *  re-runs setup, so the stored origin stays cleartext for life and
     *  every login/pairing POST 405s. The probe is a safe GET and reuses
     *  the same upgrade-only, same-host adoption; a plain-http LAN server
     *  answers without a redirect and nothing changes. Failures are
     *  swallowed — the caller's own request reports reachability. */
    private suspend fun ensureTlsUpgradedOrigin() {
        val origin = prefs.getServerUrl()
        val stored = origin?.toHttpUrlOrNull() ?: return
        if (stored.isHttps) return
        try {
            val resp = api.healthCheck()
            if (resp.isSuccessful) {
                adoptRedirectedOrigin(origin, resp.raw().request.url)
            }
        } catch (_: Exception) {
            // Unreachable — let the caller's request surface it.
        }
    }

    /** Public entry point for the same upgrade, for an ALREADY-SIGNED-IN
     *  session. MainActivity runs it once per launch.
     *
     *  Every caller of [ensureTlsUpgradedOrigin] above is a sign-in path, and
     *  those are unreachable while signed in — so a phone that paired over
     *  http and whose server LATER moved behind TLS (reverse proxy, Cloudflare,
     *  Tailscale cert) had no way back. The failure is total and silent:
     *  OkHttp follows the 301 but drops the Authorization header when the
     *  scheme changes, so every GET arrives unauthenticated and 401s, while
     *  every POST is rewritten to GET and 405s. Nothing clears the tokens, so
     *  `isLoggedIn` stays true across restarts and the app is bricked until
     *  the user manually signs out and re-pairs.
     *
     *  Cheap: a no-op once the origin is https. Same upgrade-only, same-host
     *  adoption as setup, so a plain-http LAN server is unaffected. */
    suspend fun healStaleOrigin() = ensureTlsUpgradedOrigin()

    // ── Device pairing ────────────────────────────────────────────────────────

    /** Start a device-pairing session. The PIN is shown on the TV
     *  while the user signs in via /pair on a phone / laptop. */
    suspend fun startPairing(): PairCodeResponse {
        ensureTlsUpgradedOrigin()
        return api.createPairCode().data
    }

    /** One poll tick. Returns:
     *   - [PollResult.Pending] while the server says 202 (user hasn't
     *     signed in or hasn't typed the PIN yet)
     *   - [PollResult.Done] with the issued TokenPair on 200 — caller
     *     persists tokens via [completePairing]
     *   - [PollResult.Expired] on 410 (TTL elapsed without claim, or
     *     someone tried to redeem the same device_token twice)
     *   - [PollResult.Failure] on any other error so the UI can fall
     *     back to "couldn't reach server, will keep trying"
     */
    suspend fun pollPairing(deviceToken: String): PollResult {
        val resp = try {
            api.pollPairCode("Bearer $deviceToken")
        } catch (e: Exception) {
            return PollResult.Failure(e.message ?: "network")
        }
        return when (resp.code()) {
            200 -> {
                val pair = resp.body()?.data
                if (pair == null) PollResult.Failure("empty body")
                else PollResult.Done(pair)
            }
            // 202 carries no `data`; see PairPollResponse.
            202 -> PollResult.Pending
            410 -> PollResult.Expired
            else -> PollResult.Failure("HTTP ${resp.code()}")
        }
    }

    /** Persist the pair-issued tokens — symmetric with [login]'s
     *  side effect so the pairing UI lands the user in the same
     *  signed-in state a password login would. */
    suspend fun completePairing(pair: TokenPair) {
        invalidateIdentityCaches()
        claimDownloads(pair.user_id)
        prefs.setTokens(pair.access_token, pair.refresh_token, pair.asset_token)
        prefs.setUser(pair.user_id, pair.username)
        // Again after the write: a request that went out meanwhile has loaded
        // it as it was before, and the next ones would go without the token.
        authInterceptor.invalidateCache()
    }

    sealed class PollResult {
        data object Pending : PollResult()
        data object Expired : PollResult()
        data class Done(val pair: TokenPair) : PollResult()
        data class Failure(val reason: String) : PollResult()
    }
}
