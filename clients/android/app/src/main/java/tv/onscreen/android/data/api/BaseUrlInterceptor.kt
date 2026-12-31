package tv.onscreen.android.data.api

import kotlinx.coroutines.runBlocking
import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.Interceptor
import okhttp3.Response
import tv.onscreen.android.data.prefs.ServerPrefs

/**
 * Rewrites the placeholder base URL (http://localhost/) to the actual
 * server URL stored in preferences. This allows Retrofit to be created
 * at DI time before the user configures a server.
 *
 * Only requests still aimed at the placeholder host are rewritten.
 * The same OkHttp client is Coil's HTTP backend, and it loads absolute
 * third-party image URLs (M3U channel logos, external artwork) —
 * rewriting those would mis-route them to the media server (404 →
 * placeholder tile). Anything with a real host passes through untouched.
 */
class BaseUrlInterceptor(
    private val prefs: ServerPrefs,
    private val gate: () -> ServerGate = { ServerGate.NONE },
) : Interceptor {

    override fun intercept(chain: Interceptor.Chain): Response {
        val original = chain.request()

        if (!isPlaceholder(original.url)) {
            return chain.proceed(original)
        }

        // The first request since the app started waits until it's decided
        // whether it goes to the main server or to the box at home.
        val serverUrl = runBlocking {
            gate().settle()
            prefs.getServerUrl()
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
        return chain.proceed(newRequest)
    }

    companion object {
        /** Placeholder base URL Retrofit is built with at DI time — see NetworkModule. */
        const val PLACEHOLDER_BASE_URL = "http://localhost/"

        /** Only that very address: `http://localhost:7070` is a server (an
         *  emulator behind `adb reverse`), and an absolute URL to it names
         *  that one, whichever is in use by then. */
        fun isPlaceholder(url: HttpUrl): Boolean =
            url.host.equals("localhost", ignoreCase = true) && url.port == 80 && !url.isHttps
    }
}
