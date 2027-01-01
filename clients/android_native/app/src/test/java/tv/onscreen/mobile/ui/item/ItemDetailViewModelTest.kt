package tv.onscreen.mobile.ui.item

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.coVerifyOrder
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.advanceUntilIdle
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import okhttp3.MediaType.Companion.toMediaTypeOrNull
import okhttp3.ResponseBody.Companion.toResponseBody
import org.junit.After
import org.junit.Before
import org.junit.Test
import tv.onscreen.mobile.data.downloads.DownloadEntry
import tv.onscreen.mobile.data.downloads.DownloadManifest
import tv.onscreen.mobile.data.downloads.DownloadStore
import tv.onscreen.mobile.data.downloads.OnScreenDownloadManager
import tv.onscreen.mobile.data.home.ItemServers
import tv.onscreen.mobile.data.home.Slot
import tv.onscreen.mobile.data.model.ChildItem
import tv.onscreen.mobile.data.model.ItemDetail
import tv.onscreen.mobile.data.prefs.ServerPrefs
import tv.onscreen.mobile.data.repository.FavoritesRepository
import tv.onscreen.mobile.data.repository.ItemRepository

/**
 * The detail page's load / refresh. The case that matters: coming back from
 * the player re-runs load() for the same item, and the page must keep its
 * children and album start meanwhile — resetting them drew a greyed-out Play
 * and "No playable files" until the children came back.
 */
@OptIn(ExperimentalCoroutinesApi::class)
class ItemDetailViewModelTest {

    private val dispatcher = StandardTestDispatcher()

    @Before fun setUp() { Dispatchers.setMain(dispatcher) }
    @After fun tearDown() { Dispatchers.resetMain() }

    private val repo = mockk<ItemRepository>().also {
        coEvery { it.getWatchStatus(any()) } returns null
    }
    private val store = mockk<DownloadStore>(relaxed = true).also {
        coEvery { it.load() } returns Unit
        // A real StateFlow: a relaxed one hands back an Object that fails
        // the DownloadManifest cast.
        every { it.state } returns MutableStateFlow(DownloadManifest(entries = emptyList()))
    }
    private val downloads = mockk<OnScreenDownloadManager>().also { every { it.store } returns store }
    private val prefs = mockk<ServerPrefs>(relaxed = true).also {
        coEvery { it.getServerUrl() } returns "http://srv/"
    }

    private val itemServers = mockk<ItemServers>(relaxed = true)

    private fun vm() = ItemDetailViewModel(repo, downloads, mockk<FavoritesRepository>(relaxed = true), prefs, itemServers)

    private fun detail(id: String, type: String, offset: Long = 0) =
        ItemDetail(id = id, library_id = "lib", title = "T-$id", type = type, view_offset_ms = offset)

    private fun track(id: String, index: Int) = ChildItem(id = id, title = "T-$id", type = "track", index = index)

    private fun chapter(id: String, index: Int) =
        ChildItem(id = id, title = "Ch-$id", type = "audiobook_chapter", index = index)

    // ── Download on the page of the box at home ─────────────────────────

    /** The page of the box shows [box]; the main server, whose id for it is
     *  "main", answers with [main]. */
    private fun boxVm(
        box: ItemDetail = movieWith(file("box-file")).copy(main_item_id = "main"),
        inUse: Slot = Slot.BOX,
        main: () -> ItemDetail,
    ): ItemDetailViewModel {
        every { prefs.slot } returns MutableStateFlow(inUse)
        coEvery { repo.getItem("main") } answers { main() }
        return loadedVm(box)
    }

    private fun mainMovie(vararg files: tv.onscreen.mobile.data.model.ItemFile) =
        movieWith(*files).copy(id = "main", title = "On the main server", poster_path = "main.jpg")

    private fun entry(status: String, fileId: String = "main-file") = DownloadEntry(
        file_id = fileId, item_id = "main", item_title = "x", item_type = "movie", container = "mkv",
        size_bytes = 1, downloaded_bytes = 1, status = status,
    )

