package tv.onscreen.android.playback

import com.google.common.truth.Truth.assertThat
import org.junit.Test
import tv.onscreen.android.data.model.AudioStream
import tv.onscreen.android.data.model.ItemFile

/** Which items get a video speed and night mode, and what the picker lists. */
class VideoSpeedTest {

    private val video = ItemFile(id = "f", stream_url = "/f", video_codec = "h264", audio_codec = "aac")
    private val sound = ItemFile(id = "f", stream_url = "/f", audio_codec = "aac")

    @Test
    fun `the picker lists the seven speeds, marking the one playing`() {
        assertThat(VideoSpeed.PRESETS.map(AudiobookSpeed::label))
            .containsExactly("0.5×", "0.75×", "1×", "1.25×", "1.5×", "1.75×", "2×").inOrder()
        assertThat(VideoSpeed.presetIndex(1f)).isEqualTo(2)
        assertThat(VideoSpeed.presetIndex(1.1f)).isEqualTo(-1)
    }

    @Test
    fun `video gets a speed and night mode, music, books and podcasts don't`() {
        listOf("movie", "episode", "music_video").forEach {
            assertThat(VideoSpeed.appliesTo(it, video)).isTrue()
            assertThat(NightMode.offered(it, video)).isTrue()
        }
        listOf("track", "audiobook", "audiobook_chapter").forEach {
            // Even with a picture in the file.
            assertThat(VideoSpeed.appliesTo(it, video)).isFalse()
            assertThat(NightMode.offered(it, video)).isFalse()
        }
        assertThat(VideoSpeed.appliesTo("podcast_episode", sound)).isFalse()
        assertThat(NightMode.offered("podcast_episode", sound)).isFalse()
        assertThat(VideoSpeed.appliesTo("movie", null)).isFalse()
    }

    @Test
    fun `a silent video has a speed but no night mode`() {
        val silent = video.copy(audio_codec = null)
        assertThat(VideoSpeed.appliesTo("movie", silent)).isTrue()
        assertThat(NightMode.offered("movie", silent)).isFalse()
        assertThat(NightMode.offered("movie", silent.copy(audio_streams = listOf(AudioStream(1, "aac", 2, "en", "")))))
            .isTrue()
    }

    @Test
    fun `any stream keeps up with normal speed and slower`() {
        assertThat(VideoSpeed.keepsUp(0.5f, 1f)).isTrue()
        assertThat(VideoSpeed.keepsUp(1f, 1f)).isTrue()
        assertThat(VideoSpeed.keepsUp(1f, 0f)).isTrue()
        assertThat(VideoSpeed.keepsUp(1.25f, 1f)).isFalse()
        assertThat(VideoSpeed.keepsUp(1.5f, 1.5f)).isTrue()
        assertThat(VideoSpeed.keepsUp(1.75f, 1.5f)).isFalse()
    }
}
