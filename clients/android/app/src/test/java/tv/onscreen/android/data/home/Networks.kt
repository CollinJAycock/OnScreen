package tv.onscreen.android.data.home

import android.net.ConnectivityManager
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import io.mockk.every
import io.mockk.mockk
import io.mockk.mockkConstructor
import java.net.Socket
import java.util.Collections
import java.util.IdentityHashMap
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicLong
import javax.net.SocketFactory

/**
 * What a device in a test is connected to, behind Android's
 * ConnectivityManager. What goes out takes the [default] network, unless its
 * socket is tied to another one.
 */
class Networks(private val socket: () -> Socket) {
    /** [home]: it is the one the box is in. [internet]: the main server can be
     *  reached over it. */
    class Net(
        val id: Long,
        val transports: Set<Int>,
        val home: Boolean,
        @Volatile var internet: Boolean,
        val restricted: Boolean = false,
    ) {
        lateinit var network: Network
        lateinit var caps: NetworkCapabilities
        val vpn get() = NetworkCapabilities.TRANSPORT_VPN in transports
        val local get() = !vpn && !restricted &&
            (NetworkCapabilities.TRANSPORT_WIFI in transports || NetworkCapabilities.TRANSPORT_ETHERNET in transports)
    }

    private val nos = AtomicLong(100)
    private val connected = CopyOnWriteArrayList<Net>()
    private val ties = Collections.synchronizedMap(IdentityHashMap<Socket, Net>())
    private val callbacks = CopyOnWriteArrayList<ConnectivityManager.NetworkCallback>()
    private val defaultCallbacks = CopyOnWriteArrayList<ConnectivityManager.NetworkCallback>()

    @Volatile var default: Net? = null
        private set

    /** Whether the app hears of a change; a real one takes a moment. */
    @Volatile var tells = true

    /** Android has taken the network away from the app, as it does in the
     *  background while the phone is locked. What there is still shows, and
     *  nobody is told. */
    @Volatile var locked = false

    val manager: ConnectivityManager = mockk {
        every { activeNetwork } answers { default?.network?.takeIf { !locked } }
        @Suppress("DEPRECATION")
        every { allNetworks } answers { connected.map { it.network }.toTypedArray() }
        every { getNetworkCapabilities(any()) } answers { connected.find { it.network === firstArg<Network>() }?.caps }
        every { registerDefaultNetworkCallback(any()) } answers {
            defaultCallbacks += firstArg<ConnectivityManager.NetworkCallback>()
            default?.let { firstArg<ConnectivityManager.NetworkCallback>().onAvailable(it.network) }
        }
        every { registerNetworkCallback(any<NetworkRequest>(), any<ConnectivityManager.NetworkCallback>()) } answers {
            callbacks += secondArg<ConnectivityManager.NetworkCallback>()
            connected.filter { it.local }.forEach { net -> secondArg<ConnectivityManager.NetworkCallback>().onAvailable(net.network) }
        }
    }

    init {
        // Android's own classes do nothing here, and this one has to give
        // something back.
        mockkConstructor(NetworkRequest.Builder::class)
        every { anyConstructed<NetworkRequest.Builder>().build() } returns mockk()
    }

    /** What [socket] goes over. */
    fun of(socket: Socket): Net? {
        if (locked) return null
        val tied = ties[socket] ?: return default
        return tied.takeIf { it in connected }
    }

    fun wifi(home: Boolean = true, internet: Boolean = true) = join(home, internet, NetworkCapabilities.TRANSPORT_WIFI)
    fun cable(home: Boolean = true, internet: Boolean = true) = join(home, internet, NetworkCapabilities.TRANSPORT_ETHERNET)
    fun mobile() = join(false, true, NetworkCapabilities.TRANSPORT_CELLULAR)

    /** Connected to one more; not the default network yet. */
    fun join(home: Boolean, internet: Boolean, vararg transports: Int, restricted: Boolean = false): Net {
        val net = Net(nos.incrementAndGet(), transports.toSet(), home, internet, restricted)
        net.caps = mockk {
            every { hasTransport(any()) } answers { firstArg<Int>() in net.transports }
            every { hasCapability(any()) } answers {
                when (firstArg<Int>()) {
                    NetworkCapabilities.NET_CAPABILITY_NOT_VPN -> !net.vpn
                    NetworkCapabilities.NET_CAPABILITY_NOT_RESTRICTED -> !net.restricted
                    else -> error("nobody is to ask for ${firstArg<Int>()}")
                }
            }
        }
        val factory = mockk<SocketFactory> {
            every { createSocket() } answers { socket().also { ties[it] = net } }
        }
        net.network = mockk("network ${net.id}") {
            every { networkHandle } returns net.id
            every { bindSocket(any<Socket>()) } answers {
                check(!firstArg<Socket>().isConnected)
                ties[firstArg()] = net
            }
            every { socketFactory } returns factory
        }
        connected += net
        if (net.local && tells) callbacks.forEach { it.onAvailable(net.network) }
        return net
    }

    fun makeDefault(net: Net?) {
        val old = default
        default = net
        if (!tells || net === old) return
        defaultCallbacks.forEach { if (net != null) it.onAvailable(net.network) else it.onLost(old!!.network) }
    }

    fun leave(net: Net) {
        connected -= net
        if (net.local && tells) callbacks.forEach { it.onLost(net.network) }
        if (net === default) makeDefault(null)
    }

    /** On [net] and no other, as after going somewhere else. */
    fun only(net: Net?) {
        val old = connected.filter { it !== net }
        if (net != null) makeDefault(net)
        old.forEach(::leave)
    }
}
