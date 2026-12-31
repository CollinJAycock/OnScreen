package tv.onscreen.android.data.home

import android.net.Uri
import androidx.media3.common.util.UnstableApi
import androidx.media3.datasource.DataSource
import androidx.media3.datasource.DataSpec
import androidx.media3.datasource.TransferListener
import androidx.media3.datasource.okhttp.OkHttpDataSource
import okhttp3.Call

/**
 * The player's requests. The [usual] source makes them, but for those to the
 * box at home while that is reached over another network than the default one:
 * the player's own HTTP stack can't be told which network to take, so OkHttp
 * makes those ([over], with [HomeSockets]). Decided for each request: the Wi-Fi
 * can lose the internet in the middle of a film.
 */
@UnstableApi
class HomeDataSource private constructor(
    private val usual: DataSource.Factory,
    private val userAgent: String?,
) : DataSource {
    /** [userAgent] is the one of the [usual] source; null: the device's. */
    class Factory(private val usual: DataSource.Factory, private val userAgent: String?) : DataSource.Factory {
        override fun createDataSource(): DataSource = HomeDataSource(usual, userAgent)
    }

    private val listeners = ArrayList<TransferListener>()
    private var source: DataSource? = null

    override fun addTransferListener(transferListener: TransferListener) {
        listeners += transferListener
        source?.addTransferListener(transferListener)
    }

    override fun open(dataSpec: DataSpec): Long {
        val client = over(dataSpec.uri.toString())
        val next = if (client == null) {
            usual.createDataSource()
        } else {
            OkHttpDataSource.Factory(client)
                .setUserAgent(userAgent ?: System.getProperty("http.agent"))
                .createDataSource()
        }
        listeners.forEach(next::addTransferListener)
        source = next // also when it can't be opened: it is closed all the same
        return next.open(dataSpec)
    }

    override fun read(buffer: ByteArray, offset: Int, length: Int): Int =
        checkNotNull(source) { "not open" }.read(buffer, offset, length)

    override fun getUri(): Uri? = source?.uri

    override fun getResponseHeaders(): Map<String, List<String>> = source?.responseHeaders.orEmpty()

    override fun close() {
        source?.close()
        source = null
    }

    companion object {
        /** The client for a request to this url; null: the usual source. Set by
         *  ServerSwitch. */
        @Volatile
        var over: (String) -> Call.Factory? = { null }
    }
}
