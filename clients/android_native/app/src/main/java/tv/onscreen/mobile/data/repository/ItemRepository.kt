package tv.onscreen.mobile.data.repository

import android.os.SystemClock
import com.squareup.moshi.JsonAdapter
import com.squareup.moshi.Moshi
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.RequestBody
import okio.BufferedSink
import okio.ByteString.Companion.encodeUtf8
import retrofit2.HttpException
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.model.ChildItem
import tv.onscreen.mobile.data.model.ItemDetail
import tv.onscreen.mobile.data.model.Marker
import tv.onscreen.mobile.data.model.ProgressRequest
import tv.onscreen.mobile.data.model.SearchResult
import tv.onscreen.mobile.data.model.WatchStatus
import tv.onscreen.mobile.data.model.WatchStatusRequest
import java.io.IOException
import javax.inject.Inject
import javax.inject.Singleton
import tv.onscreen.mobile.data.backgroundScope
import tv.onscreen.mobile.data.home.ItemServers
import tv.onscreen.mobile.data.home.Slot

@Singleton
open class ItemRepository @Inject constructor(
    private val api: OnScreenApi,
    /** Which server a title is on; told what comes with it (null in tests
     *  that don't care about it). */
    private val servers: ItemServers? = null,
) {
    /** App-lifetime scope for fire-and-forget writes that must outlive
     *  the caller. The terminal 'stopped' progress event is the
     *  scrobble trigger server-side, and an auto-advancing music track
     *  pops the player off the back stack — cancelling its
     *  viewModelScope — the instant the finished track would report
     *  'stopped'. Riding that scope drops the PUT mid-flight, so the
     *  listen never scrobbles; this scope is never cancelled. */
    private val detachedScope = backgroundScope("ItemRepository")

    /** The last items [getItem] fetched, by id. Bounded and access-ordered,
     *  so the head is always the least recently used. Guarded by itself:
     *  PlaybackService fetches queue entries on ExoPlayer's loader thread
     *  while the UI fetches on the main one. */
    private val recentItems = object : LinkedHashMap<String, ItemDetail>(16, 0.75f, true) {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<String, ItemDetail>?): Boolean =
            size > RECENT_ITEMS_MAX
    }

    open suspend fun getItem(id: String): ItemDetail =
        api.getItem(id).data.also { item ->
            synchronized(recentItems) { recentItems[id] = item }
            servers?.cameWith(id, listOfNotNull(item.parent_id))
        }

    /**
     * The copy of [id] that [getItem] last fetched in this process, or null.
     * No network. For showing an item at once while a fresh copy loads: the
     * now-playing screen reopened over the track the background service is
     * playing (see PlayerViewModel.prepare) was a black spinner until the
     * fetch returned. Display only: the stream token in an old copy may have
     * expired, so never build a stream url from it.
     */
    open fun cachedItem(id: String): ItemDetail? = synchronized(recentItems) { recentItems[id] }

    /** Forget every [cachedItem]: they are the signed-in account's items,
     *  stream tokens included. Called on every identity change. */
    open fun clearCachedItems() {
        synchronized(recentItems) { recentItems.clear() }
    }

    open suspend fun getChildren(id: String): List<ChildItem> =
        api.getChildren(id).data.also { children -> servers?.cameWith(id, children.map { it.id }) }

    /** What sizes a download of [fileId] can come in (v2.6 converted
     *  downloads). Throws the HttpException: 403 DOWNLOADS_DISABLED while
     *  the server's toggle is off, 404 on an older server. */
    open suspend fun downloadOptions(itemId: String, fileId: String?): tv.onscreen.mobile.data.model.DownloadOptions =
        api.getDownloadOptions(itemId, fileId).data

    /** [durationMs] null: not known — the field is left out (see
     *  ProgressRequest.duration_ms). */
    open suspend fun updateProgress(
        itemId: String,
        offsetMs: Long,
        durationMs: Long?,
        state: String,
        decision: String? = null,
    ) {
        report(itemId, ProgressRequest(offsetMs, durationMs, state, decision))
    }

    /**
     * Where [itemId] is, told to its own server, or, for a download that was
     * opened from the page of the box at home, to the box while that is in
     * reach: it is asked where to go on the next time, and passes it on to the
     * main server, which is often away then. To the main server when the box
     * isn't there (any more). Never to both, which would count the same moment
     * twice: once a report has gone out to the box, nobody else gets it,
     * whatever became of it.
     */
    private suspend fun report(itemId: String, request: ProgressRequest) {
        val told = Told(itemId, request, clock())
        last = told
        val there = servers?.onBox(itemId)
        if (there != null) {
            val body = Outgoing(request)
            try {
                api.updateProgressWith(there, body)
                told.to = Slot.BOX
                return
            } catch (e: IOException) {
                if (body.out) throw e
            } catch (e: HttpException) {
                // Not among the box's titles any more.
                if (e.code() != 404) throw e
            }
        }
        api.updateProgress(itemId, request)
        told.to = Slot.MAIN
    }

    /** The last report of all, for [placeOnBox], which asks only about titles
     *  of the main server. */
    private class Told(val itemId: String, val request: ProgressRequest, val at: Long) {
        /** Who has it; null: nobody (yet), as far as is known. */
        @Volatile
        var to: Slot? = null

        /** Where to go on after it: the servers take a film for watched past
         *  90 %, and begin it anew. */
        fun place(): Long {
            val whole = request.duration_ms ?: return request.view_offset_ms
            return if (request.view_offset_ms >= whole * 9 / 10) 0L else request.view_offset_ms
        }
    }

    @Volatile
    private var last: Told? = null

    /** The last [reportProgressDetached], which can still be on its way. */
    @Volatile
    private var lastDetached: Pair<String, Job>? = null

    internal var clock: () -> Long = { SystemClock.elapsedRealtime() }

    /**
     * Where to go on with [itemId], a download that was opened from the page of
     * the box at home: what the box says, once it has the last report, which may
     * have been sent only a moment ago; or that one, when the box doesn't have
     * it (yet); or what its page said. Null when it is no such download.
     */
    open suspend fun placeOnBox(itemId: String): Long? {
        val there = servers?.onBox(itemId) ?: return null
        withTimeoutOrNull(LAST_REPORT_MS) { lastDetached?.takeIf { it.first == itemId }?.second?.join() }
        val told = last?.takeIf { it.itemId == itemId }
        val passedOn = told?.to == Slot.BOX || (told?.to == Slot.MAIN && clock() - told.at > PASSED_ON_MS)
        if (told != null && !passedOn) return told.place()
        val item = try {
            withTimeoutOrNull(BOX_MS) { api.getItem(there).data }
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            null
        }
        return item?.view_offset_ms ?: told?.place() ?: cachedItem(there)?.view_offset_ms
    }

    /** A progress report, and whether any of it was sent: OkHttp asks for it
     *  only when there is a connection. */
    private class Outgoing(request: ProgressRequest) : RequestBody() {
        private val json = ADAPTER.toJson(request).encodeUtf8()

        @Volatile
        var out = false
            private set

        override fun contentType() = JSON
        override fun contentLength() = json.size.toLong()
        override fun writeTo(sink: BufferedSink) {
            out = true
            sink.write(json)
        }

        private companion object {
            val JSON = "application/json; charset=utf-8".toMediaType()
            val ADAPTER: JsonAdapter<ProgressRequest> by lazy { Moshi.Builder().build().adapter(ProgressRequest::class.java) }
        }
    }

    /** [updateProgress] for another device the phone drives — the
     *  Chromecast it casts to — reported under [clientName]. */
    open suspend fun updateProgressFor(
        clientName: String,
        itemId: String,
        offsetMs: Long,
        durationMs: Long?,
        state: String,
        decision: String?,
    ) {
        val request = ProgressRequest(offsetMs, durationMs, state, decision, clientName)
        val told = Told(itemId, request, clock()).also { last = it }
        // The Chromecast plays it from its own server, which counts it.
        api.updateProgress(itemId, request)
        told.to = Slot.MAIN
    }

    /** [reportProgressDetached] for another device (see [updateProgressFor]). */
    open fun reportProgressDetachedFor(
        clientName: String,
        itemId: String,
        offsetMs: Long,
        durationMs: Long?,
        state: String,
        decision: String?,
    ) {
        detachedScope.launch {
            try {
                updateProgressFor(clientName, itemId, offsetMs, durationMs, state, decision)
            } catch (_: Exception) { }
        }
    }

    /** Fire-and-forget progress publish on the app-lifetime
     *  [detachedScope]. Use for the terminal 'stopped' event, which
     *  must reach the server even as the player screen + ViewModel are
     *  being torn down by an auto-advance (a viewModelScope.launch
     *  would be cancelled before the PUT lands). Best-effort — server
     *  unreachability is swallowed. */
    open fun reportProgressDetached(
        itemId: String,
        offsetMs: Long,
        durationMs: Long?,
        state: String,
        decision: String? = null,
    ) {
        lastDetached = itemId to detachedScope.launch {
            try {
                updateProgress(itemId, offsetMs, durationMs, state, decision)
            } catch (_: Exception) { }
        }
    }

    /** Intro / credits markers for an episode. Movies and containers
     *  return an empty list; the network failure path also returns
     *  empty so the player doesn't fail-loud over an optional feature. */
    open suspend fun getMarkers(itemId: String): List<Marker> =
        try { api.getMarkers(itemId).data } catch (_: Exception) { emptyList() }

    open suspend fun search(query: String, limit: Int = 30, libraryId: String? = null): List<SearchResult> =
        api.search(query, limit, libraryId).data

    /**
     * Fetch lyrics for a track. Server returns 404 for non-track items
     * (movies, episodes) — we map that to null so the player overlay
     * silently hides for those types instead of error-banner-ing.
     *
     * The response carries both `plain` and `synced`. The player
     * prefers synced (LRC, line-by-line highlight); plain is the
     * fallback when LRCLIB has only an unstamped lyric. Both empty =
     * server cached "no lyrics" — also returned as null here.
     */
    open suspend fun getLyrics(itemId: String): tv.onscreen.mobile.data.model.LyricsResponse? {
        return try {
            val resp = api.getLyrics(itemId).data
            if (resp.plain.isEmpty() && resp.synced.isEmpty()) null else resp
        } catch (e: retrofit2.HttpException) {
            if (e.code() == 404) null else throw e
        }
    }

    /**
     * Read the per-user watching-status row for an item. Server always
     * returns 200; when the user has no recorded status, `data.status`
     * is the empty string. `WatchStatus.fromWire("")` yields null, so
     * callers get a single null sentinel for "no status set" without
     * having to pattern-match on HTTP codes.
     *
     * (Pre-server-PR-#27 this endpoint returned 404 for the no-row
     * case, which made the browser surface a "Failed to load
     * resource" console error on every visit — fixed server-side by
     * collapsing both paths to 200. The Android client never saw the
     * console error, but the contract change still simplifies us.)
     *
     * Any non-200 (network blip, server 5xx, auth expiry) bubbles —
     * the screen surfaces it like every other fetch failure.
     */
    open suspend fun getWatchStatus(itemId: String): WatchStatus? {
        // .status, not .data.status: the watch-status server handler writes
        // a BARE `{status,created_at,updated_at}` body (respond.JSON), not
        // the `{data:{…}}` envelope the rest of the API uses. The Retrofit
        // type is now WatchStatusResponse (not ApiResponse<…>) to match —
        // parsing the envelope made Moshi throw "Required value 'data'
        // missing" on every read, so a set status never loaded.
        return WatchStatus.fromWire(api.getWatchStatus(itemId).status)
    }

    /** PUT a new status. Returns the post-write value so the UI can
     *  reflect it without a follow-up GET. */
    open suspend fun setWatchStatus(itemId: String, status: WatchStatus): WatchStatus? {
        val body = WatchStatusRequest(status.wire)
        // .status, not .data.status (see getWatchStatus): the PUT succeeds
        // server-side but returns the same bare body. Parsing it as an
        // envelope threw AFTER the row had already changed, so the caller's
        // optimistic UI flip was reverted even though the write landed.
        return WatchStatus.fromWire(api.setWatchStatus(itemId, body).status)
    }

    /** Clear the row. Server is idempotent — 204 either way. */
    open suspend fun clearWatchStatus(itemId: String) {
        api.clearWatchStatus(itemId)
    }

    /** Mark played ([watched] = true) or unplayed. A show / season expands
     *  to every episode under it server-side; either way the resume point
     *  goes away. Throws on failure (429 when rate-limited, 422 for a type
     *  with no watch state) so callers can roll back an optimistic flip. */
    open suspend fun setWatched(itemId: String, watched: Boolean) {
        if (watched) api.markWatched(itemId) else api.markUnwatched(itemId)
    }

    /** What Play on a show / season starts. Throws on failure — callers
     *  treat any error (incl. a pre-v2.5 server's 404) as "no up-next". */
    open suspend fun getUpNext(itemId: String): tv.onscreen.mobile.data.model.UpNext =
        api.getUpNext(itemId).data

    /** EXIF for a photo. Server returns 200 with empty fields when
     *  the photo has no EXIF block (PNG, scanner-skipped HEIC) — we
     *  surface that as the [tv.onscreen.mobile.data.model.PhotoExif]
     *  default-empty instance. Item-not-found maps to null. */
    open suspend fun getPhotoExif(itemId: String): tv.onscreen.mobile.data.model.PhotoExif? {
        return try {
            api.getPhotoExif(itemId).data
        } catch (e: retrofit2.HttpException) {
            if (e.code() == 404) null else throw e
        }
    }

    private companion object {
        /** An album's worth of queue entries plus what the user browsed to
         *  reach it; the items are small. */
        const val RECENT_ITEMS_MAX = 64

        /** How long [placeOnBox] waits for the last report, and for the box. */
        const val LAST_REPORT_MS = 3_000L
        const val BOX_MS = 3_000L

        /** By then the box has heard from the main server what that was told
         *  (docs/outposts.md: within half a minute). */
        const val PASSED_ON_MS = 60_000L
    }
}
