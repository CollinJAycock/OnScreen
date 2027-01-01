package tv.onscreen.mobile.data.home

import android.content.Context
import com.google.common.truth.Truth.assertThat
import com.squareup.moshi.Moshi
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.flow.first
import org.junit.Test
import tv.onscreen.mobile.data.api.AuthInterceptor
import tv.onscreen.mobile.data.downloads.DownloadEntry
import tv.onscreen.mobile.data.downloads.DownloadOwner
import tv.onscreen.mobile.data.downloads.DownloadStatus
import tv.onscreen.mobile.data.downloads.DownloadStore
import tv.onscreen.mobile.data.model.TranscodeRequest
import tv.onscreen.mobile.data.repository.ItemRepository
import tv.onscreen.mobile.data.repository.TranscodeRepository
import java.io.IOException
import java.nio.file.Files

/** Downloads are the main server's, and stay so while the box at home is in
 *  use: they play, and what is said about them goes to the main server. */
class DownloadsOnTheBoxTest {

    private val dir = Files.createTempDirectory("downloads-test").toFile()

    /** As the app finds it when it starts: nobody has read the manifest. */
    private fun store() = DownloadStore(
        mockk<Context>(relaxed = true) { every { filesDir } returns dir }, Moshi.Builder().build(),
    )

    private suspend fun downloaded() = store().upsert(
        DownloadEntry(
            file_id = "7e4c44d8-1a17-4293-b2da-9233a9b74d28", item_id = FILM, item_title = "Film", item_type = "movie",
            container = "mp4", size_bytes = 1, downloaded_bytes = 1, status = DownloadStatus.COMPLETED,
        ),
    )

    @Test
    fun `what is said about a download goes to the main server`() = withRig {
        downloaded()
        repository().learn()
        prefs.useBox(BOX)
        items = ItemServers(prefs, store())
        auth.invalidateCache()
        calls.clear()

        get("/api/v1/items/$FILM")
        get("/api/v1/items/$FILM/progress")
        get("/trickplay/$FILM/index.vtt")
        get("/api/v1/downloads/job-1")
        val main = calls.toList()
        calls.clear()
        get("/api/v1/items/other/progress")
        get("/api/v1/items")
        get("/api/v1/hub")

        assertThat(main).hasSize(4)
        assertThat(main.all { MAIN in it && it.endsWith("Bearer ${atMain.access()}") }).isTrue()
        assertThat(calls).hasSize(3)
        assertThat(calls.all { BOX in it && it.endsWith("Bearer ${atBox.access()}") }).isTrue()
    }

    @Test
    fun `a conversion of one for a Chromecast starts and ends on the main server`() = withRig {
        downloaded()
        repository().learn()
        prefs.useBox(BOX)
        items = ItemServers(prefs, store())
        auth.invalidateCache()
        calls.clear()
        val transcodes = TranscodeRepository(api, items)
        val session = transcodes.startFor(FILM, TranscodeRequest(height = 720, position_ms = 0), "chromecast")
        transcodes.stop(session.session_id, session.token)
        // One of the box's own, which ends there.
        val other = transcodes.start("other", height = 720, positionMs = 0)
        transcodes.stop(other.session_id, other.token)
        assertThat(calls.map { it.substringBefore(" Bearer") }).containsExactly(
            "POST $MAIN/api/v1/items/$FILM/transcode", "DELETE $MAIN/api/v1/transcode/sessions/${session.session_id}",
            "POST $BOX/api/v1/items/other/transcode", "DELETE $BOX/api/v1/transcode/sessions/${other.session_id}",
        ).inOrder()
    }

    @Test
    fun `also what comes with it, an album and its other tracks`() = withRig {
        downloaded()
        repository().learn()
        prefs.useBox(BOX)
        val items = ItemServers(prefs, store())
        items.cameWith(FILM, listOf(ALBUM))
        items.cameWith(ALBUM, listOf(FILM, NEXT))
        items.cameWith(OTHER, listOf(THE_BOXS))
        assertThat(items.of(NEXT).origin).isEqualTo(MAIN)
        assertThat(items.of(NEXT).assetToken).isEqualTo("asset-main-1")
        assertThat(items.of(THE_BOXS).origin).isEqualTo(BOX)
        // Of a title that nobody has asked about, the one in use.
        assertThat(items.of(UNKNOWN).origin).isEqualTo(BOX)
        prefs.useMain()
        assertThat(items.of(UNKNOWN).origin).isEqualTo(MAIN)
        assertThat(items.of(NEXT).origin).isEqualTo(MAIN)
    }

