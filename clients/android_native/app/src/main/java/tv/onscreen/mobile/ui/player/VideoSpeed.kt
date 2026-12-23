package tv.onscreen.mobile.ui.player

/**
 * The speed a video plays at (audiobooks have their own, per book:
 * AudiobookSpeed). The player changes it, with the pitch kept.
 *
 * A file played directly goes as fast as the viewer likes. A server session
 * is converted at about real time, so played faster than it was started for
 * it runs dry: it says how fast it can go ([PlaybackSource.Hls.maxSpeed]),
 * and a faster pick starts another one (PlayerViewModel.setVideoSpeed).
 */
object VideoSpeed {

    const val NORMAL = 1f

    /** What the speed picker lists for a video, slowest first. */
    val PRESETS: List<Float> = listOf(0.5f, 0.75f, 1f, 1.25f, 1.5f, 1.75f, 2f)

    /** The fastest [source] plays without running dry. */
    fun limitOf(source: PlaybackSource?): Float =
        (source as? PlaybackSource.Hls)?.maxSpeed ?: PRESETS.last()

    /** The fastest speed the picker lists that is no more than [limit] (which
     *  is never below normal). */
    fun fastestWithin(limit: Float): Float = PRESETS.last { it <= maxOf(limit, NORMAL) }

    /** How long before its end an episode offers the next one, in content
     *  time: the same [UP_NEXT_LEAD_MS] on the clock at any [speed]. */
    fun upNextLeadMs(speed: Float): Long = (UP_NEXT_LEAD_MS * speed).toLong()

    private const val UP_NEXT_LEAD_MS = 25_000L
}

/**
 * Carries the speed into the next episode. That opens a new player screen
 * with a new ViewModel, where a speed otherwise starts at normal again; the
 * outgoing screen parks it here under the episode it opens. Consumed once,
 * and only within [TTL_MS], so an episode opened by hand later starts at
 * normal speed.
 */
object VideoSpeedCarry {

    private const val TTL_MS = 10_000L

    private class Carried(val itemId: String, val speed: Float, val atMs: Long)

    private var carried: Carried? = null

    @Synchronized
    fun put(itemId: String, speed: Float, nowMs: Long) {
        carried = Carried(itemId, speed, nowMs)
    }

    /** The speed handed to [itemId], else normal. One-shot. */
    @Synchronized
    fun take(itemId: String, nowMs: Long): Float {
        val c = carried?.takeIf { it.itemId == itemId } ?: return VideoSpeed.NORMAL
        carried = null
        return if (nowMs - c.atMs in 0..TTL_MS) c.speed else VideoSpeed.NORMAL
    }
}
