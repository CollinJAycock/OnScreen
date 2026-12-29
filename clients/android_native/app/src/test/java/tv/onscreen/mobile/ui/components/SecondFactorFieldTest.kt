package tv.onscreen.mobile.ui.components

import androidx.compose.ui.text.input.KeyboardType
import com.google.common.truth.Truth.assertThat
import org.junit.Test

class SecondFactorFieldTest {

    // "KTX4M-9QRWD" can't be typed on the keypad that the six digits get.
    @Test
    fun `a recovery code gets a keyboard with letters, the six digits keep their keypad`() {
        assertThat(secondFactorKeyboard(recovery = true)).isEqualTo(KeyboardType.Password)
        assertThat(secondFactorKeyboard(recovery = false)).isEqualTo(KeyboardType.NumberPassword)
    }
}
