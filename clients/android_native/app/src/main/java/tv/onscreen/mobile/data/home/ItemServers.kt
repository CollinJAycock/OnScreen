package tv.onscreen.mobile.data.home

import okhttp3.HttpUrl
import tv.onscreen.mobile.data.downloads.DownloadStore
import tv.onscreen.mobile.data.prefs.ServerPrefs
import java.io.IOException
import java.util.concurrent.ConcurrentHashMap
import javax.inject.Inject
import javax.inject.Singleton

/**
 * Which server a title is on. An id is only good on the server it came from,
 * and that is the one in use for nearly everything on the screen. But:
 *
 *  - A title keeps the server that it was fetched from. When the app has
 *    changed to the other one meanwhile, where the film stopped and the end of
 *    its session still go to the one it played from.
 *  - The downloads are always the main server's (a box doesn't give any out),
 *    and they stay, and play, while the box at home is in use. Their
 *    positions, their album or their season, and whatever is still being
 *    downloaded, have to go to the main server then.
 */
@Singleton
open class ItemServers @Inject constructor(
    private val prefs: ServerPrefs,
    private val downloads: DownloadStore,
) {
    /** What belongs with a download: its album, and the other tracks of it
     *  that play after it. */
    private val related: MutableSet<String> = ConcurrentHashMap.newKeySet()

    /** The server that a title was fetched from, and the one that a
     *  conversion runs on. */
    private val titles = Newest<Slot>(MAX_TITLES)
    private val sessions = Newest<Slot>(MAX_SESSIONS)

    /** Whose [titles] these are: after signing in somewhere else the same
     *  address can be another server's. */
    private var titlesOf: String? = null

    /** The server that the title [itemId] is on. */
    open suspend fun of(itemId: String): ServerSignIn = prefs.servers().let { it[slotOf(it, itemId)] }

    /** The server that a request for [url], written for "the server", goes to.
     *  Fails when that is one that the app doesn't know any more: the other
     *  one is told nothing about it. */
    open suspend fun ofRequest(url: HttpUrl): Slot {
        val servers = prefs.servers()
        val slot = slotOf(servers, url)
        if (slot != servers.inUse && servers[slot].origin == null) throw IOException("The server that this is from is gone")
        return slot
    }

    /** The server in [slot] has answered the request for [url]. */
    suspend fun answered(url: HttpUrl, slot: Slot) {
        val path = url.pathSegments
        if (path.size >= 4 && path[0] == "api" && path[2] == "items") isOn(slot, path[3])
    }

    /** The title [itemId] is on the server in [slot]. */
    suspend fun isOn(slot: Slot, itemId: String) {
        if (UUID.matches(itemId)) titles(prefs.servers())[itemId] = slot
    }

    /** The conversion [sessionId] is one of [itemId], just started. */
    suspend fun started(sessionId: String, itemId: String) {
        sessions[sessionId] = slotOf(prefs.servers(), itemId)
    }

    /** Whether [itemId] is on the server that isn't in use. */
    suspend fun isElsewhere(itemId: String): Boolean = prefs.servers().let { slotOf(it, itemId) != it.inUse }

    /** [ids] came with [itemId], so they are on the same server. */
    suspend fun cameWith(itemId: String, ids: List<String>) {
        if (ids.isEmpty() || prefs.servers().inUse != Slot.BOX || !isDownload(itemId)) return
        if (related.size > MAX_RELATED) related.clear()
        related += ids
    }

    /** Whether [itemId] is a download, or came with one: the main server's,
     *  whichever is in use. */
    open suspend fun isDownload(itemId: String): Boolean = itemId in related || downloads.holdsItem(itemId)

    private suspend fun slotOf(servers: Servers, itemId: String): Slot = titles(servers)[itemId]
        ?: if (servers.inUse == Slot.BOX && isDownload(itemId)) Slot.MAIN else servers.inUse

    private suspend fun slotOf(servers: Servers, url: HttpUrl): Slot {
        val path = url.pathSegments
        return when {
            path.firstOrNull() == "trickplay" && path.size > 1 -> slotOf(servers, path[1])
            path.size < 4 || path[0] != "api" -> servers.inUse
            // The jobs that make a smaller copy to download.
            path[2] == "downloads" -> Slot.MAIN
            path[2] == "items" -> slotOf(servers, path[3])
            path[2] == "transcode" && path.size > 4 -> sessions[path[4]] ?: servers.inUse
            else -> servers.inUse
        }
    }

    private fun titles(servers: Servers): Newest<Slot> = synchronized(titles) {
        val of = servers.main.let { "${it.origin} ${it.userId}" }
        if (of != titlesOf) titles.clear()
        titlesOf = of
        titles
    }

    private companion object {
        const val MAX_RELATED = 5_000
        const val MAX_TITLES = 2_000
        const val MAX_SESSIONS = 100
        val UUID = Regex("[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}")
    }
}

/** The [max] entries that were used last. */
private class Newest<V : Any>(private val max: Int) {
    private val entries = object : LinkedHashMap<String, V>(16, 0.75f, true) {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<String, V>?) = size > max
    }

    operator fun get(key: String): V? = synchronized(entries) { entries[key] }
    operator fun set(key: String, value: V) = synchronized(entries) { entries[key] = value }
    fun clear() = synchronized(entries) { entries.clear() }
}
