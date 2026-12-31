package tv.onscreen.android.data.api

import kotlinx.coroutines.runBlocking
import okhttp3.Authenticator
import okhttp3.Request
import okhttp3.Response
import okhttp3.Route
import tv.onscreen.android.data.prefs.ServerPrefs

/**
 * Handles 401 responses by refreshing the access token of the server that
 * answered: the main one, or the box at home. [TokenRefresher] does it, one
 * at a time for each server; when the server rejects the refresh it ends the
 * sign-in there, so the UI can go to login (or back to the main server).
 */
class TokenAuthenticator(
    private val prefs: ServerPrefs,
    private val refresher: TokenRefresher,
) : Authenticator {

    override fun authenticate(route: Route?, response: Response): Request? {
        // Scope auth to our own servers — the same guard AuthInterceptor
        // applies, and it must be repeated here. This client is also Coil's
        // image backend and fetches third-party URLs (M3U channel logos,
        // external artwork). AuthInterceptor correctly withholds the Bearer
        // from those, but OkHttp invokes the client Authenticator on a 401
        // from ANY host, and the follow-up request it returns is dispatched
        // from inside RetryAndFollowUpInterceptor — BELOW the application
        // interceptors — so AuthInterceptor never gets a second chance to
        // strip what we add here. Without this check, any non-server host
        // that answers 401 receives the user's OnScreen access token.
        // Parsed with OkHttp's HttpUrl rather than android.net.Uri: this is a
        // security boundary and must be exercisable in JVM unit tests, where
        // android.jar is stubbed and Uri.parse() returns null — which would
        // silently disable the check under test while it still worked in
        // production, i.e. exactly the kind of guard that rots unnoticed.
        // Scheme, host AND port. Host and port: on a home LAN the media server
        // shares a host with whatever else the box runs (`10.0.0.5:7070`
        // OnScreen, `:8096` Jellyfin, `:32400` Plex), so a host-only match
        // would hand the token to a neighbouring service that answered 401.
        // Scheme: the port alone does not tell `https://h:7070` from
        // `http://h:7070` (it only differs when both sides use their default
        // ports), so an http URL on the server's own host and port — an M3U
        // channel logo, say — got the token in cleartext. Every OkHttp
        // request the app makes to its own API goes through
        // BaseUrlInterceptor, which stamps the configured scheme/host/port
        // verbatim, so an exact origin match never rejects legitimate traffic.
        val slot = runBlocking { prefs.servers() }.slotOf(response.request.url) ?: return null

        // Don't retry refresh or login failures.
        val path = response.request.url.encodedPath
        if (path.contains("auth/refresh") || path.contains("auth/login")) {
            return null
        }

        // Avoid infinite retry loops.
        if (responseCount(response) >= 2) {
            return null
        }

        val used = response.request.header("Authorization")?.removePrefix("Bearer ")
        val renewed = runBlocking { refresher.renew(slot, used) } as? TokenRefresher.Result.Renewed ?: return null
        return response.request.newBuilder()
            .header("Authorization", "Bearer ${renewed.accessToken}")
            .build()
    }

    private fun responseCount(response: Response): Int {
        var count = 1
        var prior = response.priorResponse
        while (prior != null) {
            count++
            prior = prior.priorResponse
        }
        return count
    }
}
