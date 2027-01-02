package tv.onscreen.android.ui.playback

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.coVerify
import io.mockk.mockk
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.advanceUntilIdle
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.runTest
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Before
import org.junit.Test
import tv.onscreen.android.data.model.AudioStream
import tv.onscreen.android.data.model.ChildItem
import tv.onscreen.android.data.model.ItemDetail
import tv.onscreen.android.data.model.ItemFile
import tv.onscreen.android.data.model.Marker
import tv.onscreen.android.data.model.PlaybackDecision
import tv.onscreen.android.data.model.SubtitleStream
import tv.onscreen.android.data.model.TranscodeSession
import tv.onscreen.android.data.model.UserPreferences
import tv.onscreen.android.data.model.WatchLimitData
import tv.onscreen.android.data.repository.AudiobookRepository
import tv.onscreen.android.data.repository.ItemRepository
import tv.onscreen.android.data.repository.PreferencesRepository
import tv.onscreen.android.data.repository.TranscodeRepository
import tv.onscreen.android.data.repository.WatchLimitRepository
import tv.onscreen.android.playback.BookSpeed
import tv.onscreen.android.playback.NowPlaying
import tv.onscreen.android.playback.StreamSession
import tv.onscreen.android.playback.StreamTokenVault

@OptIn(ExperimentalCoroutinesApi::class)
class PlaybackViewModelTest {

    private val dispatcher = StandardTestDispatcher()

    @Before
    fun setUp() {
        Dispatchers.setMain(dispatcher)
    }

    @After
    fun tearDown() {
        Dispatchers.resetMain()
    }

    private fun directPlayFile() = ItemFile(
        id = "f1",
        stream_url = "/media/files/f1.mp4",
        container = "mp4",
        video_codec = "h264",
        audio_codec = "aac",
        resolution_h = 1080,
        audio_streams = listOf(AudioStream(0, "aac", 2, "en", "English")),
        subtitle_streams = listOf(SubtitleStream(1, "subrip", "en", "English", false)),
    )

    private fun transcodeFile() = ItemFile(
        id = "f2",
        stream_url = "/media/files/f2.avi",
        container = "avi",
        video_codec = "mpeg2",
        audio_codec = "mp2",
        resolution_h = 1080,
    )

    private fun movieDetail(file: ItemFile) = ItemDetail(
        id = "movie-1",
        library_id = "lib-1",
        title = "Test Movie",
        type = "movie",
        files = listOf(file),
    )

    private fun prefs(saved: UserPreferences = UserPreferences()): PreferencesRepository {
        val p = mockk<PreferencesRepository>()
        coEvery { p.get(any()) } returns saved
        return p
    }

    /** ServerPrefs stub for the player VM's direct-play URL builder.
     *  Concrete-class mocking goes through mockk-agent;
     *  `relaxed = true` returns null/empty defaults for the suspend
     *  getters without per-call coEvery wiring (none of the VM's
     *  test scenarios exercise the access-token URL append path —
     *  if a future test does, layer a coEvery on top). */
    private fun serverPrefs(): tv.onscreen.android.data.prefs.ServerPrefs =
        mockk(relaxed = true)

    /** WatchLimitRepository stub that fails open (playback allowed) —
     *  every prepare() runs a watch-limit pre-flight, so any test that
     *  gets past the file-presence check needs it answered. */
    private fun watchLimitRepo(): WatchLimitRepository {
        val repo = mockk<WatchLimitRepository>()
        coEvery { repo.get() } returns WatchLimitData(
            daily_limit_minutes = null,
            allowed_start_minute = null,
            allowed_end_minute = null,
            used_minutes_today = 0,
            remaining_minutes = null,
            allowed = true,
            reason = null,
        )
        return repo
    }

    /** ItemRepository mock with [getMarkers] pre-stubbed to an empty
     *  list — every PlaybackViewModel.prepare() call hits the markers
     *  endpoint regardless of item type, so any test that gets past
     *  the file-presence check needs it answered. Tests that exercise
     *  a specific marker payload can layer a coEvery on top. */
    private fun itemRepo(): ItemRepository {
        val repo = mockk<ItemRepository>()
        coEvery { repo.getMarkers(any()) } returns emptyList()
        return repo
    }

    /** TranscodeRepository mock with the server play-decision stubbed to null —
     *  prepare() calls decide() before anything else, so an unstubbed (non-relaxed)
     *  mock throws and fails the test. Null means "server unreachable", which is
     *  exactly the local-PlaybackHelper.decide path these tests assert against.
     *  Tests layer their own coEvery { start(...) } on the returned mock. */
    private fun transcodeRepoMock(relaxed: Boolean = false): TranscodeRepository {
        val repo = if (relaxed) mockk<TranscodeRepository>(relaxed = true) else mockk()
        coEvery { repo.decide(any(), any()) } returns null
        return repo
    }

    private fun episodeDetail(file: ItemFile, parentId: String, index: Int) = ItemDetail(
        id = "ep-$index",
        library_id = "lib-1",
        title = "Episode $index",
        type = "episode",
        parent_id = parentId,
        index = index,
        files = listOf(file),
    )

    /** Audiobook repo that knows no speed (the lookup for a book answers
     *  null); the listening-speed tests below wire their own. */
    private fun audiobooks(): AudiobookRepository {
        val repo = mockk<AudiobookRepository>(relaxed = true)
        coEvery { repo.rate(any(), any()) } returns null
        return repo
    }

    private fun audioFile() = ItemFile(
        id = "af",
        stream_url = "/media/files/af.m4b",
        container = "m4b",
        audio_codec = "aac",
    )

