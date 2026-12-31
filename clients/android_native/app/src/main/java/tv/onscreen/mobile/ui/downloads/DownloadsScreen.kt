package tv.onscreen.mobile.ui.downloads

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.CloudOff
import androidx.compose.material.icons.filled.Delete
import androidx.compose.material.icons.filled.Download
import androidx.compose.material.icons.filled.Home
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.SharingStarted
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.flow.stateIn
import kotlinx.coroutines.launch
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.downloads.DownloadEntry
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.network.ConnectivityObserver
import tv.onscreen.mobile.i18n.UiText
import tv.onscreen.mobile.i18n.asString
import tv.onscreen.mobile.ui.adaptive.readablePadding
import tv.onscreen.mobile.ui.components.EmptyState
import javax.inject.Inject
import tv.onscreen.mobile.data.downloads.DownloadStatus
import tv.onscreen.mobile.data.home.ServerSwitch
import tv.onscreen.mobile.data.home.Slot
import tv.onscreen.mobile.data.prefs.ServerPrefs

@HiltViewModel
class DownloadsViewModel @Inject constructor(
    private val downloads: OnScreenDownloadManager,
    connectivity: ConnectivityObserver,
    prefs: ServerPrefs,
    servers: ServerSwitch,
) : ViewModel() {

    /** The box at home is in use. The downloads are the main server's, so
     *  their title pages, which show the one in use, aren't theirs. */
    val onBox: StateFlow<Boolean> =
        prefs.slot.map { it == Slot.BOX }.stateIn(viewModelScope, SharingStarted.Eagerly, false)

    val entries: StateFlow<List<DownloadEntry>> =
        downloads.store.state
            .map { it.entries.sortedByDescending { e -> e.updated_at } }
            .stateIn(viewModelScope, SharingStarted.Eagerly, emptyList())

    /** There is a server: the main one over the internet, or the box at home
     *  while that is in use, which needs none. */
    val isOnline: StateFlow<Boolean> =
        combine(connectivity.isOnline, onBox, servers.boxAnswers) { internet, box, answers -> internet || (box && answers) }
            .stateIn(viewModelScope, SharingStarted.Eagerly, connectivity.isOnline.value)

    init {
        viewModelScope.launch { downloads.store.load() }
    }

    fun delete(fileId: String) {
        viewModelScope.launch { downloads.delete(fileId) }
    }

    /** Try a failed download again, as the title page does. */
    fun retry(entry: DownloadEntry) {
        if (entry.status != DownloadStatus.FAILED) return
        viewModelScope.launch {
            downloads.enqueue(
                fileId = entry.file_id,
                itemId = entry.item_id,
                itemTitle = entry.item_title,
                itemType = entry.item_type,
                container = entry.container,
                posterPath = entry.poster_path,
                quality = entry.quality,
                qualityLabel = entry.quality_label,
            )
        }
    }
}

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun DownloadsScreen(
    onOpenItem: (String) -> Unit,
    onPlay: (String) -> Unit,
    // True only when Downloads is the offline cold-start root of the back
    // stack. Gates the "Go online" action (see the actions block below).
    isOfflineRoot: Boolean,
    onGoOnline: () -> Unit,
    onBack: () -> Unit,
    vm: DownloadsViewModel = hiltViewModel(),
) {
    val entries by vm.entries.collectAsStateWithLifecycle()
    val online by vm.isOnline.collectAsStateWithLifecycle()
    val onBox by vm.onBox.collectAsStateWithLifecycle()
    LaunchedEffect(Unit) { /* triggers recomposition on first frame */ }

    // Delete is destructive (it removes the on-disk file), so gate it
    // behind a confirmation. Holds the entry the user tapped Delete on;
    // null = no dialog showing.
    var pendingDelete by remember { mutableStateOf<DownloadEntry?>(null) }

    Scaffold(
        topBar = {
            TopAppBar(
                title = { Text(stringResource(R.string.nav_downloads)) },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = stringResource(R.string.back))
                    }
                },
                actions = {
                    // "Go online" surfaces only when network has come
                    // back AND the user landed here as the offline-mode
                    // start destination. WHY the isOfflineRoot gate: when
                    // Downloads is opened over Hub (online, via overflow)
                    // the button's onGoOnline would push a DUPLICATE Hub —
                    // and Back already returns to Hub there — so it must
                    // only show when Downloads is the back-stack root. Tap
                    // routes to Hub so an offline-start user picks up the
                    // live library.
                    if (online && isOfflineRoot) {
                        IconButton(onClick = onGoOnline) {
                            Icon(Icons.Default.Home, contentDescription = stringResource(R.string.downloads_go_to_library))
                        }
                    }
                },
            )
        },
    ) { padding ->
        Column(
            modifier = Modifier
                .fillMaxSize()
                .padding(padding),
        ) {
            if (!online) OfflineBanner()
            Box(modifier = Modifier.fillMaxSize()) {
                if (entries.isEmpty()) {
                    EmptyState(
                        message = if (online) {
                            stringResource(R.string.downloads_empty)
                        } else {
                            stringResource(R.string.downloads_empty_offline)
                        },
                        icon = Icons.Default.Download,
                    )
                } else {
                    // Total on-disk storage for completed downloads —
                    // in-progress entries haven't fully written yet so
                    // they don't count toward "used".
                    val totalBytes = entries
                        .filter { it.status == "completed" }
                        .sumOf { it.size_bytes }
                    LazyColumn(contentPadding = readablePadding(16.dp)) {
                        item(key = "storage-summary") {
                            Text(
                                storageSummary(entries.size, totalBytes).asString(),
                                style = MaterialTheme.typography.bodyMedium,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.padding(bottom = 8.dp),
                            )
                        }
                        items(entries, key = { it.file_id }) { e ->
                            DownloadRow(
                                entry = e,
                                online = online,
                                // Completed entries: jump straight to
                                // the player. PlayerViewModel resolves
                                // a synthetic ItemDetail from the
                                // manifest when getItem fails offline.
                                // Non-completed entries open ItemDetail
                                // (only useful when online — needs the
                                // network to retry the download). While the
                                // box at home is in use there is no page for
                                // them, so a failed one is retried at once.
                                onOpen = {
                                    if (e.status == "completed") onPlay(e.item_id)
                                    else if (online && onBox) vm.retry(e)
                                    else if (online) onOpenItem(e.item_id)
                                },
                                onDelete = { pendingDelete = e },
                            )
                        }
                    }
                }
            }
        }
    }

    pendingDelete?.let { entry ->
        AlertDialog(
            onDismissRequest = { pendingDelete = null },
            title = { Text(stringResource(R.string.downloads_remove_title)) },
            text = {
                Text(stringResource(R.string.downloads_remove_body, entry.item_title))
            },
            confirmButton = {
                TextButton(onClick = {
                    vm.delete(entry.file_id)
                    pendingDelete = null
                }) { Text(stringResource(R.string.remove)) }
            },
            dismissButton = {
                TextButton(onClick = { pendingDelete = null }) { Text(stringResource(R.string.cancel)) }
            },
        )
    }
}

