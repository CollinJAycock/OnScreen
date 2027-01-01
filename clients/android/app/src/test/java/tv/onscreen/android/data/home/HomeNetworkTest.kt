package tv.onscreen.android.data.home

import android.content.Context
import android.net.NetworkCapabilities
import com.google.common.truth.Truth.assertThat
import io.mockk.every
import io.mockk.mockk
import io.mockk.verify
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.Test
import java.net.Socket

/** Over which network the box is looked for and reached. */
class HomeNetworkTest {
    private val networks = Networks(::Socket)
    private val network = HomeNetwork(mockk { every { getSystemService(Context.CONNECTIVITY_SERVICE) } returns networks.manager })
    private var changes = 0

    private fun way(net: Networks.Net) = Way(net.id, net.network)

    @Test
    fun `the default network, when it can be the one at home`() {
        for (net in listOf(networks.wifi(internet = false), networks.cable(), networks.join(false, true, NetworkCapabilities.TRANSPORT_CELLULAR, NetworkCapabilities.TRANSPORT_VPN))) {
            networks.only(net)
            assertThat(network.ways()).containsExactly(Way(net.id))
            assertThat(network.now().default).isEqualTo(net.id)
        }
    }

    @Test
    fun `not mobile data`() {
        networks.only(networks.mobile())
        assertThat(network.ways()).isEmpty()
        assertThat(network.now().none).isFalse()
    }

    @Test
    fun `no network at all`() {
        assertThat(network.ways()).isEmpty()
        assertThat(network.now().none).isTrue()
    }

    @Test
    fun `a Wi-Fi beside mobile data, and it alone`() {
        networks.makeDefault(networks.mobile())
        val wifi = networks.wifi(internet = false)
        assertThat(network.ways()).containsExactly(way(wifi))
        val before = network.now()
        networks.leave(wifi)
        assertThat(network.ways()).isEmpty()
        assertThat(network.now()).isNotEqualTo(before)
    }

    @Test
    fun `a cable beside the Wi-Fi, a VPN over it, but not what only the system may use`() {
        val wifi = networks.wifi()
        networks.makeDefault(wifi)
        val cable = networks.cable(internet = false)
        networks.join(true, true, NetworkCapabilities.TRANSPORT_WIFI, restricted = true)
        assertThat(network.ways()).containsExactly(Way(wifi.id), way(cable)).inOrder()
        val vpn = networks.join(false, true, NetworkCapabilities.TRANSPORT_WIFI, NetworkCapabilities.TRANSPORT_VPN)
        networks.makeDefault(vpn)
        assertThat(network.ways()).containsExactly(Way(vpn.id), way(wifi), way(cable)).inOrder()
        // Another Wi-Fi under the same VPN is another place.
        val before = network.now()
        networks.leave(wifi)
        networks.wifi()
        assertThat(network.now().default).isEqualTo(vpn.id)
        assertThat(network.now()).isNotEqualTo(before)
    }

    @Test
    fun `it says when one comes or goes, and not when it starts to watch`() {
        val wifi = networks.wifi()
        networks.makeDefault(wifi)
        network.watch { changes++ }
        assertThat(changes).isEqualTo(0)
        networks.makeDefault(networks.mobile())
        assertThat(changes).isEqualTo(1)
        networks.leave(wifi)
        assertThat(changes).isEqualTo(2)
        networks.wifi(internet = false)
        assertThat(changes).isEqualTo(3)
        networks.leave(networks.default!!)
        assertThat(changes).isEqualTo(4)
    }

    @Test
    fun `only what goes to the box is tied to its network`() {
        val box = MockWebServer().apply { enqueue(MockResponse()); start() }
        val other = MockWebServer().apply { repeat(2) { enqueue(MockResponse()) }; start() }
        val wifi = networks.wifi(internet = false)
        val client = OkHttpClient.Builder().socketFactory(HomeSockets { network.route }).build()
        fun ask(server: MockWebServer) =
            client.newCall(Request.Builder().url("http://127.0.0.1:${server.port}/").build()).execute().use { it.code }
        try {
            network.goOver(Place("http://127.0.0.1:${box.port}", way(wifi)))
            assertThat(ask(other)).isEqualTo(200)
            verify(exactly = 0) { wifi.network.bindSocket(any<Socket>()) }
            assertThat(ask(box)).isEqualTo(200)
            verify(exactly = 1) { wifi.network.bindSocket(any<Socket>()) }

            // It is the default network again.
            network.goOver(Place("http://127.0.0.1:${box.port}", Way(wifi.id)))
            assertThat(network.route).isNull()
        } finally {
            box.shutdown()
            other.shutdown()
        }
    }
}
