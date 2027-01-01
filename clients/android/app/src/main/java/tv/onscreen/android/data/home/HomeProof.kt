package tv.onscreen.android.data.home

import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import java.security.SecureRandom
import javax.crypto.Mac
import javax.crypto.spec.SecretKeySpec

/**
 * Whether the server at an address in the home is the household's box.
 * Another one in some other network can have the same address, so the box
 * proves itself before the app says anything about who it is
 * (internal/linkshare/home.go on the server).
 */
object HomeProof {
    /** What the box signs, before who asks, where, and the number it was
     *  asked with. */
    private const val PROOF = "onscreen outpost at home\n"

    private val V4 = Regex("""http://(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3}):\d{1,5}""")
    private val V6 = Regex("""http://\[f[cd][0-9a-f:]+]:\d{1,5}""")

    private val random = SecureRandom()

    /** Only addresses in a home: whatever the main server's answer says, the
     *  app goes nowhere else by itself. */
    fun isHomeAddress(address: String): Boolean {
        if (address.toHttpUrlOrNull() == null) return false // a port or an IPv6 address that isn't one
        val v4 = V4.matchEntire(address) ?: return V6.matches(address)
        val octets = v4.groupValues.drop(1).map { it.toInt() }
        if (octets.any { it > 255 }) return false
        val (a, b) = octets
        return a == 10 || (a == 192 && b == 168) || (a == 172 && b in 16..31)
    }

    /** 32 hexadecimal digits that nobody can guess. */
    fun nonce(): String = hex(ByteArray(16).also(random::nextBytes))

    /** What the box answers [person] at [address] when asked with [nonce];
     *  null when [key] isn't a key. */
    fun of(key: String, person: String, address: String, nonce: String): String? {
        val secret = bytes(key)?.takeIf { it.size == 32 } ?: return null
        val mac = Mac.getInstance("HmacSHA256").apply { init(SecretKeySpec(secret, "HmacSHA256")) }
        return hex(mac.doFinal("$PROOF$person\n$address\n$nonce".toByteArray(Charsets.UTF_8)))
    }

    private fun hex(b: ByteArray): String = b.joinToString("") { (it.toInt() and 0xff).toString(16).padStart(2, '0') }

    private fun bytes(hex: String): ByteArray? {
        if (hex.length % 2 != 0 || !hex.all { it in '0'..'9' || it in 'a'..'f' }) return null
        return ByteArray(hex.length / 2) { hex.substring(2 * it, 2 * it + 2).toInt(16).toByte() }
    }
}
