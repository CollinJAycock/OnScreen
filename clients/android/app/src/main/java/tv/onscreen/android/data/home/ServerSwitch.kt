package tv.onscreen.android.data.home

import android.os.SystemClock
import android.util.Log
import dagger.Lazy
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.currentCoroutineContext
import kotlinx.coroutines.delay
import kotlinx.coroutines.ensureActive
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.distinctUntilChanged
import kotlinx.coroutines.flow.drop
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.retryWhen
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withTimeoutOrNull
import okhttp3.HttpUrl.Companion.toHttpUrlOrNull
import okhttp3.OkHttpClient
import tv.onscreen.android.data.api.ServerGate
import tv.onscreen.android.data.backgroundScope
import tv.onscreen.android.data.prefs.ServerPrefs
import tv.onscreen.android.playback.StreamTokenVault
import java.util.concurrent.TimeUnit
import javax.inject.Inject
import javax.inject.Singleton

/**
 * Which of the two servers is in use, the main one or the box at home, and
 * when that changes: in the home it's the box, and otherwise the main server.
 *
 *  - When the app starts, before its first screen (or its first request, when
 *    there is no screen). Without a box nothing is asked and it takes no time.
 *  - When the one in use gives no answer, when the device goes to another
 *    network, and when the app comes back after a while. A box that lost its
 *    power refuses nothing, it just never answers: so also when it takes long.
 *    A main server that takes long is no reason to leave it.
 *  - When the app hears of a box for the first time, and every few minutes
 *    while the main server is in use and there is a box.
 *
 * Whatever has an id is only good on the server it came from. So a change
 * starts over at Home (the activity watches [slot]), and never happens under
 * something that plays: it waits until that is over. Going to the box can wait
 * for more, as the main server does as well: the app goes there from Home, now
 * or when somebody is there the next time.
 */
