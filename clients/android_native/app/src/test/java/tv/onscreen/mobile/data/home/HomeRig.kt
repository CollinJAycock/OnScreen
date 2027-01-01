package tv.onscreen.mobile.data.home

import android.content.Context
import com.squareup.moshi.Moshi
import io.mockk.coEvery
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.job
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withContext
import kotlinx.coroutines.withTimeout
import okhttp3.ConnectionPool
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.mockwebserver.Dispatcher
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import okhttp3.mockwebserver.RecordedRequest
import okhttp3.mockwebserver.SocketPolicy
import retrofit2.Retrofit
import retrofit2.converter.moshi.MoshiConverterFactory
import tv.onscreen.mobile.data.api.AuthInterceptor
import tv.onscreen.mobile.data.api.BaseUrlInterceptor
import tv.onscreen.mobile.data.api.OnScreenApi
import tv.onscreen.mobile.data.api.ServerGate
import tv.onscreen.mobile.data.api.TokenAuthenticator
import tv.onscreen.mobile.data.api.TokenRefresher
import tv.onscreen.mobile.data.prefs.ServerPrefs
import java.io.File
import java.net.ConnectException
import java.net.InetAddress
import java.net.InetSocketAddress
import java.net.Socket
import java.net.SocketAddress
import java.net.SocketTimeoutException
import java.nio.file.Files
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.TimeUnit
import javax.net.SocketFactory
import okhttp3.Interceptor

const val KEY = "0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f0f"
const val MAIN = "http://203.0.113.7:7070"
const val BOX = "http://192.168.1.20:7070"

/** Where the box is after the router gave it another address ([HomeRig.moved]). */
const val BOX_LATER = "http://192.168.1.21:7070"

/** The router at home, which has web pages of its own. */
const val ROUTER = "http://192.168.1.1:80"

/** What is the matter with a server. */
enum class Gone {
    /** Nothing. */
    NO,

    /** Switched off: the connection is refused. */
    REFUSES,

    /** It takes the connection, and never answers. */
    HANGS,

    /** The plug is pulled: nothing at that address answers at all. */
    VANISHED,
}

/** One person's sign-in on a fake server. As on the real one, each renewal
 *  retires the refresh token it was asked with, and seeing a retired one again
 *  signs the user out on all devices. */
class FakeSignIns(private val server: String) {
    var user: String? = null
    var no = 1
    var refreshes = 0
    var reused = 0
    var dead = false
    var revoked: String? = null

    fun access(n: Int = no) = "access-$user-$server-$n"
    fun refresh(n: Int = no) = "refresh-$user-$server-$n"
    fun pair() = """{"access_token":"${access()}","refresh_token":"${refresh()}","asset_token":"asset-$server-$no","expires_at":"","user_id":"$user","username":"$user","is_admin":false}"""

    @Synchronized
    fun renew(token: String): MockResponse {
        refreshes++
        if (dead || token != refresh()) {
            if (!dead) reused++
            return verdict(401)
        }
        no++
        return json(pair())
    }
}

/** The web page of a router, or of a proxy in front of a server. */
fun page(code: Int): MockResponse =
    MockResponse().setResponseCode(code).setHeader("Content-Type", "text/html; charset=utf-8").setBody("<html>No connection</html>")

/** OnScreen's word on a sign-in. */
fun verdict(code: Int): MockResponse = MockResponse().setResponseCode(code).setHeader("Content-Type", "application/json")
    .setBody("""{"error":{"code":"UNAUTHORIZED","message":"authentication required","request_id":"1"}}""")

/** An error as OnScreen answers one. */
fun error(code: Int): MockResponse =
    MockResponse().setResponseCode(code).setHeader("Content-Type", "application/json").setBody("""{"error":"not found"}""")

fun json(data: String, code: Int = 200): MockResponse =
    MockResponse().setResponseCode(code).setHeader("Content-Type", "application/json").setBody("""{"data":$data}""")

/**
 * The app's whole HTTP stack, put together as in NetworkModule, against two
 * local servers that stand at the addresses [MAIN] and [BOX]: the box has to
 * have an address in a home, and is reached only over the network there.
 * Everything that is sent is in [calls].
 */
class HomeRig(filesDir: File) {
    val calls = CopyOnWriteArrayList<String>()

