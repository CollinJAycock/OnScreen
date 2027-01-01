package tv.onscreen.android.data.repository

import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.coVerifyOrder
import io.mockk.mockk
import kotlinx.coroutines.awaitCancellation
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.junit.Test
import tv.onscreen.android.data.api.ApiResponse
import tv.onscreen.android.data.api.AuthInterceptor
import tv.onscreen.android.data.api.OnScreenApi
import tv.onscreen.android.data.api.TokenRefresher
import tv.onscreen.android.data.home.HomeRepository
import tv.onscreen.android.data.home.Place
import tv.onscreen.android.data.home.ServerSignIn
import tv.onscreen.android.data.home.Servers
import tv.onscreen.android.data.home.Slot
import tv.onscreen.android.data.home.Way
import tv.onscreen.android.data.model.LogoutRequest
import tv.onscreen.android.data.model.TokenPair
import tv.onscreen.android.data.prefs.ServerPrefs

/** Sign-out clears the TV first and revokes afterwards, detached, against
 *  the server the session belonged to; sign-in stores its tokens before
 *  anything re-dials with them. */
class AuthRepositoryTest {

    private val authInterceptor = mockk<AuthInterceptor>(relaxed = true)

    private val signedIn = Servers(Slot.MAIN, ServerSignIn.of("https://old.example", "access-1", "refresh-1"))

    /** The user is already entering a new server once the TV is signed out. */
    private fun prefs(was: Servers = signedIn): ServerPrefs = mockk<ServerPrefs>(relaxed = true).also {
        coEvery { it.servers() } returnsMany listOf(was, Servers(Slot.MAIN, ServerSignIn.of("https://new.example")))
    }

    private fun repo(
        prefs: ServerPrefs,
        authApi: OnScreenApi = mockk(),
        api: OnScreenApi = mockk(), // the main client: sign-out must not use it
        notifications: NotificationsRepository = mockk(relaxed = true),
        home: HomeRepository = mockk(),
    ) = AuthRepository(
        api = api,
        refresher = TokenRefresher(prefs, { authApi }, authInterceptor),
        home = home,
        prefs = prefs,
        preferences = mockk(relaxed = true),
        capabilities = mockk(relaxed = true),
        notifications = notifications,
        authInterceptor = authInterceptor,
    )

    @Test
    fun `local auth is cleared at once even while the server never answers`() = runBlocking {
        val prefs = prefs()
        val authApi = mockk<OnScreenApi>().also {
            coEvery { it.refreshAt(any(), any()) } coAnswers { awaitCancellation() }
        }

        // Returns without waiting on the revoke (it used to wait out both
        // network calls before clearing anything).
        withTimeout(2_000) { repo(prefs, authApi).logout() }

        coVerify(exactly = 1) { prefs.clearAuth() }
        coVerify { authInterceptor.invalidateCache() }
    }

    @Test
    fun `a caller cancelled mid sign-out still leaves the TV signed out`() = runBlocking {
        // BACK, BACK finishing the activity cancels the scope sign-out runs on.
        val prefs = prefs()
        coEvery { prefs.servers() } coAnswers { delay(200); signedIn }
        val authApi = mockk<OnScreenApi>(relaxed = true)

        val job = launch { repo(prefs, authApi).logout() }
        delay(50)
        job.cancel()
        job.join()

        coVerify(exactly = 1) { prefs.clearAuth() }
    }

    @Test
    fun `the revoke rotates then revokes on the captured origin with the rotated pair`() = runBlocking {
        val prefs = prefs()
        val authApi = mockk<OnScreenApi>(relaxed = true).also {
            coEvery { it.refreshAt(any(), any()) } returns ApiResponse(TokenPair("access-2", "refresh-2"))
        }

        repo(prefs, authApi).logout()

        coVerify(timeout = 5_000) {
            authApi.logoutAt("https://old.example/api/v1/auth/logout", LogoutRequest("refresh-2"), "Bearer access-2")
        }
        coVerifyOrder {
            prefs.clearAuth()
            authApi.refreshAt("https://old.example/api/v1/auth/refresh", any())
            authApi.logoutAt(any(), any(), any())
        }
    }

    @Test
    fun `a failed rotation still revokes the stored pair`() = runBlocking {
        val prefs = prefs()
        val authApi = mockk<OnScreenApi>(relaxed = true).also {
            coEvery { it.refreshAt(any(), any()) } throws java.io.IOException("unreachable")
        }

        repo(prefs, authApi).logout()

        coVerify(timeout = 5_000) {
            authApi.logoutAt("https://old.example/api/v1/auth/logout", LogoutRequest("refresh-1"), "Bearer access-1")
        }
    }

    // ── Sign-in order ──────────────────────────────────────────────────────