    @Test
    fun `the box's page offers what the main server offers, by its ids`() = runTest(dispatcher) {
        val vm = boxVm { mainMovie(file("main-file")) }
        advanceUntilIdle()
        val download = vm.download.value!!
        assertThat(download.itemId to download.fileId).isEqualTo("main" to "main-file")
        assertThat(download.state).isEqualTo(DownloadButtonState.NotDownloaded)
        coVerifyOrder { itemServers.sameOnBox(mainId = "main", boxId = "m"); repo.getItem("main") }

        coEvery { repo.downloadOptions("main", "main-file") } returns
            tv.onscreen.mobile.data.model.DownloadOptions(file_id = "main-file", qualities = emptyList())
        vm.requestDownload(download.itemId, download.version!!)
        advanceUntilIdle()
        coVerify { downloads.enqueue("main-file", "main", "On the main server", "movie", "mkv", "main.jpg", null, null) }
    }

    @Test
    fun `the page doesn't wait for the main server, and without it there is no button`() = runTest(dispatcher) {
        val answer = CompletableDeferred<ItemDetail>()
        val vm = boxVm { error("asked below") }
        coEvery { repo.getItem("main") } coAnswers { answer.await() }
        advanceUntilIdle()
        assertThat(vm.state.value.detail?.id).isEqualTo("m")
        assertThat(vm.state.value.loading).isFalse()
        assertThat(vm.download.value).isNull()
        answer.completeExceptionally(java.io.IOException("no internet"))
        advanceUntilIdle()
        assertThat(vm.download.value).isNull()
        assertThat(vm.state.value.error).isNull()
        // Back from the player: it is asked again.
        coEvery { repo.getItem("main") } returns mainMovie(file("main-file"))
        vm.load("m")
        advanceUntilIdle()
        assertThat(vm.download.value?.fileId).isEqualTo("main-file")
    }

    @Test
    fun `no button for a title that the main server doesn't know, on an older box, or for a show`() = runTest(dispatcher) {
        val gone = boxVm { throw http(404, """{"error":{"code":"NOT_FOUND","message":"x"}}""") }
        advanceUntilIdle()
        assertThat(gone.download.value).isNull()

        val older = boxVm(movieWith(file("box-file"))) { error("nobody asks") }
        advanceUntilIdle()
        assertThat(older.download.value).isNull()

        val show = boxVm(detail("m", "show").copy(main_item_id = "show")) { error("nobody asks") }
        advanceUntilIdle()
        assertThat(show.download.value).isNull()
        coVerify(exactly = 0) { repo.getItem("show") }
    }

    @Test
    fun `what is on the phone already is recognised, with the main server and without`() = runTest(dispatcher) {
        every { store.state } returns MutableStateFlow(DownloadManifest(entries = listOf(entry("completed", "second"))))
        val with = boxVm { mainMovie(file("first"), file("second")) }
        advanceUntilIdle()
        assertThat(with.download.value?.state).isEqualTo(DownloadButtonState.Completed)
        assertThat(with.download.value?.fileId).isEqualTo("second")

        val without = boxVm { throw java.io.IOException("no internet") }
        advanceUntilIdle()
        assertThat(without.download.value).isEqualTo(DownloadUi("main", "second", DownloadButtonState.Completed))
        without.deleteDownload("second")

        // One that failed can't be tried again without it.
        every { store.state } returns MutableStateFlow(DownloadManifest(entries = listOf(entry("failed"))))
        val failed = boxVm { throw java.io.IOException("no internet") }
        advanceUntilIdle()
        assertThat(failed.download.value).isNull()
    }

    @Test
    fun `of several versions the one like the page's`() = runTest(dispatcher) {
        val uhd = file("uhd").copy(resolution_w = 3840, video_codec = "hevc")
        val hd = file("hd").copy(resolution_w = 1920, video_codec = "h264")
        val vm = boxVm(movieWith(hd.copy(id = "box-hd")).copy(main_item_id = "main")) { mainMovie(uhd, hd) }
        advanceUntilIdle()
        assertThat(vm.download.value?.fileId).isEqualTo("hd")
    }

    @Test
    fun `on the main server the page is about its own ids, as ever`() = runTest(dispatcher) {
        // An outpost whose address was entered by hand.
        val vm = boxVm(inUse = Slot.MAIN) { error("nobody asks") }
        advanceUntilIdle()
        assertThat(vm.download.value?.let { it.itemId to it.fileId }).isEqualTo("m" to "box-file")
    }

    // ── Download → original or a converted copy (v2.6) ──────────────────

