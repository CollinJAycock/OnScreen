package tv.onscreen.mobile.ui.player

import androidx.annotation.StringRes
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.model.ItemFile

/**
 * Night mode: quieter loud scenes and clearer speech. The server filters the
 * sound, so what plays with it is always a server session, even of a file
 * this phone could play itself; the picture is copied as it is.
 */
object NightMode {

    /** Items that are only sound, or have none. */
    private val NOT_VIDEO = setOf(
        "track", "album", "artist", "audiobook", "audiobook_chapter", "podcast", "podcast_episode",
        "photo", "book",
    )

    /** Whether the server could filter [file] of an item of [type]: a video
     *  with sound. */
    fun supports(type: String?, file: ItemFile?): Boolean =
        type !in NOT_VIDEO && file != null && !file.video_codec.isNullOrBlank() &&
            (file.audio_streams.isNotEmpty() || !file.audio_codec.isNullOrBlank())

    /** Whether the player offers it for what [source] plays: not a downloaded
     *  file, which plays from the phone without the server. */
    fun offered(type: String?, file: ItemFile?, source: PlaybackSource?): Boolean =
        supports(type, file) && source != null &&
            !(source is PlaybackSource.DirectPlay && source.url.startsWith("file:"))
}

/** Something the viewer just asked the player for that this server doesn't
 *  do. Playback carries on as it was; the screen shows [text] for a moment. */
enum class PlaybackNotice(@StringRes val text: Int) {
    NIGHT_MODE_UNAVAILABLE(R.string.player_night_mode_unavailable),
    SPEED_UNAVAILABLE(R.string.player_speed_unavailable),
}
