package tv.onscreen.mobile.ui.player

import android.net.Uri
import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.every
import io.mockk.mockk
import io.mockk.mockkStatic
import io.mockk.spyk
import io.mockk.unmockkStatic
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.emptyFlow
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.TestScope
import kotlinx.coroutines.test.UnconfinedTestDispatcher
import kotlinx.coroutines.test.advanceUntilIdle
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Before
import org.junit.Test
import tv.onscreen.mobile.data.api.ApiResponse
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.downloads.DownloadEntry
import tv.onscreen.mobile.data.downloads.DownloadManifest
import tv.onscreen.mobile.data.downloads.DownloadStore
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.model.AudioStream
import tv.onscreen.mobile.data.model.ItemDetail
import tv.onscreen.mobile.data.model.ItemFile
import tv.onscreen.mobile.data.model.OptimizedVersion
import tv.onscreen.mobile.data.model.PlaybackDecision
import tv.onscreen.mobile.data.model.PlaybackDecisionRequest
import tv.onscreen.mobile.data.model.PlaybackStopEvent
import tv.onscreen.mobile.data.model.SubtitleStream
import tv.onscreen.mobile.data.model.TranscodeRequest
import tv.onscreen.mobile.data.model.TranscodeSession
import tv.onscreen.mobile.data.model.UserPreferences
import tv.onscreen.mobile.data.prefs.PlaybackPrefs
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.data.prefs.SubtitlePrefs
import tv.onscreen.mobile.data.prefs.SubtitleStyle
import tv.onscreen.mobile.data.repository.AudiobookRepository
import tv.onscreen.mobile.data.repository.ItemRepository
import tv.onscreen.mobile.data.repository.NotificationsRepository
import tv.onscreen.mobile.data.repository.PreferencesRepository
import tv.onscreen.mobile.data.repository.ServerCapabilitiesRepository
import tv.onscreen.mobile.data.repository.TranscodeRepository
import tv.onscreen.mobile.data.repository.TrickplayRepository
import tv.onscreen.mobile.data.repository.WatchLimitRepository

/**
 * Night mode and video speed, against a stand-in for the server: what it
 * echoes is what a session does, and one that predates them echoes nothing.
 */
@OptIn(ExperimentalCoroutinesApi::class)
class PlayerNightModeSpeedTest {

    private val dispatcher = StandardTestDispatcher()

    @Before fun setUp() {
        Dispatchers.setMain(dispatcher)
        // android.net.Uri is a stub in JVM tests.
        mockkStatic(Uri::class)
        every { Uri.encode(any()) } answers { firstArg() }
    }

    @After fun tearDown() {
        Dispatchers.resetMain()
        unmockkStatic(Uri::class)
    }

    // ── the server ────────────────────────────────────────────────────────

    private class Server(
        /** Whether it filters sound; false is also an older server. */
        val filters: Boolean = true,
        /** The fastest it converts at; null: an older server, no echo. */
        val fastest: Float? = 2f,
        /** Its verdict for the file without night mode; null: the call fails. */
        val verdict: PlaybackDecision? = PlaybackDecision("directPlay"),
    ) {
        val decisions = mutableListOf<PlaybackDecisionRequest>()
        val starts = mutableListOf<TranscodeRequest>()
        val stopped = mutableListOf<String>()

        /** Whether a session's sound comes out filtered, when it was asked
         *  for (a decision can promise what no worker then does). */
        var sessionsFilter = filters
        var startFailure: Exception? = null

        /** Holds the starts back while set (a cold ffmpeg start). */
        var gate: CompletableDeferred<Unit>? = null

        /** Holds the decisions back while set. */
        var decisionGate: CompletableDeferred<Unit>? = null

        private val api = mockk<OnScreenApi> {
            coEvery { playbackDecision(any(), any()) } coAnswers {
                val req = secondArg<PlaybackDecisionRequest>()
                decisions += req
                decisionGate?.await()
                val plain = verdict ?: throw java.io.IOException("no answer")
                val night = filters && req.night_mode == true
                ApiResponse(
                    when {
                        !night -> plain
                        plain.decision == "directPlay" -> PlaybackDecision(plain.source_decision ?: "directStream", night_mode = true)
                        else -> plain.copy(night_mode = true)
                    },
                )
            }
            coEvery { startTranscode(any(), any()) } coAnswers {
                val req = secondArg<TranscodeRequest>()
                starts += req
                val n = starts.size
                gate?.await()
                startFailure?.let { throw it }
                ApiResponse(
                    TranscodeSession(
                        session_id = "s$n", playlist_url = "/t/s$n.m3u8", token = "t$n",
                        start_offset_sec = req.position_ms / 1000.0,
                        night_mode = true.takeIf { sessionsFilter && req.night_mode == true },
                        playback_rate = req.playback_rate?.let { asked -> fastest?.let { minOf(asked, it) } },
                    ),
                )
            }
        }
        val repo: TranscodeRepository = spyk(TranscodeRepository(api)).also {
            every { it.stopDetached(any(), any()) } answers { stopped += firstArg<String>() }
        }
    }

