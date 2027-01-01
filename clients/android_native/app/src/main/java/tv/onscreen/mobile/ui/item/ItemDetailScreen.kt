package tv.onscreen.mobile.ui.item

import androidx.annotation.StringRes
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.widthIn
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.CheckCircle
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Download
import androidx.compose.material.icons.filled.Downloading
import androidx.compose.material.icons.filled.Favorite
import androidx.compose.material.icons.filled.FavoriteBorder
import androidx.compose.material.icons.filled.PlayArrow
import androidx.compose.material.icons.filled.Shuffle
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilterChip
import androidx.compose.material3.OutlinedButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.ui.unit.Dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import androidx.work.WorkInfo
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.artworkUrl
import tv.onscreen.mobile.data.api.apiError
import tv.onscreen.mobile.data.downloads.DownloadChoices
import tv.onscreen.mobile.data.downloads.DownloadEntry
import tv.onscreen.mobile.data.downloads.DownloadStatus
import tv.onscreen.mobile.data.downloads.DownloadWorker
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.model.ItemDetail
import tv.onscreen.mobile.data.model.WatchStateValue
import tv.onscreen.mobile.data.model.WatchStatus
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.data.repository.FavoritesRepository
import tv.onscreen.mobile.data.repository.ItemRepository
import tv.onscreen.mobile.i18n.UiText
import tv.onscreen.mobile.i18n.asString
import tv.onscreen.mobile.playback.MusicQueue
import tv.onscreen.mobile.ui.adaptive.LocalContentWidth
import tv.onscreen.mobile.ui.adaptive.ReadableMaxWidth
import tv.onscreen.mobile.ui.player.ChapterNav
import tv.onscreen.mobile.ui.components.ErrorState
import tv.onscreen.mobile.ui.components.LoadingState
import tv.onscreen.mobile.ui.watch.episodeNumberLabel
import tv.onscreen.mobile.ui.watch.isWatchContainerType
import tv.onscreen.mobile.ui.watch.isWatchLeafType
import tv.onscreen.mobile.ui.watch.leafPlayLabel
import javax.inject.Inject
import tv.onscreen.mobile.data.home.ItemServers
import tv.onscreen.mobile.data.home.Slot