    @Test
    fun `an album of which one track is on the phone plays on when the app changes to the box`() = withRig {
        downloaded()
        repository().learn()
        items = ItemServers(prefs, store())
        val library = ItemRepository(api, items)
        // On the main server: the album is opened, and becomes the queue.
        children = """[{"id":"$FILM","title":"1","type":"track"},{"id":"$NEXT","title":"2","type":"track"}]"""
        assertThat(library.getChildren(ALBUM).map { it.id }).containsExactly(FILM, NEXT)
        items.queued(listOf(FILM, NEXT, UNKNOWN)) // the last one from a search, say
        assertThat(items.playsWithout(FILM)).isTrue()
        assertThat(items.playsWithout(NEXT)).isFalse()

        // Home, under the downloaded track.
        prefs.useBox(BOX)
        auth.invalidateCache()
        calls.clear()
        for (id in listOf(NEXT, UNKNOWN)) {
            assertThat(items.playsWithout(id)).isTrue()
            get("/api/v1/items/$id")
            get("/api/v1/items/$id/progress")
        }
        assertThat(calls).hasSize(4)
        assertThat(calls.all { it.startsWith("GET $MAIN/") }).isTrue()
        // Paused there, it stays when the app is back on the main server; what
        // is the box's doesn't.
        items.cameWith(OTHER, listOf(THE_BOXS))
        prefs.useMain()
        assertThat(items.playsOn(NEXT)).isTrue()
        assertThat(items.playsOn(FILM)).isTrue()
        assertThat(items.playsOn(THE_BOXS)).isFalse()
    }

    // ── A download that is opened from the page of the box ──────────────────

    /** On the box, whose page of [FILM] is [THE_BOXS]. */
    private suspend fun HomeRig.openedOnTheBox(): ItemRepository {
        downloaded()
        polls = 1
        repository().learn()
        prefs.useBox(BOX)
        auth.invalidateCache()
        items = ItemServers(prefs, store())
        items.sameOnBox(mainId = FILM, boxId = THE_BOXS)
        calls.clear()
        return ItemRepository(api, items).also { it.clock = { now } }
    }

    private var now = 0L

    /** Out of reach, and no connection is left. */
    private fun HomeRig.boxGoes() {
        boxUp = false
        client.connectionPool.evictAll()
    }

    private val HomeRig.progress get() = calls.filter { "/progress" in it }.map { it.substringBefore(" Bearer") }

    @Test
    fun `the box hears where it is, and nobody else`() = withRig {
        val library = openedOnTheBox()
        library.updateProgress(FILM, 20_000, 100_000, "playing", "directPlay")
        library.reportProgressDetached(FILM, 25_000, 100_000, "stopped")
        assertThat(library.placeOnBox(FILM)).isNotNull() // it waits for that one
        assertThat(progress).containsExactly(
            "PUT $BOX/api/v1/items/$THE_BOXS/progress", "PUT $BOX/api/v1/items/$THE_BOXS/progress",
        )
        assertThat(sent["/api/v1/items/$THE_BOXS/progress"])
            .isEqualTo("""{"view_offset_ms":25000,"duration_ms":100000,"state":"stopped"}""")
        // Something else that the main server plays there: its own.
        items.isOn(Slot.MAIN, NEXT)
        library.updateProgress(NEXT, 1, 2, "playing")
        assertThat(progress.last()).isEqualTo("PUT $MAIN/api/v1/items/$NEXT/progress")
    }

    @Test
    fun `the main server when the box isn't there`() = withRig {
        val library = openedOnTheBox()
        boxGoes()
        library.updateProgress(FILM, 20_000, 100_000, "playing")
        assertThat(progress).containsExactly("PUT $MAIN/api/v1/items/$FILM/progress")
        // Nor among its titles.
        boxUp = true
        calls.clear()
        whileAnswering = { path -> insteadOfBox = if (THE_BOXS in path) error(404) else null }
        library.updateProgress(FILM, 30_000, 100_000, "playing")
        assertThat(progress).containsExactly(
            "PUT $BOX/api/v1/items/$THE_BOXS/progress", "PUT $MAIN/api/v1/items/$FILM/progress",
        ).inOrder()
        // And when the app has left it.
        insteadOfBox = null
        prefs.useMain()
        calls.clear()
        library.updateProgress(FILM, 40_000, 100_000, "playing")
        assertThat(progress).containsExactly("PUT $MAIN/api/v1/items/$FILM/progress")
    }