    // ── the file and the view model ───────────────────────────────────────

    private val file = ItemFile(
        id = "f1", stream_url = "/media/stream/f1", stream_token = "st", container = "mkv",
        video_codec = "h264", audio_codec = "aac", resolution_h = 1080,
        audio_streams = listOf(
            AudioStream(1, "aac", 2, "eng", "English"),
            AudioStream(2, "aac", 2, "jpn", "Japanese"),
        ),
        subtitle_streams = listOf(
            SubtitleStream(3, "subrip", "eng", "English", false),
            SubtitleStream(4, "hdmv_pgs_subtitle", "eng", "Signs", false, image_based = true),
        ),
    )

    private fun movie(id: String = "movie", type: String = "movie", file: ItemFile = this.file) =
        ItemDetail(id = id, library_id = "l", title = "T", type = type, files = listOf(file))

    private val nightPref = MutableStateFlow(false)
    private val prefs = mockk<PlaybackPrefs>(relaxed = true).also {
        coEvery { it.getNightMode() } coAnswers { nightPref.value }
        coEvery { it.setNightMode(any()) } coAnswers { nightPref.value = firstArg() }
    }

    private fun downloads(entry: DownloadEntry? = null, on: java.io.File? = null): OnScreenDownloadManager {
        val store = mockk<DownloadStore>(relaxed = true)
        coEvery { store.load() } returns Unit
        coEvery { store.get(any()) } returns entry
        on?.let { every { store.fileFor(any()) } returns it }
        every { store.state } returns MutableStateFlow(DownloadManifest(entries = listOfNotNull(entry)))
        return mockk<OnScreenDownloadManager>().also { every { it.store } returns store }
    }

    private fun TestScope.viewModel(
        server: Server,
        item: ItemDetail = movie(),
        downloads: OnScreenDownloadManager = downloads(),
        stops: kotlinx.coroutines.flow.Flow<PlaybackStopEvent> = emptyFlow(),
    ): PlayerViewModel {
        val items = mockk<ItemRepository> {
            coEvery { getMarkers(any()) } returns emptyList()
            every { cachedItem(any()) } returns null
            coEvery { getItem(any()) } returns item
        }
        val serverPrefs = mockk<ServerPrefs>(relaxed = true) {
            coEvery { getServerUrl() } returns "http://srv"
            every { serverUrl } returns flowOf("http://srv")
            coEvery { getAssetToken() } returns "asset"
        }
        val vm = PlayerViewModel(
            items, server.repo,
            mockk<PreferencesRepository> { coEvery { get() } returns UserPreferences() },
            serverPrefs,
            mockk<SubtitlePrefs>(relaxed = true) { every { style } returns flowOf(SubtitleStyle.DEFAULT) },
            prefs, downloads,
            mockk<NotificationsRepository> {
                coEvery { subscribeProgressUpdates() } returns emptyFlow()
                coEvery { subscribePlaybackStops() } returns stops
            },
            mockk(relaxed = true),
            mockk<TrickplayRepository>(relaxed = true),
            mockk<WatchLimitRepository> { coEvery { get() } throws java.io.IOException() },
            mockk<AudiobookRepository>(relaxed = true),
            mockk<ServerCapabilitiesRepository> { coEvery { progressWithoutDuration() } returns false },
        )
        vm.elapsedRealtime = { now }
        vm.backgroundItemId = { null }
        backgroundScope.launch(UnconfinedTestDispatcher(testScheduler)) { vm.notices.collect { notices += it } }
        return vm
    }

