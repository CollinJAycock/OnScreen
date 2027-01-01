package tv.onscreen.mobile.data.home

import android.net.NetworkCapabilities
import com.google.common.truth.Truth.assertThat
import com.google.common.truth.Truth.assertWithMessage
import io.mockk.coEvery
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withTimeout
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.mockwebserver.MockResponse
import org.junit.Test
import tv.onscreen.mobile.data.api.TokenRefresher
import tv.onscreen.mobile.data.repository.TranscodeRepository
import tv.onscreen.mobile.playback.StreamTokenVault
import java.io.IOException

/** When the app uses which of the two servers. */
class ServerSwitchTest {

    /** The app, started: its switch, what plays, and the network it's on. */
    private class App(val rig: HomeRig, lookAgainMs: Long, awayMs: Long, scope: CoroutineScope) {
        @Volatile var playing = Playing.NOTHING
        @Volatile var stopped = 0
        @Volatile var changes = 0

        /** How far the app's clock is ahead of the real one. */
        @Volatile var ahead = 0L

        private val interruption = object : Interruption(mockk(relaxed = true), mockk(relaxed = true)) {
            override suspend fun playing() = playing
            override suspend fun stopPaused() { stopped++; playing = Playing.NOTHING }
        }
        private val change = mockk<ServerChange> {
            every { serverChanged() } answers { changes++; rig.auth.invalidateCache() }
        }
        val switch = ServerSwitch(rig.prefs, rig.repository(), rig.network, interruption, { change }).apply {
            timing = ServerSwitch.Timing(
                pollMs = 20, learnAfterMs = 50, networkSettlesMs = 20, awayMs = awayMs, silentMs = 100, refusedMs = 100, slowMs = 300,
                lookAgainMs = lookAgainMs,
            )
            clock = { System.nanoTime() / 1_000_000 + ahead }
            this.scope = scope
        }

        init {
            rig.gate = switch
            switch.homeInFront = true
        }

        /** Another one, and the old one is gone: in the home, or mobile data. */
        fun otherNetwork(home: Boolean) = with(rig.networks) { only(if (home) wifi() else mobile()) }

        suspend fun until(slot: Slot) {
            withTimeout(20_000) { switch.slot.first { it == slot } }
            assertThat(rig.prefs.slot.first()).isEqualTo(slot)
        }

        suspend fun quiet() = rig.quiet()
    }

    private fun start(rig: HomeRig, lookAgainMs: Long = 60_000, awayMs: Long = 30, scope: CoroutineScope = rig.scope) =
        App(rig, lookAgainMs, awayMs, scope).also { it.switch.onVisible() }

    /** Waits for something that is to happen. */
    private suspend fun eventually(what: () -> Boolean) = withTimeout(20_000) { while (!what()) delay(10) }

    /** The app, started away from the box, has asked the main server and then
     *  tried to reach the box, in vain: it doesn't look for it by itself now. */
    private suspend fun HomeRig.lookedInVain() {
        eventually { calls.any { "/tried" in it } }
        quiet()
    }

    private suspend fun HomeRig.signedInOnBoth() {
        polls = 1 // the box has the sign-in ready at once
        repository().learn()
        calls.clear()
    }

    @Test
    fun `without a box nothing is asked at home, and the first request doesn't wait`() = withRig {
        homes = "[]"
        val app = start(this)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        app.until(Slot.MAIN)
        eventually { calls.size == 2 }
        app.quiet()
        assertThat(calls).containsExactly(
            "GET $MAIN/api/v1/hub Bearer ${atMain.access()}", "GET $MAIN/api/v1/outposts/home Bearer ${atMain.access()}",
        ).inOrder()
        assertThat(app.changes).isEqualTo(0)
    }

    @Test
    fun `the first time it moves to the box by itself, from Home`() = withRig {
        assertThat(prefs.slot.first()).isEqualTo(Slot.MAIN)
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        assertThat(app.changes).isEqualTo(1)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(calls.last()).isEqualTo("GET $BOX/api/v1/hub Bearer ${atBox.access()}")
    }

    @Test
    fun `that is one change, however quick the screens are to hear of it`() = withRig {
        // Who follows the store goes on in the very moment that it changes,
        // before the one who has changed it.
        val app = start(this, scope = CoroutineScope(scope.coroutineContext + Dispatchers.Unconfined))
        app.switch.settle()
        app.until(Slot.BOX)
        app.quiet()
        assertThat(app.changes).isEqualTo(1)
    }

    @Test
    fun `but not when something else is open`() = withRig {
        val app = start(this)
        app.switch.homeInFront = false
        app.switch.settle()
        while (!prefs.servers().samePerson) delay(20) // it's ready, for the next time
        app.quiet()
        app.until(Slot.MAIN)
    }

    @Test
    fun `the next start uses the box at once, also without internet`() = withRig {
        signedInOnBoth()
        mainUp = false
        val app = start(this)
        // The app's very first request, whoever makes it.
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(calls.last()).isEqualTo("GET $BOX/api/v1/hub Bearer ${atBox.access()}")
        app.until(Slot.BOX)
    }

