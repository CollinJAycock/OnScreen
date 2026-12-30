package tv.onscreen.mobile.ui.hub

import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.clickable
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyRow
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Bookmarks
import androidx.compose.material.icons.filled.Checklist
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.Download
import androidx.compose.material.icons.filled.MoreVert
import androidx.compose.material.icons.filled.QueueMusic
import androidx.compose.material.icons.filled.Favorite
import androidx.compose.material.icons.filled.History
import androidx.compose.material.icons.filled.Search
import androidx.compose.material.icons.filled.Settings
import androidx.compose.material3.CenterAlignedTopAppBar
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LifecycleEventEffect
import coil.compose.AsyncImage
import kotlinx.coroutines.launch
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.artworkUrl
import tv.onscreen.mobile.data.model.HubItem
import tv.onscreen.mobile.data.model.HubRowPref
import tv.onscreen.mobile.data.model.Library
import tv.onscreen.mobile.i18n.asString
import tv.onscreen.mobile.ui.components.ErrorState
import tv.onscreen.mobile.ui.components.LoadingState
import tv.onscreen.mobile.ui.components.wireTypeName
import tv.onscreen.mobile.ui.input.onSecondaryClick
import tv.onscreen.mobile.ui.watch.canDismissContinueWatching
import tv.onscreen.mobile.ui.watch.nextUpSubtitle
import tv.onscreen.mobile.ui.watch.progressFraction

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun HubScreen(
    onOpenItem: (String) -> Unit,
    onOpenLibrary: (String) -> Unit,
    onOpenSearch: () -> Unit,
    onOpenFavorites: () -> Unit,
    onOpenWatchlist: () -> Unit,
    onOpenHistory: () -> Unit,
    onOpenCollections: () -> Unit,
    onOpenDownloads: () -> Unit,
    onOpenPlaylists: () -> Unit,
    onOpenSettings: () -> Unit,
    vm: HubViewModel = hiltViewModel(),
) {
    val ui by vm.state.collectAsStateWithLifecycle()
    val snackbar = remember { SnackbarHostState() }

    // Coming back to home (from a detail page or the player): quietly
    // re-pull so Continue Watching / Next Up reflect what was just watched
    // or marked. The first ON_RESUME is a no-op — init's load is running.
    LifecycleEventEffect(Lifecycle.Event.ON_RESUME) { vm.refreshQuietly() }

    // Show from a composition-scoped coroutine, not inside the effect:
    // consuming the message changes this effect's key, which cancels it —
    // and a showSnackbar running in it — on the very next frame.
    val snackScope = rememberCoroutineScope()
    val context = LocalContext.current
    LaunchedEffect(ui.message) {
        val msg = ui.message?.asString(context) ?: return@LaunchedEffect
        vm.consumeMessage()
        snackScope.launch { snackbar.showSnackbar(msg) }
    }

    Scaffold(
        snackbarHost = { SnackbarHost(snackbar) },
        topBar = {
            // Search + Settings stay inline; everything else folds into
            // a 3-dot overflow. Eight icons in the action row left no
            // horizontal space for the centered title on a phone — the
            // "OnScreen" text ended up smashed behind the leading icons.
            var menuOpen by remember { mutableStateOf(false) }
            CenterAlignedTopAppBar(
                title = { Text("OnScreen") },
                actions = {
                    IconButton(onClick = onOpenSearch) {
                        Icon(Icons.Default.Search, contentDescription = stringResource(R.string.search))
                    }
                    IconButton(onClick = { menuOpen = true }) {
                        Icon(Icons.Default.MoreVert, contentDescription = stringResource(R.string.hub_more))
                    }
                    DropdownMenu(
                        expanded = menuOpen,
                        onDismissRequest = { menuOpen = false },
                    ) {
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.nav_favorites)) },
                            leadingIcon = { Icon(Icons.Default.Favorite, contentDescription = null) },
                            onClick = { menuOpen = false; onOpenFavorites() },
                        )
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.nav_watchlist)) },
                            leadingIcon = { Icon(Icons.Default.Checklist, contentDescription = null) },
                            onClick = { menuOpen = false; onOpenWatchlist() },
                        )
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.nav_history)) },
                            leadingIcon = { Icon(Icons.Default.History, contentDescription = null) },
                            onClick = { menuOpen = false; onOpenHistory() },
                        )
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.nav_collections)) },
                            leadingIcon = { Icon(Icons.Default.Bookmarks, contentDescription = null) },
                            onClick = { menuOpen = false; onOpenCollections() },
                        )
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.nav_playlists)) },
                            leadingIcon = { Icon(Icons.Default.QueueMusic, contentDescription = null) },
                            onClick = { menuOpen = false; onOpenPlaylists() },
                        )
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.nav_downloads)) },
                            leadingIcon = { Icon(Icons.Default.Download, contentDescription = null) },
                            onClick = { menuOpen = false; onOpenDownloads() },
                        )
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.settings)) },
                            leadingIcon = { Icon(Icons.Default.Settings, contentDescription = null) },
                            onClick = { menuOpen = false; onOpenSettings() },
                        )
                    }
                },
            )
        },
    ) { padding ->
        // Pull-to-refresh wraps the body so the gesture is available
        // on both the empty/error state and the populated grid. Loads
        // through the same vm.load() call init runs at startup so
        // refresh-vs-first-load take identical code paths.
        PullToRefreshBox(
            isRefreshing = ui.loading,
            onRefresh = vm::load,
            modifier = Modifier
                .fillMaxSize()
                .padding(padding),
        ) {
            when {
                // Initial load — show the spinner above the empty
                // grid. Pull-to-refresh's own indicator handles the
                // refresh case (ui.loading=true with hub already set).
                ui.loading && ui.hub == null -> LoadingState()
                ui.error != null && ui.hub == null ->
                    ErrorState(ui.error, onRetry = { vm.load() })
                else -> HubBody(
                    ui = ui,
                    serverUrl = ui.serverUrl,
                    onOpenItem = onOpenItem,
                    onOpenLibrary = onOpenLibrary,
                    onDismissContinue = vm::dismissContinueWatching,
                )
            }
        }
    }
}

