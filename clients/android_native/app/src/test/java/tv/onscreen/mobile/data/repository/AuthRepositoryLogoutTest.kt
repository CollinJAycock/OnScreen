package tv.onscreen.mobile.data.repository

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.mockk
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.runTest
import org.junit.Test
import tv.onscreen.mobile.data.api.ApiResponse
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.api.TokenRefresher
import tv.onscreen.mobile.data.home.HomeRepository
import tv.onscreen.mobile.data.home.Place
import tv.onscreen.mobile.data.home.ServerSignIn
import tv.onscreen.mobile.data.home.Servers
import tv.onscreen.mobile.data.home.Slot
import tv.onscreen.mobile.data.home.Way
import tv.onscreen.mobile.data.model.LogoutRequest
import tv.onscreen.mobile.data.model.TokenPair
import tv.onscreen.mobile.data.prefs.ServerPrefs

/** Sign-out runs after local auth is wiped, while the user may already be
 *  entering a different server. Its refresh + revoke must go to the server the
 *  session came from, never to whatever URL is configured by then. */
@OptIn(ExperimentalCoroutinesApi::class)
class AuthRepositoryLogoutTest {

    private fun rotated() = TokenPair(
        access_token = "at2", refresh_token = "rt2",
        expires_at = "2026-01-01T00:00:00Z",
        user_id = "u1", username = "alice", is_admin = false,
    )

    private fun repo(api: OnScreenApi, prefs: ServerPrefs, home: HomeRepository = mockk()) = AuthRepository(
        // The main client: sign-out must not use it, its authenticator would
        // retry a 401 with whatever is stored by then.
        mockk(), prefs, mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true),
        mockk(relaxed = true), TokenRefresher(prefs, { api }, mockk(relaxed = true)), home,
    )

    @Test
    fun `it signs out on the box at home as well, but only at home`() = runTest {
        val api = mockk<OnScreenApi>(relaxed = true)
        coEvery { api.refreshAt(any(), any()) } throws java.io.IOException("no rotation")
        val onBoth = Servers(
            Slot.BOX,
            main = ServerSignIn.of("https://old.example:8443", "at-old", "rt-old", userId = "u1"),
            box = ServerSignIn.of("http://192.168.1.20:7070", "at-box", "rt-box", userId = "u1"),
        )
        val prefs = mockk<ServerPrefs>(relaxed = true)
        coEvery { prefs.servers() } returns onBoth

        // Elsewhere that address can be somebody else's.
        repo(api, prefs, mockk { coEvery { isThere(onBoth) } returns null }).logout()
        coVerify { api.logoutAt("https://old.example:8443/api/v1/auth/logout", LogoutRequest("rt-old"), "Bearer at-old") }
        coVerify(exactly = 0) { api.refreshAt(match { "192.168." in it }, any()) }
        coVerify(exactly = 0) { api.logoutAt(match { "192.168." in it }, any(), any()) }

        repo(api, prefs, mockk { coEvery { isThere(onBoth) } returns Place("http://192.168.1.20:7070", Way(1L)) }).logout()
        coVerify { api.logoutAt("http://192.168.1.20:7070/api/v1/auth/logout", LogoutRequest("rt-box"), "Bearer at-box") }
    }

    @Test
    fun `a sign-out that couldn't be stored says so, and nothing is revoked or erased`() = kotlinx.coroutines.runBlocking {
        val api = mockk<OnScreenApi>(relaxed = true)
        val prefs = mockk<ServerPrefs>(relaxed = true)
        coEvery { prefs.servers() } returns Servers(Slot.MAIN, ServerSignIn.of("https://media.example", "at", "rt"))
        coEvery { prefs.clearAuth() } throws java.io.IOException("no space left on device")
        val said = kotlinx.coroutines.CompletableDeferred<Unit>()
        var erased = false

        repo(api, prefs).logoutDetached(onFailed = { said.complete(Unit) }, andThen = { erased = true })

        kotlinx.coroutines.withTimeout(5_000) { said.await() }
        assertThat(erased).isFalse()
        coVerify(exactly = 0) { api.refreshAt(any(), any()) }
        coVerify(exactly = 0) { api.logoutAt(any(), any(), any()) }
    }

    @Test
    fun `logout pins refresh and revoke to the original origin even if the server changes mid-flight`() = runTest {
        val api = mockk<OnScreenApi>(relaxed = true)
        val prefs = mockk<ServerPrefs>(relaxed = true)
        // First read (captured at sign-out start) is the old server; every
        // later read sees the new one the user typed while this ran.
        coEvery { prefs.servers() } returnsMany listOf(
            Servers(Slot.MAIN, ServerSignIn.of("https://old.example:8443", "at-old", "rt-old")),
            Servers(Slot.MAIN, ServerSignIn.of("https://new.example")),
        )
        coEvery { api.refreshAt(any(), any()) } returns ApiResponse(rotated())

        val repo = repo(api, prefs)
        repo.logout()

        coVerify { api.refreshAt("https://old.example:8443/api/v1/auth/refresh", any()) }
        coVerify {
            api.logoutAt("https://old.example:8443/api/v1/auth/logout", any(), "Bearer at2")
        }
        // Never through the placeholder-base route, which re-reads the URL.
        coVerify(exactly = 0) { api.refresh(any()) }
        coVerify(exactly = 0) { api.logout(any(), any()) }
    }

    @Test
    fun `detached logout hands the captured origin to the follow-up`() = kotlinx.coroutines.runBlocking {
        // runBlocking, not runTest: the detached scope runs on real IO threads,
        // and runTest's virtual clock would fire the timeout immediately.
        val api = mockk<OnScreenApi>(relaxed = true)
        val prefs = mockk<ServerPrefs>(relaxed = true)
        coEvery { prefs.servers() } returnsMany listOf(
            Servers(Slot.MAIN, ServerSignIn.of("http://10.0.0.5:7070/")),
            Servers(Slot.MAIN, ServerSignIn.of("http://other:7070")),
        )

        val repo = repo(api, prefs)
        val got = kotlinx.coroutines.CompletableDeferred<String?>()
        repo.logoutDetached(andThen = { origin -> got.complete(origin) })

        assertThat(kotlinx.coroutines.withTimeout(5_000) { got.await() }).isEqualTo("http://10.0.0.5:7070")
    }
}