    private fun movieWith(vararg files: tv.onscreen.mobile.data.model.ItemFile) =
        detail("m", "movie").copy(files = files.toList())

    private fun file(id: String, part: Int? = null) = tv.onscreen.mobile.data.model.ItemFile(
        id = id, stream_url = "/media/stream/$id", container = "mkv", part_index = part,
    )

    private fun http(code: Int, body: String) = retrofit2.HttpException(
        retrofit2.Response.error<Any>(code, body.toResponseBody("application/json".toMediaTypeOrNull())),
    )

    private fun loadedVm(d: ItemDetail): ItemDetailViewModel {
        coEvery { repo.getItem(d.id) } returns d
        coEvery { downloads.enqueue(any(), any(), any(), any(), any(), any(), any(), any()) } returns Unit
        return vm().also { it.load(d.id) }
    }

    @Test
    fun `an older server downloads the original at once, as before`() = runTest(dispatcher) {
        val d = movieWith(file("f1"))
        val vm = loadedVm(d)
        coEvery { repo.downloadOptions("m", "f1") } throws http(404, """{"error":{"code":"NOT_FOUND","message":"x"}}""")
        advanceUntilIdle()

        vm.requestDownload("m", ItemVersions.of(d.files).single())
        advanceUntilIdle()

        coVerify { downloads.enqueue("f1", "m", "T-m", "movie", "mkv", null, null, null) }
        assertThat(vm.state.value.downloadChoice).isNull()
    }

    @Test
    fun `a server that converts asks which size, and the pick is enqueued`() = runTest(dispatcher) {
        val d = movieWith(file("f1"))
        val vm = loadedVm(d)
        coEvery { repo.downloadOptions("m", "f1") } returns tv.onscreen.mobile.data.model.DownloadOptions(
            file_id = "f1",
            qualities = listOf(tv.onscreen.mobile.data.model.DownloadQuality(id = "720p_4mbps", label = "720p · 4 Mbps")),
        )
        advanceUntilIdle()

        vm.requestDownload("m", ItemVersions.of(d.files).single())
        advanceUntilIdle()
        val choice = vm.state.value.downloadChoice!!
        assertThat(choice.choices.map { it.quality }).containsExactly("original", "720p_4mbps").inOrder()

        vm.chooseDownload(choice.choices.last())
        advanceUntilIdle()

        coVerify { downloads.enqueue("f1", "m", "T-m", "movie", "mkv", null, "720p_4mbps", "720p · 4 Mbps") }
        assertThat(vm.state.value.downloadChoice).isNull()
    }

    @Test
    fun `downloads turned off on the server say so and download nothing`() = runTest(dispatcher) {
        val d = movieWith(file("f1"))
        val vm = loadedVm(d)
        coEvery { repo.downloadOptions(any(), any()) } throws
            http(403, """{"error":{"code":"DOWNLOADS_DISABLED","message":"file downloads are disabled on this server"}}""")
        advanceUntilIdle()

        vm.requestDownload("m", ItemVersions.of(d.files).single())
        advanceUntilIdle()

        assertThat(vm.state.value.downloadError)
            .isEqualTo(tv.onscreen.mobile.data.downloads.DownloadChoices.DISABLED)
        coVerify(exactly = 0) { downloads.enqueue(any(), any(), any(), any(), any(), any(), any(), any()) }
    }

    @Test
    fun `a stacked movie is never downloaded as its first part`() = runTest(dispatcher) {
        val d = movieWith(file("cd1", part = 1), file("cd2", part = 2))
        val vm = loadedVm(d)
        coEvery { repo.downloadOptions("m", "cd1") } throws http(404, "{}")
        advanceUntilIdle()

        vm.requestDownload("m", ItemVersions.of(d.files).single())
        advanceUntilIdle()

        assertThat(vm.state.value.downloadError)
            .isEqualTo(tv.onscreen.mobile.data.downloads.DownloadChoices.STACKED)
        coVerify(exactly = 0) { downloads.enqueue(any(), any(), any(), any(), any(), any(), any(), any()) }
    }

