package tv.onscreen.android.data.home

import com.google.common.truth.Truth.assertThat
import com.google.common.truth.Truth.assertWithMessage
import io.mockk.coEvery
import io.mockk.mockk
import kotlinx.coroutines.runBlocking
import okhttp3.mockwebserver.MockResponse
import org.junit.Test
import tv.onscreen.android.data.prefs.ServerPrefs
import java.io.IOException

/** The same cases as clients/webos/src/lib/home.test.ts. */
class HomeRepositoryTest {

    /** The box's address, over the network the device is on. */
    private val HomeRig.here get() = Place(BOX, network.ways().single())

    private suspend fun HomeRig.find(home: HomeRepository): String? {
        val s = prefs.servers()
        return home.findBox(s.home!!, s.main.userId!!, s.box.origin)?.address
    }

    @Test
    fun `hears of it, signs in there without anybody typing, and only once`() = withRig {
        val home = repository()
        assertThat(home.learn()).isTrue()

        val s = prefs.servers()
        assertThat(s.inUse).isEqualTo(Slot.MAIN) // using it is ServerSwitch's
        assertThat(s.home?.name).isEqualTo("Cabin")
        assertThat(s.box.url).isEqualTo(BOX)
        assertThat(s.box.userId).isEqualTo("anna")
        assertThat(s.samePerson).isTrue()
        assertThat(calls).contains("POST $MAIN/api/v1/auth/pair/claim Bearer ${atMain.access()}")
        assertThat(calls).contains("GET $BOX/api/v1/auth/pair/poll Bearer device")
        // The code is approved only as one of this box's.
        assertThat(sent["/api/v1/auth/pair/claim"]).isEqualTo("""{"pin":"123456","device_name":"Test TV","outpost":"o1"}""")
        assertThat(sent["/api/v1/auth/pair/code"]).isEqualTo("{}")
        // What the main server gave the app never goes to the box, and the
        // other way round.
        assertThat(calls.filter { BOX in it && "-main-" in it }).isEmpty()
        assertThat(calls.filter { MAIN in it && "-box-" in it }).isEmpty()

        calls.clear()
        assertThat(home.learn()).isTrue()
        assertThat(calls.any { "/auth/pair/" in it }).isFalse()
    }

    @Test
    fun `is found without the main server, and not when it's away`() = withRig {
        val home = repository()
        home.learn()
        mainUp = false
        assertThat(find(home)).isEqualTo(BOX)
        boxUp = false
        assertThat(find(home)).isNull()
    }

    @Test
    fun `says nothing to another server at the same address`() = withRig {
        boxKey = "ab".repeat(32)
        val home = repository()
        assertThat(home.proves(here, KEY, "anna")).isFalse()
        assertThat(home.learn()).isFalse()
        assertThat(prefs.servers().box.signedIn).isFalse()
        assertThat(calls.filter { BOX in it && "/outpost/hello" !in it }).isEmpty()
        assertThat(home.findBox(HomeBox("", "", "x", listOf(BOX)), "anna")).isNull()
    }

    @Test
    fun `the answer of another person's box is none`() = withRig {
        // Each person has a key of their own, and the box signs who asked.
        val home = repository()
        assertThat(home.proves(here, KEY, "anna")).isTrue()
        boxKey = KEY.reversed()
        assertThat(home.proves(here, KEY, "anna")).isFalse()
    }

    @Test
    fun `stays at the address it was found at while that answers`() = withRig {
        val box = HomeBox("o1", "Cabin", KEY, listOf("http://192.168.1.99:7070", BOX))
        assertThat(repository().findBox(box, "anna", known = BOX)?.address).isEqualTo(BOX)
        assertThat(repository().findBox(box, "anna", known = "http://192.168.1.99:7070")?.address).isEqualTo(BOX)
        assertThat(repository().findBox(box.copy(addresses = emptyList()), "anna", known = BOX)).isNull()
    }

