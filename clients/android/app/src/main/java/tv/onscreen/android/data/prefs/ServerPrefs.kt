package tv.onscreen.android.data.prefs

import android.content.Context
import androidx.datastore.core.DataStore
import androidx.datastore.preferences.core.MutablePreferences
import androidx.datastore.preferences.core.Preferences
import androidx.datastore.preferences.core.edit
import androidx.datastore.preferences.core.booleanPreferencesKey
import androidx.datastore.preferences.core.longPreferencesKey
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.flowOn
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.withContext
import tv.onscreen.android.data.home.HomeBox
import tv.onscreen.android.data.home.HomeProof
import tv.onscreen.android.data.home.ServerSignIn
import tv.onscreen.android.data.home.Servers
import tv.onscreen.android.data.home.Slot
import java.io.IOException

private val Context.dataStore: DataStore<Preferences> by preferencesDataStore(name = "server_prefs")

class ServerPrefs(private val context: Context) {

    // Token values are encrypted at rest under an AndroidKeyStore key; see
    // TokenCrypto. Legacy plaintext values are migrated transparently on read.
    private val crypto = TokenCrypto()

    /** Tests make a sign-in older than it is. */
    internal var clock: () -> Long = System::currentTimeMillis

    companion object {
        private val KEY_SERVER_URL = stringPreferencesKey("server_url")
        private val KEY_ACCESS_TOKEN = stringPreferencesKey("access_token")
        private val KEY_REFRESH_TOKEN = stringPreferencesKey("refresh_token")
        // purpose=asset token. Carried in `?token=` on asset URLs that
        // ExoPlayer / the media session can't attach a Bearer header
        // to. The server rejects the general access token in a URL.
        private val KEY_ASSET_TOKEN = stringPreferencesKey("asset_token")
        private val KEY_USER_ID = stringPreferencesKey("user_id")
        private val KEY_USERNAME = stringPreferencesKey("username")

        // The server in use (the names from before there were two), the other
        // one, and which is which.
        private val ACTIVE = Keys("")
        private val PARKED = Keys("parked_")
        private val KEY_ON_BOX = booleanPreferencesKey("on_home_box")
        // The box at home, as the main server last told about it. The key is
        // what it proves itself with, to this person; encrypted like a token.
        private val KEY_HOME_ID = stringPreferencesKey("home_box_id")
        private val KEY_HOME_NAME = stringPreferencesKey("home_box_name")
        private val KEY_HOME_KEY = stringPreferencesKey("home_box_key")
        private val KEY_HOME_ADDRESSES = stringPreferencesKey("home_box_addresses")
        private val KEY_HOME_MISSED = stringPreferencesKey("home_box_missed")
        private val KEY_DEVICE_ID = stringPreferencesKey("device_id")

        // Search type-filter checkboxes — mirror the web /search
        // page's localStorage('onscreen_search_filters'). Defaults
        // (movie + show on, episode + track off) match the web
        // defaults so the user gets the same first-search shape on
        // either client.
        private val KEY_FILTER_MOVIE = booleanPreferencesKey("search_filter_movie")
        private val KEY_FILTER_SHOW = booleanPreferencesKey("search_filter_show")
        private val KEY_FILTER_EPISODE = booleanPreferencesKey("search_filter_episode")
        private val KEY_FILTER_TRACK = booleanPreferencesKey("search_filter_track")
        // Switch the display to the video's frame rate (FrameRateSwitcher).
        // On by default; a TV or receiver that takes long to resync after a
        // mode change is the reason to turn it off.
        private val KEY_MATCH_FRAME_RATE = booleanPreferencesKey("match_frame_rate")
        private val KEY_NIGHT_MODE = booleanPreferencesKey("night_mode")
        // Files whose direct play this device couldn't read (Media3 ran out
        // of memory on the container's index — see
        // PlaybackHelper.isContainerFailure): comma-joined ids, oldest
        // first, at most REMUX_ONLY_MAX. Played as a remux from then on.
        private val KEY_REMUX_ONLY_FILES = stringPreferencesKey("remux_only_files")
        private const val REMUX_ONLY_SEP = ","
        internal const val REMUX_ONLY_MAX = 200

        /**
         * Pick a scheme for a bare-host URL the user typed into the server
         * field. Same rule as the phone client's normalizeServerUrl
         * (clients/android_native/.../ui/pair/PairViewModel.kt) — keep in step.
         *
         * Local-network hosts ([isLocalNetworkHost]) default to `http://`,
         * because the typical HomeLab box isn't running TLS. Everything else
         * defaults to `https://`, because a public DNS name almost always has
         * a cert (Cloudflare Tunnel, Tailscale Funnel, Let's Encrypt).
         *
         * The local test used to be RFC1918 / loopback / `.local` /
         * `localhost` only, so `media.lan`, a single-label name (`nas`) and a
         * Tailscale 100.64/10 address got https with no fallback, and a bare
         * LAN name dead-ended in "Could not connect".
         *
         * This used to be an unconditional `http://`. The compensating control
         * — adopting an https origin when the server redirects — only fires if
         * the server CHOOSES to redirect, so an on-path attacker answering the
         * cleartext probe with a plain 200 pinned the origin to http for the
         * life of the install, and `POST /auth/login` then carried the
         * password in the clear. The same thing happened with no attacker at
         * all whenever an operator's reverse proxy served content on :80
         * instead of redirecting. Choosing the safer default up front makes
         * redirect-adoption an upgrade path rather than the only defence.
         *
         * Internal so the unit suite can exercise the heuristic directly.
         */
        internal fun defaultSchemeFor(hostish: String): String {
            // Strip path / port to isolate the host portion: `host:port/path`
            // → `host`, `[::1]:7070` → `::1`.
            val authority = hostish.substringBefore('/')
            val host = when {
                authority.startsWith("[") -> authority.substringBefore(']')
                // Two or more colons and no brackets: a bare IPv6 literal.
                authority.count { it == ':' } > 1 -> authority
                else -> authority.substringBefore(':')
            }
            return if (isLocalNetworkHost(host)) "http" else "https"
        }

        /**
         * True when [hostname] can only be a local-network (or loopback)
         * address: RFC1918 / CGNAT (Tailscale) / link-local / loopback IPv4,
         * ULA / link-local / loopback IPv6, single-label names and the
         * conventional local suffixes. A port of the canonical rule,
         * isLocalNetworkHost in clients/webos/src/lib/api/client.ts — keep the
         * two identical.
         */
        internal fun isLocalNetworkHost(hostname: String): Boolean {
            val h = hostname.lowercase().removePrefix("[").removeSuffix("]").removeSuffix(".")
            if (h.isEmpty()) return false
            if (h == "localhost" || h.endsWith(".localhost")) return true
            if (h.endsWith(".local") || h.endsWith(".lan") || h.endsWith(".home.arpa") || h.endsWith(".internal")) {
                return true
            }
            val v4 = Regex("""(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})""").matchEntire(h)
            if (v4 != null) {
                val a = v4.groupValues[1].toInt()
                val b = v4.groupValues[2].toInt()
                return a == 10 ||
                    a == 127 ||
                    (a == 172 && b in 16..31) ||
                    (a == 192 && b == 168) ||
                    (a == 169 && b == 254) ||
                    (a == 100 && b in 64..127)
            }
            if (h.contains(':')) {
                return h == "::1" ||
                    Regex("""^f[cd][0-9a-f]{2}:""").containsMatchIn(h) ||
                    Regex("""^fe[89ab][0-9a-f]:""").containsMatchIn(h)
            }
            // Single-label names ("nas", "plexbox") only resolve via local DNS.
            return !h.contains('.')
        }
    }

