package tv.onscreen.android.data.home

import okhttp3.HttpUrl
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull

/** The main server, whose address was entered, or the box at home that
 *  belongs to it (docs/outposts.md): a small server in the household's own
 *  home that keeps part of what the main server has, and plays it without
 *  internet too. */
enum class Slot { MAIN, BOX }

/** The box at home as the main server last told about it. [key] is what it
 *  proves with that it is the one, to this person (see [HomeProof]). */
data class HomeBox(
    val id: String,
    val name: String,
    val key: String,
    val addresses: List<String>,
)

/**
 * A server, with the sign-in that the app has there. The tokens are stored
 * encrypted, and reading one is a call to the Keystore, so each is decrypted
 * when it is first asked for.
 */
class ServerSignIn(
    val url: String?,
    val userId: String?,
    val username: String?,
    /** When its tokens were stored (wall clock), 0 when that isn't known. */
    val renewedAt: Long,
    /** Whether there is a sign-in at all. */
    val signedIn: Boolean,
    access: () -> String?,
    refresh: () -> String?,
    asset: () -> String?,
) {
    val accessToken: String? by lazy(access)
    val refreshToken: String? by lazy(refresh)
    val assetToken: String? by lazy(asset)

    /** [url] without a slash at the end, to put a path after. */
    val origin: String? get() = url?.trimEnd('/')?.takeIf { it.isNotEmpty() }

    private val parsed: HttpUrl? by lazy { url?.toHttpUrlOrNull() }

    /** Whether [target] is on this server: scheme, host AND port. On a home
     *  LAN the server shares a host with whatever else the box runs, and an
     *  http URL on an https server's host and port is the same place in
     *  cleartext. */
    fun serves(target: HttpUrl): Boolean {
        val own = parsed ?: return false
        return target.scheme == own.scheme && target.host.equals(own.host, ignoreCase = true) && target.port == own.port
    }

    companion object {
        /** For tests, and for a server that there is no sign-in on. */
        fun of(
            url: String?,
            accessToken: String? = null,
            refreshToken: String? = null,
            assetToken: String? = null,
            userId: String? = null,
            username: String? = null,
            renewedAt: Long = 0L,
        ) = ServerSignIn(
            url, userId, username, renewedAt, !accessToken.isNullOrEmpty(), { accessToken }, { refreshToken }, { assetToken },
        )
    }
}

/** Both servers as they were stored at one moment, so an address and a token
 *  taken from it always belong together. */
class Servers(
    val inUse: Slot,
    val main: ServerSignIn,
    val box: ServerSignIn = ServerSignIn.of(null),
    home: () -> HomeBox? = { null },
) {
    /** The box as the main server last told about it; null: there is none.
     *  (Its key is encrypted like the tokens.) */
    val home: HomeBox? by lazy(home)

    operator fun get(slot: Slot): ServerSignIn = if (slot == Slot.BOX) box else main

    val current: ServerSignIn get() = get(inUse)

    /** Whose [target] is; null: neither server's. */
    fun slotOf(target: HttpUrl): Slot? = when {
        current.serves(target) -> inUse
        main.serves(target) -> Slot.MAIN
        box.serves(target) -> Slot.BOX
        else -> null
    }

    /** Never as somebody else: both sign-ins have to be the same person's. */
    val samePerson: Boolean
        get() = main.signedIn && box.signedIn && !main.userId.isNullOrEmpty() && main.userId == box.userId
}
