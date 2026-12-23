package tv.onscreen.mobile.data.model

import com.google.common.truth.Truth.assertThat
import com.squareup.moshi.Moshi
import org.junit.Test

/**
 * Night mode and video speed on the play decision and the transcode start
 * (v3.3). Each is left out when it isn't used, so an older server gets the
 * request it always got, and is null when an older server leaves it out.
 */
class NightModeSpeedFieldsTest {

    private val moshi = Moshi.Builder().build()

    private inline fun <reified T> parse(json: String): T = moshi.adapter(T::class.java).fromJson(json)!!
    private inline fun <reified T> write(value: T): String = moshi.adapter(T::class.java).toJson(value)

    @Test
    fun `a request with neither feature is what it was before them`() {
        assertThat(write(PlaybackDecisionRequest(file_id = "f"))).isEqualTo("""{"file_id":"f"}""")
        assertThat(write(TranscodeRequest(file_id = "f", height = 0, position_ms = 5)))
            .isEqualTo("""{"file_id":"f","height":0,"position_ms":5,"video_copy":false,"supports_hevc":false}""")
    }

    @Test
    fun `night mode and a raised speed go out as the server reads them`() {
        assertThat(write(PlaybackDecisionRequest(file_id = "f", night_mode = true)))
            .isEqualTo("""{"file_id":"f","night_mode":true}""")
        val start = write(TranscodeRequest(height = 0, position_ms = 5, night_mode = true, playback_rate = 1.75f))
        assertThat(start).contains(""""night_mode":true""")
        assertThat(start).contains(""""playback_rate":1.75""")
    }

    @Test
    fun `the answers' echoes decode, and are null from an older server`() {
        assertThat(parse<PlaybackDecision>("""{"decision":"directStream","night_mode":true}""").night_mode).isTrue()
        assertThat(parse<PlaybackDecision>("""{"decision":"directPlay"}""").night_mode).isNull()

        val s = parse<TranscodeSession>(
            """{"session_id":"s","playlist_url":"/p","token":"t","night_mode":true,"playback_rate":1.5}""",
        )
        assertThat(s.night_mode).isTrue()
        assertThat(s.playback_rate).isEqualTo(1.5f)

        val old = parse<TranscodeSession>("""{"session_id":"s","playlist_url":"/p","token":"t"}""")
        assertThat(old.night_mode).isNull()
        assertThat(old.playback_rate).isNull()
    }
}