    @Test
    fun `sign-in stores the tokens before it re-dials the notifications stream`() = runBlocking {
        // The re-dial used to go first: it went out bare, and its 401 had
        // TokenAuthenticator clear auth right after the sign-in's write.
        val prefs = prefs()
        io.mockk.every { prefs.serverUrl } returns kotlinx.coroutines.flow.flowOf("https://old.example")
        val api = mockk<OnScreenApi>().also {
            coEvery { it.login(any()) } returns ApiResponse(TokenPair("a", "r", user_id = "u1", username = "alice"))
        }
        val notifications = mockk<NotificationsRepository>(relaxed = true)
        val repo = repo(prefs, api = api, notifications = notifications)

        repo.login("alice", "pw")

        coVerifyOrder {
            prefs.setTokens("a", "r", any())
            prefs.setUser("u1", "alice")
            authInterceptor.invalidateCache()
            notifications.restartForIdentityChange()
        }
    }

    @Test
    fun `pairing stores the tokens before it re-dials the notifications stream`() = runBlocking {
        val prefs = prefs()
        val notifications = mockk<NotificationsRepository>(relaxed = true)
        val repo = repo(prefs, notifications = notifications)

        repo.completePairing(TokenPair("a", "r", user_id = "u1", username = "alice"))

        coVerifyOrder {
            prefs.setTokens("a", "r", any())
            authInterceptor.invalidateCache()
            notifications.restartForIdentityChange()
        }
    }

    // ── Server check ───────────────────────────────────────────────────────

    @Test
    fun `a server check cancelled mid-probe puts the previous URL back`() = runBlocking {
        // Cancel on the setup screen while connecting: the probe's
        // cancellation was swallowed and the restore then threw at once, so
        // the unverified URL stayed saved.
        val prefs = prefs()
        io.mockk.every { prefs.serverUrl } returns kotlinx.coroutines.flow.flowOf("http://10.0.0.5:7070")
        val api = mockk<OnScreenApi>().also {
            coEvery { it.healthCheck() } coAnswers { awaitCancellation() }
        }
        val repo = repo(prefs, api = api)

        val job = launch { repo.checkServer("http://typo.lan:7070") }
        delay(100)
        job.cancel()
        job.join()

        coVerifyOrder {
            prefs.setServerUrl("http://typo.lan:7070")
            prefs.setServerUrl("http://10.0.0.5:7070")
        }
    }

    @Test
    fun `a failed server check puts the previous URL back`() = runBlocking {
        val prefs = prefs()
        io.mockk.every { prefs.serverUrl } returns kotlinx.coroutines.flow.flowOf("http://10.0.0.5:7070")
        val api = mockk<OnScreenApi>().also {
            coEvery { it.healthCheck() } throws java.io.IOException("unreachable")
        }
        val repo = repo(prefs, api = api)

        org.junit.Assert.assertFalse(repo.checkServer("http://typo.lan:7070"))
        coVerify { prefs.setServerUrl("http://10.0.0.5:7070") }
    }

    @Test
    fun `nothing is revoked while the TV couldn't store that it is signed out`() = runBlocking {
        val prefs = prefs()
        coEvery { prefs.clearAuth() } throws java.io.IOException("no space left on device")
        val authApi = mockk<OnScreenApi>(relaxed = true)
        org.junit.Assert.assertThrows(java.io.IOException::class.java) { runBlocking { repo(prefs, authApi).logout() } }
        delay(200)
        coVerify(exactly = 0) { authApi.refreshAt(any(), any()) }
        coVerify(exactly = 0) { authApi.logoutAt(any(), any(), any()) }
    }

    // ── The box at home ────────────────────────────────────────────────────

    private val onBoth = Servers(
        Slot.BOX,
        main = ServerSignIn.of("https://old.example", "access-1", "refresh-1", userId = "anna"),
        box = ServerSignIn.of("http://192.168.1.20:7070", "access-box", "refresh-box", userId = "anna"),
    )

    @Test
    fun `sign-out revokes on the main server and on the box`() = runBlocking {
        val authApi = mockk<OnScreenApi>(relaxed = true).also {
            coEvery { it.refreshAt(any(), any()) } throws java.io.IOException("no rotation")
        }
        repo(prefs(onBoth), authApi, home = mockk { coEvery { isThere(onBoth) } returns Place("http://192.168.1.20:7070", Way(1L)) }).logout()

        coVerify(timeout = 5_000) {
            authApi.logoutAt("https://old.example/api/v1/auth/logout", LogoutRequest("refresh-1"), "Bearer access-1")
            authApi.logoutAt("http://192.168.1.20:7070/api/v1/auth/logout", LogoutRequest("refresh-box"), "Bearer access-box")
        }
    }

    @Test
    fun `away from home the box's address is told nothing`() = runBlocking {
        val authApi = mockk<OnScreenApi>(relaxed = true).also {
            coEvery { it.refreshAt(any(), any()) } throws java.io.IOException("no rotation")
        }
        repo(prefs(onBoth), authApi, home = mockk { coEvery { isThere(onBoth) } returns null }).logout()

        coVerify(timeout = 5_000) { authApi.logoutAt("https://old.example/api/v1/auth/logout", any(), any()) }
        delay(200)
        coVerify(exactly = 0) { authApi.refreshAt(match { "192.168." in it }, any()) }
        coVerify(exactly = 0) { authApi.logoutAt(match { "192.168." in it }, any(), any()) }
    }
}
