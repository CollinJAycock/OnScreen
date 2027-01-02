package tv.onscreen.android.data.home

import java.io.IOException

/** A request for the box at home that wasn't sent, because the box isn't
 *  there. [message] is for the log. */
class NoBoxException(message: String) : IOException(message)
