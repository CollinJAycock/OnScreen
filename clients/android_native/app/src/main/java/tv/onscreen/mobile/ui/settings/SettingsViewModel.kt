package tv.onscreen.mobile.ui.settings

import android.content.Context
import android.widget.Toast
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.backgroundScope
import tv.onscreen.mobile.cast.ChromecastCaps
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.prefs.PlaybackPrefs
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.data.repository.AuthRepository
import tv.onscreen.mobile.data.repository.PreferencesRepository
import tv.onscreen.mobile.i18n.AppLocales
import tv.onscreen.mobile.i18n.LanguageController
import tv.onscreen.mobile.playback.ReplayGainMode
import tv.onscreen.mobile.playback.SignOutTeardown
import javax.inject.Inject

@HiltViewModel
class SettingsViewModel @Inject constructor(
    private val prefs: PlaybackPrefs,
    private val server: ServerPrefs,
    private val auth: AuthRepository,
    private val downloads: OnScreenDownloadManager,
    private val preferences: PreferencesRepository,
    private val language: LanguageController,
    @ApplicationContext private val appContext: Context,
) : ViewModel() {

    private val _languageChoice = MutableStateFlow(language.choice())

    /** The app language picker: "en" / "es" / "zh-Hans", or null for the
     *  device's language. */
    val languageChoice: StateFlow<String?> = _languageChoice.asStateFlow()

    private val _languageSaveFailed = MutableStateFlow(false)

    /** The last pick couldn't be saved to the account (a server before v3
     *  answers 404): the language stays on this device and the row says so. */
    val languageSaveFailed: StateFlow<Boolean> = _languageSaveFailed.asStateFlow()

    init {
        // Opening Settings reads the account's preferences, which applies a
        // language chosen on another device (PreferencesRepository).
        viewModelScope.launch {
            try {
                preferences.fresh()
                _languageChoice.value = language.choice()
            } catch (_: Exception) {
                // Offline or signed out: the device's choice stands.
            }
        }
    }

    /** Switch the app's language at once (the activity is recreated in it),
     *  then save it to the account. The save runs detached so leaving
     *  Settings straight away doesn't cancel it; this ViewModel survives the
     *  recreation, so the row still shows when it failed. */
    fun chooseLanguage(tag: String?) {
        _languageChoice.value = tag
        _languageSaveFailed.value = false
        languageScope.launch {
            val saved = language.choose(tag) { preferences.setUiLanguage(it) }
            _languageSaveFailed.value = !saved
        }
    }

    val downloadOnWifiOnly: Flow<Boolean> = prefs.downloadOnWifiOnly
    val warnOnCellularStream: Flow<Boolean> = prefs.warnOnCellularStream

    /** Music ReplayGain (Settings → Playback). Applied live by
     *  PlaybackService's audio stage — a change reaches the playing track. */
    val replayGainMode: Flow<ReplayGainMode> = prefs.replayGainMode
    val replayGainPreampDb: Flow<Double> = prefs.replayGainPreampDb

    /** Chromecast quality: Auto (detected from the device) / 4K / HD. */
    val castQuality: Flow<ChromecastCaps.Quality> = prefs.castQuality

    fun setCastQuality(q: ChromecastCaps.Quality) {
        viewModelScope.launch { prefs.setCastQuality(q) }
    }

    /** Currently bound server URL (for the About row + the
     *  disconnect-confirm message). Empty when none — that should
     *  never happen on this screen since auth gating routes back to
     *  /pair, but kept defensive. */
    val serverUrl: Flow<String?> = server.serverUrl
    val username: Flow<String?> = server.username

    /** The name of the box at home while the app plays from there, else null.
     *  [serverUrl] is that one's address then, which nobody entered. */
    val boxInUse: Flow<String?> = server.boxInUse

    fun setDownloadOnWifiOnly(value: Boolean) {
        viewModelScope.launch { prefs.setDownloadOnWifiOnly(value) }
    }

    fun setWarnOnCellularStream(value: Boolean) {
        viewModelScope.launch { prefs.setWarnOnCellularStream(value) }
    }

    fun setReplayGainMode(mode: ReplayGainMode) {
        viewModelScope.launch { prefs.setReplayGainMode(mode) }
    }

    /** Snapped to the -6..+6 dB, 0.5 dB grid by PlaybackPrefs. */
    fun setReplayGainPreampDb(db: Double) {
        viewModelScope.launch { prefs.setReplayGainPreampDb(db) }
    }

    /** Sign out without forgetting the server URL — next launch
     *  starts at the pair screen with the server already filled in.
     *  AppNav reroutes to /pair the moment isLoggedIn flips false.
     *
     *  Goes through AuthRepository.logout so the refresh token is REVOKED
     *  server-side and the per-identity caches are dropped. Clearing local
     *  prefs alone (what this used to do) left the session valid on the
     *  server — a stolen refresh token kept working after the user signed
     *  out — and left the next user on this phone inheriting the previous
     *  one's cached preferences. */
    fun signOut() {
        // Stop background audio FIRST and synchronously — not inside the
        // detached andThen. Sign-out is the user's stop-everything control,
        // and PlaybackService is a process-lifetime MediaSessionService that
        // nothing else tears down: without this, music kept coming out of the
        // speaker with the signed-out account's title and artwork on the lock
        // screen. Doing it ahead of the network call means an unreachable
        // server cannot leave playback running.
        stopBackgroundAudio()
        // Downloads are erased too: the manifest is a process-wide singleton
        // with no owner field, so anything left behind is listed — and
        // playable offline — for whoever signs in next.
        auth.logoutDetached(onFailed = ::sayNotSignedOut, andThen = { downloads.cancelAllAndClear() })
    }

    /** Forget the server entirely (URL + tokens + user). Used when
     *  the operator wants to re-pair against a different deployment.
     *  Same nav effect as signOut — the absence of a server URL
     *  routes back to /pair, which then asks for the URL again. */
    fun disconnectServer() {
        stopBackgroundAudio()
        // Revoke + drop caches while the server URL still resolves, THEN
        // forget the URL — order matters, the logout call needs it. Media
        // downloaded from this server goes with it.
        auth.logoutDetached(onFailed = ::sayNotSignedOut, andThen = { origin ->
            downloads.cancelAllAndClear()
            // Compare-and-clear, not clearAll(): the revoke above can run for
            // many seconds against a dead server, during which the user may
            // already have entered a NEW server (and even signed in). Only
            // forget the server this action was about.
            server.clearAllIfUnchanged(origin)
        })
    }

    /** The sign-out couldn't be stored, so the phone is still signed in. A
     *  toast: the screen this was asked on is closed by then. */
    private suspend fun sayNotSignedOut() = withContext(Dispatchers.Main) {
        val text = AppLocales.localized(appContext).getString(R.string.settings_sign_out_failed)
        Toast.makeText(appContext, text, Toast.LENGTH_LONG).show()
    }

    /** Tear down the background-audio service and drop any cached playback
     *  credentials. Mirrors the TV client's SettingsViewModel.stopBackgroundAudio.
     *  Shared with the involuntary sign-out path (SignOutTeardown) so both tear
     *  down identically — see [SignOutTeardown.stopBackgroundAudio]. */
    private fun stopBackgroundAudio() {
        SignOutTeardown.stopBackgroundAudio(appContext)
    }
}

private val languageScope = backgroundScope("SettingsLanguage")