@HiltViewModel
class ItemDetailViewModel @Inject constructor(
    private val repo: ItemRepository,
    private val downloads: OnScreenDownloadManager,
    private val favorites: FavoritesRepository,
    private val serverPrefs: ServerPrefs,
    private val itemServers: ItemServers,
) : ViewModel() {

    private val _state = MutableStateFlow(ItemDetailUi())
    val state: StateFlow<ItemDetailUi> = _state.asStateFlow()

    /** The page's Download / Downloading X% / Downloaded button; null: none.
     *  From the persisted manifest, which the worker keeps up to date as it
     *  writes, so the user sees byte counters move in real time. */
    val download: StateFlow<DownloadUi?> =
        combine(_state, serverPrefs.slot, downloads.store.state) { ui, slot, manifest ->
            DownloadUi.of(ui, slot, manifest.entries)
        }.stateIn(viewModelScope, SharingStarted.Eagerly, null)

    private var mainJob: Job? = null
    private var loadJob: Job? = null

    /**
     * Load [itemId], or refresh it in place when the page already shows it
     * (the screen calls this again on return from the player). A refresh
     * keeps the detail, children and album start on screen until the new
     * ones land: resetting to a spinner wiped them, and until they came
     * back the page drew a greyed-out Play and "No playable files".
     */
    fun load(itemId: String) {
        loadJob?.cancel()
        val current = _state.value
        if (current.detail?.id != itemId || current.error != null) {
            _state.value = ItemDetailUi(loading = true, loadSeq = current.loadSeq)
        }
        loadJob = viewModelScope.launch {
            try {
                val detail = repo.getItem(itemId)
                val serverUrl = serverPrefs.getServerUrl()?.trimEnd('/').orEmpty()
                val container = isContainer(detail.type)
                val before = _state.value
                // A new loadSeq on every publish: the screen re-binds the
                // watch state and bookmarks to it.
                _state.value = if (before.detail?.id == itemId) {
                    before.copy(
                        loading = false,
                        detail = detail,
                        serverUrl = serverUrl,
                        childrenLoaded = before.childrenLoaded || !container,
                        loadSeq = before.loadSeq + 1,
                    )
                } else {
                    ItemDetailUi(
                        detail = detail,
                        serverUrl = serverUrl,
                        childrenLoaded = !container,
                        loadSeq = before.loadSeq + 1,
                    )
                }
                // The download manifest, for the Download button. A disk
                // read, so it takes nothing from the fetches below, and it
                // runs on its own: behind them it waited out a slow or
                // offline children fetch, and a refresh that cancelled this
                // load cancelled it too, leaving the button on stale state.
                viewModelScope.launch { downloads.store.load() }
                askMainServer(detail)
                // Watching-status is best-effort — the detail page is
                // useful even when the server is on an older build that
                // 404s the route. Fetched after the main detail so the
                // page renders without waiting on it.
                refreshWatchStatus(itemId)
                // Children list — tracks under an album, albums under an
                // artist, chapters under an audiobook. Without this list,
                // the user lands on a bare title + Play and has no way to
                // drill into the structure. Fetched straight after the
                // detail because a multi-file audiobook's Play and an
                // album's first track both wait on it. Best-effort: a
                // failure keeps what the page had (nothing, on a first
                // load), and the body shows the leaf-style layout.
                if (container) {
                    val kids = attempt { repo.getChildren(itemId) }
                    if (_state.value.detail?.id != itemId) return@launch
                    _state.value = _state.value.copy(
                        children = kids.getOrElse { _state.value.children },
                        childrenLoaded = true,
                    )
                }
                // Album / artist: no files of their own - Play starts the
                // first track (an artist's first album), and the playback
                // service queues the rest around it (MusicQueue).
                if (MusicQueue.startsFromContainer(detail.type)) {
                    val start = attempt {
                        MusicQueue.playStart(detail.type, _state.value.children) { repo.getChildren(it) }
                    }
                    if (_state.value.detail?.id != itemId) return@launch
                    _state.value = _state.value.copy(
                        playStartId = start.getOrElse { _state.value.playStartId },
                        playStartResolved = true,
                    )
                }
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                val s = _state.value
                _state.value = if (s.detail?.id == itemId) {
                    // The page is up (a refresh that failed, say offline
                    // after playing a download): keep it rather than swap
                    // it for an error screen, with nothing left pending.
                    s.copy(loading = false, childrenLoaded = true, playStartResolved = true)
                } else {
                    ItemDetailUi(loading = false, error = e.message, loadSeq = s.loadSeq)
                }
            }
        }
    }

    /**
     * While the box at home is in use, what can be downloaded is up to the main
     * server: the box gives out no files. Asked over the internet, so the page
     * doesn't wait for it, and without an answer there is no Download button.
     */
    private fun askMainServer(detail: ItemDetail) {
        val id = detail.main_item_id ?: return
        // Nothing of these can be downloaded, only what is in them.
        if (isWatchContainerType(detail.type) || MusicQueue.startsFromContainer(detail.type)) return
        mainJob?.cancel()
        mainJob = viewModelScope.launch {
            if (serverPrefs.slot.first() != Slot.BOX) return@launch
            // Its download is played by the main server's id, and the box hears
            // of that under its own.
            itemServers.sameOnBox(mainId = id, boxId = detail.id)
            if (_state.value.mainDetail?.id == id) return@launch
            val main = attempt { repo.getItem(id) }.getOrNull() ?: return@launch
            if (_state.value.detail?.id == detail.id) _state.value = _state.value.copy(mainDetail = main)
        }
    }

    /** [block]'s outcome, without swallowing cancellation the way
     *  runCatching does: a load superseded mid-fetch must stop, not write
     *  its failure over the page. */
    private inline fun <T> attempt(block: () -> T): Result<T> = try {
        Result.success(block())
    } catch (e: CancellationException) {
        throw e
    } catch (e: Exception) {
        Result.failure(e)
    }

    /** Top-level types that have a meaningful children list to
     *  surface on the detail page. Movies + episodes + tracks + photos
     *  are leaves (Play action only). book_author and book_series
     *  redirect to dedicated screens before children would render. */
    private fun isContainer(type: String): Boolean = type in setOf(
        // show / season are not listed: ItemWatchViewModel owns their
        // season → episode lists (with watch state), so fetching them here
        // too would be a duplicate round trip.
        "anime", "album", "artist", "audiobook", "podcast",
    )

    /** Re-pull the watching-status row. Called after a load and after
     *  every set/clear so the dropdown reflects post-write state. */
    private fun refreshWatchStatus(itemId: String) {
        viewModelScope.launch {
            try {
                val s = repo.getWatchStatus(itemId)
                _state.value = _state.value.copy(watchStatus = s)
            } catch (_: Exception) {
                // Old server / network blip — leave the previous value
                // alone. The user can re-enter the screen to retry.
            }
        }
    }

    /**
     * Set the watching status. Optimistic — we flip the local state
     * first so the dropdown reacts immediately, then fire the PUT.
     * On failure we revert.
     */
    fun setWatchStatus(status: WatchStatus) {
        val itemId = _state.value.detail?.id ?: return
        val previous = _state.value.watchStatus
        _state.value = _state.value.copy(watchStatus = status)
        viewModelScope.launch {
            try {
                repo.setWatchStatus(itemId, status)
            } catch (_: Exception) {
                _state.value = _state.value.copy(watchStatus = previous)
            }
        }
    }

    /** Clear the watching-status row. Server is idempotent so we don't
     *  bother with optimistic-on-failure rollback the same way set does
     *  — a concurrent set+clear race is a UX corner the user can fix
     *  by tapping again. */
    fun clearWatchStatus() {
        val itemId = _state.value.detail?.id ?: return
        val previous = _state.value.watchStatus
        _state.value = _state.value.copy(watchStatus = null)
        viewModelScope.launch {
            try {
                repo.clearWatchStatus(itemId)
            } catch (_: Exception) {
                _state.value = _state.value.copy(watchStatus = previous)
            }
        }
    }

    /** The version the picker is on (its file id); the page's first until
     *  the user picks another. */
    fun selectVersion(fileId: String) {
        _state.value = _state.value.copy(selectedFileId = fileId)
    }

    /**
     * Download tapped on [version]. Asks the server what it can offer
     * (v2.6 converted downloads) and then, per [DownloadChoices.plan]:
     * downloads the original at once (nothing smaller on offer, or an older
     * server), asks which size to take, or says why it can't (downloads
     * turned off; a stacked movie the server can't convert — its first file
     * is only part 1, so the original is never offered for one).
     */
    fun requestDownload(itemId: String, version: ItemVersions.Version) {
        if (_state.value.downloadPending) return
        _state.value = _state.value.copy(downloadPending = true)
        viewModelScope.launch {
            val options = try {
                DownloadChoices.Options.Offered(repo.downloadOptions(itemId, version.fileId))
            } catch (e: CancellationException) {
                throw e
            } catch (e: Exception) {
                if (isDownloadsDisabled(e)) DownloadChoices.Options.Disabled else DownloadChoices.Options.Unavailable
            }
            _state.value = _state.value.copy(downloadPending = false)
            when (val plan = DownloadChoices.plan(options, stacked = version.stacked)) {
                DownloadChoices.Plan.Original -> startDownload(version.fileId, itemId, quality = null)
                is DownloadChoices.Plan.Blocked -> _state.value = _state.value.copy(downloadError = plan.text)
                is DownloadChoices.Plan.Choose -> _state.value = _state.value.copy(
                    downloadChoice = DownloadChoiceUi(itemId, version.fileId, plan.choices),
                )
            }
        }
    }

    /** The user picked [choice] in the size dialog (or dismissed it: null). */
    fun chooseDownload(choice: DownloadChoices.Choice?) {
        val pending = _state.value.downloadChoice ?: return
        _state.value = _state.value.copy(downloadChoice = null)
        if (choice == null || !choice.enabled) return
        val quality = choice.quality.takeIf { it != DownloadChoices.ORIGINAL }
        startDownload(pending.fileId, pending.itemId, quality, qualityLabel = choice.label.takeIf { quality != null })
    }

    private fun isDownloadsDisabled(e: Exception): Boolean {
        val http = e as? retrofit2.HttpException ?: return false
        return http.code() == 403 && http.apiError()?.code == "DOWNLOADS_DISABLED"
    }

    private fun startDownload(fileId: String, itemId: String, quality: String?, qualityLabel: String? = null) {
        viewModelScope.launch {
            // Catch + surface in UI state. An uncaught throw here
            // crashes the process (viewModelScope's default handler
            // forwards to the thread's UncaughtExceptionHandler) — and
            // WorkManager.enqueueUniqueWork can throw for a handful of
            // OS-level reasons (foreground-service-type mismatch on
            // Android 14+, missing Hilt worker factory wiring, etc.).
            try {
                // The title as its own server has it: on the box's page the
                // main server's.
                val detail = _state.value.let { ui -> ui.mainDetail?.takeIf { it.id == itemId } ?: ui.detail }
                val file = detail?.files?.firstOrNull { it.id == fileId }
                downloads.enqueue(
                    fileId = fileId,
                    itemId = itemId,
                    itemTitle = detail?.title ?: "Download",
                    itemType = detail?.type ?: "movie",
                    container = file?.container,
                    posterPath = detail?.poster_path,
                    quality = quality,
                    qualityLabel = qualityLabel,
                )
            } catch (e: Exception) {
                android.util.Log.e("ItemDetailVM", "enqueue failed", e)
                _state.value = _state.value.copy(
                    downloadError = e.message?.let(UiText::raw) ?: UiText.res(R.string.item_download_start_failed),
                )
            }
        }
    }

    fun clearDownloadError() {
        _state.value = _state.value.copy(downloadError = null)
    }

    fun deleteDownload(fileId: String) {
        viewModelScope.launch {
            try {
                downloads.delete(fileId)
            } catch (e: Exception) {
                android.util.Log.e("ItemDetailVM", "delete failed", e)
            }
        }
    }

    /** Optimistic toggle. The detail returned from /items already
     *  carries [ItemDetail.is_favorite]; we flip it locally first so
     *  the heart icon reacts immediately, then fire the API call. On
     *  failure we revert — the operation is idempotent on the server
     *  side so a desync between local state and remote is the only
     *  thing to guard against. */
    fun toggleFavorite() {
        val current = _state.value.detail ?: return
        val nextValue = !current.is_favorite
        _state.value = _state.value.copy(detail = current.copy(is_favorite = nextValue))
        viewModelScope.launch {
            try {
                if (nextValue) favorites.add(current.id) else favorites.remove(current.id)
            } catch (_: Exception) {
                _state.value = _state.value.copy(detail = current)
            }
        }
    }
}