@Composable
private fun OfflineBanner() {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .background(MaterialTheme.colorScheme.surfaceVariant)
            .padding(horizontal = 16.dp, vertical = 12.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Icon(
            Icons.Default.CloudOff,
            contentDescription = null,
            tint = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Spacer(Modifier.padding(4.dp))
        Text(
            stringResource(R.string.downloads_offline_banner),
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

@Composable
private fun DownloadRow(
    entry: DownloadEntry,
    online: Boolean,
    onOpen: () -> Unit,
    onDelete: () -> Unit,
) {
    val playable = entry.status == "completed" || online
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .then(if (playable) Modifier.clickable(onClick = onOpen) else Modifier)
            .padding(vertical = 12.dp),
    ) {
        Column(modifier = Modifier.padding(end = 8.dp)) {
            Text(
                entry.item_title,
                style = MaterialTheme.typography.bodyLarge,
                color = if (playable) MaterialTheme.colorScheme.onSurface
                    else MaterialTheme.colorScheme.onSurfaceVariant,
            )
            val status = downloadStatus(entry).asString()
            // A converted copy says which size it is.
            val subtitle = entry.quality_label?.let { "$it · $status" } ?: status
            Text(
                subtitle,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            if (entry.status != "completed") {
                Spacer(Modifier.padding(2.dp))
                LinearProgressIndicator(
                    progress = { progressRatio(entry) },
                    modifier = Modifier.fillMaxWidth(),
                )
            }
        }
        Spacer(Modifier.padding(4.dp))
        IconButton(onClick = onDelete) {
            Icon(Icons.Default.Delete, contentDescription = stringResource(R.string.downloads_delete))
        }
    }
}

/** "3 items · 1.5GB used" above the list. */
internal fun storageSummary(items: Int, totalBytes: Long): UiText =
    UiText.plural(R.plurals.downloads_storage_summary, items, items, humanBytes(totalBytes))

/** A row's status line. A failure shows the reason the worker recorded. */
internal fun downloadStatus(entry: DownloadEntry): UiText = when (entry.status) {
    "completed" -> UiText.res(R.string.downloads_status_completed, humanBytes(entry.size_bytes))
    "downloading" -> UiText.res(
        R.string.downloads_status_downloading,
        (progressRatio(entry) * 100).toInt(),
        humanBytes(entry.downloaded_bytes),
        humanBytes(entry.size_bytes),
    )
    "failed" -> entry.error?.let(UiText::raw) ?: UiText.res(R.string.downloads_status_failed)
    "queued" -> UiText.res(R.string.downloads_status_queued)
    // The server is still making the smaller copy (v2.6).
    "converting" -> UiText.res(R.string.downloads_status_converting, (progressRatio(entry) * 100).toInt())
    else -> UiText.raw(entry.status)
}

private fun progressRatio(e: DownloadEntry): Float = when {
    // While the server converts, the bar shows its encode.
    e.status == "converting" -> e.convert_progress.toFloat().coerceIn(0f, 1f)
    e.size_bytes <= 0 -> 0f
    else -> (e.downloaded_bytes.toFloat() / e.size_bytes.toFloat()).coerceIn(0f, 1f)
}

internal fun humanBytes(n: Long): String {
    if (n < 1024) return "${n}B"
    val units = arrayOf("KB", "MB", "GB", "TB")
    var v = n.toDouble() / 1024.0
    var i = 0
    while (v >= 1024 && i < units.size - 1) { v /= 1024; i++ }
    return "%.1f%s".format(v, units[i])
}
