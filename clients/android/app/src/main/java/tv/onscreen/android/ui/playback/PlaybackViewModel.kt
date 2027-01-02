package tv.onscreen.android.ui.playback

import androidx.lifecycle.ViewModel
import androidx.lifecycle.viewModelScope
import dagger.hilt.android.lifecycle.HiltViewModel
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.withLock
import tv.onscreen.android.BuildConfig
import tv.onscreen.android.R
import tv.onscreen.android.i18n.UiText
import tv.onscreen.android.data.model.AudioStream
import tv.onscreen.android.data.model.EpisodeRange
import tv.onscreen.android.data.model.ChildItem
import tv.onscreen.android.data.model.ItemDetail
import tv.onscreen.android.data.model.ItemFile
import tv.onscreen.android.data.model.Marker
import tv.onscreen.android.data.model.PlaybackDecision
import retrofit2.HttpException
import tv.onscreen.android.data.api.HeartbeatRefusal
import tv.onscreen.android.data.api.PlaybackRefusedException
import tv.onscreen.android.data.api.PlaybackStop
import tv.onscreen.android.data.api.StreamLimit
import tv.onscreen.android.data.api.TooManyStreamsException
import tv.onscreen.android.data.api.apiError
import tv.onscreen.android.data.model.SubtitleMode
import tv.onscreen.android.data.model.SubtitleStream
import tv.onscreen.android.data.prefs.ServerPrefs
import tv.onscreen.android.data.repository.AudiobookRepository
import tv.onscreen.android.data.repository.ItemRepository
import tv.onscreen.android.data.repository.PreferencesRepository
import tv.onscreen.android.data.repository.TranscodeRepository
import tv.onscreen.android.data.repository.WatchLimitRepository
import tv.onscreen.android.playback.AudiobookSpeed
import tv.onscreen.android.playback.BookSpeed
import tv.onscreen.android.playback.MediaVersions
import tv.onscreen.android.playback.NightMode
import tv.onscreen.android.playback.PlayQueue
import tv.onscreen.android.playback.NowPlaying
import tv.onscreen.android.playback.StreamSession
import tv.onscreen.android.playback.StreamTokenVault
import tv.onscreen.android.playback.VideoSpeed
import java.io.IOException
import javax.inject.Inject

sealed class PlaybackSource {
    /** The source replaces one the viewer may have paused, and loads paused
     *  then: switching night mode, or a speed the old stream couldn't keep
     *  up with. Any other new source plays. */
    abstract val keepsPause: Boolean

    /**
     * A file played as-is over HTTP range requests.
     *
     * @property optimized the item's optimized version (v2.6) rather than one
     *   of its files: an MP4 with one AAC track and no subtitle tracks, so
     *   every subtitle is side-loaded as on a server session.
     */
    data class DirectPlay(
        val url: String,
        val startMs: Long,
        val optimized: Boolean = false,
        override val keepsPause: Boolean = false,
    ) : PlaybackSource()

    /** Whether every subtitle track is side-loaded (none is in the stream):
     *  a server session, or an optimized version. */
    val sideLoadsAllSubtitles: Boolean
        get() = this is Hls || (this is DirectPlay && optimized)
    /**
     * Server-issued HLS session.
     *
     * @property playlistUrl absolute URL of the M3U8, WITHOUT its `?token=`
     *   (held in StreamTokenVault and re-attached by the data source).
     * @property offsetMs absolute content-time position the HLS stream
     *   actually opens at — used for scrubber-time mapping (display
     *   position = player position + offsetMs). Server-reported
     *   `start_offset_sec * 1000` when present (the keyframe-snapped
     *   position the muxer chose, which may be earlier than the
     *   resume position the client asked for); falls back to the
     *   requested resume position when the server didn't return the
     *   field (older builds).
     * @property initialSeekMs in-stream start (in HLS-stream-relative
     *   ms): the content position asked for, less [offsetMs]
     *   (PlaybackHelper.hlsStartMs), so a remux starts on the resume
     *   point rather than the keyframe before it and a stream that covers
     *   the whole file resumes where it should, not at 0:00. Further in
     *   when the server returns a larger `seg0_audio_gap_sec` — a
     *   mid-stream start with AC3 → AAC re-encode, where the AAC
     *   encoder's first valid frame lands a few seconds after video's
     *   first packet — so the first thing the user sees coincides with
     *   the first audible frame instead of silent video. The player
     *   seeks here on first start, 0 included.
     * @property nightMode the server filters this session's sound (night
     *   mode), by its own word: what the control shows.
     * @property playbackRate the fastest speed the server converts this
     *   session for; it runs dry above it.
     */
    data class Hls(
        val playlistUrl: String,
        val offsetMs: Long,
        val initialSeekMs: Long = 0L,
        val nightMode: Boolean = false,
        val playbackRate: Float = VideoSpeed.NORMAL,
        override val keepsPause: Boolean = false,
    ) : PlaybackSource()
}

/**
 * A subtitle track the player should side-load alongside the media source.
 *
 * Server HLS sessions carry NO text streams — `transcodeStartRequest` has no
 * subtitle field, and the server extracts subtitles as separate `.vtt` files
 * rather than muxing them into the session playlist. So on every transcode /
 * remux path ExoPlayer's track selector sees zero text tracks and subtitle
 * selection silently does nothing. Side-loading the server's WebVTT rendition
 * as an explicit [androidx.media3.common.MediaItem.SubtitleConfiguration] is
 * what actually makes the subtitle picker work there.
 *
 * @property url absolute `/media/subtitles/{fileId}/{absoluteStreamIndex}`
 *   (or `/media/external-subtitles/{id}`) URL, already carrying `?token=`.
 *   Note the ABSOLUTE stream index — that endpoint's convention, unlike the
 *   ffmpeg-facing `audio_stream_index` which is relative.
 */
data class SubtitleTrackSource(
    val url: String,
    val language: String,
    val label: UiText,
    val forced: Boolean,
    val sdh: Boolean = false,
    /** Stable side-load format id — `sub:emb:{absIndex}` for an embedded
     *  stream, `sub:ext:{id}` for an external file. Stamped onto the
     *  Media3 SubtitleConfiguration so the fragment can select and
     *  identify the track by TrackGroup format id instead of by language
     *  string (which made same-language duplicates unreachable). */
    val trackId: String,
    /** Absolute embedded stream index; null for external files. */
    val embeddedIndex: Int? = null,
)

/**
 * An image-based subtitle stream (PGS / VobSub / DVB) the picker offers on a
 * server session, which can't carry it as text: picking it plays its OCR'd
 * text version when there is one ([textTrackId]), else restarts the session
 * with the picture track burned into the video.
 *
 * @property streamIndex the stream's ABSOLUTE index (SubtitleStream.index),
 *   what burn_subtitle_stream_index takes.
 * @property textTrackId the side-load id (`sub:ext:{id}`) of the stream's
 *   text version, when the server has one and it is among the side-loads.
 */
data class ImageSubtitleOption(
    val streamIndex: Int,
    val label: UiText,
    val textTrackId: String?,
)

/** Why a burn-in pick didn't take: the player says so and stays on the
 *  stream it has. */
enum class BurnInFailure {
    /** 400 BURN_IN_UNSUPPORTED: nothing can be burned into this video (a
     *  stacked movie). */
    UNSUPPORTED,

    /** 400 INVALID_SUBTITLE_STREAM / SUBTITLE_NOT_IMAGE: not a picture track
     *  of this file (any more). */
    UNAVAILABLE,

    /** 503 BURN_IN_UNAVAILABLE: no transcode worker on the server can burn
     *  subtitles in (an older remote worker). */
    SERVER,

    /** Anything else: the new session didn't start. */
    FAILED,
}

/** A change to the stream the server couldn't make: the player says so. */
enum class StreamNotice {
    /** Night mode was switched on, and the sound plays as it is. */
    NIGHT_MODE_UNAVAILABLE,

    /** The converted stream can't be watched faster than normal: it is back
     *  at 1x. */
    SPEED_UNAVAILABLE,
}

data class PlaybackUiState(
    val source: PlaybackSource? = null,
    val item: ItemDetail? = null,
    /** The item's file being played (the picked version, a stacked movie's
     *  first part): its chapters, frame rate and length. */
    val file: ItemFile? = null,
    val audioStreams: List<AudioStream> = emptyList(),
    val subtitles: List<SubtitleStream> = emptyList(),
    /** Side-load sources matching [subtitles], in the same order. Empty when
     *  no token is available or the source can render its own text tracks. */
    val subtitleSources: List<SubtitleTrackSource> = emptyList(),
    val markers: List<Marker> = emptyList(),
    val nextEpisode: ChildItem? = null,
    val preferredAudioLang: String? = null,
    val preferredSubtitleLang: String? = null,
    /** When the preferred subtitle language comes on by itself: the full
     *  track, the forced one, or the full one only while the audio is in
     *  another language (SubtitleMode; the fragment's
     *  refreshPreferenceSubtitle). */
    val subtitleMode: SubtitleMode = SubtitleMode.ALWAYS,
    /** Audiobooks: the book's listening speed once the lookup returns (null
     *  for anything else, and until then). The fragment applies it to the
     *  player; the player carries it into the background service. */
    val listeningRate: Float? = null,
    /** Audio: what the background media session names as playing (title,
     *  artist, album), once its parents are looked up. The fragment hands it
     *  over with the player. Null for video, and until then. */
    val nowPlaying: NowPlaying? = null,
    /** Audio: the cover of the album (a track's) or book (a chapter's) the
     *  item sits in, for the now-playing screen when the item has no art of
     *  its own. Looked up with [nowPlaying]; null until then. */
    val parentPosterPath: String? = null,
    /** The ABSOLUTE index of the image-based subtitle stream burned into the
     *  playing session's video, or null. Text tracks stay off meanwhile. */
    val burnedSubtitleIndex: Int? = null,
    /** Video: the speed [source] is to be played at. A book's or a track's
     *  is [listeningRate]. */
    val videoSpeed: Float = VideoSpeed.NORMAL,
    val error: String? = null,
)