data class ItemDetailUi(
    val loading: Boolean = false,
    val detail: ItemDetail? = null,
    /** On the box at home: the same title on the main server, which is what
     *  Download is about. Null until that has answered, and elsewhere. */
    val mainDetail: ItemDetail? = null,
    /** Trimmed server origin (no trailing slash). Used to build artwork
     *  URLs for the hero image; empty until [load] resolves. */
    val serverUrl: String = "",
    /** Per-user watching-status row. Null = not yet set, or the server
     *  doesn't expose the route (older build). The dropdown reads this
     *  to highlight the active selection. */
    val watchStatus: WatchStatus? = null,
    /** Children of the active item — seasons under a show, episodes
     *  under a season, tracks under an album, etc. Empty for leaves
     *  and for types we don't drill into here (movies, photos,
     *  book_author/book_series — the last two route to dedicated
     *  screens). */
    val children: List<tv.onscreen.mobile.data.model.ChildItem> = emptyList(),
    /** Whether [children] has answered (either way). True at once for types
     *  that don't fetch children; until then an audiobook's Play waits
     *  instead of reading as "no playable files". */
    val childrenLoaded: Boolean = false,
    /** Album / artist: the track Play starts ([MusicQueue.playStart]); null
     *  until resolved or when there's nothing to play. */
    val playStartId: String? = null,
    val playStartResolved: Boolean = false,
    /** Bumped each time a load publishes a detail, including a refresh of
     *  the same item, so the screen can re-bind what hangs off it. */
    val loadSeq: Int = 0,
    val error: String? = null,
    /** Transient enqueue/delete error from the Download button. The
     *  screen reads this to show a Toast, then calls clearDownloadError
     *  so the same message doesn't fire again on recompose. */
    val downloadError: UiText? = null,
    /** The version the picker is on (a file id); null = the first. */
    val selectedFileId: String? = null,
    /** Download tapped: the server is being asked what it can offer. */
    val downloadPending: Boolean = false,
    /** The size dialog, while it is up. */
    val downloadChoice: DownloadChoiceUi? = null,
)

/**
 * The Download button. [itemId] and [fileId] are always the main server's, so
 * that a download is the same one whichever server is in use; the page of the
 * box at home shows another id of the same title.
 */
data class DownloadUi(
    val itemId: String,
    val fileId: String,
    val state: DownloadButtonState,
    /** What there is to download; null while the main server can't be
     *  reached. */
    val version: ItemVersions.Version? = null,
) {
    companion object {
        fun of(ui: ItemDetailUi, slot: Slot, entries: List<DownloadEntry>): DownloadUi? {
            val page = ui.detail ?: return null
            val picked = ItemVersions.pick(ItemVersions.of(page.files), ui.selectedFileId)
            fun offer(itemId: String, version: ItemVersions.Version) = DownloadUi(
                itemId, version.fileId,
                entries.firstOrNull { it.file_id == version.fileId }?.let(DownloadButtonState::fromEntry)
                    ?: DownloadButtonState.NotDownloaded,
                version,
            )
            if (slot == Slot.MAIN) return picked?.let { offer(page.id, it) }

            val itemId = page.main_item_id ?: return null
            // The version on the phone already, or else the one like the
            // page's: the files have ids of their own on the box.
            val versions = ui.mainDetail?.takeIf { it.id == itemId }?.let { ItemVersions.of(it.files) }.orEmpty()
            val version = versions.firstOrNull { v -> entries.any { it.file_id == v.fileId } }
                ?: versions.firstOrNull { it.label == picked?.label }
                ?: versions.firstOrNull()
            if (version != null) return offer(itemId, version)
            // No answer. What is on the phone is there all the same.
            val entry = entries.firstOrNull { it.item_id == itemId && it.status != DownloadStatus.FAILED } ?: return null
            return DownloadUi(itemId, entry.file_id, DownloadButtonState.fromEntry(entry))
        }
    }
}

/** The "Download" size dialog: [choices] for [fileId] of [itemId]. */
data class DownloadChoiceUi(
    val itemId: String,
    val fileId: String,
    val choices: List<DownloadChoices.Choice>,
)

/** UI-friendly snapshot of a single file's download state. Driven by
 *  the manifest; live WorkManager progress is reported via
 *  [DownloadEntry.downloaded_bytes]/size_bytes which the worker
 *  updates as it writes. */
sealed class DownloadButtonState {
    data object NotDownloaded : DownloadButtonState()
    /** Manager has scheduled the work but the WorkManager-level
     *  constraint (Wi-Fi only, network connected) hasn't fired the
     *  worker yet. Distinct from InProgress so the user sees that
     *  the request landed even when bytes haven't started flowing. */
    data object Queued : DownloadButtonState()
    /** The server is still making the smaller copy asked for; [progress]
     *  0..1 of its encode. */
    data class Converting(val progress: Float) : DownloadButtonState()
    data class InProgress(val downloadedBytes: Long, val totalBytes: Long) : DownloadButtonState() {
        val ratio: Float
            get() = if (totalBytes <= 0) 0f else (downloadedBytes.toFloat() / totalBytes.toFloat()).coerceIn(0f, 1f)
    }
    data object Completed : DownloadButtonState()
    data class Failed(val message: String?) : DownloadButtonState()

    companion object {
        fun fromEntry(e: DownloadEntry): DownloadButtonState = when (e.status) {
            DownloadStatus.COMPLETED -> Completed
            DownloadStatus.FAILED -> Failed(e.error)
            DownloadStatus.QUEUED -> Queued
            DownloadStatus.CONVERTING -> Converting(e.convert_progress.toFloat().coerceIn(0f, 1f))
            else -> InProgress(e.downloaded_bytes, e.size_bytes)
        }
    }
}

