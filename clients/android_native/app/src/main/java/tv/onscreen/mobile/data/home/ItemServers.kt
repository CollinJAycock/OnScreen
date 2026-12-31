package tv.onscreen.mobile.data.home

import okhttp3.HttpUrl
import tv.onscreen.mobile.data.downloads.DownloadStore
import tv.onscreen.mobile.data.prefs.ServerPrefs
import java.util.concurrent.ConcurrentHashMap
import javax.inject.Inject
import javax.inject.Singleton

/**
 * Which server a title is on. An id is only good on the server it came from,
 * and that is the one in use for everything on the screen, but for the
 * downloads: those are always the main server's (a box doesn't give any out),
 * and they stay, and play, while the box at home is in use. Their positions,
 * their album or their season, and whatever is still being downloaded, have to
 * go to the main server then.
 */
@Singleton
open class ItemServers @Inject constructor(
    private val prefs: ServerPrefs,
    private val downloads: DownloadStore,
) {
    /** What belongs with a download: its album, and the other tracks of it
     *  that play after it. */
    private val related: MutableSet<String> = ConcurrentHashMap.newKeySet()

    /** The server that the title [itemId] is on. */
    open suspend fun of(itemId: String): ServerSignIn {
        val servers = prefs.servers()
        return if (servers.inUse == Slot.BOX && isDownload(itemId)) servers.main else servers.current
    }

    /** The server that a request for [url], written for "the server", goes
     *  to. */
    open suspend fun ofRequest(url: HttpUrl): ServerSignIn {
        val servers = prefs.servers()
        return if (servers.inUse == Slot.BOX && isForMain(url)) servers.main else servers.current
    }

    /** [ids] came with [itemId], so they are on the same server. */
    suspend fun cameWith(itemId: String, ids: List<String>) {
        if (ids.isEmpty() || prefs.servers().inUse != Slot.BOX || !isDownload(itemId)) return
        if (related.size > MAX_RELATED) related.clear()
        related += ids
    }

    /** Whether [itemId] is a download, or came with one: the main server's,
     *  whichever is in use. */
    open suspend fun isDownload(itemId: String): Boolean = itemId in related || downloads.holdsItem(itemId)

    private suspend fun isForMain(url: HttpUrl): Boolean {
        val path = url.pathSegments
        return when {
            path.firstOrNull() == "trickplay" -> path.size > 1 && isDownload(path[1])
            path.size < 4 || path[0] != "api" -> false
            // The jobs that make a smaller copy to download.
            path[2] == "downloads" -> true
            path[2] == "items" -> isDownload(path[3])
            else -> false
        }
    }

    private companion object {
        const val MAX_RELATED = 5_000
    }
}
