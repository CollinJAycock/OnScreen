package tv.onscreen.android.data.home

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.os.SystemClock
import android.util.Log
import dagger.hilt.android.qualifiers.ApplicationContext
import javax.inject.Inject
import javax.inject.Singleton

/** The network this device is on, as far as finding the box at home goes. */
@Singleton
open class HomeNetwork @Inject constructor(@ApplicationContext context: Context) {
    private val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager

    /** Which network the device is on; null: none. One without internet
     *  counts: the box is reached over it all the same. The same Wi-Fi is
     *  another one each time the device joins it. */
    open fun current(): Long? = if (cm == null) 0L else cm.activeNetwork?.networkHandle

    /** How long the device has been asleep since it was switched on. */
    open fun slept(): Long = SystemClock.elapsedRealtime() - SystemClock.uptimeMillis()

    /** False on mobile data alone, where nothing at home can be reached. */
    open fun mayBeHome(): Boolean {
        val caps = cm?.activeNetwork?.let(cm::getNetworkCapabilities) ?: return true
        return !caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) ||
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) ||
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) ||
            caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
    }

    /** Calls [changed] whenever the device goes to another network, or has
     *  none. For as long as the process lives. */
    open fun watch(changed: () -> Unit) {
        val cm = cm ?: return
        var last = cm.activeNetwork
        try {
            cm.registerDefaultNetworkCallback(object : ConnectivityManager.NetworkCallback() {
                // The first call comes at once, for the network it is on now.
                override fun onAvailable(network: Network) {
                    if (network == last) return
                    last = network
                    changed()
                }

                override fun onLost(network: Network) {
                    last = null
                    changed()
                }
            })
        } catch (e: RuntimeException) {
            // Too many callbacks, or a device without the service: the app
            // still finds out when a server doesn't answer.
            Log.w("HomeNetwork", "can't watch the network", e)
        }
    }
}