@Composable
private fun DownloadButton(
    state: DownloadButtonState,
    /** Asking the server what it can offer, after a tap. */
    pending: Boolean,
    onDownload: () -> Unit,
    onDelete: () -> Unit,
) {
    when (state) {
        DownloadButtonState.NotDownloaded -> OutlinedButton(onClick = onDownload, enabled = !pending) {
            if (pending) {
                CircularProgressIndicator(modifier = Modifier.size(18.dp), strokeWidth = 2.dp)
            } else {
                Icon(Icons.Default.Download, contentDescription = null)
            }
            Spacer(Modifier.width(6.dp))
            Text(stringResource(R.string.download))
        }
        DownloadButtonState.Queued -> OutlinedButton(onClick = onDelete) {
            Icon(Icons.Default.Downloading, contentDescription = null)
            Spacer(Modifier.width(6.dp))
            Text(stringResource(R.string.item_download_queued))
        }
        is DownloadButtonState.Converting -> Column {
            OutlinedButton(onClick = onDelete) {
                Icon(Icons.Default.Downloading, contentDescription = null)
                Spacer(Modifier.width(6.dp))
                Text(stringResource(R.string.item_download_preparing, (state.progress * 100).toInt()))
            }
            Spacer(Modifier.height(4.dp))
            LinearProgressIndicator(
                progress = { state.progress },
                modifier = Modifier.width(160.dp),
            )
        }
        is DownloadButtonState.InProgress -> Column {
            OutlinedButton(onClick = onDelete) {
                Icon(Icons.Default.Downloading, contentDescription = null)
                Spacer(Modifier.width(6.dp))
                Text(stringResource(R.string.item_download_progress, (state.ratio * 100).toInt()))
            }
            Spacer(Modifier.height(4.dp))
            LinearProgressIndicator(
                progress = { state.ratio },
                modifier = Modifier.width(160.dp),
            )
        }
        DownloadButtonState.Completed -> {
            // Tapping a completed download deletes the on-disk copy —
            // destructive, so confirm first rather than wiping it on a
            // stray tap of what reads as a passive "Downloaded" badge.
            var confirmRemove by remember { mutableStateOf(false) }
            OutlinedButton(onClick = { confirmRemove = true }) {
                Icon(Icons.Default.CheckCircle, contentDescription = null)
                Spacer(Modifier.width(6.dp))
                Text(stringResource(R.string.item_downloaded))
            }
            if (confirmRemove) {
                AlertDialog(
                    onDismissRequest = { confirmRemove = false },
                    title = { Text(stringResource(R.string.item_download_remove_title)) },
                    text = { Text(stringResource(R.string.item_download_remove_body)) },
                    confirmButton = {
                        TextButton(onClick = {
                            confirmRemove = false
                            onDelete()
                        }) { Text(stringResource(R.string.remove)) }
                    },
                    dismissButton = {
                        TextButton(onClick = { confirmRemove = false }) { Text(stringResource(R.string.cancel)) }
                    },
                )
            }
        }
        is DownloadButtonState.Failed -> OutlinedButton(onClick = onDownload, enabled = !pending) {
            Icon(Icons.Default.Close, contentDescription = null)
            Spacer(Modifier.width(6.dp))
            Text(stringResource(R.string.retry))
        }
    }
}

/** "Download" → which size: the original, or a smaller copy the server
 *  converts first ("720p · 4 Mbps"). One above the user's streaming limit is
 *  listed but can't be picked, with the reason under it. */
@Composable
private fun DownloadQualityDialog(
    choices: List<DownloadChoices.Choice>,
    onPick: (DownloadChoices.Choice) -> Unit,
    onDismiss: () -> Unit,
) {
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(stringResource(R.string.download)) },
        text = {
            Column {
                Text(
                    stringResource(R.string.item_download_size_body),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Spacer(Modifier.height(8.dp))
                choices.forEach { c ->
                    Column(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clickable(enabled = c.enabled) { onPick(c) }
                            .padding(vertical = 10.dp),
                    ) {
                        Text(
                            c.labelText.asString(),
                            style = MaterialTheme.typography.bodyLarge,
                            color = if (c.enabled) MaterialTheme.colorScheme.onSurface
                                else MaterialTheme.colorScheme.onSurfaceVariant.copy(alpha = 0.6f),
                        )
                        c.note?.let {
                            Text(
                                it.asString(),
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                }
            }
        },
        confirmButton = {},
        dismissButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) } },
    )
}