    @Test
    fun `never both, when nobody knows whether the box has heard it`() = withRig {
        val library = openedOnTheBox()
        box = Gone.HANGS // it took the report, and never answers
        val told = runCatching { library.updateProgress(FILM, 20_000, 100_000, "stopped") }
        assertThat(told.exceptionOrNull()).isInstanceOf(IOException::class.java)
        assertThat(unanswered.single { "/progress" in it }).startsWith("PUT $BOX/")
        assertThat(calls.none { "/progress" in it }).isTrue()
    }

    @Test
    fun `it goes on where it was stopped a moment ago, whoever has heard of that`() = withRig {
        val library = openedOnTheBox()
        boxItem = """{"id":"$THE_BOXS","library_id":"","title":"x","type":"movie","view_offset_ms":5000}"""
        assertThat(library.placeOnBox(FILM)).isEqualTo(5_000L)
        assertThat(library.placeOnBox(NEXT)).isNull() // no such download

        // Told to the main server, as the box wasn't there. It takes a while
        // until the box knows.
        boxGoes()
        library.reportProgressDetached(FILM, 60_000, 100_000, "stopped")
        assertThat(library.placeOnBox(FILM)).isEqualTo(60_000L)
        boxUp = true
        assertThat(library.placeOnBox(FILM)).isEqualTo(60_000L)
        now += 61_000
        assertThat(library.placeOnBox(FILM)).isEqualTo(5_000L)

        // To nobody: until somebody knows better.
        boxGoes()
        mainUp = false
        library.reportProgressDetached(FILM, 70_000, 100_000, "stopped")
        assertThat(library.placeOnBox(FILM)).isEqualTo(70_000L)
        now += 1_000_000
        boxUp = true
        assertThat(library.placeOnBox(FILM)).isEqualTo(70_000L)
        // At the end, from the start.
        library.reportProgressDetached(FILM, 95_000, 100_000, "stopped")
        assertThat(library.placeOnBox(FILM)).isEqualTo(5_000L) // it has heard it, and knows best
        boxGoes()
        assertThat(library.placeOnBox(FILM)).isEqualTo(0L)
    }

    @Test
    fun `they stay the same person's`() = withRig {
        val owner = DownloadOwner.of(prefs.getServerUrl(), prefs.getUserId())!!
        repository().learn()
        prefs.useBox(BOX)
        val main = prefs.servers().main
        assertThat(DownloadOwner.of(main.url, main.userId)!!.matches(owner)).isTrue()
        // What the box's address would make of it: somebody else's, erased at
        // the next sign-in. So nobody may ask for that.
        assertThat(DownloadOwner.of(prefs.getServerUrl(), prefs.getUserId())!!.matches(owner)).isFalse()
    }

    @Test
    fun `the main server's refusal while on the box locks them for the one who had them there`() = withRig {
        repository().learn()
        prefs.useBox(BOX)
        atMain.dead = true
        refresher.renew(Slot.MAIN, atMain.access())
        assertThat(signedOut.single().url).isEqualTo(MAIN)
        assertThat(signedOut.single().userId).isEqualTo("anna")
        assertThat(prefs.isLoggedIn.first()).isFalse()
    }

    private companion object {
        const val FILM = "a66c7bbd-c756-4ed8-96f4-245bd83c368d"
        const val ALBUM = "0a6c7bbd-c756-4ed8-96f4-245bd83c368d"
        const val NEXT = "1a6c7bbd-c756-4ed8-96f4-245bd83c368d"
        const val OTHER = "2a6c7bbd-c756-8ed8-96f4-245bd83c368d"
        const val THE_BOXS = "dd96ccf9-a3b6-8866-a11e-67caf475cd09"
        const val UNKNOWN = "3a6c7bbd-c756-4ed8-96f4-245bd83c368d"
    }
}
