package tv.onscreen.android.ui.settings

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.mockk
import io.mockk.slot
import okhttp3.ResponseBody.Companion.toResponseBody
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.advanceUntilIdle
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Before
import org.junit.Test
import tv.onscreen.android.data.model.ScrobbleStatusResponse
import tv.onscreen.android.data.model.UserPreferences
import tv.onscreen.android.data.prefs.ServerPrefs
import tv.onscreen.android.data.repository.AuthRepository
import tv.onscreen.android.data.repository.LanguageRepository
import io.mockk.every
import tv.onscreen.android.data.repository.PreferencesRepository
import tv.onscreen.android.data.repository.ScrobbleRepository

@OptIn(ExperimentalCoroutinesApi::class)
class SettingsViewModelTest {

    private val dispatcher = StandardTestDispatcher()

    @Before
    fun setUp() { Dispatchers.setMain(dispatcher) }

    @After
    fun tearDown() { Dispatchers.resetMain() }

    // load() always probes scrobble status; stub it so the other assertions
    // aren't disturbed.
    private fun scrobbleRepo(status: ScrobbleStatusResponse = ScrobbleStatusResponse()) =
        mockk<ScrobbleRepository>().also { coEvery { it.status() } returns status }

    /** Constructs the ViewModel with the two device-facing collaborators
     *  stubbed. logout() drives them (Watch Next clear + background-audio stop),
     *  so they are relaxed mocks rather than real objects. */
    private fun newViewModel(
        prefsRepo: PreferencesRepository,
        authRepo: AuthRepository,
        language: LanguageRepository = mockk(relaxed = true),
        prefs: ServerPrefs = mockk(relaxed = true),
    ) = SettingsViewModel(
        prefsRepo,
        authRepo,
        scrobbleRepo(),
        mockk(relaxed = true),
        mockk(relaxed = true),
        language,
        prefs,
    )

    @Test
    fun `load fetches preferences and stores identity`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        val authRepo = mockk<AuthRepository>()
        val saved = UserPreferences(preferred_audio_lang = "en")
        coEvery { prefsRepo.refresh() } returns saved

        val vm = newViewModel(prefsRepo, authRepo)
        vm.load(username = "alice", serverUrl = "http://server")
        advanceUntilIdle()

