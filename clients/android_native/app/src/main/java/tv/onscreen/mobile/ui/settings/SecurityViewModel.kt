package tv.onscreen.mobile.ui.settings

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import retrofit2.HttpException
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.api.apiError
import tv.onscreen.mobile.data.repository.AuthRepository
import tv.onscreen.mobile.i18n.UiText
import javax.inject.Inject

/** UI state for the 2FA enrolment flow on the phone. */
sealed interface SecurityUiState {
    data object Loading : SecurityUiState
    data class Disabled(val error: UiText? = null) : SecurityUiState
    data class Enrolling(
        val secret: String,
        val qrPngBase64: String?,
        val error: UiText? = null,
    ) : SecurityUiState
    data class Recovery(val codes: List<String>) : SecurityUiState
    data class Enabled(val recoveryRemaining: Int, val error: UiText? = null) : SecurityUiState
}

@HiltViewModel
class SecurityViewModel @Inject constructor(
    private val auth: AuthRepository,
) : ViewModel() {

    private val _state = MutableStateFlow<SecurityUiState>(SecurityUiState.Loading)
    val state: StateFlow<SecurityUiState> = _state.asStateFlow()

    // True while an enrol/confirm/disable request is in flight so the screen
    // can disable its submit buttons and avoid a double-tap firing two requests.
    private val _busy = MutableStateFlow(false)
    val busy: StateFlow<Boolean> = _busy.asStateFlow()

    init { loadStatus() }

    fun loadStatus() {
        viewModelScope.launch {
            _state.value = try {
                val s = auth.totpStatus()
                if (s.enabled) SecurityUiState.Enabled(s.recovery_codes_remaining)
                else SecurityUiState.Disabled()
            } catch (e: Exception) {
                SecurityUiState.Disabled(e.message?.let(UiText::raw))
            }
        }
    }

    /** Starts enrolment. The server asks for the account's current password
     *  first (a session alone must not be able to enrol an authenticator);
     *  a wrong one comes back as the server's message. */
    fun startEnrol(password: String) {
        if (_busy.value || password.isEmpty()) return
        viewModelScope.launch {
            _busy.value = true
            _state.value = try {
                val s = auth.totpSetup(password)
                SecurityUiState.Enrolling(secret = s.secret, qrPngBase64 = s.qr_png)
            } catch (e: Exception) {
                SecurityUiState.Disabled(e.serverMessage().orRes(R.string.security_setup_failed))
            } finally {
                _busy.value = false
            }
        }
    }

    fun confirm(code: String) {
        if (_busy.value) return
        val cur = _state.value as? SecurityUiState.Enrolling ?: return
        viewModelScope.launch {
            _busy.value = true
            _state.value = try {
                SecurityUiState.Recovery(auth.totpActivate(code.trim()).recovery_codes)
            } catch (e: Exception) {
                cur.copy(error = e.serverMessage().orRes(R.string.security_code_mismatch))
            } finally {
                _busy.value = false
            }
        }
    }

    /** Called after the user acknowledges they saved their recovery
     *  codes — re-loads status to land on the Enabled view. */
    fun finishEnrol() = loadStatus()

    fun disable(code: String) {
        if (_busy.value) return
        val cur = _state.value as? SecurityUiState.Enabled ?: return
        viewModelScope.launch {
            _busy.value = true
            try {
                auth.totpDisable(code.trim())
                loadStatus()
            } catch (e: Exception) {
                _state.value = cur.copy(error = e.serverMessage().orRes(R.string.security_code_mismatch))
            } finally {
                _busy.value = false
            }
        }
    }
}

/** The server's message when there is one (shown as sent), else [fallback]. */
private fun String?.orRes(fallback: Int): UiText = this?.let(UiText::raw) ?: UiText.res(fallback)

/** The message of the server's error envelope for an HTTP error (e.g.
 *  "password incorrect"), else the exception's own message. */
private fun Exception.serverMessage(): String? =
    (this as? HttpException)?.apiError()?.message?.takeIf { it.isNotBlank() } ?: message

