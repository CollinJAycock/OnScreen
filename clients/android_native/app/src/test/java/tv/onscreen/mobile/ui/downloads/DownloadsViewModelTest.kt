package tv.onscreen.mobile.ui.downloads

import com.google.common.truth.Truth.assertThat
import io.mockk.coEvery
import io.mockk.every
import io.mockk.mockk
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.test.UnconfinedTestDispatcher
import kotlinx.coroutines.test.resetMain
import kotlinx.coroutines.test.setMain
import org.junit.After
import org.junit.Before
import org.junit.Test
import tv.onscreen.mobile.data.downloads.DownloadManifest
import tv.onscreen.mobile.data.home.Slot

@OptIn(ExperimentalCoroutinesApi::class)
class DownloadsViewModelTest {
    @Before fun setUp() = Dispatchers.setMain(UnconfinedTestDispatcher())

    @After fun tearDown() = Dispatchers.resetMain()

    /** The app opened here because there was no network; this is what shows
     *  the way to the library. */
    @Test
    fun `the box at home is as good as the internet`() {
        val internet = MutableStateFlow(false)
        val slot = MutableStateFlow(Slot.BOX)
        val answers = MutableStateFlow(false)
        val vm = DownloadsViewModel(
            mockk {
                every { store } returns mockk {
                    every { state } returns MutableStateFlow(DownloadManifest())
                    coEvery { load() } returns Unit
                }
            },
            mockk { every { isOnline } returns internet },
            mockk { every { this@mockk.slot } returns slot },
            mockk { every { boxAnswers } returns answers },
        )
        assertThat(vm.isOnline.value).isFalse()
        answers.value = true
        assertThat(vm.isOnline.value).isTrue()
        // It is there, but the main server is in use.
        slot.value = Slot.MAIN
        assertThat(vm.isOnline.value).isFalse()
        internet.value = true
        assertThat(vm.isOnline.value).isTrue()
    }
}
