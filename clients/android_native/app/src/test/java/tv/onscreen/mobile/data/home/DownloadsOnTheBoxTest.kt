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
import tv.onscreen.mobile.data.repository.TranscodeRepository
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
            file_id = "7e4c44d8-1a17-4293-b2da-9233a9b74d28", item_id = "film", item_title = "Film", item_type = "movie",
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

        get("/api/v1/items/film")
        get("/api/v1/items/film/progress")
        get("/trickplay/film/index.vtt")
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
        val session = transcodes.startFor("film", TranscodeRequest(height = 720, position_ms = 0), "chromecast")
        transcodes.stop(session.session_id, session.token)
        // One of the box's own, which ends there.
        val other = transcodes.start("other", height = 720, positionMs = 0)
        transcodes.stop(other.session_id, other.token)
        assertThat(calls.map { it.substringBefore(" Bearer") }).containsExactly(
            "POST $MAIN/api/v1/items/film/transcode", "DELETE $MAIN/api/v1/transcode/sessions/${session.session_id}",
            "POST $BOX/api/v1/items/other/transcode", "DELETE $BOX/api/v1/transcode/sessions/${other.session_id}",
        ).inOrder()
    }

    @Test
    fun `also what comes with it, an album and its other tracks`() = withRig {
        downloaded()
        repository().learn()
        prefs.useBox(BOX)
        val items = ItemServers(prefs, store())
        items.cameWith("film", listOf("album"))
        items.cameWith("album", listOf("film", "next"))
        items.cameWith("other", listOf("not this one"))
        assertThat(items.of("next").origin).isEqualTo(MAIN)
        assertThat(items.of("next").assetToken).isEqualTo("asset-main-1")
        assertThat(items.of("not this one").origin).isEqualTo(BOX)
        // On the main server everything is there, as ever.
        prefs.useMain()
        assertThat(items.of("not this one").origin).isEqualTo(MAIN)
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
}
