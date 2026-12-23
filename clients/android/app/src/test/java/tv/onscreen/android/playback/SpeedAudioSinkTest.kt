package tv.onscreen.android.playback

import androidx.media3.common.Format
import androidx.media3.common.MimeTypes
import androidx.media3.exoplayer.audio.AudioSink
import com.google.common.truth.Truth.assertThat
import io.mockk.every
import io.mockk.mockk
import org.junit.Test

/** Surround sound a receiver takes as it is, decoded instead while the video
 *  plays at another speed. */
@androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)
class SpeedAudioSinkTest {

    private fun format(mime: String) =
        Format.Builder().setSampleMimeType(mime).setChannelCount(6).setSampleRate(48_000).build()

    private val eac3 = format(MimeTypes.AUDIO_E_AC3)
    private val dts = format(MimeTypes.AUDIO_DTS)
    private val aac = format(MimeTypes.AUDIO_AAC)
    private val pcm = format(MimeTypes.AUDIO_RAW)

    /** A receiver that takes E-AC-3 and DTS, on a device that decodes E-AC-3
     *  and AAC but not DTS. */
    private var receiver = setOf(MimeTypes.AUDIO_E_AC3, MimeTypes.AUDIO_DTS)
    private val output = mockk<AudioSink>(relaxed = true) {
        every { getFormatSupport(any()) } answers {
            val mime = firstArg<Format>().sampleMimeType
            if (mime == MimeTypes.AUDIO_RAW || mime in receiver) {
                AudioSink.SINK_FORMAT_SUPPORTED_DIRECTLY
            } else {
                AudioSink.SINK_FORMAT_UNSUPPORTED
            }
        }
    }
    private val sink = SpeedAudioSink(output) { it.sampleMimeType != MimeTypes.AUDIO_DTS }

    /** What Media3 does when it selects tracks. */
    private fun asked(vararg formats: Format) = formats.map { sink.supportsFormat(it) }

    @Test
    fun `at normal speed the receiver gets what it takes`() {
        assertThat(asked(eac3, dts, aac, pcm)).containsExactly(true, true, false, true).inOrder()
    }

    @Test
    fun `at another speed what the device can decode is decoded`() {
        sink.decodeAll = true

        assertThat(asked(eac3, aac, pcm)).containsExactly(false, false, true).inOrder()
        assertThat(sink.getFormatSupport(eac3)).isEqualTo(AudioSink.SINK_FORMAT_UNSUPPORTED)
        // No decoder: as it is, or not at all.
        assertThat(asked(dts)).containsExactly(true)
    }

    @Test
    fun `a speed is offered unless the sound can only go out as it is`() {
        for (decode in listOf(false, true)) {
            sink.decodeAll = decode
            asked(eac3, dts, aac)

            assertThat(sink.canChangeSpeed(eac3)).isTrue()
            assertThat(sink.canChangeSpeed(aac)).isTrue()
            assertThat(sink.canChangeSpeed(null)).isTrue()
            assertThat(sink.canChangeSpeed(dts)).isFalse()
        }
    }

    @Test
    fun `only sound that would go out as it is needs loading again`() {
        for (decode in listOf(false, true)) {
            sink.decodeAll = decode
            asked(eac3, dts, aac, pcm)

            assertThat(sink.loadsForSpeed(eac3)).isTrue()
            listOf(dts, aac, pcm, null).forEach { assertThat(sink.loadsForSpeed(it)).isFalse() }
        }
    }

    @Test
    fun `a receiver switched off is noticed the next time tracks are selected`() {
        asked(eac3)
        receiver = emptySet()
        asked(eac3)

        assertThat(sink.loadsForSpeed(eac3)).isFalse()
        assertThat(sink.canChangeSpeed(dts)).isTrue()
    }
}