@Composable
private fun HubBody(
    ui: HubUi,
    serverUrl: String,
    onOpenItem: (String) -> Unit,
    onOpenLibrary: (String) -> Unit,
    onDismissContinue: (HubItem) -> Unit,
) {
    val hub = ui.hub ?: return
    // Resolve the three Continue Watching buckets. Newer servers
    // return them pre-split; older servers return only the combined
    // continue_watching feed, which we filter client-side. The
    // null-vs-empty distinction matters: the new fields are nullable
    // on the model so we can detect "older server" and fall back.
    val tv = hub.continue_watching_tv ?: hub.continue_watching.filter { it.type == "episode" }
    val movies = hub.continue_watching_movies ?: hub.continue_watching.filter { it.type == "movie" }
    val other = hub.continue_watching_other
        ?: hub.continue_watching.filter { it.type != "episode" && it.type != "movie" }

    // Candidate rows in DEFAULT order, each keyed so the user's saved hub layout
    // (configured on the web home, shared per-account via prefs) can reorder + hide
    // them. The web-shared keys are continue_*, next_up, plan_to_watch,
    // collection:<uuid> (a collection an admin promoted to the home screen),
    // trending, library:<uuid> and libraries; recently_added (global) is
    // phone-only and the web never emits its key, so it falls through to its
    // default position. next_up / plan_to_watch / the promoted collections sit
    // where the web's default layout has them (after the TV row, after the last
    // continue row, and after plan_to_watch); empty rows are hidden.
    val sections = buildList {
        if (tv.isNotEmpty()) add(HubSection("continue_tv") { ContinueRow(stringResource(R.string.hub_continue_tv), tv, serverUrl, onOpenItem, onDismissContinue) })
        if (hub.next_up.isNotEmpty()) add(HubSection("next_up") { NextUpRow(hub.next_up, serverUrl, onOpenItem) })
        if (movies.isNotEmpty()) add(HubSection("continue_movies") { ContinueRow(stringResource(R.string.hub_continue_movies), movies, serverUrl, onOpenItem, onDismissContinue) })
        if (other.isNotEmpty()) add(HubSection("continue_other") { ContinueRow(stringResource(R.string.hub_continue), other, serverUrl, onOpenItem, onDismissContinue) })
        if (hub.plan_to_watch.isNotEmpty()) add(HubSection("plan_to_watch") { PosterRow(stringResource(R.string.hub_plan_to_watch), hub.plan_to_watch, serverUrl, onOpenItem) })
        hub.collection_rows.forEach { row ->
            if (row.items.isNotEmpty()) {
                add(HubSection("collection:${row.collection_id}") { PosterRow(row.name, row.items, serverUrl, onOpenItem) })
            }
        }
        if (hub.recently_added.isNotEmpty()) add(HubSection("recently_added") { PosterRow(stringResource(R.string.hub_recently_added), hub.recently_added, serverUrl, onOpenItem) })
        if (hub.trending.isNotEmpty()) add(HubSection("trending") { PosterRow(stringResource(R.string.hub_trending), hub.trending, serverUrl, onOpenItem) })
        hub.recently_added_by_library.forEach { row ->
            if (row.items.isNotEmpty()) {
                add(HubSection("library:${row.library_id}") { PosterRow(row.library_name, row.items, serverUrl, onOpenItem) })
            }
        }
        if (ui.libraries.isNotEmpty()) add(HubSection("libraries") { LibrariesRow(ui.libraries, onOpenLibrary) })
    }
    val ordered = orderByLayout(sections, ui.hubLayout)

    LazyColumn(
        contentPadding = PaddingValues(vertical = 12.dp),
        verticalArrangement = Arrangement.spacedBy(20.dp),
    ) {
        items(ordered, key = { it.key }) { section -> section.content() }
    }
}

