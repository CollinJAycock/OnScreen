package tv.onscreen.android.playback

import tv.onscreen.android.data.model.ItemFile

/**
 * Playback speed for video: what the picker offers and which items get it.
 * Pure (no Android types), JVM-tested in VideoSpeedTest. The label is
 * [AudiobookSpeed.label]'s and Media3's PlaybackParameters(speed) keeps the
 * pitch, as for a book.
 *
 * Unlike a book's speed it is saved nowhere: it holds for the title playing,
 * carries into the next episode, and is gone when the player closes.
 */
object VideoSpeed {

    const val NORMAL = 1f

    /** What the speed picker lists, slowest first. */
    val PRESETS: List<Float> = listOf(0.5f, 0.75f, 1f, 1.25f, 1.5f, 1.75f, 2f)

    /** Whether [file] of an item of [type] is a video the viewer can speed up. */
    fun appliesTo(type: String?, file: ItemFile?): Boolean = AudioItemTypes.isVideo(type, file)

    /** Index of the preset [speed] is at, or -1. */
    fun presetIndex(speed: Float): Int = PRESETS.indexOfFirst { AudiobookSpeed.same(it, speed) }

    /** Whether a stream the server converts for [maxRate] keeps up with
     *  [speed]. Any stream keeps up with normal speed and slower. */
    fun keepsUp(speed: Float, maxRate: Float): Boolean =
        speed <= maxOf(maxRate, NORMAL) || AudiobookSpeed.same(speed, maxRate)
}