    /** What a server that [Gone.HANGS] was asked. */
    val unanswered = CopyOnWriteArrayList<String>()
    val sent = HashMap<String, String>()

    @Volatile var main = Gone.NO
    @Volatile var box = Gone.NO
    /** The box is at [BOX_LATER], and nothing at [BOX]. */
    @Volatile var moved = false
    var mainUp: Boolean
        get() = main == Gone.NO
        set(up) { main = if (up) Gone.NO else Gone.REFUSES }
    var boxUp: Boolean
        get() = box == Gone.NO
        set(up) { box = if (up) Gone.NO else Gone.REFUSES }
    @Volatile var boxKey = KEY
    /** What `GET /outposts/home` answers, or its status code. */
    @Volatile var homes: String = home()
    @Volatile var homesCode = 200
    /** How long the box takes to prove itself, in ms: it is busy. */
    @Volatile var helloTakes = 0L
    private fun later(ms: Long, answer: MockResponse) = answer.setHeadersDelay(ms, TimeUnit.MILLISECONDS)

    /** What is at the box's address, when it isn't one. */
    @Volatile var helloAnswer: MockResponse? = null
    /** Instead of that: whatever else can be in front of a main server. */
    @Volatile var homesAnswer: MockResponse? = null
    /** What answers instead of the main server, whatever it is asked. */
    @Volatile var insteadOfMain: MockResponse? = null
    @Volatile var insteadOfBox: MockResponse? = null
    /** What `GET /items/{id}` says on the box, and `/children` on both. */
    @Volatile var boxItem: String? = null
    @Volatile var children = "[]"
    /** What answers a renewal instead of either server. */
    @Volatile var insteadOfRenewal: MockResponse? = null
    @Volatile var onMain = true
    @Volatile var polls = 0
    /** How long `/api/v1/slow` takes, in ms. */
    @Volatile var slow = 0L
    /** Runs before a server answers, with the path it was asked for. */
    @Volatile var whileAnswering: (String) -> Unit = {}
    /** Runs before a server answers a renewal. */
    @Volatile var whileRenewing: (String) -> Unit = {}
    val atMain = FakeSignIns("main").apply { user = "anna" }
    val atBox = FakeSignIns("box")

    private val mainServer = MockWebServer().apply { dispatcher = answering(MAIN) }.apply { start() }
    private val boxServer = MockWebServer().apply { dispatcher = answering(BOX) }.apply { start() }
    private val router = MockWebServer().apply {
        dispatcher = object : Dispatcher() {
            override fun dispatch(request: RecordedRequest) = json("{}")
        }
        start()
    }

    fun home(
        id: String = "o1",
        key: String = KEY,
        near: String = "true",
        addresses: String = """["http://192.168.1.99:7070","$BOX"]""",
    ) = """[{"id":"$id","name":"Cabin","key":"$key","addresses":$addresses,"near":$near}]"""

