package tv.onscreen.android.ui.playback

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.mockk
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.TestScope
import kotlinx.coroutines.test.advanceUntilIdle
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import okhttp3.ResponseBody.Companion.toResponseBody
import org.junit.After
import org.junit.Before
import org.junit.Test
import retrofit2.HttpException
import retrofit2.Response
import tv.onscreen.android.data.api.ApiResponse
import tv.onscreen.android.data.api.OnScreenApi
import tv.onscreen.android.data.api.PlaybackStop
import tv.onscreen.android.data.model.AudioStream
import tv.onscreen.android.data.model.ItemDetail
import tv.onscreen.android.data.model.ItemFile
import tv.onscreen.android.data.model.OptimizedVersion
import tv.onscreen.android.data.model.PlaybackDecision
import tv.onscreen.android.data.model.PlaybackDecisionRequest
import tv.onscreen.android.data.model.SubtitleStream
import tv.onscreen.android.data.model.TranscodeRequest
import tv.onscreen.android.data.model.TranscodeSession
import tv.onscreen.android.data.model.UserPreferences
import tv.onscreen.android.data.model.WatchLimitData
import tv.onscreen.android.data.prefs.ServerPrefs
import tv.onscreen.android.data.repository.ItemRepository
import tv.onscreen.android.data.repository.PreferencesRepository
import tv.onscreen.android.data.repository.TranscodeRepository
import tv.onscreen.android.data.repository.WatchLimitRepository

/**
 * Night mode and video speed: what the player asks the server for, and how the
 * stream changes when one of them does mid-play.
 */
@OptIn(ExperimentalCoroutinesApi::class)
class StreamSwitchTest {

    private val dispatcher = StandardTestDispatcher()

    @Before
    fun setUp() = Dispatchers.setMain(dispatcher)

    @After
    fun tearDown() = Dispatchers.resetMain()

    /** A server: its verdict for the file as it is, and what it can do. */
    private class Server(
        var verdict: String? = "directPlay",
        /** Filters the sound for night mode; false is an older server too. */
        var nightMode: Boolean = true,
        /** Converts for another speed; false is an older server. */
        var speeds: Boolean = true,
    ) {
        val decisions = mutableListOf<PlaybackDecisionRequest>()
        val starts = mutableListOf<TranscodeRequest>()
        var optimized: OptimizedVersion? = null
        var startFailure: Exception? = null

        /** The start leaves night mode out although the decision had it. */
        var forgetsNightMode = false

        val api: OnScreenApi = mockk(relaxed = true) {
            coEvery { playbackDecision(any(), any()) } answers {
                val body = secondArg<PlaybackDecisionRequest>()
                decisions += body
                val filtered = nightMode && body.night_mode == true
                val version = optimized?.takeUnless { filtered }
                ApiResponse(
                    PlaybackDecision(
                        decision = when {
                            verdict == null -> throw java.io.IOException("unreachable")
                            version != null -> "directPlay"
                            filtered && verdict == "directPlay" -> "directStream"
                            else -> verdict!!
                        },
                        file_id = "f",
                        reason = version?.let { PlaybackDecision.REASON_OPTIMIZED_VERSION },
                        optimized_version = version,
                        source_decision = version?.let { verdict },
                        night_mode = filtered,
                    ),
                )
            }
            coEvery { startTranscode(any(), any()) } answers {
                startFailure?.let { throw it }
                val body = secondArg<TranscodeRequest>()
                starts += body
                ApiResponse(
                    TranscodeSession(
                        session_id = "s${starts.size}",
                        playlist_url = "/s${starts.size}.m3u8",
                        token = "t${starts.size}",
                        start_offset_sec = body.position_ms / 1000.0,
                        night_mode = nightMode && !forgetsNightMode && body.night_mode == true,
                        playback_rate = body.playback_rate.takeIf { speeds },
                    ),
                )
            }
        }
    }

    private fun file() = ItemFile(
        id = "f",
        stream_url = "/media/files/f.mkv",
        container = "mkv",
        video_codec = "hevc",
        audio_codec = "aac",
        resolution_h = 2160,
        stream_token = "st",
        audio_streams = listOf(AudioStream(1, "aac", 6, "en", "English"), AudioStream(2, "aac", 2, "es", "Spanish")),
        subtitle_streams = listOf(SubtitleStream(3, "hdmv_pgs_subtitle", "en", "English", false, image_based = true)),
    )

