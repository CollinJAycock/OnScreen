package tv.onscreen.android.data.home

import com.google.common.truth.Truth.assertThat
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withContext
import okhttp3.mockwebserver.MockResponse
import org.junit.Test
import tv.onscreen.android.data.api.ServerGate
import tv.onscreen.android.data.api.TokenRefresher

/** Two sign-ins, and a refresh token of each that must never be used twice. */
class TwoSignInsTest {

    /** Signed in on both, with the main server in use. */
    private fun withBoth(body: suspend HomeRig.() -> Unit) = withRig {
        polls = 1 // the box has the sign-in ready at once
        repository().learn()
        calls.clear()
        body()
    }

    @Test
    fun `changing swaps both at once, and each server only ever sees its own token`() = withBoth {
        assertThat(prefs.useBox(BOX)).isTrue()
        assertThat(prefs.getServerUrl()).isEqualTo(BOX)
        assertThat(prefs.getAccessToken()).isEqualTo(atBox.access())
        assertThat(prefs.boxInUse.first()).isEqualTo("Cabin")
        assertThat(prefs.isLoggedIn.first()).isTrue()
        auth.invalidateCache()
        assertThat(get("/api/v1/hub")).isEqualTo(200)
        // A request of the old screen, still on its way to the main server.
        assertThat(get("$MAIN/api/v1/hub")).isEqualTo(200)
        assertThat(calls).containsExactly(
            "GET $BOX/api/v1/hub Bearer ${atBox.access()}", "GET $MAIN/api/v1/hub Bearer ${atMain.access()}",
        ).inOrder()

        prefs.useMain()
        assertThat(prefs.getServerUrl()).isEqualTo(MAIN)
        assertThat(prefs.getAccessToken()).isEqualTo(atMain.access())
        assertThat(prefs.boxInUse.first()).isNull()
        assertThat(prefs.servers().box.accessToken).isEqualTo(atBox.access())
    }

    @Test
    fun `never as somebody else`() = withBoth {
        prefs.setTokens("access-ben", "refresh-ben")
        prefs.setUser("ben", "ben")
        assertThat(prefs.servers().samePerson).isFalse()
        assertThat(prefs.useBox(BOX)).isFalse()
        assertThat(prefs.getServerUrl()).isEqualTo(MAIN)
    }

    @Test
    fun `a renewal that is out while the servers are swapped is stored with its own server`() = withBoth {
        prefs.useBox(BOX)
        auth.invalidateCache()
        // The box's access token has run out, and the app changes to the main
        // server before the new one is here.
        whileRenewing = { runBlocking { prefs.useMain() } }
        atBox.no = 5
        prefs.renewTokens(atBox.refresh(1), "expired", atBox.refresh(5), null, "anna", "anna")

        assertThat(get("$BOX/api/v1/hub")).isEqualTo(200)

        val s = prefs.servers()
        assertThat(s.inUse).isEqualTo(Slot.MAIN)
        assertThat(s.current.refreshToken).isEqualTo(atMain.refresh(1))
        assertThat(s.box.refreshToken).isEqualTo(atBox.refresh(6))
        assertThat(calls.filter { "auth/refresh" in it }).containsExactly("POST $BOX/api/v1/auth/refresh")
        assertThat(atBox.reused + atMain.reused).isEqualTo(0)
    }

    @Test
    fun `the main server's renewal while the box is in use doesn't touch the box's`() = withBoth {
        prefs.useBox(BOX)
        whileRenewing = { runBlocking { prefs.useMain(); prefs.useBox(BOX) } }
        val got = refresher.renew(Slot.MAIN, atMain.access())
        assertThat(got).isInstanceOf(TokenRefresher.Result.Renewed::class.java)
        val s = prefs.servers()
        assertThat(s.main.refreshToken).isEqualTo(atMain.refresh(2))
        assertThat(s.box.refreshToken).isEqualTo(atBox.refresh(1))
        assertThat(s.inUse).isEqualTo(Slot.BOX)
    }

    @Test
    fun `many requests at once renew once`() = withBoth {
        atMain.no = 3 // every request with the stored token gets a 401
        prefs.renewTokens(atMain.refresh(1), "expired", atMain.refresh(3), null, "anna", "anna")
        auth.invalidateCache()
        val codes = withContext(Dispatchers.IO) {
            (List(8) { async { get("/api/v1/hub") } } + async { if (repository().learn()) 200 else 0 }).awaitAll()
        }
        assertThat(codes.toSet()).containsExactly(200)
        assertThat(atMain.refreshes).isEqualTo(1)
        assertThat(atMain.reused).isEqualTo(0)
    }

