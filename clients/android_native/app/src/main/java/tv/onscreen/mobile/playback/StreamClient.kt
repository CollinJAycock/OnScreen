package tv.onscreen.mobile.playback

import android.content.Context
import androidx.media3.common.util.Util

/** User-Agent product token of this app's stream requests, music and video.
 *  The server names a direct-play stream after the UA prefix (items.go
 *  StreamFile → Now Playing card), and an admin stop aimed at it carries that
 *  name as `client_name` — so a stable name here is what lets
 *  [tv.onscreen.mobile.data.model.PlaybackStopEvent.targets] recognise a stop
 *  meant for this phone (the default "Dalvik" UA is shared by every Android
 *  player). */
const val STREAM_CLIENT_NAME = "OnScreenPhone"

/** "OnScreenPhone/<version> (Linux;Android …) AndroidXMedia3/…" */
internal fun streamUserAgent(context: Context): String =
    Util.getUserAgent(context, STREAM_CLIENT_NAME)
