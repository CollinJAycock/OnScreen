package tv.onscreen.android.data.api

import okhttp3.HttpUrl
import tv.onscreen.android.data.home.Slot

/**
 * What the network stack asks about the two servers (the main one and the box
 * at home), and tells. ServerSwitch is the real one; without it there is only
 * the main server.
 */
interface ServerGate {
    /** Returns once it is decided which server is in use. Only the first call
     *  since the app started can take time, and only when there is a box. */
    suspend fun settle() {}

    /** Whether the box has proven itself at [origin] on the network that this
     *  device is on now. Until then nothing is sent there: somebody else's
     *  device can have the same address elsewhere. [lastWord]: the end of a
     *  film is told only once, so it asks again even when the box has just
     *  given no answer. */
    suspend fun boxIsAt(origin: String?, lastWord: Boolean = false): Boolean = true

    /** Whether [url] is one of the box, but none that it can be sent to: it
     *  has another address by now, or the app has forgotten it. */
    fun isOldBox(url: HttpUrl): Boolean = false

    /** [slot] gave no answer at all. */
    fun silent(slot: Slot) {}

    /** A request to the box at [origin] is on its way; to be called when that is over, with
     *  whether there was an answer. A box that lost its power refuses nothing:
     *  it just never answers, and the client's own timeouts are long. */
    fun awaitBox(origin: String?): (answered: Boolean) -> Unit = {}

    /** The box refused to renew the sign-in with [refreshToken] (null: there
     *  is none to renew). */
    fun refusedByBox(refreshToken: String?) {}

    companion object {
        val NONE: ServerGate = object : ServerGate {}
    }
}