    @Test
    fun `and the main server when it isn't there`() = withRig {
        signedInOnBoth()
        prefs.useBox(BOX)
        boxUp = false
        val app = start(this)
        app.switch.settle()
        app.until(Slot.MAIN)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(calls.last()).isEqualTo("GET $MAIN/api/v1/hub Bearer ${atMain.access()}")
        assertThat(app.changes).isEqualTo(1)
    }

    @Test
    fun `leaving home and coming back`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        app.otherNetwork(home = false)
        app.until(Slot.MAIN)
        assertThat(calls.any { BOX in it && "Bearer" in it }).isFalse()
        app.otherNetwork(home = true)
        app.until(Slot.BOX)
    }

    @Test
    fun `somebody else's server at the box's address on another network is told nothing`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        boxKey = "ab".repeat(32)
        calls.clear()
        app.otherNetwork(home = true)
        // At once, before the app has changed to the main server.
        try {
            get("$BOX/api/v1/hub")
        } catch (_: IOException) {
        }
        app.until(Slot.MAIN)
        assertThat(calls.filter { BOX in it && "/outpost/hello" !in it }).isEmpty()
    }

    @Test
    fun `without any network it stays with the one it has`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        networks.only(null)
        app.quiet()
        app.until(Slot.BOX)
        app.otherNetwork(home = true)
        app.quiet()
        app.until(Slot.BOX)
        assertThat(app.changes).isEqualTo(1) // the one of the start
    }

    @Test
    fun `a server that gives no answer`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        boxUp = false
        runCatching { get("/api/v1/hub") }
        app.until(Slot.MAIN)

        // And the other way round: no internet, and the box is on again.
        boxUp = true
        mainUp = false
        app.switch.homeInFront = false
        delay(150)
        runCatching { get("/api/v1/hub") }
        app.until(Slot.BOX)
    }

    /** On the box, with a connection to it that is there from before. */
    private suspend fun HomeRig.browsing(awayMs: Long = 30): App {
        signedInOnBoth()
        val app = start(this, awayMs = awayMs)
        app.switch.settle()
        app.until(Slot.BOX)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        calls.clear()
        return app
    }

    /** As a screen asks: several things at once. */
    private fun HomeRig.ask(n: Int, path: String = "/api/v1/hub") =
        List(n) { scope.async(Dispatchers.IO) { runCatching { get(path) }.getOrNull() } }

    @Test
    fun `a box that never answers is left at once, not after the client's own timeout`() = withRig {
        for (gone in listOf(Gone.HANGS, Gone.VANISHED)) {
            box = Gone.NO
            val app = browsing()
            box = gone
            val from = System.nanoTime()
            ask(6)
            app.until(Slot.MAIN)
            // It is the wait (0.3 s here, 3 s in the app), and the longest that
            // the box is asked for (3 s).
            val took = (System.nanoTime() - from) / 1_000_000
            assertWithMessage("$gone").that(took).isLessThan(client.readTimeoutMillis - 1_000L)
            app.switch.onHidden()
            prefs.useMain()
            unanswered.clear()
        }
    }

    @Test
    fun `many slow requests are one look, and a box that is there keeps them`() = withRig {
        val app = browsing()
        slow = 700
        val from = System.nanoTime()
        val answers = ask(8, "/api/v1/slow").awaitAll()
        val took = (System.nanoTime() - from) / 1_000_000
        assertThat(answers.toSet()).containsExactly(200) // each went on waiting, and got its answer
        app.quiet()
        app.until(Slot.BOX)
        // One when they have waited for 0.3 s, and one more each 0.3 s after
        // that; not one for each of them.
        assertThat(calls.count { "/outpost/hello" in it }).isIn(1..(took / 300).toInt())
    }

    @Test
    fun `a box that is only busy is kept`() = withRig {
        val app = browsing()
        slow = 5_000
        helloTakes = 1_700 // too long for the start, not for one that is in use
        val answers = ask(3, "/api/v1/slow").awaitAll()
        assertThat(answers.toSet()).containsExactly(200)
        app.until(Slot.BOX)
        assertThat(app.changes).isEqualTo(1) // the one of the start
    }

    @Test
    fun `also when it is too busy for that, but answers what it was asked before`() = withRig {
        val app = browsing()
        slow = 1_500
        helloTakes = 20_000
        assertThat(ask(1, "/api/v1/slow").awaitAll()).containsExactly(200)
        delay(HomeRepository.BUSY_BOX_MS) // the question was out for that long
        app.until(Slot.BOX)
        assertThat(app.changes).isEqualTo(1)
    }

    @Test
    fun `at the start nobody waits that long for it`() = withRig {
        signedInOnBoth()
        helloTakes = 2_000
        val app = start(this)
        app.switch.settle()
        app.until(Slot.MAIN)
    }

    @Test
    fun `where a film stopped isn't lost because the box is slow to prove itself`() = withRig {
        val app = browsing()
        app.playing = Playing.NOW
        slept = 60_000 // it has to prove itself again
        boxUp = false
        runCatching { get("/api/v1/hub") } // and it has just been found missing
        boxUp = true
        helloTakes = 4_000
        calls.clear()
        val body = "{}".toRequestBody()
        for (request in listOf(
            Request.Builder().url("http://localhost/api/v1/items/x/progress").put(body),
            Request.Builder().url("http://localhost/api/v1/transcode/sessions/s?token=t").delete(),
        )) client.newCall(request.build()).execute().close()
        assertThat(calls.filter { "hello" !in it }).containsExactly(
            "PUT $BOX/api/v1/items/x/progress Bearer ${atBox.access()}",
            "DELETE $BOX/api/v1/transcode/sessions/s Bearer ${atBox.access()}",
        ).inOrder()
    }

    @Test
    fun `a request that was given up doesn't wait for the box`() = withRig {
        val app = browsing()
        app.playing = Playing.NOW
        slept = 60_000
        box = Gone.HANGS
        val call = client.newCall(Request.Builder().url("http://localhost/api/v1/hub").build())
        val answer = scope.async(Dispatchers.IO) { runCatching { call.execute().close() }.exceptionOrNull() }
        delay(300)
        val from = System.nanoTime()
        call.cancel()
        assertThat(answer.await()).isInstanceOf(IOException::class.java)
        assertThat((System.nanoTime() - from) / 1_000_000).isLessThan(5_000) // the box has twice that
    }

    @Test
    fun `another network or address under a film from the box is still the box`() = withRig {
        homes = home(addresses = """["$BOX","$BOX_LATER"]""")
        val app = browsing()
        app.playing = Playing.NOW
        app.otherNetwork(home = true)
        app.quiet()
        app.until(Slot.BOX)
        assertThat(get("/api/v1/hub")).isEqualTo(200)

        moved = true
        app.otherNetwork(home = true)
        while (prefs.getServerUrl() != BOX_LATER) delay(20)
        app.until(Slot.BOX)
        calls.clear()
        assertThat(get("/api/v1/items/x/progress")).isEqualTo(200)
        assertThat(calls.last()).isEqualTo("GET $BOX_LATER/api/v1/items/x/progress Bearer ${atBox.access()}")
        assertThat(calls.any { MAIN in it }).isFalse()

        // And the film's end is no reason to leave it.
        app.playing = Playing.NOTHING
        app.quiet()
        app.until(Slot.BOX)
    }

    @Test
    fun `a box that was gone only while the film played stays`() = withRig {
        val app = browsing()
        app.playing = Playing.NOW
        boxUp = false
        runCatching { get("/api/v1/hub") }
        app.quiet()
        boxUp = true
        app.playing = Playing.NOTHING
        app.quiet()
        app.until(Slot.BOX)
        assertThat(app.changes).isEqualTo(1)
    }

    @Test
    fun `a box that vanishes under a film is left after it`() = withRig {
        val app = browsing()
        app.playing = Playing.NOW
        box = Gone.HANGS
        ask(2)
        app.quiet()
        app.quiet()
        app.until(Slot.BOX)
        app.playing = Playing.NOTHING
        app.until(Slot.MAIN)
    }

    @Test
    fun `a slow main server is no reason to leave it`() = withRig {
        signedInOnBoth()
        boxUp = false
        val app = start(this)
        app.switch.homeInFront = false
        app.switch.settle()
        app.until(Slot.MAIN)
        lookedInVain()
        boxUp = true
        calls.clear()
        slow = 1_000
        assertThat(ask(3, "/api/v1/slow").awaitAll().toSet()).containsExactly(200)
        app.quiet()
        app.until(Slot.MAIN)
        assertThat(calls.any { "/outpost/hello" in it }).isFalse()
    }

    @Test
    fun `a main server that is gone doesn't hold up leaving the box`() = withRig {
        val app = browsing()
        // It's time to renew the main server's sign-in, which hangs.
        prefs.clock = { System.currentTimeMillis() - 2 * HomeRepository.RENEW_AFTER_MS }
        prefs.renewTokens(atMain.refresh(), atMain.access(), atMain.refresh(), null, "anna", "anna")
        main = Gone.HANGS
        app.switch.onHidden()
        delay(50)
        app.switch.onVisible()
        while (unanswered.none { MAIN in it }) delay(20)
        box = Gone.HANGS
        ask(1)
        app.until(Slot.MAIN)
    }

    @Test
    fun `an error is an answer`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        atBox.no = 7
        atBox.user = "nobody"
        boxKey = "ab".repeat(32) // it would be left if it was looked for
        prefs.renewTokens("refresh-anna-box-1", "x", "y", null, "anna", "anna")
        app.quiet()
        app.until(Slot.BOX)
    }

    @Test
    fun `never under something that plays`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        app.playing = Playing.NOW
        app.otherNetwork(home = false)
        app.quiet()
        app.until(Slot.BOX)
        app.playing = Playing.NOTHING
        app.until(Slot.MAIN)
        assertThat(app.stopped).isEqualTo(0)
    }

    @Test
    fun `paused music waits for the box, but doesn't hold the app on one that is gone`() = withRig {
        signedInOnBoth()
        boxUp = false
        val app = start(this)
        app.switch.settle()
        app.until(Slot.MAIN)
        app.playing = Playing.PAUSED
        boxUp = true
        app.otherNetwork(home = true)
        app.quiet()
        app.until(Slot.MAIN)
        assertThat(app.stopped).isEqualTo(0)
        app.playing = Playing.NOTHING
        app.until(Slot.BOX)

        app.playing = Playing.PAUSED
        app.otherNetwork(home = false)
        app.until(Slot.MAIN)
        assertThat(app.stopped).isEqualTo(1)
    }

    @Test
    fun `refused by the box, it goes back to the main server and signs in there anew`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        app.quiet()
        app.playing = Playing.NOW
        atBox.no = 20 // somebody ended that sign-in
        assertThat(get("/api/v1/hub")).isEqualTo(401)
        app.quiet()
        app.until(Slot.BOX) // a film plays on
        // It isn't found at first, or the way back would be too short to see.
        boxKey = "ab".repeat(32)
        polls = 0
        app.playing = Playing.NOTHING
        app.until(Slot.MAIN)
        lookedInVain()
        boxKey = KEY
        app.switch.onHidden()
        delay(50)
        app.switch.onVisible()
        app.until(Slot.BOX)
        assertThat(prefs.servers().box.refreshToken).isEqualTo(atBox.refresh(20))
        assertThat(atMain.refreshes).isEqualTo(0)
    }

    @Test
    fun `signing out on the box`() = withRig {
        signedInOnBoth()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        prefs.clearAuth()
        app.until(Slot.MAIN)
        assertThat(prefs.isLoggedIn.first()).isFalse()
        assertThat(prefs.getServerUrl()).isEqualTo(MAIN)
        assertThat(prefs.servers().home).isNull()

        // Whoever signs in next hears of the box again.
        polls = 0
        prefs.setUser("anna", "anna")
        prefs.setTokens(atMain.access(), atMain.refresh())
        app.until(Slot.BOX)
    }

    @Test
    fun `coming back after a while looks again`() = withRig {
        signedInOnBoth()
        boxUp = false
        val app = start(this)
        app.switch.settle()
        app.until(Slot.MAIN)
        lookedInVain()
        app.switch.onHidden()
        boxUp = true
        app.quiet()
        app.until(Slot.MAIN) // nobody looks
        app.switch.onVisible()
        app.until(Slot.BOX)
    }

    // ── Finding the way back ────────────────────────────────────────────────

    @Test
    fun `back to the box once that was restarted, without anybody doing anything`() = withRig {
        signedInOnBoth()
        boxUp = false
        val app = start(this, lookAgainMs = 100)
        app.switch.settle()
        app.quiet()
        app.until(Slot.MAIN)
        boxUp = true
        app.until(Slot.BOX)
    }

    @Test
    fun `from Home, or when somebody is there the next time`() = withRig {
        signedInOnBoth()
        boxUp = false
        val app = start(this, lookAgainMs = 100)
        app.switch.settle()
        app.until(Slot.MAIN)
        app.switch.homeInFront = false
        boxUp = true
        app.quiet()
        app.until(Slot.MAIN)
        app.switch.homeInFront = true
        app.until(Slot.BOX)
    }

    @Test
    fun `not under something that plays, nor behind another app`() = withRig {
        signedInOnBoth()
        boxUp = false
        val app = start(this, lookAgainMs = 100)
        app.switch.settle()
        app.until(Slot.MAIN)
        app.playing = Playing.NOW
        boxUp = true
        app.quiet()
        app.until(Slot.MAIN)
        boxUp = false
        app.playing = Playing.NOTHING
        app.switch.onHidden()
        app.quiet()
        boxUp = true
        calls.clear()
        app.quiet()
        app.until(Slot.MAIN)
        assertThat(calls.any { BOX in it }).isFalse()
    }

    @Test
    fun `without a box nobody looks for one`() = withRig {
        homes = "[]"
        val app = start(this, lookAgainMs = 50)
        app.switch.settle()
        eventually { calls.isNotEmpty() }
        app.quiet()
        assertThat(calls).containsExactly("GET $MAIN/api/v1/outposts/home Bearer ${atMain.access()}")
    }

    @Test
    fun `nor does a failure make it ask again and again`() = withRig {
        homesAnswer = MockResponse().setHeader("Content-Type", "application/json").setBody("""{"data":""" + "[".repeat(100_000))
        val app = start(this, lookAgainMs = 50)
        app.switch.settle()
        eventually { calls.isNotEmpty() }
        app.quiet()
        assertThat(calls).hasSize(1)
        app.until(Slot.MAIN)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
    }

    @Test
    fun `a download or a cast doesn't keep the app on a box that is gone`() = withRig {
        val app = browsing()
        assertThat(app.switch.boxAnswers.value).isTrue()
        app.playing = Playing.WITHOUT_IT
        app.switch.homeInFront = false
        app.otherNetwork(home = false)
        app.until(Slot.MAIN)
        assertThat(app.stopped).isEqualTo(0) // it goes on
        assertThat(app.switch.boxAnswers.value).isFalse()
        // Home again: not under whatever is in front, but from Home at once.
        app.otherNetwork(home = true)
        app.quiet()
        app.until(Slot.MAIN)
        app.switch.homeInFront = true
        app.until(Slot.BOX)
        assertThat(app.stopped).isEqualTo(0)
    }

    @Test
    fun `started before the Wi-Fi is there, without internet at home`() = withRig {
        signedInOnBoth()
        prefs.useBox(BOX)
        networks.only(null)
        mainUp = false
        val app = start(this)
        app.switch.settle()
        app.quiet()
        assertThat(app.switch.boxAnswers.value).isFalse()
        networks.wifi(internet = false).let(networks::makeDefault)
        withTimeout(20_000) { app.switch.boxAnswers.first { it } }
        app.until(Slot.BOX)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
    }

    // ── A locked phone ──────────────────────────────────────────────────────

    /** Android takes the network away from an app that isn't on the screen,
     *  and its connections with it. */
    private fun HomeRig.lock(app: App) {
        app.switch.onHidden()
        networks.locked = true
        client.connectionPool.evictAll()
    }

    @Test
    fun `a paused film is still there when the phone is unlocked`() = withRig {
        val app = browsing()
        app.playing = Playing.PAUSED
        lock(app)
        ask(2).awaitAll() // the event stream dials
        app.quiet()
        app.until(Slot.BOX)

        networks.locked = false
        app.switch.onVisible()
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        app.quiet()
        app.until(Slot.BOX)
        assertThat(app.stopped).isEqualTo(0)
        assertThat(app.changes).isEqualTo(1) // the one of the start
    }

    @Test
    fun `also when it was locked while the app was asking for the box`() = withRig {
        val app = browsing()
        app.playing = Playing.PAUSED
        boxKey = "ab".repeat(32) // an answer that is none, like no answer
        whileAnswering = { path -> if (path == "/api/v1/outpost/hello") networks.locked = true }
        app.switch.silent(Slot.BOX)
        eventually { networks.locked }
        app.quiet()
        app.until(Slot.BOX)
        whileAnswering = {}
        boxKey = KEY
        networks.locked = false
        eventually { app.switch.boxAnswers.value }
        app.until(Slot.BOX)
        assertThat(app.stopped).isEqualTo(0)
    }

    @Test
    fun `but the app finds out when the box is gone by then, also after a short while`() = withRig {
        val app = browsing(awayMs = 60_000)
        lock(app)
        ask(1).awaitAll()
        app.quiet()
        app.until(Slot.BOX)
        networks.tells = false // it was told while it was locked
        app.otherNetwork(home = false)
        app.switch.onVisible()
        app.quiet()
        app.until(Slot.BOX) // Android gives the network back a moment later
        networks.locked = false
        app.until(Slot.MAIN)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
    }

    @Test
    fun `a moment without any network is no reason to leave the main server`() = withRig {
        val app = onMainServer()
        app.playing = Playing.PAUSED
        networks.only(null)
        client.connectionPool.evictAll()
        assertThat(ask(1).awaitAll()).containsExactly(null)
        app.quiet()
        app.otherNetwork(home = true)
        eventually { app.switch.boxAnswers.value }
        app.quiet()
        app.until(Slot.MAIN)
        assertThat(app.stopped).isEqualTo(0)
        // But one that gives no answer now is.
        mainUp = false
        ask(1).awaitAll()
        app.until(Slot.BOX)
        assertThat(app.stopped).isEqualTo(1)
    }

    @Test
    fun `without a default network the box is found all the same`() = withRig {
        signedInOnBoth()
        // A Wi-Fi without internet that Android doesn't use by itself.
        networks.makeDefault(null)
        val app = start(this)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(calls.last()).isEqualTo("GET $BOX/api/v1/hub Bearer ${atBox.access()}")
        app.until(Slot.BOX)
    }

    // ── What isn't the main server's ────────────────────────────────────────

    /** On the main server, not at Home, with a box that has just come back. */
    private suspend fun HomeRig.onMainServer(): App {
        signedInOnBoth()
        boxUp = false
        val app = start(this)
        app.switch.homeInFront = false
        app.switch.settle()
        app.until(Slot.MAIN)
        lookedInVain()
        boxUp = true
        calls.clear()
        return app
    }

    @Test
    fun `a router or a proxy that answers for the main server isn't it`() {
        for (answer in listOf(
            page(200), page(403), page(502),
            MockResponse().setResponseCode(503).setBody("no upstream"),
            MockResponse().setResponseCode(302).setHeader("Location", "$ROUTER/setup"),
        )) withRig {
            val app = onMainServer()
            insteadOfMain = answer
            runCatching { get("/api/v1/hub") }
            app.until(Slot.BOX)
        }
    }

    @Test
    fun `but its own errors are its answers, and pictures aren't asked about`() = withRig {
        val app = onMainServer()
        for (answer in listOf(error(404), verdict(503), json("{}", 500), MockResponse().setResponseCode(204))) {
            insteadOfMain = answer
            get("/api/v1/hub")
        }
        insteadOfMain = page(404)
        get("/artwork/x.jpg")
        app.quiet()
        app.until(Slot.MAIN)
        assertThat(calls.any { "/outpost/hello" in it }).isFalse()
    }

    // ── Two networks at once ────────────────────────────────────────────────

    /** The internet at home is gone, and Android sends everything over mobile
     *  data; the Wi-Fi is still there. */
    private fun HomeRig.internetGoes() = with(networks) {
        default!!.internet = false
        makeDefault(mobile())
    }

    @Test
    fun `when the internet at home is gone, the box is reached over the Wi-Fi and the main server over mobile data`() = withRig {
        val app = browsing()
        val wifi = networks.default!!
        internetGoes()
        app.quiet()
        app.until(Slot.BOX)
        assertThat(app.changes).isEqualTo(1) // the one of the start
        client.connectionPool.evictAll()
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(get("$BOX/artwork/x.jpg")).isEqualTo(200)
        assertThat(get("$MAIN/api/v1/hub")).isEqualTo(200)
        for (slot in Slot.entries) {
            assertThat(refresher.renew(slot, prefs.servers()[slot].accessToken)).isInstanceOf(TokenRefresher.Result.Renewed::class.java)
        }

        // The internet is back.
        wifi.internet = true
        networks.only(wifi)
        eventually { network.route == null }
        app.quiet()
        app.until(Slot.BOX)
        assertThat(app.changes).isEqualTo(1)
    }

    @Test
    fun `nothing goes to the box over mobile data, not even before the app has looked`() = withRig {
        val app = browsing()
        client.connectionPool.evictAll()
        networks.tells = false
        internetGoes()
        assertThat(get("/api/v1/hub")).isEqualTo(200) // it proved itself over the Wi-Fi
        app.until(Slot.BOX)
    }

    @Test
    fun `the app starts like that`() = withRig {
        signedInOnBoth()
        internetGoes()
        val app = start(this)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(calls.last()).isEqualTo("GET $BOX/api/v1/hub Bearer ${atBox.access()}")
        app.until(Slot.BOX)
    }

    @Test
    fun `and hears of the box like that, and signs in there`() = withRig {
        internetGoes()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
    }

    @Test
    fun `coming home to a Wi-Fi without internet`() = withRig {
        signedInOnBoth()
        networks.only(networks.mobile())
        val app = start(this)
        app.switch.settle()
        app.until(Slot.MAIN)
        app.quiet()
        networks.wifi(internet = false) // the default network stays the same
        app.until(Slot.BOX)
        // And leaving again.
        networks.only(networks.default)
        app.until(Slot.MAIN)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
    }

    @Test
    fun `a VPN that doesn't lead home`() = withRig {
        signedInOnBoth()
        networks.makeDefault(networks.join(false, true, NetworkCapabilities.TRANSPORT_WIFI, NetworkCapabilities.TRANSPORT_VPN))
        val app = start(this)
        app.switch.settle()
        app.until(Slot.BOX)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(get("$MAIN/api/v1/hub")).isEqualTo(200)
    }

    @Test
    fun `somebody else's Wi-Fi beside mobile data`() = withRig {
        signedInOnBoth()
        boxKey = "ab".repeat(32)
        internetGoes()
        val app = start(this)
        app.switch.settle()
        app.until(Slot.MAIN)
        app.quiet()
        assertThat(calls.filter { BOX in it }.toSet()).containsExactly("GET $BOX/api/v1/outpost/hello")
    }

    @Test
    fun `the player's requests to the box take the Wi-Fi, and only those`() = withRig {
        val app = browsing()
        assertThat(StreamTokenVault.overHome("$BOX/media/stream/f?token=t")).isNull() // like everything else
        internetGoes()
        eventually { StreamTokenVault.overHome("$BOX/media/stream/f?token=t") != null }
        assertThat(StreamTokenVault.overHome("$MAIN/media/stream/f?token=t")).isNull()
        assertThat(StreamTokenVault.overHome("file:///data/x.mkv")).isNull()
    }

    // ── Strangers ───────────────────────────────────────────────────────────

    /** What the app sends the server in use, to its own address and to "the
     *  server": progress, the end of a session, the event stream, a picture. */
    private fun HomeRig.sendEverything() {
        val body = "{}".toRequestBody()
        val requests = listOf("http://localhost", BOX).flatMap { at ->
            listOf(
                Request.Builder().url("$at/api/v1/items/x/progress").put(body),
                Request.Builder().url("$at/api/v1/transcode/sessions/s?token=t").delete(),
                Request.Builder().url("$at/api/v1/notifications/stream"),
                Request.Builder().url("$at/artwork/x.jpg"),
            )
        }
        for (request in requests) runCatching { client.newCall(request.build()).execute().close() }
    }

    @Test
    fun `after a change of network the box proves itself before it is sent anything`() = withRig {
        val app = browsing()
        boxKey = "ab".repeat(32)
        // The device has changed, and nobody has told the app yet.
        networks.tells = false
        app.otherNetwork(home = true)
        app.playing = Playing.NOW // so it stays with the box
        sendEverything()
        assertThat(calls.filter { BOX in it }.toSet()).containsExactly("GET $BOX/api/v1/outpost/hello")
        // The player's own requests.
        assertThat(StreamTokenVault.mayRequest("$BOX/media/stream/f?token=t")).isFalse()
        assertThat(StreamTokenVault.mayRequest("$MAIN/media/stream/f?token=t")).isTrue()

        // Home again.
        boxKey = KEY
        app.otherNetwork(home = true)
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(StreamTokenVault.mayRequest("$BOX/media/stream/f?token=t")).isTrue()
    }

    @Test
    fun `and after the device slept`() = withRig {
        val app = browsing()
        app.playing = Playing.NOW
        slept = 60_000
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(calls.first()).isEqualTo("GET $BOX/api/v1/outpost/hello")
        calls.clear()
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        assertThat(calls).hasSize(1) // once is enough
        boxKey = "ab".repeat(32)
        slept = 120_000
        sendEverything()
        assertThat(calls.drop(1).filter { BOX in it }.toSet()).containsExactly("GET $BOX/api/v1/outpost/hello")
    }

    @Test
    fun `a stranger that answers 401 doesn't get the refresh token`() = withRig {
        val app = browsing()
        app.playing = Playing.NOW
        // While the request is out, the device goes to another network, and
        // the answer is somebody else's.
        whileAnswering = { path ->
            if (path == "/api/v1/hub") {
                networks.tells = false
                app.otherNetwork(home = true)
                boxKey = "ab".repeat(32)
                atBox.no = 7
            }
        }
        assertThat(get("/api/v1/hub")).isEqualTo(401)
        assertThat(calls.any { "/auth/refresh" in it }).isFalse()
        assertThat(prefs.servers().box.refreshToken).isEqualTo(atBox.refresh(1)) // and it is still signed in
    }

    @Test
    fun `behind a VPN another Wi-Fi is another network too`() = withRig {
        // One that leads to the home as well: all goes through it, and it
        // stays the same whatever is under it.
        networks.makeDefault(networks.join(true, true, NetworkCapabilities.TRANSPORT_WIFI, NetworkCapabilities.TRANSPORT_VPN))
        val app = browsing()
        app.playing = Playing.NOW
        boxKey = "ab".repeat(32)
        networks.tells = false
        val vpn = networks.default!!
        networks.wifi()
        sendEverything()
        assertThat(networks.default).isSameInstanceAs(vpn)
        assertThat(calls.filter { BOX in it }.toSet()).containsExactly("GET $BOX/api/v1/outpost/hello")
    }

    @Test
    fun `what the box proved doesn't hold for long without another answer`() = withRig {
        val app = browsing()
        app.playing = Playing.NOW
        repeat(3) {
            app.ahead += 40_000
            assertThat(get("/api/v1/hub")).isEqualTo(200)
        }
        assertThat(calls.any { "/outpost/hello" in it }).isFalse() // each answer counts
        app.ahead += 60_000
        boxKey = "ab".repeat(32)
        calls.clear()
        sendEverything()
        assertThat(calls.filter { BOX in it }.toSet()).containsExactly("GET $BOX/api/v1/outpost/hello")
    }

    @Test
    fun `a player that is left over doesn't ask for the box's urls anywhere else`() = withRig {
        homes = home(addresses = """["$BOX","$BOX_LATER"]""")
        val app = browsing()
        assertThat(StreamTokenVault.mayRequest("$BOX/hls/p.m3u8?token=t")).isTrue()
        app.otherNetwork(home = false)
        app.until(Slot.MAIN)
        assertThat(StreamTokenVault.mayRequest("$BOX/hls/p.m3u8?token=t")).isFalse()
        assertThat(StreamTokenVault.mayRequest("$MAIN/hls/p.m3u8?token=t")).isTrue()
        assertThat(StreamTokenVault.mayRequest("https://example.com/logo.png")).isTrue()

        // Home again, where the box has another address by now.
        moved = true
        app.otherNetwork(home = true)
        app.until(Slot.BOX)
        assertThat(StreamTokenVault.mayRequest("$BOX_LATER/hls/p.m3u8?token=t")).isTrue()
        assertThat(StreamTokenVault.mayRequest("$BOX/hls/p.m3u8?token=t")).isFalse()

        // And when the app has forgotten it.
        prefs.clearAuth()
        auth.invalidateCache()
        moved = false
        calls.clear()
        for (at in listOf(BOX, BOX_LATER)) {
            assertThat(StreamTokenVault.mayRequest("$at/hls/p.m3u8?token=t")).isFalse()
            assertThat(runCatching { get("$at/artwork/x.jpg?token=t") }.exceptionOrNull()).isInstanceOf(IOException::class.java)
        }
        // A look for the box can have been under way when they signed out. It
        // asks for the proof, and says nothing.
        assertThat(calls.filter { "/outpost/hello" !in it }).isEmpty()
        // Unless it is the server that somebody signs in on.
        prefs.setServerUrl(BOX)
        assertThat(StreamTokenVault.mayRequest("$BOX/hls/p.m3u8?token=t")).isTrue()
    }

    // ── The end of a film ───────────────────────────────────────────────────

    /** Where the film stopped. */
    private fun HomeRig.sayStopped() = runCatching {
        val body = "{}".toRequestBody()
        client.newCall(Request.Builder().url("http://localhost/api/v1/items/$FILM/progress").put(body).build()).execute().close()
    }

    @Test
    fun `goes to the server that it played from, whichever is in use by then`() = withRig {
        val app = browsing()
        assertThat(get("/api/v1/items/$FILM")).isEqualTo(200)
        val transcodes = TranscodeRepository(api, items)
        val session = transcodes.start(FILM, height = 0, positionMs = 0)
        app.playing = Playing.NOW // or it goes back to the box by itself
        assertThat(app.switch.use(Slot.MAIN)).isTrue()
        app.until(Slot.MAIN)
        calls.clear()
        sayStopped()
        transcodes.stop(session.session_id, session.token)
        assertThat(calls.filter { "hello" !in it }).containsExactly(
            "PUT $BOX/api/v1/items/$FILM/progress Bearer ${atBox.access()}",
            "DELETE $BOX/api/v1/transcode/sessions/${session.session_id} Bearer ${atBox.access()}",
        ).inOrder()
    }

    @Test
    fun `and to nobody when the box isn't there, or forgotten`() = withRig {
        val app = browsing()
        get("/api/v1/items/$FILM")
        val transcodes = TranscodeRepository(api, items)
        val session = transcodes.start(FILM, height = 0, positionMs = 0)
        app.otherNetwork(home = false)
        app.until(Slot.MAIN)
        repeat(2) {
            calls.clear()
            sayStopped()
            transcodes.stop(session.session_id, session.token)
            assertThat(calls.filter { "/progress" in it || "/sessions/" in it }).isEmpty()
            prefs.forgetHomeBox("anna")
            auth.invalidateCache()
        }
        // What is fetched from the main server is the main server's.
        assertThat(get("/api/v1/items/$OTHER_FILM")).isEqualTo(200)
        assertThat(calls.last()).startsWith("GET $MAIN/api/v1/items/$OTHER_FILM")
    }

    @Test
    fun `a second activity that comes before the first one goes is the app still`() = withRig {
        homes = "[]"
        val interruption = object : Interruption(mockk(relaxed = true), mockk(relaxed = true)) {}
        val switch = ServerSwitch(prefs, repository(), network, interruption, { mockk(relaxed = true) })
        switch.scope = scope
        switch.clock = { 0L }
        switch.onVisible()
        switch.onVisible()
        switch.onHidden()
        assertThat(interruption.visible).isTrue()
        switch.onHidden()
        assertThat(interruption.visible).isFalse()
        switch.onVisible()
        assertThat(interruption.visible).isTrue()
    }

    // ── Opened from outside ─────────────────────────────────────────────────

    @Test
    fun `what is opened from outside plays from its own server, whatever is being decided`() = withRig {
        signedInOnBoth()
        val app = start(this)
        // The launcher's tile is from the main server; the box is there.
        app.playing = Playing.NOW // from the start: Interruption.opening
        assertThat(app.switch.use(Slot.MAIN)).isTrue()
        app.until(Slot.MAIN)
        app.quiet()
        app.until(Slot.MAIN)
        app.playing = Playing.NOTHING
        app.switch.onHidden()
        delay(50)
        app.switch.onVisible()
        app.until(Slot.BOX) // it finds its way back

        assertThat(app.switch.use(Slot.BOX)).isTrue()
        boxUp = false
        assertThat(app.switch.use(Slot.MAIN)).isTrue()
        assertThat(app.switch.use(Slot.BOX)).isFalse()
        app.until(Slot.MAIN)
    }

    @Test
    fun `a decision that is under way doesn't come after it`() = withRig {
        signedInOnBoth()
        boxUp = false
        val app = start(this)
        app.switch.settle()
        app.until(Slot.MAIN)
        boxUp = true
        // The box answers just when somebody presses a tile.
        whileAnswering = { path -> if (path == "/api/v1/outpost/hello") app.playing = Playing.NOW }
        app.switch.onHidden()
        delay(50)
        app.switch.onVisible()
        assertThat(app.switch.use(Slot.MAIN)).isTrue()
        app.quiet()
        app.until(Slot.MAIN)
        assertThat(app.changes).isEqualTo(0)
    }

    private companion object {
        const val FILM = "dd96ccf9-a3b6-8866-a11e-67caf475cd09"
        const val OTHER_FILM = "a66c7bbd-c756-4ed8-96f4-245bd83c368d"
    }
}