    val serverUrl: Flow<String?> = context.dataStore.data.map { it[KEY_SERVER_URL] }
    // Decrypting is an AndroidKeyStore operation — binder IPC to keystore2 —
    // and a map {} runs in the COLLECTOR's context, so every token read from
    // the main thread (the player, the Live TV screen, the background
    // service, sign-in) did that IPC on it. flowOn moves it to IO.
    val accessToken: Flow<String?> =
        context.dataStore.data.map { it[KEY_ACCESS_TOKEN]?.let(crypto::decrypt) }.flowOn(Dispatchers.IO)
    val refreshToken: Flow<String?> =
        context.dataStore.data.map { it[KEY_REFRESH_TOKEN]?.let(crypto::decrypt) }.flowOn(Dispatchers.IO)
    val assetToken: Flow<String?> =
        context.dataStore.data.map { it[KEY_ASSET_TOKEN]?.let(crypto::decrypt) }.flowOn(Dispatchers.IO)
    val userId: Flow<String?> = context.dataStore.data.map { it[KEY_USER_ID] }
    val username: Flow<String?> = context.dataStore.data.map { it[KEY_USERNAME] }

    val isLoggedIn: Flow<Boolean> = context.dataStore.data.map {
        !it[KEY_ACCESS_TOKEN].isNullOrEmpty()
    }

