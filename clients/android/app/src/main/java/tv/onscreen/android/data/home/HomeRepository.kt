package tv.onscreen.android.data.home

import com.squareup.moshi.JsonDataException
import com.squareup.moshi.JsonReader
import dagger.Lazy
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.async
import kotlinx.coroutines.cancelChildren
import kotlinx.coroutines.coroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.selects.select
import kotlinx.coroutines.withTimeoutOrNull
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.RequestBody.Companion.toRequestBody
import retrofit2.HttpException
import tv.onscreen.android.data.api.OnScreenApi
import tv.onscreen.android.data.api.TokenRefresher
import tv.onscreen.android.data.device.ClientName
import tv.onscreen.android.data.model.HomeAnswer
import tv.onscreen.android.data.model.PairClaimRequest
import tv.onscreen.android.data.model.TriedRequest
import tv.onscreen.android.data.prefs.ServerPrefs
import java.io.IOException
import javax.inject.Inject
import javax.inject.Singleton
import javax.net.SocketFactory

/** Where the box is: its address, and the way there. */
data class Place(val address: String, val way: Way)

/** What talks to an address in the home before it is known whose that is: it
 *  attaches nothing and follows no redirects. [build] makes one with the
 *  sockets of a network (null: ordinary ones). */
class BoxApi(private val build: (SocketFactory?) -> OnScreenApi) {
    private val made = HashMap<Long?, OnScreenApi>()

    @Synchronized
    fun over(way: Way): OnScreenApi {
        if (made.size > 4) made.clear() // of networks that are long gone
        return made.getOrPut(way.network?.let { way.id }) { build(way.network?.socketFactory) }
    }
}

/**
 * Finds the box at home, and signs in there (docs/outposts-design.md,
 * "Finding it"). The app is signed in on the main server, and hears from it
 * where the box is; nobody types anything. When to look, and which of the two
 * is in use, is up to [ServerSwitch].
 *
 * The same as clients/webos/src/lib/home.ts; keep them in step.
 */