    @Test
    fun `an album's Play waits on its tracks, the download manifest does not`() = runTest(dispatcher) {
        val gate = CompletableDeferred<List<ChildItem>>()
        coEvery { repo.getItem("al") } returns detail("al", "album")
        coEvery { repo.getChildren("al") } coAnswers { gate.await() }

        val vm = vm()
        vm.load("al")
        advanceUntilIdle()

        var s = vm.state.value
        assertThat(s.loading).isFalse()
        assertThat(s.detail!!.id).isEqualTo("al")
        assertThat(s.serverUrl).isEqualTo("http://srv")
        assertThat(s.loadSeq).isEqualTo(1)
        assertThat(s.childrenLoaded).isFalse()
        assertThat(s.playStartResolved).isFalse()
        coVerify(exactly = 1) { store.load() }

        gate.complete(listOf(track("t1", 1), track("t2", 2)))
        advanceUntilIdle()

        s = vm.state.value
        assertThat(s.childrenLoaded).isTrue()
        assertThat(s.children.map { it.id }).containsExactly("t1", "t2").inOrder()
        assertThat(s.playStartId).isEqualTo("t1")
        assertThat(s.playStartResolved).isTrue()
        coVerify(exactly = 1) { store.load() }
    }

    @Test
    fun `a multi-file audiobook's children are pending until they answer`() = runTest(dispatcher) {
        val gate = CompletableDeferred<List<ChildItem>>()
        coEvery { repo.getItem("book") } returns detail("book", "audiobook")
        coEvery { repo.getChildren("book") } coAnswers { gate.await() }

        val vm = vm()
        vm.load("book")
        advanceUntilIdle()
        assertThat(vm.state.value.childrenLoaded).isFalse()
        assertThat(vm.state.value.children).isEmpty()

        gate.complete(listOf(chapter("c1", 1), chapter("c2", 2)))
        advanceUntilIdle()
        assertThat(vm.state.value.childrenLoaded).isTrue()
        assertThat(vm.state.value.children.map { it.id }).containsExactly("c1", "c2").inOrder()
    }

    @Test
    fun `a leaf has its children settled at once and never fetches them`() = runTest(dispatcher) {
        coEvery { repo.getItem("m") } returns detail("m", "movie")

        val vm = vm()
        vm.load("m")
        advanceUntilIdle()

        assertThat(vm.state.value.childrenLoaded).isTrue()
        coVerify(exactly = 0) { repo.getChildren(any()) }
    }

    @Test
    fun `reloading the same item refreshes in place`() = runTest(dispatcher) {
        val gate = CompletableDeferred<List<ChildItem>>()
        var calls = 0
        coEvery { repo.getItem("al") } returns detail("al", "album")
        coEvery { repo.getChildren("al") } coAnswers {
            if (++calls == 1) listOf(track("t1", 1), track("t2", 2)) else gate.await()
        }

        val vm = vm()
        vm.load("al")
        advanceUntilIdle()
        assertThat(vm.state.value.loadSeq).isEqualTo(1)

        // Back from the player: nothing blanks, not even before the
        // detail request answers.
        vm.load("al")
        var s = vm.state.value
        assertThat(s.loading).isFalse()
        assertThat(s.detail!!.id).isEqualTo("al")
        assertThat(s.children.map { it.id }).containsExactly("t1", "t2").inOrder()
        assertThat(s.playStartId).isEqualTo("t1")

        // The new detail is out (loadSeq moves on, so the watch state and
        // bookmarks re-bind); the tracks are still on their way.
        advanceUntilIdle()
        s = vm.state.value
        assertThat(s.loading).isFalse()
        assertThat(s.loadSeq).isEqualTo(2)
        assertThat(s.childrenLoaded).isTrue()
        assertThat(s.children.map { it.id }).containsExactly("t1", "t2").inOrder()
        assertThat(s.playStartId).isEqualTo("t1")
        assertThat(s.playStartResolved).isTrue()

        gate.complete(listOf(track("t0", 1), track("t1", 2)))
        advanceUntilIdle()
        s = vm.state.value
        assertThat(s.children.map { it.id }).containsExactly("t0", "t1").inOrder()
        assertThat(s.playStartId).isEqualTo("t0")
        assertThat(s.loadSeq).isEqualTo(2)
    }

    @Test
    fun `a refresh picks up the new resume point`() = runTest(dispatcher) {
        coEvery { repo.getItem("m") } returns detail("m", "movie", offset = 1_000) andThen
            detail("m", "movie", offset = 90_000)

        val vm = vm()
        vm.load("m")
        advanceUntilIdle()
        vm.load("m")
        advanceUntilIdle()

        assertThat(vm.state.value.detail!!.view_offset_ms).isEqualTo(90_000)
        assertThat(vm.state.value.loadSeq).isEqualTo(2)
    }