        val state = vm.uiState.value
        assertThat(state.preferences).isEqualTo(saved)
        assertThat(state.username).isEqualTo("alice")
        assertThat(state.serverUrl).isEqualTo("http://server")
        assertThat(state.loading).isFalse()
        assertThat(state.error).isNull()
    }

    @Test
    fun `load reflects linked scrobble status`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        val authRepo = mockk<AuthRepository>()
        coEvery { prefsRepo.refresh() } returns UserPreferences()

        val vm = SettingsViewModel(
            prefsRepo,
            authRepo,
            scrobbleRepo(ScrobbleStatusResponse(listenbrainz_linked = true, listenbrainz_enabled = true)),
            mockk(relaxed = true),
            mockk(relaxed = true),
            mockk(relaxed = true),
            mockk(relaxed = true),
        )
        vm.load(null, null)
        advanceUntilIdle()

        assertThat(vm.uiState.value.scrobbleLinked).isTrue()
        assertThat(vm.uiState.value.scrobbleEnabled).isTrue()
    }

    @Test
    fun `load records error when preferences fetch fails`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        val authRepo = mockk<AuthRepository>()
        coEvery { prefsRepo.refresh() } throws RuntimeException("boom")

        val vm = newViewModel(prefsRepo, authRepo)
        vm.load(null, null)
        advanceUntilIdle()

        assertThat(vm.uiState.value.error).isEqualTo(tv.onscreen.android.i18n.UiText.Raw("boom"))
        assertThat(vm.uiState.value.loading).isFalse()
    }

    @Test
    fun `savePreferences updates state and sets saved flag`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        val authRepo = mockk<AuthRepository>()
        val input = UserPreferences(preferred_audio_lang = "ja")
        val returned = UserPreferences(preferred_audio_lang = "ja", max_content_rating = "PG-13")
        coEvery { prefsRepo.set(input) } returns returned

        coEvery { prefsRepo.refresh() } returns UserPreferences()
        val vm = newViewModel(prefsRepo, authRepo)
        // savePreferences refuses to write until a load succeeded (the
        // form is read-only over unloaded defaults) — load first.
        vm.load(null, null)
        advanceUntilIdle()
        vm.savePreferences(input)
        // runCurrent (not advanceUntilIdle) runs the save body but does NOT advance
        // past the 2s scheduleSavedClear() delay, so the transient saved=true is observable.
        runCurrent()

        assertThat(vm.uiState.value.preferences).isEqualTo(returned)
        assertThat(vm.uiState.value.saved).isTrue()
    }

    @Test
    fun `clearSavedFlag only mutates when flag was set`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        val authRepo = mockk<AuthRepository>()
        val input = UserPreferences()
        coEvery { prefsRepo.set(input) } returns input
        coEvery { prefsRepo.refresh() } returns UserPreferences()

        val vm = newViewModel(prefsRepo, authRepo)
        vm.load(null, null)
        advanceUntilIdle()
        vm.clearSavedFlag()
        assertThat(vm.uiState.value.saved).isFalse()

        vm.savePreferences(input)
        // See savePreferences test: runCurrent keeps saved=true visible (no 2s clear).
        runCurrent()
        assertThat(vm.uiState.value.saved).isTrue()

        vm.clearSavedFlag()
        assertThat(vm.uiState.value.saved).isFalse()
    }

    @Test
    fun `linkListenBrainz trims token, enables, and reloads status`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        val authRepo = mockk<AuthRepository>()
        val scrobble = mockk<ScrobbleRepository>()
        coEvery { scrobble.setListenBrainz(any(), any()) } returns Unit
        coEvery { scrobble.status() } returns
            ScrobbleStatusResponse(listenbrainz_linked = true, listenbrainz_enabled = true)

        val vm = SettingsViewModel(prefsRepo, authRepo, scrobble, mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true))
        vm.linkListenBrainz("  tok123  ")
        advanceUntilIdle()

        coVerify { scrobble.setListenBrainz("tok123", true) }
        assertThat(vm.uiState.value.scrobbleLinked).isTrue()
    }

    @Test
    fun `unlinkListenBrainz clears with an empty token`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        val authRepo = mockk<AuthRepository>()
        val scrobble = mockk<ScrobbleRepository>()
        coEvery { scrobble.setListenBrainz(any(), any()) } returns Unit
        coEvery { scrobble.status() } returns ScrobbleStatusResponse()

        val vm = SettingsViewModel(
            prefsRepo, authRepo, scrobble, mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true), mockk(relaxed = true),
        )
        vm.unlinkListenBrainz()
        advanceUntilIdle()

        coVerify { scrobble.setListenBrainz("", false) }
        assertThat(vm.uiState.value.scrobbleLinked).isFalse()
    }

    // ── Signing out ────────────────────────────────────────────────────────

    @Test
    fun `a sign-out that couldn't be stored says so, and doesn't forget the server`() = runTest(dispatcher) {
        val authRepo = mockk<AuthRepository>()
        val prefs = mockk<ServerPrefs>(relaxed = true)
        coEvery { authRepo.logout() } throws java.io.IOException("no space left on device")
        val vm = newViewModel(mockk(), authRepo, prefs = prefs)
        assertThat(vm.logout()).isFalse()
        assertThat(vm.forgetServer()).isFalse()
        coVerify(exactly = 0) { prefs.clearAll() }

        coEvery { authRepo.logout() } returns Unit
        assertThat(vm.logout()).isTrue()
        assertThat(vm.forgetServer()).isTrue()
        coVerify(exactly = 1) { prefs.clearAll() }
    }

    // ── App language (v3) ──────────────────────────────────────────────────

    @Test
    fun `load shows this device's language choice`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        coEvery { prefsRepo.refresh() } returns UserPreferences()
        val language = mockk<LanguageRepository>(relaxed = true)
        every { language.choice() } returns "zh-Hans"
        val vm = newViewModel(prefsRepo, mockk(), language)

        vm.load(null, null)
        assertThat(vm.uiState.value.appLanguage).isEqualTo("zh-Hans")
        advanceUntilIdle()
        assertThat(vm.uiState.value.appLanguage).isEqualTo("zh-Hans")
    }

    @Test
    fun `a language pick shows at once and notes a save that failed`() = runTest(dispatcher) {
        val language = mockk<LanguageRepository>(relaxed = true)
        coEvery { language.choose("es") } returns false
        coEvery { language.choose(null) } returns true
        val vm = newViewModel(mockk(), mockk(), language)

        vm.chooseLanguage("es")
        assertThat(vm.uiState.value.appLanguage).isEqualTo("es")
        advanceUntilIdle()
        coVerify { language.choose("es") }
        assertThat(vm.uiState.value.languageSaveFailed).isTrue()

        // Device language: no choice, and this save went through.
        vm.chooseLanguage(null)
        advanceUntilIdle()
        assertThat(vm.uiState.value.appLanguage).isNull()
        assertThat(vm.uiState.value.languageSaveFailed).isFalse()
    }

    // ── Playback quality (v2.6) ─────────────────────────────────────────────

    @Test
    fun `saveQuality writes through the repository and shows the re-read profile`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        coEvery { prefsRepo.refresh() } returns UserPreferences()
        val after = UserPreferences(max_video_height = 720)
        val change = slot<(tv.onscreen.android.data.model.QualityProfileBody) -> tv.onscreen.android.data.model.QualityProfileBody>()
        coEvery { prefsRepo.setQualityProfile(capture(change)) } returns after
        val vm = newViewModel(prefsRepo, mockk())
        vm.load(null, null)
        advanceUntilIdle()

        vm.saveQuality { it.copy(max_video_height = 720) }
        runCurrent()

        assertThat(vm.uiState.value.preferences).isEqualTo(after)
        assertThat(vm.uiState.value.saved).isTrue()
        // The change touches its own field only.
        val base = tv.onscreen.android.data.model.QualityProfileBody(null, 8_000, 192, "hevc", true)
        assertThat(change.captured(base)).isEqualTo(base.copy(max_video_height = 720))
    }

    @Test
    fun `saveQuality shows the server's reason for a refused value`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        coEvery { prefsRepo.refresh() } returns UserPreferences()
        coEvery { prefsRepo.setQualityProfile(any()) } throws retrofit2.HttpException(
            retrofit2.Response.error<Unit>(
                400,
                """{"error":{"code":"BAD_REQUEST","message":"max_video_bitrate_kbps must be at least 200, or null for no limit"}}"""
                    .toResponseBody(null),
            ),
        )
        val vm = newViewModel(prefsRepo, mockk())
        vm.load(null, null)
        advanceUntilIdle()

        vm.saveQuality { it.copy(max_video_bitrate_kbps = 100) }
        advanceUntilIdle()

        assertThat(vm.uiState.value.error)
            .isEqualTo(tv.onscreen.android.i18n.UiText.Raw("max_video_bitrate_kbps must be at least 200, or null for no limit"))
        assertThat(vm.uiState.value.saved).isFalse()
    }

    @Test
    fun `saveQuality writes nothing before preferences loaded`() = runTest(dispatcher) {
        val prefsRepo = mockk<PreferencesRepository>()
        coEvery { prefsRepo.refresh() } throws java.io.IOException("offline")
        val vm = newViewModel(prefsRepo, mockk())
        vm.load(null, null)
        advanceUntilIdle()

        vm.saveQuality { it.copy(max_video_height = 720) }
        advanceUntilIdle()

        coVerify(exactly = 0) { prefsRepo.setQualityProfile(any()) }
    }
}
