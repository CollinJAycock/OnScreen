package tv.onscreen.mobile.data.api

import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.coVerifyOrder
import io.mockk.mockk
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.ResponseBody.Companion.toResponseBody
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.After
import org.junit.Before
import org.junit.Test
import retrofit2.HttpException
import retrofit2.Response
import tv.onscreen.mobile.data.downloads.DownloadOwner
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.prefs.ServerPrefs
import java.io.IOException
import tv.onscreen.mobile.data.home.ServerSignIn
import tv.onscreen.mobile.data.home.Servers
import tv.onscreen.mobile.data.home.Slot

/**
 * The involuntary sign-out: a refresh the server definitively rejects clears
 * the tokens and locks the downloads to the identity being signed out (read
 * before the wipe), instead of erasing them. A transient refresh failure
 * touches neither.
 */
class TokenAuthenticatorSignOutTest {

    private lateinit var server: MockWebServer

    @Before
    fun setUp() {
        server = MockWebServer().apply { start() }
    }

    @After
    fun tearDown() {
        server.shutdown()
    }

    private val downloads = mockk<OnScreenDownloadManager>(relaxed = true)

    private fun run(refreshFailure: Exception): ServerPrefs {
        val origin = server.url("/").toString().trimEnd('/')
        val prefs = mockk<ServerPrefs>(relaxed = true).also {
            coEvery { it.servers() } returns Servers(Slot.MAIN, ServerSignIn.of(origin, "at", "rt", userId = "u1"))
            coEvery { it.dropSignIn(Slot.MAIN, "rt") } returns true
        }
        val api = mockk<OnScreenApi>().also { coEvery { it.refreshAt(any(), any()) } throws refreshFailure }
        val interceptor = AuthInterceptor(prefs)
        // As in NetworkModule.
        val refresher = TokenRefresher(prefs, { api }, interceptor) { was ->
            downloads.lockForSignOut(DownloadOwner.of(was.url, was.userId))
        }
        val client = OkHttpClient.Builder()
            .addInterceptor(interceptor)
            .authenticator(TokenAuthenticator(prefs, refresher))
            .build()
        server.enqueue(MockResponse().setResponseCode(401))
        client.newCall(Request.Builder().url(server.url("/api/v1/hub")).build()).execute().close()
        return prefs
    }

    /** As the server says it; anything else isn't its word. */
    private fun rejected(code: Int) = HttpException(
        Response.error<Any>(
            code, """{"error":{"code":"UNAUTHORIZED","message":"authentication required"}}""".toResponseBody(null),
        ),
    )

    @Test
    fun `a rejected refresh locks the downloads to the signed-out identity`() {
        val prefs = run(rejected(401))
        val owner = DownloadOwner.of(server.url("/").toString(), "u1")

        coVerifyOrder {
            prefs.servers()
            prefs.dropSignIn(Slot.MAIN, "rt")
            downloads.lockForSignOut(owner)
        }
        coVerify(exactly = 0) { downloads.cancelAllAndClear() }
    }

    @Test
    fun `a transient refresh failure leaves auth and downloads alone`() {
        val prefs = run(IOException("handoff"))

        coVerify(exactly = 0) { prefs.dropSignIn(any(), any()) }
        coVerify(exactly = 0) { downloads.lockForSignOut(any()) }
    }
}
