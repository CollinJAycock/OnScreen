package tv.onscreen.android.playback

import tv.onscreen.android.data.model.ItemFile

/**
 * Night mode: quieter loud scenes and clearer speech. The server filters the
 * sound, so it only ever plays from a server session (the picture copied when
 * the device can play it, the sound stereo AAC), never from the file itself.
 */
object NightMode {

    /** Whether the player offers it for [file] of an item of [type]: a video
     *  with sound. Not music, books or podcasts. */
    fun offered(type: String?, file: ItemFile?): Boolean =
        AudioItemTypes.isVideo(type, file) &&
            (!file?.audio_codec.isNullOrBlank() || !file?.audio_streams.isNullOrEmpty())
}