    @Test
    fun `an audiobook starts at its book's saved speed`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("book-1") } returns ItemDetail(
            id = "book-1", library_id = "lib", title = "Book", type = "audiobook",
            files = listOf(audioFile()),
        )
        val books = audiobooks()
        coEvery { books.rate("book-1", "book-1") } returns 1.5f

        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), books)
        vm.prepare("book-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.listeningRate).isEqualTo(1.5f)
    }

    @Test
    fun `a chapter file asks for its book's speed`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("ch-2") } returns ItemDetail(
            id = "ch-2", library_id = "lib", title = "Two", type = "audiobook_chapter",
            parent_id = "book-1", files = listOf(audioFile()),
        )
        val books = audiobooks()
        coEvery { books.rate("ch-2", "book-1") } returns 2.0f

        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), books)
        vm.prepare("ch-2", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.listeningRate).isEqualTo(2.0f)
    }

    @Test
    fun `an unknown speed plays a book at 1x`() = runTest(dispatcher) {
        // Lookup failed, or a server without the route: still a book, so the
        // speed control shows — at 1×.
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("book-1") } returns ItemDetail(
            id = "book-1", library_id = "lib", title = "Book", type = "audiobook",
            files = listOf(audioFile()),
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("book-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.listeningRate).isEqualTo(1.0f)
    }

    @Test
    fun `music and video never look up a speed`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
        val books = audiobooks()

        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), books)
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()
        vm.setListeningRate(2.0f)

        assertThat(vm.uiState.value.listeningRate).isNull()
        coVerify(exactly = 0) { books.rate(any(), any()) }
        io.mockk.verify(exactly = 0) { books.saveRate(any(), any(), any()) }
    }

    @Test
    fun `picking a speed saves it for the book, clamped`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("ch-2") } returns ItemDetail(
            id = "ch-2", library_id = "lib", title = "Two", type = "audiobook_chapter",
            parent_id = "book-1", files = listOf(audioFile()),
        )
        val books = audiobooks()

        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), books)
        vm.prepare("ch-2", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()
        vm.setListeningRate(9f)

        assertThat(vm.uiState.value.listeningRate).isEqualTo(3.0f)
        io.mockk.verify { books.saveRate("ch-2", "book-1", 3.0f) }
    }

    // ── Multi-file audiobooks: chapter to chapter ───────────────────────────

    private fun chapterDetail(id: String, index: Int?) = ItemDetail(
        id = id, library_id = "lib", title = id, type = "audiobook_chapter",
        parent_id = "book-1", index = index, files = listOf(audioFile()),
    )

    /** book-1's listing: two numbered chapters, then one the scanner couldn't
     *  number (the server lists those last). */
    private fun bookChildren() = listOf(
        ChildItem(id = "ch-1", title = "One", type = "audiobook_chapter", index = 1),
        ChildItem(id = "ch-2", title = "Two", type = "audiobook_chapter", index = 2),
        ChildItem(id = "ch-x", title = "Epilogue", type = "audiobook_chapter"),
    )

    @Test
    fun `a chapter started from the book page resumes there, with the next chapter lined up`() =
        runTest(dispatcher) {
            val itemRepo = itemRepo()
            coEvery { itemRepo.getItem("ch-1") } returns chapterDetail("ch-1", 1)
            coEvery { itemRepo.getChildren("book-1") } returns bookChildren()

            val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
            vm.prepare("ch-1", startMs = 125_000L, serverUrl = "http://srv")
            advanceUntilIdle()

            val state = vm.uiState.value
            assertThat((state.source as PlaybackSource.DirectPlay).startMs).isEqualTo(125_000L)
            assertThat(state.nextEpisode?.id).isEqualTo("ch-2")
        }

    @Test
    fun `an unnumbered chapter follows the numbered ones`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("ch-2") } returns chapterDetail("ch-2", 2)
        coEvery { itemRepo.getItem("ch-x") } returns chapterDetail("ch-x", null)
        coEvery { itemRepo.getChildren("book-1") } returns bookChildren()

        val second = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        second.prepare("ch-2", 0L, "http://srv")
        val last = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        last.prepare("ch-x", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(second.uiState.value.nextEpisode?.id).isEqualTo("ch-x")
        // The book's last chapter: the book ends, no next book.
        assertThat(last.uiState.value.nextEpisode).isNull()
    }

    @Test
    fun `a chained chapter keeps the speed it was handed, with no lookup`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("ch-2") } returns chapterDetail("ch-2", 2)
        coEvery { itemRepo.getChildren("book-1") } returns bookChildren()
        val books = audiobooks()
        // What a lookup would say — must not be asked.
        coEvery { books.rate(any(), any()) } returns 1.0f

        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), books)
        vm.prepare("ch-2", 0L, "http://srv", carriedSpeed = BookSpeed("book-1", 1.75f))
        advanceUntilIdle()

        val state = vm.uiState.value
        // In the same emission as the source, so the fresh player starts at it.
        assertThat(state.source).isNotNull()
        assertThat(state.listeningRate).isEqualTo(1.75f)
        coVerify(exactly = 0) { books.rate(any(), any()) }
    }

    @Test
    fun `a speed handed over for another book is ignored`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("ch-2") } returns chapterDetail("ch-2", 2)
        coEvery { itemRepo.getChildren("book-1") } returns bookChildren()
        coEvery { itemRepo.getItem("track-1") } returns ItemDetail(
            id = "track-1", library_id = "lib", title = "Song", type = "track", files = listOf(audioFile()),
        )
        val books = audiobooks()
        coEvery { books.rate("ch-2", "book-1") } returns 1.25f

        val chapter = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), books)
        chapter.prepare("ch-2", 0L, "http://srv", carriedSpeed = BookSpeed("book-9", 2.5f))
        val track = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), books)
        track.prepare("track-1", 0L, "http://srv", carriedSpeed = BookSpeed("book-1", 2.5f))
        advanceUntilIdle()

        // Its own book's speed, looked up.
        assertThat(chapter.uiState.value.listeningRate).isEqualTo(1.25f)
        // Music never takes a book's speed.
        assertThat(track.uiState.value.listeningRate).isNull()
    }

    @Test
    fun `direct play movie produces DirectPlay source with start position`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 12_000L, serverUrl = "http://srv")
        advanceUntilIdle()

        val state = vm.uiState.value
        assertThat(state.error).isNull()
        assertThat(state.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)
        val src = state.source as PlaybackSource.DirectPlay
        assertThat(src.url).isEqualTo("http://srv/media/files/f1.mp4")
        assertThat(src.startMs).isEqualTo(12_000L)
        assertThat(vm.hlsOffsetMs).isEqualTo(0L)
        assertThat(state.audioStreams).hasSize(1)
        assertThat(state.subtitles).hasSize(1)
    }

    @Test
    fun `unsupported codec triggers transcode and produces Hls source`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(
                itemId = "movie-1",
                height = 1080,
                positionMs = 30_000L,
                fileId = "f2",
                videoCopy = false,
                // JVM unit tests have no MediaCodecList, so the codec probes return false.
                supportsHevc = false,
                supportsAv1 = false,
            )
        } returns TranscodeSession(
            session_id = "sess-1",
            token = "tok",
            playlist_url = "/transcode/sess-1.m3u8",
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 30_000L, serverUrl = "http://srv")
        advanceUntilIdle()

        val src = vm.uiState.value.source
        assertThat(src).isInstanceOf(PlaybackSource.Hls::class.java)
        val hls = src as PlaybackSource.Hls
        assertThat(hls.playlistUrl).isEqualTo("http://srv/transcode/sess-1.m3u8")
        assertThat(hls.offsetMs).isEqualTo(30_000L)
        assertThat(vm.hlsOffsetMs).isEqualTo(30_000L)
    }

    /** prepare() at [startMs] against a session the server opens at
     *  [startOffsetSec]; the HLS source it emits. */
    private fun kotlinx.coroutines.test.TestScope.hlsSourceFor(
        startMs: Long,
        startOffsetSec: Double?,
        verdict: String? = null,
    ): Pair<PlaybackSource.Hls, PlaybackViewModel> {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns verdict?.let { PlaybackDecision(it) }
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(
            session_id = "s", playlist_url = "/p.m3u8", token = "t", start_offset_sec = startOffsetSec,
        )
        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = startMs, serverUrl = "http://srv")
        advanceUntilIdle()
        return (vm.uiState.value.source as PlaybackSource.Hls) to vm
    }

    @Test
    fun `a remux starts on the resume point inside its stream`() = runTest(dispatcher) {
        // Resume at 45:00; the remux opened on the keyframe 2.5 s before.
        val (hls, vm) = hlsSourceFor(startMs = 2_700_000L, startOffsetSec = 2_697.5, verdict = "directStream")
        assertThat(vm.hlsOffsetMs).isEqualTo(2_697_500L)
        assertThat(hls.initialSeekMs).isEqualTo(2_500L)
    }

    @Test
    fun `a stream covering the whole file resumes inside it, not at 0 00`() = runTest(dispatcher) {
        // start_offset_sec 0 (a pre-encoded ladder): a real 0, not "not sent".
        val (hls, vm) = hlsSourceFor(startMs = 2_700_000L, startOffsetSec = 0.0)
        assertThat(vm.hlsOffsetMs).isEqualTo(0L)
        assertThat(hls.initialSeekMs).isEqualTo(2_700_000L)
    }

    @Test
    fun `a server without start_offset_sec starts at its head`() = runTest(dispatcher) {
        val (hls, vm) = hlsSourceFor(startMs = 2_700_000L, startOffsetSec = null)
        assertThat(vm.hlsOffsetMs).isEqualTo(2_700_000L)
        assertThat(hls.initialSeekMs).isEqualTo(0L)
    }

    @Test
    fun `direct play url is clean and its stream token is vaulted`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns
            movieDetail(directPlayFile().copy(stream_token = "st-24h"))

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        val src = vm.uiState.value.source as PlaybackSource.DirectPlay
        // The url is CLEAN: for music this MediaItem ends up in the
        // MediaSession, whose legacy bridge republishes the uri as
        // METADATA_KEY_MEDIA_URI to any notification-listener app. The token
        // must still be captured, or playback would 401.
        assertThat(src.url).isEqualTo("http://srv/media/files/f1.mp4")
        assertThat(src.url).doesNotContain("token=")
        assertThat(StreamTokenVault.tokenForTest(src.url)).isEqualTo("st-24h")
    }

    @Test
    fun `direct play falls back to a vaulted asset token`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns
            movieDetail(directPlayFile().copy(id = "f9", stream_url = "/media/files/f9.flac"))
        val sp = mockk<tv.onscreen.android.data.prefs.ServerPrefs>(relaxed = true)
        coEvery { sp.getAssetToken() } returns "as-24h"

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), sp, audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        val src = vm.uiState.value.source as PlaybackSource.DirectPlay
        assertThat(src.url).isEqualTo("http://srv/media/files/f9.flac")
        assertThat(StreamTokenVault.tokenForTest(src.url)).isEqualTo("as-24h")
    }

    @Test
    fun `hls playlist token is stripped from the media item url and vaulted`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(
                itemId = "movie-1",
                height = 1080,
                positionMs = 0L,
                fileId = "f2",
                videoCopy = false,
                supportsHevc = false,
                supportsAv1 = false,
            )
        } returns TranscodeSession(
            session_id = "sess-v",
            token = "sess-tok",
            playlist_url = "/api/v1/transcode/sessions/sess-v/playlist.m3u8?token=sess-tok",
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        val hls = vm.uiState.value.source as PlaybackSource.Hls
        assertThat(hls.playlistUrl)
            .isEqualTo("http://srv/api/v1/transcode/sessions/sess-v/playlist.m3u8")
        assertThat(StreamTokenVault.tokenForTest(hls.playlistUrl)).isEqualTo("sess-tok")
    }

    @Test
    fun `missing files surfaces error in ui state`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile()).copy(files = emptyList())

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        val state = vm.uiState.value
        assertThat(state.error).isEqualTo(PlaybackViewModel.NO_PLAYABLE_FILE_SENTINEL)
        assertThat(state.source).isNull()
    }

    @Test
    fun `a refusal from the play decision shows Start's message and starts nothing`() = runTest(dispatcher) {
        for ((refusal, shown) in listOf(
            tv.onscreen.android.data.api.HeartbeatRefusal.WatchLimit("daily_limit_reached") to "watch_limit:daily_limit_reached",
            tv.onscreen.android.data.api.HeartbeatRefusal.PlaybackStopped("Playback was stopped by the server admin: bye") to
                tv.onscreen.android.data.api.PlaybackStop.sentinel("Playback was stopped by the server admin: bye"),
        )) {
            val itemRepo = itemRepo()
            val transcodeRepo = transcodeRepoMock()
            coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
            coEvery { transcodeRepo.decide(any(), any()) } throws
                tv.onscreen.android.data.api.PlaybackRefusedException(refusal)

            val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
            vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
            advanceUntilIdle()

            assertThat(vm.uiState.value.error).isEqualTo(shown)
            assertThat(vm.uiState.value.source).isNull()
        }
    }

    @Test
    fun `repository failure surfaces error message`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem(any()) } throws RuntimeException("api 500")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.error).isEqualTo("api 500")
    }

    @Test
    fun `a server that gives no answer is no message in English`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem(any()) } throws java.io.IOException("The box at home isn't on this network")

        val vm = PlaybackViewModel(
            itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks(),
        )
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.error).isEqualTo(PlaybackViewModel.NO_CONNECTION_SENTINEL)
    }

    @Test
    fun `episode load fetches next episode by index plus one`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("ep-1") } returns episodeDetail(directPlayFile(), "season-1", 1)
        coEvery { itemRepo.getChildren("season-1") } returns listOf(
            ChildItem(id = "ep-1", title = "E1", type = "episode", index = 1),
            ChildItem(id = "ep-2", title = "E2", type = "episode", index = 2),
            ChildItem(id = "ep-3", title = "E3", type = "episode", index = 3),
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("ep-1", 0L, "http://srv")
        advanceUntilIdle()

        val next = vm.uiState.value.nextEpisode
        assertThat(next).isNotNull()
        assertThat(next!!.id).isEqualTo("ep-2")
    }

    @Test
    fun `final episode in season has no next episode`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("ep-3") } returns episodeDetail(directPlayFile(), "season-1", 3)
        coEvery { itemRepo.getChildren("season-1") } returns listOf(
            ChildItem(id = "ep-1", title = "E1", type = "episode", index = 1),
            ChildItem(id = "ep-2", title = "E2", type = "episode", index = 2),
            ChildItem(id = "ep-3", title = "E3", type = "episode", index = 3),
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("ep-3", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.nextEpisode).isNull()
    }

    @Test
    fun `non-episode items do not query siblings`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        coVerify(exactly = 0) { itemRepo.getChildren(any()) }
        assertThat(vm.uiState.value.nextEpisode).isNull()
    }

    @Test
    fun `getChildren failure does not break main playback flow`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("ep-1") } returns episodeDetail(directPlayFile(), "season-1", 1)
        coEvery { itemRepo.getChildren("season-1") } throws RuntimeException("offline")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("ep-1", 0L, "http://srv")
        advanceUntilIdle()

        val state = vm.uiState.value
        assertThat(state.error).isNull()
        assertThat(state.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)
        assertThat(state.nextEpisode).isNull()
    }

    @Test
    fun `stopActiveTranscode is a no-op without an active session`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())

        vm.stopActiveTranscode()
        advanceUntilIdle()

        coVerify(exactly = 0) { transcodeRepo.stop(any(), any()) }
    }

    @Test
    fun `stopActiveTranscode sends stop request when session is active`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(
            session_id = "sess-9",
            playlist_url = "/transcode/sess-9.m3u8",
            token = "tok-9",
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        // Pass the test scope: the default is the IO-backed appScope, which
        // advanceUntilIdle() doesn't drive — verifying against it raced.
        vm.stopActiveTranscode(this)
        advanceUntilIdle()

        coVerify(exactly = 1) { transcodeRepo.stop("sess-9", "tok-9") }

        // Calling again should not re-issue the stop.
        vm.stopActiveTranscode(this)
        advanceUntilIdle()
        coVerify(exactly = 1) { transcodeRepo.stop("sess-9", "tok-9") }
    }

    @Test
    fun `direct-play failure falls back to a full server transcode`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(
            session_id = "fallback-sess",
            token = "tok",
            playlist_url = "/transcode/fallback.m3u8",
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()
        // Sanity: a browser-compatible file starts as direct play.
        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)

        // ExoPlayer couldn't decode it — escalate to a full transcode.
        vm.fallbackFromDirectPlay(currentPositionMs = 5_000L)
        advanceUntilIdle()

        val src = vm.uiState.value.source
        assertThat(src).isInstanceOf(PlaybackSource.Hls::class.java)
        assertThat((src as PlaybackSource.Hls).playlistUrl)
            .isEqualTo("http://srv/transcode/fallback.m3u8")
        // Full re-encode (videoCopy=false) at the source tier, resuming
        // at the position the direct play reached.
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1",
                height = 1080,
                positionMs = 5_000L,
                fileId = "f1",
                videoCopy = false,
                audioStreamIndex = null,
                // JVM unit tests have no MediaCodecList, so the codec probes return false.
                supportsHevc = false,
                supportsAv1 = false,
            )
        }
    }

    @Test
    fun `a file Media3 couldn't read falls back to a remux and is remembered`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        val prefs = serverPrefs()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "remux-sess", token = "tok", playlist_url = "/transcode/remux.m3u8")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), prefs, audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()
        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)

        vm.fallbackFromDirectPlay(currentPositionMs = 0L, containerFailure = true)
        advanceUntilIdle()

        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.Hls::class.java)
        // The video copied (videoCopy, no target height), not re-encoded.
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1",
                height = 0,
                positionMs = 0L,
                fileId = "f1",
                videoCopy = true,
                audioStreamIndex = null,
                supportsHevc = false,
                supportsAv1 = false,
            )
        }
        coVerify(exactly = 1) { prefs.addRemuxOnlyFile("f1") }
    }

    @Test
    fun `a remembered file remuxes without trying direct play`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        val prefs = serverPrefs()
        coEvery { prefs.remuxOnlyFiles() } returns setOf("f1")
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "remux-sess", token = "tok", playlist_url = "/transcode/remux.m3u8")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), prefs, audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.Hls::class.java)
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1",
                height = 0,
                positionMs = 0L,
                fileId = "f1",
                videoCopy = true,
                audioStreamIndex = any(),
                supportsHevc = any(),
                supportsAv1 = any(),
            )
        }
    }

    @Test
    fun `direct-play fallback is one-shot`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(
            session_id = "s",
            token = "t",
            playlist_url = "/p.m3u8",
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        vm.fallbackFromDirectPlay(0L)
        advanceUntilIdle()
        // Second call: context already cleared on the first fallback, so a
        // transcode that also errors surfaces the real error, not a loop.
        vm.fallbackFromDirectPlay(0L)
        advanceUntilIdle()

        coVerify(exactly = 1) {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        }
    }

    @Test
    fun `fallback is a no-op on the transcode path`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(
            session_id = "sess-1",
            token = "tok",
            playlist_url = "/transcode/sess-1.m3u8",
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()
        // The initial transcode start (1 call). directPlayContext is null on
        // this path, so a stray fallback must not re-issue anything.
        vm.fallbackFromDirectPlay(1_000L)
        advanceUntilIdle()

        coVerify(exactly = 1) {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        }
    }

    @Test
    fun `server unsupported verdict surfaces dolby vision error and no source`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = mockk<TranscodeRepository>()
        coEvery { transcodeRepo.decide(any(), any()) } returns PlaybackDecision("unsupported")
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.error).isEqualTo("dolby_vision")
        assertThat(vm.uiState.value.source).isNull()
    }

    // ── Audio-track switching: relative vs absolute stream index ────────────

    /**
     * The API's `AudioStream.index` is the ABSOLUTE ffprobe stream index, but
     * the server feeds `audio_stream_index` straight to `-map 0:a:%d`, which
     * counts audio streams ONLY (see internal/transcode/ffmpeg.go:181, which
     * documents the two conventions as distinct). Because video occupies
     * stream #0:0 the two can never coincide for a video file, so sending the
     * absolute index selected the wrong track on multi-audio files and mapped
     * a nonexistent stream — killing the session — on single-audio ones.
     */
    @Test
    fun `audio switch sends the relative audio ordinal, not the absolute stream index`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        // Absolute ffprobe indices: video is #0, so audio starts at #1.
        val file = transcodeFile().copy(
            audio_streams = listOf(
                AudioStream(1, "ac3", 6, "en", "English"),
                AudioStream(2, "aac", 2, "es", "Spanish"),
                AudioStream(3, "aac", 2, "fr", "French"),
            ),
        )
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(file)
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "s1", playlist_url = "/p.m3u8", token = "t1")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        // User picks the third entry in the picker (French, absolute index 3).
        vm.switchAudioStream(audioStreamOrdinal = 2, currentPositionMs = 10_000L)
        advanceUntilIdle()

        // The ordinal 2 must go out unchanged — NOT the absolute index 3.
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1",
                height = any(),
                positionMs = any(),
                fileId = "f2",
                videoCopy = any(),
                audioStreamIndex = 2,
                supportsHevc = any(),
                supportsAv1 = any(),
            )
        }
        coVerify(exactly = 0) {
            transcodeRepo.start(
                itemId = any(), height = any(), positionMs = any(), fileId = any(),
                videoCopy = any(), audioStreamIndex = 3, supportsHevc = any(), supportsAv1 = any(),
            )
        }
    }

    /**
     * A server session carries one audio track: it starts with the one the
     * saved language names, not the server's default (the file's first),
     * which played Japanese to an English preference on a remux of a film
     * whose first track is Japanese. Seeks and the subtitle pick (the
     * fragment's, from sessionAudioOrdinal) follow it.
     */
    @Test
    fun `a server session starts with the preferred audio language's track`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val file = transcodeFile().copy(
            audio_streams = listOf(
                AudioStream(1, "aac", 2, "jpn", "Japanese"),
                AudioStream(2, "aac", 2, "eng", "English"),
            ),
        )
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(file)
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "s1", playlist_url = "/p.m3u8", token = "t1")
        val saved = UserPreferences(
            preferred_audio_lang = "en", preferred_subtitle_lang = "eng",
            forced_subtitles_only = true, subtitle_mode = "foreign",
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(saved), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1", height = any(), positionMs = any(), fileId = "f2",
                videoCopy = any(), audioStreamIndex = 1, supportsHevc = any(), supportsAv1 = any(),
            )
        }
        assertThat(vm.sessionAudioOrdinal).isEqualTo(1)
        assertThat(vm.uiState.value.subtitleMode).isEqualTo(tv.onscreen.android.data.model.SubtitleMode.FOREIGN)
    }

    @Test
    fun `no track in the preferred audio language leaves the server's default`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val file = transcodeFile().copy(audio_streams = listOf(AudioStream(1, "aac", 2, "jpn", "Japanese")))
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(file)
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "s1", playlist_url = "/p.m3u8", token = "t1")

        val vm = PlaybackViewModel(
            itemRepo, transcodeRepo, prefs(UserPreferences(preferred_audio_lang = "eng")), watchLimitRepo(), serverPrefs(), audiobooks(),
        )
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1", height = any(), positionMs = any(), fileId = "f2",
                videoCopy = any(), audioStreamIndex = null, supportsHevc = any(), supportsAv1 = any(),
            )
        }
        assertThat(vm.sessionAudioOrdinal).isNull()
        // An older server's answer: the boolean alone.
        assertThat(vm.uiState.value.subtitleMode).isEqualTo(tv.onscreen.android.data.model.SubtitleMode.ALWAYS)
    }

    /**
     * The call site that actually regressed lives in PlaybackFragment, which
     * is not JVM-testable — so the ViewModel range-checks the ordinal against
     * the track list. Passing an ABSOLUTE ffprobe index (always >= 1 because
     * video holds #0:0, and out of range for typical track counts) is now a
     * visible no-op instead of a silently wrong `-map 0:a:N`.
     */
    @Test
    fun `an out-of-range ordinal is rejected instead of selecting a bogus stream`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        // Two audio tracks at absolute ffprobe indices 1 and 2.
        val file = transcodeFile().copy(
            audio_streams = listOf(
                AudioStream(1, "ac3", 6, "en", "English"),
                AudioStream(2, "aac", 2, "es", "Spanish"),
            ),
        )
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(file)
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "s1", playlist_url = "/p.m3u8", token = "t1")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        // The old bug: picking the 2nd track sent AudioStream.index == 2,
        // which is out of range for a 2-track file (valid ordinals are 0..1).
        vm.switchAudioStream(audioStreamOrdinal = 2, currentPositionMs = 0L)
        advanceUntilIdle()

        // Only prepare()'s own start — the bogus switch issued nothing.
        coVerify(exactly = 1) {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        }
        vm.switchAudioStream(audioStreamOrdinal = -1, currentPositionMs = 0L)
        advanceUntilIdle()
        coVerify(exactly = 1) {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        }
    }

    @Test
    fun `audio switch resumes at the current content position`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "s1", playlist_url = "/p.m3u8", token = "t1", start_offset_sec = 60.0)

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 60_000L, serverUrl = "http://srv")
        advanceUntilIdle()
        assertThat(vm.hlsOffsetMs).isEqualTo(60_000L)

        // Player is 5 s into a session that opened at 60 s → content pos 65 s.
        vm.switchAudioStream(audioStreamOrdinal = 1, currentPositionMs = 5_000L)
        advanceUntilIdle()

        coVerify {
            transcodeRepo.start(
                itemId = any(), height = any(), positionMs = 65_000L, fileId = any(),
                videoCopy = any(), audioStreamIndex = 1, supportsHevc = any(), supportsAv1 = any(),
            )
        }
    }

    @Test
    fun `a seek while an audio switch is starting keeps the new track and retires every session it replaced`() =
        runTest(dispatcher) {
            val itemRepo = itemRepo()
            val transcodeRepo = transcodeRepoMock(relaxed = true)
            coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
            coEvery {
                transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
            } returns TranscodeSession(session_id = "sess-live", playlist_url = "/p.m3u8", token = "tok-live")
            val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
            vm.prepare("movie-1", 0L, "http://srv")
            advanceUntilIdle()

            // The audio switch's start is slow; the seek's is not.
            val gate = kotlinx.coroutines.CompletableDeferred<Unit>()
            val ids = ArrayDeque(listOf("sess-audio", "sess-seek"))
            coEvery {
                transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
            } coAnswers {
                val id = ids.removeFirst()
                if (id == "sess-audio") gate.await()
                TranscodeSession(session_id = id, playlist_url = "/$id.m3u8", token = "tok-$id")
            }
            vm.switchAudioStream(audioStreamOrdinal = 1, currentPositionMs = 1_000L)
            advanceUntilIdle()
            vm.reissueAt(120_000L)
            advanceUntilIdle()
            gate.complete(Unit)
            advanceUntilIdle()

            // The seek came last and is what plays, with the track just picked.
            assertThat(vm.activeSessionId).isEqualTo("sess-seek")
            coVerify {
                transcodeRepo.start(
                    itemId = any(), height = any(), positionMs = 120_000L, fileId = any(),
                    videoCopy = any(), audioStreamIndex = 1, supportsHevc = any(), supportsAv1 = any(),
                )
            }
            // Each session it replaced was ended once; none left to the idle reap.
            coVerify(exactly = 1) { transcodeRepo.stop("sess-live", "tok-live") }
            coVerify(exactly = 1) { transcodeRepo.stop("sess-audio", "tok-sess-audio") }
            coVerify(exactly = 0) { transcodeRepo.stop("sess-seek", any()) }
        }

    // ── Session teardown ordering ───────────────────────────────────────────

    /**
     * startTranscode used to DELETE the running session before issuing the
     * new POST, so a failed switch (server 5xx, rate limit, network blip)
     * left the user with nothing playing at all — while the catch block
     * claimed it "leaves the existing session running".
     */
    @Test
    fun `a failed audio switch leaves the existing session alive`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "sess-live", playlist_url = "/p.m3u8", token = "tok-live")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()
        val original = vm.uiState.value.source

        // The re-issue fails.
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } throws RuntimeException("503 rate limited")

        vm.switchAudioStream(audioStreamOrdinal = 1, currentPositionMs = 1_000L)
        advanceUntilIdle()

        // The live session was never torn down...
        coVerify(exactly = 0) { transcodeRepo.stop("sess-live", "tok-live") }
        // ...and the player keeps the source it is already playing.
        assertThat(vm.uiState.value.source).isSameInstanceAs(original)
    }

    @Test
    fun `a successful switch retires the previous session`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "sess-old", playlist_url = "/old.m3u8", token = "tok-old")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "sess-new", playlist_url = "/new.m3u8", token = "tok-new")

        vm.switchAudioStream(audioStreamOrdinal = 1, currentPositionMs = 1_000L)
        advanceUntilIdle()

        // Old session released (no server-side ffmpeg leak), new one live.
        coVerify(exactly = 1) { transcodeRepo.stop("sess-old", "tok-old") }
        coVerify(exactly = 0) { transcodeRepo.stop("sess-new", "tok-new") }
        assertThat((vm.uiState.value.source as PlaybackSource.Hls).playlistUrl)
            .isEqualTo("http://srv/new.m3u8")
    }

    // ── Subtitles ───────────────────────────────────────────────────────────

    /**
     * A server HLS session carries NO text streams — `transcodeStartRequest`
     * has no subtitle field and the server emits subtitles as separate .vtt
     * files. So tracks must be side-loaded from
     * `/media/subtitles/{fileId}/{index}`, which uses the ABSOLUTE stream
     * index (the opposite convention from audio_stream_index above).
     */
    @Test
    fun `subtitle side-load sources use the absolute stream index and carry a token`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        val file = directPlayFile().copy(
            stream_token = "file-tok",
            subtitle_streams = listOf(
                SubtitleStream(2, "subrip", "en", "English", false),
                SubtitleStream(5, "subrip", "es", "Spanish", true),
            ),
        )
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(file)

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        val sources = vm.uiState.value.subtitleSources
        assertThat(sources).hasSize(2)
        assertThat(sources[0].url).isEqualTo("http://srv/media/subtitles/f1/2?token=file-tok")
        assertThat(sources[0].language).isEqualTo("en")
        assertThat(sources[0].forced).isFalse()
        // Absolute index 5 is preserved — not collapsed to the ordinal 1.
        assertThat(sources[1].url).isEqualTo("http://srv/media/subtitles/f1/5?token=file-tok")
        assertThat(sources[1].forced).isTrue()
        // Order matches subtitle_streams so picker indices map straight across.
        assertThat(sources.map { it.language })
            .containsExactlyElementsIn(vm.uiState.value.subtitles.map { it.language }).inOrder()
    }

    @Test
    fun `subtitle sources are empty when no token is available`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        // No per-file token, and serverPrefs() is a relaxed mock whose
        // getAssetToken() returns null — ExoPlayer cannot send a Bearer, so
        // emitting an unauthenticated URL would just 401 on every cue.
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(
            directPlayFile().copy(
                stream_token = null,
                subtitle_streams = listOf(SubtitleStream(2, "subrip", "en", "English", false)),
            ),
        )

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.subtitleSources).isEmpty()
    }

    /**
     * `/media/external-subtitles/{id}` carries no file id, and a stream token
     * is bound to one: the server refuses it there, so a downloaded subtitle
     * sent with the file's stream token never loaded.
     */
    @Test
    fun `a downloaded subtitle loads with the asset token, an embedded one with the stream token`() =
        runTest(dispatcher) {
            val itemRepo = itemRepo()
            coEvery { itemRepo.getItem("movie-1") } returns movieDetail(
                directPlayFile().copy(
                    stream_token = "file-tok",
                    subtitle_streams = listOf(SubtitleStream(2, "subrip", "eng", "", false)),
                    external_subtitles = listOf(
                        tv.onscreen.android.data.model.ExternalSubtitle(
                            id = "x1",
                            language = "en",
                            url = "/media/external-subtitles/x1",
                        ),
                    ),
                ),
            )
            val sp = mockk<tv.onscreen.android.data.prefs.ServerPrefs>(relaxed = true)
            coEvery { sp.getAssetToken() } returns "as-24h"

            val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), sp, audiobooks())
            vm.prepare("movie-1", 0L, "http://srv")
            advanceUntilIdle()

            assertThat(vm.uiState.value.subtitleSources.map { it.url }).containsExactly(
                "http://srv/media/subtitles/f1/2?token=file-tok",
                "http://srv/media/external-subtitles/x1?token=as-24h",
            ).inOrder()
        }

    @Test
    fun `without an asset token only the embedded subtitles load`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(
            directPlayFile().copy(
                stream_token = "file-tok",
                subtitle_streams = listOf(SubtitleStream(2, "subrip", "eng", "", false)),
                external_subtitles = listOf(
                    tv.onscreen.android.data.model.ExternalSubtitle(id = "x1", url = "/media/external-subtitles/x1"),
                ),
            ),
        )

        // serverPrefs(): relaxed, no asset token.
        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.subtitleSources.map { it.trackId }).containsExactly("sub:emb:2")
    }

    /**
     * reloadSubtitles used to re-issue the whole transcode session on the
     * premise that "a transcoded session bakes the subtitle set into its
     * playlist" — false, so the user paid a playback interruption plus a
     * fresh ffmpeg spin-up and still got no new track.
     */
    @Test
    fun `reloadSubtitles refreshes tracks without restarting the session`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(
            transcodeFile().copy(stream_token = "file-tok"),
        )
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "sess-1", playlist_url = "/p.m3u8", token = "tok-1")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()
        val sourceBefore = vm.uiState.value.source

        // A newly downloaded OpenSubtitles track shows up on the item.
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(
            transcodeFile().copy(
                stream_token = "file-tok",
                subtitle_streams = listOf(SubtitleStream(4, "subrip", "de", "Deutsch", false)),
            ),
        )

        vm.reloadSubtitles("movie-1", currentPositionMs = 42_000L)
        advanceUntilIdle()

        // Exactly the one start() from prepare() — no re-issue.
        coVerify(exactly = 1) {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        }
        coVerify(exactly = 0) { transcodeRepo.stop(any(), any()) }
        // Playback source untouched; the new track is now selectable.
        assertThat(vm.uiState.value.source).isSameInstanceAs(sourceBefore)
        assertThat(vm.uiState.value.subtitles.map { it.language }).containsExactly("de")
        assertThat(vm.uiState.value.subtitleSources.single().url)
            .isEqualTo("http://srv/media/subtitles/f2/4?token=file-tok")
    }

    @Test
    fun `dolby vision source is refused even when the server decision is unavailable`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock() // decide() -> null (server unreachable)
        coEvery { itemRepo.getItem("movie-1") } returns
            movieDetail(directPlayFile().copy(hdr_type = "dolby_vision"))

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.error).isEqualTo("dolby_vision")
        assertThat(vm.uiState.value.source).isNull()
    }
    // ── Admin stop (403 PLAYBACK_STOPPED) ───────────────────────────────────

    private fun stopped403(message: String = "Playback was stopped by the server admin: bedtime") =
        retrofit2.HttpException(
            retrofit2.Response.error<Unit>(
                403,
                okhttp3.ResponseBody.create(
                    null,
                    """{"error":{"code":"PLAYBACK_STOPPED","message":"$message"}}""",
                ),
            ),
        )

    @Test
    fun `a refused session start after an admin stop surfaces the stop sentinel`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } throws stopped403()

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        val err = vm.uiState.value.error
        assertThat(tv.onscreen.android.data.api.PlaybackStop.isSentinel(err)).isTrue()
        assertThat(tv.onscreen.android.data.api.PlaybackStop.sentenceOf(err!!))
            .isEqualTo("Playback was stopped by the server admin: bedtime")
        assertThat(vm.uiState.value.source).isNull()
    }

    @Test
    fun `a seek re-issue refused by an admin stop ends playback, other failures stay silent`() =
        runTest(dispatcher) {
            val itemRepo = itemRepo()
            val transcodeRepo = transcodeRepoMock(relaxed = true)
            coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
            coEvery {
                transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
            } returns TranscodeSession(session_id = "sess-live", playlist_url = "/p.m3u8", token = "tok-live")

            val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
            vm.prepare("movie-1", 0L, "http://srv")
            advanceUntilIdle()
            assertThat(vm.activeSessionId).isEqualTo("sess-live")
            val original = vm.uiState.value.source

            // A plain failure: best-effort, nothing surfaces.
            coEvery {
                transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
            } throws RuntimeException("503")
            vm.reissueAt(60_000L)
            advanceUntilIdle()
            assertThat(vm.uiState.value.error).isNull()

            // The admin stop: surfaced so the fragment tears playback down.
            coEvery {
                transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
            } throws stopped403()
            vm.reissueAt(60_000L)
            advanceUntilIdle()
            assertThat(tv.onscreen.android.data.api.PlaybackStop.isSentinel(vm.uiState.value.error)).isTrue()
            assertThat(vm.uiState.value.source).isSameInstanceAs(original)
        }

    /**
     * The server refuses only NON-transcode restarts after an admin stop, so a
     * transcode re-issue (seek / audio switch) that was already in flight when
     * the stop landed comes back with a live session. Emitting it started
     * playback behind the "Playback stopped" dialog; it must be dropped and
     * its new session retired.
     */
    private fun kotlinx.coroutines.test.TestScope.lateReissueAfterStop(
        reissue: (PlaybackViewModel) -> Unit,
    ) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(
            transcodeFile().copy(
                audio_streams = listOf(
                    AudioStream(1, "ac3", 6, "en", "English"),
                    AudioStream(2, "ac3", 6, "de", "Deutsch"),
                ),
            ),
        )
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(session_id = "sess-live", playlist_url = "/live.m3u8", token = "tok-live")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()
        val original = vm.uiState.value.source

        // The re-issue's start is in flight...
        val gate = kotlinx.coroutines.CompletableDeferred<Unit>()
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } coAnswers {
            gate.await()
            TranscodeSession(session_id = "sess-late", playlist_url = "/late.m3u8", token = "tok-late")
        }
        reissue(vm)
        advanceUntilIdle()

        // ...when the admin stop lands (the fragment's stopForRefusedPlayback).
        vm.stopForRefusal(this)
        advanceUntilIdle()
        gate.complete(Unit)
        advanceUntilIdle()

        // The late session never becomes the source...
        assertThat(vm.uiState.value.source).isSameInstanceAs(original)
        assertThat(vm.activeSessionId).isNull()
        // ...and both sessions are torn down server-side.
        coVerify(exactly = 1) { transcodeRepo.stop("sess-live", "tok-live") }
        coVerify(timeout = 2_000, exactly = 1) { transcodeRepo.stop("sess-late", "tok-late") }

        // Nothing re-issues after the stop.
        vm.reissueAt(90_000L)
        vm.switchAudioStream(audioStreamOrdinal = 0, currentPositionMs = 0L)
        advanceUntilIdle()
        coVerify(exactly = 2) {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        }
    }

    @Test
    fun `a seek re-issue in flight when an admin stop lands is dropped and its session retired`() =
        runTest(dispatcher) { lateReissueAfterStop { it.reissueAt(60_000L) } }

    @Test
    fun `an audio switch in flight when an admin stop lands is dropped and its session retired`() =
        runTest(dispatcher) {
            lateReissueAfterStop { it.switchAudioStream(audioStreamOrdinal = 1, currentPositionMs = 5_000L) }
        }

    // ── Background audio: the server session travels with the player ────────

    private fun transcodedPrepared(transcodeRepo: TranscodeRepository, itemRepo: ItemRepository) {
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery {
            transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any())
        } returns TranscodeSession(
            session_id = "sess-9",
            playlist_url = "/transcode/sess-9.m3u8?token=tok-9",
            token = "tok-9",
        )
    }

    @Test
    fun `a session handed off with a parked player is no longer ended here`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        transcodedPrepared(transcodeRepo, itemRepo)
        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        val handed = vm.handOffSession()
        assertThat(handed).isEqualTo(
            StreamSession(id = "sess-9", token = "tok-9", offsetMs = 0L, playlistUrl = "http://srv/transcode/sess-9.m3u8"),
        )
        // The fragment's teardown (and onCleared's safety net) must leave the
        // stream the background service is playing alone.
        vm.stopActiveTranscode(this)
        advanceUntilIdle()
        coVerify(exactly = 0) { transcodeRepo.stop(any(), any()) }

        // Reclaimed after HOME: owned, and so ended, here again.
        vm.adoptSession(handed!!)
        vm.stopActiveTranscode(this)
        advanceUntilIdle()
        coVerify(exactly = 1) { transcodeRepo.stop("sess-9", "tok-9") }
    }

    @Test
    fun `a direct play has no session to hand off`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.handOffSession()).isNull()
    }

    @Test
    fun `re-entry adopts the parked player's session instead of starting another`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        transcodedPrepared(transcodeRepo, itemRepo)
        val parked = StreamSession(id = "sess-p", token = "tok-p", offsetMs = 42_000L, playlistUrl = "http://srv/p.m3u8")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv", resumed = parked)
        advanceUntilIdle()

        // A second session would never be read, and once live it retired the
        // one the reclaimed player is reading.
        coVerify(exactly = 0) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) }
        val hls = vm.uiState.value.source as PlaybackSource.Hls
        assertThat(hls.playlistUrl).isEqualTo("http://srv/p.m3u8")
        assertThat(hls.offsetMs).isEqualTo(42_000L)
        assertThat(vm.hlsOffsetMs).isEqualTo(42_000L)
        assertThat(vm.activeSessionId).isEqualTo("sess-p")

        vm.stopActiveTranscode(this)
        advanceUntilIdle()
        coVerify(exactly = 1) { transcodeRepo.stop("sess-p", "tok-p") }
    }

    @Test
    fun `adopting a session ends a different one still owned`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        transcodedPrepared(transcodeRepo, itemRepo)
        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        vm.adoptSession(StreamSession(id = "sess-p", token = "tok-p", offsetMs = 0L, playlistUrl = "http://srv/p.m3u8"))
        // stopActiveTranscode's default scope is the IO-backed appScope.
        coVerify(timeout = 2_000, exactly = 1) { transcodeRepo.stop("sess-9", "tok-9") }
        assertThat(vm.activeSessionId).isEqualTo("sess-p")
    }

    @Test
    fun `an audio item's session names are looked up for the hand-off`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val flac = directPlayFile().copy(container = "flac", video_codec = null, audio_codec = "flac")
        coEvery { itemRepo.getItem("track-1") } returns ItemDetail(
            id = "track-1", library_id = "lib", title = "Song", type = "track",
            parent_id = "album-1", index = 1, files = listOf(flac),
        )
        coEvery { itemRepo.getItem("album-1") } returns ItemDetail(
            id = "album-1", library_id = "lib", title = "Album", type = "album", parent_id = "artist-1",
            poster_path = "/artwork/album-1.jpg",
        )
        coEvery { itemRepo.getItem("artist-1") } returns
            ItemDetail(id = "artist-1", library_id = "lib", title = "Artist", type = "artist")
        coEvery { itemRepo.getChildren("album-1") } returns emptyList()

        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("track-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.nowPlaying)
            .isEqualTo(NowPlaying("Song", artist = "Artist", album = "Album", mediaId = "track-1"))
        // The album's cover, for a track without art of its own.
        assertThat(vm.uiState.value.parentPosterPath).isEqualTo("/artwork/album-1.jpg")
    }

    @Test
    fun `video looks up no session names`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())
        val vm = PlaybackViewModel(itemRepo, transcodeRepoMock(), prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", 0L, "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.nowPlaying).isNull()
    }

    // ── v2.6: optimized versions, stream limit, stacked movies ──────────────

    private fun optimizedDecision(sourceDecision: String? = "transcode") = PlaybackDecision(
        decision = "directPlay",
        file_id = "f2",
        reason = PlaybackDecision.REASON_OPTIMIZED_VERSION,
        optimized_version = tv.onscreen.android.data.model.OptimizedVersion(
            id = "ov1", stream_url = "/media/optimized/ov1", stream_token = "ov-tok",
        ),
        source_decision = sourceDecision,
    )

    private fun session(id: String = "s") =
        TranscodeSession(session_id = id, playlist_url = "/p.m3u8", token = "t", start_offset_sec = 0.0)

    @Test
    fun `an optimized version plays directly with its own token, no session`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns optimizedDecision()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 5_000L, serverUrl = "http://srv")
        advanceUntilIdle()

        val src = vm.uiState.value.source as PlaybackSource.DirectPlay
        assertThat(src.optimized).isTrue()
        assertThat(src.sideLoadsAllSubtitles).isTrue()
        assertThat(src.url).isEqualTo("http://srv/media/optimized/ov1")
        assertThat(src.startMs).isEqualTo(5_000L)
        assertThat(StreamTokenVault.tokenForTest(src.url)).isEqualTo("ov-tok")
        assertThat(vm.playsOptimized).isTrue()
        // Progress stays against the item and its own file.
        assertThat(vm.uiState.value.item?.id).isEqualTo("movie-1")
        assertThat(vm.uiState.value.file?.id).isEqualTo("f2")
        coVerify(exactly = 0) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) }
    }

    @Test
    fun `an optimized version without reason optimized_version is not played`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns
            optimizedDecision().copy(decision = "transcode", reason = null)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) } returns session()

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.Hls::class.java)
        assertThat(vm.playsOptimized).isFalse()
    }

    @Test
    fun `an optimized version that fails falls back once to the source's verdict`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns optimizedDecision("transcode")
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) } returns session()

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        // The fragment's direct-play error path.
        vm.fallbackFromDirectPlay(42_000L)
        advanceUntilIdle()

        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.Hls::class.java)
        assertThat(vm.playsOptimized).isFalse()
        coVerify(exactly = 1) {
            transcodeRepo.start("movie-1", 1080, 42_000L, "f2", false, null, any(), any())
        }

        // One-shot: the source's own failure doesn't start another session.
        vm.fallbackFromDirectPlay(43_000L)
        advanceUntilIdle()
        coVerify(exactly = 1) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) }
    }

    @Test
    fun `a source that plays nowhere is refused, not played locally, when the version fails`() = runTest(dispatcher) {
        // The local decision would direct play this H.264 MP4; the server
        // said the source itself is damaged / Dolby Vision.
        for ((sourceDecision, sentinel) in listOf(
            "damaged" to PlaybackViewModel.DAMAGED_SENTINEL,
            "unsupported" to "dolby_vision",
        )) {
            val itemRepo = itemRepo()
            val transcodeRepo = transcodeRepoMock(relaxed = true)
            coEvery { transcodeRepo.decide(any(), any()) } returns optimizedDecision(sourceDecision)
            coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())

            val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
            vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
            advanceUntilIdle()
            vm.fallbackFromDirectPlay(9_000L)
            advanceUntilIdle()

            assertThat(vm.uiState.value.error).isEqualTo(sentinel)
            // Still the version: the file itself never became the source.
            assertThat((vm.uiState.value.source as PlaybackSource.DirectPlay).optimized).isTrue()
            coVerify(exactly = 0) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) }
        }
        assertThat(PlaybackViewModel.sourceRefusal("transcode")).isNull()
        assertThat(PlaybackViewModel.sourceRefusal(null)).isNull()
    }

    @Test
    fun `a source that direct plays is played as the file when the version fails`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns optimizedDecision("directPlay")
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()
        vm.fallbackFromDirectPlay(9_000L)
        advanceUntilIdle()

        val src = vm.uiState.value.source as PlaybackSource.DirectPlay
        assertThat(src.optimized).isFalse()
        assertThat(src.url).isEqualTo("http://srv/media/files/f1.mp4")
        assertThat(src.startMs).isEqualTo(9_000L)
    }

    @Test
    fun `another audio track leaves the optimized version for the source with that track`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns optimizedDecision("transcode")
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) } returns session()

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()
        vm.fallbackFromOptimized(60_000L, audioStreamOrdinal = 2)
        advanceUntilIdle()

        coVerify(exactly = 1) {
            transcodeRepo.start("movie-1", 1080, 60_000L, "f2", false, 2, any(), any())
        }
    }

    @Test
    fun `too many streams on the decision shows the server's sentence and plays nothing`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } throws
            tv.onscreen.android.data.api.TooManyStreamsException("Stop one to watch here.")
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(directPlayFile())

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        val err = vm.uiState.value.error
        assertThat(tv.onscreen.android.data.api.StreamLimit.isSentinel(err)).isTrue()
        assertThat(tv.onscreen.android.data.api.StreamLimit.textOf(err!!)).isEqualTo("Stop one to watch here.")
        // No local fallback: nothing plays, nothing starts.
        assertThat(vm.uiState.value.source).isNull()
        coVerify(exactly = 0) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) }
    }

    @Test
    fun `too many streams on transcode start shows the server's sentence`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns PlaybackDecision("transcode")
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(transcodeFile())
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) } throws
            tv.onscreen.android.data.api.TooManyStreamsException("Limit reached.")

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        assertThat(vm.uiState.value.error).isEqualTo(tv.onscreen.android.data.api.StreamLimit.sentinel("Limit reached."))
        coVerify(exactly = 1) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) }
    }

    @Test
    fun `a stacked movie starts from its first part through the server, never direct`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true) // decide -> null: local decision
        val part2 = directPlayFile().copy(id = "cd2", part_index = 2, duration_ms = 3_000_000L)
        val part1 = directPlayFile().copy(id = "cd1", part_index = 1, duration_ms = 3_100_000L)
        coEvery { itemRepo.getItem("movie-1") } returns
            movieDetail(part2).copy(files = listOf(part2, part1), duration_ms = 6_100_000L)
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) } returns session()

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv")
        advanceUntilIdle()

        // h264/aac/mp4 would direct play on its own; a part never does.
        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.Hls::class.java)
        assertThat(vm.uiState.value.file?.id).isEqualTo("cd1")
        coVerify { transcodeRepo.decide("movie-1", "cd1") }
        coVerify(exactly = 1) {
            transcodeRepo.start("movie-1", 1080, 0L, "cd1", false, null, any(), any())
        }
    }

    @Test
    fun `a stacked movie the server remuxes stays a remux of the first part`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        coEvery { transcodeRepo.decide(any(), any()) } returns PlaybackDecision("directStream", file_id = "cd1")
        val part1 = transcodeFile().copy(id = "cd1", part_index = 1)
        val part2 = transcodeFile().copy(id = "cd2", part_index = 2)
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(part1).copy(files = listOf(part1, part2))
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any()) } returns session()

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        // The second part named: the movie still starts from the first.
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv", fileId = "cd2")
        advanceUntilIdle()

        coVerify(exactly = 1) {
            transcodeRepo.start("movie-1", 0, 0L, "cd1", true, null, any(), any())
        }
    }

    @Test
    fun `the picked version is the file played`() = runTest(dispatcher) {
        val itemRepo = itemRepo()
        val transcodeRepo = transcodeRepoMock()
        val cut = directPlayFile().copy(id = "dc", stream_url = "/media/files/dc.mp4", edition = "Director's Cut")
        coEvery { itemRepo.getItem("movie-1") } returns
            movieDetail(directPlayFile()).copy(files = listOf(directPlayFile(), cut))

        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), serverPrefs(), audiobooks())
        vm.prepare("movie-1", startMs = 0L, serverUrl = "http://srv", fileId = "dc")
        advanceUntilIdle()

        val src = vm.uiState.value.source as PlaybackSource.DirectPlay
        assertThat(src.url).isEqualTo("http://srv/media/files/dc.mp4")
        coVerify { transcodeRepo.decide("movie-1", "dc") }
    }

    // ── Image-based subtitles on a server session: OCR text, else burn-in ──

    /** A remux (the server's directStream) of a file with a PGS track at
     *  absolute index 3, OCR'd into the attached text file [textVersion]
     *  when there is one. */
    private fun pgsFile(textVersion: String? = null, imageBased: Boolean? = true) = ItemFile(
        id = "f3",
        stream_url = "/media/files/f3.mkv",
        container = "mkv",
        video_codec = "h264",
        audio_codec = "ac3",
        resolution_h = 1080,
        audio_streams = listOf(
            AudioStream(1, "ac3", 6, "en", "English"),
            AudioStream(2, "aac", 2, "es", "Spanish"),
        ),
        subtitle_streams = listOf(
            SubtitleStream(3, "hdmv_pgs_subtitle", "en", "English", false, image_based = imageBased, text_version_id = textVersion),
        ),
        external_subtitles = listOfNotNull(
            textVersion?.let { tv.onscreen.android.data.model.ExternalSubtitle(it, "en", url = "/media/external-subtitles/$it") },
        ),
    )

    /** A view model playing [file] through a remux opened at 60 s. */
    private suspend fun kotlinx.coroutines.test.TestScope.remuxing(
        file: ItemFile,
        transcodeRepo: TranscodeRepository,
        decision: String = "directStream",
    ): PlaybackViewModel {
        val itemRepo = itemRepo()
        coEvery { itemRepo.getItem("movie-1") } returns movieDetail(file)
        coEvery { transcodeRepo.decide(any(), any()) } returns PlaybackDecision(decision = decision, file_id = file.id)
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any(), any()) } returns
            TranscodeSession(session_id = "s1", playlist_url = "/p.m3u8", token = "t1", start_offset_sec = 60.0)
        val sp = serverPrefs()
        coEvery { sp.getAssetToken() } returns "as-24h"
        val vm = PlaybackViewModel(itemRepo, transcodeRepo, prefs(), watchLimitRepo(), sp, audiobooks())
        vm.prepare("movie-1", startMs = 60_000L, serverUrl = "http://srv")
        advanceUntilIdle()
        return vm
    }

    @Test
    fun `an image track with a text version selects it without a new session`() = runTest(dispatcher) {
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = remuxing(pgsFile(textVersion = "ocr-1"), transcodeRepo)

        assertThat(vm.imageSubtitles().single()).isEqualTo(
            ImageSubtitleOption(streamIndex = 3, label = tv.onscreen.android.i18n.UiText.Raw("English"), textTrackId = "sub:ext:ocr-1"),
        )
        assertThat(vm.pickImageSubtitle(3, currentPositionMs = 5_000L)).isEqualTo("sub:ext:ocr-1")
        advanceUntilIdle()

        // Only prepare()'s own session: the text version is already side-loaded.
        coVerify(exactly = 1) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any(), any()) }
        assertThat(vm.uiState.value.burnedSubtitleIndex).isNull()
    }

    @Test
    fun `an image track without a text version restarts the session burned in`() = runTest(dispatcher) {
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = remuxing(pgsFile(), transcodeRepo)
        assertThat(vm.imageSubtitles().single().textTrackId).isNull()

        // 5 s into a stream that opened at 60 s.
        assertThat(vm.pickImageSubtitle(3, currentPositionMs = 5_000L)).isNull()
        advanceUntilIdle()

        // A full re-encode (the remux's "auto" height becomes the file's),
        // at the current content position.
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1", height = 1080, positionMs = 65_000L, fileId = "f3", videoCopy = false,
                audioStreamIndex = null, supportsHevc = any(), supportsAv1 = any(), burnSubtitleStreamIndex = 3,
            )
        }
        assertThat(vm.uiState.value.burnedSubtitleIndex).isEqualTo(3)
    }

    @Test
    fun `Off while burned in goes back to the unburned session`() = runTest(dispatcher) {
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = remuxing(pgsFile(), transcodeRepo)
        vm.pickImageSubtitle(3, currentPositionMs = 5_000L)
        advanceUntilIdle()

        vm.clearBurnedSubtitle(currentPositionMs = 10_000L)
        advanceUntilIdle()

        // A remux again, without the burn.
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1", height = 0, positionMs = 70_000L, fileId = "f3", videoCopy = true,
                audioStreamIndex = null, supportsHevc = any(), supportsAv1 = any(), burnSubtitleStreamIndex = null,
            )
        }
        assertThat(vm.uiState.value.burnedSubtitleIndex).isNull()

        // Nothing burned in: Off starts nothing.
        vm.clearBurnedSubtitle(currentPositionMs = 12_000L)
        advanceUntilIdle()
        coVerify(exactly = 3) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any(), any()) }
    }

    @Test
    fun `an audio switch or a seek re-issue keeps the subtitle burned in`() = runTest(dispatcher) {
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = remuxing(pgsFile(), transcodeRepo)
        vm.pickImageSubtitle(3, currentPositionMs = 5_000L)
        advanceUntilIdle()

        vm.switchAudioStream(audioStreamOrdinal = 1, currentPositionMs = 1_000L)
        advanceUntilIdle()
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1", height = 1080, positionMs = 61_000L, fileId = "f3", videoCopy = false,
                audioStreamIndex = 1, supportsHevc = any(), supportsAv1 = any(), burnSubtitleStreamIndex = 3,
            )
        }

        vm.reissueAt(300_000L)
        advanceUntilIdle()
        coVerify(exactly = 1) {
            transcodeRepo.start(
                itemId = "movie-1", height = 1080, positionMs = 300_000L, fileId = "f3", videoCopy = false,
                audioStreamIndex = 1, supportsHevc = any(), supportsAv1 = any(), burnSubtitleStreamIndex = 3,
            )
        }
        assertThat(vm.uiState.value.burnedSubtitleIndex).isEqualTo(3)
    }

    @Test
    fun `a refused burn-in says why and keeps the stream playing`() = runTest(dispatcher) {
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = remuxing(pgsFile(), transcodeRepo)
        val playing = vm.uiState.value.source
        coEvery { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any(), 3) } throws
            retrofit2.HttpException(
                retrofit2.Response.error<Unit>(
                    400,
                    okhttp3.ResponseBody.create(
                        null,
                        """{"error":{"code":"BURN_IN_UNSUPPORTED","message":"stacked"}}""",
                    ),
                ),
            )

        vm.pickImageSubtitle(3, currentPositionMs = 5_000L)
        advanceUntilIdle()

        assertThat(vm.burnInFailure.value).isEqualTo(BurnInFailure.UNSUPPORTED)
        assertThat(vm.uiState.value.source).isSameInstanceAs(playing)
        assertThat(vm.uiState.value.burnedSubtitleIndex).isNull()
        assertThat(vm.uiState.value.error).isNull()
        coVerify(exactly = 0) { transcodeRepo.stop("s1", "t1") }
        vm.burnInFailureShown()
        assertThat(vm.burnInFailure.value).isNull()
    }

    @Test
    fun `the burn-in refusals map to their messages`() {
        fun http(code: Int, body: String) = retrofit2.HttpException(
            retrofit2.Response.error<Unit>(code, okhttp3.ResponseBody.create(null, body)),
        )
        fun err(code: String) = http(400, """{"error":{"code":"$code","message":"x"}}""")
        assertThat(PlaybackViewModel.burnInFailureOf(err("INVALID_SUBTITLE_STREAM"))).isEqualTo(BurnInFailure.UNAVAILABLE)
        assertThat(PlaybackViewModel.burnInFailureOf(err("SUBTITLE_NOT_IMAGE"))).isEqualTo(BurnInFailure.UNAVAILABLE)
        assertThat(PlaybackViewModel.burnInFailureOf(err("BURN_IN_UNSUPPORTED"))).isEqualTo(BurnInFailure.UNSUPPORTED)
        assertThat(PlaybackViewModel.burnInFailureOf(http(503, """{"error":{"code":"BURN_IN_UNAVAILABLE","message":"x"}}""")))
            .isEqualTo(BurnInFailure.SERVER)
        assertThat(PlaybackViewModel.burnInFailureOf(http(503, "{}"))).isEqualTo(BurnInFailure.FAILED)
        assertThat(PlaybackViewModel.burnInFailureOf(RuntimeException("offline"))).isEqualTo(BurnInFailure.FAILED)
    }

    @Test
    fun `direct play leaves image tracks to the player`() = runTest(dispatcher) {
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = remuxing(pgsFile(), transcodeRepo, decision = "directPlay")
        assertThat(vm.uiState.value.source).isInstanceOf(PlaybackSource.DirectPlay::class.java)

        // Not offered here (the container's track is), and never burned in.
        assertThat(vm.imageSubtitles()).isEmpty()
        assertThat(vm.pickImageSubtitle(3, currentPositionMs = 5_000L)).isNull()
        advanceUntilIdle()
        coVerify(exactly = 0) { transcodeRepo.start(any(), any(), any(), any(), any(), any(), any(), any(), any()) }
        // Nor side-loaded: the server can't serve a picture track as VTT.
        assertThat(vm.uiState.value.subtitleSources.map { it.trackId }).doesNotContain("sub:emb:3")
    }

    @Test
    fun `a server that doesn't mark image tracks gets no burn-in rows`() = runTest(dispatcher) {
        // An older server ignores burn_subtitle_stream_index: a "burned in"
        // pick would play without subtitles.
        val transcodeRepo = transcodeRepoMock(relaxed = true)
        val vm = remuxing(pgsFile(imageBased = null), transcodeRepo)
        assertThat(vm.imageSubtitles()).isEmpty()
        // Still judged by codec: never side-loaded.
        assertThat(vm.uiState.value.subtitleSources).isEmpty()
    }
}
