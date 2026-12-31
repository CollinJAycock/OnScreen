package tv.onscreen.android.data.home

import com.google.common.truth.Truth.assertThat
import io.mockk.mockk
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.test.UnconfinedTestDispatcher
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Before
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class InterruptionTest {
    private var now = 1_000L
    private val interruption = Interruption(mockk(relaxed = true)).apply { clock = { now } }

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
}
