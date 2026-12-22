package tv.onscreen.android.ui.setup

import com.google.common.truth.Truth.assertThat
import okhttp3.ResponseBody.Companion.toResponseBody
import org.junit.Test
import retrofit2.HttpException
import retrofit2.Response
import tv.onscreen.android.R
import tv.onscreen.android.i18n.AppLanguage
import tv.onscreen.android.i18n.TestStrings
import java.io.IOException

/** The 2FA code step's error line. Past the server's daily cap (401
 *  TOTP_LOCKED) even the right authenticator code is refused, and the screen
 *  said "Login failed", so a locked-out owner kept retyping a good code. */
class TotpVerifyErrorTest {

    private fun http(code: Int, body: String = "") =
        HttpException(Response.error<Unit>(code, body.toResponseBody(null)))

    private fun error(code: String) = """{"error":{"code":"$code","message":"m","request_id":"r"}}"""

    @Test
    fun `the daily cap says to use a recovery code`() {
        val res = totpVerifyErrorRes(http(401, error(TOTP_LOCKED)))
        assertThat(res).isEqualTo(R.string.totp_error_locked)
        assertThat(TestStrings.string(res)).contains("recovery code")
        assertThat(TestStrings.string(res, tag = AppLanguage.SPANISH)).contains("código de recuperación")
        assertThat(TestStrings.string(res, tag = AppLanguage.CHINESE)).contains("恢复码")
    }

    @Test
    fun `a wrong code or an expired challenge stays the generic line`() {
        assertThat(totpVerifyErrorRes(http(401, error("UNAUTHORIZED")))).isEqualTo(R.string.error_login)
        assertThat(totpVerifyErrorRes(http(401))).isEqualTo(R.string.error_login)
    }

    @Test
    fun `the code only counts on a 401`() {
        assertThat(totpVerifyErrorRes(http(429, error(TOTP_LOCKED)))).isEqualTo(R.string.error_login)
        assertThat(totpVerifyErrorRes(IOException("offline"))).isEqualTo(R.string.error_login)
    }
}