@Singleton
class ServerSwitch @Inject constructor(
    private val prefs: ServerPrefs,
    private val home: HomeRepository,
    private val network: HomeNetwork,
    private val interruption: Interruption,
    private val change: Lazy<ServerChange>,
) : ServerGate {
    /** How long things take; tests don't wait. */
    internal class Timing(
        /** How often to look whether what plays is over. */
        val pollMs: Long = 2_000L,
        /** After the first screen, for its own requests to go first. */
        val learnAfterMs: Long = 3_000L,
        /** A network that just came up often goes again. */
        val networkSettlesMs: Long = 1_000L,
        /** How long the app has to be away to look again when it's back. */
        val awayMs: Long = 30_000L,
        /** Between two looks because the main server gives no answer. */
        val silentMs: Long = 10_000L,
        /** How long the box may take to answer before the app looks whether
         *  it's still there, and between two such looks. */
        val slowMs: Long = 3_000L,
        /** How long "the box isn't here" holds for requests. */
        val refusedMs: Long = 5_000L,
        /** How often to look for the box while the main server is in use. */
        val lookAgainMs: Long = 5 * 60 * 1_000L,
        /** How often to ask the main server while the app stays open. */
        val learnAgainMs: Long = 6 * 60 * 60 * 1_000L,
    )

    internal var timing = Timing()
    internal var clock: () -> Long = { SystemClock.elapsedRealtime() }
    internal var scope: CoroutineScope = backgroundScope("ServerSwitch")

    private val _slot = MutableStateFlow<Slot?>(null)

    /** The server that is in use; null until that is decided. Every id on the
     *  screen is one of this server's. */
    val slot: StateFlow<Slot?> = _slot.asStateFlow()

    /** Home is the screen in front. */
    @Volatile
    var homeInFront = false
        set(value) {
            field = value
            if (value && boxWaits) decideSoon()
        }

    /** The box is there, and the app goes to it when Home is in front. */
    @Volatile
    private var boxWaits = false

    private val deciding = Mutex()

    @Volatile
    private var settled = false

    /** Counts the networks the device has been on. */
    @Volatile
    private var networkNo = 0

    /** Where, how and when something was found out about the box: that says
     *  nothing about another address or another network, nor after the device
     *  slept, when it can be somewhere else. */
    private class Seen(val at: String?, val ways: List<Way>, val slept: Long, val time: Long)

    private fun seen(at: String?, ways: List<Way>) = Seen(at, ways, network.slept(), clock())

    private fun holds(then: Seen?, at: String?): Boolean =
        then != null && at != null && then.at == at && then.ways.isNotEmpty() && then.ways.all(network::isUp) &&
            network.slept() - then.slept < SLEPT_MS

    /** The last time the box proved itself, and the last time it didn't. */
    @Volatile
    private var proven: Seen? = null
        set(value) {
            field = value
            if (value != null) way = value.ways
        }

    /** The way it was reached then. */
    @Volatile
    private var way: List<Way> = emptyList()

    @Volatile
    private var refused: Seen? = null
    private val proving = Mutex()

    /** The last time it answered anything. */
    @Volatile
    private var answered: Seen? = null

    /** Each has a loop of its own: asking the main server can take long when
     *  that is the one that is gone, and the box is not to wait for it. */
    private val wakeToDecide = Channel<Unit>(Channel.CONFLATED)
    private val wakeToLearn = Channel<Unit>(Channel.CONFLATED)

    @Volatile
    private var decideDue = false

    @Volatile
    private var learnDue = false

    /** The server in use gives no answer, so paused music can't go on
     *  anyway. */
    @Volatile
    private var unanswered = false

    /** The last look because of a server that gave no answer, and whether one
     *  is coming: many requests at once are one reason. */
    private var checkedAt = Long.MIN_VALUE / 2
    private var checkComing = false

    @Volatile
    private var leavingBox = false

    private var watching = false
    private var hiddenAt: Long? = null
    private var whileVisible: Job? = null

    // ── Deciding ────────────────────────────────────────────────────────────

    override suspend fun settle() {
        if (settled) return
        deciding.withLock {
            if (settled) return
            if (!watching) network.watch(::onNetworkChanged)
            watching = true
            // Nothing plays yet.
            var before = Slot.MAIN
            var now = Slot.MAIN
            quietly {
                before = prefs.slot.first()
                now = before
                whereTo(HomeRepository.FIND_BOX_MS)?.let { go(it) }
                now = prefs.slot.first()
            }
            settled = true
            _slot.value = now
            // Its caches are still empty, but the TV's own "Continue
            // watching" row is from the last time.
            if (now != before) change.get().serverChanged()
            scope.launch { followStore() }
            scope.launch { for (due in wakeToDecide) if (decideDue) quietly { decide() } }
            scope.launch { for (due in wakeToLearn) if (learnDue && interruption.visible) quietly { learn() } }
            // Somebody signed in: learn where their box is.
            scope.launch { prefs.isLoggedIn.distinctUntilChanged().drop(1).collect { if (it) learnSoon() } }
            learnSoon()
        }
    }

    /** Where to go. [address] is the box's, which it proved itself at
     *  ([proof]); null is the main server. */
    private class Move(val address: String?, val proof: Seen? = null)

    /** Which server it should be now, if that isn't the one in use. The box has
     *  [withinMs] to answer. */
    private suspend fun whereTo(withinMs: Long): Move? {
        val servers = prefs.servers()
        val box = servers.home
        val person = servers.main.userId
        if (box == null || person == null || !servers.samePerson) {
            return if (servers.inUse == Slot.BOX) Move(null) else null
        }
        // Without any network neither can be reached, and nothing can be told.
        if (!network.connected()) return null
        val asked = seen(null, network.ways())
        val place = home.findBox(box, person, known = servers.box.origin, withinMs = withinMs)
        if (place == null) {
            if (servers.inUse == Slot.MAIN) return null
            // It was looked for over other networks than the device is on by
            // now, which is a reason of its own to look again.
            if (network.ways() != asked.ways) return null
            // It was too busy for the question, but not for something that it
            // was asked before.
            val last = answered
            if (last != null && holds(last, servers.box.origin) && last.time >= asked.time) return null
            return Move(null)
        }
        val proof = Seen(place.address, listOf(place.way), asked.slept, asked.time)
        if (place.address == servers.box.origin) proven = proof
        if (servers.inUse == Slot.BOX && place.address == servers.box.origin) return null
        return Move(place.address, proof)
    }

    private suspend fun go(to: Move) {
        if (to.address == null) {
            prefs.useMain()
            Log.i(TAG, "using the main server")
            return
        }
        if (!prefs.useBox(to.address)) return
        proven = to.proof
        boxWaits = false
        Log.i(TAG, "using the box at home")
        // The same server at another address: the ids are good still, but not
        // the connections.
        if (_slot.value == Slot.BOX) change.get().serverChanged()
    }

    /** Whoever changed it (this class, a refused sign-in, a sign-out): what
     *  belongs to the old server goes, and then the screens hear of it. */
    private suspend fun followStore() {
        val slots = prefs.slot.distinctUntilChanged().retryWhen { e, _ ->
            Log.w(TAG, "can't read the stored servers", e)
            delay(timing.silentMs)
            true
        }
        slots.collect { now ->
            if (now == _slot.value) return@collect
            change.get().serverChanged()
            _slot.value = now
        }
    }

    private suspend fun decide() {
        try {
            decideNow()
        } finally {
            unanswered = false
        }
    }

    private suspend fun decideNow() {
        while (true) {
            // Nothing to choose from: nothing to wait for either.
            if (prefs.servers().home == null) {
                decideDue = false
                return
            }
            decideDue = false
            // Looking does no harm under a film. If the box is there, nothing
            // changes, whatever happened to the network meanwhile.
            val onBox = _slot.value == Slot.BOX
            val to = whereTo(if (onBox) HomeRepository.BUSY_BOX_MS else HomeRepository.FIND_BOX_MS)
            if (to == null) {
                boxWaits = false
                return
            }
            // The same server at another address: whatever plays, its ids are
            // good, and its reports arrive again.
            if (onBox && to.address != null) return deciding.withLock { go(to) }
            // Leaving a server that is gone ends paused music. To the box
            // there is no hurry.
            val must = to.address == null || unanswered
            if (!must && !homeInFront) {
                boxWaits = true
                return
            }
            // Under the lock, so that whatever opens from now on finds the
            // servers as they are after this ([use]).
            val done = deciding.withLock {
                val playing = interruption.playing()
                val go = playing == Playing.NOTHING || (playing == Playing.PAUSED && must)
                if (go) {
                    if (playing == Playing.PAUSED) interruption.stopPaused()
                    go(to)
                }
                go
            }
            if (done) return
            // Until that is over, or there is a new reason to look.
            while (!decideDue) {
                when (interruption.playing()) {
                    Playing.NOW -> delay(timing.pollMs)
                    Playing.PAUSED -> if (must) break else delay(5 * timing.pollMs)
                    Playing.NOTHING -> break
                }
            }
            // The player's last report goes to the server it played from.
            delay(timing.pollMs / 2)
        }
    }

    /**
     * Use [wanted] for something of that server that is opened from outside: a
     * tile of the launcher holds an id of the server that was in use when it
     * was put there. False when that isn't possible. A decision that is still
     * under way doesn't come after this one (see [Interruption.opening], which
     * the caller has called), and later the app finds its way back to the box
     * by itself.
     */
    suspend fun use(wanted: Slot): Boolean {
        settle()
        quietly {
            deciding.withLock {
                val servers = prefs.servers()
                val box = servers.home
                val person = servers.main.userId
                if (servers.inUse == wanted) return@withLock
                if (wanted == Slot.MAIN) {
                    go(Move(null))
                } else if (box != null && person != null && servers.samePerson) {
                    val asked = seen(null, emptyList())
                    val place = home.findBox(box, person, known = servers.box.origin) ?: return@withLock
                    go(Move(place.address, Seen(place.address, listOf(place.way), asked.slept, asked.time)))
                }
            }
        }
        val now = prefs.slot.first()
        withTimeoutOrNull(timing.silentMs) { slot.first { it == now } } // the screens' word for it (followStore)
        return now == wanted
    }

    // ── What sets it off ────────────────────────────────────────────────────

    private suspend fun quietly(look: suspend () -> Unit) {
        try {
            look()
        } catch (e: Exception) {
            // Whatever it was (a full disk, an answer that is none), the next
            // time is soon enough: nothing here tries again by itself.
            currentCoroutineContext().ensureActive()
            Log.w(TAG, "looking for the box failed", e)
        }
    }

    /** Asks the main server where the box is, and goes there. */
    private suspend fun learn() {
        learnDue = false
        val servers = prefs.servers()
        if (!servers.main.signedIn) return
        if (servers.inUse == Slot.BOX) {
            // It can end the sign-in, or forget the box.
            if (interruption.playing() == Playing.NOTHING) home.keepMainSignIn()
        } else if (home.learn()) {
            decideSoon()
        }
    }

    /** The main server is in use, and there is a box: it was restarted, or the
     *  Wi-Fi was gone for a moment. Is it back? */
    private suspend fun lookForBox() {
        val servers = prefs.servers()
        val box = servers.home ?: return
        val person = servers.main.userId ?: return
        if (servers.inUse == Slot.BOX || !servers.samePerson) return
        if (home.findBox(box, person, known = servers.box.origin) != null) decideSoon()
    }

    private fun decideSoon() {
        decideDue = true
        wakeToDecide.trySend(Unit)
    }

    /** At once, or when the app is on the screen again. */
    private fun learnNow() {
        learnDue = true
        wakeToLearn.trySend(Unit)
    }

    private fun learnSoon() {
        scope.launch {
            delay(timing.learnAfterMs)
            learnNow()
        }
    }

    private fun onNetworkChanged() {
        networkNo++
        proven = null
        refused = null
        if (!settled) return
        scope.launch {
            val on = networkNo
            delay(timing.networkSettlesMs)
            if (on != networkNo) return@launch
            decideSoon()
            learnNow()
        }
    }

    /** The activity is on the screen. */
    fun onVisible() {
        interruption.visible = true
        val away = hiddenAt?.let { clock() - it }
        hiddenAt = null
        if (away != null && away > timing.awayMs) {
            proven = null
            decideSoon()
            learnNow()
        } else {
            wakeToLearn.trySend(Unit)
        }
        whileVisible?.cancel()
        whileVisible = scope.launch {
            launch {
                while (true) {
                    delay(timing.learnAgainMs)
                    learnNow()
                }
            }
            while (true) {
                delay(timing.lookAgainMs)
                quietly { lookForBox() }
            }
        }
    }

    fun onHidden() {
        interruption.visible = false
        hiddenAt = clock()
        whileVisible?.cancel()
        whileVisible = null
    }

    // ── What the network stack asks and tells ───────────────────────────────

    init {
        // The player's own requests don't go through the app's HTTP client,
        // but for those that have to take another network than everything else.
        HomeDataSource.over = { url -> if (network.route != null && isBoxs(url)) overHome else null }
        StreamTokenVault.mayRequest = { url ->
            _slot.value != Slot.BOX || runBlocking {
                val target = url.toHttpUrlOrNull()
                val box = prefs.servers().box
                target == null || !box.serves(target) || boxIsAt(box.origin)
            }
        }
    }

    private fun isBoxs(url: String): Boolean {
        val target = url.toHttpUrlOrNull() ?: return false
        return runBlocking { prefs.servers() }.box.serves(target)
    }

    /** For the player. Patient: the first piece of a film that is converted
     *  waits for the converting to start, and a subtitle for the whole film to
     *  be read. */
    private val overHome: OkHttpClient by lazy {
        OkHttpClient.Builder()
            .socketFactory(HomeSockets { network.route })
            .connectTimeout(10, TimeUnit.SECONDS)
            .readTimeout(60, TimeUnit.SECONDS)
            .build()
    }

    override suspend fun boxIsAt(origin: String?, lastWord: Boolean): Boolean {
        if (holds(proven, origin)) return true
        return proving.withLock {
            if (holds(proven, origin)) return@withLock true
            val no = refused
            if (!lastWord && no != null && holds(no, origin) && clock() - no.time < timing.refusedMs) return@withLock false
            val now = seen(origin, network.ways())
            val servers = prefs.servers()
            val place = if (origin == null || servers.box.origin != origin) null else home.isThere(servers)
            if (place != null) {
                proven = Seen(origin, listOf(place.way), now.slept, now.time)
            } else {
                refused = seen(origin, now.ways)
            }
            place != null
        }
    }

    /** Whether the box is in use, and there. */
    suspend fun onBox(): Boolean = _slot.value == Slot.BOX && boxIsAt(prefs.servers().box.origin)

    override fun silent(slot: Slot) {
        if (!settled || slot != _slot.value) return
        if (slot == Slot.BOX) proven = null
        check(slot)
    }

    override fun awaitBox(origin: String?): (answered: Boolean) -> Unit {
        val watch = scope.launch {
            while (true) {
                delay(timing.slowMs)
                if (_slot.value == Slot.BOX) check(Slot.BOX, again = true)
            }
        }
        return { ok ->
            watch.cancel()
            if (ok) answered = seen(origin, way)
        }
    }

    /** Look again because [slot] gives no answer. If it does after all, nothing
     *  changes, and whoever waits for it goes on waiting. Soon after the last
     *  look it's put off a little, or left out when the caller comes [again]
     *  by itself. */
    private fun check(slot: Slot, again: Boolean = false) {
        val between = if (slot == Slot.BOX) timing.slowMs else timing.silentMs
        val wait = synchronized(this) {
            val wait = (checkedAt + between - clock()).coerceAtLeast(0L)
            if (checkComing || (again && wait > 0)) return
            checkComing = true
            if (wait == 0L) checkedAt = clock()
            wait
        }
        scope.launch {
            delay(wait)
            synchronized(this@ServerSwitch) {
                checkComing = false
                if (slot != _slot.value) return@launch // it has changed since
                checkedAt = clock()
            }
            unanswered = true
            decideSoon()
        }
    }

    override fun refusedByBox(refreshToken: String?) {
        if (leavingBox) return
        leavingBox = true
        scope.launch {
            try {
                while (interruption.playing() == Playing.NOW) delay(timing.pollMs)
                if (interruption.playing() == Playing.PAUSED) interruption.stopPaused()
                // Back to the main server; the box is known still, and the app
                // signs in there anew.
                if (prefs.dropSignIn(Slot.BOX, refreshToken)) learnNow()
            } finally {
                leavingBox = false
            }
        }
    }

    private companion object {
        const val TAG = "ServerSwitch"

        /** A device that slept this long can be somewhere else. */
        const val SLEPT_MS = 10_000L
    }
}
