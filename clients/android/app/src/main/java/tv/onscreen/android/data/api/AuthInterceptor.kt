package tv.onscreen.android.data.api

import kotlinx.coroutines.async
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeoutOrNull
import okhttp3.Interceptor
import okhttp3.Request
import okhttp3.Response
import tv.onscreen.android.BuildConfig
import tv.onscreen.android.data.device.isFireTv
import tv.onscreen.android.data.home.NoBoxException
import tv.onscreen.android.data.home.Servers
import tv.onscreen.android.data.home.Slot
import tv.onscreen.android.data.prefs.ServerPrefs
import tv.onscreen.android.ui.playback.PlaybackHelper
import java.io.IOException
import java.util.concurrent.TimeUnit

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
 *
 * Notably NOT skipped: /artwork/. Coil's ImageLoader does run through
 * OkHttp and the server's RequiredAllowQueryToken middleware accepts
 * the Bearer header. Adding artwork to the skip list (as we did
 * originally) was the bug behind "no art on Fire TV / cross-origin
 * builds": every image request hit the server unauthenticated → 401 →
 * Coil rendered the placeholder colour for every card.
 *
 * Cached servers + tokens: every image fetch through Coil hits this
 * interceptor on an OkHttp dispatcher thread, and DataStore's reader
 * is single-coroutine-context. Reading it via runBlocking on every
 * request serialised dispatcher threads — symptom was photo viewer
 * stalling after 4-5 quick D-pad presses (hitting OkHttp's default
 * maxRequestsPerHost). The cached values are refreshed lazily after
 * a short TTL so token rotation still picks up within seconds.
 */
