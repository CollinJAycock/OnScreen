package tv.onscreen.mobile.data.repository

import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.mockk
import kotlinx.coroutines.test.runTest
import org.junit.Assert.assertEquals
import org.junit.Test
import tv.onscreen.mobile.data.api.ApiResponse
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.model.TotpSetupRequest
import tv.onscreen.mobile.data.model.TotpSetupResponse

/** 2FA enrolment carries the account's current password: the server refuses a
 *  setup without it, so a session alone can't enrol its own authenticator. */
class AuthRepositoryTotpSetupTest {

    private val api = mockk<OnScreenApi>(relaxed = true)
    private val repo = AuthRepository(
        api, mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true),
        mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true),
    )

    @Test
    fun `setup sends the current password`() = runTest {
        coEvery { api.totpSetup(any()) } returns ApiResponse(TotpSetupResponse("otpauth://totp/x", "SECRET"))

        val s = repo.totpSetup("correct horse")

        assertEquals("SECRET", s.secret)
        coVerify { api.totpSetup(TotpSetupRequest("correct horse")) }
    }
}
