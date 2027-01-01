package tv.onscreen.android.data.api

import com.google.common.truth.Truth.assertThat
import okhttp3.HttpUrl.Companion.toHttpUrl
import org.junit.Test

class BaseUrlInterceptorTest {
    @Test
    fun `only the placeholder is rewritten`() {
        assertThat(BaseUrlInterceptor.isPlaceholder(BaseUrlInterceptor.PLACEHOLDER_BASE_URL.toHttpUrl())).isTrue()
        assertThat(BaseUrlInterceptor.isPlaceholder("http://localhost/api/v1/hub".toHttpUrl())).isTrue()
        // A server behind `adb reverse`, named by an absolute URL: a sign-out
        // or a renewal has to reach that one, whichever is in use by then.
        assertThat(BaseUrlInterceptor.isPlaceholder("http://localhost:7070/api/v1/hub".toHttpUrl())).isFalse()
        assertThat(BaseUrlInterceptor.isPlaceholder("https://localhost/api/v1/hub".toHttpUrl())).isFalse()
        assertThat(BaseUrlInterceptor.isPlaceholder("http://media.example.com/api/v1/hub".toHttpUrl())).isFalse()
    }
}
