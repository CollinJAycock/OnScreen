package tv.onscreen.android.ui.playback

import android.app.AlertDialog
import tv.onscreen.android.ui.common.focusableOnTv
import android.net.Uri
import android.os.Bundle
import android.view.Gravity
import android.view.KeyEvent
import android.view.LayoutInflater
import android.view.View
import android.view.ViewGroup
import android.widget.Button
import android.widget.FrameLayout
import android.widget.ImageView
import android.widget.TextView
import coil.dispose
import coil.load
import androidx.activity.OnBackPressedCallback
import androidx.core.view.isVisible
import androidx.leanback.app.VideoSupportFragment
import androidx.leanback.app.VideoSupportFragmentGlueHost
import androidx.leanback.media.PlaybackTransportControlGlue
import androidx.leanback.widget.Action
import androidx.leanback.widget.ArrayObjectAdapter
import androidx.leanback.widget.PlaybackControlsRow
import androidx.lifecycle.ViewModelProvider
import androidx.lifecycle.lifecycleScope
import androidx.media3.common.C
import androidx.media3.common.MediaItem
import androidx.media3.common.Player
import androidx.media3.common.util.UnstableApi
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.exoplayer.hls.HlsMediaSource
import androidx.media3.exoplayer.source.LoadEventInfo
import androidx.media3.exoplayer.source.MediaLoadData
import androidx.media3.exoplayer.source.MediaSource
import androidx.media3.exoplayer.source.MediaSourceEventListener
import androidx.media3.datasource.DefaultHttpDataSource
import androidx.media3.ui.leanback.LeanbackPlayerAdapter
import dagger.hilt.android.AndroidEntryPoint
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.collectLatest
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import tv.onscreen.android.BuildConfig
import tv.onscreen.android.R
import tv.onscreen.android.data.api.PlaybackStop
import tv.onscreen.android.data.api.StreamLimit
import tv.onscreen.android.data.model.AudioStream
import tv.onscreen.android.data.model.Chapter
import tv.onscreen.android.data.model.ChildItem
import tv.onscreen.android.data.model.SubtitleStream
import tv.onscreen.android.data.prefs.ServerPrefs
import tv.onscreen.android.data.repository.ItemRepository
import tv.onscreen.android.data.repository.NotificationsRepository
import android.widget.Toast
import tv.onscreen.android.data.repository.OnlineSubtitleRepository
import tv.onscreen.android.data.repository.TrickplayRepository
import tv.onscreen.android.playback.AudioItemTypes
import tv.onscreen.android.playback.AudiobookSpeed
import tv.onscreen.android.playback.BookSpeed
import tv.onscreen.android.playback.MediaVersions
import tv.onscreen.android.playback.NightMode
import tv.onscreen.android.playback.SpeedAudioSink
import tv.onscreen.android.playback.VideoSpeed
import tv.onscreen.android.playback.withBufferProfile
import tv.onscreen.android.playback.withoutStuckDetection
import tv.onscreen.android.ui.KeyEventHandler
import tv.onscreen.android.ui.detail.DetailFragment
import javax.inject.Inject
import kotlin.math.abs

@AndroidEntryPoint
@androidx.annotation.OptIn(androidx.media3.common.util.UnstableApi::class)
class PlaybackFragment : VideoSupportFragment(), KeyEventHandler {

    @Inject lateinit var prefs: ServerPrefs
    @Inject lateinit var itemRepo: ItemRepository
    @Inject lateinit var notificationsRepo: NotificationsRepository
    @Inject lateinit var trickplayRepo: TrickplayRepository
    @Inject lateinit var onlineSubtitleRepo: OnlineSubtitleRepository
    @Inject lateinit var watchNext: tv.onscreen.android.playback.WatchNextManager
    @Inject lateinit var clientName: tv.onscreen.android.data.device.ClientName

    private lateinit var viewModel: PlaybackViewModel
    private var player: ExoPlayer? = null
    /** Reference to the anonymous `Player.Listener` we attach in
     *  initPlayer, so we can explicitly remove it before handing the
     *  player off to the MediaSessionService. The listener captures
     *  `this` (the fragment); if we leave it attached on the parked
     *  player, the service's player events fire fragment callbacks
     *  (`parentFragmentManager.popBackStack()`, `showErrorDialog`, …)
     *  against a destroyed fragment — IllegalStateException + leaked
     *  view hierarchy for as long as the player lives in the service. */
    private var playerListener: Player.Listener? = null
    private var progressTracker: ProgressTracker? = null
    /** The report lane of every progress tracker this screen installs, so
     *  a new one's reports keep their order with those of the one it
     *  replaced (see ProgressTracker.Reports). Outlives the view, as the
     *  reports do. */
    private val progressReports = ProgressTracker.Reports()
    private var glue: PlaybackTransportControlGlue<LeanbackPlayerAdapter>? = null

    private var audioStreams: List<AudioStream> = emptyList()
    private var subtitleStreams: List<SubtitleStream> = emptyList()
    // Index of the currently-active audio stream within audioStreams
    // (-1 = default, server picks). Tracked here because in HLS
    // playback the active track isn't observable from ExoPlayer
    // (the server emitted only one), so we need our own state to
    // mark the radio button in the picker.
    private var activeAudioIndex: Int = -1
    // Source mode of the current playback session — drives whether
    // the audio picker can use ExoPlayer's track selector
    // (direct play) or has to re-issue the transcode session
    // (HLS / remux). null until the first source emission.
    private var currentSource: PlaybackSource? = null

    /** Last-seen side-load list, for detecting a subtitle download that
     *  changed the sources without changing the playback source. */
    private var lastSubtitleSources: List<SubtitleTrackSource>? = null
    private var nextEpisode: ChildItem? = null
    private var serverUrl: String = ""

    private var upNextOverlay: View? = null
    private var upNextJob: Job? = null
    private var upNextShown = false
    // The user pressed Cancel (or BACK) on the Up Next card. Sticky for the rest
    // of the item: dismissing only cancelled the pre-roll WATCHER, while the
    // end-of-stream branch called showUpNextOverlay(immediate = true) directly
    // and started a fresh countdown — so an explicit "no, stop after this one"
    // was silently overruled and the next episode played anyway. On a shared TV
    // that means the show keeps rolling after everyone thought it had stopped.
    private var upNextDeclined = false
    // Centered spinner shown during STATE_BUFFERING (the 10-30s transcode warm-up
    // would otherwise be an unexplained black screen on cold start).
    private var bufferingView: android.widget.ProgressBar? = null
    // Renders subtitle cues. Leanback's VideoSupportFragment draws into a bare
    // SurfaceView and LeanbackPlayerAdapter only bridges transport state, so —
    // unlike media3's PlayerView, which Live TV uses and which contains one of
    // these for free — NOTHING here consumed the player's text output. Tracks
    // side-loaded correctly, the picker listed them, selection set the
    // preferred language, and every cue was decoded and thrown away. Subtitles
    // could be chosen but never appeared.
    private var subtitleView: androidx.media3.ui.SubtitleView? = null
    // The Up Next countdown. A field (not a local) so "Play Now" / dismiss /
    // teardown can cancel it — otherwise it keeps ticking and fires a SECOND
    // goToNextEpisode after the user already advanced. navigatedToNext guards
    // goToNextEpisode against a double fragment-replace from the same race.
    private var countdownJob: Job? = null
    private var navigatedToNext = false

    private var audioAction: Action? = null
    private var subtitleAction: Action? = null
    private var chaptersAction: Action? = null
    private var speedAction: Action? = null
    private var nightAction: Action? = null
    private var rewindAction: PlaybackControlsRow.RewindAction? = null
    private var fastForwardAction: PlaybackControlsRow.FastForwardAction? = null
    private var chapters: List<Chapter> = emptyList()
    private var currentItemType: String = ""
    /** The speed the player is at, as the picker shows it: a book's
     *  (applyListeningSpeed) or a video's (applyVideoSpeed). Music is held
     *  at 1×. */
    private var playbackSpeed: Float = AudiobookSpeed.NORMAL

    /** The audio output of the player this screen built: null for one taken
     *  back from the background service, which plays no video. */
    private var speedSink: SpeedAudioSink? = null

    /** [SpeedAudioSink.decodeAll] when the current source was loaded: what
     *  its tracks were selected with. */
    private var loadedDecoding: Boolean = false

    /** The audio track playing can be sped up ([SpeedAudioSink.canChangeSpeed]):
     *  the speed button is there. */
    private var trackTakesSpeed: Boolean = true

    /** The audio track the file goes on with once its tracks have loaded:
     *  the one that played in the server session before it, or before it was
     *  loaded again for the speed. */
    private var pendingAudioOrdinal: Int? = null

    /** The picture subtitle burned into the source before the next one
     *  (PlaybackUiState.burnedSubtitleIndex, as last seen). */
    private var burnedSubtitle: Int? = null

    /** Cross-device sync subscriber. Cancelled in onDestroyView. */
    private var syncJob: Job? = null

    /** Admin "stop this stream" (playback.stop SSE) subscriber. Cancelled in
     *  onDestroyView. */
    private var adminStopJob: Job? = null

    /** Trickplay-thumbnail load. Single job because installation is
     *  one-shot per session. */
    private var trickplayJob: Job? = null

    /** The trickplay provider was asked for, once per view: its cues are the
     *  item's, in content time, so a new source (an audio switch, a seek
     *  re-issue) keeps it (playSource leaves a trickplay provider in place). */
    private var trickplayRequested = false
    /** The glue's seek provider whenever no trickplay one is installed: a
     *  scrub with no provider seeks at every step (SeekPositionsProvider). */
    private val seekPositions = SeekPositionsProvider { glue?.playerAdapter?.duration ?: -1L }
    /** True for the first source emission after a parked-player
     *  re-take, so we don't restart playback when the user comes
     *  back to a track that's already playing in the service. */
    private var playerWasReused: Boolean = false
    /** The server session a player taken back from the background service
     *  is still reading, for prepare() to adopt (see initPlayer). */
    private var resumedSession: tv.onscreen.android.playback.StreamSession? = null
    /** The listed length of the item a player taken back from the background
     *  service plays (its handoff metadata), for the transport bar until the
     *  item itself arrives with the first state emission. */
    private var parkedItemDurationMs: Long? = null
    /** Set by the first state emission for a taken-back player: refresh the
     *  transport bar once the item is in place ([refreshGlueTimeline]). */
    private var retimeGlueAfterItem: Boolean = false

    /** True once we've parked the audio player in the MediaSessionService
     *  from onStop (app backgrounded / HOME). onStart reclaims it;
     *  onDestroyView leaves the service owning it. Distinguishes the
     *  "handed off, may come back" state from a fresh foreground player. */
    private var parkedToService: Boolean = false

    /** onStart found nothing to take back from the background service: it
     *  let the player go (the queue ended, or it sat paused past
     *  BackgroundPause's hold). This screen has nothing left to play. */
    private var parkedPlayerLost: Boolean = false

    /** The Settings switch for display frame-rate matching, read at start. */
    private var matchFrameRateEnabled: Boolean = true

    /** The display has been matched to this video's frame rate (or there was
     *  nothing to match): once per player screen, since a re-issued session
     *  or a fallback transcode is the same video. */
    private var frameRateMatched: Boolean = false

    /** Playback is held while the display switches modes (see matchFrameRate). */
    private var heldForFrameRate: Boolean = false

    /** Set when the player reaches STATE_ENDED so we don't publish a
     *  near-duration position back to the detail screen as a resume
     *  point (a finished item should offer Play, not Resume) and so the
     *  onStop handoff skips the just-ended player (the EOS chain path
     *  owns that transition). */
    private var playbackEnded: Boolean = false

    /** Set when the server refused a mid-session 'playing' heartbeat with a
     *  403 (see stopForRefusedPlayback), or the account signed out under this
     *  screen (stopForSignOut). Keeps the stopped player out of the
     *  background-audio handoff. */
    private var playbackRefused: Boolean = false

    /** Registered with AudioHandoff while the view is up: a sign-out stops
     *  this screen's player before anything else (AudioHandoff.haltForSignOut). */
    private val signOutStop: () -> Unit = { stopForSignOut() }

    /** An error dialog was shown since the current source started (see
     *  playFromKey); cleared by playSource. */
    private var errorShownForSource: Boolean = false

    /** Where a video stood (content time) when onStop tore its player down,
     *  for [resumeAfterScreensaver] to reopen it there if this screen comes
     *  back; null for audio, a finished or refused video, and once used. */
    private var videoStoppedAtMs: Long? = null

    /** The next source loads paused: the first, when [ARG_START_PAUSED] asks
     *  (a video reopened after the screensaver, as the user left it), a
     *  fallback transcode replacing a paused direct play, and a change of
     *  night mode or speed (PlaybackSource.keepsPause) while paused. Other
     *  loads (an audio switch, a subtitle download) play as ever. */
    private var startPaused: Boolean = false

    /** [startPaused] was set because the screen stopped with an audio player
     *  the background service refused (see onStop); undone by onStart. */
    private var startPausedForStop: Boolean = false

    /** Skip-intro / skip-credits overlay button. Inflated lazily on
     *  first marker hit, then shown/hidden as the player crosses
     *  marker windows. */
    private var skipMarkerOverlay: Button? = null
    private var skipMarkerJob: Job? = null
    /** start_ms of the marker the overlay is currently showing, or null
     *  when hidden. Gates showSkipMarker so the per-appearance setup
     *  (label, click listener, focus request) runs exactly once when a
     *  marker first appears — the watcher calls showSkipMarker on every
     *  ~500 ms tick while inside the window, and re-requesting focus each
     *  tick fought the user for D-pad focus. */
    private var shownSkipMarkerStartMs: Long? = null
    private var markers: List<tv.onscreen.android.data.model.Marker> = emptyList()

    /**
     * Dialogs currently on screen. These are activity-window dialogs, so they
     * survive the fragment unless dismissed — and their click handlers reach
     * back into `parentFragmentManager` / `viewLifecycleOwner`, which throw
     * once the fragment is detached. That became reachable when the SCREEN_OFF
     * home-reset started replacing this fragment out from under a live dialog:
     * the TV wakes, the user presses OK on a stale error dialog, and the app
     * crashes with IllegalStateException. Dismissed in onDestroyView, which
     * also prevents the handler from ever running.
     */
    private val openDialogs = mutableListOf<AlertDialog>()

    /** Most recent item detail emitted by the ViewModel. Used by the
     *  Watch Next publisher to upsert title / poster / type metadata
     *  into the system Continue Watching row. */
    private var currentItem: tv.onscreen.android.data.model.ItemDetail? = null
    /** The file of [currentItem] being played (PlaybackUiState.file): the
     *  picked version, or a stacked movie's first part. */
    private var currentFile: tv.onscreen.android.data.model.ItemFile? = null
    /** Periodic publisher that re-asserts the Watch Next row every
     *  ~30 s during playback. Cancelled on pause / end / view destroy. */
    private var watchNextJob: Job? = null
    /** Per-marker dismissal: once the user clicks Skip (or the credits
     *  overlay's auto-disappear fires past end_ms), don't re-show that
     *  same marker for the rest of this playback session. Keyed by
     *  start_ms because it's stable across the marker list. */
    private val dismissedMarkers = mutableSetOf<Long>()

    /**
     * BACK while the Skip (intro/credits) or Up Next card is showing dismisses
     * the card instead of leaving playback.
     *
     * This used to be a View.OnKeyListener on the cards' buttons watching for
     * KEYCODE_BACK. That only works under LEGACY back dispatch: from targetSdk
     * 36 on Android 16 the platform stops delivering KEYCODE_BACK to views and
     * hands the press to OnBackInvokedDispatcher instead, so the listener would
     * never fire and BACK would pop the player out from under the card. An
     * OnBackPressedCallback is reached under both dispatches (legacy BACK lands
     * in ComponentActivity.onBackPressed, which forwards to the same
     * dispatcher), so it no longer matters whether the manifest's
     * enableOnBackInvokedCallback opt-out is honoured.
     *
     * Enabled only while a card is visible ([syncOverlayBackCallback]), so the
     * rest of the time BACK falls through to the FragmentManager's pop as
     * before. Created per view in onViewCreated and registered against
     * viewLifecycleOwner, so it is unregistered with the view and a recreated
     * view never inherits a stale enabled state.
     */
    private var overlayBackCallback: OnBackPressedCallback? = null

    companion object {
        private const val ARG_ITEM_ID = "item_id"
        private const val ARG_START_MS = "start_ms"
        private const val ARG_SPEED_BOOK_ID = "speed_book_id"
        private const val ARG_SPEED_RATE = "speed_rate"
        private const val ARG_START_PAUSED = "start_paused"
        private const val ARG_VIDEO_SPEED = "video_speed"
        private const val ARG_FILE_ID = "file_id"
        private const val UPDATE_PERIOD_MS = 1000

        /** Fraction of view height to keep clear beneath subtitle cues.
         *  Covers the TV overscan region plus the transport bar that slides up
         *  from the bottom, so cues are never cut off by the panel or hidden
         *  behind the controls. */
        private const val SUBTITLE_BOTTOM_PADDING_FRACTION = 0.08f
        private const val ACTION_AUDIO_ID = 100L
        private const val ACTION_SUBTITLE_ID = 101L
        private const val ACTION_CHAPTERS_ID = 102L
        private const val ACTION_SPEED_ID = 103L
        private const val ACTION_NIGHT_ID = 104L
        // Skip-back / skip-forward step in milliseconds. 10 s back is
        // the conventional "I missed that line" jump; 30 s forward
        // matches the audiobook / podcast convention and most TV
        // remotes' dedicated FastForward button feel.
        private const val SKIP_BACK_MS = 10_000L
        private const val SKIP_FORWARD_MS = 30_000L
        private const val UP_NEXT_COUNTDOWN_SEC = 10
        private const val UP_NEXT_LEAD_SEC = 25

        /** Load tries for a side-loaded subtitle (see playSource). */
        private const val SUBTITLE_LOAD_TRIES = 8

        /** View tag of the overlay's clear logo (bindPlayerLogo). */
        private const val PLAYER_LOGO_TAG = "player_title_logo"

        /** [bookSpeed]: set when chaining from one chapter of a book to the
         *  next — the speed the book was playing at (see goToNextEpisode).
         *  [startPaused]: open at [startMs] without playing (see
         *  resumeAfterScreensaver).
         *  [fileId]: the version picked on the detail screen
         *  (MediaVersions); null plays the first.
         *  [videoSpeed]: the speed the viewer was watching at, when this
         *  screen carries on from another (the next episode, the video
         *  reopened after the screensaver). */
        fun newInstance(
            itemId: String,
            startMs: Long = 0,
            bookSpeed: BookSpeed? = null,
            startPaused: Boolean = false,
            fileId: String? = null,
            videoSpeed: Float = VideoSpeed.NORMAL,
        ): PlaybackFragment {
            return PlaybackFragment().apply {
                arguments = Bundle().apply {
                    putString(ARG_ITEM_ID, itemId)
                    putLong(ARG_START_MS, startMs)
                    if (fileId != null) putString(ARG_FILE_ID, fileId)
                    if (bookSpeed != null) {
                        putString(ARG_SPEED_BOOK_ID, bookSpeed.bookId)
                        putFloat(ARG_SPEED_RATE, bookSpeed.rate)
                    }
                    if (startPaused) putBoolean(ARG_START_PAUSED, true)
                    if (videoSpeed != VideoSpeed.NORMAL) putFloat(ARG_VIDEO_SPEED, videoSpeed)
                }
            }
        }
    }

