package tv.onscreen.android.data.home

import kotlinx.coroutines.launch
import tv.onscreen.android.data.api.AuthInterceptor
import tv.onscreen.android.data.backgroundScope
import tv.onscreen.android.data.model.ItemDetail
import tv.onscreen.android.data.repository.CapabilitiesRepository
import tv.onscreen.android.data.repository.HubRepository
import tv.onscreen.android.data.repository.NotificationsRepository
import tv.onscreen.android.data.repository.PreferencesRepository
import tv.onscreen.android.playback.StreamTokenVault
import tv.onscreen.android.playback.WatchNextManager
import javax.inject.Inject
import javax.inject.Singleton

/**
 * What goes with the server when the app changes to the other one. The person
 * stays the same (ServerPrefs.useBox), so nothing of theirs has to be erased
 * as on a sign-out: it only has to come from the right server again. Pictures
 * are cached under the address they came from, and can stay.
 */
@Singleton
open class ServerChange @Inject constructor(
    private val authInterceptor: AuthInterceptor,
    private val preferences: PreferencesRepository,
    private val capabilities: CapabilitiesRepository,
    private val notifications: NotificationsRepository,
    private val watchNext: WatchNextManager,
    private val hub: HubRepository,
) {
    private val scope = backgroundScope("ServerChange")

    open fun serverChanged() {
        authInterceptor.invalidateCache()
        preferences.invalidate()
        capabilities.invalidate()
        StreamTokenVault.clear()
        // The event stream hangs on the old server.
        notifications.restartForIdentityChange()
        scope.launch { followWatchNext() }
    }

    /**
     * The launcher's own Continue Watching row holds ids of the old server,
     * which the new one doesn't know. Films are put back as the new one has
     * them: it knows the same positions, since a box and its main server tell
     * each other. An episode is back when it is played again, as the server
     * lists its show here.
     */
    private suspend fun followWatchNext() {
        if (watchNext.removeAll() == 0) return
        val items = try {
            hub.getHub().continue_watching
        } catch (_: Exception) {
            return // no answer, or signed out
        }
        // The newest one last: the row goes by when each was put there.
        for (item in items.asReversed()) {
            if (item.type == "show") continue
            watchNext.publishContinueWatching(
                ItemDetail(id = item.id, library_id = "", title = item.title, type = item.type),
                item.view_offset_ms ?: 0L,
                item.duration_ms ?: 0L,
            )
        }
    }
}
