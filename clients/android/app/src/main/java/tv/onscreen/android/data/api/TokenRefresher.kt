package tv.onscreen.android.data.api

import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.NonCancellable
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.coroutines.withContext
import retrofit2.HttpException
import tv.onscreen.android.data.home.ServerSignIn
import tv.onscreen.android.data.home.Slot
import tv.onscreen.android.data.model.LogoutRequest
import tv.onscreen.android.data.model.RefreshRequest
import tv.onscreen.android.data.model.TokenPair
import tv.onscreen.android.data.prefs.ServerPrefs

/**
 * The one place that renews a sign-in, on the main server and on the box at
 * home. Every renewal retires the refresh token it is done with, and a server
 * that sees a retired one again takes it for stolen and signs the user out on
 * all their devices. So for each server there is only ever one at a time, and
 * what it gives is stored with the server that the renewed token is of
 * ([ServerPrefs.renewTokens]), whichever is in use by then.
 */
class TokenRefresher(
    private val prefs: ServerPrefs,
    // The plain auth client: no bearer of its own, and no authenticator that
    // would answer a 401 by coming back here.
    private val api: () -> OnScreenApi,
    // Its 5 s bearer cache has to go with every token write, or the next
    // requests carry the rotated-out token and all come back with a 401.
    private val authInterceptor: AuthInterceptor,
    private val gate: () -> ServerGate = { ServerGate.NONE },
    /** The main server's sign-in is over, and the app is signed out. */
    private val onSignedOut: suspend (ServerSignIn) -> Unit = {},
) {
    sealed interface Result {
        class Renewed(val accessToken: String) : Result

        /** The server's verdict: this sign-in can't be renewed. */
        data object Rejected : Result

        /** No answer, or a server that is in trouble. Nothing was changed. */
        data object Failed : Result
    }

    private val locks = Slot.entries.associateWith { Mutex() }

    /** The refresh token that the box refused. Its sign-in is dropped only
     *  when nothing plays from there any more, and until then the token isn't
     *  tried again. */
    @Volatile
    private var refusedByBox: String? = null

    /** What a renewal gave after the app had signed out, by the token that it
     *  retired: the sign-out ([revoke]) ends that one instead. */
    private val orphans = object : LinkedHashMap<String, TokenPair>() {
        override fun removeEldestEntry(eldest: MutableMap.MutableEntry<String, TokenPair>?) = size > 2
    }

    /** An access token for [slot] other than [used], which doesn't work any
     *  more (null: the request had none). Somebody else may have renewed it
     *  already. */
    suspend fun renew(slot: Slot, used: String?): Result = locks.getValue(slot).withLock {
        // Not to be given up half-way: the server may have retired the old
        // token by then, and the new one would be lost.
        withContext(NonCancellable) { renewLocked(slot, used) }
    }

    private suspend fun renewLocked(slot: Slot, used: String?): Result {
        val there = prefs.servers()[slot]
        there.accessToken?.takeIf { it != used }?.let { return Result.Renewed(it) }
        val token = there.refreshToken ?: return rejected(slot, there, null)
        if (slot == Slot.BOX && token == refusedByBox) {
            gate().refusedByBox(token)
            return Result.Rejected
        }
        // By absolute URL: the app can change servers while this is out, and
        // the token must reach the server that it is of.
        val origin = there.origin ?: return Result.Failed
        // The 401 can be a stranger's: the device may have gone to another
        // network while the request was out, and this is the one thing that
        // nobody else may ever see.
        if (slot == Slot.BOX && !gate().boxIsAt(origin)) return Result.Failed
        val pair = try {
            api().refreshAt("$origin/api/v1/auth/refresh", RefreshRequest(token)).data
        } catch (e: CancellationException) {
            throw e
        } catch (e: Exception) {
            // Only a DEFINITIVE rejection ends the sign-in. A timeout, a
            // dropped Wi-Fi frame, or a 502 while the server restarts is
            // transient: wiping the tokens there ejected the viewer mid-show
            // and forced a new sign-in, from a blip the next request would
            // have survived. 401/403 from the refresh endpoint means the
            // refresh token really is dead (expired, revoked, or
            // reuse-detected), when it is OnScreen that says so, with a code
            // of its own: a proxy or a router in front of it can refuse too,
            // with a page or an error of theirs.
            val definitive = e is HttpException && e.code() in setOf(401, 403) && e.apiError()?.code != null
            return if (definitive) rejected(slot, there, token) else Result.Failed
        }
        val kept = prefs.renewTokens(
            token, pair.access_token, pair.refresh_token, pair.asset_token, pair.user_id, pair.username,
        )
        authInterceptor.invalidateCache()
        if (kept) return Result.Renewed(pair.access_token)
        synchronized(orphans) { orphans[token] = pair }
        return Result.Failed
    }

    private suspend fun rejected(slot: Slot, there: ServerSignIn, token: String?): Result {
        if (slot == Slot.BOX) {
            refusedByBox = token
            gate().refusedByBox(token)
        } else if (prefs.dropSignIn(slot, token)) {
            // Not a blind clear (see dropSignIn): a sign-in can be storing its
            // tokens right now.
            authInterceptor.invalidateCache()
            // A bare request after a sign-out ends here too, and is no news.
            if (there.signedIn) onSignedOut(there)
        }
        return Result.Rejected
    }

    /**
     * Ends a sign-in, [was], that the app has already forgotten.
     *
     * The revoke has to run under VALID claims or it is a silent no-op: the
     * logout route runs under Optional auth, which never rejects, so an
     * expired bearer yields nil claims and the handler clears cookies and
     * answers 204 having revoked nothing, leaving the 30-day refresh session
     * alive after a sign-out that reported success. The access token lapses
     * after an hour and nothing refreshes it while the app idles, so this
     * rotates first and sends the resulting token explicitly.
     *
     * Best effort: the server may be unreachable. The app is signed out
     * regardless. [isThere] is asked before each of the two steps.
     */
    suspend fun revoke(slot: Slot, was: ServerSignIn, isThere: suspend () -> Boolean = { true }) = locks.getValue(slot).withLock {
        val origin = was.origin ?: return@withLock
        // A renewal that was under way when the app signed out has retired the
        // token: end what it gave.
        val late = was.refreshToken?.let { t -> synchronized(orphans) { orphans.remove(t) } }
        val token = late?.refresh_token ?: was.refreshToken
        if (token.isNullOrEmpty() || !isThere()) return@withLock
        try {
            val rotated = try {
                api().refreshAt("$origin/api/v1/auth/refresh", RefreshRequest(token)).data
            } catch (e: CancellationException) {
                throw e
            } catch (_: Exception) {
                null // the stored pair will have to do
            }
            val bearer = listOf(rotated?.access_token, late?.access_token, was.accessToken)
                .firstOrNull { !it.isNullOrEmpty() }
            // The rotation retired the old token: revoke the one it issued.
            // The superseded one would trip the server's reuse detection
            // instead of reading as a clean sign-out.
            val revoke = rotated?.refresh_token?.takeIf { it.isNotEmpty() } ?: token
            if (!isThere()) return@withLock
            api().logoutAt("$origin/api/v1/auth/logout", LogoutRequest(revoke), bearer?.let { "Bearer $it" })
        } catch (e: CancellationException) {
            throw e
        } catch (_: Exception) {
        }
    }
}