private fun formatDuration(ms: Long): String {
    val totalSec = ms / 1000
    val h = totalSec / 3600
    val m = (totalSec % 3600) / 60
    val s = totalSec % 60
    return if (h > 0) "%d:%02d:%02d".format(h, m, s) else "%d:%02d".format(m, s)
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ItemDetailScreen(
    itemId: String,
    onPlay: (String) -> Unit,
    /** Play ignoring the resume point (album / artist → first track). */
    onPlayFromStart: (String) -> Unit = onPlay,
    /** Play an item from a given position (an audiobook bookmark: the
     *  book or chapter it's in, and where). */
    onPlayAt: (String, Long) -> Unit,
    /** Play a given version (file) of the item — the version picker's. */
    onPlayVersion: (String, String) -> Unit = { id, _ -> onPlay(id) },
    onOpenItem: (String) -> Unit,
    onOpenPhoto: (String) -> Unit,
    onOpenAuthor: (String) -> Unit,
    onOpenSeries: (String) -> Unit,
    onOpenBook: (String) -> Unit,
    onBack: () -> Unit,
    vm: ItemDetailViewModel = hiltViewModel(),
    watchVm: ItemWatchViewModel = hiltViewModel(),
    bookmarksVm: AudiobookBookmarksViewModel = hiltViewModel(),
    musicVm: MusicExtrasViewModel = hiltViewModel(),
) {
    LaunchedEffect(itemId) { vm.load(itemId) }
    val ui by vm.state.collectAsStateWithLifecycle()

    // Music discovery (v2.6): an artist's similar artists and appearances,
    // and Instant mix on an artist / album / track — played from 0:00 as a
    // queue (the mix waits in InstantMixQueue for the player).
    val musicUi by musicVm.state.collectAsStateWithLifecycle()
    LaunchedEffect(ui.detail?.id) { ui.detail?.let(musicVm::bind) }
    LaunchedEffect(musicVm) { musicVm.playMix.collect { first -> onPlayFromStart(first) } }

    // Audiobook bookmarks bind to each loaded detail — incl. the refresh on
    // return from the player, which is how one just added there shows up.
    // Keyed on loadSeq rather than the detail itself so a favourite toggle
    // (a detail copy) doesn't re-fetch them.
    val bookmarksUi by bookmarksVm.state.collectAsStateWithLifecycle()
    LaunchedEffect(ui.detail?.id, ui.loadSeq) { ui.detail?.let(bookmarksVm::bind) }

    // Watch state (watched toggle / up-next / episode marks) binds to each
    // loaded detail the same way — the refresh on return from the player
    // is what brings back resume points and marks made there. The refresh
    // keeps the id, so the id alone would no longer re-bind.
    val watchUi by watchVm.state.collectAsStateWithLifecycle()
    LaunchedEffect(ui.detail?.id, ui.loadSeq) { ui.detail?.let(watchVm::bind) }

    // Surface enqueue / delete failures from the Download button as a
    // Toast so the user gets feedback instead of a silent no-op.
    val context = androidx.compose.ui.platform.LocalContext.current
    LaunchedEffect(ui.downloadError) {
        val msg = ui.downloadError?.asString(context) ?: return@LaunchedEffect
        android.widget.Toast.makeText(context, msg, android.widget.Toast.LENGTH_LONG).show()
        vm.clearDownloadError()
    }
    // Download → which size (original, or a smaller copy the server makes).
    ui.downloadChoice?.let { pending ->
        DownloadQualityDialog(
            choices = pending.choices,
            onPick = vm::chooseDownload,
            onDismiss = { vm.chooseDownload(null) },
        )
    }
    LaunchedEffect(watchUi.message) {
        val msg = watchUi.message?.asString(context) ?: return@LaunchedEffect
        android.widget.Toast.makeText(context, msg, android.widget.Toast.LENGTH_SHORT).show()
        watchVm.consumeMessage()
    }
    LaunchedEffect(bookmarksVm) {
        bookmarksVm.messages.collect { res ->
            android.widget.Toast.makeText(context, res, android.widget.Toast.LENGTH_SHORT).show()
        }
    }
    LaunchedEffect(musicVm) {
        musicVm.messages.collect { msg ->
            android.widget.Toast.makeText(context, msg, android.widget.Toast.LENGTH_SHORT).show()
        }
    }

    // Type-based redirects: photos open straight into the full-screen
    // viewer; book_author + book_series have dedicated screens that
    // render the children list. The shared ItemDetailScreen would
    // just show a title with no useful body for these types since
    // they don't carry a playable file. AppNav wires these callbacks
    // to navigate WITH popUpTo(item) so the destination replaces this
    // detail screen on the back stack — earlier we did navigate-then-
    // popBackStack which raced and popped the just-pushed entry.
    LaunchedEffect(ui.detail?.id, ui.detail?.type) {
        val d = ui.detail ?: return@LaunchedEffect
        when (d.type) {
            "photo" -> onOpenPhoto(d.id)
            "book_author" -> onOpenAuthor(d.id)
            "book_series" -> onOpenSeries(d.id)
        }
    }

    Scaffold(
        topBar = {
            TopAppBar(
                title = { Text(ui.detail?.title ?: "") },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = stringResource(R.string.back))
                    }
                },
                actions = {
                    val d = ui.detail
                    if (d != null) {
                        IconButton(onClick = { vm.toggleFavorite() }) {
                            Icon(
                                imageVector = if (d.is_favorite) Icons.Default.Favorite else Icons.Default.FavoriteBorder,
                                contentDescription = stringResource(
                                    if (d.is_favorite) R.string.item_favorite_remove else R.string.item_favorite_add,
                                ),
                            )
                        }
                        // Report a problem (movies / episodes / shows / seasons).
                        ReportProblemAction(
                            itemId = d.id,
                            itemType = d.type,
                            fileId = d.files.firstOrNull()?.id,
                            itemLabel = d.title,
                        )
                    }
                },
            )
        },
    ) { padding ->
        Box(
            modifier = Modifier
                .fillMaxSize()
                .padding(padding),
        ) {
            when {
                ui.loading -> LoadingState()
                ui.error != null -> ErrorState(message = ui.error, onRetry = { vm.load(itemId) })
                ui.detail != null -> {
                    val d = ui.detail!!
                    val download by vm.download.collectAsStateWithLifecycle()
                    val chapters = d.files.firstOrNull()?.chapters.orEmpty()
                    val showChapters = d.type == "audiobook" && chapters.isNotEmpty()
                    // A multi-disc album's tracks, disc by disc. Display
                    // only: ui.children keeps the server's order, which is
                    // the play order MusicQueue queues.
                    val discs = remember(d.type, ui.children) {
                        if (d.type == "album") albumDiscGroups(ui.children) else emptyList()
                    }
                    // The item's versions: an edition each, a stacked movie's
                    // parts as one (ItemVersions).
                    val versions = remember(d.files) { ItemVersions.of(d.files) }
                    val version = ItemVersions.pick(versions, ui.selectedFileId)
                    // Wide content (a tablet or Chromebook, not a list-detail
                    // pane): the artwork gets a pane of its own at the start
                    // and the page scrolls beside it, instead of a full-width
                    // hero over everything. The poster suits a tall pane best.
                    val contentWidth = LocalContentWidth.current
                    val sidePath = d.poster_path ?: d.fanart_path
                    val sideArt = contentWidth != Dp.Unspecified && contentWidth >= ReadableMaxWidth &&
                        !sidePath.isNullOrEmpty() && ui.serverUrl.isNotEmpty()
                    val sideWidth = if (sideArt) contentWidth * 0.38f else 0.dp
                    // Artwork is requested at the width it shows at (it was a
                    // fixed 1080px, soft on a large screen).
                    val density = androidx.compose.ui.platform.LocalDensity.current
                    val heroWidthPx = with(density) {
                        val w = if (contentWidth != Dp.Unspecified) contentWidth else 400.dp
                        w.roundToPx().coerceIn(720, 2560)
                    }
                    if (sideArt) {
                        Box(
                            modifier = Modifier
                                .width(sideWidth)
                                .fillMaxHeight()
                                .background(MaterialTheme.colorScheme.surfaceVariant),
                        ) {
                            coil.compose.AsyncImage(
                                model = artworkUrl(
                                    ui.serverUrl, sidePath.orEmpty(),
                                    width = with(density) { sideWidth.roundToPx() }.coerceIn(480, 1600),
                                    version = d.updated_at,
                                ),
                                contentDescription = null,
                                contentScale = androidx.compose.ui.layout.ContentScale.Crop,
                                modifier = Modifier.fillMaxSize(),
                            )
                        }
                    }
                    // Children list can run long (50-episode anime
                    // seasons, 200-track classical albums) and chapter
                    // tables likewise — render the whole page in a
                    // LazyColumn so only the visible rows compose.
                    LazyColumn(modifier = Modifier.fillMaxSize().padding(start = sideWidth)) {
                        // Hero art — fanart_path (16:9 backdrop) when
                        // present, falling back to poster_path. Edge-to-
                        // edge at the top of the page; the body content
                        // gets its own horizontal padding below so the
                        // image doesn't sit framed by a thin border.
                        // (Not with the side pane above, which shows it.)
                        val heroPath = d.fanart_path ?: d.poster_path
                        if (!sideArt && !heroPath.isNullOrEmpty() && ui.serverUrl.isNotEmpty()) {
                            item(key = "hero") {
                                // A window wider than it is tall (a Quest
                                // panel, a tablet, a phone on its side): a
                                // full-width 16:9 hero filled the window and
                                // pushed the title and buttons below the fold.
                                // There it's capped at 42% of the height and
                                // cropped; a portrait phone keeps 16:9.
                                val config = androidx.compose.ui.platform.LocalConfiguration.current
                                val heroSize = if (config.screenWidthDp > config.screenHeightDp) {
                                    Modifier.height((config.screenHeightDp * 0.42f).dp)
                                } else {
                                    Modifier.aspectRatio(16f / 9f)
                                }
                                // surfaceVariant placeholder so there's
                                // no blank flash before the poster loads.
                                Box(
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .then(heroSize)
                                        .background(MaterialTheme.colorScheme.surfaceVariant),
                                ) {
                                    coil.compose.AsyncImage(
                                        model = artworkUrl(ui.serverUrl, heroPath, width = heroWidthPx, version = d.updated_at),
                                        contentDescription = null,
                                        contentScale = androidx.compose.ui.layout.ContentScale.Crop,
                                        modifier = Modifier.fillMaxSize(),
                                    )
                                }
                            }
                        }
                        item(key = "header") {
                            Column(modifier = Modifier.padding(16.dp)) {
                                DetailTitle(d, ui.serverUrl)
                                // Year, then the studios / networks (v2.6).
                                detailMetaLine(d.year, d.studios)?.let { line ->
                                    Text(line, style = MaterialTheme.typography.bodyMedium)
                                }
                                // IMDb / RT / Metacritic, when known.
                                externalRatingsLine(d.external_ratings)?.let { line ->
                                    Text(line, style = MaterialTheme.typography.bodyMedium)
                                }
                                // Editions / a stacked movie's parts (v2.6):
                                // one chip per version when there is a choice.
                                // Play and Download act on the one picked.
                                if (versions.size > 1 && version != null) {
                                    Spacer(Modifier.height(12.dp))
                                    VersionPicker(
                                        versions = versions,
                                        selectedFileId = version.fileId,
                                        onSelect = vm::selectVersion,
                                    )
                                }
                                Spacer(Modifier.height(16.dp))
                                // What Play resolves to isn't known yet: a
                                // multi-file audiobook plays through its
                                // chapter children, an album / artist through
                                // its first track. Until those answer, Play
                                // waits rather than reading as unplayable.
                                val playPending =
                                    (d.type == "audiobook" && d.files.isEmpty() && !ui.childrenLoaded) ||
                                        (MusicQueue.startsFromContainer(d.type) && !ui.playStartResolved)
                                // Show / season: the up-next button + Mark
                                // all (ItemWatchSections) replace Play —
                                // a container has no files of its own.
                                if (isWatchContainerType(d.type)) {
                                    ContainerWatchHeader(
                                        ui = watchUi,
                                        itemId = itemId,
                                        itemType = d.type,
                                        itemTitle = d.title,
                                        onPlay = onPlay,
                                        onMarkAll = watchVm::markAll,
                                    )
                                } else Row {
                                    // Books route to the dedicated reader
                                    // (CBZ/CBR page-flip or EPUB WebView);
                                    // every other type goes to ExoPlayer.
                                    val isBook = d.type == "book"
                                    // No playable file → no Play action.
                                    // Books still open the reader (their
                                    // bytes are the archive itself, not
                                    // surfaced as a "file"); albums and
                                    // artists play their first track (see
                                    // ItemDetailUi.playStartId); every other
                                    // type with an empty files list would
                                    // hand the player nothing and error,
                                    // so show a disabled affordance + note
                                    // instead.
                                    val hasFile = d.files.isNotEmpty()
                                    val musicStart = ui.playStartId
                                    // The player starts at the resume point
                                    // (PlayerViewModel.prepare reads
                                    // view_offset_ms), so say so. The watch
                                    // VM's copy wins once bound: a mark
                                    // clears the resume point.
                                    val bound = watchUi.itemId == d.id
                                    val leafLabel = leafPlayLabel(
                                        resumeMs = if (bound) watchUi.resumeMs else d.view_offset_ms,
                                        watched = if (bound) watchUi.itemWatched
                                            else d.watch_state == WatchStateValue.WATCHED,
                                    ).asString()
                                    if (isBook || hasFile || isMultiFileBook(d, ui.children)) {
                                        // (A multi-file audiobook has no file
                                        // of its own; the player resolves it
                                        // to the chapter to resume.)
                                        val label = if (isBook) stringResource(R.string.item_read) else leafLabel
                                        // On the box's page: the download has
                                        // the main server's id.
                                        val onPhone = download?.takeIf {
                                            it.itemId != itemId && it.state == DownloadButtonState.Completed &&
                                                ui.selectedFileId == null
                                        }
                                        Button(onClick = {
                                            when {
                                                isBook -> onOpenBook(itemId)
                                                onPhone != null -> onPlay(onPhone.itemId)
                                                // A version picked among several.
                                                versions.size > 1 && version != null ->
                                                    onPlayVersion(itemId, version.fileId)
                                                else -> onPlay(itemId)
                                            }
                                        }) {
                                            Icon(Icons.Default.PlayArrow, contentDescription = null)
                                            Spacer(Modifier.width(6.dp))
                                            Text(label)
                                        }
                                    } else if (musicStart != null) {
                                        // From 0:00: a partial play of track 1
                                        // leaves a resume point, but "play the
                                        // album" means from the top.
                                        Button(onClick = { onPlayFromStart(musicStart) }) {
                                            Icon(Icons.Default.PlayArrow, contentDescription = null)
                                            Spacer(Modifier.width(6.dp))
                                            Text(stringResource(R.string.play))
                                        }
                                    } else if (playPending) {
                                        // Same size as the Play it turns into:
                                        // a spinner where the icon goes, and the
                                        // label an audiobook will settle on.
                                        Button(onClick = {}, enabled = false) {
                                            Box(Modifier.size(24.dp), contentAlignment = Alignment.Center) {
                                                CircularProgressIndicator(
                                                    modifier = Modifier.size(18.dp),
                                                    strokeWidth = 2.dp,
                                                )
                                            }
                                            Spacer(Modifier.width(6.dp))
                                            Text(if (d.type == "audiobook") leafLabel else stringResource(R.string.play))
                                        }
                                    } else {
                                        Button(onClick = {}, enabled = false) {
                                            Icon(Icons.Default.PlayArrow, contentDescription = null)
                                            Spacer(Modifier.width(6.dp))
                                            Text(stringResource(R.string.play))
                                        }
                                    }
                                    // One version is downloadable from the
                                    // detail page — the one picked, keyed by
                                    // its file (a stacked movie's part 1).
                                    // Multi-file items (audiobooks with
                                    // chapters) would need a per-file picker,
                                    // scoped out for v1 of offline.
                                    download?.let { dl ->
                                        Spacer(Modifier.width(8.dp))
                                        DownloadButton(
                                            state = dl.state,
                                            pending = ui.downloadPending,
                                            onDownload = { dl.version?.let { vm.requestDownload(dl.itemId, it) } },
                                            onDelete = { vm.deleteDownload(dl.fileId) },
                                        )
                                    }
                                }
                                // (Albums / artists: only once the first
                                // track lookup came back empty; audiobooks
                                // once their children did.)
                                val hasMusicStart = MusicQueue.startsFromContainer(d.type) && ui.playStartId != null
                                if (d.files.isEmpty() && d.type != "book" && !isWatchContainerType(d.type) &&
                                    !playPending && !hasMusicStart && !isMultiFileBook(d, ui.children)
                                ) {
                                    Spacer(Modifier.height(8.dp))
                                    Text(
                                        // An artist with no albums of its own (one that
                                        // only appears on others') has nothing to play
                                        // here, but "No playable files" read as broken.
                                        stringResource(
                                            if (d.type == "artist") {
                                                R.string.item_artist_no_albums
                                            } else {
                                                R.string.item_no_playable_files
                                            },
                                        ),
                                        style = MaterialTheme.typography.bodyMedium,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                                // Instant mix (v2.6): the seed's own tracks,
                                // then similar artists', as a queue.
                                if (canSeedInstantMix(d.type)) {
                                    Spacer(Modifier.height(8.dp))
                                    OutlinedButton(
                                        onClick = { musicVm.instantMix(d.id) },
                                        enabled = !musicUi.mixLoading,
                                    ) {
                                        if (musicUi.mixLoading) {
                                            CircularProgressIndicator(modifier = Modifier.size(18.dp), strokeWidth = 2.dp)
                                        } else {
                                            Icon(Icons.Default.Shuffle, contentDescription = null)
                                        }
                                        Spacer(Modifier.width(6.dp))
                                        Text(stringResource(R.string.music_instant_mix))
                                    }
                                }
                                // Movie / episode: watched toggle.
                                if (isWatchLeafType(d.type)) {
                                    Spacer(Modifier.height(8.dp))
                                    LeafWatchedToggle(
                                        watched = watchUi.itemWatched,
                                        busy = watchUi.markBusy,
                                        onToggle = watchVm::toggleItemWatched,
                                    )
                                }
                                // Watching-status picker. Renders for the
                                // types where the v2.2 anime track surfaces
                                // mean a "where am I in this" question is
                                // meaningful — TV show containers and seasons.
                                if (d.type == "show" || d.type == "season" || d.type == "anime") {
                                    Spacer(Modifier.height(16.dp))
                                    WatchStatusPicker(
                                        active = ui.watchStatus,
                                        onPick = vm::setWatchStatus,
                                        onClear = vm::clearWatchStatus,
                                    )
                                }
                                // Audio-quality badges. Hidden when the item
                                // isn't audio-bearing. Static badges, not
                                // chips — they're display-only, never tapped.
                                val audioBadges = AudioQualityBadges.badges(d.files.firstOrNull())
                                if (audioBadges.isNotEmpty()) {
                                    Spacer(Modifier.height(12.dp))
                                    AudioBadgeRow(audioBadges)
                                }
                                if (!d.summary.isNullOrEmpty()) {
                                    Spacer(Modifier.height(16.dp))
                                    Text(d.summary, style = MaterialTheme.typography.bodyMedium)
                                }
                            }
                        }

                        // Audiobook bookmarks — above the chapter list,
                        // which can run to hundreds of rows. Tapping one
                        // plays the book (or the chapter file it's in)
                        // from its position.
                        bookmarkSection(
                            ui = bookmarksUi,
                            chapterOrder = chapterOrderOf(ui.children),
                            onPlay = { b -> onPlayAt(b.item_id, b.position_ms) },
                            onEditNote = { b, note -> bookmarksVm.updateNote(b.id, note) },
                            onDelete = { b -> bookmarksVm.delete(b.id) },
                            onRetry = bookmarksVm::retry,
                        )

                        // Audiobook chapters: m4b / mp3 / flac books
                        // surface their embedded chapter table.
                        if (showChapters) {
                            item(key = "chapters-header") {
                                Column(modifier = Modifier.padding(horizontal = 16.dp)) {
                                    Spacer(Modifier.height(8.dp))
                                    Text(stringResource(R.string.item_chapters), style = MaterialTheme.typography.titleMedium)
                                    Spacer(Modifier.height(8.dp))
                                }
                            }
                            itemsIndexed(chapters) { i, c ->
                                Row(
                                    modifier = Modifier
                                        .fillMaxWidth()
                                        .padding(horizontal = 16.dp, vertical = 6.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                ) {
                                    // The chapter's still, when the server has
                                    // one (v2.6 thumb_url). Decorative.
                                    ChapterNav.thumbUrl(ui.serverUrl, c)?.let { url ->
                                        coil.compose.AsyncImage(
                                            model = url,
                                            contentDescription = null,
                                            contentScale = androidx.compose.ui.layout.ContentScale.Crop,
                                            modifier = Modifier
                                                .width(80.dp)
                                                .aspectRatio(16f / 9f)
                                                .background(MaterialTheme.colorScheme.surfaceVariant),
                                        )
                                        Spacer(Modifier.width(12.dp))
                                    }
                                    Text(
                                        text = "${i + 1}. ${c.title}",
                                        style = MaterialTheme.typography.bodyMedium,
                                        modifier = Modifier.padding(end = 12.dp),
                                    )
                                    Text(
                                        text = formatDuration(c.start_ms),
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                            }
                        }

                        // Children — seasons under a show, episodes
                        // under a season, tracks under an album, etc.
                        // The header noun adapts to the parent type so
                        // the section heading isn't always "Children".
                        // Shows / seasons get the watch-aware season →
                        // episode list instead (ItemWatchSections).
                        if (isWatchContainerType(d.type)) {
                            watchEpisodeSection(
                                ui = watchUi,
                                onSelectSeason = watchVm::selectSeason,
                                onOpenEpisode = onOpenItem,
                                onToggleEpisode = watchVm::toggleEpisodeWatched,
                                onMarkSeason = watchVm::markSeason,
                                onRetry = watchVm::retry,
                            )
                        } else if (ui.children.isNotEmpty()) {
                            item(key = "children-header") {
                                Column(modifier = Modifier.padding(horizontal = 16.dp)) {
                                    Spacer(Modifier.height(16.dp))
                                    Text(
                                        stringResource(childrenSectionTitle(d.type)),
                                        style = MaterialTheme.typography.titleMedium,
                                    )
                                    Spacer(Modifier.height(8.dp))
                                }
                            }
                            if (discs.size > 1) {
                                // Every disc restarts at track 1, so each
                                // disc's run gets a heading.
                                discs.forEachIndexed { i, group ->
                                    item(key = "disc-${group.disc}") {
                                        Text(
                                            stringResource(R.string.disc_heading, group.disc),
                                            style = MaterialTheme.typography.titleSmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                            modifier = Modifier.padding(
                                                start = 16.dp,
                                                end = 16.dp,
                                                top = if (i == 0) 0.dp else 16.dp,
                                            ),
                                        )
                                    }
                                    items(group.tracks, key = { it.id }) { child ->
                                        Box(modifier = Modifier.padding(horizontal = 16.dp)) {
                                            ChildRow(child = child, onClick = { onOpenItem(child.id) })
                                        }
                                    }
                                }
                            } else {
                                items(ui.children, key = { it.id }) { child ->
                                    Box(modifier = Modifier.padding(horizontal = 16.dp)) {
                                        ChildRow(child = child, onClick = { onOpenItem(child.id) })
                                    }
                                }
                            }
                        } else if (!ui.childrenLoaded) {
                            // Only a container is ever waiting on children.
                            item(key = "children-loading") {
                                Box(Modifier.fillMaxWidth().padding(24.dp), contentAlignment = Alignment.Center) {
                                    CircularProgressIndicator()
                                }
                            }
                        }
                        // An artist's similar artists and the albums by
                        // others it appears on (v2.6; none on older servers).
                        if (musicUi.artistId == d.id && musicUi.similar.isNotEmpty()) {
                            item(key = "similar-artists") {
                                SimilarArtistsRow(musicUi.similar, ui.serverUrl, onOpen = onOpenItem)
                            }
                        }
                        if (musicUi.artistId == d.id && musicUi.appearsOn.isNotEmpty()) {
                            item(key = "appears-on") {
                                AppearsOnRow(musicUi.appearsOn, ui.serverUrl, onOpen = onOpenItem)
                            }
                        }
                        item(key = "bottom-spacer") { Spacer(Modifier.height(16.dp)) }
                    }
                }
            }
        }
    }
}

/**
 * Static, non-interactive audio-quality badges (Hi-Res / 24-96 /
 * ReplayGain). Display-only, so rendered as Surface pills rather than
 * AssistChips that would invite a tap. FlowRow so a long badge set wraps
 * instead of clipping on a narrow phone.
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun AudioBadgeRow(labels: List<UiText>) {
    FlowRow {
        labels.forEach { badge ->
            val label = badge.asString()
            Surface(
                shape = RoundedCornerShape(8.dp),
                color = MaterialTheme.colorScheme.surfaceVariant,
                contentColor = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.padding(end = 6.dp, bottom = 6.dp),
            ) {
                Text(
                    label,
                    style = MaterialTheme.typography.labelMedium,
                    modifier = Modifier.padding(horizontal = 10.dp, vertical = 6.dp),
                )
            }
        }
    }
}

/**
 * The title: a movie's or show's clear logo when it has one (v2.6), else the
 * text. The logo is a transparent PNG fetched at its own size; it falls back
 * to the text if it fails to load, and reads as the title to accessibility
 * services either way.
 */
@Composable
private fun DetailTitle(d: ItemDetail, serverUrl: String) {
    val logo = detailLogoUrl(serverUrl, d)
    var logoFailed by remember(logo) { mutableStateOf(false) }
    if (logo != null && !logoFailed) {
        coil.compose.AsyncImage(
            model = logo,
            contentDescription = d.title,
            contentScale = androidx.compose.ui.layout.ContentScale.Fit,
            alignment = Alignment.CenterStart,
            onError = { logoFailed = true },
            modifier = Modifier
                .fillMaxWidth(0.75f)
                .heightIn(max = 96.dp)
                .semantics { heading() },
        )
    } else {
        Text(
            d.title,
            style = MaterialTheme.typography.headlineSmall,
            modifier = Modifier.semantics { heading() },
        )
    }
}

/** One chip per version (edition, or a stacked movie as one "· 2 parts"
 *  version). FlowRow, so long edition names wrap on a narrow phone. */
@OptIn(ExperimentalLayoutApi::class, ExperimentalMaterial3Api::class)
@Composable
private fun VersionPicker(
    versions: List<ItemVersions.Version>,
    selectedFileId: String,
    onSelect: (String) -> Unit,
) {
    Column {
        Text(stringResource(R.string.item_version), style = MaterialTheme.typography.labelLarge)
        Spacer(Modifier.height(4.dp))
        FlowRow {
            versions.forEach { v ->
                val selected = v.fileId == selectedFileId
                FilterChip(
                    selected = selected,
                    onClick = { onSelect(v.fileId) },
                    label = { Text(v.label.asString()) },
                    leadingIcon = if (selected) {
                        { Icon(Icons.Default.Check, contentDescription = null, modifier = Modifier.size(16.dp)) }
                    } else {
                        null
                    },
                    modifier = Modifier.padding(end = 8.dp),
                )
            }
        }
    }
}

/** A multi-file audiobook: no file of its own, chapters as children. */
private fun isMultiFileBook(
    d: ItemDetail,
    children: List<tv.onscreen.mobile.data.model.ChildItem>,
): Boolean = d.type == "audiobook" && d.files.isEmpty() && children.any { it.type == "audiobook_chapter" }

@StringRes
private fun childrenSectionTitle(parentType: String): Int = when (parentType) {
    "show", "anime" -> R.string.item_seasons
    "season" -> R.string.item_episodes
    "album" -> R.string.item_tracks
    "artist" -> R.string.item_albums
    "audiobook" -> R.string.item_chapters
    "podcast" -> R.string.item_episodes
    else -> R.string.item_items
}

@Composable
private fun ChildRow(
    child: tv.onscreen.mobile.data.model.ChildItem,
    onClick: () -> Unit,
) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick)
            .padding(vertical = 10.dp),
    ) {
        // index when present (S01E03, track 3) — gives a stable
        // ordering hint even when the title doesn't carry one.
        if (child.index != null) {
            Text(
                // "1–2." for a multi-episode file.
                text = "${episodeNumberLabel(child.index, child.index_end)}.",
                style = MaterialTheme.typography.bodyMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.padding(end = 12.dp).widthIn(min = 40.dp),
            )
        }
        Column(modifier = Modifier.weight(1f, fill = true)) {
            Text(child.title, style = MaterialTheme.typography.bodyLarge)
            if (child.year != null) {
                Text(
                    child.year.toString(),
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
        if (child.duration_ms != null && child.duration_ms > 0) {
            Text(
                text = formatDuration(child.duration_ms),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

/**
 * Five-state watching-status picker. Mirrors the v2.2 server enum:
 * Plan to Watch / Watching / On Hold / Completed / Dropped. The active
 * choice highlights with the primary colour; tapping the active one a
 * second time clears it (idempotent on the server side).
 */
@OptIn(ExperimentalLayoutApi::class)
@Composable
private fun WatchStatusPicker(
    active: WatchStatus?,
    onPick: (WatchStatus) -> Unit,
    onClear: () -> Unit,
) {
    Column {
        Text(
            stringResource(R.string.item_watching_status),
            style = MaterialTheme.typography.labelLarge,
        )
        Spacer(Modifier.height(4.dp))
        // FlowRow so the five options wrap on narrow phones instead of
        // clipping the trailing ones off-screen.
        FlowRow {
            WatchStatus.values().forEach { s ->
                val isActive = active == s
                TextButton(
                    onClick = { if (isActive) onClear() else onPick(s) },
                ) {
                    // Non-color selection cue: a leading check on the
                    // active option so the choice reads for color-blind
                    // users, not just by the accent tint.
                    if (isActive) {
                        Icon(
                            Icons.Default.Check,
                            contentDescription = stringResource(R.string.common_selected),
                            modifier = Modifier.size(16.dp),
                            tint = MaterialTheme.colorScheme.primary,
                        )
                        Spacer(Modifier.width(4.dp))
                    }
                    Text(
                        text = stringResource(labelFor(s)),
                        color = if (isActive) MaterialTheme.colorScheme.primary
                            else MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

/** The picker's short label for a [WatchStatus] (a string resource). Lives
 *  next to the picker rather than on the enum, whose labels are the
 *  watchlist's longer ones. */
@StringRes
private fun labelFor(s: WatchStatus): Int = when (s) {
    WatchStatus.PLAN_TO_WATCH -> R.string.item_watch_status_plan
    WatchStatus.WATCHING -> R.string.item_watch_status_watching
    WatchStatus.ON_HOLD -> R.string.item_watch_status_hold
    WatchStatus.COMPLETED -> R.string.item_watch_status_done
    WatchStatus.DROPPED -> R.string.item_watch_status_dropped
}