    private val prefs: ServerPrefs = mockk(relaxed = true)

    /** A view model that has opened [file] on [server] at 60 s. */
    private fun TestScope.playing(
        server: Server,
        nightMode: Boolean = false,
        speed: Float = 1f,
        type: String = "movie",
        file: ItemFile = file(),
    ): PlaybackViewModel {
        coEvery { prefs.nightMode() } returns nightMode
        val items = mockk<ItemRepository>()
        coEvery { items.getMarkers(any()) } returns emptyList()
        coEvery { items.getItem("i") } returns
            ItemDetail(id = "i", library_id = "l", title = "T", type = type, files = listOf(file))
        val saved = mockk<PreferencesRepository>()
        coEvery { saved.get(any()) } returns UserPreferences()
        val limits = mockk<WatchLimitRepository>()
        coEvery { limits.get() } returns WatchLimitData(null, null, null, 0, null, allowed = true, reason = null)
        val vm = PlaybackViewModel(items, TranscodeRepository(server.api), saved, limits, prefs, mockk(relaxed = true))
        vm.prepare("i", startMs = 60_000L, serverUrl = "http://srv", videoSpeed = speed)
        advanceUntilIdle()
        return vm
    }

    private val PlaybackViewModel.hls get() = uiState.value.source as PlaybackSource.Hls
    private val PlaybackViewModel.direct get() = uiState.value.source as PlaybackSource.DirectPlay

    private fun TestScope.switchNight(
        vm: PlaybackViewModel,
        on: Boolean,
        atMs: Long,
        audio: Int? = 0,
        burn: Int? = null,
    ) {
        vm.setNightMode(on, audio, burn) { atMs }
        advanceUntilIdle()
    }

    // ── Night mode ──────────────────────────────────────────────────────

    @Test
    fun `night mode off asks for nothing new`() = runTest(dispatcher) {
        val server = Server(verdict = "transcode")
        playing(server)

        assertThat(server.decisions.single().night_mode).isNull()
        assertThat(server.starts.single().night_mode).isNull()
        assertThat(server.starts.single().playback_rate).isNull()
    }

