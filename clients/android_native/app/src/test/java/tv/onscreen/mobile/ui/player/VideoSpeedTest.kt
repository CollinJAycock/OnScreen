package tv.onscreen.mobile.ui.player

import androidx.media3.common.Player
import com.google.common.truth.Truth.assertThat
import io.mockk.every
import io.mockk.mockk
import org.junit.Test
import tv.onscreen.mobile.playback.AudiobookSpeed
import tv.onscreen.mobile.playback.KeysOnlySessionPlayer

class VideoSpeedTest {

    @Test
    fun `the picker offers the seven speeds every app does`() {
        assertThat(VideoSpeed.PRESETS.map(AudiobookSpeed::label))
            .containsExactly("0.5×", "0.75×", "1×", "1.25×", "1.5×", "1.75×", "2×").inOrder()
    }

    @Test
    fun `a session goes as fast as it says, a file as fast as anyone likes`() {
        assertThat(VideoSpeed.limitOf(PlaybackSource.Hls("u", 0, 0))).isEqualTo(1f)
        assertThat(VideoSpeed.limitOf(PlaybackSource.Hls("u", 0, 0, maxSpeed = 1.5f))).isEqualTo(1.5f)
        assertThat(VideoSpeed.limitOf(PlaybackSource.DirectPlay("u", 0))).isEqualTo(2f)
    }

    @Test
    fun `the fastest speed within a limit is one the picker has, never below normal`() {
        assertThat(VideoSpeed.fastestWithin(2f)).isEqualTo(2f)
        assertThat(VideoSpeed.fastestWithin(3f)).isEqualTo(2f)
        assertThat(VideoSpeed.fastestWithin(1.6f)).isEqualTo(1.5f)
        assertThat(VideoSpeed.fastestWithin(1f)).isEqualTo(1f)
        assertThat(VideoSpeed.fastestWithin(0f)).isEqualTo(1f)
    }

    @Test
    fun `the next episode is offered 25 seconds before the end at any speed`() {
        for (speed in VideoSpeed.PRESETS) {
            val wallMs = VideoSpeed.upNextLeadMs(speed) / speed
            assertThat(wallMs).isWithin(1f).of(25_000f)
        }
    }

    @Test
    fun `a speed is handed over once, to the episode it was meant for, for a moment`() {
        VideoSpeedCarry.put("e2", 1.5f, nowMs = 1_000L)
        assertThat(VideoSpeedCarry.take("other", 1_100L)).isEqualTo(1f)
        assertThat(VideoSpeedCarry.take("e2", 1_100L)).isEqualTo(1.5f)
        assertThat(VideoSpeedCarry.take("e2", 1_100L)).isEqualTo(1f)

        VideoSpeedCarry.put("e2", 1.5f, nowMs = 1_000L)
        assertThat(VideoSpeedCarry.take("e2", 11_001L)).isEqualTo(1f)
    }

    @Test
    fun `nothing but the toolbar's control changes a video's speed`() {
        val video = mockk<Player>(relaxed = true) { every { isCommandAvailable(any()) } returns true }

        // The PlayerView's settings menu and the media-key session.
        for (seen in listOf(withoutSpeedCommand(video), KeysOnlySessionPlayer(withoutSpeedCommand(video)))) {
            assertThat(seen.isCommandAvailable(Player.COMMAND_SET_SPEED_AND_PITCH)).isFalse()
            assertThat(seen.isCommandAvailable(Player.COMMAND_PLAY_PAUSE)).isTrue()
            assertThat(seen.isCommandAvailable(Player.COMMAND_SEEK_TO_NEXT)).isTrue()
        }
    }
}
