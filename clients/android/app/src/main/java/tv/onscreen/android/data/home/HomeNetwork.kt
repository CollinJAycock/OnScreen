package tv.onscreen.android.data.home

import android.content.Context
import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.os.SystemClock
import android.util.Log
import dagger.hilt.android.qualifiers.ApplicationContext
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.net.SocketAddress
import java.util.concurrent.ConcurrentHashMap
import javax.inject.Inject
import javax.inject.Singleton
import javax.net.SocketFactory

/**
 * A way from this device into a home: over [network] or, when that is null,
 * the way everything else goes too. [id] is the network's: the same Wi-Fi is
 * another one each time the device joins it.
 */
data class Way(val id: Long, val network: Network? = null)

/** What the device is on: the [default] network, and every Wi-Fi and cable
 *  ([local]), with internet or without. */
data class Nets(val default: Long?, val local: Set<Long> = emptySet()) {
    val none get() = default == null && local.isEmpty()
}

/**
 * The networks this device is on, as far as the box at home goes.
 *
 * Android sends everything over one of them, the default one. When the Wi-Fi
 * at home has lost the internet and the device has mobile data, that is the
 * mobile network, although the Wi-Fi is still connected; and an address in the
 * home leads nowhere there. That is the very case the box is for. So the app
 * looks for the box over the Wi-Fi (or a cable) itself, and what it sends to
 * the box goes that way too ([HomeSockets]), while the main server is still
 * reached over the default network.
 */
@Singleton
open class HomeNetwork @Inject constructor(@ApplicationContext context: Context) {
    private val cm = context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager

    /** What goes to [address] and [port] takes [network]. */
    class Route(private val address: InetAddress, private val port: Int, private val network: Network) {
        fun leadsTo(endpoint: SocketAddress): Boolean =
            endpoint is InetSocketAddress && endpoint.port == port && endpoint.address == address

        /** Before [socket] is connected. */
        fun take(socket: Socket) = network.bindSocket(socket)
    }

    /** How the box is reached; null: like everything else. */
    @Volatile
    var route: Route? = null
        private set

    /** Which networks the device is on now. All of them, because the default
     *  one can be a VPN: that stays the same when the Wi-Fi under it is
     *  another one, in another place. */
    open fun now(): Nets =
        if (cm == null) Nets(0L) else Nets(cm.activeNetwork?.networkHandle, locals().mapTo(HashSet()) { it.networkHandle })

    /** The ways over which the box can be, see [waysHome]. */
    open fun ways(): List<Way> {
        val cm = cm ?: return listOf(Way(0L))
        val default = cm.activeNetwork
        return waysHome(
            default = default?.networkHandle,
            mobileOnly = default?.let(cm::getNetworkCapabilities).isMobileOnly(),
            local = locals().map { Way(it.networkHandle, it) },
        )
    }

    /** From now on what goes to [place], the box, takes the way there. */
    open fun goOver(place: Place) {
        val network = place.way.network
        val url = place.address.toHttpUrlOrNull()
        route = if (network == null || url == null) {
            null
        } else {
            // The host is an IP address (HomeProof), so nothing is looked up.
            Route(InetAddress.getByName(url.host), url.port, network)
        }
    }

    /** How long the device has been asleep since it was switched on. */
    open fun slept(): Long = SystemClock.elapsedRealtime() - SystemClock.uptimeMillis()

    /** Calls [changed] whenever the device goes to another network, or a Wi-Fi
     *  or a cable comes or goes. For as long as the process lives. */
    open fun watch(changed: () -> Unit) {
        val cm = cm ?: return
        var last = cm.activeNetwork
        val there = ConcurrentHashMap.newKeySet<Network>().apply { addAll(locals()) }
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
            cm.registerNetworkCallback(
                LOCAL,
                object : ConnectivityManager.NetworkCallback() {
                    override fun onAvailable(network: Network) {
                        if (there.add(network)) changed()
                    }

                    override fun onLost(network: Network) {
                        if (there.remove(network)) changed()
                    }
                },
            )
        } catch (e: RuntimeException) {
            // Too many callbacks, or a device without the service: the app
            // still finds out when a server doesn't answer.
            Log.w("HomeNetwork", "can't watch the network", e)
        }
    }

    /** Every Wi-Fi and cable that is connected, with internet or without. Asked
     *  for each time: the callbacks come a moment later, and the app's first
     *  screen waits for the answer. */
    @Suppress("DEPRECATION")
    private fun locals(): List<Network> =
        cm?.allNetworks.orEmpty().filter { cm?.getNetworkCapabilities(it).isLocal() }

    private fun NetworkCapabilities?.isLocal(): Boolean = this != null &&
        (hasTransport(NetworkCapabilities.TRANSPORT_WIFI) || hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)) &&
        hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN) &&
        hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_RESTRICTED)

    private fun NetworkCapabilities?.isMobileOnly(): Boolean = this != null &&
        hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) &&
        !hasTransport(NetworkCapabilities.TRANSPORT_WIFI) &&
        !hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) &&
        !hasTransport(NetworkCapabilities.TRANSPORT_VPN)

    companion object {
        /** A Wi-Fi or a cable. Nothing about internet: that is just what it may
         *  lack. Not a VPN over the Wi-Fi, only the Wi-Fi itself (the builder
         *  asks for that by itself; here it is said). Only listened for, not
         *  requested, which would take another permission. */
        private val LOCAL: NetworkRequest by lazy {
            NetworkRequest.Builder().apply {
                addTransportType(NetworkCapabilities.TRANSPORT_WIFI)
                addTransportType(NetworkCapabilities.TRANSPORT_ETHERNET)
                addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
                removeCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                removeCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED)
            }.build()
        }

        /**
         * Over which networks a box can be reached: the [default] one, like
         * everything else (null: there is none), unless it is [mobileOnly],
         * where nothing at home can be reached; and each of the [local] ones
         * that isn't the default.
         */
        internal fun waysHome(default: Long?, mobileOnly: Boolean, local: List<Way>): List<Way> =
            listOfNotNull(default?.takeIf { !mobileOnly }?.let { Way(it) }) + local.filter { it.id != default }
    }
}

/**
 * The sockets of the app's HTTP clients: ordinary ones, but a connection to the
 * box is tied to the network it is reached over ([HomeNetwork.route]) before it
 * connects. Each one by itself, and not the whole app
 * (ConnectivityManager.bindProcessToNetwork), which would take what goes to the
 * main server along.
 */
class HomeSockets(private val route: () -> HomeNetwork.Route?) : SocketFactory() {
    /** Where it leads is known only when it connects. */
    private inner class RoutedSocket : Socket() {
        override fun connect(endpoint: SocketAddress, timeout: Int) {
            route()?.takeIf { it.leadsTo(endpoint) }?.take(this)
            super.connect(endpoint, timeout)
        }
    }

    override fun createSocket(): Socket = RoutedSocket()

    // OkHttp only uses the one above.
    override fun createSocket(host: String, port: Int): Socket = createSocket(InetAddress.getByName(host), port)

    override fun createSocket(host: InetAddress, port: Int): Socket =
        createSocket().apply { connect(InetSocketAddress(host, port), 0) }

    override fun createSocket(host: String, port: Int, localHost: InetAddress, localPort: Int): Socket =
        createSocket(InetAddress.getByName(host), port, localHost, localPort)

    override fun createSocket(host: InetAddress, port: Int, localHost: InetAddress, localPort: Int): Socket =
        createSocket().apply {
            bind(InetSocketAddress(localHost, localPort))
            connect(InetSocketAddress(host, port), 0)
        }
}