    val hasServer: Flow<Boolean> = context.dataStore.data.map {
        !it[KEY_SERVER_URL].isNullOrEmpty()
    }

    suspend fun getServerUrl(): String? = serverUrl.first()
    suspend fun getAccessToken(): String? = accessToken.first()
    suspend fun getRefreshToken(): String? = refreshToken.first()
    suspend fun getAssetToken(): String? = assetToken.first()

    suspend fun setServerUrl(url: String) {
        // Lowercase the scheme + strip trailing slashes. OkHttp's HttpUrl
        // parses scheme case-insensitively so this is cosmetic for the
        // API path — but Coil's fetcher matcher is case-SENSITIVE and
        // refuses `Https://` URLs with "Unable to create a fetcher".
        // Canonicalising on the way in keeps every consumer (Retrofit,
        // Coil, BaseUrlInterceptor) reading the same value.
        var trimmed = url.trim().trimEnd('/')
        // On a 10-foot keyboard users naturally type a bare host/IP
        // (192.168.1.50:7070, media.lan, nas). Without a scheme, toHttpUrlOrNull()
        // returns null, the request silently stays on the localhost default, and
        // the user sees only "Could not connect" — dead-ending first-run on the
        // exact LAN/HTTP shape this app targets. A local-network host gets
        // http, anything else https (defaultSchemeFor); an explicit scheme is
        // kept.
        if (trimmed.isNotEmpty() && !trimmed.matches(Regex("^[a-zA-Z][a-zA-Z0-9+.-]*://.*"))) {
            trimmed = "${defaultSchemeFor(trimmed)}://$trimmed"
        }
        val canonical = tv.onscreen.android.data.normaliseScheme(trimmed)
        context.dataStore.edit { it[KEY_SERVER_URL] = canonical }
    }

    /** assetToken is nullable — a server that predates the asset-token
     *  work omits it; we clear any stale value in that case. */
    suspend fun setTokens(accessToken: String, refreshToken: String, assetToken: String? = null) {
        // Encrypted before the edit, on IO: DataStore runs an edit's
        // transform in the CALLER's context, so encrypting inside it did the
        // Keystore IPC on the main thread for a main-thread caller.
        val (access, refresh, asset) = withContext(Dispatchers.IO) { seal(accessToken, refreshToken, assetToken) }
        context.dataStore.edit {
            it[KEY_ACCESS_TOKEN] = access
            it[KEY_REFRESH_TOKEN] = refresh
            if (asset == null) {
                it.remove(KEY_ASSET_TOKEN)
            } else {
                it[KEY_ASSET_TOKEN] = asset
            }
            it[ACTIVE.renewedAt] = clock()
        }
    }

    suspend fun setUser(userId: String, username: String) {
        context.dataStore.edit {
            it[KEY_USER_ID] = userId
            it[KEY_USERNAME] = username
        }
    }