class AuthInterceptor(
    private val prefs: ServerPrefs,
    private val gate: () -> ServerGate = { ServerGate.NONE },
) : Interceptor {

    private val skipPaths = listOf(
        "auth/login",
        "auth/refresh",
        "health/live",
        "/media/stream/",
    )

    /** The configured server and the box at home, each with its token: the
     *  origins a bearer is scoped to. An address and its token come from one
     *  read, so neither server is ever sent the other one's. Scheme, host and
     *  port must all match (ServerSignIn.serves), the same check as
     *  [TokenAuthenticator]'s: the host alone is not enough on a shared LAN
     *  host, and the port does not tell `https://h:7070` from
     *  `http://h:7070`, so without the scheme an http URL on the server's own
     *  host and port got the bearer in cleartext. */
    @Volatile private var cached: Servers? = null
    @Volatile private var cacheLoadedAtMs: Long = 0L

    override fun intercept(chain: Interceptor.Chain): Response {
        val servers = servers()

        val request = chain.request()
        val path = request.url.encodedPath

        // Scope auth to our own servers. The shared OkHttp/Coil stack
        // also fetches external images (M3U channel logos, external
        // artwork), and a third-party host must never see the user's
        // bearer — many also reject an unknown bearer with 401, which
        // Coil swallows into a placeholder. Match by origin (scheme, host
        // and port): anything that isn't one of the configured servers
        // passes through unmodified.
        val slot = servers.slotOf(request.url)
        if (slot == null) {
            // It can have a token in it all the same.
            if (gate().isOldBox(request.url)) throw NoBoxException("The box at home isn't there any more")
            return chain.proceed(request)
        }

        // On another network somebody else's device can have the box's
        // address, so it is told nothing before it has proven itself on this
        // one.
        if (slot == Slot.BOX && !boxIsAt(servers.box.origin, chain)) {
            gate().silent(slot)
            throw NoBoxException("The box at home isn't on this network")
        }

        if (skipPaths.any { path.contains(it) }) {
            return proceed(chain, request, slot, servers)
        }

        val token = servers[slot].accessToken
        if (token.isNullOrEmpty()) {
            return proceed(chain, request, slot, servers)
        }

        val authed = request.newBuilder()
            .header("Authorization", "Bearer $token")
            .header("X-Client-Capabilities", PlaybackHelper.clientCapabilitiesHeader())
            // The server leaves other people's libraries out of the Fire TV
            // app (internal/api/linked.go).
            .header("X-OnScreen-App", if (BuildConfig.FLAVOR == "firetv" || isFireTv()) "firetv" else "androidtv")
            .build()
        return proceed(chain, authed, slot, servers)
    }

    /** Ask [gate], on this background thread. A call that was given up doesn't
     *  wait for the answer: it would keep others from going out, as OkHttp
     *  sends only so many at a time. */
    private fun boxIsAt(origin: String?, chain: Interceptor.Chain): Boolean = runBlocking {
        val answer = async { gate().boxIsAt(origin, isLastWord(chain.request())) }
        while (withTimeoutOrNull(GIVEN_UP_CHECK_MS) { answer.join() } == null) {
            if (chain.call().isCanceled()) {
                answer.cancel()
                throw IOException("Canceled")
            }
        }
        answer.await()
    }

    /** Where a film stopped, and the end of its session on the server: told
     *  once, as the player closes. */
    private fun isLastWord(request: Request): Boolean = when (request.method) {
        "PUT" -> request.url.encodedPath.endsWith("/progress")
        "DELETE" -> request.url.encodedPath.contains("/transcode/sessions/")
        else -> false
    }

    /**
     * Whether the server that [request] is for has given [response], and not
     * something on the way there. With the internet down a router can answer
     * plain http itself, with a page of its own or by sending on to one, and a
     * proxy answers for a server that is down. Asked only of the API, which
     * never does either: OkHttp has followed any redirect by now, and OnScreen
     * answers in JSON when something is wrong.
     */
    private fun isServers(request: Request, response: Response): Boolean {
        if (!request.url.encodedPath.startsWith("/api/")) return true
        if (!response.request.url.host.equals(request.url.host, ignoreCase = true)) return false
        val type = response.header("Content-Type").orEmpty()
        return !type.startsWith("text/html", ignoreCase = true) &&
            (response.code !in 502..504 || type.startsWith("application/json", ignoreCase = true))
    }

    /** [Interceptor.Chain.proceed], and word of it when the server gives no
     *  answer at all, or none for a while: the other one may (ServerSwitch).
     *  The box is in the same home, so a connection to it is there at once or
     *  not at all. */
    private fun proceed(chain: Interceptor.Chain, request: Request, slot: Slot, servers: Servers): Response {
        val over = if (slot == Slot.BOX) gate().awaitBox(servers.box.origin) else { _ -> }
        var answered = false
        try {
            val patient = slot != Slot.BOX || isLastWord(request)
            val with = if (patient) chain else chain.withConnectTimeout(BOX_CONNECT_S, TimeUnit.SECONDS)
            val response = with.proceed(request)
            answered = isServers(request, response)
            if (!answered) gate().silent(slot)
            return response
        } catch (e: IOException) {
            if (!chain.call().isCanceled()) gate().silent(slot)
            throw e
        } finally {
            over(answered)
        }
    }

    /**
     * Both servers, read at most once every [CACHE_TTL_MS]. The first call
     * (cacheLoadedAtMs == 0) does the load synchronously via runBlocking —
     * has to, the very first request after process start has nothing else to
     * fall back to. Subsequent refreshes are still synchronous but only fire
     * on a slow cadence so runBlocking isn't on the hot path.
     */
    private fun servers(): Servers {
        val now = System.currentTimeMillis()
        cached?.takeIf { now - cacheLoadedAtMs < CACHE_TTL_MS }?.let { return it }
        return synchronized(this) {
            cached?.takeIf { now - cacheLoadedAtMs < CACHE_TTL_MS }
                ?: runBlocking { prefs.servers() }.also {
                    cached = it
                    cacheLoadedAtMs = now
                }
        }
    }

    /**
     * Drop the cache so the very next request re-reads the store.
     *
     * The TTL exists for throughput, but it must not outlive a token write:
     * without this, for up to the TTL after sign-out every new request still
     * carried the just-revoked bearer, after a sign-IN the first fetches
     * carried the PREVIOUS user's token (or none), and after a refresh every
     * request carried the rotated-out one, 401'd and queued through the
     * synchronized authenticator. Called after every token write: sign-in,
     * pairing and sign-out (AuthRepository) and refresh (TokenRefresher).
     */
    fun invalidateCache() {
        synchronized(this) {
            cached = null
            cacheLoadedAtMs = 0L
        }
    }

    companion object {
        // 5 s is short enough that token rotation lands on the next
        // request after refresh, long enough that bursts of image
        // fetches (4 100 photos in the viewer, library grids on
        // scroll) all hit the cache.
        private const val CACHE_TTL_MS = 5_000L

        private const val BOX_CONNECT_S = 3
        private const val GIVEN_UP_CHECK_MS = 100L
    }
}
