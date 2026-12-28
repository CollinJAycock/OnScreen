package tv.onscreen.mobile.data.api

import kotlinx.coroutines.runBlocking
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.Interceptor
import okhttp3.Response
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.ui.player.PlaybackHelper

/**
 * Attaches Authorization: Bearer header to API requests. Used for
 * both Retrofit JSON traffic and image fetches via Coil (the singleton
 * ImageLoader configured in OnScreenApp uses this same OkHttp client).
 *
 * Skip list is for paths that intentionally bypass our auth layer:
 *
 * - auth/login, auth/refresh — would fight an expired Bearer with
 *   itself; auth flow handles auth on its own.
 * - health/live — probed before login during server-URL setup, no
 *   token exists yet.
 * - /media/stream/ — Media3 ExoPlayer uses its own HTTP stack, not
 *   OkHttp; the route is reached via transcode session URLs that
 *   carry per-session ?token=, not via this interceptor.
 * - /media/download/ — an original download (DownloadWorker) carries the
 *   file's 24 h stream token in ?token=, as /media/stream did; a Bearer
 *   that expires mid-transfer adds nothing.
 *
 * Notably NOT skipped: /artwork/. Coil's ImageLoader does run through
 * OkHttp and the server's RequiredAllowQueryToken middleware accepts
 * the Bearer header. Adding artwork to the skip list (as we did
 * originally) was the bug behind "no art on Fire TV / cross-origin
 * builds": every image request hit the server unauthenticated → 401 →
 * Coil rendered the placeholder colour for every card.
 *
 * Cached server-host + token: every image fetch through Coil hits this
 * interceptor on an OkHttp dispatcher thread, and DataStore's reader
 * is single-coroutine-context. Reading it via runBlocking on every
 * request serialised dispatcher threads — symptom was photo viewer
 * stalling after 4-5 quick D-pad presses (hitting OkHttp's default
 * maxRequestsPerHost). The cached values are refreshed lazily after
 * a short TTL so token rotation still picks up within seconds.
 */
class AuthInterceptor(private val prefs: ServerPrefs) : Interceptor {

    private val skipPaths = listOf(
        "auth/login",
        "auth/refresh",
        "health/live",
        "/media/stream/",
        "/media/download/",
    )

    @Volatile private var cachedServerScheme: String? = null
    @Volatile private var cachedServerHost: String? = null
    @Volatile private var cachedServerPort: Int = -1
    @Volatile private var cachedToken: String? = null
    @Volatile private var cacheLoadedAtMs: Long = 0L

    override fun intercept(chain: Interceptor.Chain): Response {
        refreshCacheIfStale()

        val request = chain.request()
        val path = request.url.encodedPath

        // Scope auth to our own server. The shared OkHttp/Coil stack
        // also fetches any absolute external image URL a server response
        // carries, and a third-party host must never see our bearer (a
        // CDN that rejects an unknown bearer with 401 also breaks the
        // image — Coil swallows that and shows the placeholder).
        //
        // Match the whole origin, scheme + host + port, as the TV client
        // does. On a home LAN the media server shares a host with whatever
        // else the box runs (`10.0.0.5:7070` OnScreen, `:8096` Jellyfin,
        // `:32400` Plex), so a host-only match hands the bearer to a
        // neighbouring service. The scheme has to match too: the port compare
        // alone does not block a downgrade when the server has an explicit
        // port, because `http://h:8443/x.png` and `https://h:8443` share it —
        // an injected cleartext URL would hand the token to a passive observer
        // who could not read the TLS session. Unlike TokenAuthenticator's
        // guard this one needs no 401 — the header goes on the first request,
        // so this is the primary boundary and the authenticator is the
        // backstop.
        val serverHost = cachedServerHost
        if (serverHost != null &&
            (request.url.scheme != cachedServerScheme ||
                !request.url.host.equals(serverHost, ignoreCase = true) ||
                request.url.port != cachedServerPort)
        ) {
            return chain.proceed(request)
        }

        if (skipPaths.any { path.contains(it) }) {
            return chain.proceed(request)
        }

        val token = cachedToken
        if (token.isNullOrEmpty()) {
            return chain.proceed(request)
        }

        val authed = request.newBuilder()
            .header("Authorization", "Bearer $token")
            // Which app this is (internal/api/linked.go on the server).
            .header("X-OnScreen-App", "android")
            .apply {
                // A call made ON BEHALF of another device (the Chromecast the
                // phone casts to — OnScreenApi.playbackDecisionFor /
                // startTranscodeFor) already carries that device's profile:
                // the server must decide for it, not for this phone.
                if (request.header(CAPABILITIES_HEADER) == null) {
                    header(CAPABILITIES_HEADER, PlaybackHelper.clientCapabilitiesHeader())
                }
            }
            .build()
        return chain.proceed(authed)
    }

    /**
     * Refresh the cached host + token at most once every [CACHE_TTL_MS].
     * The first call (cacheLoadedAtMs == 0) does the load synchronously
     * via runBlocking — has to, the very first request after process
     * start has nothing else to fall back to. Subsequent refreshes are
     * still synchronous but only fire on a slow cadence so runBlocking
     * isn't on the hot path.
     */
    private fun refreshCacheIfStale() {
        val now = System.currentTimeMillis()
        if (now - cacheLoadedAtMs < CACHE_TTL_MS) return
        synchronized(this) {
            if (now - cacheLoadedAtMs < CACHE_TTL_MS) return
            // Parsed with OkHttp's HttpUrl, not android.net.Uri: this feeds a
            // security boundary and must be exercisable in JVM unit tests,
            // where android.jar is stubbed and Uri.parse() returns null —
            // which would leave cachedServerHost null, disable the check
            // entirely under test, and still work in production. Exactly the
            // kind of guard that rots unnoticed. HttpUrl also supplies the
            // scheme's default port, which is what makes the port comparison
            // above meaningful for a URL written without an explicit one.
            val (origin, token) = runBlocking {
                val url = prefs.getServerUrl()
                val parsed = url?.let { runCatching { it.toHttpUrlOrNull() }.getOrNull() }
                parsed to prefs.getAccessToken()
            }
            cachedServerScheme = origin?.scheme
            cachedServerHost = origin?.host
            cachedServerPort = origin?.port ?: -1
            cachedToken = token
            cacheLoadedAtMs = now
        }
    }

    /**
     * Drop the cache so the very next request re-reads the store.
     *
     * The TTL exists for throughput, but it must never outlive an identity
     * change: without this, the sign-in POST itself refreshes the window
     * with the PREVIOUS user's token, and the hub/artwork fetches that
     * immediately follow carry user A's bearer while serving user B —
     * A's data rendered under B's session. Sign-out has the mirror problem
     * (a revoked token kept for up to the TTL). AuthRepository calls this on
     * every identity change and TokenAuthenticator after each token write.
     */
    fun invalidateCache() {
        synchronized(this) {
            cachedToken = null
            cachedServerScheme = null
            cachedServerHost = null
            cachedServerPort = -1
            cacheLoadedAtMs = 0L
        }
    }

    companion object {
        const val CAPABILITIES_HEADER = "X-Client-Capabilities"

        // 5 s is short enough that token rotation lands on the next
        // request after refresh, long enough that bursts of image
        // fetches (4 100 photos in the viewer, library grids on
        // scroll) all hit the cache.
        private const val CACHE_TTL_MS = 5_000L
    }
}
