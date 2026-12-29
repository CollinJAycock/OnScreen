package tv.onscreen.mobile.ui.settings

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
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
import tv.onscreen.mobile.data.model.TotpSetupResponse
import tv.onscreen.mobile.data.model.TotpStatusResponse
import tv.onscreen.mobile.data.repository.AuthRepository
import tv.onscreen.mobile.i18n.UiText

@OptIn(ExperimentalCoroutinesApi::class)
class SecurityViewModelTest {

    private val dispatcher = StandardTestDispatcher()

    @Before fun setUp() { Dispatchers.setMain(dispatcher) }
    @After fun tearDown() { Dispatchers.resetMain() }

    private fun refused(message: String) = HttpException(
        Response.error<Any>(
            400,
            """{"error":{"code":"TOTP_BAD_CODE","message":"$message"}}"""
                .toResponseBody("application/json".toMediaTypeOrNull()),
        ),
    )

    // It used to say "HTTP 400" and nothing else.
    @Test
    fun `turning two-factor off says why a code was refused`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.totpStatus() } returns TotpStatusResponse(enabled = true, recovery_codes_remaining = 3)
        coEvery { auth.totpDisable("123456") } throws refused("use one of your recovery codes")

        val vm = SecurityViewModel(auth)
        advanceUntilIdle()
        vm.disable(" 123456 ")
        advanceUntilIdle()

        assertThat(vm.state.value)
            .isEqualTo(SecurityUiState.Enabled(3, UiText.raw("use one of your recovery codes")))
    }

    @Test
    fun `setting two-factor up says why a code was refused`() = runTest(dispatcher) {
        val auth = mockk<AuthRepository>()
        coEvery { auth.totpStatus() } returns TotpStatusResponse()
        coEvery { auth.totpSetup("pw") } returns TotpSetupResponse(otpauth_url = "otpauth://x", secret = "S")
        coEvery { auth.totpActivate("000000") } throws refused("invalid code")

        val vm = SecurityViewModel(auth)
        advanceUntilIdle()
        vm.startEnrol("pw")
        advanceUntilIdle()
        vm.confirm("000000")
        advanceUntilIdle()

        assertThat(vm.state.value)
            .isEqualTo(SecurityUiState.Enrolling("S", qrPngBase64 = null, error = UiText.raw("invalid code")))
    }
}