    /** Sign out: on the main server and on the box at home, which is
     *  forgotten. */
    suspend fun clearAuth() = editToForget { removeAuth(it) }

    /**
     * An edit that takes sign-ins away. Every edit writes the whole file anew,
     * which a full disk refuses, and the tokens would stay. The app's own cache
     * of pictures is most of what it keeps, so that goes then; if it still
     * can't be written, this throws, and whoever asked says so.
     */
    private suspend fun editToForget(change: suspend (MutablePreferences) -> Unit) {
        try {
            context.dataStore.edit(change)
        } catch (_: IOException) {
            withContext(Dispatchers.IO) { context.cacheDir?.listFiles()?.forEach { it.deleteRecursively() } }
            context.dataStore.edit(change)
        }
    }

    /** Forget everything but what this device calls itself ([deviceId]). */
    suspend fun clearAll() = editToForget { p ->
        val id = p[KEY_DEVICE_ID]
        p.clear()
        if (id != null) p[KEY_DEVICE_ID] = id
    }

    // ── The main server and the box at home (docs/outposts.md) ──────────────
    //
    // The url and the sign-in under the names above are those of the server in
    // use, as they always were, so everything that reads them goes to the
    // right one. The other server's wait under the same names with "parked_"
    // in front, and changing servers swaps the two in ONE edit: nobody ever
    // sees one server's address with the other one's token.

    /** Which of the two is in use. */
    val slot: Flow<Slot> = context.dataStore.data.map { slotOf(it) }

    /** The name of the box while the app uses it, else null (Settings). */
    val boxInUse: Flow<String?> = context.dataStore.data.map {
        if (slotOf(it) == Slot.BOX) it[KEY_HOME_NAME] else null
    }

    /** Both servers, from one read of the store. */
    suspend fun servers(): Servers = context.dataStore.data.first().let { p ->
        Servers(slotOf(p), signIn(p, Slot.MAIN), signIn(p, Slot.BOX)) { homeBox(p) }
    }

    /** Use the box, at [url]. Only as the same person as on the main server;
     *  false when there is no sign-in for them there. */
    suspend fun useBox(url: String): Boolean {
        var done = false
        context.dataStore.edit { p ->
            if (p[KEY_HOME_ID] == null) return@edit
            if (slotOf(p) == Slot.MAIN) {
                val person = p[ACTIVE.userId]
                if (person.isNullOrEmpty() || p[PARKED.userId] != person || p[PARKED.access].isNullOrEmpty()) return@edit
                swap(p)
            }
            p[ACTIVE.url] = url
            done = true
        }
        return done
    }

    /** Use the main server. */
    suspend fun useMain() {
        context.dataStore.edit { if (slotOf(it) == Slot.BOX) swap(it) }
    }

    /** Remember [box], as the main server told [person] about it. Only while
     *  they are still the one who is signed in there: the answer can have been
     *  on its way when they signed out, and says where somebody lives. False
     *  when it wasn't kept. */
    suspend fun saveHomeBox(box: HomeBox, person: String): Boolean {
        val key = withContext(Dispatchers.IO) { crypto.encrypt(box.key) }
        var kept = false
        context.dataStore.edit {
            if (!isOnMain(it, person)) return@edit
            kept = true
            it[KEY_HOME_ID] = box.id
            it[KEY_HOME_NAME] = box.name
            it[KEY_HOME_KEY] = key
            it[KEY_HOME_ADDRESSES] = box.addresses.joinToString("\n")
        }
        return kept
    }

    /** Forget the box of [person], and the sign-in there; the main server is
     *  in use then. */
    suspend fun forgetHomeBox(person: String) {
        context.dataStore.edit { if (isOnMain(it, person)) removeHomeBox(it) }
    }

    private fun isOnMain(p: Preferences, person: String): Boolean {
        val main = keysOf(p, Slot.MAIN)
        return !p[main.access].isNullOrEmpty() && p[main.userId] == person
    }

