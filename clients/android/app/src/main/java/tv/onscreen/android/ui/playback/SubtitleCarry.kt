package tv.onscreen.android.ui.playback

import tv.onscreen.android.data.model.SubtitleStream

/**
 * The subtitle on screen, kept when a title moves between its file (direct
 * play) and a server session mid-play, as switching night mode does. The two
 * name the same track differently: the file's own tracks go by their place in
 * it ("ord:N"), a session's by their side-load id ("id:sub:emb:I"), and a
 * session shows a picture track only as its OCR'd text or burned in. Attached
 * files ("id:sub:ext:X"), "off" and null mean the same in both. Pure, JVM-
 * tested in SubtitleCarryTest. Keys as in PlaybackFragment.userSubtitleChoice.
 */
internal object SubtitleCarry {

    /** [choice] on a server session (or an optimized version, which has no
     *  tracks of its own either). One neither can show stays as it is, and
     *  matches no track there. */
    fun toSession(
        choice: String?,
        streams: List<SubtitleStream>,
        sources: List<SubtitleTrackSource>,
    ): String? {
        val stream = streamOf(choice, streams) ?: return choice
        val sideLoad = pictureOption(stream, streams, sources)?.textTrackId
            ?: sources.firstOrNull { it.embeddedIndex == stream.index }?.trackId
        return sideLoad?.let { "id:$it" } ?: choice
    }

    /** The picture track (its absolute index) a server session has to burn in
     *  to keep showing [choice]: it has no text version. Null for any other. */
    fun burnFor(choice: String?, streams: List<SubtitleStream>, sources: List<SubtitleTrackSource>): Int? {
        val stream = streamOf(choice, streams) ?: return null
        return pictureOption(stream, streams, sources)?.takeIf { it.textTrackId == null }?.streamIndex
    }

    /** [choice] in the file itself, coming from a session with [burnedIndex]
     *  burned in (which outranks the choice: it is what was on screen). */
    fun toFile(choice: String?, burnedIndex: Int?, streams: List<SubtitleStream>): String? {
        val index = burnedIndex ?: choice?.removePrefix(EMBEDDED)?.takeIf { it != choice }?.toIntOrNull()
        val ordinal = streams.indexOfFirst { it.index == index }
        return if (index == null || ordinal < 0) choice else "ord:$ordinal"
    }

    private fun streamOf(choice: String?, streams: List<SubtitleStream>): SubtitleStream? =
        choice?.takeIf { it.startsWith("ord:") }?.removePrefix("ord:")?.toIntOrNull()?.let { streams.getOrNull(it) }

    private fun pictureOption(
        stream: SubtitleStream,
        streams: List<SubtitleStream>,
        sources: List<SubtitleTrackSource>,
    ): ImageSubtitleOption? =
        PlaybackViewModel.imageSubtitleOptions(streams, sources).firstOrNull { it.streamIndex == stream.index }

    private const val EMBEDDED = "id:sub:emb:"
}
