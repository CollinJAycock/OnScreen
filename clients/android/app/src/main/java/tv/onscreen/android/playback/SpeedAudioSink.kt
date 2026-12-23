package tv.onscreen.android.playback

import android.content.Context
import androidx.media3.common.Format
import androidx.media3.common.MimeTypes
import androidx.media3.common.util.UnstableApi
import androidx.media3.exoplayer.audio.AudioSink
import androidx.media3.exoplayer.audio.ForwardingAudioSink
import androidx.media3.exoplayer.mediacodec.MediaCodecSelector
import androidx.media3.exoplayer.mediacodec.MediaCodecUtil
import java.util.concurrent.ConcurrentHashMap

/**
 * The player's audio output, with surround sound decoded in the app while the
 * viewer watches at another speed.
 *
 * Sound the receiver or TV takes as it is (AC-3, E-AC-3, DTS, TrueHD) goes out
 * as a bitstream, which can't be sped up: Media3's DefaultAudioSink drops the
 * speed for it and the player falls back to 1x, picture included. Media3 asks
 * its sink whether it takes a format before it looks for a decoder, so while
 * [decodeAll] is on this one turns down every bitstream the device can decode
 * itself, and the sound arrives as PCM, which it can speed up. A format the
 * device has no decoder for (DTS and TrueHD on most sticks) still goes out as
 * a bitstream, the only way it is heard: see [canChangeSpeed].
 *
 * Media3 asks when it selects tracks, so a change of [decodeAll] takes effect
 * at the next load of the source (see [loadsForSpeed]).
 *
 * [decodable]: whether the device decodes a format itself ([deviceDecodes]).
 */
@UnstableApi
class SpeedAudioSink(
    sink: AudioSink,
    private val decodable: (Format) -> Boolean,
) : ForwardingAudioSink(sink) {

    /** Decode whatever the device can instead of passing it through. Set on
     *  the main thread, read on the playback thread. */
    @Volatile var decodeAll: Boolean = false

    /** The encoded formats the output takes as they are, as last asked. */
    private val taken = ConcurrentHashMap.newKeySet<String>()

    override fun supportsFormat(format: Format): Boolean =
        getFormatSupport(format) != AudioSink.SINK_FORMAT_UNSUPPORTED

    override fun getFormatSupport(format: Format): Int {
        val support = super.getFormatSupport(format)
        if (!isEncoded(format)) return support
        if (support == AudioSink.SINK_FORMAT_UNSUPPORTED) {
            taken.remove(keyOf(format))
            return support
        }
        taken.add(keyOf(format))
        return if (decodeAll && decodable(format)) AudioSink.SINK_FORMAT_UNSUPPORTED else support
    }

    /** Whether a track in [format] (null: no sound) plays at another speed:
     *  it is decoded anyway, or can be. */
    fun canChangeSpeed(format: Format?): Boolean =
        format == null || !passesThrough(format) || decodable(format)

    /** Whether a track in [format] goes out differently with [decodeAll] on
     *  than off: the source has to load again for a change of it. */
    fun loadsForSpeed(format: Format?): Boolean =
        format != null && passesThrough(format) && decodable(format)

    /** A track in [format] goes out as a bitstream at normal speed. */
    private fun passesThrough(format: Format) = isEncoded(format) && keyOf(format) in taken

    private fun isEncoded(format: Format) = format.sampleMimeType != MimeTypes.AUDIO_RAW

    private fun keyOf(format: Format) = "${format.sampleMimeType}/${format.channelCount}/${format.sampleRate}"

    companion object {
        /** Whether this device has a decoder for a format, by the check
         *  Media3's audio renderer makes. */
        fun deviceDecodes(context: Context): (Format) -> Boolean {
            val app = context.applicationContext
            return { format ->
                try {
                    format.sampleMimeType != null &&
                        MediaCodecUtil.getDecoderInfosSoftMatch(MediaCodecSelector.DEFAULT, format, false, false)
                            .any { it.isFormatSupported(app, format) }
                } catch (_: MediaCodecUtil.DecoderQueryException) {
                    false
                }
            }
        }
    }
}