    /**
     * Keep the sign-in that the box [box] at [url] gave out. Only while the
     * app still knows that very box and the one who is signed in on the main
     * server is [userId]: somebody may have signed out while it was on its
     * way. False when it wasn't kept.
     */
    suspend fun signInOnBox(
        box: HomeBox,
        url: String,
        accessToken: String,
        refreshToken: String,
        assetToken: String?,
        userId: String,
        username: String,
    ): Boolean = withContext(Dispatchers.IO) {
        val sealed = seal(accessToken, refreshToken, assetToken)
        var kept = false
        context.dataStore.edit { p ->
            if (p[KEY_HOME_ID] != box.id || p[KEY_HOME_KEY]?.let(crypto::decrypt) != box.key) return@edit
            if (!isOnMain(p, userId)) return@edit
            val there = keysOf(p, Slot.BOX)
            p[there.url] = url
            store(p, there, sealed, userId, username)
            kept = true
        }
        kept
    }

    /**
     * Store what renewing [renewed] (a refresh token) gave, with the server
     * that it is the sign-in of: the app can have changed to the other one
     * while that was under way. False, storing nothing, when it is no longer
     * the sign-in on either: signed out meanwhile.
     */
    suspend fun renewTokens(
        renewed: String,
        accessToken: String,
        refreshToken: String,
        assetToken: String?,
        userId: String,
        username: String,
    ): Boolean = withContext(Dispatchers.IO) {
        val sealed = seal(accessToken, refreshToken, assetToken)
        var kept = false
        context.dataStore.edit { p ->
            val keys = listOf(ACTIVE, PARKED).firstOrNull { p[it.refresh]?.let(crypto::decrypt) == renewed } ?: return@edit
            store(p, keys, sealed, userId, username)
            kept = true
        }
        kept
    }

    /**
     * The sign-in on [slot] is over, because [refreshToken] (null: there is
     * none) can't renew it. On the main server that signs out, and forgets the
     * box too. On the box it forgets only the sign-in there, and the main
     * server is in use then.
     *
     * Checked and cleared in ONE edit, and only while that is still the stored
     * refresh token, so a sign-in that stores fresh tokens between the caller's
     * read and this clear survives it: TokenRefresher decides from a read taken
     * before the refresh call or the 401 it is answering, and a blind clear
     * wiped a sign-in that landed meanwhile (a re-dialed stream's bare 401
     * racing the sign-in's write bounced the user straight back to the sign-in
     * screen). Returns whether it cleared.
     */
    suspend fun dropSignIn(slot: Slot, refreshToken: String?): Boolean = withContext(Dispatchers.IO) {
        // On IO: the compare decrypts (Keystore IPC) inside the edit, which
        // runs in the caller's context.
        var dropped = false
        editToForget { p ->
            if (p[keysOf(p, slot).refresh]?.let(crypto::decrypt) != refreshToken) return@editToForget
            if (slot == Slot.BOX) removeBoxSignIn(p) else removeAuth(p)
            dropped = true
        }
        dropped
    }

    /** The main server's address is really [to] (it moved behind TLS). Only
     *  while it is still [from]; never the box's, which is the address it
     *  proved itself at. */
    suspend fun moveMainServer(from: String, to: String) {
        context.dataStore.edit { p ->
            val url = keysOf(p, Slot.MAIN).url
            if (p[url]?.trimEnd('/') == from.trimEnd('/')) p[url] = to
        }
    }

    /** What this device calls itself to the page of a box: made up once, and
     *  kept for as long as the app is installed. */
    suspend fun deviceId(): String {
        context.dataStore.data.first()[KEY_DEVICE_ID]?.let { return it }
        var id = ""
        context.dataStore.edit { p ->
            id = p[KEY_DEVICE_ID] ?: HomeProof.nonce().also { p[KEY_DEVICE_ID] = it }
        }
        return id
    }

