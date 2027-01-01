package tv.onscreen.mobile.data.home

import android.os.SystemClock
import androidx.media3.common.util.UnstableApi
import dagger.Lazy
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import tv.onscreen.mobile.BuildConfig
import tv.onscreen.mobile.cast.CastPlaybackController
import tv.onscreen.mobile.playback.PlaybackService
import javax.inject.Inject
import javax.inject.Singleton

/** What changing servers would interrupt: whatever plays has the ids and the
 *  addresses of the server it came from. */
enum class Playing {
    NOTHING,

    /** Something is there to go on with: paused music, a player behind
     *  another app. */
    PAUSED,

    /** Something that doesn't need the server in use: a download, a title of
     *  the other server (the rest of a downloaded track's album), or what a
     *  Chromecast plays. It goes on whichever that is. */
    WITHOUT_IT,

    /** Never under this. */
    NOW,
}

@Singleton
open class Interruption @Inject constructor(
    private val cast: Lazy<CastPlaybackController>,
    private val items: ItemServers,
) {
    /** The app is on the screen. */
    @Volatile
    var visible = false

    /** The screen in front is a player, a book, or a photo at full size.
     *  AppNav says so, and what the player plays. */
    @Volatile
    var playerInFront = false

    @Volatile
    private var openingUntil = Long.MIN_VALUE

    internal var clock: () -> Long = { SystemClock.elapsedRealtime() }

    /** Something from outside the app is about to play (asked of the
     *  Assistant or in the car), with an id of the
     *  server in use. That counts as playing from now on, until its player is
     *  there: a decision about the server that is under way must not put Home
     *  in its place. */
    fun opening() {
        openingUntil = clock() + OPENING_MS
    }

    private fun isOpening() = clock() < openingUntil

    @Volatile
    var playerItem: String? = null

    @androidx.annotation.OptIn(UnstableApi::class)
    open suspend fun playing(): Playing = withContext(Dispatchers.Main) {
        val casting = BuildConfig.CAST_ENABLED && cast.get().state.value.active
        val player = playerInFront && !playsWithout(playerItem)
        val service = !playsWithout(PlaybackService.currentItemId)
        when {
            isOpening() || (service && PlaybackService.playingNow) || (player && visible) -> Playing.NOW
            (service && PlaybackService.pausedNow) || player -> Playing.PAUSED
            // Their own server hears of these (ItemServers), and the Chromecast
            // can go on at home for hours after the phone has left.
            casting || playerInFront || PlaybackService.playingNow || PlaybackService.pausedNow -> Playing.WITHOUT_IT
            else -> Playing.NOTHING
        }
    }

    private suspend fun playsWithout(itemId: String?): Boolean = itemId != null && items.playsWithout(itemId)

    /** PlaybackService drops its paused queue by itself when the server
     *  changes, unless that is a download's. */
    open suspend fun stopPaused() {}

    private companion object {
        const val OPENING_MS = 10_000L
    }
}
