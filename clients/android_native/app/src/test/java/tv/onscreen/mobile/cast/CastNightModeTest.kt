package tv.onscreen.mobile.cast

import android.content.Context
import com.google.android.gms.cast.CastDevice
import com.google.android.gms.cast.MediaStatus
import com.google.android.gms.cast.framework.CastContext
import com.google.android.gms.cast.framework.CastSession
import com.google.android.gms.cast.framework.SessionManager
import com.google.android.gms.cast.framework.media.RemoteMediaClient
import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.every
import io.mockk.mockk
import io.mockk.mockkObject
import io.mockk.mockkStatic
import io.mockk.slot
import io.mockk.spyk
import io.mockk.unmockkObject
import io.mockk.unmockkStatic
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.flow.flowOf
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Before
import org.junit.Test
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.api.ApiResponse
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.model.ItemFile
import tv.onscreen.mobile.data.model.PlaybackDecision
import tv.onscreen.mobile.data.model.PlaybackDecisionRequest
import tv.onscreen.mobile.data.model.TranscodeRequest
import tv.onscreen.mobile.data.model.TranscodeSession
import tv.onscreen.mobile.data.prefs.PlaybackPrefs
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.data.repository.TranscodeRepository
import tv.onscreen.mobile.i18n.UiText

/**
 * Night mode on a Chromecast: [CastPlaybackController] with the Cast SDK and
 * the server's API stood in for.
 */
@OptIn(ExperimentalCoroutinesApi::class)
class CastNightModeTest {

    private val dispatcher = StandardTestDispatcher()
    private val decisions = mutableListOf<PlaybackDecisionRequest>()
    private val starts = mutableListOf<TranscodeRequest>()
    private val stopped = mutableListOf<String>()

    /** Each LOAD the receiver got: its content id, and whether it plays. */
    private val loads = mutableListOf<Pair<String, Boolean>>()

    /** Whether the server filters sound, and whether it answers decisions. */
    private var filters = true
    private var decides = true

    private val api = mockk<OnScreenApi> {
        coEvery { playbackDecisionFor(any(), any(), any()) } coAnswers {
            val req = secondArg<PlaybackDecisionRequest>()
            decisions += req
            if (!decides) throw java.io.IOException("no answer")
            ApiResponse(
                if (filters && req.night_mode == true) PlaybackDecision("directStream", night_mode = true)
                else PlaybackDecision("directPlay"),
            )
        }
        coEvery { startTranscodeFor(any(), any(), any()) } coAnswers {
            val req = secondArg<TranscodeRequest>()
            starts += req
            val n = starts.size
            ApiResponse(
                TranscodeSession(
                    session_id = "s$n", playlist_url = "/t/s$n.m3u8", token = "t$n", segment_format = "ts",
                    start_offset_sec = req.position_ms / 1000.0,
                    night_mode = true.takeIf { filters && req.night_mode == true },
                ),
            )
        }
    }

    private val status = mockk<MediaStatus>(relaxed = true)
    private val callback = slot<RemoteMediaClient.Callback>()
    private val client = mockk<RemoteMediaClient>(relaxed = true) {
        every { registerCallback(capture(callback)) } returns Unit
        every { mediaStatus } returns status
    }

    @Before fun setUp() {
        Dispatchers.setMain(dispatcher)
        val session = mockk<CastSession>(relaxed = true) {
            every { isConnected } returns true
            every { remoteMediaClient } returns client
            every { castDevice } returns mockk<CastDevice>(relaxed = true)
        }
        val manager = mockk<SessionManager>(relaxed = true) { every { currentCastSession } returns session }
        val cast = mockk<CastContext>(relaxed = true) { every { sessionManager } returns manager }
        mockkStatic(CastContext::class)
        every { CastContext.getSharedInstance(any<Context>()) } returns cast
        mockkObject(CastSender)
        every { CastSender.load(any(), any(), any(), any()) } answers {
            loads += secondArg<CastMediaInfo.Payload>().contentId to thirdArg<Boolean>()
            true
        }
        // Uri is a stub in JVM tests.
        mockkStatic(android.net.Uri::class)
        every { android.net.Uri.encode(any()) } answers { firstArg() }
    }

    @After fun tearDown() {
        Dispatchers.resetMain()
        unmockkStatic(CastContext::class, android.net.Uri::class)
        unmockkObject(CastSender)
    }

    private val controller by lazy {
        val repo = spyk(TranscodeRepository(api))
        every { repo.stopDetached(any(), any()) } answers { stopped += firstArg<String>() }
        CastPlaybackController(
            mockk(relaxed = true), repo, mockk(relaxed = true),
            mockk<ServerPrefs>(relaxed = true) {
                coEvery { getServerUrl() } returns "http://srv"
                coEvery { getAssetToken() } returns "asset"
                every { isLoggedIn } returns flowOf(true)
            },
            mockk<PlaybackPrefs> { coEvery { getCastQuality() } returns ChromecastCaps.Quality.AUTO },
            mockk(relaxed = true), mockk(relaxed = true),
        )
    }

