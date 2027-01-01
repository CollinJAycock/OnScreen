package tv.onscreen.mobile.data.home

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.test.UnconfinedTestDispatcher
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Assume.assumeTrue
import org.junit.Before
import org.junit.Test
import tv.onscreen.mobile.BuildConfig
import tv.onscreen.mobile.cast.CastPlaybackController

@OptIn(ExperimentalCoroutinesApi::class)
class InterruptionTest {
    private var now = 1_000L
    private val cast = MutableStateFlow(CastPlaybackController.State())
    private val items = mockk<ItemServers> { coEvery { playsWithout(any()) } answers { firstArg<String>() == "download" } }
    private val interruption = Interruption({ mockk { every { state } returns cast } }, items).apply { clock = { now } }

    @Before fun setUp() = Dispatchers.setMain(UnconfinedTestDispatcher())

    @After fun tearDown() = Dispatchers.resetMain()

    @Test
    fun `a player in front plays, and behind another app it is paused`() = runBlocking {
        assertThat(interruption.playing()).isEqualTo(Playing.NOTHING)
        interruption.playerInFront = true
        assertThat(interruption.playing()).isEqualTo(Playing.PAUSED)
        interruption.visible = true
        assertThat(interruption.playing()).isEqualTo(Playing.NOW)
        interruption.playerInFront = false
        assertThat(interruption.playing()).isEqualTo(Playing.NOTHING)
    }

    @Test
    fun `what is about to play counts from the start, but not for good`() = runBlocking {
        interruption.opening()
        assertThat(interruption.playing()).isEqualTo(Playing.NOW)
        now += 10_000 // it never came to it
        assertThat(interruption.playing()).isEqualTo(Playing.NOTHING)
    }

    @Test
    fun `a cast goes on without the phone, but not one in front`() = runBlocking {
        assumeTrue(BuildConfig.CAST_ENABLED) // not on a Quest
        cast.value = CastPlaybackController.State(itemId = "film")
        assertThat(interruption.playing()).isEqualTo(Playing.WITHOUT_IT)
        interruption.playerInFront = true
        interruption.playerItem = "film"
        interruption.visible = true
        assertThat(interruption.playing()).isEqualTo(Playing.NOW)
    }

    @Test
    fun `a download needs no server`() = runBlocking {
        interruption.playerInFront = true
        interruption.playerItem = "film"
        assertThat(interruption.playing()).isEqualTo(Playing.PAUSED)
        interruption.playerItem = "download"
        assertThat(interruption.playing()).isEqualTo(Playing.WITHOUT_IT)
        interruption.visible = true
        assertThat(interruption.playing()).isEqualTo(Playing.WITHOUT_IT)
    }
}