/** One home row: its [key] (for hub-layout matching) and the composable that
 *  renders it. */
private class HubSection(val key: String, val content: @Composable () -> Unit)

/** Apply the saved layout: enabled sections first, in the saved order, skipping
 *  keys with no matching row (e.g. a removed library); then any section not in the
 *  saved layout, in default order. Mirrors the web home's ordering exactly. */
private fun orderByLayout(sections: List<HubSection>, layout: List<HubRowPref>): List<HubSection> {
    if (layout.isEmpty()) return sections
    val byKey = sections.associateBy { it.key }
    val used = mutableSetOf<String>()
    val out = mutableListOf<HubSection>()
    for (pref in layout) {
        val s = byKey[pref.key] ?: continue
        used.add(pref.key)
        if (pref.enabled) out.add(s)
    }
    for (s in sections) if (s.key !in used) out.add(s)
    return out
}

@Composable
private fun RowTitle(title: String) {
    Text(
        title,
        style = MaterialTheme.typography.titleMedium,
        modifier = Modifier.padding(horizontal = 16.dp, vertical = 8.dp),
    )
}

@Composable
private fun PosterRow(
    title: String,
    items: List<HubItem>,
    serverUrl: String,
    onOpenItem: (String) -> Unit,
) {
    Column {
        RowTitle(title)
        LazyRow(
            state = rememberRowStateFollowingHead(items),
            contentPadding = PaddingValues(horizontal = 16.dp),
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            items(items, key = { it.id }) { item ->
                // Episode tiles in the recently-added strips carry their
                // show's name: show on top, episode below (as on the web).
                PosterCard(
                    item = item,
                    serverUrl = serverUrl,
                    onClick = { onOpenItem(item.id) },
                    title = item.show_title ?: item.title,
                    subtitle = if (item.show_title != null) item.title else null,
                )
            }
        }
    }
}

/** A Continue Watching row: resume bar on each poster, and a remove
 *  action behind long-press or the poster's ⋮ button. Removal is
 *  optimistic in the ViewModel (restored + snackbar on failure). */
@Composable
private fun ContinueRow(
    title: String,
    items: List<HubItem>,
    serverUrl: String,
    onOpenItem: (String) -> Unit,
    onDismiss: (HubItem) -> Unit,
) {
    Column {
        RowTitle(title)
        LazyRow(
            state = rememberRowStateFollowingHead(items),
            contentPadding = PaddingValues(horizontal = 16.dp),
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            items(items, key = { it.id }) { item ->
                PosterCard(
                    item = item,
                    serverUrl = serverUrl,
                    onClick = { onOpenItem(item.id) },
                    progress = progressFraction(item.view_offset_ms, item.duration_ms),
                    onRemove = if (canDismissContinueWatching(item.type)) {
                        { onDismiss(item) }
                    } else {
                        null
                    },
                )
            }
        }
    }
}

/** Next Up: one episode tile per show in flight — show title on top,
 *  "S2 · E5 — Episode title" below. The tile IS the episode, so a tap
 *  opens its detail page (Play resumes / starts it from there), the same
 *  as a Continue Watching tile. */