    /** Runs what's queued until [done]: the playlist probe leaves the test's
     *  dispatcher, so the wait is a real one. */
    private fun until(done: () -> Boolean) {
        val deadline = System.nanoTime() + 5_000_000_000L
        while (!done() && System.nanoTime() < deadline) {
            dispatcher.scheduler.runCurrent()
            Thread.sleep(5)
        }
        assertThat(done()).isTrue()
    }

    private fun request(nightMode: Boolean) = CastPlaybackController.Request(
        item = CastMediaInfo.Item(id = "movie", type = "movie", title = "T", posterPath = null, parentTitle = null),
        // One the receiver plays as it is.
        file = ItemFile(
            id = "f", stream_url = "/media/stream/f", stream_token = "st", container = "mp4",
            video_codec = "h264", audio_codec = "aac", resolution_w = 1920, resolution_h = 1080,
        ),
        positionMs = 60_000L, contentDurationMs = 5_400_000L, hasVideo = true, nightMode = nightMode,
    )

    /** The receiver reports [playerState]. */
    private fun receiver(playerState: Int, positionMs: Long = 0L) {
        every { status.playerState } returns playerState
        every { status.mediaInfo } returns null
        every { client.approximateStreamPosition } returns positionMs
        every { client.isPlaying } returns (playerState == MediaStatus.PLAYER_STATE_PLAYING)
        callback.captured.onStatusUpdated()
        dispatcher.scheduler.runCurrent()
    }

    private val state get() = controller.state.value

    @Test
    fun `with night mode off nothing asks for it`() {
        controller.cast(request(nightMode = false))
        until { loads.size == 1 }

        assertThat(decisions.single().night_mode).isNull()
        assertThat(starts).isEmpty()
        assertThat(loads.single().second).isTrue()
        assertThat(state.nightMode).isFalse()
    }

    @Test
    fun `with it on, a file the receiver could play goes as a filtered session`() {
        controller.cast(request(nightMode = true))
        until { loads.size == 1 }

        assertThat(decisions.single().night_mode).isTrue()
        assertThat(starts.single().night_mode).isTrue()
        assertThat(starts.single().video_copy).isTrue()
        assertThat(state.nightMode).isTrue()
        assertThat(state.notice).isNull()
    }

    @Test
    fun `an older server casts the file as it always did, and shows it off`() {
        filters = false
        controller.cast(request(nightMode = true))
        until { loads.size == 1 }

        assertThat(starts).isEmpty()
        assertThat(state.nightMode).isFalse()
        assertThat(state.notice).isNull()
    }

    @Test
    fun `switched on while casting, it restarts where the receiver is, paused if it was`() {
        controller.cast(request(nightMode = false))
        until { loads.size == 1 }
        receiver(MediaStatus.PLAYER_STATE_PAUSED, positionMs = 90_000L)

        controller.setNightMode(true)
        until { loads.size == 2 }

        assertThat(starts.single().position_ms).isEqualTo(90_000L)
        assertThat(starts.single().night_mode).isTrue()
        assertThat(loads.last().second).isFalse()
        assertThat(state.nightMode).isTrue()

        // Off again, now playing 30 s into that session.
        receiver(MediaStatus.PLAYER_STATE_PLAYING, positionMs = 30_000L)
        controller.setNightMode(false)
        until { loads.size == 3 }

        assertThat(decisions.last().night_mode).isNull()
        assertThat(loads.last().second).isTrue()
        assertThat(state.nightMode).isFalse()
        assertThat(state.positionMs).isEqualTo(120_000L)
        assertThat(stopped).containsExactly("s1")
        assertThat(state.notice).isNull()
    }

    @Test
    fun `an older server leaves the cast alone, and the viewer is told`() {
        filters = false
        controller.cast(request(nightMode = false))
        until { loads.size == 1 }
        receiver(MediaStatus.PLAYER_STATE_PLAYING, positionMs = 90_000L)

        controller.setNightMode(true)
        until { decisions.size == 2 && !state.starting }

        assertThat(loads).hasSize(1)
        assertThat(state.nightMode).isFalse()
        assertThat(state.loaded).isTrue()
        assertThat(state.playing).isTrue()
        assertThat(state.buffering).isFalse()
        assertThat(state.notice).isEqualTo(
            CastPlaybackController.Notice(
                UiText.res(R.string.player_night_mode), UiText.res(R.string.player_night_mode_unavailable),
            ),
        )
        assertThat(controller.isCasting("movie")).isTrue()
    }

    @Test
    fun `a session that isn't filtered after all is played, and said to be`() {
        decides = false
        filters = false
        controller.cast(request(nightMode = false))
        until { loads.size == 1 }
        receiver(MediaStatus.PLAYER_STATE_PLAYING, positionMs = 90_000L)

        // No verdict: the session itself has to say.
        controller.setNightMode(true)
        until { loads.size == 2 && state.notice != null }

        assertThat(starts.single().night_mode).isTrue()
        assertThat(state.nightMode).isFalse()
        assertThat(controller.isCasting("movie")).isTrue()
    }
}
