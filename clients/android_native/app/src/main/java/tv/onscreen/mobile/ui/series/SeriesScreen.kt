package tv.onscreen.mobile.ui.series

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.lazy.grid.GridCells
import androidx.compose.foundation.lazy.grid.GridItemSpan
import androidx.compose.foundation.lazy.grid.LazyVerticalGrid
import androidx.compose.foundation.lazy.grid.items
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.MenuBook
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Text
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.runtime.getValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.res.pluralStringResource
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.dp
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.model.ChildItem
import tv.onscreen.mobile.data.model.ItemDetail
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.data.repository.ItemRepository
import tv.onscreen.mobile.ui.adaptive.posterMinWidth
import tv.onscreen.mobile.ui.author.BookCard
import tv.onscreen.mobile.ui.components.EmptyState
import tv.onscreen.mobile.ui.components.ErrorState
import tv.onscreen.mobile.ui.components.LoadingState
import javax.inject.Inject

/** Series detail screen. Lists the audiobooks in the series in
 *  release order — series ascending by year mirrors reading order
 *  most of the time. The scanner doesn't yet emit a series_index
 *  field, so year is the best signal we have for ordering. */
@HiltViewModel
class SeriesViewModel @Inject constructor(
    private val repo: ItemRepository,
    private val serverPrefs: ServerPrefs,
) : ViewModel() {

    private val _state = MutableStateFlow(SeriesUi())
    val state: StateFlow<SeriesUi> = _state.asStateFlow()

    fun load(seriesId: String) {
        viewModelScope.launch {
            _state.value = SeriesUi(loading = true)
            try {
                val detail = repo.getItem(seriesId)
                val children = repo.getChildren(seriesId)
                val books = children
                    .filter { it.type == "audiobook" }
                    .sortedWith(
                        compareBy<ChildItem> { it.year ?: Int.MAX_VALUE }
                            .thenBy { it.title.lowercase() },
                    )
                _state.value = SeriesUi(
                    loading = false,
                    detail = detail,
                    books = books,
                    serverUrl = serverPrefs.getServerUrl()?.trimEnd('/').orEmpty(),
                )
            } catch (e: Exception) {
                _state.value = SeriesUi(loading = false, error = e.message)
            }
        }
    }
}

data class SeriesUi(
    val loading: Boolean = false,
    val detail: ItemDetail? = null,
    val books: List<ChildItem> = emptyList(),
    val serverUrl: String = "",
    val error: String? = null,
)

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun SeriesScreen(
    seriesId: String,
    onOpenBook: (String) -> Unit,
    onBack: () -> Unit,
    vm: SeriesViewModel = hiltViewModel(),
) {
    LaunchedEffect(seriesId) { vm.load(seriesId) }
    val ui by vm.state.collectAsStateWithLifecycle()

    Scaffold(
        topBar = {
            TopAppBar(
                title = { Text(ui.detail?.title ?: stringResource(R.string.series_title)) },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(Icons.AutoMirrored.Filled.ArrowBack, contentDescription = stringResource(R.string.back))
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
                ui.error != null -> ErrorState(message = ui.error, onRetry = { vm.load(seriesId) })
                ui.detail == null -> EmptyState(stringResource(R.string.series_unavailable))
                ui.books.isEmpty() -> EmptyState(
                    stringResource(R.string.series_empty),
                    icon = Icons.Default.MenuBook,
                )
                else -> {
                    val detail = ui.detail!!
                    LazyVerticalGrid(
                        columns = GridCells.Adaptive(posterMinWidth()),
                        contentPadding = PaddingValues(16.dp),
                    ) {
                        item(span = { GridItemSpan(maxLineSpan) }) {
                            Column {
                                Text(
                                    detail.title,
                                    style = MaterialTheme.typography.headlineMedium,
                                )
                                Spacer(Modifier.height(4.dp))
                                Text(
                                    pluralStringResource(R.plurals.series_book_count, ui.books.size, ui.books.size),
                                    style = MaterialTheme.typography.bodyMedium,
                                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                                )
                                if (!detail.summary.isNullOrEmpty()) {
                                    Spacer(Modifier.height(12.dp))
                                    Text(
                                        detail.summary,
                                        style = MaterialTheme.typography.bodyMedium,
                                    )
                                }
                                Spacer(Modifier.height(20.dp))
                            }
                        }

                        items(ui.books, key = { it.id }) { b ->
                            BookCard(
                                title = b.title,
                                posterPath = b.poster_path,
                                posterVersion = b.updated_at,
                                year = b.year,
                                serverUrl = ui.serverUrl,
                                onClick = { onOpenBook(b.id) },
                            )
                        }
                    }
                }
            }
        }
    }
}
