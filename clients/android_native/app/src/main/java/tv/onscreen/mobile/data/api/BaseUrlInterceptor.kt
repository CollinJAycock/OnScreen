package tv.onscreen.mobile.data.api

import kotlinx.coroutines.runBlocking
import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.Interceptor
import okhttp3.Response
import tv.onscreen.mobile.data.home.ItemServers
import tv.onscreen.mobile.data.home.Slot
import tv.onscreen.mobile.data.prefs.ServerPrefs

/**
 * Rewrites the placeholder base URL (http://localhost/) to the actual
 * server URL stored in preferences. This allows Retrofit to be created
 * at DI time before the user configures a server.
 */
class BaseUrlInterceptor(
    private val prefs: ServerPrefs,
    /** Which titles are of which server; null: all of the one in use
     *  (tests). */
    private val items: ItemServers? = null,
    private val gate: () -> ServerGate = { ServerGate.NONE },
) : Interceptor {

    override fun intercept(chain: Interceptor.Chain): Response {
        val original = chain.request()

        // Only rewrite the placeholder host Retrofit was built with. Absolute
        // URLs (e.g. an external image URL a server response carries, loaded
        // through the shared Coil client) must pass through untouched —
        // otherwise their host gets rewritten to the configured server, the
        // image 404s, and AuthInterceptor (which runs after this) attaches the
        // Bearer to that mis-routed external request.
        if (!isPlaceholder(original.url)) {
            return chain.proceed(original)
        }

        // The first request since the app started waits until it's decided
        // whether it goes to the main server or to the box at home.
        var slot: Slot? = null
        val serverUrl = runBlocking {
            gate().settle()
            items?.ofRequest(original.url)?.let { slot = it; prefs.servers()[it].url } ?: prefs.getServerUrl()
        }

        if (serverUrl.isNullOrEmpty()) {
            return chain.proceed(original)
        }

        val baseUrl = serverUrl.toHttpUrlOrNull() ?: return chain.proceed(original)

        val newUrl = original.url.newBuilder()
            .scheme(baseUrl.scheme)
            .host(baseUrl.host)
            .port(baseUrl.port)
            .build()

        val newRequest = original.newBuilder().url(newUrl).build()
        val response = chain.proceed(newRequest)
        slot?.let { if (response.isSuccessful) runBlocking { items?.answered(original.url, it) } }
        return response
    }

    companion object {
        /** The placeholder Retrofit's baseUrl ("http://localhost/") uses.
         *  Only that very address: `http://localhost:7070` is a server (an
         *  emulator behind `adb reverse`), and an absolute URL to it names
         *  that one, whichever is in use by then. */
        fun isPlaceholder(url: HttpUrl): Boolean =
            url.host.equals("localhost", ignoreCase = true) && url.port == 80 && !url.isHttps
    }
}