    private var now = 1_000L
    private val notices = mutableListOf<PlaybackNotice>()

    /** A view model playing the film. */
    private fun TestScope.playing(server: Server, item: ItemDetail = movie()): PlayerViewModel =
        viewModel(server, item).also {
            it.prepare(item.id)
            advanceUntilIdle()
        }

    private val PlayerViewModel.ui get() = state.value
    private val PlayerViewModel.session get() = state.value.source as PlaybackSource.Hls

    private val remuxes = PlaybackDecision("directStream")
    private val converts = PlaybackDecision("transcode")

    // ── night mode: a title starting with it on ───────────────────────────

    @Test
    fun `with night mode on, a file this phone plays itself starts as a filtered remux`() = runTest(dispatcher) {
        nightPref.value = true
        val server = Server()
        val vm = playing(server)

        assertThat(server.decisions.single().night_mode).isTrue()
        val start = server.starts.single()
        assertThat(start.night_mode).isTrue()
        assertThat(start.video_copy).isTrue()
        assertThat(start.playback_rate).isNull()
        assertThat(vm.session.nightMode).isTrue()
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(notices).isEmpty()
    }

    @Test
    fun `with night mode off, neither call mentions it`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes)
        val vm = playing(server)

        assertThat(server.decisions.single().night_mode).isNull()
        assertThat(server.starts.single().night_mode).isNull()
        assertThat(server.starts.single().playback_rate).isNull()
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(vm.ui.nightModeOffered).isTrue()
    }

    @Test
    fun `an older server plays the file as it always did, and the switch shows off`() = runTest(dispatcher) {
        nightPref.value = true
        val server = Server(filters = false)
        val vm = playing(server)

        assertThat(vm.ui.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)
        assertThat(server.starts).isEmpty()
        assertThat(vm.ui.nightModeOn).isFalse()
        // Nobody switched anything just now.
        assertThat(notices).isEmpty()
    }

    @Test
    fun `a session an older server converts plays too, with the switch off`() = runTest(dispatcher) {
        nightPref.value = true
        val vm = playing(Server(filters = false, verdict = converts))

        assertThat(vm.session.nightMode).isFalse()
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(notices).isEmpty()
    }

    @Test
    fun `with no play decision, night mode still gets its session`() = runTest(dispatcher) {
        nightPref.value = true
        val server = Server(verdict = null)
        val vm = playing(server)

        // This phone's own decision is direct play, which has no filter.
        assertThat(server.starts.single().video_copy).isTrue()
        assertThat(server.starts.single().night_mode).isTrue()
        assertThat(vm.ui.nightModeOn).isTrue()
    }

    @Test
    fun `with no play decision and no filter, the file plays itself`() = runTest(dispatcher) {
        nightPref.value = true
        val server = Server(verdict = null, filters = false)
        val vm = playing(server)

        assertThat(vm.ui.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)
        assertThat(vm.hlsOffsetMs).isEqualTo(0L)
        // The session nobody plays is retired.
        assertThat(server.stopped).containsExactly("s1")
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(notices).isEmpty()
    }

    @Test
    fun `with no play decision and no session either, the file plays itself`() = runTest(dispatcher) {
        nightPref.value = true
        val server = Server(verdict = null).apply { startFailure = java.io.IOException("down") }
        val vm = playing(server)

        assertThat(vm.ui.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)
        assertThat(vm.ui.error).isNull()
    }

    @Test
    fun `sound-only items and silent videos never ask for it, and don't offer it`() = runTest(dispatcher) {
        nightPref.value = true
        val silent = file.copy(audio_codec = null, audio_streams = emptyList())
        val items = listOf(
            movie(type = "track"), movie(type = "audiobook_chapter"), movie(type = "podcast_episode"),
            movie(file = file.copy(video_codec = null)), movie(file = silent),
        )
        for (item in items) {
            val server = Server(verdict = remuxes)
            val vm = playing(server, item)
            assertThat(server.decisions.single().night_mode).isNull()
            assertThat(server.starts.single().night_mode).isNull()
            assertThat(vm.ui.nightModeOffered).isFalse()
        }
    }

    @Test
    fun `a downloaded video doesn't offer it, and keeps a speed picked for it`() = runTest(dispatcher) {
        nightPref.value = true
        val onDisk = java.io.File.createTempFile("onscreen-dl", ".mp4").apply { writeBytes(ByteArray(64)); deleteOnExit() }
        val entry = DownloadEntry(
            file_id = "f1", item_id = "movie", item_title = "T", item_type = "movie", container = "mp4",
            size_bytes = 64, downloaded_bytes = 64, status = "completed",
        )
        val server = Server()
        val vm = viewModel(server, downloads = downloads(entry, onDisk))
        vm.prepare("movie")
        advanceUntilIdle()

        assertThat((vm.ui.source as PlaybackSource.DirectPlay).url).startsWith("file://")
        assertThat(vm.ui.nightModeOffered).isFalse()
        vm.setNightMode(true, 5_000L)
        vm.setVideoSpeed(2f, 5_000L)
        advanceUntilIdle()
        assertThat(server.starts).isEmpty()
        assertThat(vm.ui.videoSpeed).isEqualTo(2f)
    }

    // ── night mode: switched while playing ────────────────────────────────

    @Test
    fun `switched on over a direct play, it carries on as a remux from here`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        val direct = vm.ui.source!!
        server.gate = CompletableDeferred()

        vm.setNightMode(true, currentPositionMs = 65_000L, directAudioRow = 1)
        advanceUntilIdle()

        // On its way: the switch shows on, the file still plays.
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(vm.ui.source).isSameInstanceAs(direct)
        assertThat(nightPref.value).isTrue()

        server.gate!!.complete(Unit)
        advanceUntilIdle()

        val start = server.starts.single()
        assertThat(start.position_ms).isEqualTo(65_000L)
        assertThat(start.video_copy).isTrue()
        assertThat(start.height).isEqualTo(0)
        assertThat(start.audio_stream_index).isEqualTo(1)
        assertThat(start.night_mode).isTrue()
        assertThat(start.burn_subtitle_stream_index).isNull()
        assertThat(vm.session.requestedMs).isEqualTo(65_000L)
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(vm.ui.pendingNightMode).isNull()
        assertThat(vm.ui.sessionAudioRow).isEqualTo(1)
        // The session has no subtitles of its own: they come in side-loaded.
        assertThat(vm.ui.subtitleTracks.first { it.trackId == "sub:emb:3" }.url).isNotNull()
        // The file's player goes quietly, and its pause carries over.
        assertThat(vm.isSwappedOut(direct)).isTrue()
        assertThat(vm.swappedOut(direct)).isTrue()
        assertThat(vm.isSwappedOut(direct)).isFalse()
        // A 409 or a failed version belongs to the player that's gone.
        assertThat(vm.escalateFromDirectPlay(0L)).isFalse()
        assertThat(notices).isEmpty()
    }

    @Test
    fun `a picture subtitle showing on a direct play is burned into the session`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)

        vm.setNightMode(true, 5_000L, directAudioRow = 0, directImageSubtitle = 4)
        advanceUntilIdle()

        val start = server.starts.single()
        assertThat(start.burn_subtitle_stream_index).isEqualTo(4)
        assertThat(start.video_copy).isFalse()
        assertThat(start.height).isEqualTo(1080)
        assertThat(vm.ui.burnedSubtitleIndex).isEqualTo(4)
        assertThat(vm.ui.nightModeOn).isTrue()
    }

    @Test
    fun `an older server restarts nothing, and the viewer is told`() = runTest(dispatcher) {
        for (verdict in listOf(PlaybackDecision("directPlay"), remuxes)) {
            notices.clear()
            nightPref.value = false
            val server = Server(filters = false, verdict = verdict)
            val vm = playing(server)
            val before = vm.ui.source
            val sessions = server.starts.size

            vm.setNightMode(true, 5_000L)
            advanceUntilIdle()

            assertThat(vm.ui.source).isSameInstanceAs(before)
            assertThat(server.starts).hasSize(sessions)
            assertThat(vm.ui.nightModeOn).isFalse()
            assertThat(notices).containsExactly(PlaybackNotice.NIGHT_MODE_UNAVAILABLE)
        }
    }

    @Test
    fun `a session that isn't filtered after all leaves the direct play running`() = runTest(dispatcher) {
        val server = Server().apply { sessionsFilter = false }
        val vm = playing(server)
        val direct = vm.ui.source

        vm.setNightMode(true, 5_000L)
        advanceUntilIdle()

        assertThat(vm.ui.source).isSameInstanceAs(direct)
        assertThat(server.stopped).containsExactly("s1")
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(vm.ui.pendingAudioRow).isNull()
        assertThat(notices).containsExactly(PlaybackNotice.NIGHT_MODE_UNAVAILABLE)
    }

    @Test
    fun `an unfiltered session still replaces the session it retired`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes).apply { sessionsFilter = false }
        val vm = playing(server)

        vm.setNightMode(true, 5_000L)
        advanceUntilIdle()

        assertThat(vm.session.playlistUrl).isEqualTo("http://srv/t/s2.m3u8")
        assertThat(server.stopped).containsExactly("s1")
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(notices).containsExactly(PlaybackNotice.NIGHT_MODE_UNAVAILABLE)
    }

    @Test
    fun `on a session it restarts like an audio switch, everything else kept`() = runTest(dispatcher) {
        val server = Server(verdict = converts)
        val vm = playing(server)
        vm.switchAudioStream(audioRow = 1, currentPositionMs = 1_000L)
        advanceUntilIdle()
        vm.pickImageSubtitle(4, currentPositionMs = 1_000L)
        advanceUntilIdle()
        val before = server.starts.last()

        // 3 s into a stream that opened at 2 s.
        vm.setNightMode(true, currentPositionMs = 3_000L)
        advanceUntilIdle()

        assertThat(server.starts.last())
            .isEqualTo(before.copy(position_ms = before.position_ms + 3_000L, night_mode = true))
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(vm.ui.sessionAudioRow).isEqualTo(1)
        assertThat(vm.ui.burnedSubtitleIndex).isEqualTo(4)

        // And off again: the same session without the filter, no questions.
        val asked = server.decisions.size
        vm.setNightMode(false, currentPositionMs = 0L)
        advanceUntilIdle()
        assertThat(server.starts.last().night_mode).isNull()
        assertThat(server.starts.last().audio_stream_index).isEqualTo(1)
        assertThat(server.decisions).hasSize(asked)
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(nightPref.value).isFalse()
        assertThat(notices).isEmpty()
    }

    @Test
    fun `later sessions of the title keep the filter`() = runTest(dispatcher) {
        nightPref.value = true
        val server = Server()
        val vm = playing(server)

        vm.switchAudioStream(audioRow = 1, currentPositionMs = 0L)
        advanceUntilIdle()
        vm.seekBeyondSession(900_000L)
        advanceUntilIdle()

        assertThat(server.starts).hasSize(3)
        assertThat(server.starts.all { it.night_mode == true }).isTrue()
        assertThat(vm.ui.nightModeOn).isTrue()
    }

    @Test
    fun `switched back off before its session starts, the file plays on`() = runTest(dispatcher) {
        val server = Server().apply { gate = CompletableDeferred() }
        val vm = playing(server)
        val direct = vm.ui.source

        vm.setNightMode(true, 5_000L)
        advanceUntilIdle()
        vm.setNightMode(false, 6_000L)
        assertThat(vm.ui.nightModeOn).isFalse()
        server.gate!!.complete(Unit)
        advanceUntilIdle()

        assertThat(vm.ui.source).isSameInstanceAs(direct)
        assertThat(server.stopped).containsExactly("s1")
        assertThat(notices).isEmpty()
    }

    @Test
    fun `an audio track picked while its session starts is the one it plays`() = runTest(dispatcher) {
        val gate = CompletableDeferred<Unit>()
        val server = Server().apply { this.gate = gate }
        val vm = playing(server)

        vm.setNightMode(true, 5_000L, directAudioRow = 0)
        advanceUntilIdle()
        vm.switchAudioStream(audioRow = 1, currentPositionMs = 6_000L)
        gate.complete(Unit)
        advanceUntilIdle()

        assertThat(vm.session.playlistUrl).isEqualTo("http://srv/t/s2.m3u8")
        assertThat(server.starts.last().audio_stream_index).isEqualTo(1)
        assertThat(server.starts.last().night_mode).isTrue()
        assertThat(vm.ui.sessionAudioRow).isEqualTo(1)
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(server.stopped).containsExactly("s1")
    }

    @Test
    fun `an audio track picked while the server is asked isn't undone by its answer`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes)
        val vm = playing(server)
        server.decisionGate = CompletableDeferred()

        vm.setNightMode(true, 0L)
        advanceUntilIdle()
        vm.switchAudioStream(audioRow = 1, currentPositionMs = 0L)
        advanceUntilIdle()
        server.decisionGate!!.complete(Unit)
        advanceUntilIdle()

        // One session for both picks: a later one would retire it.
        assertThat(server.starts).hasSize(2)
        assertThat(vm.session.playlistUrl).isEqualTo("http://srv/t/s2.m3u8")
        assertThat(vm.ui.sessionAudioRow).isEqualTo(1)
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(notices).isEmpty()
    }

    @Test
    fun `a session that doesn't start leaves what plays, and says so`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        val direct = vm.ui.source
        server.startFailure = java.io.IOException("down")

        vm.setNightMode(true, 5_000L)
        advanceUntilIdle()

        assertThat(vm.ui.source).isSameInstanceAs(direct)
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(vm.ui.error).isNull()
        assertThat(notices).containsExactly(PlaybackNotice.NIGHT_MODE_UNAVAILABLE)
    }

    @Test
    fun `over an optimized version it takes the source, converted as the server would`() = runTest(dispatcher) {
        val optimized = PlaybackDecision(
            decision = "directPlay", reason = "optimized_version", source_decision = "transcode",
            optimized_version = OptimizedVersion(id = "ov", stream_url = "/media/optimized/ov", stream_token = "o"),
        )
        val server = Server(verdict = optimized)
        val vm = playing(server)
        assertThat(vm.ui.source.isOptimized).isTrue()
        assertThat(vm.ui.audioStreams).isEmpty()

        vm.setNightMode(true, 5_000L)
        advanceUntilIdle()

        val start = server.starts.single()
        assertThat(start.video_copy).isFalse()
        assertThat(start.height).isEqualTo(1080)
        // The version's one track is the source's first.
        assertThat(start.audio_stream_index).isEqualTo(0)
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(vm.ui.audioStreams).hasSize(2)
        assertThat(vm.fallBackFromOptimized(0L)).isFalse()
    }

    @Test
    fun `while casting only the choice is remembered`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        val direct = vm.ui.source!!

        vm.rememberNightMode(true)
        advanceUntilIdle()
        assertThat(nightPref.value).isTrue()
        assertThat(vm.nightModeWanted).isTrue()
        assertThat(server.starts).isEmpty()

        // The cast ends: the phone picks it up there, filtered.
        vm.resumeAfterCast(90_000L)
        advanceUntilIdle()
        assertThat(server.starts.single().position_ms).isEqualTo(90_000L)
        assertThat(vm.ui.nightModeOn).isTrue()
        assertThat(vm.swappedOut(direct)).isTrue()
    }

    // ── speed ─────────────────────────────────────────────────────────────

    @Test
    fun `a file played directly changes speed at once`() = runTest(dispatcher) {
        val server = Server(fastest = null)
        val vm = playing(server)
        assertThat(vm.ui.videoSpeed).isEqualTo(1f)

        for (speed in VideoSpeed.PRESETS) {
            vm.setVideoSpeed(speed, 5_000L)
            assertThat(vm.ui.videoSpeed).isEqualTo(speed)
        }
        advanceUntilIdle()
        assertThat(server.starts).isEmpty()
        assertThat(notices).isEmpty()
    }

    @Test
    fun `a session restarts for a speed it can't keep up with, and only then`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes)
        val vm = playing(server)

        // Slower: the session has plenty.
        vm.setVideoSpeed(0.5f, 1_000L)
        advanceUntilIdle()
        assertThat(vm.ui.videoSpeed).isEqualTo(0.5f)
        assertThat(server.starts).hasSize(1)

        server.gate = CompletableDeferred()
        vm.setVideoSpeed(1.75f, currentPositionMs = 30_000L)
        advanceUntilIdle()
        // The old speed until a session that keeps up is here.
        assertThat(vm.ui.videoSpeed).isEqualTo(0.5f)
        assertThat(vm.ui.targetVideoSpeed).isEqualTo(1.75f)
        server.gate!!.complete(Unit)
        advanceUntilIdle()

        val start = server.starts.last()
        assertThat(start.playback_rate).isEqualTo(1.75f)
        assertThat(start.position_ms).isEqualTo(30_000L)
        assertThat(vm.session.maxSpeed).isEqualTo(1.75f)
        assertThat(vm.ui.videoSpeed).isEqualTo(1.75f)
        assertThat(vm.ui.pendingVideoSpeed).isNull()

        // Within what it was started for: no more sessions.
        vm.setVideoSpeed(1f, 0L)
        vm.setVideoSpeed(1.5f, 0L)
        advanceUntilIdle()
        assertThat(server.starts).hasSize(2)
        assertThat(vm.ui.videoSpeed).isEqualTo(1.5f)
        vm.setVideoSpeed(2f, 0L)
        advanceUntilIdle()
        assertThat(server.starts.last().playback_rate).isEqualTo(2f)
        assertThat(notices).isEmpty()
    }

    @Test
    fun `a server that doesn't convert faster puts it back to normal, and says so`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes, fastest = null)
        val vm = playing(server)

        vm.setVideoSpeed(1.5f, 5_000L)
        advanceUntilIdle()

        assertThat(vm.ui.videoSpeed).isEqualTo(1f)
        assertThat(vm.ui.targetVideoSpeed).isEqualTo(1f)
        assertThat(notices).containsExactly(PlaybackNotice.SPEED_UNAVAILABLE)

        // Slower than normal still works, and later sessions ask for nothing.
        vm.setVideoSpeed(0.75f, 0L)
        vm.switchAudioStream(1, 0L)
        advanceUntilIdle()
        assertThat(vm.ui.videoSpeed).isEqualTo(0.75f)
        assertThat(server.starts.last().playback_rate).isNull()
        assertThat(notices).hasSize(1)
    }

    @Test
    fun `a session that manages some of it plays at what it manages`() = runTest(dispatcher) {
        val vm = playing(Server(verdict = converts, fastest = 1.6f))

        vm.setVideoSpeed(2f, 5_000L)
        advanceUntilIdle()

        // 1.6 isn't a speed the picker has: the next one down.
        assertThat(vm.ui.videoSpeed).isEqualTo(1.5f)
        assertThat(notices).isEmpty()
    }

    @Test
    fun `a faster pick while a session starts replaces it, a slower one doesn't`() = runTest(dispatcher) {
        val gate = CompletableDeferred<Unit>()
        val server = Server(verdict = remuxes)
        val vm = playing(server)
        server.gate = gate

        vm.setVideoSpeed(1.25f, 0L)
        advanceUntilIdle()
        vm.setVideoSpeed(2f, 0L)
        advanceUntilIdle()
        assertThat(server.starts.map { it.playback_rate }).containsExactly(null, 1.25f, 2f).inOrder()
        vm.setVideoSpeed(1.5f, 0L)
        gate.complete(Unit)
        advanceUntilIdle()

        assertThat(server.starts).hasSize(3)
        assertThat(vm.session.playlistUrl).isEqualTo("http://srv/t/s3.m3u8")
        assertThat(vm.ui.videoSpeed).isEqualTo(1.5f)
        assertThat(server.stopped).containsExactly("s1", "s2")
    }

    @Test
    fun `every new session keeps up with the speed being watched at`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        vm.setVideoSpeed(1.5f, 0L)

        // Direct play at 1.5x, to a night mode session, to another track.
        vm.setNightMode(true, 5_000L)
        advanceUntilIdle()
        assertThat(server.starts.last().playback_rate).isEqualTo(1.5f)
        assertThat(vm.ui.videoSpeed).isEqualTo(1.5f)
        vm.switchAudioStream(1, 0L)
        advanceUntilIdle()
        assertThat(server.starts.last().playback_rate).isEqualTo(1.5f)
        assertThat(vm.ui.videoSpeed).isEqualTo(1.5f)
    }

    @Test
    fun `a faster session that doesn't start leaves the old speed`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes)
        val vm = playing(server)
        vm.setVideoSpeed(0.75f, 0L)
        val before = vm.ui.source
        server.startFailure = java.io.IOException("down")

        vm.setVideoSpeed(2f, 0L)
        advanceUntilIdle()

        assertThat(vm.ui.source).isSameInstanceAs(before)
        assertThat(vm.ui.videoSpeed).isEqualTo(0.75f)
        assertThat(vm.ui.targetVideoSpeed).isEqualTo(0.75f)
        assertThat(notices).containsExactly(PlaybackNotice.SPEED_UNAVAILABLE)
    }

    @Test
    fun `the next episode starts at the speed of the one before, once`() = runTest(dispatcher) {
        val first = playing(Server())
        first.setVideoSpeed(1.5f, 0L)
        first.handOffSpeed("next")
        now += 2_000L

        val server = Server(verdict = remuxes)
        val next = playing(server, movie(id = "next", type = "episode"))
        assertThat(server.starts.single().playback_rate).isEqualTo(1.5f)
        assertThat(next.ui.videoSpeed).isEqualTo(1.5f)

        // Closed and opened again: normal speed.
        assertThat(playing(Server(), movie(id = "next", type = "episode")).ui.videoSpeed).isEqualTo(1f)
    }

    @Test
    fun `an episode whose session can't go that fast starts at normal and says so`() = runTest(dispatcher) {
        VideoSpeedCarry.put("next", 2f, now)
        val vm = playing(Server(verdict = remuxes, fastest = null), movie(id = "next", type = "episode"))

        assertThat(vm.ui.videoSpeed).isEqualTo(1f)
        assertThat(notices).containsExactly(PlaybackNotice.SPEED_UNAVAILABLE)
    }

    @Test
    fun `a cast that ended picks the video up at the speed it had`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes)
        val vm = playing(server)
        vm.setVideoSpeed(1.25f, 0L)
        advanceUntilIdle()

        vm.resumeAfterCast(60_000L)
        advanceUntilIdle()

        assertThat(server.starts.last().playback_rate).isEqualTo(1.25f)
        assertThat(vm.ui.videoSpeed).isEqualTo(1.25f)
    }

    @Test
    fun `a switch that lands after an admin stop is not shown as pending`() = runTest(dispatcher) {
        val server = Server(verdict = remuxes)
        val vm = playing(server)
        server.gate = CompletableDeferred()
        vm.setNightMode(true, 0L)
        vm.setVideoSpeed(2f, 0L)
        advanceUntilIdle()

        vm.onStreamRefusedByAdminStop(tv.onscreen.mobile.i18n.UiText.raw("Stopped"))
        server.gate!!.complete(Unit)
        advanceUntilIdle()

        assertThat(vm.ui.error).isNotNull()
        assertThat(vm.ui.nightModeOn).isFalse()
        assertThat(vm.ui.pendingVideoSpeed).isNull()
        assertThat(notices).isEmpty()
    }
}