@Composable
private fun NextUpRow(
    items: List<HubItem>,
    serverUrl: String,
    onOpenItem: (String) -> Unit,
) {
    Column {
        RowTitle(stringResource(R.string.hub_next_up))
        LazyRow(
            state = rememberRowStateFollowingHead(items),
            contentPadding = PaddingValues(horizontal = 16.dp),
            horizontalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            items(items, key = { it.id }) { item ->
                PosterCard(
                    item = item,
                    serverUrl = serverUrl,
                    onClick = { onOpenItem(item.id) },
                    title = item.show_title ?: item.title,
                    subtitle = nextUpSubtitle(item),
                )
            }
        }
    }
}

@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun PosterCard(
    item: HubItem,
    serverUrl: String,
    onClick: () -> Unit,
    title: String = item.title,
    subtitle: String? = null,
    /** 0..1 resume bar along the poster's bottom edge; 0 = none. */
    progress: Float = 0f,
    /** Non-null → the card offers "Remove from Continue Watching". */
    onRemove: (() -> Unit)? = null,
) {
    val art = item.poster_path ?: item.thumb_path
    var menuOpen by remember { mutableStateOf(false) }
    Column(
        modifier = Modifier
            .width(140.dp)
            .onSecondaryClick(if (onRemove != null) { { menuOpen = true } } else null)
            .combinedClickable(
                onClick = onClick,
                onLongClickLabel = if (onRemove != null) stringResource(R.string.more_options) else null,
                onLongClick = if (onRemove != null) {
                    { menuOpen = true }
                } else {
                    null
                },
            ),
    ) {
        Box {
            Surface(
                shape = RoundedCornerShape(8.dp),
                color = MaterialTheme.colorScheme.surfaceVariant,
                modifier = Modifier
                    .fillMaxWidth()
                    .aspectRatio(2f / 3f),
            ) {
                Box {
                    if (art != null && serverUrl.isNotEmpty()) {
                        AsyncImage(
                            model = artworkUrl(serverUrl, art, width = 400, version = item.updated_at),
                            contentDescription = title,
                            contentScale = ContentScale.Crop,
                            modifier = Modifier.fillMaxSize(),
                        )
                    }
                    if (progress > 0f) {
                        LinearProgressIndicator(
                            progress = { progress },
                            modifier = Modifier
                                .align(Alignment.BottomCenter)
                                .fillMaxWidth()
                                .height(4.dp),
                        )
                    }
                }
            }
            if (onRemove != null) {
                // ⋮ on the poster corner: the discoverable, accessible twin
                // of long-press. The menu anchors here for both.
                Box(modifier = Modifier.align(Alignment.TopEnd)) {
                    IconButton(onClick = { menuOpen = true }) {
                        Surface(
                            shape = CircleShape,
                            color = Color.Black.copy(alpha = 0.55f),
                            contentColor = Color.White,
                        ) {
                            Icon(
                                Icons.Default.MoreVert,
                                contentDescription = stringResource(R.string.hub_more_options_for, title),
                                modifier = Modifier
                                    .padding(4.dp)
                                    .size(18.dp),
                            )
                        }
                    }
                    DropdownMenu(
                        expanded = menuOpen,
                        onDismissRequest = { menuOpen = false },
                    ) {
                        DropdownMenuItem(
                            text = { Text(stringResource(R.string.hub_remove_continue)) },
                            leadingIcon = { Icon(Icons.Default.Close, contentDescription = null) },
                            onClick = {
                                menuOpen = false
                                onRemove()
                            },
                        )
                    }
                }
            }
        }
        Spacer(Modifier.height(6.dp))
        Text(
            title,
            style = MaterialTheme.typography.bodyMedium,
            maxLines = if (subtitle != null) 1 else 2,
            overflow = TextOverflow.Ellipsis,
        )
        if (subtitle != null) {
            Text(
                subtitle,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                maxLines = 2,
                overflow = TextOverflow.Ellipsis,
            )
        }
    }
}

@Composable
private fun LibrariesRow(libraries: List<Library>, onOpenLibrary: (String) -> Unit) {
    Column {
        Text(
            stringResource(R.string.hub_libraries),
            style = MaterialTheme.typography.titleMedium,
            modifier = Modifier.padding(horizontal = 16.dp, vertical = 8.dp),
        )
        Column(modifier = Modifier.padding(horizontal = 16.dp)) {
            libraries.forEach { lib ->
                Row(
                    verticalAlignment = Alignment.CenterVertically,
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onOpenLibrary(lib.id) }
                        .padding(vertical = 12.dp),
                ) {
                    Text(lib.name, style = MaterialTheme.typography.bodyLarge)
                    Spacer(Modifier.width(8.dp))
                    Text(
                        wireTypeName(lib.type),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}