    /** Whether the page of the box [id] lists this device as one that
     *  couldn't reach it. */
    suspend fun missedBox(id: String): Boolean = context.dataStore.data.first()[KEY_HOME_MISSED] == id

    suspend fun setMissedBox(id: String?) {
        context.dataStore.edit { if (id == null) it.remove(KEY_HOME_MISSED) else it[KEY_HOME_MISSED] = id }
    }

    private fun slotOf(p: Preferences): Slot = if (p[KEY_ON_BOX] == true) Slot.BOX else Slot.MAIN

    private fun keysOf(p: Preferences, slot: Slot): Keys = if (slotOf(p) == slot) ACTIVE else PARKED

    private fun signIn(p: Preferences, slot: Slot): ServerSignIn {
        val k = keysOf(p, slot)
        fun open(key: Preferences.Key<String>): () -> String? {
            val stored = p[key]
            return { stored?.let(crypto::decrypt) }
        }
        return ServerSignIn(
            url = p[k.url], userId = p[k.userId], username = p[k.username], renewedAt = p[k.renewedAt] ?: 0L,
            signedIn = !p[k.access].isNullOrEmpty(),
            access = open(k.access), refresh = open(k.refresh), asset = open(k.asset),
        )
    }

    private fun homeBox(p: Preferences): HomeBox? {
        val key = p[KEY_HOME_KEY]?.let(crypto::decrypt) ?: return null
        return HomeBox(
            id = p[KEY_HOME_ID] ?: return null,
            name = p[KEY_HOME_NAME].orEmpty(),
            key = key,
            addresses = p[KEY_HOME_ADDRESSES].orEmpty().split("\n").filter { it.isNotEmpty() },
        )
    }

    /** Tokens as they are stored: encrypted, the asset token maybe missing. */
    private fun seal(access: String, refresh: String, asset: String?): Triple<String, String, String?> =
        Triple(crypto.encrypt(access), crypto.encrypt(refresh), asset?.takeIf { it.isNotEmpty() }?.let(crypto::encrypt))

    private fun store(
        p: MutablePreferences,
        keys: Keys,
        sealed: Triple<String, String, String?>,
        userId: String,
        username: String,
    ) {
        val (access, refresh, asset) = sealed
        p[keys.access] = access
        p[keys.refresh] = refresh
        if (asset == null) p.remove(keys.asset) else p[keys.asset] = asset
        p[keys.renewedAt] = clock()
        p[keys.userId] = userId
        p[keys.username] = username
    }

    private fun swap(p: MutablePreferences) {
        fun <T> exchange(a: Preferences.Key<T>, b: Preferences.Key<T>) {
            val (x, y) = p[a] to p[b]
            if (y == null) p.remove(a) else p[a] = y
            if (x == null) p.remove(b) else p[b] = x
        }
        exchange(ACTIVE.url, PARKED.url)
        exchange(ACTIVE.access, PARKED.access)
        exchange(ACTIVE.refresh, PARKED.refresh)
        exchange(ACTIVE.asset, PARKED.asset)
        exchange(ACTIVE.userId, PARKED.userId)
        exchange(ACTIVE.username, PARKED.username)
        exchange(ACTIVE.renewedAt, PARKED.renewedAt)
        if (slotOf(p) == Slot.BOX) p.remove(KEY_ON_BOX) else p[KEY_ON_BOX] = true
    }

    private fun removeSignIn(p: MutablePreferences, keys: Keys) {
        listOf(keys.access, keys.refresh, keys.asset, keys.userId, keys.username, keys.renewedAt).forEach { p.remove(it) }
    }

    private fun removeBoxSignIn(p: MutablePreferences) {
        if (slotOf(p) == Slot.BOX) swap(p)
        p.remove(PARKED.url)
        removeSignIn(p, PARKED)
    }

    private fun removeHomeBox(p: MutablePreferences) {
        removeBoxSignIn(p)
        listOf(KEY_HOME_ID, KEY_HOME_NAME, KEY_HOME_KEY, KEY_HOME_ADDRESSES).forEach { p.remove(it) }
    }

