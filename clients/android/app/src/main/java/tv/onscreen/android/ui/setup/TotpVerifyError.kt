package tv.onscreen.android.ui.setup

import androidx.annotation.StringRes
import retrofit2.HttpException
import tv.onscreen.android.R
import tv.onscreen.android.data.api.apiError

/** The server's error code for the daily second-factor cap. */
internal const val TOTP_LOCKED = "TOTP_LOCKED"

/** What the code step shows for a refused code. Past the server's daily cap
 *  (401 TOTP_LOCKED) every authenticator code is refused, the right one
 *  included, so "Login failed" kept the owner retyping a good code: say what
 *  still works, a recovery code (the code field takes one) or an admin's
 *  reset. Anything else stays the generic line. The phone app's
 *  totpVerifyError does the same. Reads the error body (single-read). */
@StringRes
internal fun totpVerifyErrorRes(e: Throwable): Int =
    if (e is HttpException && e.code() == 401 && e.apiError()?.code == TOTP_LOCKED) {
        R.string.totp_error_locked
    } else {
        R.string.error_login
    }
