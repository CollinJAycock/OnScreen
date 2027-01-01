package tv.onscreen.android.data.prefs

import android.content.Context
import com.google.common.truth.Truth.assertThat
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import org.junit.Before
import org.junit.Test
import tv.onscreen.android.data.home.HomeRig
import tv.onscreen.android.data.home.Slot
import java.io.File
import java.io.IOException

/**
 * ServerPrefs over a real DataStore file (the Context is a stub pointing it at
 * a temp directory). AndroidKeyStore doesn't exist on the JVM, so TokenCrypto
 * falls back to storing the tokens as written — the compare logic is the same.
 */
class ServerPrefsAuthTest {

    private lateinit var prefs: ServerPrefs

    @Before
    fun setUp() {
        val ctx = mockk<Context>(relaxed = true)
        every { ctx.applicationContext } returns ctx
        every { ctx.filesDir } returns filesDir
        every { ctx.cacheDir } returns cacheDir
        prefs = ServerPrefs(ctx)
        runBlocking { prefs.clearAll() }
    }

    @Test
    fun `the no-refresh-token clear leaves a sign-in stored meanwhile alone`() = runBlocking {
        // TokenAuthenticator read no refresh token, then a sign-in stored its
        // pair before the clear ran.
        prefs.setTokens("fresh-access", "fresh-refresh")
        prefs.setUser("u1", "alice")

        assertThat(prefs.dropSignIn(Slot.MAIN, null)).isFalse()

        assertThat(prefs.getAccessToken()).isEqualTo("fresh-access")
        assertThat(prefs.getRefreshToken()).isEqualTo("fresh-refresh")
        assertThat(prefs.isLoggedIn.first()).isTrue()
    }

    @Test
    fun `a rejected refresh token clears only while it is still the stored one`() = runBlocking {
        prefs.setTokens("new-access", "new-refresh")

        // The authenticator's refresh used the previous token: not ours to clear.
        assertThat(prefs.dropSignIn(Slot.MAIN, "old-refresh")).isFalse()
        assertThat(prefs.isLoggedIn.first()).isTrue()

        assertThat(prefs.dropSignIn(Slot.MAIN, "new-refresh")).isTrue()
        assertThat(prefs.getAccessToken()).isNull()
        assertThat(prefs.getRefreshToken()).isNull()
        assertThat(prefs.isLoggedIn.first()).isFalse()
    }

    @Test
    fun `with still no refresh token stored the no-refresh-token clear signs out`() = runBlocking {
        prefs.setUser("u1", "alice")

        assertThat(prefs.dropSignIn(Slot.MAIN, null)).isTrue()
        assertThat(prefs.userId.first()).isNull()
    }

    @Test
    fun `a sign-out that can't be stored is an error, not a sign-out`() = runBlocking {
        prefs.setTokens("access", "refresh")
        prefs.setUser("u1", "alice")
        val picture = File(cacheDir, "artwork/poster").apply { parentFile!!.mkdirs(); writeText("x") }
        // The store writes its file anew under this name: a disk that is full
        // refuses it.
        val inTheWay = File(filesDir, "datastore/server_prefs.preferences_pb.tmp/x").apply { mkdirs() }
        try {
            for (signOut in listOf<suspend () -> Unit>({ prefs.clearAuth() }, { prefs.clearAll() }, { prefs.dropSignIn(Slot.MAIN, "refresh") })) {
                assertThat(runCatching { signOut() }.exceptionOrNull()).isInstanceOf(IOException::class.java)
                assertThat(prefs.isLoggedIn.first()).isTrue()
            }
            assertThat(picture.exists()).isFalse() // it made what room it could
        } finally {
            inTheWay.parentFile!!.deleteRecursively()
        }
        prefs.clearAuth()
        assertThat(prefs.isLoggedIn.first()).isFalse()
        assertThat(prefs.getRefreshToken()).isNull()
    }

    private companion object {
        /** One directory for the run: the DataStore delegate is a process-wide
         *  singleton bound to the first Context's file. */
        val filesDir: File get() = HomeRig.filesDir
        val cacheDir: File get() = File(filesDir, "cache")
    }
}
