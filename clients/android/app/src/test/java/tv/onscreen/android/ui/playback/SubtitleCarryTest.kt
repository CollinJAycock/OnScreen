package tv.onscreen.android.ui.playback

import com.google.common.truth.Truth.assertThat
import org.junit.Test
import tv.onscreen.android.data.model.SubtitleStream
import tv.onscreen.android.i18n.UiText

/** A subtitle keeps showing when the title moves between its file and a
 *  server session. */
class SubtitleCarryTest {

    private val streams = listOf(
        SubtitleStream(3, "subrip", "en", "English", false),
        SubtitleStream(4, "subrip", "en", "English SDH", false, sdh = true),
        SubtitleStream(5, "hdmv_pgs_subtitle", "fr", "French", false, image_based = true, text_version_id = "ocr"),
        SubtitleStream(6, "hdmv_pgs_subtitle", "de", "German", false, image_based = true),
    )

    private fun source(id: String, index: Int? = null) =
        SubtitleTrackSource("http://srv/$id", "en", UiText.Raw(id), forced = false, trackId = id, embeddedIndex = index)

    private val sources = listOf(
        source("sub:emb:3", 3), source("sub:emb:4", 4), source("sub:ext:ocr"), source("sub:ext:mine"),
    )

    @Test
    fun `the file's text track becomes the session's side-load of it, and back`() {
        assertThat(SubtitleCarry.toSession("ord:1", streams, sources)).isEqualTo("id:sub:emb:4")
        assertThat(SubtitleCarry.burnFor("ord:1", streams, sources)).isNull()
        assertThat(SubtitleCarry.toFile("id:sub:emb:4", null, streams)).isEqualTo("ord:1")
    }

    @Test
    fun `a picture track shows as its text version, or burned in without one`() {
        assertThat(SubtitleCarry.toSession("ord:2", streams, sources)).isEqualTo("id:sub:ext:ocr")
        assertThat(SubtitleCarry.burnFor("ord:2", streams, sources)).isNull()
        assertThat(SubtitleCarry.burnFor("ord:3", streams, sources)).isEqualTo(6)
        // Back in the file, the player draws it itself.
        assertThat(SubtitleCarry.toFile("off", 6, streams)).isEqualTo("ord:3")
        assertThat(SubtitleCarry.toFile(null, 6, streams)).isEqualTo("ord:3")
    }

    @Test
    fun `off, attached files and no choice stay what they are`() {
        listOf("off", "id:sub:ext:mine", null).forEach { choice ->
            assertThat(SubtitleCarry.toSession(choice, streams, sources)).isEqualTo(choice)
            assertThat(SubtitleCarry.toFile(choice, null, streams)).isEqualTo(choice)
            assertThat(SubtitleCarry.burnFor(choice, streams, sources)).isNull()
        }
    }

    @Test
    fun `a track that isn't there is left as it is`() {
        assertThat(SubtitleCarry.toSession("ord:9", streams, sources)).isEqualTo("ord:9")
        assertThat(SubtitleCarry.toSession("ord:0", streams, emptyList())).isEqualTo("ord:0")
        assertThat(SubtitleCarry.toFile("id:sub:emb:9", null, streams)).isEqualTo("id:sub:emb:9")
    }
}
