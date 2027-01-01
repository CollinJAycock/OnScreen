package tv.onscreen.android.data.home

import com.google.common.truth.Truth.assertThat
import com.google.common.truth.Truth.assertWithMessage
import org.junit.Test

class HomeProofTest {
    @Test
    fun `the proof is the same as the server's`() {
        // The one that the server's test has (internal/linkshare/home_test.go).
        assertThat(
            HomeProof.of(
                key = "481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0",
                person = "11111111-2222-4333-8444-555555555555",
                address = "http://192.168.1.20:7070",
                nonce = "a1".repeat(16),
            ),
        ).isEqualTo("e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9")
    }

    @Test
    fun `what isn't a key proves nothing`() {
        for (key in listOf("", "x", "0f", KEY.uppercase(), KEY.dropLast(1), KEY + "00")) {
            assertWithMessage(key).that(HomeProof.of(key, "anna", BOX, "a1")).isNull()
        }
    }

    @Test
    fun `it goes only to addresses in a home`() {
        for (a in listOf(BOX, "http://10.0.0.1:80", "http://172.16.0.1:7070", "http://172.31.255.254:7070", "http://[fd00::7]:7070", "http://[fc12:34::1]:80")) {
            assertWithMessage(a).that(HomeProof.isHomeAddress(a)).isTrue()
        }
        for (
        a in listOf(
            "http://203.0.113.7:7070", "https://192.168.1.20:7070", "http://172.32.0.1:7070", "http://192.168.1.20:7070/x",
            "http://nas:7070", "http://127.0.0.1:7070", "http://192.168.1.20.example.net:7070", "http://192.168.1.20",
            "http://192.168.1.999:7070", "http://192.168.1.20:99999", "http://u@192.168.1.20:7070", "http://[2001:db8::1]:7070",
            "http://[fe80::1]:7070", "http://[fd00::7::1]:7070", "",
        )
        ) {
            assertWithMessage(a).that(HomeProof.isHomeAddress(a)).isFalse()
        }
    }

    @Test
    fun `each question has a number of its own`() {
        val n = List(50) { HomeProof.nonce() }
        assertThat(n.toSet()).hasSize(50)
        assertThat(n.all { Regex("[0-9a-f]{32}").matches(it) }).isTrue()
    }
}
