package tv.onscreen.mobile.data.device

import com.google.common.truth.Truth.assertThat
import org.junit.Test

class DeviceNameTest {
    @Test
    fun `a name that somebody recognises`() {
        assertThat(DeviceName.of("samsung", "SM-S721B")).isEqualTo("Samsung SM-S721B")
        assertThat(DeviceName.of("Google", "Pixel 8")).isEqualTo("Google Pixel 8")
        assertThat(DeviceName.of("OnePlus", "ONEPLUS A6003")).isEqualTo("ONEPLUS A6003")
        assertThat(DeviceName.of("Google", " ")).isEqualTo("Google")
        assertThat(DeviceName.of(null, null)).isEqualTo("Android")
    }
}