    @Test
    fun `remembered as on, a file that direct plays is remuxed with its sound filtered`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server, nightMode = true)

        assertThat(server.decisions.single().night_mode).isTrue()
        val start = server.starts.single()
        assertThat(start.night_mode).isTrue()
        assertThat(start.video_copy).isTrue()
        assertThat(start.position_ms).isEqualTo(60_000L)
        assertThat(vm.hls.nightMode).isTrue()
    }

    @Test
    fun `remembered as on, a server that can't plays the file as ever and says nothing`() = runTest(dispatcher) {
        val server = Server(nightMode = false)
        val vm = playing(server, nightMode = true)

        assertThat(vm.direct.url).isEqualTo("http://srv/media/files/f.mkv")
        assertThat(server.starts).isEmpty()
        assertThat(vm.streamNotice.value).isNull()
    }

    @Test
    fun `with no decision, night mode still starts a session that copies the video`() = runTest(dispatcher) {
        val server = Server(verdict = null)
        val vm = playing(server, nightMode = true)

        val start = server.starts.single()
        assertThat(start.night_mode).isTrue()
        assertThat(start.video_copy).isTrue()
        assertThat(vm.hls.nightMode).isTrue()
    }

    @Test
    fun `switched on during direct play, the stream goes on where it is with the same tracks`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        vm.direct

        switchNight(vm, on = true, atMs = 95_000L, audio = 1)

        val start = server.starts.single()
        assertThat(start).isEqualTo(
            TranscodeRequest(
                file_id = "f", height = 0, position_ms = 95_000L, video_copy = true, audio_stream_index = 1,
                supports_hevc = start.supports_hevc, supports_av1 = start.supports_av1, night_mode = true,
            ),
        )
        assertThat(vm.hls.nightMode).isTrue()
        assertThat(vm.hls.keepsPause).isTrue()
        assertThat(vm.hls.offsetMs).isEqualTo(95_000L)
        assertThat(vm.streamNotice.value).isNull()
        coVerify(exactly = 1) { prefs.setNightMode(true) }
    }

    @Test
    fun `a picture subtitle on screen is burned in`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)

        switchNight(vm, on = true, atMs = 95_000L, burn = 3)

        val start = server.starts.single()
        assertThat(start.burn_subtitle_stream_index).isEqualTo(3)
        assertThat(start.video_copy).isFalse()
        assertThat(vm.uiState.value.burnedSubtitleIndex).isEqualTo(3)
    }

    @Test
    fun `switched on where the server can't, the video plays on and the viewer is told`() = runTest(dispatcher) {
        val server = Server(nightMode = false)
        val vm = playing(server)
        val before = vm.uiState.value.source

        switchNight(vm, on = true, atMs = 95_000L)

        assertThat(vm.uiState.value.source).isSameInstanceAs(before)
        assertThat(server.starts).isEmpty()
        assertThat(vm.streamNotice.value).isEqualTo(StreamNotice.NIGHT_MODE_UNAVAILABLE)
        // Still wanted, for a video that can.
        coVerify(exactly = 1) { prefs.setNightMode(true) }

        vm.streamNoticeShown()
        assertThat(vm.streamNotice.value).isNull()
    }

    @Test
    fun `a session whose sound isn't filtered after all never shows as on`() = runTest(dispatcher) {
        val server = Server().apply { forgetsNightMode = true }
        val vm = playing(server)

        switchNight(vm, on = true, atMs = 95_000L)

        assertThat(vm.hls.nightMode).isFalse()
        assertThat(vm.streamNotice.value).isEqualTo(StreamNotice.NIGHT_MODE_UNAVAILABLE)
    }

    @Test
    fun `switched on in a session, the quality, audio track and burned in subtitle stay`() = runTest(dispatcher) {
        val server = Server(verdict = "transcode")
        val vm = playing(server)
        vm.switchAudioStream(1, 5_000L)
        advanceUntilIdle()
        vm.pickImageSubtitle(3, 5_000L)
        advanceUntilIdle()
        val before = server.starts.last()

        switchNight(vm, on = true, atMs = 100_000L)

        assertThat(server.starts.last()).isEqualTo(before.copy(position_ms = 100_000L, night_mode = true))
        assertThat(vm.hls.nightMode).isTrue()
        assertThat(vm.uiState.value.burnedSubtitleIndex).isEqualTo(3)
    }

    @Test
    fun `a seek and an audio switch keep the sound filtered`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server, nightMode = true)

        vm.reissueAt(10_000L)
        advanceUntilIdle()
        vm.switchAudioStream(1, 0L)
        advanceUntilIdle()

        assertThat(server.starts.map { it.night_mode }).containsExactly(true, true, true)
        assertThat(vm.hls.nightMode).isTrue()
        // These play on, as ever: only its own switch keeps a pause.
        assertThat(vm.hls.keepsPause).isFalse()
    }

    @Test
    fun `switched off, the file plays again from where the session was`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server, nightMode = true)

        switchNight(vm, on = false, atMs = 120_000L)

        assertThat(server.decisions.last().night_mode).isNull()
        assertThat(vm.direct).isEqualTo(
            PlaybackSource.DirectPlay("http://srv/media/files/f.mkv", startMs = 120_000L, keepsPause = true),
        )
        assertThat(vm.hlsOffsetMs).isEqualTo(0L)
        assertThat(vm.sessionAudioOrdinal).isNull()
        assertThat(vm.activeSessionId).isNull()
        coVerify(exactly = 1) { prefs.setNightMode(false) }
        // Fire-and-forget on the application scope.
        coVerify(timeout = 2_000, exactly = 1) { server.api.stopTranscode("s1", "t1") }
    }

    @Test
    fun `switched off, a file the device can't play stays a session`() = runTest(dispatcher) {
        val server = Server(verdict = "transcode")
        val vm = playing(server, nightMode = true)

        switchNight(vm, on = false, atMs = 120_000L)

        assertThat(server.starts).hasSize(2)
        assertThat(server.starts.last()).isEqualTo(server.starts.first().copy(position_ms = 120_000L, night_mode = null))
        assertThat(vm.hls.nightMode).isFalse()
        assertThat(vm.streamNotice.value).isNull()
    }

    @Test
    fun `switched off, an optimized version is played unless another track is on`() = runTest(dispatcher) {
        val server = Server(verdict = "transcode")
        server.optimized = OptimizedVersion(id = "ov", stream_url = "/media/optimized/ov", stream_token = "ot")
        val vm = playing(server, nightMode = true)

        switchNight(vm, on = false, atMs = 120_000L)
        assertThat(vm.direct.optimized).isTrue()
        assertThat(vm.playsOptimized).isTrue()

        // The version carries only the first audio track.
        switchNight(vm, on = true, atMs = 121_000L)
        vm.switchAudioStream(1, 0L)
        advanceUntilIdle()
        switchNight(vm, on = false, atMs = 122_000L)
        assertThat(vm.hls.nightMode).isFalse()
        assertThat(server.starts.last().audio_stream_index).isEqualTo(1)
    }

    @Test
    fun `a file that failed to play directly isn't gone back to`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        vm.fallbackFromDirectPlay(70_000L)
        advanceUntilIdle()

        switchNight(vm, on = true, atMs = 80_000L)
        assertThat(vm.hls.nightMode).isTrue()
        switchNight(vm, on = false, atMs = 90_000L)

        assertThat(vm.hls.nightMode).isFalse()
        assertThat(server.starts.last().video_copy).isFalse()
        assertThat(server.starts.last().night_mode).isNull()
    }

    @Test
    fun `on and straight off again ends up off`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)

        vm.setNightMode(true, 0, null) { 70_000L }
        vm.setNightMode(false, 0, null) { 71_000L }
        advanceUntilIdle()

        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)
        assertThat(server.starts).isEmpty()
        assertThat(vm.streamNotice.value).isNull()
        coVerify { prefs.setNightMode(false) }
    }

    @Test
    fun `with the player gone nothing is started`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)

        vm.setNightMode(true, 0, null) { null }
        advanceUntilIdle()

        assertThat(server.starts).isEmpty()
    }

    @Test
    fun `an admin stop on the switch ends playback`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        server.startFailure = HttpException(
            Response.error<Unit>(
                403,
                """{"error":{"code":"PLAYBACK_STOPPED","message":"Playback was stopped by the server admin"}}"""
                    .toResponseBody(null),
            ),
        )

        switchNight(vm, on = true, atMs = 70_000L)

        assertThat(PlaybackStop.isSentinel(vm.uiState.value.error)).isTrue()
        assertThat(vm.streamNotice.value).isNull()
    }

    @Test
    fun `music never asks for night mode or a speed`() = runTest(dispatcher) {
        val server = Server()
        val track = file().copy(video_codec = null)
        val vm = playing(server, nightMode = true, speed = 2f, type = "track", file = track)

        vm.setVideoSpeed(1.5f, 0L)
        switchNight(vm, on = true, atMs = 0L)

        assertThat(server.decisions.single().night_mode).isNull()
        assertThat(vm.uiState.value.videoSpeed).isEqualTo(1f)
        coVerify(exactly = 0) { prefs.setNightMode(any()) }
    }

    // ── Speed ───────────────────────────────────────────────────────────

    @Test
    fun `a file played directly changes speed without the server`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        val source = vm.direct

        vm.setVideoSpeed(2f, 70_000L)
        advanceUntilIdle()

        assertThat(vm.uiState.value.videoSpeed).isEqualTo(2f)
        assertThat(vm.uiState.value.source).isSameInstanceAs(source)
        assertThat(server.starts).isEmpty()
    }

    @Test
    fun `a session is started again for a speed above what it is converted for`() = runTest(dispatcher) {
        val server = Server(verdict = "transcode")
        val vm = playing(server)

        // Slower needs nothing.
        vm.setVideoSpeed(0.5f, 70_000L)
        advanceUntilIdle()
        assertThat(server.starts).hasSize(1)
        assertThat(vm.uiState.value.videoSpeed).isEqualTo(0.5f)

        vm.setVideoSpeed(1.5f, 70_000L)
        advanceUntilIdle()
        assertThat(server.starts).hasSize(2)
        assertThat(server.starts.last()).isEqualTo(
            server.starts.first().copy(position_ms = 70_000L, playback_rate = 1.5),
        )
        assertThat(vm.uiState.value.videoSpeed).isEqualTo(1.5f)
        assertThat(vm.hls.keepsPause).isTrue()

        // Up to that speed it keeps up as it is.
        listOf(1.25f, 1f, 1.5f).forEach {
            vm.setVideoSpeed(it, 80_000L)
            advanceUntilIdle()
            assertThat(vm.uiState.value.videoSpeed).isEqualTo(it)
        }
        assertThat(server.starts).hasSize(2)
        assertThat(vm.streamNotice.value).isNull()
    }

    @Test
    fun `an older server puts the speed back to normal and the viewer is told`() = runTest(dispatcher) {
        val server = Server(verdict = "transcode", speeds = false)
        val vm = playing(server)

        vm.setVideoSpeed(2f, 70_000L)
        advanceUntilIdle()

        assertThat(vm.uiState.value.videoSpeed).isEqualTo(1f)
        assertThat(vm.streamNotice.value).isEqualTo(StreamNotice.SPEED_UNAVAILABLE)

        // A seek doesn't ask again.
        vm.reissueAt(10_000L)
        advanceUntilIdle()
        assertThat(server.starts.last().playback_rate).isNull()
    }

    @Test
    fun `a restart that fails leaves the speed as it was`() = runTest(dispatcher) {
        val server = Server(verdict = "transcode")
        val vm = playing(server)
        vm.setVideoSpeed(1.5f, 70_000L)
        advanceUntilIdle()
        val source = vm.hls
        server.startFailure = java.io.IOException("gone")

        vm.setVideoSpeed(2f, 80_000L)
        advanceUntilIdle()

        assertThat(vm.uiState.value.videoSpeed).isEqualTo(1.5f)
        assertThat(vm.uiState.value.source).isSameInstanceAs(source)
        assertThat(vm.streamNotice.value).isEqualTo(StreamNotice.SPEED_UNAVAILABLE)
    }

    @Test
    fun `the next episode opens at the speed of the last`() = runTest(dispatcher) {
        val direct = playing(Server(), speed = 1.5f, type = "episode")
        assertThat(direct.uiState.value.videoSpeed).isEqualTo(1.5f)

        val server = Server(verdict = "transcode")
        val converted = playing(server, speed = 1.5f, type = "episode")
        assertThat(server.starts.single().playback_rate).isEqualTo(1.5)
        assertThat(converted.uiState.value.videoSpeed).isEqualTo(1.5f)

        val old = playing(Server(verdict = "transcode", speeds = false), speed = 1.5f, type = "episode")
        assertThat(old.uiState.value.videoSpeed).isEqualTo(1f)
        assertThat(old.streamNotice.value).isEqualTo(StreamNotice.SPEED_UNAVAILABLE)
    }

    @Test
    fun `seeks, fallbacks and night mode keep the speed`() = runTest(dispatcher) {
        val server = Server()
        val vm = playing(server)
        vm.setVideoSpeed(1.75f, 70_000L)
        advanceUntilIdle()

        switchNight(vm, on = true, atMs = 75_000L)
        vm.reissueAt(10_000L)
        advanceUntilIdle()
        assertThat(server.starts.map { it.playback_rate }).containsExactly(1.75, 1.75)
        assertThat(vm.uiState.value.videoSpeed).isEqualTo(1.75f)

        switchNight(vm, on = false, atMs = 80_000L)
        assertThat(vm.direct.startMs).isEqualTo(80_000L)
        assertThat(vm.uiState.value.videoSpeed).isEqualTo(1.75f)

        vm.fallbackFromDirectPlay(90_000L)
        advanceUntilIdle()
        assertThat(server.starts.last().playback_rate).isEqualTo(1.75)
        assertThat(vm.uiState.value.videoSpeed).isEqualTo(1.75f)
    }
}
