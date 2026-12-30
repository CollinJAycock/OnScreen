package tv.onscreen.android.data

import android.net.Uri
import com.google.common.truth.Truth.assertThat
import io.mockk.every
import io.mockk.mockkStatic
import io.mockk.unmockkStatic
import org.junit.After
import org.junit.Test

class ArtworkUrlTest {

    @After
    fun tearDown() = unmockkStatic(Uri::class)

    /** android.net.Uri is a stub in JVM tests: let what it encodes through. */
    private fun passThroughUriEncode() {
        mockkStatic(Uri::class)
        every { Uri.encode(any<String>()) } answers { firstArg() }
    }

    @Test
    fun `artworkUrl has the version, so that a replaced picture has another address`() {
        passThroughUriEncode()
        assertThat(artworkUrl("http://srv", "Film/poster.jpg", 300, 1767000000000L))
            .isEqualTo("http://srv/artwork/Film/poster.jpg?w=300&v=1767000000000")
        // As a library listing has it.
        assertThat(artworkUrl("http://srv", "Film/poster.jpg", version = "1767000000000"))
            .isEqualTo("http://srv/artwork/Film/poster.jpg?w=500&v=1767000000000")
    }

    @Test
    fun `artworkUrl has no version if the server gave none`() {
        passThroughUriEncode()
        for (none in listOf(null, 0L, "")) {
            assertThat(artworkUrl("http://srv", "Film/poster.jpg", 300, none))
                .isEqualTo("http://srv/artwork/Film/poster.jpg?w=300")
        }
    }

    @Test
    fun `normaliseScheme lowercases capital Https`() {
        assertThat(normaliseScheme("Https://example.com"))
            .isEqualTo("https://example.com")
    }

    @Test
    fun `normaliseScheme lowercases all-caps HTTPS`() {
        assertThat(normaliseScheme("HTTPS://example.com"))
            .isEqualTo("https://example.com")
    }

    @Test
    fun `normaliseScheme is a pass-through for already-lowercase https`() {
        assertThat(normaliseScheme("https://example.com"))
            .isEqualTo("https://example.com")
    }

    @Test
    fun `normaliseScheme handles plain http`() {
        assertThat(normaliseScheme("Http://192.168.1.50:7070"))
            .isEqualTo("http://192.168.1.50:7070")
    }

    @Test
    fun `normaliseScheme preserves path + query case`() {
        // Only the scheme should change; everything after the :// is left alone.
        assertThat(normaliseScheme("HTTPS://Example.COM/PATH/Foo?Q=Bar"))
            .isEqualTo("https://Example.COM/PATH/Foo?Q=Bar")
    }

    @Test
    fun `normaliseScheme passes-through inputs without scheme`() {
        assertThat(normaliseScheme("example.com")).isEqualTo("example.com")
        assertThat(normaliseScheme("")).isEqualTo("")
    }

    // How a path is encoded is covered by the instrumented suite: the
    // helper calls android.net.Uri.encode, which isn't available in the
    // pure-JVM unit suite.
}