    override fun onViewCreated(view: View, savedInstanceState: Bundle?) {
        super.onViewCreated(view, savedInstanceState)
        viewModel = ViewModelProvider(this)[PlaybackViewModel::class.java]
        tv.onscreen.android.playback.AudioHandoff.registerOnScreenPlayer(signOutStop)

        overlayBackCallback = object : OnBackPressedCallback(false) {
            override fun handleOnBackPressed() {
                val skip = skipMarkerOverlay?.takeIf { it.isVisible }
                val upNext = upNextOverlay?.takeIf { it.isVisible }
                when {
                    // Both can be up near the end of an episode (credits marker
                    // + Up Next). The focused card is the one the user is on —
                    // the per-button listeners this replaces had that scoping.
                    upNext != null && (skip == null || upNext.hasFocus()) ->
                        dismissUpNext(permanent = true)
                    skip != null -> {
                        shownSkipMarkerStartMs?.let { dismissedMarkers.add(it) }
                        hideSkipMarker(userAction = true)
                    }
                }
                syncOverlayBackCallback()
            }
        }.also {
            requireActivity().onBackPressedDispatcher.addCallback(viewLifecycleOwner, it)
        }

        // Explicit hardware-media-key handler so Google's TV app
        // quality requirement TV-PP (toggle play/pause on
        // KEYCODE_MEDIA_PLAY_PAUSE) holds without depending on
        // Leanback's transport controls being focused. ExoPlayer +
        // MediaSession typically catch these via MediaButtonReceiver,
        // but registering an explicit listener is defensive belt-and-
        // braces — remotes whose media keys arrive as
        // KeyEvents-only (without a media-button intent) still work.
        // Rewind / fast-forward keys reuse the existing seekRelative
        // helper so the step size matches the on-screen actions.
        // D-pad center is intentionally NOT intercepted here — the
        // Leanback overlay handles "press to show, second press to
        // activate" which is the standard Android TV UX.
        // NOTE: hardware media keys are handled in onActivityKeyEvent, NOT a
        // view-level OnKeyListener. The old listener sat on the fragment root,
        // which never holds focus under Leanback (the transport row and video
        // surface do), so MEDIA_NEXT / PREVIOUS / STOP were dead on every
        // remote that has them. Activity dispatch runs regardless of focus.

        val itemId = arguments?.getString(ARG_ITEM_ID) ?: return
        val startMs = arguments?.getLong(ARG_START_MS, 0) ?: 0
        // An instant mix plays on only through its own tracks (PlayQueue).
        tv.onscreen.android.playback.PlayQueue.retainFor(itemId)
        val bookSpeed = arguments?.let { args ->
            args.getString(ARG_SPEED_BOOK_ID)?.let { BookSpeed(it, args.getFloat(ARG_SPEED_RATE, AudiobookSpeed.NORMAL)) }
        }
        startPaused = arguments?.getBoolean(ARG_START_PAUSED, false) ?: false

        // A subtitle burn-in the server refused (or a session that didn't
        // start): say so. The stream already playing carries on.
        viewLifecycleOwner.lifecycleScope.launch {
            viewModel.burnInFailure.collect { failure ->
                failure ?: return@collect
                val text = when (failure) {
                    BurnInFailure.UNSUPPORTED -> R.string.subtitles_burn_in_unsupported
                    BurnInFailure.UNAVAILABLE -> R.string.subtitles_burn_in_unavailable
                    BurnInFailure.SERVER -> R.string.subtitles_burn_in_server
                    BurnInFailure.FAILED -> R.string.subtitles_burn_in_failed
                }
                Toast.makeText(requireContext(), text, Toast.LENGTH_LONG).show()
                viewModel.burnInFailureShown()
            }
        }

        // Night mode or a speed this server can't do: said, and the controls
        // show what is playing.
        viewLifecycleOwner.lifecycleScope.launch {
            viewModel.streamNotice.collect { notice ->
                notice ?: return@collect
                val text = when (notice) {
                    StreamNotice.NIGHT_MODE_UNAVAILABLE -> R.string.night_mode_unavailable
                    StreamNotice.SPEED_UNAVAILABLE -> R.string.speed_unavailable
                }
                Toast.makeText(requireContext(), text, Toast.LENGTH_LONG).show()
                viewModel.streamNoticeShown()
            }
        }

        viewLifecycleOwner.lifecycleScope.launch {
            serverUrl = prefs.serverUrl.first() ?: ""
            matchFrameRateEnabled = prefs.matchFrameRate.first()

            initPlayer()
            viewModel.prepare(
                itemId, startMs, serverUrl, bookSpeed, resumedSession,
                fileId = arguments?.getString(ARG_FILE_ID),
                videoSpeed = arguments?.getFloat(ARG_VIDEO_SPEED, VideoSpeed.NORMAL) ?: VideoSpeed.NORMAL,
            )
            startAdminStopWatch(itemId)

            viewModel.uiState.collectLatest { state ->
                // Stopped by the server (admin stop / refused heartbeat): a
                // later emission — a seek re-issue or audio switch that was in
                // flight — must not start playback behind the stop dialog or
                // re-install the heartbeat.
                if (playbackRefused) return@collectLatest
                if (state.error != null) {
                    // An admin stop refused a (re)started session: tear down
                    // like a refused heartbeat, not a plain error dialog.
                    if (PlaybackStop.isSentinel(state.error)) {
                        stopForRefusedPlayback(state.error)
                    } else {
                        showErrorDialog(state.error)
                    }
                    return@collectLatest
                }
                val source = state.source ?: return@collectLatest
                audioStreams = state.audioStreams
                subtitleStreams = state.subtitles
                // What the per-item setup below depends on, so it re-runs
                // only when that changed (see the end of this block).
                val nextChanged = state.nextEpisode != nextEpisode
                val markersChanged = state.markers != markers
                nextEpisode = state.nextEpisode

                // Only (re)load the player + tracks + progress tracker when the
                // SOURCE actually changes — the initial load, or an audio switch
                // that issues a fresh transcode session. A metadata-only re-emit
                // (e.g. loadNextSibling's copy(nextEpisode=…)) keeps the same
                // source instance; re-running playSource there would RESTART
                // playback, stack a second progress tracker, and re-clobber the
                // user's track selection. playerWasReused skips the (re)load
                // entirely — the reclaimed-from-service player is already playing
                // this exact source — but still re-installs the fragment-side
                // progress tracker.
                // An audio item plays with music attributes from its first
                // frame, the ones the background service uses: set only there,
                // they changed on the live player at BACK / HOME, rebuilding
                // the audio output (a stall of up to a second or so). Same
                // attributes again are a no-op.
                if (AudioItemTypes.isAudio(state.item?.type)) {
                    player?.setAudioAttributes(AudioItemTypes.MUSIC_ATTRIBUTES, /* handleAudioFocus= */ true)
                }
                val sourceChanged = source !== currentSource
                val previousSource = currentSource
                currentSource = source
                // A freshly-downloaded external subtitle updates
                // subtitleSources WITHOUT changing the source. The running
                // media source was built from the old list, so the new track
                // has no TrackGroup to select — re-attach at the current
                // position to make it materialize.
                val subsChanged = state.subtitleSources !== lastSubtitleSources
                lastSubtitleSources = state.subtitleSources
                when {
                    !sourceChanged && subsChanged && !playerWasReused &&
                        source != null && player != null -> {
                        playSource(source, atMs = player?.currentPosition ?: 0L)
                    }
                    playerWasReused -> {
                        playerWasReused = false
                        retimeGlueAfterItem = true
                        installProgressTracker(itemId)
                    }
                    // A source that arrives AFTER onStop released the player.
                    // prepare() is several server round-trips (item -> watch
                    // limit -> decision -> transcode start, tens of seconds on a
                    // cold ffmpeg spin-up) and this collector is not
                    // lifecycle-gated, so pressing HOME during that window lands
                    // the emission on a null player: playSource no-ops but the
                    // progress tracker still installs and then reports position
                    // 0 every 10s, overwriting real resume progress with the
                    // start of the episode.
                    sourceChanged && player == null -> Unit
                    sourceChanged -> {
                        if (source.keepsPause) startPaused = pausedByUser()
                        carryTracks(previousSource, source, state)
                        // Before the load: it picks how the sound goes out.
                        speedSink?.decodeAll = !AudiobookSpeed.same(state.videoSpeed, VideoSpeed.NORMAL)
                        playSource(source)
                        // The server's probed frame rate, known before the
                        // player loads a byte: the display can switch before
                        // the first frame. Players learn it from the stream
                        // later (onTracksChanged), if at all for HLS.
                        if (AudioItemTypes.isAudio(state.item?.type)) {
                            // A movie's display mode is no use to music.
                            frameRates()?.releaseNow()
                        } else {
                            matchFrameRate(state.file?.frame_rate?.toFloat())
                        }
                        // An explicit in-session choice (picked from the
                        // subtitle dialog) outranks the saved preference: a
                        // source re-emit here is usually an audio-track
                        // switch re-issuing the session, and re-applying the
                        // SAVED pref silently undid what the user just chose.
                        // A burned-in subtitle keeps text tracks off.
                        // A server session plays the track it started with
                        // (the preferred language's, or one picked here):
                        // the audio picker marks that one.
                        if (source is PlaybackSource.Hls) activeAudioIndex = viewModel.sessionAudioOrdinal ?: 0
                        if (userSubtitleChoice != null || state.burnedSubtitleIndex != null) {
                            applyPreferredTracks(state.preferredAudioLang, null)
                            applySubtitleChoice()
                        } else {
                            applyPreferredTracks(state.preferredAudioLang, state.preferredSubtitleLang)
                        }
                        installProgressTracker(itemId)
                    }
                }

                markers = state.markers
                // A skip prompt the viewer dismissed stays dismissed: this
                // used to clear on EVERY emission (the next-episode lookup,
                // a subtitle download, an audio switch), bringing it back.
                if (markersChanged) dismissedMarkers.clear()
                chapters = state.file?.chapters ?: emptyList()
                currentItemType = state.item?.type.orEmpty()
                currentItem = state.item
                currentFile = state.file
                burnedSubtitle = state.burnedSubtitleIndex
                // A player taken back: the transport bar's length now comes
                // from the item's file rather than the handoff.
                if (retimeGlueAfterItem) {
                    retimeGlueAfterItem = false
                    refreshGlueTimeline()
                }

                // After currentItem: the title block's logo reads it.
                glue?.title = state.item?.title ?: ""
                glue?.subtitle = state.item?.year?.toString() ?: ""

                if (VideoSpeed.appliesTo(currentItemType, currentFile)) {
                    applyVideoSpeed(state.videoSpeed)
                } else {
                    applyListeningSpeed(state.listeningRate)
                }
                refreshSecondaryActions()
                // Per-item setup, once — not on every emission, which
                // restarted all four watchers and re-fetched the trickplay
                // status and cue file (recycling the sprite sheets already
                // decoded) for each next-episode lookup, subtitle refresh or
                // audio switch. A watcher restarts only when what it watches
                // changed (Up Next: the next item; skip prompts: the markers)
                // or it isn't running. Parked in the background service, the
                // player is the service's: onStart restarts the watchers
                // when it takes it back.
                if (!parkedToService) {
                    if (nextChanged || upNextJob?.isActive != true) startUpNextWatcher()
                    if (syncJob?.isActive != true) startCrossDeviceSync(itemId)
                    if (markersChanged || skipMarkerJob?.isActive != true) startSkipMarkerWatcher()
                    if (watchNextJob?.isActive != true) startWatchNextWatcher()
                }
                if (!trickplayRequested) {
                    trickplayRequested = true
                    installTrickplaySeekProvider(itemId)
                }
                bindAudioBackdrop(state.item, state.parentPosterPath)
            }
        }
    }

    /**
     * If the server has trickplay thumbnails generated for this item,
     * install a [TrickplaySeekProvider] on the playback glue so the
     * seek bar shows preview images as the user scrubs. Best-effort:
     * any failure (no trickplay generated, .vtt parse error, network)
     * silently leaves the seek bar in its plain position-only mode.
     *
     * Runs in the background after the player is set up — installing
     * the provider mid-session is supported by Leanback (it just
     * upgrades the seek-bar's interaction the next time the user
     * scrubs).
     */
    /** Audio playback gets a music-Now-Playing-style backdrop: a
     *  full-bleed blurred album fanart layer plus a centered cover-art
     *  card. Video items keep the surface view as-is (the album-art
     *  layer is removed). The Leanback transport controls overlay both
     *  cases the same way, and fade the same way (syncControlsAutoHide);
     *  this is purely visual. An audio item that shows a picture of its
     *  own keeps the surface uncovered: see [syncAudioBackdrop].
     *
     *  The backdrop goes in the fragment's root view right ABOVE
     *  VideoSupportFragment's full-screen SurfaceView (the root's first
     *  child), under Leanback's background dim and controls dock, which
     *  fade off together and leave the cover clear. It used to go in as
     *  the first child, below the SurfaceView, and a SurfaceView punches
     *  a hole through whatever is drawn beneath it to show its own
     *  surface, empty for audio: the now-playing screen was black, and
     *  stayed black after the screensaver. */
    private fun bindAudioBackdrop(item: tv.onscreen.android.data.model.ItemDetail?, parentPosterPath: String?) {
        val root = view as? android.view.ViewGroup ?: return
        val existing = root.findViewWithTag<android.view.View>("audio_backdrop")
        if (!isAudioItem() || item == null) {
            if (existing != null) root.removeView(existing)
            return
        }
        // A track or chapter often has no art of its own: its album's or
        // book's cover then (PlaybackUiState.parentPosterPath).
        val ownArt = item.poster_path?.takeIf { it.isNotBlank() }
            ?: item.fanart_path?.takeIf { it.isNotBlank() }
        val artPath = ownArt ?: parentPosterPath
        if (artPath.isNullOrEmpty()) {
            if (existing != null) root.removeView(existing)
            return
        }

        val ctx = requireContext()
        val container = if (existing != null) {
            existing as android.widget.FrameLayout
        } else {
            val frame = android.widget.FrameLayout(ctx).apply {
                tag = "audio_backdrop"
                layoutParams = android.widget.FrameLayout.LayoutParams(
                    android.widget.FrameLayout.LayoutParams.MATCH_PARENT,
                    android.widget.FrameLayout.LayoutParams.MATCH_PARENT,
                )
                setBackgroundColor(android.graphics.Color.BLACK)
            }
            // Full-bleed darkened backdrop (uses the same poster, dimmed).
            android.widget.ImageView(ctx).apply {
                layoutParams = android.widget.FrameLayout.LayoutParams(
                    android.widget.FrameLayout.LayoutParams.MATCH_PARENT,
                    android.widget.FrameLayout.LayoutParams.MATCH_PARENT,
                )
                scaleType = android.widget.ImageView.ScaleType.CENTER_CROP
                imageAlpha = 60
                tag = "audio_backdrop_bg"
                frame.addView(this)
            }
            // Centered cover card.
            android.widget.ImageView(ctx).apply {
                val density = ctx.resources.displayMetrics.density
                val side = (320 * density).toInt()
                layoutParams = android.widget.FrameLayout.LayoutParams(side, side).apply {
                    gravity = android.view.Gravity.CENTER
                }
                scaleType = android.widget.ImageView.ScaleType.CENTER_CROP
                tag = "audio_backdrop_cover"
                elevation = 12f * density
                frame.addView(this)
            }
            // Just above the video surface (see above), so the background
            // dim and the transport stay on top in the z-order. No surface
            // (indexOfChild -1): the first child, under everything else.
            root.addView(frame, root.indexOfChild(surfaceView) + 1)
            frame
        }

        val bg = container.findViewWithTag<android.widget.ImageView>("audio_backdrop_bg")
        val cover = container.findViewWithTag<android.widget.ImageView>("audio_backdrop_cover")
        val version = if (ownArt != null) item.updated_at else null
        val url = tv.onscreen.android.data.artworkUrl(serverUrl, artPath, width = 800, version = version)
        bg?.let { coil.Coil.imageLoader(ctx).enqueue(coil.request.ImageRequest.Builder(ctx).data(url).target(it).build()) }
        cover?.let { coil.Coil.imageLoader(ctx).enqueue(coil.request.ImageRequest.Builder(ctx).data(url).target(it).build()) }
        // A player taken back from the background service has its tracks
        // already: no onTracksChanged comes to settle this.
        player?.let { syncAudioBackdrop(it.currentTracks) }
    }

    /**
     * Show the audio backdrop only while the player renders no picture. It
     * is opaque and sits above the video surface, so it hid what an audio
     * item with a real video stream shows there: an illustrated audiobook's
     * slideshow, a music video filed in a music library. From the tracks
     * the player selected rather than the file's probed video codec: they
     * are what reaches the screen, whatever the source (the file, or a
     * server stream of it), and a video stream the device can't decode
     * (never selected) leaves the cover up. Called again on every change of
     * the tracks (onTracksChanged): no tracks yet, or audio only, shows it.
     */
    private fun syncAudioBackdrop(tracks: androidx.media3.common.Tracks) {
        val frame = view?.findViewWithTag<View>("audio_backdrop") ?: return
        frame.isVisible = !tracks.isTypeSelected(C.TRACK_TYPE_VIDEO)
    }

    private fun installTrickplaySeekProvider(itemId: String) {
        trickplayJob?.cancel()
        // Recycle an outgoing provider's sprite sheets (up to two, ~11 MB
        // each) before replacing it. Only the provider still attached at
        // onDestroyView time used to be released, so a replacement silently
        // orphaned a full sheet cache's worth of native bitmap memory on a
        // 1 GB TV box. (Called once per view now — see trickplayRequested.)
        (glue?.seekProvider as? TrickplaySeekProvider)?.release()
        // Until the cues are in, and for good on a title without them, the
        // glue keeps what playSource set: the positions-only provider for a
        // server session (never none: see SeekPositionsProvider), none for
        // direct play.
        trickplayJob = viewLifecycleOwner.lifecycleScope.launch {
            val status = trickplayRepo.status(itemId)
            if (status.status != "done") return@launch
            val cues = trickplayRepo.fetchCues(itemId) ?: return@launch
            if (cues.isEmpty()) return@launch
            val provider = TrickplaySeekProvider(
                itemId = itemId,
                cues = cues,
                repo = trickplayRepo,
                scope = viewLifecycleOwner.lifecycleScope,
                // The transport bar is CONTENT time now (see
                // ContentTimeForwardingPlayer), so the provider's cue
                // positions stay content-absolute — no session offset.
                hlsOffsetMs = 0L,
            )
            glue?.seekProvider = provider
        }
    }

    /** (Re)start the loops that follow and drive [player]: Up Next, the
     *  cross-device position sync, the skip-marker prompt and Watch Next. */
    private fun startPlayerWatchers(itemId: String) {
        startUpNextWatcher()
        startCrossDeviceSync(itemId)
        startSkipMarkerWatcher()
        startWatchNextWatcher()
    }

    /**
     * Stop the loops that drive [player], and the admin-stop watch, for as
     * long as the background service owns the player. The service watches
     * for admin stops itself from then on.
     *
     * They run on the view's scope, which outlives onStop, so they kept
     * running after HOME. The cross-device sync seeked the service's player
     * whenever the service's own progress report came back from the server
     * as a sync event: a paused track re-buffered, and at the end of a
     * track the seek hit a stream the server had already closed, failing
     * the player instead of moving on to the next track.
     *
     * Watch Next keeps running: it only reads a position, from the parked
     * player while that still plays this item ([positionSource]), so the
     * launcher's Continue Watching tile keeps up with background listening.
     */
    private fun stopPlayerWatchers() {
        upNextJob?.cancel()
        upNextJob = null
        syncJob?.cancel()
        syncJob = null
        adminStopJob?.cancel()
        adminStopJob = null
        skipMarkerJob?.cancel()
        skipMarkerJob = null
    }

    /** The player parked in the background service, while it still plays
     *  this screen's item (the service may have moved on to the next track,
     *  or let the player go). Main thread, like the player itself. */
    private fun parkedPlayerOfThisItem(): ExoPlayer? {
        if (!parkedToService) return null
        val meta = tv.onscreen.android.playback.AudioHandoff.peekMetadata() ?: return null
        if (meta.itemId != arguments?.getString(ARG_ITEM_ID)) return null
        return tv.onscreen.android.playback.AudioHandoff.peek()
    }

    /** The player to read this item's position from, with the offset of
     *  the session it reads and whether that is a server session (not
     *  direct play): this screen's own, or the parked one
     *  ([parkedPlayerOfThisItem]). Read only: the service drives a parked
     *  player. */
    private fun positionSource(): Triple<ExoPlayer, Long, Boolean>? {
        player?.let { return Triple(it, viewModel.hlsOffsetMs, playsServerSession) }
        val parked = parkedPlayerOfThisItem() ?: return null
        val meta = tv.onscreen.android.playback.AudioHandoff.peekMetadata() ?: return null
        return Triple(parked, meta.hlsOffsetMs, meta.session != null)
    }

    /**
     * Watch the player's content position and surface a "SKIP INTRO" /
     * "SKIP CREDITS" button when it falls inside a marker window.
     * The button stays visible for the full window or until the user
     * clicks it (then jumps to end_ms) or arrows away from it.
     *
     * `dismissedMarkers` prevents re-showing the same window if the
     * user passes through it manually or the auto-hide fires — without
     * it, scrubbing back inside the intro after dismissal would pop
     * the overlay again, which is annoying mid-rewatch.
     *
     * HLS sessions: positions are translated content-time → player-time
     * via `viewModel.hlsOffsetMs` so the markers (server-side
     * content-time) line up regardless of which transcode window is
     * loaded.
     */
    /**
     * Periodically upsert the system Watch Next row so the launcher's
     * Continue Watching strip always reflects an up-to-date position.
     * Republishes every 30 s while the player is alive — the
     * underlying [WatchNextManager] short-circuits cheaply when
     * nothing has actually changed, and the time keeps the
     * `last_engagement_time_utc_millis` field fresh so the launcher
     * sorts our tile near the top of the row. Cancelled on
     * STATE_ENDED and onDestroyView.
     */
    private fun startWatchNextWatcher() {
        watchNextJob?.cancel()
        watchNextJob = viewLifecycleOwner.lifecycleScope.launch {
            while (isActive) {
                val item = currentItem
                val source = positionSource()
                if (item != null && source != null) {
                    val (exo, offsetMs, hlsSession) = source
                    val pos = exo.currentPosition + offsetMs
                    // Content-time duration — see contentDurationMs(). Using
                    // the player's session-relative duration here made pos/dur
                    // cross the manager's 0.9 "finished" threshold almost
                    // immediately on any resumed HLS session, so the launcher's
                    // Continue Watching row was deleted mid-movie.
                    val dur = contentDurationMs(exo, offsetMs, hlsSession)
                    if (dur > 0L && pos > 0L) {
                        // Off the main thread: publishContinueWatching does a
                        // full ContentResolver query plus an insert/update —
                        // cross-process binder IPC and provider disk I/O — and
                        // this ticks every 30 s underneath live video.
                        withContext(Dispatchers.IO) {
                            watchNext.publishContinueWatching(item, pos, dur)
                        }
                    }
                }
                delay(30_000)
            }
        }
    }