    @Test
    fun `tells the main server that this device cannot reach the box, and when it can again`() = withRig {
        boxUp = false
        homes = home(near = "null") // a TV never leaves the home, so it says so all the same
        val first = repository()
        assertThat(first.learn()).isFalse()
        first.learn()
        assertThat(calls.filter { "/outposts/o1/tried" in it }).hasSize(1)
        val miss = sent["/api/v1/outposts/o1/tried"]!!
        val id = Regex(""""device_id":"([^"]*)"""").find(miss)!!.groupValues[1]
        assertThat(id).matches("[0-9a-f]{32}")
        assertThat(miss).isEqualTo(
            """{"device_id":"$id","device":"Test TV","address":"http://192.168.1.99:7070","reached":false,"stays":$STAYS}""",
        )

        boxUp = true
        val next = repository() // the app was started again
        assertThat(next.learn()).isTrue()
        assertThat(sent["/api/v1/outposts/o1/tried"]).contains(""""device_id":"$id"""")
        assertThat(sent["/api/v1/outposts/o1/tried"]).contains(""""reached":true""")
        calls.clear()
        next.learn()
        assertThat(calls.any { "/tried" in it }).isFalse()
        // The page of the box lists each device once, for good.
        prefs.clearAll()
        assertThat(prefs.deviceId()).isEqualTo(id)
    }

    @Test
    fun `approves nothing that the box says the main server does not know`() = withRig {
        onMain = false
        assertThat(repository().learn()).isFalse()
        assertThat(calls.any { "/auth/pair/claim" in it }).isFalse()
    }

    @Test
    fun `keeps nothing of it for somebody who has signed out meanwhile`() = withRig {
        whileAnswering = { path -> if (path == "/api/v1/outposts/home") runBlocking { prefs.clearAuth() } }
        assertThat(repository().learn()).isFalse()
        assertThat(prefs.servers().home).isNull()
        // Nor for the next one, and theirs isn't forgotten for the first one's
        // sake.
        prefs.setTokens("another", "one", null)
        prefs.setUser("ben", "ben")
        assertThat(prefs.servers().home).isNull()
        assertThat(prefs.saveHomeBox(HomeBox("o2", "Bens", KEY, listOf(BOX)), "ben")).isTrue()
        prefs.forgetHomeBox("anna")
        assertThat(prefs.servers().home?.id).isEqualTo("o2")
    }

    @Test
    fun `does not look for it away from home, and keeps it`() = withRig {
        homes = home(near = "false")
        assertThat(repository().learn()).isFalse()
        assertThat(calls.any { "192.168." in it }).isFalse()
        assertThat(prefs.servers().home?.name).isEqualTo("Cabin") // for the next time at home

        homes = home(near = "null")
        networks.only(networks.mobile())
        assertThat(repository().learn()).isFalse()
        assertThat(calls.any { "192.168." in it || "/tried" in it }).isFalse()
    }

    @Test
    fun `forgets a box that is gone, or was set up again`() = withRig {
        repository().learn()
        prefs.useBox(BOX)
        homes = home(key = "cd".repeat(32))
        repository().learn()
        var s = prefs.servers()
        assertThat(s.box.signedIn).isFalse()
        assertThat(s.inUse).isEqualTo(Slot.MAIN)
        assertThat(s.main.accessToken).isEqualTo(atMain.access())
        assertThat(s.home?.key).isEqualTo("cd".repeat(32))

        homes = "[]"
        repository().learn()
        s = prefs.servers()
        assertThat(s.home).isNull()
        assertThat(s.main.signedIn).isTrue()
    }

    @Test
    fun `an older main server has no box, and what isn't an answer of ours says nothing about it`() = withRig {
        repository().learn()
        val page = "<html><body>404 page not found</body></html>"
        val odd = listOf(
            // The proxy in front of a main server that is down.
            MockResponse().setResponseCode(404).setHeader("Content-Type", "text/html").setBody(page),
            MockResponse().setResponseCode(404).setHeader("Content-Type", "text/plain; charset=utf-8").setBody("404 page not found"),
            MockResponse().setResponseCode(404),
            MockResponse().setResponseCode(404).setHeader("Content-Type", "application/json").setBody(page),
            MockResponse().setResponseCode(404).setHeader("Content-Type", "application/json").setBody("[]"),
            MockResponse().setResponseCode(502).setHeader("Content-Type", "text/html").setBody(page),
            MockResponse().setResponseCode(503),
            // A hotel's sign-in page, and others' JSON.
            MockResponse().setHeader("Content-Type", "text/html").setBody(page),
            MockResponse().setHeader("Content-Type", "application/json").setBody("{}"),
            MockResponse().setHeader("Content-Type", "application/json").setBody("""{"data":null}"""),
            MockResponse().setHeader("Content-Type", "application/json").setBody("""{"data":{"id":"x"}}"""),
            MockResponse().setHeader("Content-Type", "application/json").setBody("""{"data":[{"id":"x","key":"not a key"}]}"""),
            MockResponse().setHeader("Content-Type", "application/json").setBody("""{"data":""" + "[".repeat(100_000)),
            MockResponse().setHeader("Content-Type", "application/json").setBody("""{"x":""" + "[{\"a\":".repeat(50_000)),
            MockResponse(),
        )
        for ((i, answer) in odd.withIndex()) {
            homesAnswer = answer
            assertWithMessage("$i").that(repository().learn()).isFalse()
            val s = prefs.servers()
            assertWithMessage("$i").that(s.home?.key).isEqualTo(KEY)
            assertWithMessage("$i").that(s.samePerson).isTrue()
        }

        homesAnswer = null
        homesCode = 404
        repository().learn()
        assertThat(prefs.servers().home).isNull()
    }

    @Test
    fun `a sign-in for somebody else isn't kept`() = withRig {
        val home = repository()
        boxUp = false
        home.learn()
        boxUp = true
        // Signed out, and somebody else in, while the code was on its way.
        val box = prefs.servers().home!!
        prefs.setTokens("access-ben", "refresh-ben")
        prefs.setUser("ben", "ben")
        assertThat(prefs.signInOnBox(box, BOX, "a", "r", null, "anna", "anna")).isFalse()
        assertThat(prefs.servers().box.signedIn).isFalse()
    }

    @Test
    fun `the main server's sign-in is renewed while the box is in use, but not often`() = withRig {
        val home = repository()
        home.learn()
        prefs.useBox(BOX)
        // By the time that it was stored with: this machine's clock can be put
        // back while the test runs.
        val stored = prefs.servers().main.renewedAt
        home.keepMainSignIn(stored + 1)
        assertThat(atMain.refreshes).isEqualTo(0)

        val later = stored + HomeRepository.RENEW_AFTER_MS + 1
        mainUp = false
        home.keepMainSignIn(later) // not there: the next time
        assertThat(prefs.servers().main.refreshToken).isEqualTo(atMain.refresh(1))
        mainUp = true
        homes = home(addresses = """["$BOX"]""")
        home.keepMainSignIn(later)

        val s = prefs.servers()
        assertThat(atMain.refreshes).isEqualTo(1)
        assertThat(atMain.reused).isEqualTo(0)
        assertThat(s.inUse).isEqualTo(Slot.BOX)
        assertThat(s.main.refreshToken).isEqualTo(atMain.refresh(2))
        assertThat(s.box.refreshToken).isEqualTo(atBox.refresh(1))
        // And it asked where the box is now.
        assertThat(s.home?.addresses).containsExactly(BOX)
    }

    @Test
    fun `an odd proof is none`() = withRig {
        val odd = listOf(
            """{"data":{"proof":"\\ud800"}}""", """{"data":{"proof":null}}""", """{"data":[]}""", "null", "",
            """{"data":{"proof":""" + "[".repeat(100_000), """{"data":{"proof":{"proof":"x"}}}""",
        )
        for (body in odd) {
            helloAnswer = MockResponse().setHeader("Content-Type", "application/json").setBody(body)
            assertWithMessage(body.take(40)).that(repository().proves(here, KEY, "anna")).isFalse()
        }
        helloAnswer = MockResponse().setResponseCode(302).setHeader("Location", "$MAIN/api/v1/hub")
        assertThat(repository().proves(here, KEY, "anna")).isFalse()
        assertThat(calls.any { "/hub" in it }).isFalse()
    }

    @Test
    fun `a full disk is no reason to fall over`() = withRig {
        val servers = prefs.servers()
        val full = mockk<ServerPrefs> {
            coEvery { servers() } returns servers
            coEvery { saveHomeBox(any(), any()) } throws IOException("no space left on device")
        }
        assertThat(repository(full).learn()).isFalse()
        // Later on, when the sign-in on the box is to be kept.
        prefs.clock = { throw IOException("no space left on device") }
        assertThat(repository().learn()).isFalse()
        assertThat(calls.any { "/auth/pair/poll" in it }).isTrue()
        assertThat(prefs.servers().box.signedIn).isFalse()
    }

    private companion object {
        const val STAYS = true
    }
}