@Singleton
class HomeRepository @Inject constructor(
    private val prefs: ServerPrefs,
    // The main client, for the main server: it attaches that one's bearer to
    // an absolute URL on it, whichever server is in use. Lazy: it asks
    // ServerSwitch about the box, which is made of this.
    private val api: Lazy<OnScreenApi>,
    private val boxApi: BoxApi,
    private val network: HomeNetwork,
    private val refresher: TokenRefresher,
    private val clientName: ClientName,
) {
    /** Told the main server in this run of the app that the box can't be
     *  reached. */
    @Volatile
    private var told = false

    /** Whether the server at [place] is the box: another one in some other
     *  network can have the same address, and is told nothing. */
    suspend fun proves(place: Place, key: String, person: String, withinMs: Long = FIND_BOX_MS): Boolean {
        val address = place.address
        val nonce = HomeProof.nonce()
        val proof = HomeProof.of(key, person, address, nonce) ?: return false
        return try {
            withTimeoutOrNull(withinMs) {
                boxApi.over(place.way).outpostHello("$address/api/v1/outpost/hello", person, address, nonce).data.proof
            } == proof
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            false
        }
    }

    /** The first place where [home] answers, or null. It is asked at each of
     *  its addresses over each way there is, all at once. [known] is the
     *  address it was last found at, and stays the one if it still answers: the
     *  pictures on the screen come from there. What the app sends to the box
     *  takes the way that was found from then on. */
    suspend fun findBox(home: HomeBox, person: String, known: String? = null, withinMs: Long = FIND_BOX_MS): Place? =
        find(home.addresses.filter(HomeProof::isHomeAddress), home.key, person, known, withinMs)

    /** Where the box in [servers] is, if it is at the address it was last used
     *  at. Asked before something is sent there, in the background, so the box
     *  has as long to answer as it would have for that: a box that is busy
     *  converting a film can be slow. */
    suspend fun isThere(servers: Servers): Place? {
        val home = servers.home ?: return null
        val address = servers.box.origin?.takeIf(HomeProof::isHomeAddress) ?: return null
        return find(listOf(address), home.key, servers.main.userId ?: return null, address, BEFORE_SENDING_MS)
    }

    private suspend fun find(
        addresses: List<String>,
        key: String,
        person: String,
        known: String?,
        withinMs: Long,
    ): Place? = coroutineScope {
        val waiting = network.ways().flatMap { way -> addresses.map { Place(it, way) } }
            .associateWithTo(LinkedHashMap()) { async { proves(it, key, person, withinMs) } }
        suspend fun first(wanted: (Place) -> Boolean): Place? {
            while (true) {
                val asked = waiting.filterKeys(wanted).ifEmpty { return null }
                val (place, there) = select {
                    asked.forEach { (place, answer) -> answer.onAwait { place to it } }
                }
                waiting.remove(place)
                if (there) return place
            }
        }
        val found = first { it.address == known } ?: first { true }
        coroutineContext.cancelChildren()
        found?.also(network::goOver)
    }

    /**
     * Ask the main server about the box, and sign in there if it can be
     * reached. True when the box can be used.
     */
    suspend fun learn(): Boolean = try {
        learnNow()
    } catch (e: CancellationException) {
        throw e
    } catch (_: Exception) {
        false // the next time
    }

    private suspend fun learnNow(): Boolean {
        val servers = prefs.servers()
        val main = servers.main
        val origin = main.origin ?: return false
        val person = main.userId ?: return false
        if (!main.signedIn) return false
        val homes = try {
            api.get().outpostHomes("$origin/api/v1/outposts/home").data ?: return false // not an answer of ours
        } catch (e: HttpException) {
            // An older main server, or the box itself, whose address was
            // entered by hand.
            if (e.code() == 404 && e.isOnScreens()) prefs.forgetHomeBox(person)
            return false
        }
        // What isn't a key can't be a box: nothing to go by.
        if (homes.isNotEmpty() && homes.none { HomeProof.of(it.key, person, "", "") != null }) return false
        val known = servers.home
        val answer = homes.firstOrNull { it.near == true }
            ?: homes.firstOrNull { it.id == known?.id }
            ?: homes.firstOrNull()
        if (answer == null) {
            if (known != null) prefs.forgetHomeBox(person)
            return false
        }
        // Another box, or one that was set up again: its sign-ins are gone.
        if (known != null && known.key != answer.key) prefs.forgetHomeBox(person)
        val home = answer.toHomeBox()
        if (!prefs.saveHomeBox(home, person)) return false // signed out meanwhile
        val now = prefs.servers()
        if (now.inUse == Slot.BOX) return true
        // Somewhere else, or on mobile data alone.
        if (answer.near == false || network.ways().isEmpty()) return false
        val at = findBox(home, person, known = now.box.origin, withinMs = 2 * FIND_BOX_MS)
        if (at == null) {
            // Whoever looks after the box sees which device can't reach it.
            if (!told && home.addresses.isNotEmpty()) tell(origin, home, reached = false)
            return false
        }
        if (prefs.missedBox(home.id)) tell(origin, home, reached = true)
        return now.samePerson || signIn(home, at, origin, person)
    }

    /** Whether OnScreen itself said that. When the main server is down, the
     *  proxy in front of it can answer 404 as well, with a page of its own:
     *  that is just when the box is needed, and no reason to forget it. */
    private fun HttpException.isOnScreens(): Boolean {
        val response = response() ?: return false
        if (response.headers()["Content-Type"]?.startsWith("application/json", ignoreCase = true) != true) return false
        return try {
            val body = response.errorBody() ?: return false
            (JsonReader.of(body.source()).readJsonValue() as? Map<*, *>)?.containsKey("error") == true
        } catch (_: IOException) {
            false
        } catch (_: JsonDataException) {
            false
        }
    }

    private fun HomeAnswer.toHomeBox() = HomeBox(id = id, name = name, key = key, addresses = addresses.orEmpty())

    /** Tell the main server whether this device could reach the box. */
    private suspend fun tell(origin: String, home: HomeBox, reached: Boolean) {
        try {
            api.get().outpostTried(
                "$origin/api/v1/outposts/${home.id}/tried",
                TriedRequest(
                    device_id = prefs.deviceId(),
                    device = clientName.value,
                    address = home.addresses.firstOrNull().orEmpty(),
                    reached = reached,
                    stays = STAYS_AT_HOME,
                ),
            )
            told = !reached
            prefs.setMissedBox(if (reached) null else home.id)
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
            // the next time
        }
    }

    /**
     * Sign in on the box as the one who is signed in on the main server: the
     * box makes a code, and the app approves it there. It says which box the
     * code is for: a fake one could pass on a code of the main server, and be
     * signed in there.
     */
    private suspend fun signIn(home: HomeBox, place: Place, main: String, person: String): Boolean {
        val at = place.address
        val box = boxApi.over(place.way)
        val code = box.createPairCodeAt("$at/api/v1/auth/pair/code", "{}".toRequestBody(JSON)).data
        if (!code.on_main) return false
        api.get().claimPairAt(
            "$main/api/v1/auth/pair/claim",
            PairClaimRequest(pin = code.pin, device_name = clientName.value, outpost = home.id),
        )
        repeat(SIGN_IN_TRIES) {
            val got = box.pollPairCodeAt("$at/api/v1/auth/pair/poll", "Bearer ${code.device_token}")
            if (!got.isSuccessful) return false
            val pair = got.body()?.data
            if (pair != null && got.code() == 200) {
                val kept = pair.user_id == person && prefs.signInOnBox(
                    home, at, pair.access_token, pair.refresh_token, pair.asset_token, pair.user_id, pair.username,
                )
                // Signed out while it was on its way: nobody is to use it.
                if (!kept) refresher.revoke(Slot.BOX, ServerSignIn.of(at, pair.access_token, pair.refresh_token))
                return kept
            }
            delay(SIGN_IN_WAIT_MS) // the account is still on its way there
        }
        return false
    }

    /**
     * While the box is in use nothing else asks the main server for anything,
     * and its sign-in would end after 30 days. Renew it when it is a few days
     * old, and ask about the box then too: its addresses can have changed, or
     * it was taken away. Not more often: every renewal is one that can go
     * wrong. An unreachable main server is asked the next time.
     */
    suspend fun keepMainSignIn(nowMs: Long = System.currentTimeMillis()) {
        val main = prefs.servers().main
        if (!main.signedIn || nowMs - main.renewedAt in 0 until RENEW_AFTER_MS) return
        if (refresher.renew(Slot.MAIN, main.accessToken) is TokenRefresher.Result.Renewed) learn()
    }

    companion object {
        /** The longest the app waits for the box before it uses the main
         *  server. */
        const val FIND_BOX_MS = 1_500L

        /** And before it leaves the box that it uses: that can be just busy. */
        const val BUSY_BOX_MS = 3_000L
        private const val BEFORE_SENDING_MS = 10_000L
        private const val SIGN_IN_TRIES = 20
        private const val SIGN_IN_WAIT_MS = 1_000L
        internal const val RENEW_AFTER_MS = 3 * 24 * 60 * 60 * 1_000L

        /** A TV never leaves the home, so that it can't reach the box counts
         *  even where the server can't tell whether it is at home. */
        private const val STAYS_AT_HOME = true

        private val JSON = "application/json; charset=utf-8".toMediaType()
    }
}
