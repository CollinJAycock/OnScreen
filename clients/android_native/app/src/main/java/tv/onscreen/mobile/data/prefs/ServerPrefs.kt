package tv.onscreen.mobile.data.prefs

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
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.withContext
import tv.onscreen.mobile.data.home.HomeBox
import tv.onscreen.mobile.data.home.HomeProof
import tv.onscreen.mobile.data.home.ServerSignIn
import tv.onscreen.mobile.data.home.Servers
import tv.onscreen.mobile.data.home.Slot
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
        // ExoPlayer / Coil / the download worker can't attach an
        // Authorization header to. The server rejects the general
        // access token in a URL, so artwork/stream/subtitle/SSE URLs
        // use this instead.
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
    }

    val serverUrl: Flow<String?> = context.dataStore.data.map { it[KEY_SERVER_URL] }
    val accessToken: Flow<String?> = context.dataStore.data.map { it[KEY_ACCESS_TOKEN]?.let(crypto::decrypt) }
    val refreshToken: Flow<String?> = context.dataStore.data.map { it[KEY_REFRESH_TOKEN]?.let(crypto::decrypt) }
    val assetToken: Flow<String?> = context.dataStore.data.map { it[KEY_ASSET_TOKEN]?.let(crypto::decrypt) }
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
    suspend fun getUserId(): String? = userId.first()

    suspend fun setServerUrl(url: String) {
        context.dataStore.edit { it[KEY_SERVER_URL] = url.trimEnd('/') }
    }

    /** Undo a [setServerUrl] of [expected]: put [previous] back (no server
     *  when null), but only while the stored URL is still [expected], so a
     *  URL set since then is kept. One DataStore transaction. */
    suspend fun restoreServerUrl(expected: String, previous: String?) {
        context.dataStore.edit {
            if (it[KEY_SERVER_URL] != expected.trimEnd('/')) return@edit
            if (previous.isNullOrEmpty()) {
                it.remove(KEY_SERVER_URL)
            } else {
                it[KEY_SERVER_URL] = previous.trimEnd('/')
            }
        }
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
    suspend fun clearAll() = editToForget { clearButDevice(it) }

    private fun clearButDevice(p: MutablePreferences) {
        val id = p[KEY_DEVICE_ID]
        p.clear()
        if (id != null) p[KEY_DEVICE_ID] = id
    }

    /** Compare-and-clear for a DETACHED "forget server": wipe everything only
     *  if the stored server URL is still [expectedServerUrl] AND nobody has
     *  signed in since the forget began. The forget's revoke can take many
     *  seconds against a dead server; if the user meanwhile entered a new
     *  server (or signed back in), an unconditional clearAll() erased that new
     *  URL and the freshly minted tokens. Atomic: one DataStore transaction.
     *  Returns true when it cleared. */
    suspend fun clearAllIfUnchanged(expectedServerUrl: String?): Boolean {
        var cleared = false
        editToForget {
            val current = it[KEY_SERVER_URL]?.trimEnd('/')
            val signedInSince = !it[KEY_ACCESS_TOKEN].isNullOrEmpty()
            if (current == expectedServerUrl?.trimEnd('/') && !signedInSince) {
                clearButDevice(it)
                cleared = true
            }
        }
        return cleared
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