    @Test
    fun `a different item resets the page`() = runTest(dispatcher) {
        val gate = CompletableDeferred<ItemDetail>()
        coEvery { repo.getItem("a") } returns detail("a", "album")
        coEvery { repo.getChildren("a") } returns listOf(track("t1", 1))
        coEvery { repo.getItem("b") } coAnswers { gate.await() }
        coEvery { repo.getChildren("b") } returns listOf(track("u1", 1))

        val vm = vm()
        vm.load("a")
        advanceUntilIdle()

        vm.load("b")
        advanceUntilIdle()
        var s = vm.state.value
        assertThat(s.loading).isTrue()
        assertThat(s.detail).isNull()
        assertThat(s.children).isEmpty()
        assertThat(s.childrenLoaded).isFalse()
        assertThat(s.playStartId).isNull()
        assertThat(s.playStartResolved).isFalse()

        gate.complete(detail("b", "album"))
        advanceUntilIdle()
        s = vm.state.value
        assertThat(s.detail!!.id).isEqualTo("b")
        assertThat(s.playStartId).isEqualTo("u1")
        assertThat(s.loadSeq).isEqualTo(2)
    }

    @Test
    fun `a failed children fetch still settles the page`() = runTest(dispatcher) {
        coEvery { repo.getItem("al") } returns detail("al", "album")
        coEvery { repo.getChildren("al") } throws RuntimeException("offline")

        val vm = vm()
        vm.load("al")
        advanceUntilIdle()

        val s = vm.state.value
        assertThat(s.error).isNull()
        assertThat(s.detail!!.id).isEqualTo("al")
        assertThat(s.childrenLoaded).isTrue()
        assertThat(s.children).isEmpty()
        // Nothing to play: the page can now say so.
        assertThat(s.playStartResolved).isTrue()
        assertThat(s.playStartId).isNull()
    }

    @Test
    fun `a failed refresh keeps the page instead of an error`() = runTest(dispatcher) {
        coEvery { repo.getItem("al") } returns detail("al", "album") andThenThrows RuntimeException("offline")
        coEvery { repo.getChildren("al") } returns listOf(track("t1", 1))

        val vm = vm()
        vm.load("al")
        advanceUntilIdle()
        vm.load("al")
        advanceUntilIdle()

        val s = vm.state.value
        assertThat(s.error).isNull()
        assertThat(s.loading).isFalse()
        assertThat(s.detail!!.id).isEqualTo("al")
        assertThat(s.children.map { it.id }).containsExactly("t1")
        assertThat(s.playStartId).isEqualTo("t1")
    }

    @Test
    fun `a failed first load shows the error and a retry loads afresh`() = runTest(dispatcher) {
        coEvery { repo.getItem("m") } throws RuntimeException("offline") andThen detail("m", "movie")

        val vm = vm()
        vm.load("m")
        advanceUntilIdle()
        assertThat(vm.state.value.error).isEqualTo("offline")
        assertThat(vm.state.value.detail).isNull()

        vm.load("m")
        assertThat(vm.state.value.loading).isTrue()
        assertThat(vm.state.value.error).isNull()
        advanceUntilIdle()
        assertThat(vm.state.value.detail!!.id).isEqualTo("m")
    }

    @Test
    fun `a superseded load writes nothing`() = runTest(dispatcher) {
        val gate = CompletableDeferred<ItemDetail>()
        var calls = 0
        coEvery { repo.getItem("m") } coAnswers {
            if (++calls == 1) gate.await() else detail("m", "movie", offset = 5)
        }

        val vm = vm()
        vm.load("m")
        advanceUntilIdle()
        vm.load("m")
        advanceUntilIdle()
        assertThat(vm.state.value.loadSeq).isEqualTo(1)

        // The first request answering late changes nothing.
        gate.complete(detail("m", "movie", offset = 1))
        advanceUntilIdle()
        val s = vm.state.value
        assertThat(s.error).isNull()
        assertThat(s.detail!!.view_offset_ms).isEqualTo(5)
        assertThat(s.loadSeq).isEqualTo(1)
    }
}