    @Test
    fun `refused by the main server signs out, and forgets the box`() = withBoth {
        prefs.useBox(BOX)
        atMain.dead = true
        assertThat(refresher.renew(Slot.MAIN, atMain.access())).isEqualTo(TokenRefresher.Result.Rejected)
        val s = prefs.servers()
        assertThat(prefs.isLoggedIn.first()).isFalse()
        assertThat(s.inUse).isEqualTo(Slot.MAIN)
        assertThat(s.main.url).isEqualTo(MAIN) // to sign in on again
        assertThat(s.home).isNull()
        assertThat(s.box.url).isNull()
        assertThat(s.box.refreshToken).isNull()
    }

    @Test
    fun `refused by the box, only that sign-in goes, and it isn't tried again`() = withBoth {
        prefs.useBox(BOX)
        auth.invalidateCache()
        val refused = ArrayList<String?>()
        gate = object : ServerGate {
            override fun refusedByBox(refreshToken: String?) { refused += refreshToken }
        }
        atBox.dead = true
        atBox.no = 9
        assertThat(get("/api/v1/hub")).isEqualTo(401)
        assertThat(get("/api/v1/hub")).isEqualTo(401)
        assertThat(atBox.refreshes).isEqualTo(1)
        assertThat(refused.toSet()).containsExactly(atBox.refresh(1))

        assertThat(prefs.dropSignIn(Slot.BOX, refused.first())).isTrue()
        val s = prefs.servers()
        assertThat(s.inUse).isEqualTo(Slot.MAIN)
        assertThat(s.current.accessToken).isEqualTo(atMain.access())
        assertThat(s.box.signedIn).isFalse()
        assertThat(s.home?.name).isEqualTo("Cabin") // to sign in there anew
        assertThat(prefs.isLoggedIn.first()).isTrue()
    }

    @Test
    fun `a refusal that isn't OnScreen's changes nothing`() = withBoth {
        prefs.useBox(BOX)
        val refused = ArrayList<String?>()
        gate = object : ServerGate {
            override fun refusedByBox(refreshToken: String?) { refused += refreshToken }
        }
        for (answer in listOf(
            page(403), page(401), MockResponse().setResponseCode(403),
            MockResponse().setResponseCode(403).setHeader("Content-Type", "application/json").setBody("""{"error":"access denied"}"""),
        )) {
            insteadOfRenewal = answer
            for (slot in Slot.entries) {
                val used = prefs.servers()[slot].accessToken
                assertThat(refresher.renew(slot, used)).isEqualTo(TokenRefresher.Result.Failed)
            }
        }
        val s = prefs.servers()
        assertThat(s.inUse).isEqualTo(Slot.BOX)
        assertThat(s.samePerson).isTrue()
        assertThat(s.home?.name).isEqualTo("Cabin")
        assertThat(refused).isEmpty()

        // And OnScreen's own is one, 403 like 401.
        insteadOfRenewal = verdict(403)
        assertThat(refresher.renew(Slot.MAIN, s.main.accessToken)).isEqualTo(TokenRefresher.Result.Rejected)
        assertThat(prefs.isLoggedIn.first()).isFalse()
    }

    @Test
    fun `no answer changes nothing`() = withBoth {
        mainUp = false
        assertThat(refresher.renew(Slot.MAIN, atMain.access())).isEqualTo(TokenRefresher.Result.Failed)
        assertThat(prefs.servers().main.refreshToken).isEqualTo(atMain.refresh(1))
    }

    @Test
    fun `signing out while a renewal is out ends what that gave`() = withBoth {
        var was: Servers? = null
        whileRenewing = {
            if (was == null) runBlocking {
                was = prefs.servers()
                prefs.clearAuth()
            }
        }
        // The token is retired by then: using it again would sign the user
        // out on all their devices.
        assertThat(refresher.renew(Slot.MAIN, atMain.access())).isEqualTo(TokenRefresher.Result.Failed)
        assertThat(prefs.isLoggedIn.first()).isFalse()
        refresher.revoke(Slot.MAIN, was!!.main)
        assertThat(atMain.reused).isEqualTo(0)
        assertThat(atMain.revoked).isEqualTo(atMain.refresh(3))
    }

    @Test
    fun `the main server moving behind TLS never changes the box's address`() = withBoth {
        prefs.useBox(BOX)
        prefs.moveMainServer(BOX, "https://192.168.1.20:7070")
        assertThat(prefs.servers().box.url).isEqualTo(BOX)
        prefs.moveMainServer(MAIN, "https://203.0.113.7:7070")
        assertThat(prefs.servers().main.url).isEqualTo("https://203.0.113.7:7070")
        assertThat(prefs.getServerUrl()).isEqualTo(BOX)
    }
}
