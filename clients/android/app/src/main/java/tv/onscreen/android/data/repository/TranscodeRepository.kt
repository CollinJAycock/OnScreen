package tv.onscreen.android.data.repository

import retrofit2.HttpException
import tv.onscreen.android.data.api.HeartbeatRefusal
import tv.onscreen.android.data.api.OnScreenApi
import tv.onscreen.android.data.api.PlaybackRefusedException
import tv.onscreen.android.data.api.StreamLimit
import tv.onscreen.android.data.api.TooManyStreamsException
import tv.onscreen.android.data.model.PlaybackDecision
import tv.onscreen.android.data.model.PlaybackDecisionRequest
import tv.onscreen.android.data.model.TranscodeRequest
import tv.onscreen.android.data.model.TranscodeSession
import tv.onscreen.android.playback.StreamSession
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch
import tv.onscreen.android.data.home.ItemServers
import javax.inject.Inject
import javax.inject.Singleton

@Singleton
class TranscodeRepository @Inject constructor(
    private val api: OnScreenApi,
    /** Where a session is ended: on the server that it runs on, whichever is
     *  in use by then (null in tests: the one in use). */
    private val items: ItemServers? = null,
) {
    suspend fun start(
        itemId: String,
        height: Int,
        positionMs: Long,
        fileId: String? = null,
        videoCopy: Boolean = false,
        audioStreamIndex: Int? = null,
        supportsHevc: Boolean = true,
        supportsAv1: Boolean = false,
        burnSubtitleStreamIndex: Int? = null,
        nightMode: Boolean = false,
        playbackRate: Float = 1f,
    ): TranscodeSession {
        return try {
            api.startTranscode(
                itemId,
                TranscodeRequest(
                    file_id = fileId,
                    height = height,
                    position_ms = positionMs,
                    video_copy = videoCopy,
                    audio_stream_index = audioStreamIndex,
                    supports_hevc = supportsHevc,
                    supports_av1 = supportsAv1,
                    burn_subtitle_stream_index = burnSubtitleStreamIndex,
                    night_mode = if (nightMode) true else null,
                    playback_rate = playbackRate.takeIf { it > 1f }?.toDouble(),
                )
            ).data.also { items?.started(it.session_id, itemId) }
        } catch (e: HttpException) {
            // Over the user's concurrent-stream limit: a TooManyStreamsException
            // carrying the server's sentence (StreamLimit).
            throw StreamLimit.of(e) ?: e
        }
    }

    /** Server-authoritative play decision (capability profiles): the verdict
     *  ("directPlay" | "directStream" | "transcode" | "unsupported"), the file
     *  it is for, and an optimized version to play instead when the server
     *  picked one. Null on any failure so the caller falls back to the local
     *  PlaybackHelper — except the server refusing playback outright: the
     *  concurrent-stream limit throws [TooManyStreamsException], and a parental
     *  watch limit or an admin stop (403 PARENTAL_LIMIT / PLAYBACK_STOPPED,
     *  the gates transcode Start runs) throws [PlaybackRefusedException]. Those must
     *  stop playback, not be routed around by a local decision that meets the
     *  same refusal one call later (or, for a direct play, as a bare stream
     *  error with no reason). The device's X-Client-Capabilities
     *  header (added by AuthInterceptor) tells the server what this device can
     *  decode. See docs/capability-profiles.md. [nightMode] asks for the
     *  verdict with the sound filtered (PlaybackDecision.night_mode). */
    suspend fun decide(itemId: String, fileId: String?, nightMode: Boolean = false): PlaybackDecision? {
        return try {
            api.playbackDecision(
                itemId,
                PlaybackDecisionRequest(file_id = fileId, night_mode = if (nightMode) true else null),
            ).data
        } catch (e: HttpException) {
            StreamLimit.of(e)?.let { throw it }
            when (val refusal = HeartbeatRefusal.forbidden(e)) {
                is HeartbeatRefusal.WatchLimit, is HeartbeatRefusal.PlaybackStopped ->
                    throw PlaybackRefusedException(refusal)
                // A 403 for the content rating, an older server: fall back.
                else -> null
            }
        } catch (e: kotlinx.coroutines.CancellationException) {
            throw e
        } catch (_: Exception) {
            null
        }
    }

    suspend fun stop(sessionId: String, token: String) {
        try {
            api.stopTranscode(sessionId, token)
        } catch (_: Exception) {
            // Best-effort cleanup.
        }
    }

    /** [stop] for a session whose player is gone, fired and forgotten on a
     *  scope that outlives the caller: a service being destroyed, a player
     *  evicted from the handoff slot. */
    fun stopDetached(session: StreamSession) {
        detached.launch { stop(session.id, session.token) }
    }

    private val detached = CoroutineScope(SupervisorJob() + Dispatchers.IO)
}
