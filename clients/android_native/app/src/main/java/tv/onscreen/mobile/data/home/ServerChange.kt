package tv.onscreen.mobile.data.home

import tv.onscreen.mobile.data.api.AuthInterceptor
import tv.onscreen.mobile.data.repository.ItemRepository
import tv.onscreen.mobile.data.repository.PreferencesRepository
import javax.inject.Inject
import javax.inject.Singleton

/**
 * What goes with the server when the app changes to the other one. The person
 * stays the same (ServerPrefs.useBox), so nothing of theirs has to be erased
 * as on a sign-out: it only has to come from the right server again. Pictures
 * are cached under the address they came from, and can stay. The event stream
 * and the capabilities follow the address by themselves, and the downloads
 * stay the main server's (ItemServers).
 */
@Singleton
open class ServerChange @Inject constructor(
    private val authInterceptor: AuthInterceptor,
    private val preferences: PreferencesRepository,
    private val items: ItemRepository,
) {
    open fun serverChanged() {
        authInterceptor.invalidateCache()
        preferences.invalidate()
        items.clearCachedItems()
        // Not StreamTokenVault: what plays on (a download, and the rest of its
        // album) has the main server's in there.
    }
}