    /** Signed out: on both, and the box is forgotten. What is left is the
     *  main server's address, to sign in on again. */
    private fun removeAuth(p: MutablePreferences) {
        removeHomeBox(p)
        removeSignIn(p, ACTIVE)
    }

    /** Where one server's url and sign-in are stored. */
    private class Keys(prefix: String) {
        val url = stringPreferencesKey(prefix + "server_url")
        val access = stringPreferencesKey(prefix + "access_token")
        val refresh = stringPreferencesKey(prefix + "refresh_token")
        val asset = stringPreferencesKey(prefix + "asset_token")
        val userId = stringPreferencesKey(prefix + "user_id")
        val username = stringPreferencesKey(prefix + "username")
        val renewedAt = longPreferencesKey(prefix + "tokens_at")
    }

    // ── Search filters ──────────────────────────────────────────────────────

    /** Reactive filter state for the search screen. UI binds to this so
     *  toggling a chip immediately re-filters the visible result rows. */
    val searchFilters: Flow<SearchFilters> = context.dataStore.data.map {
        SearchFilters(
            movie = it[KEY_FILTER_MOVIE] ?: true,
            show = it[KEY_FILTER_SHOW] ?: true,
            episode = it[KEY_FILTER_EPISODE] ?: false,
            track = it[KEY_FILTER_TRACK] ?: false,
        )
    }

    /** Whether playback switches the display to the video's frame rate. */
    val matchFrameRate: Flow<Boolean> = context.dataStore.data.map { it[KEY_MATCH_FRAME_RATE] ?: true }

    suspend fun setMatchFrameRate(enabled: Boolean) {
        context.dataStore.edit { it[KEY_MATCH_FRAME_RATE] = enabled }
    }

    /** Night mode (quieter loud scenes, clearer speech), switched in the
     *  player. This device's, off by default: it stays on from film to film
     *  until it is switched off. */
    suspend fun nightMode(): Boolean = context.dataStore.data.first()[KEY_NIGHT_MODE] ?: false

    suspend fun setNightMode(on: Boolean) {
        context.dataStore.edit { it[KEY_NIGHT_MODE] = on }
    }

    /** Files this device plays as a remux instead of directly (see
     *  [addRemuxOnlyFile]). */
    suspend fun remuxOnlyFiles(): Set<String> =
        context.dataStore.data.first()[KEY_REMUX_ONLY_FILES]
            ?.split(REMUX_ONLY_SEP)?.filter { it.isNotEmpty() }?.toSet() ?: emptySet()

    /** Remember that [fileId]'s direct play failed reading the container, so
     *  the next play skips straight to a remux. Keeps the newest
     *  [REMUX_ONLY_MAX]. */
    suspend fun addRemuxOnlyFile(fileId: String) {
        context.dataStore.edit {
            val ids = it[KEY_REMUX_ONLY_FILES]?.split(REMUX_ONLY_SEP)?.filter { id -> id.isNotEmpty() && id != fileId }.orEmpty()
            it[KEY_REMUX_ONLY_FILES] = (ids + fileId).takeLast(REMUX_ONLY_MAX).joinToString(REMUX_ONLY_SEP)
        }
    }

    suspend fun setSearchFilters(filters: SearchFilters) {
        context.dataStore.edit {
            it[KEY_FILTER_MOVIE] = filters.movie
            it[KEY_FILTER_SHOW] = filters.show
            it[KEY_FILTER_EPISODE] = filters.episode
            it[KEY_FILTER_TRACK] = filters.track
        }
    }
}

/** Type-filter checkboxes shown above the search results. The four
 *  visible toggles cover the headline media types; album / artist /
 *  season piggyback on existing filters server-side (handled in
 *  SearchViewModel.applyFilters) so we don't need eight checkboxes for
 *  what's effectively four mental categories. */
data class SearchFilters(
    val movie: Boolean,
    val show: Boolean,
    val episode: Boolean,
    val track: Boolean,
)