@HiltViewModel
class PlaybackViewModel @Inject constructor(
    private val itemRepo: ItemRepository,
    private val transcodeRepo: TranscodeRepository,
    private val preferencesRepo: PreferencesRepository,
    private val watchLimitRepo: WatchLimitRepository,
    private val serverPrefs: ServerPrefs,
    private val audiobooks: AudiobookRepository,
) : ViewModel() {

    private val _uiState = MutableStateFlow(PlaybackUiState())
    val uiState: StateFlow<PlaybackUiState> = _uiState

    private val _burnInFailure = MutableStateFlow<BurnInFailure?>(null)

    /** A burn-in pick (or its undoing) that didn't take, until the fragment
     *  has said so ([burnInFailureShown]). */
    val burnInFailure: StateFlow<BurnInFailure?> = _burnInFailure

    fun burnInFailureShown() {
        _burnInFailure.value = null
    }

    private val _streamNotice = MutableStateFlow<StreamNotice?>(null)

    /** Something the server couldn't do to the stream, until the fragment
     *  has said so ([streamNoticeShown]). */
    val streamNotice: StateFlow<StreamNotice?> = _streamNotice

    fun streamNoticeShown() {
        _streamNotice.value = null
    }

    /** Night mode as the viewer last had it: every session start asks for it
     *  while on. Whether the sound playing IS filtered is the server's answer,
     *  [PlaybackSource.Hls.nightMode]. */
    private var nightWanted = false

    /** The speed the viewer watches this video at. Every session start asks
     *  the server to keep up with it; [PlaybackUiState.videoSpeed] is what
     *  the source playing allows. */
    private var speedWanted = VideoSpeed.NORMAL

    /** The night mode switch under way, for the next one to wait on. */
    private var nightSwitch: kotlinx.coroutines.Job? = null

    /** The file itself failed to play on this device ([fallbackFromDirectPlay]):
     *  nothing goes back to it. */
    private var directPlayFailed = false

    /** The server the item plays from ([prepare]). */
    private var baseUrl: String = ""

    private var transcodeSessionId: String? = null
    private var transcodeToken: String? = null
    var hlsOffsetMs: Long = 0L
        private set

    /** The live server session (transcode / remux), or null on direct play.
     *  A `playback.stop` event naming a session_id targets this player when
     *  it matches (see PlaybackStop.targets). */
    val activeSessionId: String?
        get() = transcodeSessionId

    /** The audio track the live server session maps (its ordinal among the
     *  file's audio streams), or null for the server's default, the first.
     *  Null on direct play too. */
    val sessionAudioOrdinal: Int?
        get() = lastTranscodeRequest?.audioStreamIndex

    // The track the saved audio language names in the file being played
    // (pickPreferredAudio): a server session starts with it, since one
    // carries a single audio track — the server's default otherwise, the
    // file's first, whatever the preference.
    private var preferredAudioOrdinal: Int? = null

    // Cache the inputs needed to re-issue a transcode session when
    // the user picks a different audio track. ExoPlayer's
    // setPreferredAudioLanguage works for direct play (the player
    // sees every track in the container), but a transcoded HLS
    // stream only carries the one audio the server picked at start
    // time — switching languages means a fresh session with a new
    // audio_stream_index. Null when the active source is direct-
    // play (no re-issue needed).
    private var lastTranscodeRequest: TranscodeRequest? = null

    private data class TranscodeRequest(
        val itemId: String,
        val fileId: String,
        val height: Int,
        val videoCopy: Boolean,
        val serverUrl: String,
        /** The audio track the CURRENT session was started with — a seek
         *  re-issue must carry it forward or the user's language choice
         *  silently resets to the server default. */
        val audioStreamIndex: Int? = null,
        /** The image-based subtitle stream burned into the CURRENT session
         *  (absolute index), carried forward by a seek re-issue or an audio
         *  switch like the audio track. [height] and [videoCopy] stay the
         *  unburned session's, so taking the burn off goes back to it (a
         *  remux again); startTranscode re-encodes while this is set. */
        val burnSubtitleIndex: Int? = null,
    )

    // Set while the active source is a direct play, so a fatal ExoPlayer
    // decode/demux error can re-issue the item as a server transcode (the
    // Android analogue of the web player's codec-escalation). Null on the
    // remux / transcode paths — those already run server-side, so a failure
    // there is a different problem. One-shot: cleared on the first fallback
    // so a transcode that also fails surfaces the real error instead of
    // looping.
    private var directPlayContext: DirectPlayContext? = null

    /** Set once the server ended this playback (admin stop / refused
     *  heartbeat — see [stopForRefusal]). A session start still in flight at
     *  that moment (seek re-issue, audio switch, direct-play fallback) must
     *  not become the new source. */
    private var refused = false

    private data class DirectPlayContext(
        val itemId: String,
        val fileId: String,
        val sourceHeight: Int,
        val serverUrl: String,
        val videoCodec: String?,
    )

    /** Files this device plays as a remux instead of directly: their direct
     *  play failed reading the container (see fallbackFromDirectPlay).
     *  Loaded from ServerPrefs at each prepare. */
    private var remuxOnlyFiles: Set<String> = emptySet()

    /**
     * Set while the active source is the item's optimized version (v2.6): the
     * source file and the server's verdict for it ([sourceVerdict], the
     * decision's source_decision), so a version that fails to play — or a
     * pick of an audio track it doesn't carry — falls back to the source the
     * way the server judged it. One-shot, like [directPlayContext].
     */
    private var optimizedFallback: OptimizedFallback? = null

    private data class OptimizedFallback(
        val itemId: String,
        val file: ItemFile,
        val sourceVerdict: String?,
        val serverUrl: String,
    )

    /** The file [prepare] picked (a version, a stack's first part): the one
     *  whose tracks the player lists. */
    var playingFileId: String? = null
        private set

    /** Whether the active source is an optimized version that can still fall
     *  back to its source ([fallbackFromOptimized]). */
    val playsOptimized: Boolean
        get() = optimizedFallback != null

    /**
     * Load [itemId] and emit the source to play from [startMs].
     *
     * [carriedSpeed]: the speed the previous chapter played at, when the
     * fragment chains from one chapter of a book to the next. It's the book's
     * speed, so the chapter starts at it rather than at 1× until a lookup
     * lands. Ignored unless [itemId] is a chapter of that same book.
     *
     * [fileId]: the version picked on the detail screen (MediaVersions); the
     * first listed file when null or gone.
     *
     * [videoSpeed]: the speed the episode before was watched at. Ignored for
     * audio.
     */
    /** [resumed]: the server session a player reclaimed from the background
     *  service is still reading (initPlayer took it back with its handoff
     *  metadata). It is adopted instead of a new session being started. */
    fun prepare(
        itemId: String,
        startMs: Long,
        serverUrl: String,
        carriedSpeed: BookSpeed? = null,
        resumed: StreamSession? = null,
        fileId: String? = null,
        videoSpeed: Float = VideoSpeed.NORMAL,
    ) {
        baseUrl = serverUrl
        viewModelScope.launch {
            try {
                val item = itemRepo.getItem(itemId)
                // A stacked movie (cd1 + cd2) starts from its first part,
                // whichever part was listed first: the server streams every
                // part from there as one movie.
                val file = MediaVersions.playFile(item.files, fileId)

                if (file == null) {
                    _uiState.value = PlaybackUiState(error = NO_PLAYABLE_FILE_SENTINEL)
                    return@launch
                }
                playingFileId = file.id

                // Parental watch-limit pre-flight — block a restricted user
                // before any stream/transcode starts. Fail-open if the check
                // itself errors; the transcode-start / progress 403 below still
                // catches a cap reached mid-session.
                try {
                    val wl = watchLimitRepo.get()
                    if (!wl.allowed) {
                        _uiState.value = PlaybackUiState(error = "watch_limit:${wl.reason ?: ""}")
                        return@launch
                    }
                } catch (_: Exception) { /* limit lookup failed — fail open */ }

                // applyLanguage = false: the account's interface language
                // waits for the next screen's read rather than recreate (and
                // restart) the player.
                val prefs = try { preferencesRepo.get(applyLanguage = false) } catch (_: Exception) { null }
                preferredAudioOrdinal = pickPreferredAudio(file.audio_streams, prefs?.preferred_audio_lang)
                remuxOnlyFiles = try { serverPrefs.remuxOnlyFiles() } catch (_: Exception) { emptySet() }
                speedWanted = if (VideoSpeed.appliesTo(item.type, file)) videoSpeed else VideoSpeed.NORMAL
                nightWanted = NightMode.offered(item.type, file) &&
                    try { serverPrefs.nightMode() } catch (_: Exception) { false }

                // Server-authoritative play decision (capability profiles). The
                // device's X-Client-Capabilities header (AuthInterceptor) tells the
                // server what it can decode; map the verdict to a PlaybackMode and
                // fall back to the local PlaybackHelper when the server is
                // unreachable. ExoPlayer range-requests, so no faststart refinement.
                // Over the user's concurrent-stream limit it throws instead
                // (TooManyStreamsException): no local fallback, no retry.
                val decision = transcodeRepo.decide(itemId, file.id, nightWanted)
                val verdict = decision?.decision
                // An optimized version (v2.6) the server picked over a
                // transcode of the source, played directly.
                val optimized = decision?.optimized
                val mode = run {
                    // "unsupported" (Dolby Vision) and "damaged" are handled
                    // below; no verdict falls back to the local decision.
                    // With night mode on, the verdict accounts for it; the
                    // local decision doesn't.
                    val resolved = if (decision == null && nightWanted) {
                        sessionMode(null, file)
                    } else {
                        sourceMode(verdict, file)
                    }
                    android.util.Log.i(
                        "PlaybackViewModel",
                        "playback decision: server=$verdict -> $resolved (${file.video_codec}/${file.audio_codec})" +
                            (optimized?.let { ", optimized version ${it.id} (source ${decision.source_decision})" } ?: ""),
                    )
                    resolved
                }

                // A damaged file (the integrity probe found its bitstream
                // undecodable): nothing plays it — direct play stalls, a
                // transcode comes out green — so say so instead of starting
                // anything. The server's verdict only; the local decision
                // can't tell.
                if (verdict == PlaybackHelper.VERDICT_DAMAGED) {
                    _uiState.value = PlaybackUiState(error = DAMAGED_SENTINEL)
                    return@launch
                }

                // Dolby Vision this device can't play: the server returns the
                // "unsupported" verdict for profile 5 when none of its workers
                // can tone-map it to SDR (docs/dolby-vision.md). Show a clear
                // message rather than a broken transcode. See refusesDolbyVision
                // for the local check behind it.
                if (PlaybackHelper.refusesDolbyVision(
                        verdict, mode, file.hdr_type, hasOptimized = optimized != null,
                        declaresProfile5 = "5" in PlaybackHelper.dolbyVisionProfiles(),
                    )
                ) {
                    _uiState.value = PlaybackUiState(error = "dolby_vision")
                    return@launch
                }

                // Default off; armed only on the direct-play branches below.
                directPlayContext = null
                optimizedFallback = null

                val source = if (resumed != null) {
                    // Re-entry onto a player reclaimed from the background
                    // service, still reading [resumed]. A new session here
                    // would never be read, and once live it retired the one
                    // the player IS reading, stopping the track. Adopt it.
                    adoptSession(resumed)
                    lastTranscodeRequest = when (mode) {
                        is PlaybackMode.Remux -> TranscodeRequest(itemId, file.id, 0, true, serverUrl)
                        is PlaybackMode.Transcode -> TranscodeRequest(itemId, file.id, mode.height, false, serverUrl)
                        is PlaybackMode.DirectPlay -> null
                    }
                    PlaybackSource.Hls(playlistUrl = resumed.playlistUrl, offsetMs = resumed.offsetMs)
                } else if (optimized != null) {
                    hlsOffsetMs = 0
                    lastTranscodeRequest = null
                    // Played like a file (its own stream token, else the
                    // asset token, re-attached by StreamTokenVault); progress
                    // still reports against the item. If it fails, the
                    // source plays the way the server judged it.
                    optimizedFallback = OptimizedFallback(itemId, file, decision.source_decision, serverUrl)
                    PlaybackSource.DirectPlay(
                        buildDirectPlayUrl(serverUrl, optimized.stream_url, optimized.stream_token),
                        startMs,
                        optimized = true,
                    )
                } else {
                    sourceFor(mode, itemId, file, startMs, serverUrl, preferredAudioOrdinal) ?: return@launch
                }

                // Markers (intro/credits) are episode-only on the
                // server but the endpoint returns an empty list for
                // other types, so we can call unconditionally.
                val markers = itemRepo.getMarkers(itemId)

                // Chained from the book's previous chapter: its speed, in the
                // first emission, so the fresh player never plays at 1×.
                val carriedRate = carriedSpeed
                    ?.takeIf { it.bookId == AudiobookSpeed.bookIdOf(item.type, item.id, item.parent_id) }
                    ?.let { AudiobookSpeed.clamp(it.rate) }

                _uiState.value = PlaybackUiState(
                    source = source,
                    item = item,
                    file = file,
                    audioStreams = file.audio_streams,
                    subtitles = file.subtitle_streams,
                    subtitleSources = buildSubtitleSources(serverUrl, file),
                    markers = markers,
                    preferredAudioLang = prefs?.preferred_audio_lang,
                    preferredSubtitleLang = prefs?.preferred_subtitle_lang,
                    subtitleMode = prefs?.let(SubtitleMode::of) ?: SubtitleMode.ALWAYS,
                    listeningRate = carriedRate,
                    videoSpeed = speedOn(source),
                )

                // Audiobooks: the book's saved listening speed — unless it
                // came along from the previous chapter.
                if (carriedRate == null) loadListeningSpeed(item)
                loadNowPlaying(item)

                // Auto-advance support: episodes within a season,
                // tracks within an album, chapter files within a book.
                // PlaybackFragment uses the type to decide whether to
                // surface an Up Next overlay (episodes) or just chain
                // silently (tracks, chapters — see AudioItemTypes).
                if (PlayQueue.contains(item.id)) {
                    // A track of an instant mix: the mix's next one, numbered
                    // or not (NextSiblingResolver asks PlayQueue first).
                    loadNextSibling(item.parent_id, item.index, item.type)
                } else if (item.parent_id != null) {
                    when (item.type) {
                        // From the end of a multi-episode file's range: the
                        // episodes it covers are already playing here.
                        "episode", "track" -> {
                            val last = EpisodeRange.last(item.index, item.index_end)
                            if (last != null) loadNextSibling(item.parent_id, last, item.type)
                        }
                        // By the book's listing, not the index: a chapter the
                        // scanner couldn't number still has a next one.
                        AudiobookSpeed.CHAPTER -> loadNextSibling(item.parent_id, item.index, item.type)
                    }
                }
            } catch (e: Exception) {
                _uiState.value = PlaybackUiState(error = playbackErrorMessage(e))
            }
        }
    }

    /** Map a playback-start failure onto the fragment's error sentinels.
     *  403 covers two distinct gates: the content-rating ceiling and the
     *  parental watch limit — parse the error code so each shows the right
     *  message instead of a raw "HTTP 403". */
    private fun playbackErrorMessage(e: Exception): String? = when {
        // Over the user's concurrent-stream limit (429 TOO_MANY_SESSIONS from
        // the play decision or transcode start): the server's sentence, on
        // the fragment's "Too many streams" dialog.
        e is TooManyStreamsException -> StreamLimit.sentinel(e.message)
        // A watch limit or an admin stop answered by the play decision
        // (TranscodeRepository.decide), already parsed: shown as Start's are.
        e is PlaybackRefusedException -> when (val r = e.refusal) {
            is HeartbeatRefusal.WatchLimit -> "watch_limit:${r.reason ?: ""}"
            is HeartbeatRefusal.PlaybackStopped -> PlaybackStop.sentinel(r.message)
            HeartbeatRefusal.ContentRevoked -> "content_restricted"
        }
        // The transcode-start integrity gate (422 FILE_DAMAGED): a damaged
        // file reached without the play decision's verdict (the call failed,
        // or a direct play escalated), shown as that verdict is.
        e is HttpException && e.code() == 422 && e.apiError()?.code == "FILE_DAMAGED" -> DAMAGED_SENTINEL
        e is HttpException && e.code() == 403 -> {
            val err = e.apiError()
            when (err?.code) {
                "PARENTAL_LIMIT" -> "watch_limit:${err.message ?: ""}"
                // An admin stopped this stream and the server refuses a
                // replacement session for the stop window (transcode Start →
                // 403 PLAYBACK_STOPPED, message already the full sentence).
                PlaybackStop.ERROR_CODE ->
                    PlaybackStop.sentinel(PlaybackStop.textFromServer(err.message))
                else -> "content_restricted"
            }
        }
        // No answer at all: the box at home that went silent, or no network.
        // What the exception says is for the log, in English only.
        e is IOException -> NO_CONNECTION_SENTINEL
        else -> e.message
    }

    /** The admin-stop sentinel when [e] is a 403 PLAYBACK_STOPPED, else null.
     *  The session re-issue paths (seek, audio switch) are best-effort and
     *  swallow failures — except this one, which must end playback. */
    private fun adminStopSentinel(e: Exception): String? =
        playbackErrorMessage(e)?.takeIf { PlaybackStop.isSentinel(it) }

    /** Look up the speed of the book [item] belongs to. Nothing for anything
     *  that isn't an audiobook — it plays at 1×. A failed lookup (or a
     *  server without the route) leaves the book at 1×, still adjustable. */
    /** Audio: look up the names the background session shows for [item],
     *  and from the same lookup its parent's cover. Best effort and off the
     *  start path: playback doesn't wait for it. */
    private fun loadNowPlaying(item: ItemDetail) {
        if (!tv.onscreen.android.playback.AudioItemTypes.isAudio(item.type)) return
        viewModelScope.launch {
            val (names, parent) = NowPlaying.resolveWithParent(itemRepo, item)
            if (_uiState.value.item?.id != item.id) return@launch
            _uiState.value = _uiState.value.copy(
                nowPlaying = names,
                parentPosterPath = NowPlaying.parentCover(item, parent),
            )
        }
    }

    private fun loadListeningSpeed(item: ItemDetail) {
        val bookId = AudiobookSpeed.bookIdOf(item.type, item.id, item.parent_id) ?: return
        viewModelScope.launch {
            val rate = audiobooks.rate(item.id, bookId) ?: AudiobookSpeed.NORMAL
            if (_uiState.value.item?.id != item.id) return@launch
            _uiState.value = _uiState.value.copy(listeningRate = rate)
        }
    }

    /** The viewer picked a speed (the fragment has already applied it to the
     *  player): record it, and save it for the book — fire-and-forget, so a
     *  failed save still leaves it in effect on this device. */
    fun setListeningRate(rate: Float) {
        val item = _uiState.value.item ?: return
        val bookId = AudiobookSpeed.bookIdOf(item.type, item.id, item.parent_id) ?: return
        val clamped = AudiobookSpeed.clamp(rate)
        _uiState.value = _uiState.value.copy(listeningRate = clamped)
        audiobooks.saveRate(item.id, bookId, clamped)
    }

    private suspend fun loadNextSibling(parentId: String?, currentIndex: Int?, type: String) {
        // Same resolver the MediaSessionService uses on its own
        // STATE_ENDED — keeps the in-fragment Up Next overlay and
        // the service-side autoplay aligned on what comes next, no
        // matter which surface the track ends on.
        val item = _uiState.value.item ?: return
        val next = tv.onscreen.android.playback.NextSiblingResolver(itemRepo)
            .resolve(item.id, type, parentId, currentIndex)
        if (next != null) {
            _uiState.value = _uiState.value.copy(nextEpisode = next)
        }
    }

    /** The mode to play [file] in for the server's [verdict] (the local
     *  decision when there is none, or "unsupported" / "damaged" — prepare
     *  refuses those before playing). A part of a stacked movie never direct plays
     *  (PlaybackHelper.forStack). */
    private fun sourceMode(verdict: String?, file: ItemFile): PlaybackMode {
        val mode = PlaybackHelper.modeFor(verdict, file) ?: PlaybackHelper.decide(file)
        if (mode is PlaybackMode.DirectPlay && file.id in remuxOnlyFiles && PlaybackHelper.canRemux(file)) {
            // This device couldn't read the file directly last time; skip
            // the failed attempt and remux straight away.
            return PlaybackMode.Remux
        }
        return if (MediaVersions.isPart(file)) PlaybackHelper.forStack(mode, file) else mode
    }

    /** [sourceMode] for night mode, which only a server session can play: in
     *  place of the file itself, one that copies its video (the server
     *  converts what it can't copy). */
    private fun sessionMode(verdict: String?, file: ItemFile): PlaybackMode {
        val mode = sourceMode(verdict, file)
        return if (mode is PlaybackMode.DirectPlay) PlaybackMode.Remux else mode
    }

    /** The speed [source] is played at: the viewer's, unless the server
     *  converts it for less. */
    private fun speedOn(source: PlaybackSource): Float {
        val max = (source as? PlaybackSource.Hls)?.playbackRate ?: return speedWanted
        return if (VideoSpeed.keepsUp(speedWanted, max)) speedWanted else max
    }

    /** This state playing [source] instead. */
    private fun PlaybackUiState.playing(source: PlaybackSource): PlaybackUiState =
        copy(source = source, videoSpeed = speedOn(source))

    /**
     * The source playing [file] in [mode] from [startMs]: the file itself
     * for a direct play (arming the transcode fallback), else a server
     * session with [audioStreamIndex]. Null when the server ended playback
     * meanwhile.
     */
    private suspend fun sourceFor(
        mode: PlaybackMode,
        itemId: String,
        file: ItemFile,
        startMs: Long,
        serverUrl: String,
        audioStreamIndex: Int? = null,
    ): PlaybackSource? = when (mode) {
        is PlaybackMode.DirectPlay -> {
            hlsOffsetMs = 0
            // Arm the transcode fallback: if ExoPlayer can't
            // actually decode this source (e.g. an HEVC profile
            // the device rejects, or a container quirk), the
            // fragment's onPlayerError re-issues it as a full
            // server transcode at the source resolution.
            directPlayContext = DirectPlayContext(
                itemId, file.id, file.resolution_h ?: 1080, serverUrl, file.video_codec,
            )
            // Direct play: ExoPlayer's track selector
            // can swap audio + subtitle tracks by
            // language, so no transcode-session re-
            // issue path is needed. Clear the cached
            // request so a stale one from a previous
            // play doesn't get reused.
            lastTranscodeRequest = null
            // ExoPlayer's DefaultHttpDataSource bypasses
            // our OkHttp interceptor chain, so it can't
            // carry Authorization: Bearer on /media/stream
            // requests. The asset-route middleware accepts
            // the bearer as a ?token= query param via
            // RequiredAllowQueryToken. Without this,
            // direct-play files silently 401 — notably
            // ALL audio, since PlaybackHelper.decide()
            // returns DirectPlay for audio-only files
            // (transcode is never invoked, so the per-
            // session ?token= that videos rely on
            // doesn't exist for them).
            PlaybackSource.DirectPlay(
                buildDirectPlayUrl(serverUrl, file.stream_url, file.stream_token),
                startMs,
            )
        }
        is PlaybackMode.Remux ->
            startTranscode(itemId, 0, startMs, file.id, true, serverUrl, audioStreamIndex)
        is PlaybackMode.Transcode ->
            startTranscode(itemId, mode.height, startMs, file.id, false, serverUrl, audioStreamIndex)
    }

    /**
     * Build the side-load list for [file]'s embedded subtitle streams, then
     * its attached files, the embedded ones in the same order as
     * `file.subtitle_streams` so a picker index maps straight across. A track
     * is left out when there is no token to load it with (both endpoints are
     * on the asset-token route group and ExoPlayer can't send a Bearer
     * header).
     *
     * Embedded: `/media/subtitles/{fileId}/{index}` takes the file's own
     * stream token, else the asset token. Attached:
     * `/media/external-subtitles/{id}` takes the asset token only: a stream
     * token is bound to a file id, which that route doesn't carry, so the
     * server refuses one there and a downloaded subtitle never loaded.
     */
    private suspend fun buildSubtitleSources(serverUrl: String, file: ItemFile): List<SubtitleTrackSource> {
        if (file.subtitle_streams.isEmpty() && file.external_subtitles.isEmpty()) return emptyList()
        fun encoded(token: String?) = token?.takeIf { it.isNotEmpty() }?.let { java.net.URLEncoder.encode(it, "UTF-8") }
        val asset = encoded(serverPrefs.getAssetToken())
        val fileTok = encoded(file.stream_token) ?: asset
        // Image-based tracks (PGS/VOBSUB/DVB) can't be rendered as WebVTT —
        // the server 415s the extraction and SingleSampleMediaSource's
        // treat-errors-as-EOS swallowed the failure, so the picker offered
        // tracks that silently never displayed. Skip them here; on direct
        // play ExoPlayer renders them natively from the container.
        val embedded = if (fileTok == null) emptyList() else file.subtitle_streams
            .filterNot { isImageBased(it) }
            .map { s ->
                SubtitleTrackSource(
                    // ABSOLUTE stream index here — /media/subtitles/{fileId}/{index}
                    // uses the API convention, NOT the relative one ffmpeg's
                    // -map 0:s:N takes. See internal/transcode/ffmpeg.go:181.
                    url = "$serverUrl/media/subtitles/${file.id}/${s.index}?token=$fileTok",
                    language = s.language,
                    label = SubtitleLabel.of(
                        s.language, s.title, s.forced, s.sdh, downloaded = false, fallback = SubtitleLabel.track(s.index),
                    ),
                    forced = s.forced,
                    sdh = s.sdh,
                    trackId = "sub:emb:${s.index}",
                    embeddedIndex = s.index,
                )
            }
        val attached = if (asset == null) emptyList() else file.external_subtitles.filter { it.url.isNotEmpty() }
        val external = attached.map { e ->
            SubtitleTrackSource(
                url = "$serverUrl${e.url}?token=$asset",
                language = e.language,
                // "· downloaded" marks the tracks OpenSubtitles search adds.
                // The Fire TV build has no such search
                // (BuildConfig.ONLINE_SUBTITLE_SEARCH; see the flavor comment
                // in app/build.gradle.kts), so it doesn't call any track that.
                label = SubtitleLabel.of(
                    e.language, e.title, e.forced, e.sdh,
                    downloaded = BuildConfig.ONLINE_SUBTITLE_SEARCH, fallback = UiText.Res(R.string.subtitle_external),
                ),
                forced = e.forced,
                sdh = e.sdh,
                trackId = "sub:ext:${e.id}",
                embeddedIndex = null,
            )
        }
        return embedded + external
    }


    /**
     * One server session start at a time. A seek re-issue, an audio switch, a
     * subtitle burn-in change and a fallback each start a session that
     * replaces the live one; overlapping (a seek and an audio switch a moment
     * apart) both captured the same session to retire and both wrote theirs
     * as the live one, so one new session was never stopped (left to the
     * server's idle reap), and a seek built from the request read before the
     * switch landed put the old audio track back. Held across the start and
     * the bookkeeping after it; [reissueSession] also reads the request
     * inside it.
     */
    private val sessionStarts = kotlinx.coroutines.sync.Mutex()

    private suspend fun startTranscode(
        itemId: String,
        height: Int,
        posMs: Long,
        fileId: String,
        videoCopy: Boolean,
        serverUrl: String,
        audioStreamIndex: Int? = null,
        burnSubtitleIndex: Int? = null,
    ): PlaybackSource.Hls? = sessionStarts.withLock {
        startTranscodeLocked(itemId, height, posMs, fileId, videoCopy, serverUrl, audioStreamIndex, burnSubtitleIndex)
    }

    /**
     * Re-issue the live session at content position [posMs] with [change]
     * applied to the request it was started with — that request read under
     * [sessionStarts], so it includes every re-issue before this one (an
     * audio track picked a moment ago survives a seek) — and play it, still
     * under that lock: a change waiting on it then sees this one's source.
     * Nothing when there is no session to re-issue, or playback was stopped
     * meanwhile (the new session is already retired).
     */
    private suspend fun reissueSession(
        posMs: Long,
        keepsPause: Boolean = false,
        change: (TranscodeRequest) -> TranscodeRequest = { it },
    ) = sessionStarts.withLock {
        val req = change(lastTranscodeRequest ?: return@withLock)
        val source = startTranscodeLocked(
            itemId = req.itemId,
            height = req.height,
            posMs = posMs,
            fileId = req.fileId,
            videoCopy = req.videoCopy,
            serverUrl = req.serverUrl,
            audioStreamIndex = req.audioStreamIndex,
            burnSubtitleIndex = req.burnSubtitleIndex,
        ) ?: return@withLock
        _uiState.value = _uiState.value.playing(source.copy(keepsPause = keepsPause))
            .copy(burnedSubtitleIndex = req.burnSubtitleIndex)
    }

    private suspend fun startTranscodeLocked(
        itemId: String,
        height: Int,
        posMs: Long,
        fileId: String,
        videoCopy: Boolean,
        serverUrl: String,
        audioStreamIndex: Int? = null,
        burnSubtitleIndex: Int? = null,
    ): PlaybackSource.Hls? {
        // Capture the outgoing session but DON'T tear it down yet. Stopping
        // first meant a failed start (server 5xx, network blip, rate limit)
        // left the caller with nothing playing at all — the catch blocks in
        // switchAudioStream / reloadSubtitles claim they "leave the existing
        // session running", which was untrue once the DELETE had already
        // fired. Retire the old session only after the new one is in hand.
        val priorSessionId = transcodeSessionId
        val priorToken = transcodeToken

        // Burning a subtitle in always re-encodes the video. A remux (height
        // 0, "auto") then asks for the height a transcode of this file would
        // get, as the direct-play fallback does.
        val burning = burnSubtitleIndex != null
        val speed = speedWanted
        val session = transcodeRepo.start(
            itemId = itemId,
            height = if (burning && videoCopy) {
                PlaybackHelper.transcodeHeight(_uiState.value.file?.resolution_h, PlaybackHelper.displayHeightCap())
            } else {
                height
            },
            positionMs = posMs,
            fileId = fileId,
            videoCopy = videoCopy && !burning,
            audioStreamIndex = audioStreamIndex,
            supportsHevc = PlaybackHelper.supportsHevc(),
            supportsAv1 = PlaybackHelper.supportsAv1(),
            burnSubtitleStreamIndex = burnSubtitleIndex,
            nightMode = nightWanted,
            playbackRate = speed.coerceAtLeast(VideoSpeed.NORMAL),
        )

        // The server ended this playback while the start was in flight. It
        // refuses only NON-transcode restarts inside the stop window
        // (sessions.go), so a transcode re-issue comes back live: retire it at
        // once (the same DELETE teardown sends) and hand the caller nothing,
        // or it plays behind the "Playback stopped" dialog.
        if (refused) {
            appScope.launch { transcodeRepo.stop(session.session_id, session.token) }
            return null
        }

        transcodeSessionId = session.session_id
        transcodeToken = session.token
        // Prefer the server-reported open position (start_offset_sec —
        // keyframe-aligned, may be earlier than what we asked for) over
        // the requested posMs. Without this, the scrubber-time mapping
        // is off by a couple of seconds whenever the input -ss snaps
        // back to a keyframe — visible to the user as "I scrubbed to
        // 0:00 but the video is at 1:58". A reported 0 is kept (see
        // StreamSession.opened); falls back to posMs only when the
        // server didn't return the field (older builds).
        //
        // It also strips the playlist's `?token=` into the vault so the
        // MediaItem (which a parked audio player exposes through the
        // MediaSession) stays clean. Child segment/variant URIs keep their
        // server-embedded token, so only this top-level URL needs
        // re-attaching. See StreamTokenVault.
        val stream = StreamSession.opened(session, serverUrl, posMs)
        // Where in the stream the player starts: posMs, which the stream
        // may open before (a remux on its keyframe) or long before (one
        // covering the whole file, at 0:00), or past the silent-video gap at
        // seg 0's head when that is further in. The gap is non-zero only
        // after a mid-stream start with AC3 → AAC re-encode, so the first
        // frame the user sees lands together with the first audible audio
        // frame instead of silent video while the AAC encoder warms up.
        val seg0SkipMs = (session.seg0_audio_gap_sec * 1000.0).toLong()
        val startInStreamMs = PlaybackHelper.hlsStartMs(posMs, stream.offsetMs, seg0SkipMs)

        hlsOffsetMs = stream.offsetMs
        lastTranscodeRequest = TranscodeRequest(itemId, fileId, height, videoCopy, serverUrl, audioStreamIndex, burnSubtitleIndex)

        // Faster than this server converts (an older one never says how
        // fast): back to normal, which is what the viewer is told. Unless
        // they have picked another speed since.
        val maxRate = session.playback_rate?.toFloat() ?: VideoSpeed.NORMAL
        if (!VideoSpeed.keepsUp(speed, maxRate) && AudiobookSpeed.same(speedWanted, speed)) {
            speedWanted = VideoSpeed.NORMAL
            _streamNotice.value = StreamNotice.SPEED_UNAVAILABLE
        }

        // New session is live — now retire the one it replaces.
        if (priorSessionId != null && priorToken != null && priorSessionId != session.session_id) {
            viewModelScope.launch { transcodeRepo.stop(priorSessionId, priorToken) }
        }

        return PlaybackSource.Hls(
            playlistUrl = stream.playlistUrl,
            offsetMs = stream.offsetMs,
            initialSeekMs = startInStreamMs,
            nightMode = session.night_mode,
            playbackRate = maxRate,
        )
    }

    /**
     * The viewer picked [speed], watching at [contentPositionMs]. The player
     * does the speeding up; a stream the server converts for less is started
     * again at this position to keep ahead of it, and the new speed comes with
     * the new stream ([PlaybackUiState.videoSpeed]).
     */
    fun setVideoSpeed(speed: Float, contentPositionMs: Long) {
        val state = _uiState.value
        if (refused || !VideoSpeed.appliesTo(state.item?.type, state.file)) return
        val before = speedWanted
        speedWanted = speed
        val source = state.source
        if (source !is PlaybackSource.Hls || VideoSpeed.keepsUp(speed, source.playbackRate)) {
            _uiState.value = state.copy(videoSpeed = speed)
            return
        }
        viewModelScope.launch {
            try {
                reissueSession(contentPositionMs.coerceAtLeast(0L), keepsPause = true)
            } catch (e: Exception) {
                // The stream playing carries on, at the speed it was at.
                if (AudiobookSpeed.same(speedWanted, speed)) speedWanted = before
                if (!endedByAdmin(e)) _streamNotice.value = StreamNotice.SPEED_UNAVAILABLE
            }
        }
    }

    /**
     * The viewer switched night mode [on] or off: remembered on this device,
     * and the stream starts again where it is with the sound filtered, or as
     * it was. The picture, audio track, subtitles and pause stay.
     *
     * [audioOrdinal]: the audio track playing (its place among the file's
     * audio streams). [burnSubtitleIndex]: a picture subtitle on screen that a
     * session can only burn in (SubtitleCarry.burnFor). Both for a file
     * played directly; a session has its own. [contentPositionMs] is read when
     * the stream is about to be replaced, the server having been asked first;
     * null once the player is gone, and nothing is started then.
     *
     * When the server can't filter this video the stream is left alone, the
     * control stays off ([PlaybackSource.Hls.nightMode]) and the viewer is
     * told; the choice is still remembered, for the next video.
     */
    fun setNightMode(on: Boolean, audioOrdinal: Int?, burnSubtitleIndex: Int?, contentPositionMs: () -> Long?) {
        val state = _uiState.value
        val item = state.item ?: return
        val file = state.file ?: return
        if (refused || !NightMode.offered(item.type, file)) return
        nightWanted = on
        val before = nightSwitch
        nightSwitch = viewModelScope.launch {
            try { serverPrefs.setNightMode(on) } catch (_: Exception) { /* this video only, then */ }
            // One switch at a time, and only the last one asked for.
            before?.join()
            if (refused || nightWanted != on || playsFiltered == on) return@launch
            try {
                val decision = transcodeRepo.decide(item.id, file.id, nightMode = on)
                val posMs = contentPositionMs()
                if (refused || nightWanted != on || posMs == null) return@launch
                if (!on) {
                    stopFiltering(item, file, decision, posMs)
                } else if (decision == null || decision.night_mode) {
                    // No answer at all: the start will tell.
                    startFiltering(item, file, decision, audioOrdinal, burnSubtitleIndex, posMs)
                }
                // The server's word that it can't, or an older one's silence.
                if (on && nightWanted && !playsFiltered && !refused) {
                    _streamNotice.value = StreamNotice.NIGHT_MODE_UNAVAILABLE
                }
            } catch (e: Exception) {
                android.util.Log.w("PlaybackViewModel", "night mode change failed", e)
                if (!endedByAdmin(e) && on && nightWanted) _streamNotice.value = StreamNotice.NIGHT_MODE_UNAVAILABLE
            }
        }
    }

    /** The sound playing is filtered for night mode. */
    private val playsFiltered: Boolean
        get() = (_uiState.value.source as? PlaybackSource.Hls)?.nightMode == true

    /** Go on from [posMs] with the sound filtered: the live session again, or
     *  one in place of the file played directly. */
    private suspend fun startFiltering(
        item: ItemDetail,
        file: ItemFile,
        decision: PlaybackDecision?,
        audioOrdinal: Int?,
        burnSubtitleIndex: Int?,
        posMs: Long,
    ) {
        if (_uiState.value.source is PlaybackSource.Hls) {
            reissueSession(posMs, keepsPause = true)
            return
        }
        val mode = sessionMode(decision?.decision, file)
        sessionStarts.withLock {
            val source = startTranscodeLocked(
                itemId = item.id,
                height = (mode as? PlaybackMode.Transcode)?.height ?: 0,
                posMs = posMs,
                fileId = file.id,
                videoCopy = mode is PlaybackMode.Remux,
                serverUrl = baseUrl,
                audioStreamIndex = audioOrdinal?.takeIf { it in file.audio_streams.indices },
                burnSubtitleIndex = burnSubtitleIndex,
            ) ?: return@withLock // stopped meanwhile; the new session is already retired
            directPlayContext = null
            optimizedFallback = null
            _uiState.value = _uiState.value.playing(source.copy(keepsPause = true))
                .copy(burnedSubtitleIndex = burnSubtitleIndex)
        }
    }

    /** Go on from [posMs] with the sound as it is, the way [decision] plays
     *  the file: from the file itself when it can be. */
    private suspend fun stopFiltering(item: ItemDetail, file: ItemFile, decision: PlaybackDecision?, posMs: Long) {
        val session = lastTranscodeRequest ?: return
        // An optimized version has the first audio track only, and nothing to
        // burn a subtitle into.
        val optimized = decision?.optimized
            ?.takeIf { (session.audioStreamIndex ?: 0) == 0 && session.burnSubtitleIndex == null }
        val verdict = if (decision?.optimized != null) decision.source_decision else decision?.decision
        val mode = sourceMode(verdict, file)
        when {
            optimized != null -> playDirect {
                optimizedFallback = OptimizedFallback(item.id, file, decision.source_decision, baseUrl)
                PlaybackSource.DirectPlay(
                    buildDirectPlayUrl(baseUrl, optimized.stream_url, optimized.stream_token),
                    posMs, optimized = true, keepsPause = true,
                )
            }
            mode is PlaybackMode.DirectPlay && !directPlayFailed -> playDirect {
                (sourceFor(mode, item.id, file, posMs, baseUrl) as PlaybackSource.DirectPlay).copy(keepsPause = true)
            }
            else -> reissueSession(posMs, keepsPause = true) {
                when (mode) {
                    is PlaybackMode.Remux -> it.copy(height = 0, videoCopy = true)
                    is PlaybackMode.Transcode -> it.copy(height = mode.height, videoCopy = false)
                    is PlaybackMode.DirectPlay -> it
                }
            }
        }
    }

    /** Leave the live session for the file [open] gives, played directly. */
    private suspend fun playDirect(open: suspend () -> PlaybackSource.DirectPlay) = sessionStarts.withLock {
        val source = open()
        if (refused) return@withLock
        hlsOffsetMs = 0
        lastTranscodeRequest = null
        _uiState.value = _uiState.value.playing(source).copy(burnedSubtitleIndex = null)
        stopActiveTranscode()
    }

    /** [e] is an admin stop: playback ends with its message. True then. */
    private fun endedByAdmin(e: Exception): Boolean {
        val sentinel = adminStopSentinel(e) ?: return false
        _uiState.value = _uiState.value.copy(error = sentinel)
        return true
    }

    /**
     * Re-issue the active transcode session with a new
     * audio_stream_index, preserving the current playback
     * position. Used by the audio-track picker on HLS playback —
     * direct-play swaps tracks via the ExoPlayer track selector
     * and never needs to come through here.
     *
     * Stops the existing session, starts a fresh one at the same
     * server-side parameters but with the new audio index, then
     * re-emits the source flow so the fragment swaps the player's
     * MediaItem. position_ms is included in the start request so
     * the new session is keyframe-snapped to where the user was.
     */
    fun switchAudioStream(audioStreamOrdinal: Int, currentPositionMs: Long) {
        if (refused) return
        if (lastTranscodeRequest == null) return
        // Range-check the ordinal against the track list. The server consumes
        // this as `-map 0:a:N` (the Nth AUDIO stream), but the API's
        // AudioStream.index is the ABSOLUTE ffprobe stream index — a caller
        // that confuses the two selects the wrong track, or names a stream
        // that doesn't exist and kills the session with no diagnostic. Since
        // video occupies #0:0, an absolute index is always >= 1 and usually
        // lands out of range here, so this converts the silent-wrong-track
        // failure into a visible no-op. See internal/transcode/ffmpeg.go:181.
        val trackCount = _uiState.value.audioStreams.size
        if (audioStreamOrdinal < 0 || (trackCount > 0 && audioStreamOrdinal >= trackCount)) {
            android.util.Log.w(
                "PlaybackViewModel",
                "ignoring audio switch: ordinal $audioStreamOrdinal out of range for " +
                    "$trackCount track(s) — callers must pass the position within " +
                    "audioStreams, not AudioStream.index",
            )
            return
        }
        // Content time now, before any re-issue ahead of this one moves the
        // offset under the player's position.
        val posMs = currentPositionMs + hlsOffsetMs
        viewModelScope.launch {
            try {
                // A burned-in subtitle stays burned in (carried by the request).
                reissueSession(posMs) { it.copy(audioStreamIndex = audioStreamOrdinal) }
            } catch (e: Exception) {
                // Best-effort — leave the existing session running. An admin
                // stop is the exception: surface it so the player ends.
                endedByAdmin(e)
            }
        }
    }

    /** Guard against overlapping seek re-issues — Leanback commits one
     *  seek per scrub, but a user can commit again while the first
     *  round-trip is in flight. */
    private var reissueInFlight = false

    /**
     * Re-issue the active transcode session at [contentPositionMs] —
     * the seek path for targets OUTSIDE the current session's transcoded
     * window (before the resume point, or beyond the growing live edge).
     * An in-window seek never comes through here, and direct play never
     * needs to (its window IS the full timeline). Carries forward the
     * height, video-copy mode and audio-track choice of the session it
     * replaces; startTranscode's supersede path retires the old session.
     */
    fun reissueAt(contentPositionMs: Long) {
        if (refused) return
        if (lastTranscodeRequest == null) return
        if (reissueInFlight) return
        reissueInFlight = true
        viewModelScope.launch {
            try {
                val dur = _uiState.value.item?.duration_ms ?: Long.MAX_VALUE
                // Height, video-copy, audio track and burned-in subtitle as
                // the live session has them when this one starts.
                reissueSession(contentPositionMs.coerceIn(0L, dur))
            } catch (e: Exception) {
                // Best-effort — leave the existing session running; the bar
                // snaps back to the real position on the next tick. An admin
                // stop is the exception: surface it so the player ends.
                endedByAdmin(e)
            } finally {
                reissueInFlight = false
            }
        }
    }

    /**
     * The image-based subtitle streams the picker offers: on a server session
     * only (direct play draws them from the container itself, and an
     * optimized version has no session to burn them into), and only from a
     * server that marks them (image_based, v2.6) — the one that also takes
     * burn_subtitle_stream_index. An older server ignores that field, so a
     * "burned in" pick there would play without subtitles.
     */
    fun imageSubtitles(): List<ImageSubtitleOption> {
        val state = _uiState.value
        if (state.source !is PlaybackSource.Hls) return emptyList()
        return imageSubtitleOptions(state.subtitles, state.subtitleSources)
    }

    /**
     * The viewer picked the image-based stream [streamIndex] (absolute) on a
     * server session, [currentPositionMs] into the stream. Returns the
     * side-load id of its OCR'd text version for the caller to select, the
     * session left as it is (a burned-in subtitle is taken off); null when
     * there is none, and the session restarts here with the stream burned
     * into the video instead (the owner's choice: text if ready, else burn).
     */
    fun pickImageSubtitle(streamIndex: Int, currentPositionMs: Long): String? {
        val option = imageSubtitles().firstOrNull { it.streamIndex == streamIndex } ?: return null
        option.textTrackId?.let {
            clearBurnedSubtitle(currentPositionMs)
            return it
        }
        val req = lastTranscodeRequest ?: return null
        if (req.burnSubtitleIndex != streamIndex) {
            restartBurned(streamIndex, currentPositionMs + hlsOffsetMs)
        }
        return null
    }

    /**
     * The viewer picked Off or a text subtitle: a burned-in one is taken off
     * by restarting the session without it at [currentPositionMs] (in the
     * stream). Nothing to do when none is burned in.
     */
    fun clearBurnedSubtitle(currentPositionMs: Long) {
        val req = lastTranscodeRequest ?: return
        if (req.burnSubtitleIndex == null) return
        restartBurned(null, currentPositionMs + hlsOffsetMs)
    }

    /** Restart the session with [burnSubtitleIndex] burned in (null: none)
     *  at content position [posMs] — the audio switch's re-issue, with a
     *  subtitle burned in or taken off. On a refusal the session already
     *  playing carries on, and the fragment says why ([burnInFailure]). */
    private fun restartBurned(burnSubtitleIndex: Int?, posMs: Long) {
        if (refused) return
        viewModelScope.launch {
            try {
                reissueSession(posMs.coerceAtLeast(0L)) { it.copy(burnSubtitleIndex = burnSubtitleIndex) }
            } catch (e: Exception) {
                if (endedByAdmin(e)) return@launch
                android.util.Log.w("PlaybackViewModel", "subtitle burn-in change failed", e)
                _burnInFailure.value = burnInFailureOf(e)
            }
        }
    }

    /**
     * Refresh the subtitle track list after an online subtitle download,
     * without touching the running player.
     *
     * The downloaded subtitle is a new server-side row, so we re-fetch the
     * item to pick it up in `subtitle_streams`, then rebuild the side-load
     * sources so the new track becomes selectable. Playback is never
     * restarted and no transcode session is re-issued — see the body for why
     * the previous re-issue was both disruptive and ineffective.
     *
     * [currentPositionMs] is retained for call-site compatibility; nothing
     * here needs it now that the session is left alone.
     */
    @Suppress("UNUSED_PARAMETER")
    fun reloadSubtitles(itemId: String, currentPositionMs: Long) {
        viewModelScope.launch {
            try {
                val item = itemRepo.getItem(itemId)
                val file = MediaVersions.playFile(item.files, playingFileId) ?: return@launch
                // Refresh the track list + side-load sources ONLY — never
                // re-issue the session. The old code restarted the whole
                // transcode on the premise that "a transcoded session bakes
                // the subtitle set into its playlist", which is false: the
                // server maps only video + one audio into an HLS session and
                // emits subtitles as separate .vtt files. So the restart cost
                // the user a playback interruption and a fresh ffmpeg spin-up
                // and still surfaced no new track. The newly-downloaded
                // subtitle now arrives as a side-load source instead, which
                // works on both direct-play and HLS.
                val serverUrl = lastTranscodeRequest?.serverUrl
                    ?: directPlayContext?.serverUrl
                    ?: serverPrefs.getServerUrl().orEmpty()
                _uiState.value = _uiState.value.copy(
                    item = item,
                    file = file,
                    subtitles = file.subtitle_streams,
                    subtitleSources = buildSubtitleSources(serverUrl, file),
                )
            } catch (_: Exception) {
                // Best-effort — the download already succeeded; a failed
                // metadata refresh just means the new track shows up on the
                // next natural reload.
            }
        }
    }

    /**
     * ExoPlayer hit a fatal error on a direct-play source — a codec
     * profile the device can't decode, a malformed container, etc. Re-issue
     * the same item as a full server transcode at the source resolution and
     * re-emit the source so the fragment rebinds the player. This is the
     * Android analogue of the web player's codec-escalation (videoWidth == 0
     * → switchToTranscode).
     *
     * Full re-encode (videoCopy = false), not remux: a direct-play decode
     * failure means the device can't handle the source video codec, so
     * stream-copying it into HLS would just reproduce an undecodable stream.
     *
     * One-shot — directPlayContext is cleared on entry, so if the transcode
     * also fails the fragment shows the real error instead of looping.
     */
    fun fallbackFromDirectPlay(currentPositionMs: Long, containerFailure: Boolean = false) {
        // An optimized version that won't play falls back to its source.
        if (optimizedFallback != null) return fallbackFromOptimized(currentPositionMs)
        val ctx = directPlayContext ?: return
        directPlayContext = null
        directPlayFailed = true
        // The file couldn't be read, but its video decodes: copy it into a
        // remux, which starts in seconds and keeps the picture, instead of a
        // full transcode (~30 s to the first frame on QA). The server still
        // re-encodes if its decision for this device says the video must.
        // Remembered, so the next play of this file remuxes straight away.
        val remux = containerFailure && PlaybackHelper.canRemuxVideo(ctx.videoCodec)
        viewModelScope.launch {
            try {
                if (remux) {
                    try { serverPrefs.addRemuxOnlyFile(ctx.fileId) } catch (_: Exception) { }
                    remuxOnlyFiles = remuxOnlyFiles + ctx.fileId
                }
                // Cap by the PANEL: re-requesting the source height on a
                // 1080p stick dead-ended 4K titles instead of getting 1080p.
                val height = if (remux) 0 else PlaybackHelper.transcodeHeight(ctx.sourceHeight, PlaybackHelper.displayHeightCap())
                val source = startTranscode(
                    itemId = ctx.itemId,
                    height = height,
                    posMs = currentPositionMs.coerceAtLeast(0L),
                    fileId = ctx.fileId,
                    videoCopy = remux,
                    serverUrl = ctx.serverUrl,
                    audioStreamIndex = preferredAudioOrdinal,
                ) ?: return@launch // stopped meanwhile; the new session is already retired
                _uiState.value = _uiState.value.playing(source).copy(error = null)
            } catch (e: Exception) {
                // Route through the same sentinel mapping as prepare(): when
                // the server cuts a direct-play stream for a watch limit, this
                // fallback's re-issue is refused by the transcode-start gate
                // with the SAME 403 — the user must see the watch-limit
                // message, not a raw "HTTP 403".
                _uiState.value = _uiState.value.copy(
                    error = playbackErrorMessage(e) ?: PLAYBACK_FAILED_SENTINEL,
                )
            }
        }
    }

    /**
     * Leave the optimized version for its source, at [currentPositionMs]:
     * the version failed to play, or the viewer picked an audio track it
     * doesn't carry ([audioStreamOrdinal], the position within the source's
     * audio_streams; a server session starts with it). The source plays the
     * way the server judged it (source_decision; the local decision when the
     * server sent none) — a direct play then arms the usual transcode
     * fallback. One-shot: a source that fails too shows its error.
     */
    fun fallbackFromOptimized(currentPositionMs: Long, audioStreamOrdinal: Int? = null) {
        val fb = optimizedFallback ?: return
        optimizedFallback = null
        if (refused) return
        // A source the server won't stream at all (Dolby Vision, a damaged
        // file): nothing to fall back to — say why, as prepare does, rather
        // than letting the local decision play it.
        sourceRefusal(fb.sourceVerdict)?.let { refusal ->
            _uiState.value = _uiState.value.copy(error = refusal)
            return
        }
        viewModelScope.launch {
            try {
                val mode = sourceMode(fb.sourceVerdict, fb.file)
                android.util.Log.w(
                    "PlaybackViewModel",
                    "leaving the optimized version for the source: ${fb.sourceVerdict} -> $mode",
                )
                val source = sourceFor(
                    mode, fb.itemId, fb.file, currentPositionMs.coerceAtLeast(0L), fb.serverUrl,
                    audioStreamIndex = audioStreamOrdinal ?: preferredAudioOrdinal,
                ) ?: return@launch // stopped meanwhile; the new session is already retired
                _uiState.value = _uiState.value.playing(source).copy(error = null)
            } catch (e: Exception) {
                _uiState.value = _uiState.value.copy(
                    error = playbackErrorMessage(e) ?: PLAYBACK_FAILED_SENTINEL,
                )
            }
        }
    }

    /**
     * The server ended this playback (admin stop, refused heartbeat): tear the
     * live session down and refuse every later source. A seek re-issue / audio
     * switch already in flight comes back with a new, live transcode session —
     * startTranscode retires it and drops the result instead of emitting it.
     */
    fun stopForRefusal(scope: kotlinx.coroutines.CoroutineScope = appScope) {
        refused = true
        stopActiveTranscode(scope)
    }

    /**
     * Tell the server to tear down the active transcode session.
     *
     * ALWAYS launched on [appScope], never on viewModelScope, because this is
     * fire-and-forget teardown that has to outlive whatever is being torn down.
     *
     * viewModelScope used to be the default for the "in-session" callers
     * (onStop, audio switch, fallback). That looks safe — onDestroyView runs
     * while the ViewModel is still alive — but it loses the DELETE on the exact
     * path that matters most. The fragment's teardown call NULLS the session
     * ids and launches on viewModelScope; onCleared then cancels that scope,
     * usually before the request has left the device, AND its own safety net
     * finds the ids already nulled so it does nothing. The result is a
     * server-side ffmpeg process left running until it idle-times out —
     * precisely the leak the onCleared net was added to prevent.
     *
     * [scope] is retained so tests can inject a scope they control.
     */
    /**
     * Hand the live server session over with the player (to the background
     * service, through AudioHandoff). This view model stops owning it, so its
     * teardown no longer ends the stream the parked player is still reading.
     * Null on direct play. The caller gives it back with [adoptSession] if
     * the handoff falls through, and a fragment that reclaims the player
     * adopts it again from the handoff metadata.
     */
    fun handOffSession(): StreamSession? {
        val sid = transcodeSessionId ?: return null
        val tok = transcodeToken ?: return null
        val hls = _uiState.value.source as? PlaybackSource.Hls ?: return null
        transcodeSessionId = null
        transcodeToken = null
        return StreamSession(id = sid, token = tok, offsetMs = hlsOffsetMs, playlistUrl = hls.playlistUrl)
    }

    /** Own [session], the one the player this view model drives is reading
     *  (taken back from the background service). A different session still
     *  owned here is ended first. */
    fun adoptSession(session: StreamSession) {
        if (transcodeSessionId != null && transcodeSessionId != session.id) stopActiveTranscode()
        transcodeSessionId = session.id
        transcodeToken = session.token
        hlsOffsetMs = session.offsetMs
    }

    fun stopActiveTranscode(scope: kotlinx.coroutines.CoroutineScope = appScope) {
        val sid = transcodeSessionId ?: return
        val tok = transcodeToken ?: return
        transcodeSessionId = null
        transcodeToken = null

        scope.launch {
            transcodeRepo.stop(sid, tok)
        }
    }

    /**
     * Build a direct-play stream URL whose credential is carried as
     * `?token=` (attached by StreamTokenVault's resolver, not baked into
     * the returned url). The server's asset-route middleware
     * (RequiredAllowQueryToken) accepts that as the auth carrier
     * since ExoPlayer's HTTP stack can't attach an Authorization
     * header.
     *
     * Prefer the per-file [streamToken] (24 h, baked into the file
     * response); fall back to the 24 h purpose=asset token — NOT the
     * access token, which the server rejects in a `?token=` URL.
     * ExoPlayer can't refresh on a 401 mid-stream, so either
     * long-lived token keeps a 90-minute movie from dying with
     * ERROR_CODE_IO_BAD_HTTP_STATUS at the 1 h mark.
     */
    private suspend fun buildDirectPlayUrl(serverUrl: String, streamPath: String, streamToken: String?): String {
        val token = if (!streamToken.isNullOrEmpty()) streamToken else serverPrefs.getAssetToken()
        // Return the CLEAN url and park the credential in StreamTokenVault;
        // the player's resolving data source re-attaches `?token=` per
        // request. A tokenised url here would reach the MediaSession (music
        // is handed to OnScreenMediaSessionService) and be republished as
        // METADATA_KEY_MEDIA_URI to other apps. See StreamTokenVault.
        return StreamTokenVault.register("$serverUrl$streamPath", token)
    }

    override fun onCleared() {
        super.onCleared()
        // Safety net for the case where nothing tore the session down earlier.
        // stopActiveTranscode is appScope-backed by default now, so this
        // survives super.onCleared() cancelling viewModelScope.
        stopActiveTranscode()
    }

    companion object {
        /** Application-scoped survivor for fire-and-forget teardown that
         *  must outlive the ViewModel (the onCleared transcode DELETE).
         *  SupervisorJob so one failed teardown doesn't poison the next. */
        private val appScope =
            kotlinx.coroutines.CoroutineScope(
                kotlinx.coroutines.SupervisorJob() + kotlinx.coroutines.Dispatchers.IO,
            )

        /** The error sentinel for a file the server judged "damaged": the
         *  fragment shows its damaged-file dialog for it. */
        const val DAMAGED_SENTINEL = "file_damaged"

        /** The error sentinel for an item with no file to play ("No playable
         *  file" on the fragment's error dialog). */
        const val NO_PLAYABLE_FILE_SENTINEL = "no_playable_file"

        /** The error sentinel for a server that gives no answer ("Could not
         *  connect to server"). */
        const val NO_CONNECTION_SENTINEL = "no_connection"

        /** The error sentinel for a fallback that failed with no message of
         *  its own ("Playback failed"). */
        const val PLAYBACK_FAILED_SENTINEL = "playback_failed"

        /** The error sentinel for a source [verdict] that plays nowhere —
         *  "damaged" or "unsupported" (Dolby Vision) — else null. The
         *  optimized version's fallback reads source_decision with it (the
         *  phone's OptimizedPlayback.sourceUnplayable). */
        internal fun sourceRefusal(verdict: String?): String? = when (verdict) {
            PlaybackHelper.VERDICT_DAMAGED -> DAMAGED_SENTINEL
            PlaybackHelper.VERDICT_UNSUPPORTED -> "dolby_vision"
            else -> null
        }

        /** The [BurnInFailure] for a failed burn-in restart [e]. */
        internal fun burnInFailureOf(e: Exception): BurnInFailure {
            if (e is HttpException && e.code() == 503 && e.apiError()?.code == "BURN_IN_UNAVAILABLE") {
                return BurnInFailure.SERVER
            }
            if (e !is HttpException || e.code() != 400) return BurnInFailure.FAILED
            return when (e.apiError()?.code) {
                "BURN_IN_UNSUPPORTED" -> BurnInFailure.UNSUPPORTED
                "INVALID_SUBTITLE_STREAM", "SUBTITLE_NOT_IMAGE" -> BurnInFailure.UNAVAILABLE
                else -> BurnInFailure.FAILED
            }
        }

        /**
         * The picker's image-based rows for a server session: every stream
         * the server marks image_based, in the file's order, labelled as the
         * text ones are, with the side-load id of its OCR'd text version when
         * that is among [sources].
         */
        internal fun imageSubtitleOptions(
            streams: List<SubtitleStream>,
            sources: List<SubtitleTrackSource>,
        ): List<ImageSubtitleOption> {
            val loadable = sources.mapTo(HashSet()) { it.trackId }
            return streams.filter { it.image_based == true }.map { s ->
                ImageSubtitleOption(
                    streamIndex = s.index,
                    label = SubtitleLabel.of(
                        s.language, s.title, s.forced, s.sdh, downloaded = false, fallback = SubtitleLabel.track(s.index),
                    ),
                    textTrackId = s.text_version_id?.let { "sub:ext:$it" }?.takeIf { it in loadable },
                )
            }
        }

        /** Whether [stream] is picture-based: the server's word (v2.6), else
         *  judged by its codec. */
        fun isImageBased(stream: SubtitleStream): Boolean =
            stream.image_based ?: isImageBasedSubtitle(stream.codec)

        /** Mirrors the server's ocr.IsImageBased — the codecs whose VTT
         *  extraction is refused with 415 IMAGE_SUBTITLE. */
        fun isImageBasedSubtitle(codec: String): Boolean =
            when (codec.trim().lowercase()) {
                "hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle", "xsub", "pgssub" -> true
                else -> false
            }
    }
}