    private fun answering(server: String) = object : Dispatcher() {
        override fun dispatch(request: RecordedRequest): MockResponse {
            val isMain = server == MAIN
            val origin = if (isMain) MAIN else "http://${request.getHeader("Host")}"
            val url = request.requestUrl!!
            val auth = request.getHeader("Authorization")
            val call = "${request.method} $origin${url.encodedPath}" + (auth?.let { " $it" } ?: "")
            when (if (isMain) main else box) {
                Gone.NO -> calls += call
                Gone.REFUSES -> return MockResponse().setSocketPolicy(SocketPolicy.DISCONNECT_AFTER_REQUEST)
                else -> {
                    unanswered += call
                    return MockResponse().setSocketPolicy(SocketPolicy.NO_RESPONSE)
                }
            }
            val body = request.body.readUtf8()
            if (body.isNotEmpty()) synchronized(sent) { sent[url.encodedPath] = body }
            whileAnswering(url.encodedPath)
            (if (isMain) insteadOfMain else insteadOfBox)?.let { return it.clone() }
            val here = if (isMain) atMain else atBox
            return when (url.encodedPath) {
                "/api/v1/outpost/hello" -> helloAnswer?.clone() ?: later(helloTakes, json(
                    """{"proof":"${HomeProof.of(boxKey, url.queryParameter("person")!!, url.queryParameter("at")!!, url.queryParameter("nonce")!!)}"}""",
                ))
                "/api/v1/auth/pair/code" -> json("""{"pin":"123456","device_token":"device","expires_at":"","on_main":$onMain}""", 201)
                "/api/v1/auth/pair/poll" ->
                    if (++polls < 2 || atBox.user == null) {
                        MockResponse().setResponseCode(202).setBody("""{"status":"open","expires_at":""}""")
                    } else {
                        json(atBox.pair())
                    }
                "/api/v1/auth/refresh" -> insteadOfRenewal?.clone() ?: run {
                    whileRenewing(origin)
                    here.renew(Regex(""""refresh_token":"([^"]+)"""").find(body)!!.groupValues[1])
                }
                "/api/v1/auth/logout" -> {
                    here.revoked = Regex(""""refresh_token":"([^"]+)"""").find(body)!!.groupValues[1]
                    MockResponse().setResponseCode(204)
                }
                else -> when {
                    auth != "Bearer ${here.access()}" -> MockResponse().setResponseCode(401)
                    url.encodedPath == "/api/v1/outposts/home" -> homesAnswer?.clone()
                        ?: if (homesCode == 200) json(homes) else error(homesCode)
                    url.encodedPath == "/api/v1/auth/pair/claim" -> {
                        atBox.user = "anna"
                        json("""{"status":"claimed"}""")
                    }
                    url.encodedPath == "/api/v1/slow" -> later(slow, json("{}"))
                    request.method == "GET" && !isMain && Regex("/api/v1/items/[^/]+").matches(url.encodedPath) -> json(boxItem ?: "{}")
                    url.encodedPath.endsWith("/children") ->
                        MockResponse().setHeader("Content-Type", "application/json").setBody("""{"data":$children,"meta":{"total":2,"cursor":null}}""")
                    url.encodedPath.endsWith("/transcode") ->
                        json("""{"session_id":"session-${if (isMain) "main" else "box"}","playlist_url":"/p.m3u8","token":"token"}""", 201)
                    url.encodedPath.endsWith("/tried") -> MockResponse().setResponseCode(204)
                    else -> json("{}")
                }
            }
        }
    }

    /** At first the device is in the Wi-Fi at home. */
    val networks = Networks { homeSocket() }.apply { makeDefault(wifi()) }

    /** How long the device has slept. */
    @Volatile var slept = 0L
    val network: HomeNetwork = object : HomeNetwork(
        mockk { every { getSystemService(Context.CONNECTIVITY_SERVICE) } returns networks.manager },
    ) {
        override fun slept() = this@HomeRig.slept
    }

    /** Sockets to the two addresses end at the two servers, if they go over
     *  the right network; anything else isn't there. */
    private fun homeSocket(): Socket = object : Socket() {
        override fun connect(endpoint: SocketAddress, timeout: Int) {
            network.route?.takeIf { it.leadsTo(endpoint) }?.take(this) // as HomeSockets does
            val to = endpoint as InetSocketAddress
            val via = networks.of(this)
            val (server, gone) = when ("http://${to.address.hostAddress}:${to.port}") {
                MAIN -> mainServer to if (via?.internet == true) main else Gone.REFUSES
                BOX -> boxServer to if (moved || via?.home != true) Gone.REFUSES else box
                BOX_LATER -> boxServer to if (moved && via?.home == true) box else Gone.REFUSES
                ROUTER -> router to if (via != null) Gone.NO else Gone.REFUSES
                else -> null to Gone.REFUSES
            }
            if (gone == Gone.VANISHED) {
                val until = System.nanoTime() + timeout * 1_000_000L
                while (System.nanoTime() < until && !isClosed) Thread.sleep(5)
                throw SocketTimeoutException("no answer from $to")
            }
            val port = server?.port?.takeIf { gone != Gone.REFUSES } ?: throw ConnectException("nothing at $to")
            super.connect(InetSocketAddress(InetAddress.getLoopbackAddress(), port), timeout)
        }
    }

    private val sockets = object : SocketFactory() {
        override fun createSocket(): Socket = homeSocket()
        override fun createSocket(host: String, port: Int) = throw UnsupportedOperationException()
        override fun createSocket(host: String, port: Int, local: InetAddress, localPort: Int) = throw UnsupportedOperationException()
        override fun createSocket(host: InetAddress, port: Int) = throw UnsupportedOperationException()
        override fun createSocket(host: InetAddress, port: Int, local: InetAddress, localPort: Int) = throw UnsupportedOperationException()
    }

    val prefs: ServerPrefs = run {
        val context = mockk<Context>(relaxed = true)
        every { context.applicationContext } returns context
        every { context.filesDir } returns filesDir
        every { context.cacheDir } returns File(filesDir, "cache")
        ServerPrefs(context)
    }

    /** ServerSwitch, where a test has one. */
    @Volatile var gate: ServerGate = ServerGate.NONE

    private val moshi = Moshi.Builder().build()
    private fun api(client: OkHttpClient): OnScreenApi = Retrofit.Builder()
        .baseUrl("http://localhost/").client(client)
        .addConverterFactory(MoshiConverterFactory.create(moshi)).build().create(OnScreenApi::class.java)

    /** Which titles are of which server; a test can have one with downloads. */
    @Volatile var items = ItemServers(prefs, mockk { coEvery { holdsItem(any()) } returns false })

    /** Everybody whom the main server signed out. */
    val signedOut = CopyOnWriteArrayList<ServerSignIn>()

    private val baseUrl = object : Interceptor {
        override fun intercept(chain: Interceptor.Chain) = BaseUrlInterceptor(prefs, items) { gate }.intercept(chain)
    }
    val auth = AuthInterceptor(prefs) { gate }
    private val plain = OkHttpClient.Builder().socketFactory(sockets).build()
    val authApi = api(plain.newBuilder().addInterceptor(baseUrl).build())
    val refresher = TokenRefresher(prefs, { authApi }, auth, { gate }) { signedOut += it }
    val client: OkHttpClient = plain.newBuilder().addInterceptor(baseUrl).addInterceptor(auth)
        .authenticator(TokenAuthenticator(prefs, refresher)).build()
    val api: OnScreenApi = api(client)
    private val boxApi = BoxApi { tied ->
        val client = plain.newBuilder().followRedirects(false).connectionPool(ConnectionPool(0, 1, TimeUnit.SECONDS))
        api(client.socketFactory(tied ?: sockets).build())
    }

    fun repository(prefs: ServerPrefs = this.prefs): HomeRepository =
        HomeRepository(prefs, { api }, boxApi, network, refresher, deviceName())

    val scope = CoroutineScope(SupervisorJob() + Dispatchers.Default)

    /** Signed in on the main server, as the app is before it knows a box. */
    suspend fun signIn() {
        prefs.clearAll()
        prefs.setServerUrl(MAIN)
        prefs.setTokens(atMain.access(), atMain.refresh(), "asset-main-1")
        prefs.setUser("anna", "anna")
        auth.invalidateCache()
    }

    /** GET [url], a path of the server in use or an absolute one: its code. */
    fun get(url: String): Int = client.newCall(
        Request.Builder().url(if (url.startsWith("/")) "http://localhost$url" else url).build(),
    ).execute().use { it.code }

    /**
     * Long enough for anything that is going to happen. In many small steps
     * that go the way everything here goes, through the same threads and a
     * local server: on a machine that is busy with something else, this takes
     * longer just as the rest does.
     */
    suspend fun quiet() = withContext(Dispatchers.Default) {
        repeat(15) {
            delay(25)
            withContext(Dispatchers.IO) {
                step.newCall(Request.Builder().url(router.url("/")).build()).execute().close()
            }
        }
    }

    private val step = OkHttpClient()

    /** Everything that runs is over after this: all rigs have one store, and
     *  the next test is not to find anything of this one in it. */
    fun close() {
        scope.cancel()
        client.dispatcher.cancelAll()
        mainServer.shutdown()
        boxServer.shutdown()
        router.shutdown()
        runBlocking { withTimeout(20_000) { scope.coroutineContext.job.join() } }
    }

    companion object {
        /** One directory for the run: the DataStore delegate is a process-wide
         *  singleton bound to the first Context's file. */
        val filesDir: File by lazy { Files.createTempDirectory("home-test").toFile() }
    }
}

/** [body] with a rig that is signed in on the main server. */
fun withRig(body: suspend HomeRig.() -> Unit): Unit = runBlocking {
    val rig = HomeRig(HomeRig.filesDir)
    try {
        rig.signIn()
        withTimeout(120_000) { rig.body() }
    } finally {
        rig.close()
    }
}
