package tv.onscreen.mobile.ui.pair

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.mockk
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.advanceUntilIdle
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import okhttp3.MediaType.Companion.toMediaTypeOrNull
import okhttp3.ResponseBody.Companion.toResponseBody
import org.junit.After
import org.junit.Before
import org.junit.Test
import retrofit2.HttpException
import retrofit2.Response
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.model.PairCodeResponse
import tv.onscreen.mobile.data.model.TokenPair
import tv.onscreen.mobile.data.repository.AuthRepository
import tv.onscreen.mobile.i18n.UiText

@OptIn(ExperimentalCoroutinesApi::class)
class PairViewModelTest {

    private val dispatcher = StandardTestDispatcher()

    @Before fun setUp() { Dispatchers.setMain(dispatcher) }
    @After  fun tearDown() { Dispatchers.resetMain() }

    /** VM with the stored-URL auto-resume quiesced (fresh install: no URL).
     *  Tests that exercise the resume itself stub getServerUrl explicitly. */
    private fun vm(auth: AuthRepository): PairViewModel {
        coEvery { auth.getServerUrl() } returns null
        return PairViewModel(auth)
    }

    private fun tokenPair() = TokenPair(
        access_token = "at", refresh_token = "rt", expires_at = "2026-01-01T00:00:00Z",
        user_id = "u1", username = "user", is_admin = false,
    )