    private fun startSkipMarkerWatcher() {
        skipMarkerJob?.cancel()
        if (markers.isEmpty()) return
        skipMarkerJob = viewLifecycleOwner.lifecycleScope.launch {
            while (isActive) {
                delay(500)
                val exo = player ?: continue
                if (!exo.isPlaying) {
                    // Hide the overlay during pause — when playback
                    // resumes, the position check kicks back in.
                    hideSkipMarker()
                    continue
                }
                val contentMs = exo.currentPosition + viewModel.hlsOffsetMs
                val active = markers.firstOrNull { m ->
                    contentMs >= m.start_ms && contentMs < m.end_ms &&
                        m.start_ms !in dismissedMarkers
                }
                if (active != null) {
                    showSkipMarker(active)
                } else {
                    hideSkipMarker()
                }
            }
        }
    }

    private fun showSkipMarker(marker: tv.onscreen.android.data.model.Marker) {
        // Already showing this exact marker — the watcher just ticked again
        // inside the same window. Don't re-bind the label/listener or, most
        // importantly, re-request focus (that fought the user for D-pad
        // focus every 500 ms).
        if (shownSkipMarkerStartMs == marker.start_ms) return
        val rootContainer = (view as? ViewGroup) ?: return
        val overlay = skipMarkerOverlay ?: run {
            val btn = LayoutInflater.from(requireContext())
                .inflate(R.layout.overlay_skip_marker, rootContainer, false) as Button
            val lp = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.WRAP_CONTENT,
                FrameLayout.LayoutParams.WRAP_CONTENT,
            ).apply {
                gravity = Gravity.BOTTOM or Gravity.END
                bottomMargin = 80
                rightMargin = 60
            }
            btn.layoutParams = lp
            // BACK dismisses the skip prompt for this window rather than
            // exiting playback — handled by overlayBackCallback, not a key
            // listener here (see its doc for why).
            rootContainer.addView(btn)
            skipMarkerOverlay = btn
            btn
        }
        val labelRes = if (marker.kind == "credits") R.string.skip_credits else R.string.skip_intro
        overlay.setText(labelRes)
        overlay.setOnClickListener {
            dismissedMarkers.add(marker.start_ms)
            val targetPlayerMs = (marker.end_ms - viewModel.hlsOffsetMs).coerceAtLeast(0)
            player?.seekTo(targetPlayerMs)
            hideSkipMarker(userAction = true)
        }
        overlay.visibility = View.VISIBLE
        overlay.requestFocus()
        shownSkipMarkerStartMs = marker.start_ms
        syncOverlayBackCallback()
    }

    /**
     * @param userAction true when the user dismissed the prompt themselves
     *   (pressed Skip, or BACK). False when the window merely elapsed or
     *   playback paused — in that case the user never asked for anything, so
     *   putting the transport bar on screen would be an unprompted interruption
     *   on every episode that has an intro marker.
     */
    private fun hideSkipMarker(userAction: Boolean = false) {
        shownSkipMarkerStartMs = null
        val hadFocus = skipMarkerOverlay?.hasFocus() == true
        skipMarkerOverlay?.visibility = View.GONE
        syncOverlayBackCallback()
        if (hadFocus) restoreFocusFromOverlay(showBar = userAction)
    }

    /** Arm [overlayBackCallback] exactly while a Skip / Up Next card is on
     *  screen. Called from every place either card changes visibility. */
    private fun syncOverlayBackCallback() {
        overlayBackCallback?.isEnabled =
            skipMarkerOverlay?.isVisible == true || upNextOverlay?.isVisible == true
    }

    /**
     * Hand focus back to Leanback after one of our own overlays (Skip
     * intro/credits, Up Next) gives it up.
     *
     * `view?.requestFocus()` is not enough and was the bug: the fragment root is
     * a container Leanback does not treat as a focus target, so once the overlay
     * button went GONE focus was stranded on nothing. LEFT/RIGHT kept working
     * because those are intercepted at the ACTIVITY level (see
     * onActivityKeyEvent), which masked it — but UP, DOWN and CENTER all route
     * through view focus, so the transport bar, seek bar and the audio /
     * subtitle / chapter / speed buttons could not be opened again for the rest
     * of the item. Pressing Skip Intro effectively disabled the player's UI.
     *
     * Focus goes into leanback's controls dock, which descends into the rows'
     * VerticalGridView — the view leanback's own key interceptor is attached to.
     * (getVerticalGridView() is package-private in leanback 1.0.0, so the dock
     * id is the reachable handle.)
     *
     * @param showBar surface the transport bar as well. Only on a user action:
     *   see hideSkipMarker.
     *
     * tickle(), NOT showControlsOverlay(). showControlsOverlay shows the bar but
     * never arms the auto-hide timer — startFadeTimer is only reached from
     * setFadingEnabled, onResume and tickle() — so the bar it raised sat there
     * permanently over the picture. tickle() is stopFadeTimer + showControlsOverlay
     * + startFadeTimer, and is what leanback itself calls on user input. (The
     * last only with a tickle timeout, which leanback 1.0.0 leaves at 0: the
     * theme sets one, themes.xml.)
     */
    private fun restoreFocusFromOverlay(showBar: Boolean) {
        if (!isAdded) return
        val took = focusControlsDock()
        // Fall back to tickle() when the dock refused focus, so the D-pad can
        // never end up stranded on a hidden overlay.
        if (showBar || !took) tickle()
    }

    /** Screen-on while a picture plays: a video, or an audio item that shows
     *  one (an illustrated audiobook, a music video; see syncAudioBackdrop).
     *  Not for a still cover, so music lets the screensaver start (TV-BA). */
    private fun syncKeepScreenOn(isPlaying: Boolean) {
        val window = activity?.window ?: return
        val picture = !isAudioItem() || player?.currentTracks?.isTypeSelected(C.TRACK_TYPE_VIDEO) == true
        if (isPlaying && picture) {
            window.addFlags(android.view.WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        } else {
            window.clearFlags(android.view.WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        }
    }

    override fun onResume() {
        super.onResume()
        // A player taken over already playing (the background service's, or a
        // track re-entered while it plays) never changes isPlaying here, so
        // syncControlsAutoHide doesn't run, and leanback's own resume fade
        // starts with nothing focused on some TVs (the Hisense), where OK can't
        // bring the controls back.
        if (player?.isPlaying == true && view?.hasFocus() == false) focusControlsDock()
    }

    /** Move focus into leanback's controls dock (see restoreFocusFromOverlay
     *  for why the dock). True when it took it. */
    private fun focusControlsDock(): Boolean =
        view?.findViewById<View>(androidx.leanback.R.id.playback_controls_dock)?.requestFocus() == true

    /** Show/hide a centered indeterminate spinner while the player buffers — the
     *  transcode warm-up on a cold start would otherwise be a black screen with
     *  no sign anything is happening. */
    // The transport bar shows CONTENT time — the glue is fed a
    // ContentTimeForwardingPlayer that translates position/duration/seeks,
    // while the fragment, tracker, markers and handoff keep the raw player.
    // Seeks outside the session window re-issue the session at the target
    // (PlaybackViewModel.reissueAt).

    /** Lazily attach the cue renderer above the video surface. */
    private fun ensureSubtitleView(): androidx.media3.ui.SubtitleView? {
        subtitleView?.let { return it }
        val rootContainer = (view as? ViewGroup) ?: return null
        val sv = androidx.media3.ui.SubtitleView(requireContext()).apply {
            layoutParams = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.MATCH_PARENT,
                FrameLayout.LayoutParams.MATCH_PARENT,
            )
            // Platform captioning preferences (size and style set by the user in
            // Android TV / Fire TV accessibility settings) — respecting these is
            // the whole point of the system captions UI.
            setUserDefaultStyle()
            setUserDefaultTextSize()
            // Keep cues clear of the TV's overscan region and of the transport
            // bar that slides up from the bottom edge.
            setBottomPaddingFraction(SUBTITLE_BOTTOM_PADDING_FRACTION)
        }
        // Insert BENEATH leanback's transport chrome, not on top of it.
        // A plain addView appends as the last child, which put the caption
        // layer above playback_controls_dock — so raising the transport bar
        // drew the bar under the cues instead of over them, and the
        // bottom-padding "clearance" below could never help.
        val dock = rootContainer.findViewById<View>(androidx.leanback.R.id.playback_controls_dock)
        val dockIndex = if (dock != null) rootContainer.indexOfChild(dock) else -1
        if (dockIndex >= 0) rootContainer.addView(sv, dockIndex) else rootContainer.addView(sv)
        subtitleView = sv
        return sv
    }

    private fun setBuffering(show: Boolean) {
        if (!show) {
            bufferingView?.visibility = View.GONE
            return
        }
        val rootContainer = (view as? ViewGroup) ?: return
        val spinner = bufferingView ?: android.widget.ProgressBar(requireContext()).also {
            it.layoutParams = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.WRAP_CONTENT,
                FrameLayout.LayoutParams.WRAP_CONTENT,
            ).apply { gravity = Gravity.CENTER }
            it.isIndeterminate = true
            rootContainer.addView(it)
            bufferingView = it
        }
        spinner.visibility = View.VISIBLE
    }

    /**
     * Subscribe to `progress.updated` SSE events for the current item.
     * When another of the user's devices reports new progress AND local
     * playback is paused/idle, seek to the new position so a tap on Play
     * picks up where the other device left off.
     *
     * Skipped during local active playback — the user driving this device
     * has authoritative position. Self-loop guard ignores echoes within
     * 2 s of our own most recent saveProgress. HLS sessions translate
     * content-time → player-time via the captured offset; positions
     * outside the loaded playlist range bail (a fresh transcode on the
     * next launch will pick up the new resume position from the
     * server-side store anyway).
     */
    private fun startCrossDeviceSync(itemId: String) {
        syncJob?.cancel()
        syncJob = viewLifecycleOwner.lifecycleScope.launch {
            // Reconnect loop matches the notifications-list pattern —
            // one underlying SSE per subscriber, restart on completion.
            while (isActive) {
                try {
                    notificationsRepo.subscribeProgressUpdates().collect { evt ->
                        if (evt.item_id != itemId) return@collect
                        val exo = player ?: return@collect
                        // Don't fight the local user mid-playback.
                        if (exo.isPlaying) return@collect
                        // Self-loop guard: every saveProgress on this
                        // device round-trips back as a sync event.
                        val tracker = progressTracker
                        val lastSelf = tracker?.lastReportedContentMs ?: -1L
                        if (lastSelf >= 0 && abs(evt.position_ms - lastSelf) < 2000L) {
                            return@collect
                        }
                        val playerPos = evt.position_ms - viewModel.hlsOffsetMs
                        // Already there: a report of this device's own
                        // coming back (the background service's too, which
                        // the tracker above knows nothing of), or another
                        // device at the same spot. A seek would only
                        // re-buffer.
                        if (abs(playerPos - exo.currentPosition) < 2000L) return@collect
                        val dur = exo.duration
                        if (playerPos < 0 || (dur > 0 && dur != Long.MAX_VALUE && playerPos > dur)) {
                            // Sync position is outside the currently-loaded
                            // session. Skip: the new position is already
                            // committed server-side, so the next playback
                            // start will pick it up via item.view_offset_ms.
                            return@collect
                        }
                        exo.seekTo(playerPos)
                    }
                } catch (_: Exception) {
                    // Stream dropped; reconnect after a short delay.
                }
                delay(5_000)
            }
        }
    }

    /**
     * Obey the admin "stop this stream" SSE event. The event reaches every
     * one of the user's players, so act only when it targets this one (same
     * item, and this session / client name when the event names one — see
     * PlaybackStop.targets). A transcode stop has no server-side refusal
     * window, so this is its only clean signal; for direct play / remux the
     * 403 PLAYBACK_STOPPED on the next heartbeat is the backstop.
     */
    private fun startAdminStopWatch(itemId: String) {
        adminStopJob?.cancel()
        adminStopJob = viewLifecycleOwner.lifecycleScope.launch {
            while (isActive) {
                try {
                    notificationsRepo.subscribePlaybackStops().collect { evt ->
                        if (playbackRefused || player == null) return@collect
                        val mine = PlaybackStop.targets(
                            evt,
                            playingItemId = itemId,
                            sessionId = viewModel.activeSessionId,
                            clientName = clientName.value,
                        )
                        if (!mine) return@collect
                        stopForRefusedPlayback(
                            PlaybackStop.sentinel(PlaybackStop.text(evt.message).resolve(requireContext())),
                        )
                    }
                } catch (e: kotlinx.coroutines.CancellationException) {
                    throw e
                } catch (_: Exception) {
                    // Stream dropped; reconnect after a short delay.
                }
                delay(5_000)
            }
        }
    }

    private fun initPlayer() {
        // A fragment restored from the back stack (BACK from the item it had
        // moved on to) plays its item again: it is neither moving on nor
        // finished any more. Left set, these kept its audio from being handed
        // to the background service on HOME / BACK.
        navigatedToNext = false
        playbackEnded = false
        // Re-entry handoff: if the user backed out of this same item
        // while music was playing, the previous fragment instance
        // parked the player in AudioHandoff and the
        // MediaSessionService picked it up. Take it back here so
        // playback continues seamlessly under the Leanback transport
        // controls — without this we'd build a fresh ExoPlayer and
        // run two parallel sessions for the duration of the new
        // fragment's life.
        val itemId = arguments?.getString(ARG_ITEM_ID)
        val parkedMeta = tv.onscreen.android.playback.AudioHandoff.peekMetadata()
        val parked = itemId?.let { tv.onscreen.android.playback.AudioHandoff.take(it) }
        if (parked == null && tv.onscreen.android.playback.AudioHandoff.peek() != null) {
            // Something is parked, but for a DIFFERENT item — the user
            // started new content while a track was playing in the service.
            // Building a fresh player without stopping the old one left two
            // ExoPlayers decoding to the speakers at once. Release the parked
            // player here (final position reported, server session ended) and
            // stop the service: the service may not have started yet (a park
            // starts it a moment later), so stopping it alone isn't enough.
            tv.onscreen.android.playback.AudioHandoff.stopAll(requireContext().applicationContext)
        }
        val exo = parked ?: buildExoPlayer()
        if (parked != null) {
            // Seed the item type from the handoff metadata NOW. It is
            // otherwise only set on the first uiState emission, several
            // network round-trips away, and onStop inside that window reads
            // isAudioItem() == false and stop()+release()s this very player —
            // killing music the user is actively listening to, then reporting
            // position 0 over its resume point.
            parkedMeta?.itemType?.let { currentItemType = it }
            // A transcoded / remuxed track: the player is still reading the
            // server session it was parked with, which prepare() adopts
            // rather than starting a second one.
            resumedSession = parkedMeta?.session
            // ...and the transport bar shows content time from the first
            // frame: the session's offset and the item's length, from the
            // handoff, not the remux window's own scale ("1:30 / 2:28" for
            // up to 21 s, until the next HLS timeline update). prepare()
            // adopts the same session again later, which changes nothing.
            parkedMeta?.session?.let { viewModel.adoptSession(it) }
            parkedItemDurationMs = parkedMeta?.itemDurationMs
            // Reused-parked-player flag suppresses the next
            // setMediaSource/prepare on the first state emission so
            // the song doesn't restart from 0:00 when the user
            // re-enters mid-track. Cleared after the first source
            // arrives.
            playerWasReused = true
            // Service is about to be empty — stop it so the foreground
            // notification disappears now that the fragment owns the
            // player again.
            try {
                requireContext().applicationContext.stopService(
                    android.content.Intent(
                        requireContext(),
                        tv.onscreen.android.playback.OnScreenMediaSessionService::class.java,
                    ),
                )
            } catch (_: Exception) { }
        }
        // Local wake lock — keeps the CPU alive during playback so the
        // ExoPlayer worker thread isn't paused. The screen-on flag is
        // toggled separately in onIsPlayingChanged below.
        exo.setWakeMode(androidx.media3.common.C.WAKE_MODE_LOCAL)
        player = exo

        // The glue sees CONTENT time; everything else keeps the raw player.
        // See ContentTimeForwardingPlayer for why this is the one legal way
        // through Leanback's final adapter/glue methods.
        val glueFacingPlayer = ContentTimeForwardingPlayer(
            exo,
            offsetMs = { viewModel.hlsOffsetMs },
            contentDurationMs = { contentDurationMs() },
            onSeekOutsideWindow = { target -> viewModel.reissueAt(target) },
            // A server session stopped by an error loads again on a new
            // source where it stopped (ContentTimeForwardingPlayer.prepare).
            reloadStopped = {
                val source = currentSource
                if (source is PlaybackSource.Hls && player === exo) {
                    playSource(source, atMs = exo.currentPosition)
                    true
                } else {
                    false
                }
            },
        )
        val adapter = LeanbackPlayerAdapter(requireContext(), glueFacingPlayer, UPDATE_PERIOD_MS)
        val host = VideoSupportFragmentGlueHost(this)

        glue = object : PlaybackTransportControlGlue<LeanbackPlayerAdapter>(requireContext(), adapter) {
            // The overlay's title block, as the glue's own (title + subtitle),
            // plus a movie's clear logo in place of the title (bindPlayerLogo).
            override fun onCreateRowPresenter(): androidx.leanback.widget.PlaybackRowPresenter {
                val rp = super.onCreateRowPresenter()
                (rp as? androidx.leanback.widget.PlaybackTransportRowPresenter)?.setDescriptionPresenter(
                    object : androidx.leanback.widget.AbstractDetailsDescriptionPresenter() {
                        override fun onBindDescription(vh: ViewHolder, item: Any) {
                            val g = item as androidx.leanback.media.PlaybackBaseControlGlue<*>
                            vh.title.text = g.title
                            vh.subtitle.text = g.subtitle
                            bindPlayerLogo(vh)
                        }
                    },
                )
                return rp
            }

            override fun onCreatePrimaryActions(adapter: ArrayObjectAdapter) {
                // Order: Rewind, [PlayPause inserted by super], FastForward.
                // PlaybackTransportControlGlue inserts its own play/pause
                // action ahead of whatever we add here, so the rendered
                // row ends up [Rewind] [PlayPause] [FastForward] which
                // matches the conventional TV remote layout.
                rewindAction = PlaybackControlsRow.RewindAction(requireContext())
                fastForwardAction = PlaybackControlsRow.FastForwardAction(requireContext())
                adapter.add(rewindAction)
                super.onCreatePrimaryActions(adapter)
                adapter.add(fastForwardAction)
            }

            override fun onCreateSecondaryActions(adapter: ArrayObjectAdapter) {
                super.onCreateSecondaryActions(adapter)
                // Each Action MUST carry an icon: PlaybackTransportControlGlue's
                // secondary control bar is icon-only (no text fallback), so a
                // label-only Action renders as a zero-width, invisible button —
                // which is why the audio/subtitle pickers were unreachable.
                val ctx = requireContext()
                fun icon(resId: Int) = androidx.core.content.ContextCompat.getDrawable(ctx, resId)
                audioAction = Action(ACTION_AUDIO_ID, getString(R.string.audio), null, icon(R.drawable.ic_audio_track))
                subtitleAction = Action(ACTION_SUBTITLE_ID, getString(R.string.subtitles), null, icon(R.drawable.ic_subtitles))
                chaptersAction = Action(ACTION_CHAPTERS_ID, getString(R.string.chapters), null, icon(R.drawable.ic_chapters))
                speedAction = Action(
                    ACTION_SPEED_ID,
                    getString(R.string.speed_label, AudiobookSpeed.label(playbackSpeed)),
                    null,
                    icon(R.drawable.ic_speed),
                )
                // Its label and icon say whether it is on (showNightMode).
                nightAction = Action(ACTION_NIGHT_ID, getString(R.string.night_mode), null, icon(R.drawable.ic_night_mode))
                adapter.add(audioAction)
                adapter.add(subtitleAction)
                adapter.add(chaptersAction)
                adapter.add(nightAction)
                adapter.add(speedAction)
            }

            override fun onActionClicked(action: Action) {
                when (action.id) {
                    ACTION_AUDIO_ID -> showAudioPicker()
                    ACTION_SUBTITLE_ID -> showSubtitlePicker()
                    ACTION_CHAPTERS_ID -> showChapterPicker()
                    ACTION_SPEED_ID -> showSpeedPicker()
                    ACTION_NIGHT_ID -> showNightModePicker()
                    else -> {
                        // Match by reference rather than id — the
                        // RewindAction / FastForwardAction subclasses
                        // override the action id internally.
                        when (action) {
                            rewindAction -> seekRelative(-SKIP_BACK_MS)
                            fastForwardAction -> seekRelative(SKIP_FORWARD_MS)
                            else -> super.onActionClicked(action)
                        }
                    }
                }
            }
        }.apply {
            this.host = host
            isSeekEnabled = true
            // The seek provider is per source: playSource sets it.
        }

        val listener = createPlayerListener()
        exo.addListener(listener)
        playerListener = listener
        // A player taken back mid-track: the glue read its duration from
        // the adapter before the offset was known; read it again now.
        if (parked != null) refreshGlueTimeline()
    }

    /**
     * Have the transport bar read the position and duration again. The
     * Leanback adapter reads the duration only on a player event (a timeline
     * change), so when the content-time inputs change without one (a player
     * taken back from the background service: its session's offset and the
     * item's length arrive after the glue first drew) the bar kept the remux
     * window's scale until the session's next playlist update, 4 to 21 s.
     */
    private fun refreshGlueTimeline() {
        val adapter = glue?.playerAdapter ?: return
        val callback = adapter.callback ?: return
        callback.onDurationChanged(adapter)
        callback.onCurrentPositionChanged(adapter)
        callback.onBufferedPositionChanged(adapter)
    }

    /** Build the player listener that drives the screen-on flag,
     *  end-of-stream handling (pop / Up Next / silent track chain), and
     *  error surfacing. Extracted from initPlayer so it can be
     *  re-installed verbatim when the fragment reclaims a player back
     *  from the MediaSessionService on return-to-foreground — the
     *  listener is removed at park time, so reclaim has to add a fresh
     *  one. */
    private fun createPlayerListener(): Player.Listener = object : Player.Listener {
        override fun onCues(cueGroup: androidx.media3.common.text.CueGroup) {
            ensureSubtitleView()?.setCues(cueGroup.cues)
        }

        override fun onPlayWhenReadyChanged(playWhenReady: Boolean, reason: Int) {
            // Started by anything during a display switch (the on-screen Play
            // included): the hold is over, and its end mustn't restart a
            // pause that follows.
            if (playWhenReady) heldForFrameRate = false
            // Paused (or played) mid-rebuffer: isPlaying was false already,
            // so onIsPlayingChanged won't follow this change (the rebuffer
            // only held the heartbeat).
            val exo = player ?: return
            if (exo.playbackState == Player.STATE_BUFFERING) followHeartbeat(exo)
        }

        override fun onPlaybackSuppressionReasonChanged(playbackSuppressionReason: Int) {
            syncControlsAutoHide()
        }

        override fun onTracksChanged(tracks: androidx.media3.common.Tracks) {
            // Re-resolve the user's explicit subtitle choice against the NEW
            // track groups: selection overrides bind to concrete TrackGroup
            // instances, so after an audio-switch re-issues the session (or
            // any re-prepare) the old override silently stops matching.
            applySubtitleChoice()
            // Loaded in place of a source that was playing: its audio track,
            // where the player opened on another.
            pendingAudioOrdinal?.let { ordinal ->
                val group = tracks.groups.filter { it.type == C.TRACK_TYPE_AUDIO }.getOrNull(ordinal) ?: return@let
                pendingAudioOrdinal = null
                if (!group.isSelected) selectAudioByOrdinal(ordinal)
            }
            syncSpeedWithAudio()
            // No frame rate from the server (an older one): the stream's.
            if (!frameRateMatched && !isAudioItem()) {
                val fps = selectedVideoFrameRate(tracks)
                if (fps != null) {
                    matchFrameRate(fps)
                } else if (tracks.groups.any { it.type == C.TRACK_TYPE_VIDEO && it.isSelected }) {
                    // Nobody knows this video's rate (a server stream carries
                    // none): the last video's mode is no better than the
                    // default, so don't let it switch back mid-playback.
                    android.util.Log.i("PlaybackFragment", "frame rate unknown (not from the server, not in the stream): display left as it is")
                    frameRateMatched = true
                    frameRates()?.releaseNow()
                }
            }
            syncAudioBackdrop(tracks)
            syncKeepScreenOn(player?.isPlaying == true)
        }

        override fun onPlaybackParametersChanged(playbackParameters: androidx.media3.common.PlaybackParameters) {
            // The player gave up the speed it was set to: its sound goes out
            // as it is after all, and Media3 plays that at 1×. Show what
            // plays. (Read from the player: this may be an older change,
            // delivered after a newer one.)
            val actual = player?.playbackParameters?.speed ?: return
            if (AudiobookSpeed.same(actual, playbackSpeed) || !VideoSpeed.appliesTo(currentItemType, currentFile)) return
            android.util.Log.w("PlaybackFragment", "speed $playbackSpeed not taken by the audio output: playing at $actual")
            viewModel.setVideoSpeed(actual, contentPositionMs())
        }

        override fun onIsPlayingChanged(isPlaying: Boolean) {
            // Screen-on flag tracks active playback so the Fire TV
            // / Android TV screensaver doesn't kick in mid-show.
            // Toggling on isPlaying (rather than ACTION_DOWN /
            // user activity) means we release the flag the moment
            // the user pauses, so paused-and-walked-away doesn't
            // hold the screen forever.
            // Video only: music and audiobooks show a still cover, and
            // the flag kept Ambient Mode / the screensaver off for as
            // long as they played (Play's TV app quality guideline
            // TV-BA). The audio carries on under the screensaver: onStop
            // parks it in the background service as for HOME.
            syncKeepScreenOn(isPlaying)
            player?.let { followHeartbeat(it, isPlaying) }
            syncControlsAutoHide()
        }

        override fun onPlaybackStateChanged(state: Int) {
            setBuffering(state == Player.STATE_BUFFERING)
            if (state == Player.STATE_ENDED) {
                playbackEnded = true
                progressTracker?.onStop()
                // Pull the row out of the system Continue Watching
                // list — the user finished this title and shouldn't
                // keep seeing it offered as resumable. The next
                // episode (if any) will publish its own row when
                // playback starts on it.
                currentItem?.let { finished ->
                    // Off the main thread — remove() runs an unfiltered
                    // provider query plus a delete (cross-process binder IPC).
                    viewLifecycleOwner.lifecycleScope.launch {
                        withContext(Dispatchers.IO) { watchNext.remove(finished.id) }
                    }
                }
                watchNextJob?.cancel()
                val next = nextEpisode
                when {
                    // Includes a book's last chapter: the book ends there.
                    next == null -> leavePlayback()
                    // Audio: chain to the next track, or the book's next
                    // chapter, silently. The Up Next overlay (with title +
                    // countdown) makes sense between episodes — between
                    // tracks or chapters it's just chrome the user doesn't
                    // want.
                    isAudioItem() -> goToNextEpisode(next)
                    // The user already declined. Leave playback rather than
                    // re-offering — this is the whole point of Cancel.
                    upNextDeclined -> leavePlayback()
                    else -> showUpNextOverlay(immediate = true)
                }
            }
        }

        override fun onPlayerError(error: androidx.media3.common.PlaybackException) {
            // Already stopped by the server (admin stop / refused heartbeat):
            // the stream dying afterwards is expected, and the stop dialog is
            // the real explanation — don't stack a raw error on top of it or
            // start a fallback transcode.
            if (playbackRefused) return
            // A direct-play source that ExoPlayer can't decode/demux (an
            // HEVC profile the device rejects, a malformed container, etc.)
            // is recoverable: re-issue it as a full server transcode and
            // rebind, the Android analogue of the web player's codec-
            // escalation. Only for DirectPlay — the ViewModel clears
            // directPlayContext on the first fallback, so an HLS/transcode
            // error that follows falls through to the dialog below instead
            // of looping. The server refusing the direct stream with 409
            // TRANSCODE_REQUIRED (a file it converts for this user, met when
            // the play decision call failed and the local one direct played)
            // takes this same escalation.
            if (currentSource is PlaybackSource.DirectPlay) {
                val pos = player?.currentPosition ?: 0L
                // A file Media3 couldn't read (out of memory on the
                // container's index) remuxes; anything else transcodes.
                val containerFailure = PlaybackHelper.isContainerFailure(error)
                val why = when {
                    PlaybackHelper.isTranscodeRequired(error) -> "server requires a transcode"
                    containerFailure -> "couldn't read the container, ${error.errorCodeName}"
                    else -> error.errorCodeName
                }
                android.util.Log.w(
                    "PlaybackFragment",
                    "direct play failed ($why); falling back to the server",
                    error,
                )
                // Paused stays paused (a video reopened after the
                // screensaver fails here, before anyone pressed play); the
                // display-switch hold is no pause of the user's.
                startPaused = pausedByUser()
                viewModel.fallbackFromDirectPlay(pos, containerFailure)
                return
            }
            // Surface ExoPlayer's actual error to the user instead
            // of the silent failure that produced the "audio file
            // not playable" report. Code + message together pin
            // down whether it's a network/auth issue, a decoder
            // miss, or a malformed source. See
            // https://developer.android.com/reference/androidx/media3/common/PlaybackException
            // for the error code constants. For HTTP/HLS sources
            // include the failing URL so the user (or a tunnel
            // log) can identify which request died — with the
            // ?token= credential stripped before it hits the screen.
            val cause = error.cause
            val urlPart = if (cause is androidx.media3.datasource.HttpDataSource.HttpDataSourceException) {
                "\n${PlaybackHelper.sanitizeUriForDisplay(cause.dataSpec.uri)}"
            } else ""
            val msg = if (PlaybackHelper.isNoConnection(error)) {
                PlaybackViewModel.NO_CONNECTION_SENTINEL
            } else {
                getString(R.string.playback_error_detail, error.errorCodeName, error.message.toString(), urlPart)
            }
            // A stopped remux/transcode dies as a playlist/segment 403/404 —
            // usually before the playback.stop event, or instead of it when
            // the SSE stream was down. The player pausing has already paused
            // the heartbeat, so its 403 PLAYBACK_STOPPED backstop would never
            // fire: send one 'playing' beat now and, if the server refuses
            // it, show the stop (or other refusal) message, not a raw error.
            val tracker = progressTracker
            if (currentSource is PlaybackSource.Hls && tracker != null &&
                PlaybackHelper.isStoppedStreamStatus(error)
            ) {
                viewLifecycleOwner.lifecycleScope.launch {
                    val refusal = tracker.probeRefusal()
                    when {
                        refusal != null -> stopForRefusedPlayback(refusal)
                        // The SSE stop may have landed during the probe.
                        !playbackRefused -> showErrorDialog(msg)
                    }
                }
                return
            }
            showErrorDialog(msg)
        }
    }

    /** Run, hold or pause the progress heartbeat for [exo] as it now stands
     *  (see ProgressTracker.heartbeatFor). */
    private fun followHeartbeat(exo: ExoPlayer, isPlaying: Boolean = exo.isPlaying) {
        val itemId = arguments?.getString(ARG_ITEM_ID) ?: return
        val heartbeat = ProgressTracker.heartbeatFor(isPlaying, exo.playWhenReady, exo.playbackState, heldForFrameRate)
        progressTracker?.follow(heartbeat, itemId, viewModel.hlsOffsetMs)
    }

    /**
     * Keep the controls' auto-hide in step with the player. The glue turns
     * it on and off from the adapter's isPlaying, but the adapter only tells
     * the glue when play/pause or the playback state changes, while its
     * isPlaying also counts a playback suppression (another app holding the
     * audio a moment): one lifting later went unnoticed, and the controls
     * stayed up over the picture for the rest of the video. And once turned
     * on, the fade only starts when the player's view has focus, which on
     * some TVs (the Hisense) it doesn't at the start. So: tell the glue again
     * when its auto-hide disagrees with the adapter, then restart the fade
     * of controls that are up over playback. Music and books fade the same
     * way, down to their cover (bindAudioBackdrop), and with the controls
     * down LEFT / RIGHT skip through them (onActivityKeyEvent).
     *
     * The restart is tickle(), which re-arms the fade for the theme's
     * playbackControlsAutoHideTickleTimeout (5 s, themes.xml) whatever has
     * focus. Leanback 1.0.0's default for it is 0, and then tickle() only
     * CANCELS the fade: this call undid the one the glue had just started
     * (Play from pause, a start with no key pressed, Up Next's next
     * episode), and the controls stayed up over the picture for good.
     *
     * Not from the player's own isPlaying: that is false during a rebuffer,
     * and turning auto-hide off brings the controls up.
     */
    private fun syncControlsAutoHide() {
        val exo = player ?: return
        val adapter = glue?.playerAdapter ?: return
        if (isControlsOverlayAutoHideEnabled != adapter.isPlaying) {
            adapter.callback?.onPlayStateChanged(adapter)
        }
        if (exo.isPlaying && isResumed && isControlsOverlayVisible && isControlsOverlayAutoHideEnabled) {
            // Nothing in the player focused (the Hisense, at the start): the
            // fade below runs all the same, and then nothing took OK to bring
            // the controls back, leanback's only key interceptor being on the
            // controls' own grid. Focus goes there first, as after a Skip or
            // Up Next card (restoreFocusFromOverlay). Never away from those
            // cards: they are in this view, so it has focus while they do.
            if (view?.hasFocus() == false) focusControlsDock()
            tickle()
        }
    }

    /** The selected video track's frame rate, or null when unknown. */
    private fun selectedVideoFrameRate(tracks: androidx.media3.common.Tracks): Float? {
        for (group in tracks.groups) {
            if (group.type != C.TRACK_TYPE_VIDEO) continue
            for (i in 0 until group.length) {
                if (!group.isTrackSelected(i)) continue
                val fps = group.getTrackFormat(i).frameRate
                if (fps > 0f) return fps
            }
        }
        return null
    }

    /**
     * Switch the display to a refresh rate that shows video at [fps] evenly
     * (see FrameRateSwitcher), once per player screen. When the switch
     * blanks the TV, playback that hasn't started yet holds until the display
     * is back: the first seconds (and their sound, through a receiver) went
     * missing in the resync. Playback already under way just carries on.
     *
     * The video's own rate, whatever speed it is watched at: another speed
     * would mean another blank screen at every change of it, and few TVs have
     * a mode for 24 × 1.25.
     */
    private fun matchFrameRate(fps: Float?) {
        if (frameRateMatched || fps == null || fps <= 0f) return
        val exo = player ?: return
        val switcher = frameRates() ?: return
        frameRateMatched = true
        if (!matchFrameRateEnabled) {
            switcher.releaseNow()
            return
        }
        // Android 12+: the surface's own frame-rate vote decides, and Media3's
        // seamless-only vote on the same surface would replace it.
        if (android.os.Build.VERSION.SDK_INT >= android.os.Build.VERSION_CODES.S) {
            exo.videoChangeFrameRateStrategy = C.VIDEO_CHANGE_FRAME_RATE_STRATEGY_OFF
        }
        val holdable = !exo.isPlaying && exo.playWhenReady
        val waits = switcher.match(fps, surfaceView?.holder) {
            // Not if anything else started or paused it meanwhile: the user
            // (keys, on-screen controls), or a system panel over the player
            // (onPause). Each ends the hold.
            if (!heldForFrameRate) return@match
            heldForFrameRate = false
            if (player === exo && !playbackRefused) exo.playWhenReady = true
        }
        if (waits && holdable) {
            heldForFrameRate = true
            exo.playWhenReady = false
        }
    }

    /** The player screen is done with the display: back to its default mode,
     *  after a moment when moving on to the next episode (which may keep it;
     *  FrameRateSwitcher.release). */
    private fun releaseFrameRate() {
        heldForFrameRate = false
        if (!frameRateMatched) return
        frameRateMatched = false
        frameRates()?.release(nextComing = navigatedToNext)
    }

    private fun frameRates(): FrameRateSwitcher? =
        (activity as? tv.onscreen.android.ui.MainActivity)?.frameRates

    /** Load [source] into the player, at its own start, or at [atMs] (player
     *  time) instead: a re-attach of the same source keeps its place, with the
     *  one seek. */
    private fun playSource(source: PlaybackSource, atMs: Long? = null) {
        val exo = player ?: return
        errorShownForSource = false
        loadedDecoding = speedSink?.decodeAll == true
        // A server session scrubs through the positions-only provider until
        // (unless) its trickplay loads: with none, Leanback seeks at every
        // step and a resumed session re-issued itself mid-scrub (see
        // SeekPositionsProvider). Direct play keeps Leanback's per-step seek,
        // which shows the frame under the bar as the user scrubs.
        if (glue?.seekProvider !is TrickplaySeekProvider) {
            glue?.seekProvider = if (source is PlaybackSource.Hls) seekPositions else null
        }
        // Paused only when [startPaused] asks (reopened after the screensaver,
        // or a fallback for a paused direct play): it shows the frame it
        // stopped on, and the play control starts it.
        val play = !startPaused
        startPaused = false
        startPausedForStop = false
        when (source) {
            is PlaybackSource.DirectPlay -> {
                // Container subtitle tracks come from ExoPlayer's own
                // extractor; side-load only the EXTERNAL files (OpenSubtitles
                // downloads), which live server-side, not in the container.
                // Direct play goes through DefaultMediaSourceFactory, which —
                // unlike the hand-built HlsMediaSource below — honours
                // subtitleConfigurations. An optimized version (v2.6) carries
                // no subtitle tracks of its own: every one is side-loaded,
                // as on a server session.
                val externalSubs = subtitleConfigurations(
                    viewModel.uiState.value.subtitleSources.filter {
                        source.optimized || it.embeddedIndex == null
                    },
                )
                exo.setMediaItem(
                    MediaItem.Builder()
                        .setUri(Uri.parse(source.url))
                        .setSubtitleConfigurations(externalSubs)
                        .build(),
                )
                exo.prepare()
                val startMs = atMs ?: source.startMs
                if (startMs > 0) exo.seekTo(startMs)
                exo.playWhenReady = play
            }
            is PlaybackSource.Hls -> {
                // playlistUrl is clean (see StreamTokenVault); the resolver puts
                // the playlist's `?token=` back on the wire. Segment/variant
                // URIs carry their own server-embedded token and pass through.
                // Timeouts and warm-up retries: see TranscodeHls.
                val factory = tv.onscreen.android.playback.StreamTokenVault.resolverFactory(
                    tv.onscreen.android.playback.TranscodeHls.httpFactory(),
                    tv.onscreen.android.playback.TranscodeHls.USER_AGENT,
                )
                // The item pins a start at 0 to the playlist's head (see
                // TranscodeHls.mediaItem).
                val hlsSource = HlsMediaSource.Factory(factory)
                    .setLoadErrorHandlingPolicy(tv.onscreen.android.playback.TranscodeHls.errorPolicy())
                    .createMediaSource(tv.onscreen.android.playback.TranscodeHls.mediaItem(source.playlistUrl))
                // Side-load the subtitle tracks. A server HLS session carries
                // NO text streams (it maps only video + one audio; subtitles
                // are emitted as separate .vtt files), so without this the
                // track selector has nothing to select and the subtitle
                // picker is inert on every transcode / remux path.
                //
                // Merged explicitly rather than via
                // MediaItem.setSubtitleConfigurations: only
                // DefaultMediaSourceFactory honours that field, and we build
                // the HlsMediaSource directly — HlsMediaSource.createMediaSource
                // ignores subtitleConfigurations entirely, so setting it there
                // would silently do nothing.
                // Re-base cue timestamps for a resumed session: the server's
                // cached VTT is absolute content time, but this HLS timeline
                // starts at zero at the resume point — unshifted, the cues
                // shown were from hlsOffsetMs EARLIER in the film.
                val vttOffset = viewModel.hlsOffsetMs
                val subFactory = if (vttOffset > 0) {
                    androidx.media3.datasource.DataSource.Factory {
                        ShiftedVttDataSource(factory.createDataSource(), vttOffset)
                    }
                } else {
                    factory
                }
                // SingleSampleMediaSource is deprecated in Media3 (it hands the
                // text renderer raw WebVTT); the player keeps render-time
                // decoding on for it. See subtitleRenderersFactory.
                //
                // Eight tries, not Media3's three: the server extracts an
                // embedded subtitle from the whole file on its first request
                // (25–60 s for a 4K remux, longer queued behind another), and
                // a try that times out doesn't stop it, so a later one finds
                // it cached. Three ran out on a large remux (the Hisense).
                val mainHandler = android.os.Handler(android.os.Looper.getMainLooper())
                @Suppress("DEPRECATION")
                val subtitleSources = subtitleConfigurations().map { cfg ->
                    androidx.media3.exoplayer.source.SingleSampleMediaSource
                        .Factory(subFactory)
                        .setTreatLoadErrorsAsEndOfStream(true)
                        .setLoadErrorHandlingPolicy(
                            androidx.media3.exoplayer.upstream.DefaultLoadErrorHandlingPolicy(SUBTITLE_LOAD_TRIES),
                        )
                        .createMediaSource(cfg, C.TIME_UNSET)
                        .apply { addEventListener(mainHandler, SideLoadFailureListener(this@PlaybackFragment, cfg.id)) }
                }
                val mediaSource = if (subtitleSources.isEmpty()) {
                    hlsSource
                } else {
                    androidx.media3.exoplayer.source.MergingMediaSource(
                        hlsSource,
                        *subtitleSources.toTypedArray(),
                    )
                }
                exo.setMediaSource(mediaSource)
                exo.prepare()
                // Start where the view model worked out (initialSeekMs): on
                // the requested content position inside the stream, not the
                // keyframe the session opened on (or 0:00 of a stream that
                // covers the whole file), and past seg 0's silent head after
                // a mid-stream AC3 → AAC start. A start at 0 is the stream's
                // head only through the item's live target offset
                // (TranscodeHls.mediaItem): until its ENDLIST the playlist is
                // live, and a seek to 0 before it loads counts as "the
                // default position", which is otherwise near the live edge.
                exo.seekTo(atMs ?: source.initialSeekMs)
                exo.playWhenReady = play
            }
        }
    }

    /**
     * Says so when the side-loaded subtitle [trackId] gives up loading: Media3
     * reports a load error that ends the tries (wasCanceled), then plays on
     * with the track empty, so a picked subtitle just never showed. A
     * side-load only starts loading while its track is selected, so it was
     * one the viewer picked (or their saved preference did). Holds the
     * fragment weakly: the media source lives as long as the player, which
     * can outlive the screen.
     */
    @UnstableApi
    private class SideLoadFailureListener(
        fragment: PlaybackFragment,
        private val trackId: String?,
    ) : MediaSourceEventListener {
        private val fragment = java.lang.ref.WeakReference(fragment)

        override fun onLoadError(
            windowIndex: Int,
            mediaPeriodId: MediaSource.MediaPeriodId?,
            loadEventInfo: LoadEventInfo,
            mediaLoadData: MediaLoadData,
            error: java.io.IOException,
            wasCanceled: Boolean,
        ) {
            if (wasCanceled) fragment.get()?.onSubtitleUnavailable(trackId)
        }
    }

    /** The side-loaded subtitle [trackId] gave up loading
     *  ([SideLoadFailureListener]). Said only while it is still the one
     *  selected: turning a track off doesn't stop its load, which keeps
     *  trying (a minute and more on a large remux), and the message then
     *  came long after the viewer had moved on to another track or to Off. */
    private fun onSubtitleUnavailable(trackId: String?) {
        if (!isAdded) return
        if (trackId != null && sideLoadedTextGroup(trackId)?.isSelected != true) return
        Toast.makeText(requireContext(), R.string.subtitles_unavailable, Toast.LENGTH_LONG).show()
    }

    /**
     * ExoPlayer side-load configs for the item's embedded subtitle streams,
     * served as WebVTT by the server's `/media/subtitles/{fileId}/{index}`
     * endpoint. Applied to HLS sources, where the session itself carries no
     * text tracks; direct play leaves them off because ExoPlayer extracts the
     * container's own subtitle streams and side-loading would duplicate every
     * track in the picker.
     */
    private fun subtitleConfigurations(
        sources: List<SubtitleTrackSource> = viewModel.uiState.value.subtitleSources,
    ): List<MediaItem.SubtitleConfiguration> =
        sources.map { s ->
            MediaItem.SubtitleConfiguration.Builder(Uri.parse(s.url))
                .setMimeType(androidx.media3.common.MimeTypes.TEXT_VTT)
                .setLanguage(s.language.ifBlank { null })
                .setLabel(s.label.resolve(requireContext()))
                // The id survives into the TrackGroup's Format, letting the
                // picker select THIS track rather than "any track with the
                // same language" — same-language duplicates (SDH + full,
                // forced + full) were unreachable before.
                .setId(s.trackId)
                .setSelectionFlags(if (s.forced) C.SELECTION_FLAG_FORCED else 0)
                .build()
        }

    private fun refreshSecondaryActions() {
        // Gate each secondary button on whether the data behind it is
        // meaningful. Permissive on Audio + Subtitle to match Plex /
        // Jellyfin / Emby UX:
        //
        // - Audio: any track (>= 1). Showing "1 of 1" lets the viewer
        //   confirm what they're listening to without leaving playback.
        //   (Previous `> 1` gate hid the button on files with a single
        //   audio track, which is most modern movies — surprising for
        //   users who came from another player.)
        // - Subtitles: video only (music and books have nothing to
        //   caption). With BuildConfig.ONLINE_SUBTITLE_SEARCH (googletv)
        //   always shown: even when the file has zero subtitle tracks the
        //   picker still offers "Off" and "Find more online…"
        //   (OpenSubtitles search), a surface a user expects to reach from
        //   playback regardless of what the file ships with. Without it
        //   (the Fire TV build; see the flavor comment in
        //   app/build.gradle.kts) the picker has no "Find more online…",
        //   so the button shows only when the item has a track to pick: a
        //   picker holding nothing but "Off" would look broken.
        // - Chapters: ≥ 2 (single chapter == the whole movie, useless).
        // - Night mode: a video with sound (NightMode).
        // - Speed: audiobooks and their chapter files, and video unless its
        //   sound can only go out as it is (syncSpeedWithAudio). Music stays
        //   at 1×.
        //
        // After mutating the adapter, ask the host to re-bind the
        // controls row — Leanback's ControlBarPresenter is usually
        // observe-the-adapter-and-update, but mid-lifecycle adapter
        // mutations (we clear+re-add on each state emit) have been
        // observed to not always refresh the rendered buttons. The
        // notifyPlaybackRowChanged() call costs ~nothing and turns
        // a flaky "buttons missing after a state re-emit" into a
        // deterministic redraw.
        val sa = subtitleAction ?: return
        val aa = audioAction ?: return
        val ca = chaptersAction ?: return
        val sp = speedAction ?: return
        val na = nightAction ?: return
        val secondary = (glue?.controlsRow as? PlaybackControlsRow)?.secondaryActionsAdapter as? ArrayObjectAdapter
            ?: return
        secondary.clear()
        if (audioStreams.isNotEmpty()) secondary.add(aa)
        // googletv: "Off" + "Find more online…" are always there; firetv:
        // only when there is a track (subtitleStreams and the view model's
        // subtitleSources are already current for this emission).
        if (!isAudioItem() && (BuildConfig.ONLINE_SUBTITLE_SEARCH || subtitleRows().isNotEmpty())) {
            secondary.add(sa)
        }
        if (chapters.size >= 2) secondary.add(ca)
        if (NightMode.offered(currentItemType, currentFile)) {
            showNightMode()
            secondary.add(na)
        }
        val videoSpeed = VideoSpeed.appliesTo(currentItemType, currentFile) && trackTakesSpeed
        if (AudiobookSpeed.hasSpeed(currentItemType) || videoSpeed) secondary.add(sp)

        // Force a row re-bind so a stale ControlBarPresenter view
        // doesn't keep showing the pre-refresh button set.
        glue?.host?.notifyPlaybackRowChanged()
    }

    /** Seek by [deltaMs] from the current position, clamped to the
     *  player's known duration. Used by the primary Rewind /
     *  FastForward actions and by the corresponding remote media
     *  keys, which dispatch through onActionClicked → onActionClicked
     *  → here once the actions exist on the controls row. */
    private fun seekRelative(deltaMs: Long) {
        val exo = player ?: return
        val offset = viewModel.hlsOffsetMs
        val rawTarget = exo.currentPosition + deltaMs
        // Rewinding past the head of a resumed session: the earlier content
        // is not in this session's window at all, so seekTo could only clamp
        // to the resume point — "rewind" appeared to do nothing at the exact
        // moment a user wants it (they resumed too far in). Re-issue the
        // session at the content target instead. With the overlay hidden,
        // these keys are the only seek affordance.
        if (rawTarget < 0 && offset > 0) {
            viewModel.reissueAt((offset + rawTarget).coerceAtLeast(0L))
            return
        }
        val target = rawTarget.coerceAtLeast(0L)
        val dur = exo.duration
        val clamped = if (dur > 0 && dur != Long.MAX_VALUE && target > dur) dur else target
        exo.seekTo(clamped)
    }

    /** Toggle the player between playing and paused. Driven by the
     *  hardware-media-key handler installed in onViewCreated. */
    private fun togglePlayPause() {
        val exo = player ?: return
        heldForFrameRate = false
        if (exo.isPlaying) exo.pause() else playFromKey(exo)
    }

    /** The remote's Play: after an error, the transport bar's Play (see
     *  PlaybackHelper.playFromKey). Only once the error was shown for the
     *  current source: an IDLE direct play with an error and no dialog is a
     *  fallback transcode still starting, and preparing the failed source
     *  again would race it. Never once the server refused playback, which
     *  that would load again. */
    private fun playFromKey(exo: Player) {
        PlaybackHelper.playFromKey(exo, glue?.playerAdapter?.takeUnless { playbackRefused || !errorShownForSource })
    }

    /**
     * Activity-level key dispatch for D-pad LEFT / RIGHT during
     * playback. Routed through KeyEventHandler (intercepted in
     * MainActivity.dispatchKeyEvent) so we run before Leanback's
     * focus-search consumes the keys for transport-button
     * navigation.
     *
     * Gated on [isControlsOverlayVisible]: when the overlay is up
     * the user is interacting with the transport row, so we let
     * Leanback handle LEFT/RIGHT to move focus between Rewind /
     * PlayPause / FastForward. When the overlay is hidden the
     * surface is the active surface and TV-PC requires LEFT/RIGHT
     * to seek directly — so we step the player ±SKIP_BACK_MS /
     * SKIP_FORWARD_MS without invoking the overlay.
     */
    override fun onActivityKeyEvent(event: KeyEvent): Boolean {
        if (event.action != KeyEvent.ACTION_DOWN) return false
        // Hardware media keys work regardless of which overlay has focus —
        // that's their contract on every TV platform.
        when (event.keyCode) {
            KeyEvent.KEYCODE_MEDIA_PLAY_PAUSE -> { togglePlayPause(); return true }
            KeyEvent.KEYCODE_MEDIA_PLAY -> { heldForFrameRate = false; player?.let(::playFromKey); return true }
            KeyEvent.KEYCODE_MEDIA_PAUSE -> { heldForFrameRate = false; player?.pause(); return true }
            KeyEvent.KEYCODE_MEDIA_STOP -> { heldForFrameRate = false; player?.pause(); return true }
            KeyEvent.KEYCODE_MEDIA_FAST_FORWARD -> { seekRelative(SKIP_FORWARD_MS); return true }
            KeyEvent.KEYCODE_MEDIA_REWIND -> { seekRelative(-SKIP_BACK_MS); return true }
            // Track skip for music, chapter skip for a multi-file book (the
            // NEXT/PREV keys on most remotes). NEXT advances to the resolved
            // next sibling; PREVIOUS restarts the current track (no
            // previous-sibling resolver yet), through the transport bar's
            // content-time seek: the raw player's 0 is a resumed session's
            // resume point, and 0:00 before its window re-issues it there.
            KeyEvent.KEYCODE_MEDIA_NEXT -> { nextEpisode?.let { goToNextEpisode(it) }; return true }
            KeyEvent.KEYCODE_MEDIA_PREVIOUS -> { if (player != null) glue?.playerAdapter?.seekTo(0L); return true }
        }
        if (isControlsOverlayVisible) return false
        // The Skip (intro/credits) and Up Next overlays own focus while visible but
        // are NOT the controls overlay, so without this LEFT/RIGHT would seek the
        // video instead of moving between their buttons — RIGHT off "Play Now" would
        // scrub +30s and "Cancel" was unreachable. Let Leanback's focus search have
        // the keys whenever one of those overlays is up.
        if (skipMarkerOverlay?.visibility == View.VISIBLE) return false
        if (upNextOverlay?.visibility == View.VISIBLE) return false
        return when (event.keyCode) {
            KeyEvent.KEYCODE_DPAD_LEFT -> { seekRelative(-SKIP_BACK_MS); true }
            KeyEvent.KEYCODE_DPAD_RIGHT -> { seekRelative(SKIP_FORWARD_MS); true }
            else -> false
        }
    }

    /** Build the ExoPlayer with a buffer profile chosen by the
     *  device's available RAM, and Media3 1.3.1's start thresholds
     *  (see BufferProfile). */
    private fun buildExoPlayer(): ExoPlayer {
        val ctx = requireContext()
        // Same stack ExoPlayer.Builder builds by default (DefaultMediaSourceFactory
        // over DefaultDataSource over DefaultHttpDataSource), wrapped in the
        // StreamTokenVault resolver: direct-play MediaItems carry CLEAN urls so
        // the token never reaches the MediaSession this player is parked in for
        // background audio, and the resolver re-attaches `?token=` per request.
        // Covers the service's auto-advance setMediaItem too, since the service
        // drives this same player instance.
        val dsFactory = tv.onscreen.android.playback.StreamTokenVault.resolverFactory(
            androidx.media3.datasource.DefaultDataSource.Factory(ctx, DefaultHttpDataSource.Factory()),
        )
        val builder = ExoPlayer.Builder(ctx)
            .withoutStuckDetection()
            .withBufferProfile(ctx)
            .setRenderersFactory(subtitleRenderersFactory(ctx))
            .setMediaSourceFactory(
                androidx.media3.exoplayer.source.DefaultMediaSourceFactory(dsFactory),
            )
        return builder.build().apply {
            // Debug builds: Media3's stock event log (track groups, selection
            // changes, load errors) — the only practical way to diagnose
            // silent side-load failures on a physical device over adb.
            if (tv.onscreen.android.BuildConfig.DEBUG) {
                addAnalyticsListener(androidx.media3.exoplayer.util.EventLogger())
            }
            // Declare the usage and let Media3 manage audio focus. Without
            // this the fragment player never REQUESTED focus, so other
            // apps' audio kept playing underneath, and nothing paused us
            // when another app took the output.
            setAudioAttributes(
                androidx.media3.common.AudioAttributes.Builder()
                    .setUsage(C.USAGE_MEDIA)
                    .setContentType(C.AUDIO_CONTENT_TYPE_MOVIE)
                    .build(),
                /* handleAudioFocus= */ true,
            )
        }
    }

    /**
     * The renderers ExoPlayer.Builder builds by default, with two changes: an
     * audio output that can be sped up ([SpeedAudioSink]), and render-time
     * ("legacy") subtitle decoding kept on in the text renderer, for the HLS
     * side-loads in playSource. Those are SingleSampleMediaSources, which pass
     * the renderer the raw WebVTT file; since Media3 1.4 the renderer takes
     * only subtitles parsed during extraction unless this is on, and fails
     * playback as soon as such a track is selected. Tracks parsed during
     * extraction (the container's own, and direct play's side-loads through
     * DefaultMediaSourceFactory) take the new path either way.
     *
     * Not swapped for the ProgressiveMediaSource that DefaultMediaSourceFactory
     * builds for a side-load now: its lazy loading is internal to Media3, so a
     * hand-built one makes the HLS source wait on every VTT download before it
     * prepares, and fails the whole source when one fails. A
     * SingleSampleMediaSource prepares at once, and
     * setTreatLoadErrorsAsEndOfStream turns a failed VTT into an empty track.
     * Media3 has deprecated both it and this switch; they go together when it
     * removes them.
     */
    @Suppress("DEPRECATION")
    @androidx.annotation.OptIn(androidx.media3.common.util.ExperimentalApi::class)
    private fun subtitleRenderersFactory(ctx: android.content.Context): androidx.media3.exoplayer.RenderersFactory =
        object : androidx.media3.exoplayer.DefaultRenderersFactory(ctx) {
            override fun buildAudioSink(
                context: android.content.Context,
                enableFloatOutput: Boolean,
                enableAudioOutputPlaybackParams: Boolean,
            ): androidx.media3.exoplayer.audio.AudioSink? =
                super.buildAudioSink(context, enableFloatOutput, enableAudioOutputPlaybackParams)
                    ?.let { SpeedAudioSink(it, SpeedAudioSink.deviceDecodes(context)) }
                    ?.also { speedSink = it }

            override fun buildTextRenderers(
                context: android.content.Context,
                output: androidx.media3.exoplayer.text.TextOutput,
                outputLooper: android.os.Looper,
                extensionRendererMode: Int,
                out: ArrayList<androidx.media3.exoplayer.Renderer>,
            ) {
                super.buildTextRenderers(context, output, outputLooper, extensionRendererMode, out)
                out.filterIsInstance<androidx.media3.exoplayer.text.TextRenderer>()
                    .forEach { it.experimentalSetLegacyDecodingEnabled(true) }
            }
        }

    private fun showSpeedPicker() {
        val book = AudiobookSpeed.hasSpeed(currentItemType)
        val presets = if (book) AudiobookSpeed.PRESETS else VideoSpeed.PRESETS
        val labels = presets.map { AudiobookSpeed.label(it) }.toTypedArray()
        // Check the current speed so the user can see what's active (was a plain
        // setItems list with no indication of the current selection). -1 (none
        // checked) when the book is at a speed set elsewhere between presets.
        val checked = if (book) AudiobookSpeed.presetIndex(playbackSpeed) else VideoSpeed.presetIndex(playbackSpeed)
        AlertDialog.Builder(requireContext(), R.style.PlayerDialog)
            .setTitle(R.string.speed)
            .setSingleChoiceItems(labels, checked) { d, idx ->
                val chosen = presets[idx]
                if (!book) {
                    // The state it changes puts the player at it
                    // (applyVideoSpeed), now or with a new stream.
                    viewModel.setVideoSpeed(chosen, contentPositionMs())
                    d.dismiss()
                    return@setSingleChoiceItems
                }
                // Straight onto the live player — pitch is kept (Media3's
                // PlaybackParameters(speed) leaves pitch at 1). The same
                // instance goes to the background service on HOME / BACK, so
                // the speed goes with it. Then saved for the book.
                player?.setPlaybackSpeed(chosen)
                showSpeed(chosen)
                viewModel.setListeningRate(chosen)
                d.dismiss()
            }
            .show()
            .trackOpen()
    }

    /**
     * Night mode on or off, its row for On saying what it does. The checked
     * row is what is playing: Off while the server can't filter this video,
     * even with the choice remembered as on.
     */
    private fun showNightModePicker() {
        val on = android.text.SpannableStringBuilder(getString(R.string.setting_on))
        val hintStart = on.append('\n').length
        on.append(getString(R.string.night_mode_hint))
            .setSpan(android.text.style.RelativeSizeSpan(0.8f), hintStart, on.length, 0)
        AlertDialog.Builder(requireContext(), R.style.PlayerDialog)
            .setTitle(R.string.night_mode)
            .setSingleChoiceItems(arrayOf<CharSequence>(getString(R.string.setting_off), on), if (nightModePlays) 1 else 0) { d, idx ->
                d.dismiss()
                viewModel.setNightMode(
                    on = idx == 1,
                    audioOrdinal = audioOrdinalPlaying(),
                    burnSubtitleIndex = SubtitleCarry.burnFor(
                        shownTextTrack(), subtitleStreams, viewModel.uiState.value.subtitleSources,
                    ),
                    contentPositionMs = { if (player == null) null else contentPositionMs() },
                )
            }
            .show()
            .trackOpen()
    }

    /** The stream playing has its sound filtered for night mode. */
    private val nightModePlays: Boolean
        get() = (viewModel.uiState.value.source as? PlaybackSource.Hls)?.nightMode == true

    /** Reflect [nightModePlays] in the action's icon and label. */
    private fun showNightMode() {
        val on = nightModePlays
        val state = getString(if (on) R.string.setting_on else R.string.setting_off)
        nightAction?.apply {
            label1 = "${getString(R.string.night_mode)} · $state"
            icon = androidx.core.content.ContextCompat.getDrawable(
                requireContext(), if (on) R.drawable.ic_night_mode_on else R.drawable.ic_night_mode,
            )
        }
    }

    /** Where the player is in the title (content time), from the source it is
     *  reading. */
    private fun contentPositionMs(): Long =
        (player?.currentPosition ?: 0L) + ((currentSource as? PlaybackSource.Hls)?.offsetMs ?: 0L)

    /** Paused, and not just held for the display to switch modes. */
    private fun pausedByUser(): Boolean = player?.playWhenReady == false && !heldForFrameRate

    /**
     * Play the video at [speed] (pitch kept, as for a book). At any speed but
     * 1× surround sound has to be decoded here instead of going to the
     * receiver as it is (SpeedAudioSink), and at 1× it goes there again: the
     * source loads again where it is when that changes how its sound goes out.
     */
    private fun applyVideoSpeed(speed: Float) {
        val exo = player ?: return
        showSpeed(speed)
        speedSink?.decodeAll = !AudiobookSpeed.same(speed, VideoSpeed.NORMAL)
        syncSpeedWithAudio()
        if (!AudiobookSpeed.same(exo.playbackParameters.speed, speed)) exo.setPlaybackSpeed(speed)
    }

    /**
     * Bring the sound playing in line with the speed: load the source again
     * when its tracks were selected for the other way out, and take the speed
     * button (and any speed) away while the track can only go out as it is.
     */
    private fun syncSpeedWithAudio() {
        val exo = player ?: return
        val sink = speedSink ?: return
        val source = currentSource ?: return
        // Between sources; the new one's tracks bring this back.
        if (exo.currentTracks.isEmpty || !VideoSpeed.appliesTo(currentItemType, currentFile)) return
        val format = exo.currentTracks.groups
            .firstOrNull { it.type == C.TRACK_TYPE_AUDIO && it.isSelected }
            ?.let { group -> (0 until group.length).firstOrNull(group::isTrackSelected)?.let(group::getTrackFormat) }
        val takesSpeed = sink.canChangeSpeed(format)
        if (takesSpeed != trackTakesSpeed) {
            trackTakesSpeed = takesSpeed
            refreshSecondaryActions()
        }
        if (!takesSpeed) {
            if (!AudiobookSpeed.same(playbackSpeed, VideoSpeed.NORMAL)) {
                viewModel.setVideoSpeed(VideoSpeed.NORMAL, contentPositionMs())
            }
            return
        }
        // Not a player that stopped or finished: that would start it again.
        val live = exo.playbackState == Player.STATE_READY || exo.playbackState == Player.STATE_BUFFERING
        if (live && sink.decodeAll != loadedDecoding && sink.loadsForSpeed(format)) {
            startPaused = pausedByUser()
            // The player ranks tracks by how they play, so it could open on
            // another one now.
            if (source is PlaybackSource.DirectPlay && !source.optimized) pendingAudioOrdinal = audioOrdinalPlaying()
            playSource(source, atMs = exo.currentPosition)
            if (!AudiobookSpeed.same(exo.playbackParameters.speed, playbackSpeed)) exo.setPlaybackSpeed(playbackSpeed)
        }
    }

    /**
     * Put the player at the right speed for the item on screen: an audiobook
     * (or a chapter of one) at the book's saved speed once the ViewModel has
     * it, anything else at 1× (a video's speed is applyVideoSpeed's). The
     * player can be one reclaimed from the background service, so it may
     * already be at a book's speed — which is right for that book and wrong
     * for anything else. Until the lookup returns, a book keeps whatever the
     * player is at.
     */
    private fun applyListeningSpeed(rate: Float?) {
        // A book's saved speed can arrive after HOME handed the player over:
        // it still belongs on that player, or the book plays on at 1x.
        val exo = player ?: parkedPlayerOfThisItem() ?: return
        val current = exo.playbackParameters.speed
        val target = when {
            !AudiobookSpeed.hasSpeed(currentItemType) -> AudiobookSpeed.NORMAL
            rate != null -> rate
            else -> current
        }
        if (!AudiobookSpeed.same(current, target)) exo.setPlaybackSpeed(target)
        showSpeed(target)
    }

    /** Reflect [speed] in the picker's checkmark and the action's label. */
    private fun showSpeed(speed: Float) {
        playbackSpeed = speed
        speedAction?.label1 = getString(R.string.speed_label, AudiobookSpeed.label(speed))
    }

    /**
     * The overlay's title as a clear logo (v2.6), for a movie that has one:
     * an image above the title text, which is hidden once the logo has
     * loaded (and stays when it fails or there is none). The logo carries
     * the title as its content description. Posted: the presenter sets the
     * title's visibility from its text after this bind returns, and a cached
     * logo can load before that.
     */
    private fun bindPlayerLogo(vh: androidx.leanback.widget.AbstractDetailsDescriptionPresenter.ViewHolder) {
        val column = vh.view as? ViewGroup ?: return
        var logoView = column.findViewWithTag<ImageView>(PLAYER_LOGO_TAG)
        val item = currentItem
        val path = item?.let { tv.onscreen.android.ui.detail.DetailMeta.logoPath(it) }
        if (path == null || serverUrl.isEmpty()) {
            logoView?.visibility = View.GONE
            return
        }
        if (logoView == null) {
            val ctx = column.context
            val dp = ctx.resources.displayMetrics.density
            logoView = ImageView(ctx).apply {
                tag = PLAYER_LOGO_TAG
                adjustViewBounds = true
                scaleType = ImageView.ScaleType.FIT_START
                maxHeight = (96 * dp).toInt()
                maxWidth = (420 * dp).toInt()
                visibility = View.GONE
            }
            column.addView(
                logoView, 0,
                ViewGroup.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT),
            )
        }
        val logo = logoView
        logo.contentDescription = item.title
        logo.load(tv.onscreen.android.data.artworkOriginalUrl(serverUrl, path)) {
            listener(
                onSuccess = { _, _ ->
                    logo.post {
                        logo.visibility = View.VISIBLE
                        vh.title.visibility = View.GONE
                    }
                },
                onError = { _, _ -> logo.post { logo.visibility = View.GONE } },
            )
        }
    }

    private fun showChapterPicker() {
        if (chapters.isEmpty()) return
        val labels = chapters.mapIndexed { i, c ->
            val title = c.title.ifBlank { getString(R.string.chapter_n, i + 1) }
            "${i + 1}. $title · ${fmtTimecode(c.start_ms)}"
        }.toTypedArray()
        // v2.6: chapters with thumbnails list as frame + label rows. A
        // chapter without one (or a server that sends none) gets an empty
        // frame; with none at all the list stays text-only.
        val thumbs = chapters.map { PlaybackHelper.chapterThumbUrl(serverUrl, it.thumb_url) }
        val rows: android.widget.ListAdapter = if (thumbs.any { it != null }) {
            object : android.widget.ArrayAdapter<String>(requireContext(), R.layout.item_chapter_row, R.id.chapter_label, labels) {
                override fun getView(position: Int, convertView: View?, parent: ViewGroup): View {
                    val row = super.getView(position, convertView, parent)
                    val thumb = row.findViewById<ImageView>(R.id.chapter_thumb)
                    val url = thumbs[position]
                    if (url != null) {
                        thumb.load(url) {
                            placeholder(R.color.bg_elevated)
                            error(R.color.bg_elevated)
                        }
                    } else {
                        thumb.dispose()
                        thumb.setImageDrawable(null)
                    }
                    return row
                }
            }
        } else {
            android.widget.ArrayAdapter(requireContext(), android.R.layout.select_dialog_item, labels)
        }

        AlertDialog.Builder(requireContext(), R.style.PlayerDialog)
            .setTitle(R.string.chapters)
            .setAdapter(rows) { d, idx ->
                val target = chapters[idx].start_ms
                // Server stores chapter offsets in content-time; HLS
                // sessions need the player-time translation through
                // the captured offset.
                val playerMs = (target - viewModel.hlsOffsetMs).coerceAtLeast(0)
                player?.seekTo(playerMs)
                d.dismiss()
            }
            .show()
            .trackOpen()
    }

    private fun fmtTimecode(ms: Long): String {
        val s = ms / 1000
        val h = s / 3600
        val m = (s % 3600) / 60
        val sec = s % 60
        return if (h > 0) "%d:%02d:%02d".format(h, m, sec) else "%d:%02d".format(m, sec)
    }

    /** Register a shown dialog for teardown-time dismissal. See [openDialogs]. */
    private fun AlertDialog.trackOpen(): AlertDialog {
        openDialogs.add(this)
        setOnDismissListener { openDialogs.remove(this) }
        return this
    }

    private fun showAudioPicker() {
        if (audioStreams.isEmpty()) return
        val labels = audioStreams.mapIndexed { i, a ->
            val name = a.title.ifBlank { a.language.ifBlank { getString(R.string.track_n, a.index) } }
            val ch = if (a.channels > 0) " · " + getString(R.string.audio_channels, a.channels) else ""
            "${i + 1}. $name$ch"
        }.toTypedArray()

        // Mark the active track. activeAudioIndex is -1 on a direct play
        // until a pick: the player's own choice then, the preferred
        // language's track (else the first), so the dialog always has a
        // checked row.
        val checked = if (activeAudioIndex in audioStreams.indices) activeAudioIndex else playingAudioOrdinal()

        AlertDialog.Builder(requireContext(), R.style.PlayerDialog)
            .setTitle(R.string.audio)
            .setSingleChoiceItems(labels, checked) { d, idx ->
                d.dismiss()
                if (idx == activeAudioIndex) return@setSingleChoiceItems
                activeAudioIndex = idx
                applyAudioSelection(idx)
            }
            .show()
            .trackOpen()
    }

    /**
     * Apply an audio-track selection. Direct-play files have every
     * track present in the container so ExoPlayer's track selector
     * can swap by language without a network round-trip; transcoded
     * HLS sessions only carry the one audio the server picked at
     * start time, so a swap requires re-issuing the session with
     * the new audio_stream_index. The view model figures out the
     * source mode and routes accordingly.
     */
    private fun applyAudioSelection(idx: Int) {
        val stream = audioStreams.getOrNull(idx) ?: return
        val src = currentSource
        if (src is PlaybackSource.DirectPlay && src.optimized) {
            // An optimized version (v2.6) carries the default track only:
            // another one plays from the source, the way the server judged
            // it, started with that track. The first track is the default.
            if (idx != 0 && viewModel.playsOptimized) {
                viewModel.fallbackFromOptimized(player?.currentPosition ?: 0L, idx)
            }
            return
        }
        if (currentSource is PlaybackSource.Hls) {
            // Transcode path (HLS) — emits a single audio track per
            // session, so a swap requires re-issuing the session with
            // the new audio_stream_index.
            //
            // Send the RELATIVE audio-stream ordinal (the position within
            // audio_streams), NOT AudioStream.index. The API's `index` is the
            // ABSOLUTE ffprobe stream index, but the server feeds this value
            // straight to `-map 0:a:%d`, which counts audio streams only —
            // the two conventions are documented as distinct at
            // internal/transcode/ffmpeg.go:181. Because video occupies #0:0
            // they can never coincide for a video file, so passing the
            // absolute index selected the wrong track on multi-audio files
            // and mapped a nonexistent stream (killing the session) on
            // single-audio ones.
            val pos = player?.currentPosition ?: 0L
            viewModel.switchAudioStream(idx, pos)
        } else {
            // Direct play — pick the exact track by its ordinal (container
            // order matches audio_streams order). Selecting by language made
            // same-language duplicates (5.1 + stereo, commentary) unreachable.
            selectAudioByOrdinal(idx)
        }
    }

    /** One selectable subtitle row: either a container track ExoPlayer
     *  extracted itself (direct play — addressed by its ordinal among
     *  non-side-loaded text groups) or a side-loaded VTT (addressed by the
     *  format id stamped in subtitleConfigurations). */
    private data class SubtitleRow(
        val label: String,
        val trackId: String?,      // side-load format id, null = container track
        val containerOrdinal: Int, // ordinal among container text groups, -1 = side-load
        /** Server session: an image-based stream (absolute index), played
         *  as its OCR'd text version ([trackId], when it has one) or burned
         *  in (PlaybackViewModel.pickImageSubtitle). */
        val imageStreamIndex: Int? = null,
    )

    private fun subtitleRows(): List<SubtitleRow> {
        val ctx = requireContext()
        val sources = viewModel.uiState.value.subtitleSources
        val sideLoadsAll = viewModel.uiState.value.source?.sideLoadsAllSubtitles == true
        // Side-loads carry their picker label (SubtitleLabel) already.
        return if (sideLoadsAll) {
            // Every renderable track is a side-load (the session playlist,
            // or an optimized version's MP4, carries no text streams).
            // Image-based tracks aren't among them — the server can't serve
            // them as VTT. On a server session they are listed in the file's
            // order with the text ones, each standing for its OCR'd text
            // version (no separate row for that) or a burn-in.
            val images = viewModel.imageSubtitles()
            val covered = images.mapNotNullTo(HashSet()) { it.textTrackId }
            val streamRows = sources.filter { it.embeddedIndex != null }.map { s ->
                s.embeddedIndex!! to SubtitleRow(s.label.resolve(ctx), s.trackId, -1)
            } + images.map { o ->
                o.streamIndex to SubtitleRow(o.label.resolve(ctx), o.textTrackId, -1, imageStreamIndex = o.streamIndex)
            }
            streamRows.sortedBy { it.first }.map { it.second } +
                sources.filter { it.embeddedIndex == null && it.trackId !in covered }
                    .map { s -> SubtitleRow(s.label.resolve(ctx), s.trackId, -1) }
        } else {
            // Direct play: container tracks render natively (PGS included) in
            // container order, plus any external side-loads on the end.
            subtitleStreams.mapIndexed { ord, s ->
                val label = SubtitleLabel.of(
                    s.language, s.title, s.forced, s.sdh, downloaded = false, fallback = SubtitleLabel.track(s.index),
                )
                SubtitleRow(label.resolve(ctx), null, ord)
            } + sources.filter { it.embeddedIndex == null }.map { s ->
                SubtitleRow(s.label.resolve(ctx), s.trackId, -1)
            }
        }
    }

    private fun showSubtitlePicker() {
        val rows = subtitleRows()
        val labels = mutableListOf(getString(R.string.off))
        val burned = viewModel.uiState.value.burnedSubtitleIndex
        labels.addAll(
            rows.map {
                if (burned != null && it.imageStreamIndex == burned) getString(R.string.subtitles_burned_in, it.label) else it.label
            },
        )
        // "Find more online…" entry tacks an OpenSubtitles search on
        // the end of the picker. Index = labels.size — beyond every
        // track row — so the radio-row indices for real tracks don't
        // shift around. Not in the Fire TV build
        // (BuildConfig.ONLINE_SUBTITLE_SEARCH; see the flavor comment in
        // app/build.gradle.kts): there the index is -1, which no row
        // matches, and the picker lists only the item's own tracks.
        val findMoreIdx = if (BuildConfig.ONLINE_SUBTITLE_SEARCH) labels.size else -1
        if (BuildConfig.ONLINE_SUBTITLE_SEARCH) labels.add(getString(R.string.subtitles_find_more))

        // Active-row detection from the player's ACTUAL selection state
        // (Tracks.Group.isSelected), not from preferred-language params —
        // the old raw-string compare against normalized selector state
        // showed "Off" checked while subtitles were rendering.
        val selected = selectedSubtitleRow(rows)
        val checked = if (selected < 0) 0 else selected + 1

        AlertDialog.Builder(requireContext(), R.style.PlayerDialog)
            .setTitle(R.string.subtitles)
            .setSingleChoiceItems(labels.toTypedArray(), checked) { d, idx ->
                d.dismiss()
                when (idx) {
                    0 -> disableSubtitles()
                    findMoreIdx -> showOnlineSubtitleSearch()
                    else -> selectSubtitleRow(rows[idx - 1])
                }
            }
            .show()
            .trackOpen()
    }

    /** Two-step OpenSubtitles flow: search → pick → download → reload
     *  the item so the new track shows up in the next subtitle picker
     *  open. Keeps the standard track flow above untouched and uses
     *  the same dialog style. */
    private fun showOnlineSubtitleSearch() {
        // The picker never offers this on Fire TV; the guard also empties
        // the method there, because proguard-rules.pro keeps every Fragment
        // member, so R8 can't drop the method itself and would otherwise
        // keep its OpenSubtitles strings in the APK.
        if (!BuildConfig.ONLINE_SUBTITLE_SEARCH) return
        val itemId = arguments?.getString(ARG_ITEM_ID) ?: return
        val fileId = viewModel.uiState.value.file?.id ?: return
        val ctx = requireContext()
        val loading = AlertDialog.Builder(ctx, R.style.PlayerDialog)
            .setTitle(R.string.subtitles_searching)
            .setMessage(R.string.subtitles_searching_msg)
            .setCancelable(true)
            .show()
            .trackOpen()
        viewLifecycleOwner.lifecycleScope.launch {
            val results = try {
                onlineSubtitleRepo.search(itemId)
            } catch (e: Exception) {
                loading.dismiss()
                Toast.makeText(ctx, e.message ?: getString(R.string.subtitles_search_failed), Toast.LENGTH_SHORT).show()
                return@launch
            }
            loading.dismiss()
            if (results.isEmpty()) {
                Toast.makeText(ctx, R.string.subtitles_no_results, Toast.LENGTH_SHORT).show()
                return@launch
            }
            val labels = results.map { r ->
                buildString {
                    append(r.language.uppercase())
                    if (r.from_trusted) append(" ★")
                    if (r.hearing_impaired) append(" SDH")
                    append(" · ")
                    append(r.file_name)
                }
            }.toTypedArray()
            AlertDialog.Builder(ctx, R.style.PlayerDialog)
                .setTitle(R.string.subtitles_pick_result)
                .setItems(labels) { _, which ->
                    val pick = results.getOrNull(which) ?: return@setItems
                    viewLifecycleOwner.lifecycleScope.launch {
                        try {
                            onlineSubtitleRepo.download(itemId, fileId, pick)
                            Toast.makeText(ctx, R.string.subtitles_downloaded, Toast.LENGTH_SHORT).show()
                            // Surface the new track without restarting from
                            // the resume point. reloadSubtitles refreshes the
                            // picker list in place and, for HLS, re-issues the
                            // transcode session at the *current* position so
                            // the subtitle appears in the playlist; direct play
                            // keeps its running source untouched (a re-prepare
                            // would restart playback and still couldn't render
                            // the server-side sidecar sub anyway).
                            viewModel.reloadSubtitles(itemId, player?.currentPosition ?: 0L)
                        } catch (e: Exception) {
                            Toast.makeText(ctx, e.message ?: getString(R.string.subtitles_download_failed), Toast.LENGTH_LONG).show()
                        }
                    }
                }
                .show()
                .trackOpen()
        }
    }

    /** The saved languages, applied to a new source. [subtitleLang] null
     *  leaves text tracks to the in-session choice (a pick, a burn-in). */
    private fun applyPreferredTracks(audioLang: String?, subtitleLang: String?) {
        val exo = player ?: return
        if (audioLang.isNullOrBlank() && subtitleLang.isNullOrBlank()) return
        exo.trackSelectionParameters = exo.trackSelectionParameters.buildUpon().apply {
            // Direct play: the player picks the track (a server session
            // carries only the one it started with, see PlaybackViewModel).
            if (pickPreferredAudio(audioStreams, audioLang) != null) setPreferredAudioLanguage(audioLang)
            // The preferred subtitle is picked here and selected as itself
            // (preferenceSubtitleChoice); text stays off until its track
            // loads, and when there is none — even for a track the file
            // flags default.
            if (!subtitleLang.isNullOrBlank()) setTrackTypeDisabled(C.TRACK_TYPE_TEXT, true)
        }.build()
        if (!subtitleLang.isNullOrBlank()) refreshPreferenceSubtitle() else preferenceSubtitleChoice = null
        applySubtitleChoice()
    }

    /**
     * Resolve the saved subtitle preference against the audio playing now
     * (docs/foreign-audio-subtitles.md): in the "foreign" mode the full
     * track comes on when that audio is in another language, the forced one
     * when it's in the subtitle language. Runs at each new source (a server
     * session's audio switch is one) and at a direct-play audio switch; an
     * explicit pick ([userSubtitleChoice]) still outranks it.
     */
    private fun refreshPreferenceSubtitle() {
        val state = viewModel.uiState.value
        val lang = state.preferredSubtitleLang
        preferenceSubtitleChoice = if (lang.isNullOrBlank()) {
            null
        } else {
            preferredSubtitleChoice(
                sideLoadsAll = state.source?.sideLoadsAllSubtitles == true,
                streams = subtitleStreams,
                sources = state.subtitleSources,
                lang = lang,
                mode = state.subtitleMode,
                audioLang = audioStreams.getOrNull(playingAudioOrdinal())?.language,
            ) ?: "off"
        }
    }

    /**
     * The audio track playing, as its ordinal in [audioStreams]. A server
     * session plays the one it was started with; an optimized version its
     * only one, the first; direct play the one picked here, else the one
     * the preferred language names (the player's own choice from
     * [applyPreferredTracks]), else the first.
     */
    private fun playingAudioOrdinal(): Int {
        val source = viewModel.uiState.value.source
        return when {
            source is PlaybackSource.Hls -> viewModel.sessionAudioOrdinal ?: 0
            source is PlaybackSource.DirectPlay && source.optimized -> 0
            activeAudioIndex in audioStreams.indices -> activeAudioIndex
            else -> pickPreferredAudio(audioStreams, viewModel.uiState.value.preferredAudioLang) ?: 0
        }
    }

    /** [playingAudioOrdinal], from the player itself on direct play: with
     *  neither a pick nor a preferred language it goes by the file's flags. */
    private fun audioOrdinalPlaying(): Int {
        val source = currentSource
        val selected = if (source is PlaybackSource.DirectPlay && !source.optimized) {
            player?.currentTracks?.groups?.filter { it.type == C.TRACK_TYPE_AUDIO }?.indexOfFirst { it.isSelected }
        } else {
            null
        }
        return selected?.takeIf { it in audioStreams.indices } ?: playingAudioOrdinal()
    }

    /**
     * Keep the subtitle and audio track on screen when the title moves from
     * the file itself to a server session or back mid-play (night mode, a
     * fallback): the two name their subtitles differently (SubtitleCarry), and
     * the file opens on the player's own choice of audio. A subtitle the saved
     * preference picked is picked again for the new source instead. Before
     * [to] loads: what shows is read from the outgoing one.
     */
    private fun carryTracks(from: PlaybackSource?, to: PlaybackSource, state: PlaybackUiState) {
        from ?: return
        if (from.sideLoadsAllSubtitles != to.sideLoadsAllSubtitles) {
            val choice = userSubtitleChoice ?: if (preferenceSubtitleChoice == null) shownTextTrack() else null
            userSubtitleChoice = if (to.sideLoadsAllSubtitles) {
                SubtitleCarry.toSession(choice, subtitleStreams, state.subtitleSources)
            } else {
                SubtitleCarry.toFile(choice, burnedSubtitle, subtitleStreams)
            }
        }
        val opensFile = to is PlaybackSource.DirectPlay && !to.optimized
        pendingAudioOrdinal = activeAudioIndex.takeIf { from is PlaybackSource.Hls && opensFile && it in audioStreams.indices }
    }

    /** The text track the player renders, in [userSubtitleChoice]'s key form;
     *  null for none. */
    private fun shownTextTrack(): String? {
        val active = player?.currentTracks?.groups
            ?.firstOrNull { it.type == C.TRACK_TYPE_TEXT && it.isSelected } ?: return null
        sideLoadIdOf(active)?.let { return "id:$it" }
        val ordinal = containerTextGroups().indexOfFirst { it.mediaTrackGroup == active.mediaTrackGroup }
        return if (ordinal < 0) null else "ord:$ordinal"
    }

    /** Direct-play audio selection by ORDINAL among the player's audio
     *  groups (container order matches `audio_streams` order), not by
     *  language — two same-language tracks (5.1 + stereo, commentary)
     *  were unreachable when selected by language string. */
    private fun selectAudioByOrdinal(ordinal: Int) {
        val exo = player ?: return
        val group = exo.currentTracks.groups
            .filter { it.type == C.TRACK_TYPE_AUDIO }
            .getOrNull(ordinal) ?: return
        exo.trackSelectionParameters = exo.trackSelectionParameters.buildUpon()
            .setOverrideForType(
                androidx.media3.common.TrackSelectionOverride(group.mediaTrackGroup, 0),
            )
            .build()
        // Keep the picker's checkmark in sync. Unlike HLS (where
        // switchAudioStream re-issues the session and the source re-emit
        // carries the new active track), direct-play swaps happen entirely
        // client-side, so nothing else updates activeAudioIndex — without
        // this the radio dialog re-opens checked on the old track.
        activeAudioIndex = ordinal
        // Nor re-applies the saved subtitle preference, which follows the
        // audio's language (a server session does it at its new source).
        if (userSubtitleChoice == null && viewModel.uiState.value.burnedSubtitleIndex == null) {
            refreshPreferenceSubtitle()
            applySubtitleChoice()
        }
    }

    /** The user's explicit in-session subtitle choice: a SubtitleRow key
     *  ("id:<formatId>" / "ord:<n>"), "off", or null = no explicit choice
     *  (saved preferences apply). Re-applied after every player rebuild —
     *  an audio-track switch re-issues the HLS session, and before this
     *  existed the rebuild silently re-applied the SAVED preference,
     *  undoing whatever the user had picked minutes earlier. */
    private var userSubtitleChoice: String? = null

    /** The saved preference's pick ([refreshPreferenceSubtitle]), in
     *  [userSubtitleChoice]'s key form: a track, "off" when none fits, or
     *  null with no preferred language (the player's defaults). Applied the
     *  same way, so it survives a rebuild too; any explicit pick outranks
     *  it. */
    private var preferenceSubtitleChoice: String? = null

    /** Our stamped side-load id, extracted from a Format id — or null for a
     *  container track. NOT plain equality: MergingMediaSource prefixes each
     *  child's ids with its index ("sub:emb:3" surfaces as "1:sub:emb:3"),
     *  which made an == match fail silently — the track was never selected,
     *  so the VTT never even loaded and the picker's choice did nothing.
     *  Verified against a live Fire TV EventLogger track dump. */
    private fun sideLoadIdOf(g: androidx.media3.common.Tracks.Group): String? {
        val id = g.mediaTrackGroup.getFormat(0).id ?: return null
        val at = id.indexOf("sub:")
        return if (at >= 0) id.substring(at) else null
    }

    /** Text track groups that came from the source itself, in order —
     *  excludes our side-loads (identified by the stamped id marker). */
    private fun containerTextGroups(): List<androidx.media3.common.Tracks.Group> =
        player?.currentTracks?.groups
            ?.filter { it.type == C.TRACK_TYPE_TEXT }
            ?.filterNot { sideLoadIdOf(it) != null }
            ?: emptyList()

    private fun sideLoadedTextGroup(trackId: String): androidx.media3.common.Tracks.Group? =
        player?.currentTracks?.groups
            ?.filter { it.type == C.TRACK_TYPE_TEXT }
            ?.firstOrNull { sideLoadIdOf(it) == trackId }

    /** Index into [rows] of the currently-rendering track, or -1 for off. */
    private fun selectedSubtitleRow(rows: List<SubtitleRow>): Int {
        // Burned into the picture: no text track renders, the row is it.
        viewModel.uiState.value.burnedSubtitleIndex?.let { burned ->
            return rows.indexOfFirst { it.imageStreamIndex == burned }
        }
        val groups = player?.currentTracks?.groups
            ?.filter { it.type == C.TRACK_TYPE_TEXT } ?: return -1
        val active = groups.firstOrNull { it.isSelected } ?: return -1
        val sideId = sideLoadIdOf(active)
        if (sideId != null) {
            return rows.indexOfFirst { it.trackId == sideId }
        }
        val ordinal = containerTextGroups().indexOfFirst { it.mediaTrackGroup == active.mediaTrackGroup }
        return rows.indexOfFirst { it.containerOrdinal == ordinal }
    }

    private fun selectSubtitleRow(row: SubtitleRow) {
        val pos = player?.currentPosition ?: 0L
        if (row.imageStreamIndex != null) {
            // Its text version, selected like any side-load; or nothing to
            // select here: the session restarts with it burned in, and the
            // previous choice holds until that lands (or is refused).
            val textId = viewModel.pickImageSubtitle(row.imageStreamIndex, pos) ?: return
            userSubtitleChoice = "id:$textId"
            applySubtitleChoice()
            return
        }
        userSubtitleChoice = row.trackId?.let { "id:$it" } ?: "ord:${row.containerOrdinal}"
        // A burned-in subtitle comes off: the session restarts without it,
        // and this choice applies to the new one.
        viewModel.clearBurnedSubtitle(pos)
        applySubtitleChoice()
    }

    private fun disableSubtitles() {
        userSubtitleChoice = "off"
        viewModel.clearBurnedSubtitle(player?.currentPosition ?: 0L)
        val exo = player ?: return
        exo.trackSelectionParameters = exo.trackSelectionParameters.buildUpon()
            .clearOverridesOfType(C.TRACK_TYPE_TEXT)
            .setTrackTypeDisabled(C.TRACK_TYPE_TEXT, true)
            .build()
    }

    /** Apply [userSubtitleChoice] against the player's CURRENT track groups.
     *  Called on pick, and again from onTracksChanged after a rebuild —
     *  overrides bind to concrete TrackGroup instances, so a re-issued
     *  session needs the choice re-resolved against its new groups. */
    private fun applySubtitleChoice() {
        val exo = player ?: return
        // A subtitle burned into the picture: a text track on top of it
        // would show every line twice.
        val choice = if (viewModel.uiState.value.burnedSubtitleIndex != null) {
            "off"
        } else {
            userSubtitleChoice ?: preferenceSubtitleChoice ?: return
        }
        if (choice == "off") {
            exo.trackSelectionParameters = exo.trackSelectionParameters.buildUpon()
                .clearOverridesOfType(C.TRACK_TYPE_TEXT)
                .setTrackTypeDisabled(C.TRACK_TYPE_TEXT, true)
                .build()
            return
        }
        val group = when {
            choice.startsWith("id:") -> sideLoadedTextGroup(choice.removePrefix("id:"))
            choice.startsWith("ord:") ->
                containerTextGroups().getOrNull(choice.removePrefix("ord:").toIntOrNull() ?: -1)
            else -> null
        } ?: return // groups not loaded yet — onTracksChanged retries
        exo.trackSelectionParameters = exo.trackSelectionParameters.buildUpon()
            .setTrackTypeDisabled(C.TRACK_TYPE_TEXT, false)
            .setOverrideForType(
                androidx.media3.common.TrackSelectionOverride(group.mediaTrackGroup, 0),
            )
            .build()
    }

    private fun startUpNextWatcher() {
        upNextJob?.cancel()
        if (nextEpisode == null) return
        // Music tracks and book chapters chain at EOS only — the
        // lead-in overlay would clip the last ~25 s of the song
        // (where the outro / fade lives) or of the chapter. Episodes
        // still get the overlay (the credits roll covers the same
        // window, so the early countdown isn't a content loss there).
        if (isAudioItem()) return
        upNextJob = viewLifecycleOwner.lifecycleScope.launch {
            while (isActive) {
                delay(1000)
                val exo = player ?: continue
                // Pause = "I'm stepping away", the same gate the skip-marker
                // watcher applies. Without it, pausing during the credits
                // still popped the overlay and auto-started the next episode
                // while the user was out of the room.
                if (!exo.isPlaying) continue
                // Content time on both sides: a remux's player duration is
                // only the playlist written so far, which put the card up
                // mid-film on a resumed session.
                val due = PlaybackHelper.upNextDue(
                    contentPositionMs = exo.currentPosition + viewModel.hlsOffsetMs,
                    contentDurationMs = contentDurationMs(),
                    leadMs = UP_NEXT_LEAD_SEC * 1000L,
                )
                if (due && !upNextShown) showUpNextOverlay(immediate = false)
            }
        }
    }

    private fun showUpNextOverlay(immediate: Boolean) {
        // Honoured even on the immediate (end-of-stream) path, which is exactly
        // the one that used to ignore it.
        if (upNextDeclined) return
        if (upNextShown && !immediate) return
        val next = nextEpisode ?: return
        val rootContainer = (view as? ViewGroup) ?: return

        if (upNextOverlay == null) {
            val overlay = LayoutInflater.from(requireContext())
                .inflate(R.layout.overlay_up_next, rootContainer, false)
            val lp = FrameLayout.LayoutParams(
                FrameLayout.LayoutParams.WRAP_CONTENT,
                FrameLayout.LayoutParams.WRAP_CONTENT,
            ).apply {
                gravity = Gravity.TOP or Gravity.END
                topMargin = 60
                rightMargin = 60
            }
            overlay.layoutParams = lp
            rootContainer.addView(overlay)
            upNextOverlay = overlay
        }

        val overlay = upNextOverlay ?: return
        overlay.visibility = View.VISIBLE
        upNextShown = true

        val titleView = overlay.findViewById<TextView>(R.id.up_next_title)
        val labelView = overlay.findViewById<TextView>(R.id.up_next_label)
        val playBtn = overlay.findViewById<Button>(R.id.btn_play_now)
        val cancelBtn = overlay.findViewById<Button>(R.id.btn_cancel)

        titleView.text = next.title

        playBtn.setOnClickListener { goToNextEpisode(next) }
        cancelBtn.setOnClickListener { dismissUpNext(permanent = true) }

        // BACK on the overlay = Cancel, NOT "exit playback". Handled by
        // overlayBackCallback (armed here) rather than a KEYCODE_BACK key
        // listener on the buttons, which Android 16's back dispatch bypasses.
        syncOverlayBackCallback()

        // Never stack countdowns: a second showUpNextOverlay (e.g. EOS firing
        // while the lead-in countdown is already running) would otherwise leave
        // two timers racing to advance. dismissUpNext + goToNextEpisode also
        // cancel this job.
        countdownJob?.cancel()
        countdownJob = viewLifecycleOwner.lifecycleScope.launch {
            var sec = UP_NEXT_COUNTDOWN_SEC
            while (sec >= 1) {
                labelView.text = getString(R.string.up_next_countdown, sec)
                delay(1000)
                if (!isActive) return@launch
                // Hold the countdown while paused — the user who catches the
                // card and hits pause has explicitly asked to stay. It runs
                // at the end of the stream too (see upNextCountdownTicks).
                val ticks = player?.let {
                    PlaybackHelper.upNextCountdownTicks(it.isPlaying, it.playbackState, it.playWhenReady)
                } != false
                if (ticks) sec--
            }
            goToNextEpisode(next)
        }

        playBtn.requestFocus()
    }

    private fun dismissUpNext(permanent: Boolean) {
        countdownJob?.cancel()
        val hadFocus = upNextOverlay?.hasFocus() == true
        upNextOverlay?.visibility = View.GONE
        syncOverlayBackCallback()
        if (permanent) {
            upNextDeclined = true
            upNextJob?.cancel()
            upNextJob = null
        }
        // Same stranding as the skip button — the card owns focus while visible.
        if (hadFocus) restoreFocusFromOverlay(showBar = true)
    }

    private fun goToNextEpisode(ep: ChildItem) {
        // Guard against a double advance — "Play Now" and the countdown elapsing
        // (or the lead-in + EOS overlays) can both call this; only the first wins.
        if (navigatedToNext) return

        // The countdown keeps ticking while the app is backgrounded: onStop
        // releases the player but does not cancel countdownJob, and
        // viewLifecycleOwner's scope only dies at view destroy. So this can be
        // reached ~10s after the user pressed HOME, when the FragmentManager
        // has already saved state — and commit() after that is an
        // IllegalStateException, i.e. a crash from putting the TV to sleep near
        // the end of an episode. Bail instead; nothing is lost, because
        // MainActivity's SCREEN_ON path resets to Home on the way back in.
        //
        // This is the single choke point for every advance (countdown, Play
        // Now, end-of-stream, MEDIA_NEXT), so guarding here covers them all.
        if (!isAdded || parentFragmentManager.isStateSaved) return

        navigatedToNext = true
        countdownJob?.cancel()
        upNextJob?.cancel()
        progressTracker?.onStop()
        // This item is done. The replace below pauses and stops this screen,
        // whose 'paused' after the 'stopped' put the item back in Now Playing.
        retireProgressTracker()

        // The book's next chapter plays at the speed this one was at: the
        // next fragment builds a fresh player, which would otherwise start at
        // 1× until the book's speed is looked up again. nextEpisode is only
        // ever a chapter of this chapter's own book (AudiobookChapters).
        val bookSpeed = currentItem?.let { cur ->
            AudiobookSpeed.carried(
                fromType = cur.type,
                fromBookId = AudiobookSpeed.bookIdOf(cur.type, cur.id, cur.parent_id),
                toType = ep.type,
                rate = player?.playbackParameters?.speed ?: playbackSpeed,
            )
        }

        // The next item's player takes this one's place in the back stack
        // (replaceSelfWith): BACK from it returns to the screen before this
        // one, or leaves the app from a root player. Always popping and
        // pushing gave a root player (a Watch Next tile, a transfer) an entry
        // to come back to, so BACK from episode 2 played episode 1 again.
        // The next episode, at the speed this one was watched at.
        replaceSelfWith(newInstance(ep.id, 0, bookSpeed, videoSpeed = viewModel.uiState.value.videoSpeed))
    }

    /** Leave the player screen at the end of playback (nothing next, Up
     *  Next turned down, an error dialog closed), as BACK from it does
     *  ([PlayerStack.leave]). A pop alone did nothing on a root player, and
     *  the ended player stayed on screen. Not once stopped: a pop would
     *  throw, and the way back in resets to Home anyway (MainActivity). */
    private fun leavePlayback() {
        if (!isAdded || parentFragmentManager.isStateSaved) return
        PlayerStack.leave(screens())
    }

    /** [leaveOnCancel]: BACK on the dialog also leaves playback, instead of
     *  dropping the user back onto a player whose controls still work. */
    private fun showErrorDialog(message: String, leaveOnCancel: Boolean = false) {
        errorShownForSource = true
        val (title, body) = when {
            message == "content_restricted" ->
                getString(R.string.content_restricted) to ""
            // Admin stop — "playback_stopped:<sentence>" from the playback.stop
            // SSE event, a 403 PLAYBACK_STOPPED heartbeat or a refused
            // session start. The sentence is shown verbatim.
            PlaybackStop.isSentinel(message) ->
                getString(R.string.playback_stopped_title) to
                    PlaybackStop.sentenceOf(message).ifEmpty { PlaybackStop.text(null).resolve(requireContext()) }
            // Over the user's concurrent-stream limit (429 TOO_MANY_SESSIONS):
            // the server's sentence, verbatim. Nothing retries it.
            StreamLimit.isSentinel(message) ->
                getString(R.string.too_many_streams_title) to
                    StreamLimit.textOf(message).ifEmpty { getString(R.string.too_many_streams_default) }
            // Mid-session heartbeat 403 that is not the watch limit — library
            // access revoked or rating ceiling lowered (ProgressTracker).
            message == ProgressTracker.CONTENT_REVOKED ->
                getString(R.string.content_revoked) to ""
            // Parental watch limit — "watch_limit:<reason>" sentinel set by the
            // ViewModel (pre-flight / transcode 403) and ProgressTracker (mid-
            // session heartbeat 403).
            message.startsWith("watch_limit:") ->
                getString(R.string.watch_limit_title) to when (message.removePrefix("watch_limit:")) {
                    "outside_allowed_hours" -> getString(R.string.watch_limit_outside_hours)
                    "daily_limit_reached" -> getString(R.string.watch_limit_daily)
                    else -> getString(R.string.watch_limit_generic)
                }
            // Dolby Vision sentinel from PlaybackViewModel — DV isn't played (it
            // can't be tonemapped correctly server-side; see docs/dolby-vision.md).
            message == "dolby_vision" ->
                getString(R.string.dolby_vision) to getString(R.string.dolby_vision_unsupported)
            // The server's "damaged" verdict (the integrity probe), worded as
            // the web player words it.
            message == PlaybackViewModel.DAMAGED_SENTINEL ->
                getString(R.string.file_damaged_title) to getString(R.string.file_damaged_message)
            message == PlaybackViewModel.NO_PLAYABLE_FILE_SENTINEL ->
                getString(R.string.playback_error) to getString(R.string.no_playable_file)
            message == PlaybackViewModel.NO_CONNECTION_SENTINEL ->
                getString(R.string.playback_error) to getString(R.string.error_connection)
            message == PlaybackViewModel.PLAYBACK_FAILED_SENTINEL ->
                getString(R.string.playback_error) to getString(R.string.playback_failed)
            else -> getString(R.string.playback_error) to message
        }
        AlertDialog.Builder(requireContext(), R.style.PlayerDialog)
            .setTitle(title)
            .setMessage(body)
            .setPositiveButton(android.R.string.ok) { d, _ ->
                d.dismiss()
                // Guarded for the detached case (leavePlayback): onDestroyView
                // dismisses tracked dialogs, but a dismiss already in flight
                // can still deliver this callback, and popBackStack on a
                // detached fragment throws IllegalStateException.
                leavePlayback()
            }
            .apply {
                if (leaveOnCancel) {
                    setOnCancelListener { leavePlayback() }
                }
            }
            .create()
            .focusableOnTv()
            .also { it.trackOpen() }
            .show()
    }

    /** True for audio content (music tracks, audiobooks and their chapter
     *  files — see [AudioItemTypes]) — the items that keep playing across
     *  backgrounding via the MediaSessionService handoff. Video is
     *  released on stop instead. */
    private fun isAudioItem(): Boolean = AudioItemTypes.isAudio(currentItemType)

    /** Content-time duration for progress reports + completion ratios. The
     *  arithmetic lives in [PlaybackHelper.contentDurationMs] so it is unit
     *  testable; this just feeds it the live player/item state. */
    private fun contentDurationMs(): Long = contentDurationMs(player, viewModel.hlsOffsetMs, playsServerSession)

    /** [player] reads a server session (remux / transcode), not the file:
     *  the current source's kind, or before the first source, whether the
     *  player taken back from the background service came with a session. */
    private val playsServerSession: Boolean
        get() = currentSource?.let { it is PlaybackSource.Hls } ?: (resumedSession != null)

    /** [contentDurationMs] for [exo] reading a session that starts at
     *  [hlsOffsetMs] ([hlsSession]: a server session, not direct play): a
     *  parked player, whose session left the view model. */
    private fun contentDurationMs(exo: ExoPlayer?, hlsOffsetMs: Long, hlsSession: Boolean): Long =
        PlaybackHelper.contentDurationMs(
            // Before the first state emission brings the item, a player taken
            // back from the service has its length from the handoff.
            listedDurationMs = currentItem.let { if (it != null) listedDurationMs(it) else parkedItemDurationMs },
            playerDurationMs = exo?.duration ?: 0L,
            hlsOffsetMs = hlsOffsetMs,
            hlsSession = hlsSession,
            playerWindowDynamic = exo?.isCurrentMediaItemDynamic ?: false,
        )

    /** [PlaybackHelper.listedDurationMs] for [item] played from the file
     *  PlaybackViewModel.prepare picked ([currentFile]; its first when not
     *  known yet). A stacked movie runs the item's length, not its first
     *  part's (MediaVersions.listedDurationMs). */
    private fun listedDurationMs(item: tv.onscreen.android.data.model.ItemDetail?): Long? {
        val file = currentFile?.takeIf { f -> item?.files?.any { it.id == f.id } == true }
            ?: MediaVersions.playFile(item?.files.orEmpty())
        return MediaVersions.listedDurationMs(file, item?.duration_ms)
    }

    override fun onStart() {
        super.onStart()
        if (startPausedForStop) {
            startPaused = false
            startPausedForStop = false
        }
        // Returning to the foreground after the app was backgrounded
        // (HOME) while audio kept playing in the service. Take the
        // player back so the transport controls drive the same instance
        // again and the service drops its foreground notification.
        if (parkedToService) {
            reclaimAudioPlayerFromService()
        }
    }

    /**
     * MainActivity kept this screen up through the screensaver instead of
     * resetting to Home (see ScreensaverStop). Music has already taken its
     * player back from the background service (onStart). A video's player
     * went in onStop — the decoder and the server session aren't held for as
     * long as a screensaver may run — which would leave a dead player on
     * screen: reopen the video where it stopped, paused, as it was left.
     *
     * False when there is nothing to come back to: music whose background
     * player was let go while the screensaver ran, or a video that had
     * ended (the viewer turned the Up Next card down, or its countdown was
     * cut short by the stop). The caller resets to Home then, as after any
     * other stop: kept, the wake landed on a released player under a frozen
     * Up Next card.
     */
    fun resumeAfterScreensaver(): Boolean {
        if (parkedPlayerLost) return false
        if (playbackEnded && !isAudioItem()) return false
        val resumeMs = videoStoppedAtMs ?: return true
        val itemId = arguments?.getString(ARG_ITEM_ID) ?: return false
        // Stopped again meanwhile: kept for the next wake.
        if (!isAdded || parentFragmentManager.isStateSaved) return true
        videoStoppedAtMs = null
        replaceSelfWith(
            newInstance(
                itemId, resumeMs,
                startPaused = true,
                fileId = arguments?.getString(ARG_FILE_ID),
                videoSpeed = viewModel.uiState.value.videoSpeed,
            ),
        )
        return true
    }

    /**
     * Swap this player screen for [next] as the one record of it
     * ([PlayerStack.replaceSelf]): the next item (goToNextEpisode), the
     * track the background service moved on to, the video reopened after the
     * screensaver. This screen's own back-stack entry is popped and [next]
     * pushed in its place, so BACK from [next] returns to the screen before.
     * A plain replace left this screen's entry behind, and BACK then re-added
     * the previous screen OVER [next], still playing underneath. A player
     * that is the root screen (a Watch Next link, a transfer:
     * MainActivity.showPlayback) has no entry, and [next] stays the root.
     */
    private fun replaceSelfWith(next: PlaybackFragment) {
        PlayerStack.replaceSelf(screens(), next)
    }

    /** The activity's back stack, for [PlayerStack]. */
    private fun screens(): PlayerStack.Screens<PlaybackFragment> {
        val fm = parentFragmentManager
        return object : PlayerStack.Screens<PlaybackFragment> {
            override val entryCount: Int get() = fm.backStackEntryCount

            override fun pop() = fm.popBackStack()

            override fun replace(next: PlaybackFragment, record: Boolean) {
                fm.beginTransaction()
                    .replace(R.id.main_container, next)
                    .apply { if (record) addToBackStack(null) }
                    .commit()
            }

            // Out to the launcher, as BACK from the root screen goes: up to
            // Android 11 that finishes the activity too (from 12 a task the
            // launcher started only moves to the back). Either way the next
            // start is on Home.
            override fun leaveApp() = requireActivity().finish()
        }
    }

    override fun onPause() {
        super.onPause()
        // Audio keeps playing when the activity is backgrounded (HOME)
        // or partially obscured — onStop hands the player to the
        // foreground MediaSessionService so music doesn't cut out. Only
        // video pauses here (and is fully torn down in onStop).
        if (!isAudioItem()) {
            // A panel over the player pauses it, and the display switch
            // finishing mustn't start it again behind the panel.
            heldForFrameRate = false
            player?.pause()
            progressTracker?.onPause()
        }
    }

    override fun onStop() {
        super.onStop()
        // Hand the latest position to the detail screen so its Resume
        // label refreshes the instant we pop back. Captured before any
        // release below; no-op for finished items.
        publishProgressResult()

        if (!isAudioItem()) {
            // Where the video stood, for this screen coming back without a
            // reset to Home (the wake from the screensaver:
            // resumeAfterScreensaver). A player with nothing loaded yet
            // stands at the start it was opened with; one already torn down
            // by an earlier stop, where that stop left it.
            videoStoppedAtMs = if (playbackEnded || playbackRefused || navigatedToNext) {
                null
            } else {
                player?.takeIf { it.currentMediaItem != null }
                    ?.let { it.currentPosition + viewModel.hlsOffsetMs }
                    ?: videoStoppedAtMs
                    ?: arguments?.getLong(ARG_START_MS, 0L)
            }
            // Tear down video playback as soon as the activity stops so
            // backing out of an episode kills the decoder immediately.
            // On some Google TV builds onDestroyView fires late enough
            // that the user is already on the previous screen with the
            // decoder still running.
            progressTracker?.onStop()
            // The final report is out; retire the tracker before the player
            // goes. Its position reads 0 once the player is gone, and this
            // screen can still pause and stop again (the wake from the
            // screensaver replaces it): those reported the video paused and
            // stopped at 0 over the resume point just sent.
            retireProgressTracker()
            player?.run { stop(); release() }
            player = null
            releaseFrameRate()
            // release() invalidates the listener list, but null the
            // field too so we don't keep the captured callback alive
            // until onDestroyView runs.
            playerListener = null
            viewModel.stopActiveTranscode()
            return
        }

        // Audio: hand the player to the foreground MediaSessionService
        // so it keeps playing while the app is backgrounded (HOME) or
        // the user navigates elsewhere in-app. onStart reclaims it on
        // return; onDestroyView leaves the service owning it when the
        // fragment is genuinely torn down. Skipped when the track just
        // ended — createPlayerListener's EOS chain owns that transition
        // and onDestroyView's existing path handles the parked player.
        // Not when moving on to the next item (MEDIA_NEXT, Play Now): that
        // player is done — goToNextEpisode already reported it stopped — and
        // parking it only for the next fragment to release it again sent a
        // second 'stopped' for it.
        if (parkedToService || playbackEnded || navigatedToNext) return
        if (!handOffAudioPlayerToService()) {
            // Refused (a failed player waiting on its fallback transcode, or
            // one not started yet): this screen keeps it, and a source that
            // arrives while it is stopped would start the music behind the
            // launcher with no service, notification or system controls. It
            // loads paused instead; coming back first undoes that.
            if (player?.isPlaying != true && !startPaused) {
                startPaused = true
                startPausedForStop = true
            }
            return
        }
        parkedToService = true
        // The service drives progress reporting from here; stop the
        // fragment-side ticker without emitting a spurious "stopped"
        // (the track is still playing). Refusals are the service's too:
        // a beat of the ticker's still out that the server refuses, its
        // own next beat meets as well.
        progressTracker?.onBlocked = null
        progressTracker?.stop()
        // It drives the player too, until onStart takes it back
        // (reclaimAudioPlayerFromService): nothing here may seek it
        // meanwhile. The service can also release it (end of the queue,
        // a long pause), and a reference kept here reached a dead
        // player. What still needs it looks it up while it plays this
        // item (parkedPlayerOfThisItem).
        stopPlayerWatchers()
        player = null
    }

    override fun onDestroyView() {
        subtitleView = null
        tv.onscreen.android.playback.AudioHandoff.unregisterOnScreenPlayer(signOutStop)
        super.onDestroyView()
        // Dismiss any dialog still on screen. These are activity-window
        // dialogs that would otherwise outlive the fragment and fire their
        // handlers against a detached one.
        openDialogs.toList().forEach { runCatching { it.dismiss() } }
        openDialogs.clear()
        // Drop the screen-on flag so navigating back to a non-player
        // screen lets the system idle-timer take over again.
        activity?.window?.clearFlags(android.view.WindowManager.LayoutParams.FLAG_KEEP_SCREEN_ON)
        upNextJob?.cancel()
        upNextJob = null
        syncJob?.cancel()
        syncJob = null
        adminStopJob?.cancel()
        adminStopJob = null
        skipMarkerJob?.cancel()
        skipMarkerJob = null
        skipMarkerOverlay = null
        trickplayJob?.cancel()
        trickplayJob = null
        trickplayRequested = false
        watchNextJob?.cancel()
        watchNextJob = null
        retireProgressTracker()
        releaseFrameRate()

        // Recycle the trickplay sprite-sheet bitmaps (up to two, ~11 MB each)
        // now, rather than waiting for GC to reclaim them once the fragment graph
        // is collected. Runs before the parked-path early-return below so it fires
        // on both teardown paths.
        (glue?.seekProvider as? TrickplaySeekProvider)?.release()

        if (parkedToService) {
            // Already handed to the service in onStop (in-app nav after
            // backgrounding, or teardown while parked) — the service
            // owns the player now. Don't release it; just drop our refs.
            // Its server session went with it (handOffSession), so this
            // only ends one the view model still owns: none, normally.
            player = null
            playerListener = null
            viewModel.stopActiveTranscode()
            return
        }

        // Music: hand the player to the MediaSessionService instead
        // of releasing it, so audio continues under the system media
        // controls when the user navigates away. Video has already
        // been torn down in onStop; the release call below is a
        // safety net for state-restore edge cases where onStop ran
        // but the player was rebuilt before reaching here.
        //
        // NEVER park a finished player. onStop already gates on
        // !playbackEnded, but this path didn't — and ExoPlayer keeps
        // playWhenReady == true at STATE_ENDED, so the handoff's
        // liveness check waved the ended player through: the last track
        // of an album ended, the fragment popped, and the service
        // adopted a dead player — leaked instance, phantom "playing"
        // notification, endless heartbeat against a finished item.
        val handedOff = !playbackEnded && !navigatedToNext && handOffAudioPlayerToService()
        if (!handedOff) {
            player?.release()
        }
        player = null
        // The handoff path clears playerListener before parking; the
        // release path doesn't need to (release() invalidates the
        // listener list) but null it for GC hygiene either way.
        playerListener = null
        // A parked player took its server session along; this ends the
        // session only when the player was released above.
        viewModel.stopActiveTranscode()
    }

    /** Set up the 10 s progress reporter for [itemId]. Shared by the
     *  initial source-load path and the reclaim-from-service path on
     *  return-to-foreground. Reads currentItem for the duration
     *  fallback, which is populated by the time the reporter fires. */
    private fun installProgressTracker(itemId: String) {
        // Retire any prior tracker before replacing the field — otherwise the
        // old one's 10 s heartbeat coroutine keeps running and we
        // double-report, and a refusal of a beat it still has out reaches
        // this screen through its onBlocked.
        retireProgressTracker()
        val tracker = ProgressTracker(viewLifecycleOwner.lifecycleScope, itemRepo, reports = progressReports)
        tracker.positionProvider = { player?.currentPosition ?: 0L }
        tracker.durationProvider = { contentDurationMs() }
        tracker.updateOffset(viewModel.hlsOffsetMs)
        // The server refused a 'playing' heartbeat (403): watch cap / allowed
        // hours, or the item left this profile's reach mid-session. Only
        // while this screen is still up: the refusal arrives after a round
        // trip, and the dialog needs an attached fragment (getString).
        tracker.onBlocked = { sentinel ->
            if (isAdded && view != null) stopForRefusedPlayback(sentinel)
        }
        // Bound to the item now; the 10 s heartbeat starts when the player
        // actually plays (onIsPlayingChanged). Starting it here reported
        // "playing" at position 0 while a session was still buffering its
        // first segment, sometimes for playback that never began. A player
        // taken back from the background service is already playing.
        tracker.bind(itemId, viewModel.hlsOffsetMs)
        if (player?.isPlaying == true) tracker.start(itemId, viewModel.hlsOffsetMs)
        progressTracker = tracker
    }

    /** Stop the progress reporter for good, without a report of its own:
     *  this screen's playback of the item is over, or a new reporter takes
     *  its place (installProgressTracker). A heartbeat already out still
     *  lands (it runs on the screen's report lane, progressReports), ahead
     *  of what the next reporter sends, whose pause or stop waits for it
     *  as for a beat of its own. A refusal of it is left to whatever
     *  reports next: the new reporter's own beat, or the next start of the
     *  item. Heard here, it put up a dialog on a stopped screen, or on one
     *  already gone (a crash). */
    private fun retireProgressTracker() {
        progressTracker?.onBlocked = null
        progressTracker?.stop()
        progressTracker = null
    }

    /** Tear playback down after the server refused a mid-session heartbeat
     *  (see ProgressTracker.onBlocked). Pausing alone was not a teardown: the
     *  paused player still held its stream token, BACK on the dialog left the
     *  play control live, and a paused audio player past 0 ms passed the
     *  handoff's liveness gate — so it was parked in the MediaSessionService
     *  and resumable from the system media controls. stop() keeps the
     *  position, so onStop's terminal 'stopped' report still saves the resume
     *  point (the server only gates 'playing'). */
    private fun stopForRefusedPlayback(sentinel: String) {
        // One stop, one dialog: an admin stop can arrive twice (the SSE event
        // AND the next heartbeat's 403 PLAYBACK_STOPPED).
        if (playbackRefused) return
        playbackRefused = true
        // The server may have killed the stream before its explanation got
        // here (a stopped transcode's segments 404 first), leaving a raw
        // "Playback error" up — the refusal message replaces it.
        openDialogs.toList().forEach { runCatching { it.dismiss() } }
        // A stop inside the credits window left the Up Next card frozen at
        // "UP NEXT · 1s" (with its Play Now) behind the refusal dialog.
        dismissUpNext(permanent = true)
        player?.run {
            pause()
            stop()
        }
        // Also makes the ViewModel drop (and retire) any session re-issue
        // still in flight.
        viewModel.stopForRefusal()
        showErrorDialog(sentinel, leaveOnCancel = true)
    }

    /** The account signed out while this screen plays (a session revoked
     *  elsewhere, an expired refresh): stop here and never hand the player to
     *  the background service. MainActivity moves to Login next, and this
     *  screen's teardown then finds nothing to park. Main thread. */
    private fun stopForSignOut() {
        if (playbackRefused) return
        playbackRefused = true
        dismissUpNext(permanent = true)
        player?.run {
            pause()
            stop()
        }
        viewModel.stopForRefusal()
    }

    /** Hand the current content position back to the detail screen via
     *  a fragment result so its Resume label updates immediately on
     *  return — the detail's own server refetch can race the final
     *  progress write and re-render the pre-playback offset. Skipped for
     *  finished items (a completed title should offer Play, not Resume).
     *  Reads the live player, so call before any release. */
    private fun publishProgressResult() {
        if (playbackEnded) return
        val id = arguments?.getString(ARG_ITEM_ID) ?: return
        val exo = player ?: return
        val pos = exo.currentPosition + viewModel.hlsOffsetMs
        if (pos <= 0L) return
        parentFragmentManager.setFragmentResult(
            DetailFragment.RESULT_PLAYBACK_PROGRESS,
            Bundle().apply {
                putString(DetailFragment.RESULT_KEY_ITEM_ID, id)
                putLong(DetailFragment.RESULT_KEY_POSITION_MS, pos)
            },
        )
    }

    /** Take the audio player back from the MediaSessionService when the
     *  app returns to the foreground (onStart after HOME). Stops the
     *  now-redundant service, re-installs the player listener (removed
     *  at park time) and the progress reporter. The Leanback glue still
     *  wraps the same ExoPlayer instance, so no re-bind is needed.
     *
     *  If the service auto-advanced to a different track while we were
     *  backgrounded, this fragment is bound to the old track — we swap
     *  in a fresh PlaybackFragment for the current track instead (see
     *  below) so the title + progress reporting follow what's playing. */
    private fun reclaimAudioPlayerFromService() {
        parkedToService = false
        val launchId = arguments?.getString(ARG_ITEM_ID) ?: return
        val parkedMeta = tv.onscreen.android.playback.AudioHandoff.peekMetadata()
        val parkedId = parkedMeta?.itemId

        // Background auto-advance: the parked track no longer matches the
        // one this fragment launched with. Rebinding the mismatched
        // player here would leave a stale title and mis-attribute
        // progress to the old id. Instead swap in a fresh PlaybackFragment
        // for the track that's actually playing — its initPlayer take()
        // picks up the same parked player (playerWasReused suppresses a
        // restart), so playback stays seamless and all metadata is
        // correct. Deferred via post() to avoid a re-entrant transaction
        // inside onStart.
        if (parkedId != null && parkedId != launchId) {
            playerListener = null
            player = null
            view?.post {
                if (isAdded && !parentFragmentManager.isStateSaved) {
                    replaceSelfWith(newInstance(parkedId))
                }
            }
            return
        }

        val reclaimed = tv.onscreen.android.playback.AudioHandoff.take(launchId) ?: run {
            // Nothing parked for this track — the service released the
            // player (queue ended, pause window passed, the system stopped
            // it). Drop our reference to it too: this fragment still held
            // the released player, and its teardown parked it again, so
            // replaying the track took back a dead player and landed on Home.
            playerListener = null
            player = null
            parkedPlayerLost = true
            return
        }
        try {
            activity?.applicationContext?.stopService(
                android.content.Intent(
                    requireContext(),
                    tv.onscreen.android.playback.OnScreenMediaSessionService::class.java,
                ),
            )
        } catch (_: Exception) { }
        // The server session came back with the player (handed over in
        // handOffAudioPlayerToService): this view model owns it again.
        parkedMeta?.session?.let { viewModel.adoptSession(it) }
        // The service held a Wi-Fi lock for background streaming; back on
        // screen, the CPU wake lock alone, as initPlayer sets it.
        reclaimed.setWakeMode(androidx.media3.common.C.WAKE_MODE_LOCAL)
        player = reclaimed
        // Offset and length as the service left them: tell the transport bar.
        refreshGlueTimeline()
        val listener = createPlayerListener()
        reclaimed.addListener(listener)
        playerListener = listener
        installProgressTracker(launchId)
        // Stopped at the handoff (onStop).
        startPlayerWatchers(launchId)
        startAdminStopWatch(launchId)
        // Same player, same speed — including one changed from the system
        // media controls while it played in the background.
        showSpeed(reclaimed.playbackParameters.speed)
    }

    /** When the user backs out of the player while audio (music, a
     *  book, a chapter file of one) is still playing, transfer
     *  ownership of the ExoPlayer to the MediaSessionService and let
     *  the service keep it alive under the system foreground
     *  notification. Returns true when the handoff happened (caller
     *  should NOT release the player).
     *
     *  Skipped for video: the surface-view rendering doesn't
     *  translate to a service notification, and the video player
     *  has already been released in onStop. */
    private fun handOffAudioPlayerToService(): Boolean {
        val exo = player ?: return false
        if (!isAudioItem()) return false
        // Finished, failed (the error dialog's OK leaves playback with the
        // player still in it), never loaded, or paused before it began:
        // nothing for the service to play (AudioHandoff.parkable).
        if (!tv.onscreen.android.playback.AudioHandoff.parkable(exo)) return false
        // The server refused this playback mid-session (stopForRefusedPlayback):
        // never hand it to the background service to be resumed from there.
        if (playbackRefused) return false
        // Signed out (an involuntary sign-out moves this screen to Login):
        // parked, the previous account's audio played on behind Login.
        if (tv.onscreen.android.playback.AudioHandoff.signedOut) return false
        val itemId = arguments?.getString(ARG_ITEM_ID) ?: return false
        val ctx = activity?.applicationContext ?: return false
        val item = viewModel.uiState.value.item
        // A transcoded / remuxed track streams from a server session. It
        // goes with the player: ending it when this fragment goes away
        // stopped the parked audio seconds after BACK or HOME.
        val stream = viewModel.handOffSession()
        return try {
            // Capture the metadata the service needs for progress
            // reports + auto-advance — pulling it from the item
            // endpoint inside the service would race with the
            // activity going away.
            val meta = tv.onscreen.android.playback.AudioHandoff.Metadata(
                itemId = itemId,
                itemType = currentItemType.ifEmpty { item?.type.orEmpty() },
                parentId = item?.parent_id,
                index = item?.index,
                hlsOffsetMs = viewModel.hlsOffsetMs,
                // The service reporter needs this to absolutise duration the
                // same way we do — a resumed HLS player only knows its
                // REMAINING time. See AudioHandoff.Metadata.itemDurationMs.
                // The file's length first, as contentDurationMs() reads it.
                itemDurationMs = listedDurationMs(item),
                session = stream,
                nowPlaying = viewModel.uiState.value.nowPlaying
                    ?: item?.let { tv.onscreen.android.playback.NowPlaying.of(it) },
            )
            // Detach the fragment-owned listener BEFORE parking. Once the
            // service owns the player, our `onPlaybackStateChanged` /
            // `onPlayerError` callbacks would fire against a destroyed
            // fragment (parentFragmentManager.popBackStack(), dialog
            // dismissals, …). The service installs its own auto-advance
            // listener on attach() — that's the right handler for the
            // service-owned phase of playback.
            playerListener?.let { exo.removeListener(it) }
            playerListener = null
            val gen = tv.onscreen.android.playback.AudioHandoff.park(exo, meta)
            // Started service so it survives the activity going away.
            // The service reads from AudioHandoff on its next attach()
            // and binds the parked player to a Media3 MediaSession,
            // which surfaces play/pause/skip on the system rail and
            // keeps the foreground notification alive. Started a moment
            // later, and only if nothing took the player back first: a
            // fragment replaced by one for the same item reclaims it
            // within milliseconds, and starting and stopping the service
            // in that window crashed the app (see startServiceWhenSettled).
            tv.onscreen.android.playback.AudioHandoff.startServiceWhenSettled(ctx, gen)
            true
        } catch (_: Exception) {
            tv.onscreen.android.playback.AudioHandoff.clear()
            // Not handed over after all: the session stays ours to end.
            stream?.let { viewModel.adoptSession(it) }
            false
        }
    }
}
