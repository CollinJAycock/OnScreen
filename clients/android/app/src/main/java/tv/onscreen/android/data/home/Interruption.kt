package tv.onscreen.android.data.home

import android.content.Context
import android.os.SystemClock
import androidx.media3.common.Player
import dagger.hilt.android.qualifiers.ApplicationContext
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import tv.onscreen.android.playback.AudioHandoff
import javax.inject.Inject
import javax.inject.Singleton

/** What changing servers would interrupt: whatever plays has the ids and the
 *  addresses of the server it came from. */
enum class Playing {
    NOTHING,

    /** Something is there to go on with: paused music, a player behind
     *  another app. */
    PAUSED,

    /** Never under this. */
    NOW,
}

@Singleton
open class Interruption @Inject constructor(@ApplicationContext private val context: Context) {
    /** The app is on the screen. */
    @Volatile
    var visible = false

    /** The screen in front is a player, or a photo at full size. MainActivity
     *  says so. */
    @Volatile
    var playerInFront = false

    @Volatile
    private var openingUntil = Long.MIN_VALUE

    internal var clock: () -> Long = { SystemClock.elapsedRealtime() }

    /** Something from outside the app is about to play (a tile of the
     *  launcher, "play on this TV"), with an id of the
     *  server in use. That counts as playing from now on, until its player is
     *  there: a decision about the server that is under way must not put Home
     *  in its place. */
    fun opening() {
        openingUntil = clock() + OPENING_MS
    }

    private fun isOpening() = clock() < openingUntil

    // The background player belongs to the main thread.
    open suspend fun playing(): Playing = withContext(Dispatchers.Main) {
        val audio = AudioHandoff.peek()
        val audioPlays = audio != null && audio.playWhenReady &&
            (audio.playbackState == Player.STATE_READY || audio.playbackState == Player.STATE_BUFFERING)
        when {
            isOpening() || audioPlays || (playerInFront && visible) -> Playing.NOW
            audio != null || playerInFront -> Playing.PAUSED
            else -> Playing.NOTHING
        }
    }

    /** Let go of paused music, with its position reported while its server is
     *  still the one in use. */
    open suspend fun stopPaused() = withContext(Dispatchers.Main) { AudioHandoff.stopAll(context) }

    private companion object {
        const val OPENING_MS = 10_000L
    }
}