    @Test
    fun `submitServerUrl normalizes naked host and reaches ServerReady when reachable`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.checkServer("https://onscreen.tv") } returns AuthRepository.CheckResult.Ok

        val vm = vm(auth)
        vm.submitServerUrl("onscreen.tv")
        advanceUntilIdle()

        assertThat(vm.state.value).isEqualTo(PairState.ServerReady())
    }

    @Test
    fun `submitServerUrl unreachable surfaces Error with the actual reason`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.checkServer(any()) } returns AuthRepository.CheckResult.Failed("UnknownHostException: broken.example")

        val vm = vm(auth)
        vm.submitServerUrl("https://broken.example")
        advanceUntilIdle()

        val s = vm.state.value
        assertThat(s).isInstanceOf(PairState.Error::class.java)
        // Surfacing the actual cause is the whole point — generic
        // "server unreachable" hid DNS / TLS / 4xx for too long.
        assertThat((s as PairState.Error).message).isEqualTo(
            UiText.res(
                R.string.pair_error_unreachable,
                "https://broken.example",
                "UnknownHostException: broken.example",
            ),
        )
    }

    @Test
    fun `submitServerUrl HTTP error carries the status and the address`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.checkServer(any()) } returns AuthRepository.CheckResult.HttpError(503)

        val vm = vm(auth)
        vm.submitServerUrl("https://srv.example")
        advanceUntilIdle()

        assertThat(vm.state.value).isEqualTo(
            PairState.Error(UiText.res(R.string.pair_error_http, 503, "https://srv.example")),
        )
    }

    @Test
    fun `submitServerUrl ignores blank input`() = runTest(dispatcher) {

        val auth = mockk<AuthRepository>()
        val vm = vm(auth)
        vm.submitServerUrl("   ")
        advanceUntilIdle()

        assertThat(vm.state.value).isEqualTo(PairState.NeedsServer)
    }

    @Test
    fun `loginWithPassword success transitions to Done`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.login("u", "p") } returns tokenPair()

        val vm = vm(auth)
        vm.loginWithPassword("u", "p")
        advanceUntilIdle()

        assertThat(vm.state.value).isEqualTo(PairState.Done)
    }

    @Test
    fun `loginWithPassword failure stays on ServerReady with inline error`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.login(any(), any()) } throws RuntimeException("bad credentials")

        val vm = vm(auth)
        vm.loginWithPassword("u", "p")
        advanceUntilIdle()

        // A failed login must keep the user on the sign-in choice screen
        // (server reachability is unchanged) so their typed credentials and
        // server URL aren't wiped — only an inline error is surfaced.
        val s = vm.state.value
        assertThat(s).isInstanceOf(PairState.ServerReady::class.java)
        // The server's message is shown as it was sent, never translated.
        assertThat((s as PairState.ServerReady).loginError).isEqualTo(UiText.raw("bad credentials"))
    }

    // Past the server's daily 2FA cap the right code is refused too; the code
    // step says to use a recovery code or ask an admin instead of "HTTP 401".
    @Test
    fun `verifyTotp past the daily cap says to use a recovery code`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.verifyTotp("c", "123456") } throws HttpException(
            Response.error<Any>(
                401,
                """{"error":{"code":"TOTP_LOCKED","message":"locked"}}"""
                    .toResponseBody("application/json".toMediaTypeOrNull()),
            ),
        )
        coEvery { auth.verifyTotp("c", "654321") } throws HttpException(
            Response.error<Any>(
                401,
                """{"error":{"code":"TOTP_SECRET_UNREADABLE","message":"use one of your recovery codes"}}"""
                    .toResponseBody("application/json".toMediaTypeOrNull()),
            ),
        )
        coEvery { auth.verifyTotp("c", "000000") } throws HttpException(
            Response.error<Any>(
                401,
                """{"error":{"code":"UNAUTHORIZED","message":"invalid code"}}"""
                    .toResponseBody("application/json".toMediaTypeOrNull()),
            ),
        )
        coEvery { auth.verifyTotp("c", "111111") } throws HttpException(
            Response.error<Any>(
                429,
                """{"error":{"code":"RATE_LIMITED","message":"rate limit exceeded"}}"""
                    .toResponseBody("application/json".toMediaTypeOrNull()),
            ),
        )

        val vm = vm(auth)
        vm.verifyTotp("c", "123456")
        advanceUntilIdle()
        assertThat(vm.state.value).isEqualTo(
            PairState.TotpRequired("c", UiText.res(R.string.pair_error_totp_locked), recoveryOnly = true),
        )

        // The server can't check authenticator codes for this account at all.
        vm.verifyTotp("c", "654321")
        advanceUntilIdle()
        assertThat(vm.state.value).isEqualTo(
            PairState.TotpRequired("c", UiText.raw("use one of your recovery codes"), recoveryOnly = true),
        )

        // A wrong code is only that: the server's message, and either kind may follow.
        vm.verifyTotp("c", "000000")
        advanceUntilIdle()
        assertThat(vm.state.value).isEqualTo(PairState.TotpRequired("c", UiText.raw("invalid code")))

        // Too many requests from this address: in words as well, not "HTTP 429".
        vm.verifyTotp("c", "111111")
        advanceUntilIdle()
        assertThat(vm.state.value).isEqualTo(PairState.TotpRequired("c", UiText.raw("rate limit exceeded")))
    }

    @Test
    fun `a code that comes too late goes back to the password`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.login("u", "p") } returns
            tokenPair().copy(totp_required = true, login_challenge_token = "c")
        // The error body can be read only once, so each try gets its own.
        coEvery { auth.verifyTotp("c", any()) } answers {
            throw HttpException(
                Response.error<Any>(
                    401,
                    """{"error":{"code":"UNAUTHORIZED","message":"invalid code"}}"""
                        .toResponseBody("application/json".toMediaTypeOrNull()),
                ),
            )
        }
        var now = 1_000L
        val vm = vm(auth)
        vm.clock = { now }
        vm.loginWithPassword("u", "p")
        advanceUntilIdle()

        now += PairViewModel.CHALLENGE_TTL_MS - 1
        vm.verifyTotp("c", "KTX4M-9QRWD")
        advanceUntilIdle()
        assertThat(vm.state.value).isEqualTo(PairState.TotpRequired("c", UiText.raw("invalid code")))

        now += 1
        vm.verifyTotp("c", "KTX4M-9QRWD")
        advanceUntilIdle()
        assertThat(vm.state.value)
            .isEqualTo(PairState.ServerReady(UiText.res(R.string.pair_error_totp_late)))
    }

    @Test
    fun `loginWithPassword failure without a message falls back to the translated line`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.login(any(), any()) } throws RuntimeException()

        val vm = vm(auth)
        vm.loginWithPassword("u", "p")
        advanceUntilIdle()

        assertThat((vm.state.value as PairState.ServerReady).loginError)
            .isEqualTo(UiText.res(R.string.pair_error_login))
    }

    @Test
    fun `startPairing emits WaitingForClaim with PIN then Done after poll resolves`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.startPairing() } returns PairCodeResponse(
            pin = "123456", device_token = "dt", expires_at = "2026-01-01T00:00:00Z",
        )
        coEvery { auth.pollPairing("dt") } returns AuthRepository.PollResult.Done(tokenPair())
        coEvery { auth.completePairing(any()) } returns Unit

        val vm = vm(auth)
        vm.startPairing()
        advanceUntilIdle()

        assertThat(vm.state.value).isEqualTo(PairState.Done)
    }

    @Test
    fun `pairing code expiry surfaces Error`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.startPairing() } returns PairCodeResponse(
            pin = "999999", device_token = "dt", expires_at = "2026-01-01T00:00:00Z",
        )
        coEvery { auth.pollPairing("dt") } returns AuthRepository.PollResult.Expired

        val vm = vm(auth)
        vm.startPairing()
        advanceUntilIdle()

        val s = vm.state.value
        assertThat(s).isEqualTo(PairState.Error(UiText.res(R.string.pair_error_expired)))
    }

    @Test
    fun `reset returns to NeedsServer`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.checkServer(any()) } returns AuthRepository.CheckResult.Ok

        val vm = vm(auth)
        vm.submitServerUrl("https://srv")
        advanceUntilIdle()
        assertThat(vm.state.value).isEqualTo(PairState.ServerReady())

        vm.reset()
        assertThat(vm.state.value).isEqualTo(PairState.NeedsServer)
    }

    // ── SSO bridge ───────────────────────────────────────────────────────

    @Test
    fun `startSsoBridge requests pair code, queues custom-tabs URL, polls`() =
        runTest(dispatcher) {
            val auth = mockk<AuthRepository>()
            coEvery { auth.getServerUrl() } returns "https://server.example"
            coEvery { auth.startPairing() } returns PairCodeResponse(
                pin = "987654",
                device_token = "dev-tok",
                expires_at = "2026-01-01T00:00:00Z",
            )
            // First poll already done — simulates the auto-claim
            // landing immediately after Custom Tabs opens.
            coEvery { auth.pollPairing("dev-tok") } returns
                AuthRepository.PollResult.Done(tokenPair())
            coEvery { auth.completePairing(any()) } returns Unit
            // Init auto-resumes the stored URL (see the resume tests); give
            // it a deterministic landing so the SSO flow starts from
            // ServerReady like it does in the app.
            coEvery { auth.checkServer("https://server.example") } returns AuthRepository.CheckResult.Ok

            val vm = PairViewModel(auth)
            vm.startSsoBridge(deviceName = "Pixel 8")
            advanceUntilIdle()

            // SSO URL surfaced for the screen to feed Custom Tabs.
            assertThat(vm.ssoLaunchUrl.value).isEqualTo(
                "https://server.example/pair?code=987654&auto=1&device_name=Pixel+8",
            )
            // Polling resolved → Done.
            assertThat(vm.state.value).isEqualTo(PairState.Done)
        }

    @Test
    fun `startSsoBridge surfaces Error when server URL is unset`() =
        runTest(dispatcher) {
            val auth = mockk<AuthRepository>()
            coEvery { auth.getServerUrl() } returns null

            val vm = vm(auth)
            vm.startSsoBridge()
            advanceUntilIdle()

            assertThat(vm.state.value).isEqualTo(PairState.Error(UiText.res(R.string.pair_error_no_server)))
            assertThat(vm.ssoLaunchUrl.value).isNull()

        }

    @Test
    fun `startSsoBridge refuses non-http server URLs`() = runTest(dispatcher) {
        // Defensive — server URL came from an earlier PairScreen
        // submission so should already be http(s), but guard against
        // a corrupted prefs blob (e.g. a downgraded build wrote
        // something weird).
        val auth = mockk<AuthRepository>()
        coEvery { auth.getServerUrl() } returns "file:///etc/hosts"
        coEvery { auth.checkServer(any()) } returns AuthRepository.CheckResult.Failed("unsupported scheme")

        val vm = PairViewModel(auth)
        vm.startSsoBridge()
        advanceUntilIdle()

        assertThat(vm.state.value).isInstanceOf(PairState.Error::class.java)
    }

    @Test
    fun `consumeSsoLaunchUrl clears the one-shot URL`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.getServerUrl() } returns "https://server.example"
        coEvery { auth.startPairing() } returns PairCodeResponse(
            pin = "111111", device_token = "tok", expires_at = "2026-01-01T00:00:00Z",
        )
        // Pending forever — the poll loop never resolves on its own.
        // We assert the URL surfaces, then call reset() to cancel the
        // infinite while(true)+delay(2000) loop. Without the reset,
        // runTest's end-of-body advanceUntilIdle would skip the virtual
        // delay forever and allocate until OOM.
        coEvery { auth.pollPairing(any()) } returns AuthRepository.PollResult.Pending
        coEvery { auth.checkServer("https://server.example") } returns AuthRepository.CheckResult.Ok

        val vm = PairViewModel(auth)
        vm.startSsoBridge()
        // Drain the immediate work (server-url check + startPairing +
        // first poll) but do NOT advanceUntilIdle: the polling loop is
        // unbounded under the Pending stub.
        dispatcher.scheduler.runCurrent()

        assertThat(vm.ssoLaunchUrl.value).isNotNull()
        vm.consumeSsoLaunchUrl()
        assertThat(vm.ssoLaunchUrl.value).isNull()

        vm.reset()
    }

    @Test
    fun `init auto-resumes a kept server URL to the sign-in step`() = runTest(dispatcher) {
        // Sign-out keeps the URL; the VM must consume it instead of opening
        // at NeedsServer (which made sign-out look like Forget server).
        val auth = mockk<AuthRepository>()
        coEvery { auth.getServerUrl() } returns "https://onscreen.tv"
        coEvery { auth.checkServer("https://onscreen.tv") } returns AuthRepository.CheckResult.Ok

        val vm = PairViewModel(auth)
        advanceUntilIdle()

        assertThat(vm.state.value).isEqualTo(PairState.ServerReady())
        assertThat(vm.knownServerUrl.value).isEqualTo("https://onscreen.tv")
    }

    @Test
    fun `init with unreachable kept URL falls back to entry with the URL known`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.getServerUrl() } returns "https://gone.example"
        coEvery { auth.checkServer(any()) } returns AuthRepository.CheckResult.Failed("UnknownHostException: gone.example")

        val vm = PairViewModel(auth)
        advanceUntilIdle()

        assertThat(vm.state.value).isInstanceOf(PairState.Error::class.java)
        // knownServerUrl feeds the prefill so the user edits, never retypes.
        assertThat(vm.knownServerUrl.value).isEqualTo("https://gone.example")
    }

    // ── pairing poll (matches the TV client's PairingFragment) ───────────

    private fun pairCode(pollAfter: Int = 2) = PairCodeResponse(
        pin = "424242", device_token = "dt", expires_at = "2026-01-01T00:00:00Z", poll_after = pollAfter,
    )

    @Test
    fun `a failed poll is shown on the waiting screen and cleared by the next answer`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.startPairing() } returns pairCode()
        coEvery { auth.pollPairing("dt") } returnsMany listOf(
            AuthRepository.PollResult.Failure("HTTP 502"),
            AuthRepository.PollResult.Pending,
        )

        val vm = vm(auth)
        vm.startPairing()
        dispatcher.scheduler.runCurrent()
        assertThat(vm.state.value).isEqualTo(
            PairState.WaitingForClaim("424242", UiText.res(R.string.pair_status_retry, "HTTP 502")),
        )

        dispatcher.scheduler.advanceTimeBy(PairViewModel.pollDelayMs(2_000, 1) + 1)
        assertThat(vm.state.value).isEqualTo(PairState.WaitingForClaim("424242"))
        vm.reset()
    }

    @Test
    fun `repeated poll failures stop pairing with an error`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.startPairing() } returns pairCode()
        coEvery { auth.pollPairing("dt") } returns AuthRepository.PollResult.Failure("HTTP 429")

        val vm = vm(auth)
        vm.startPairing()
        // Bounded: the loop ends by itself, so this returns.
        advanceUntilIdle()

        assertThat(vm.state.value).isEqualTo(PairState.Error(UiText.res(R.string.pair_error_poll, "HTTP 429")))
        coVerify(exactly = PairViewModel.MAX_POLL_FAILURES) { auth.pollPairing("dt") }
    }

    @Test
    fun `the poll follows poll_after within the clamp`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.startPairing() } returns pairCode(pollAfter = 60)
        coEvery { auth.pollPairing("dt") } returns AuthRepository.PollResult.Pending

        val vm = vm(auth)
        vm.startPairing()
        dispatcher.scheduler.runCurrent()
        // 60 s is clamped to MAX_POLL_S: polls at 0, 3, 6 and 9 s.
        dispatcher.scheduler.advanceTimeBy(9_001)
        coVerify(exactly = 4) { auth.pollPairing("dt") }
        vm.reset()
    }

    @Test
    fun `the poll waits while the screen is not visible`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.startPairing() } returns pairCode()
        coEvery { auth.pollPairing("dt") } returns AuthRepository.PollResult.Pending
        coEvery { auth.completePairing(any()) } returns Unit

        val vm = vm(auth)
        vm.setScreenVisible(false)
        vm.startPairing()
        dispatcher.scheduler.advanceTimeBy(60_000)
        coVerify(exactly = 0) { auth.pollPairing(any()) }

        coEvery { auth.pollPairing("dt") } returns AuthRepository.PollResult.Done(tokenPair())
        vm.setScreenVisible(true)
        dispatcher.scheduler.runCurrent()
        assertThat(vm.state.value).isEqualTo(PairState.Done)
    }

    @Test
    fun `poll backoff doubles per failure up to the cap`() {
        assertThat(PairViewModel.pollDelayMs(2_000, 0)).isEqualTo(2_000)
        assertThat(PairViewModel.pollDelayMs(2_000, 1)).isEqualTo(4_000)
        assertThat(PairViewModel.pollDelayMs(2_000, 3)).isEqualTo(16_000)
        assertThat(PairViewModel.pollDelayMs(2_000, 4)).isEqualTo(PairViewModel.MAX_BACKOFF_MS)
        assertThat(PairViewModel.pollDelayMs(3_000, 40)).isEqualTo(PairViewModel.MAX_BACKOFF_MS)
    }

    @Test
    fun `editServer returns to the entry step without forgetting the URL`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.getServerUrl() } returns "https://onscreen.tv"
        coEvery { auth.checkServer("https://onscreen.tv") } returns AuthRepository.CheckResult.Ok

        val vm = PairViewModel(auth)
        advanceUntilIdle()
        vm.editServer()

        assertThat(vm.state.value).isEqualTo(PairState.NeedsServer)
        assertThat(vm.knownServerUrl.value).isEqualTo("https://onscreen.tv")
    }
}
