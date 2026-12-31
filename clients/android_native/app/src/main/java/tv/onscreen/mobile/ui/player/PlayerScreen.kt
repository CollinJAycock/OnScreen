package tv.onscreen.mobile.ui.player

import android.annotation.SuppressLint
import android.app.Activity
import android.app.PictureInPictureParams
import android.net.Uri
import android.os.Build
import android.util.Rational
import androidx.activity.compose.BackHandler
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.itemsIndexed
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.toggleable
import androidx.compose.foundation.verticalScroll
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.FlowRow
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.safeDrawing
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.automirrored.filled.List
import androidx.compose.material.icons.filled.Audiotrack
import androidx.compose.material.icons.filled.Bedtime
import androidx.compose.material.icons.filled.BookmarkAdd
import androidx.compose.material.icons.filled.Lyrics
import androidx.compose.material.icons.filled.Speed
import androidx.compose.material.icons.filled.FormatSize
import androidx.compose.material.icons.filled.PictureInPicture
import androidx.compose.material.icons.filled.Search
import androidx.compose.material.icons.filled.Send
import androidx.compose.material.icons.filled.Subtitles
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Switch
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.ui.platform.LocalResources
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.semantics
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableFloatStateOf
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.asImageBitmap
import androidx.compose.ui.layout.boundsInRoot
import androidx.compose.ui.layout.boundsInWindow
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalLayoutDirection
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.unit.LayoutDirection
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.hilt.navigation.compose.hiltViewModel
import androidx.media3.common.C
import androidx.media3.common.MediaItem
import androidx.media3.common.PlaybackException
import androidx.media3.common.PlaybackParameters
import androidx.media3.common.Player
import androidx.media3.common.Tracks
import androidx.media3.common.util.UnstableApi
import androidx.media3.common.util.Util
import androidx.media3.exoplayer.ExoPlayer
import androidx.media3.exoplayer.analytics.AnalyticsListener
import androidx.media3.exoplayer.audio.AudioSink
import androidx.media3.ui.PlayerControlView
import androidx.media3.ui.PlayerView
import kotlinx.coroutines.delay
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import tv.onscreen.mobile.data.model.AudioStream
import tv.onscreen.mobile.data.model.Marker
import tv.onscreen.mobile.data.model.OnlineSubtitle
import tv.onscreen.mobile.cast.CastEntryPoint
import tv.onscreen.mobile.cast.CastMediaInfo
import tv.onscreen.mobile.data.prefs.SubtitleStyle
import android.content.ComponentName
import android.os.Bundle
import android.view.KeyEvent
import androidx.compose.runtime.produceState
import androidx.core.content.ContextCompat
import androidx.media3.common.MediaMetadata
import androidx.media3.session.MediaController
import androidx.media3.session.MediaSession
import androidx.media3.session.SessionToken
import kotlinx.coroutines.suspendCancellableCoroutine
import tv.onscreen.mobile.R
import tv.onscreen.mobile.data.model.ItemDetail
import tv.onscreen.mobile.i18n.asString
import tv.onscreen.mobile.playback.ActiveVideoTracker
import tv.onscreen.mobile.playback.AudiobookSpeed
import tv.onscreen.mobile.playback.FullAccessSessionCallback
import tv.onscreen.mobile.playback.KeysOnlySessionPlayer
import tv.onscreen.mobile.playback.PlaybackService
import tv.onscreen.mobile.playback.withBufferProfile
import tv.onscreen.mobile.playback.withoutStuckDetection
import tv.onscreen.mobile.ui.LocalInPipMode
import tv.onscreen.mobile.ui.input.KeyShortcutHandler
import tv.onscreen.mobile.ui.item.BookmarkFormat
import java.util.UUID

@OptIn(UnstableApi::class)
@Composable
fun PlayerScreen(
    itemId: String,
    onClose: () -> Unit,
    onNext: (String) -> Unit,
    /** Start at 0:00 instead of the item's resume point. */
    fromStart: Boolean = false,
    /** Start exactly here instead (an audiobook bookmark), even when the
     *  item is already the one playing in the background. */
    startMs: Long? = null,
    /** Play this version (file) of the item — the detail page's pick. */
    fileId: String? = null,
    vm: PlayerViewModel = hiltViewModel(),
) {
    LaunchedEffect(itemId) { vm.prepare(itemId, fromStart, startMs, fileId) }
    val ui by vm.state.collectAsStateWithLifecycle()
    BackHandler(onBack = onClose)

    // Cellular gate: when the user has warn-on-cellular enabled and
    // we're on a metered network, block PlayerHost composition until
    // the user confirms. We do the check once after the source
    // resolves — connectivity changes mid-playback don't re-prompt
    // (re-entering the player is the right place for that retry).
    val context = LocalContext.current
    var cellularConfirmed by remember { mutableStateOf(false) }
    var cellularPromptVisible by remember { mutableStateOf(false) }
    // Not for an item the background service is already playing: nothing new
    // starts streaming, and its item may load after the player is showing
    // (see PlayerViewModel.bindToServiceItem) — an illustrated chapter's
    // picture stream would then swap the player out for this gate mid-play.
    val isVideo = !ui.playingInService && ui.item?.files?.firstOrNull()?.video_codec != null
    LaunchedEffect(ui.source, isVideo) {
        val source = ui.source
        if (source != null && isVideo && !cellularConfirmed && !cellularPromptVisible) {
            if (vm.shouldWarnCellular(source) && isOnCellular(context)) {
                cellularPromptVisible = true
            } else {
                cellularConfirmed = true
            }
        }
    }
    if (cellularPromptVisible) {
        AlertDialog(
            // No-op: a scrim tap or BACK shouldn't eject the user from
            // playback on an accidental touch — force an explicit
            // Continue/Cancel choice from the buttons below.
            onDismissRequest = {},
            title = { Text(stringResource(R.string.player_cellular_title)) },
            text = {
                Text(stringResource(R.string.player_cellular_body))
            },
            confirmButton = {
                TextButton(onClick = {
                    cellularPromptVisible = false
                    cellularConfirmed = true
                }) { Text(stringResource(R.string.action_continue)) }
            },
            dismissButton = {
                TextButton(onClick = onClose) { Text(stringResource(R.string.cancel)) }
            },
        )
    }

    Box(
        modifier = Modifier
            .fillMaxSize()
            .background(Color.Black),
        contentAlignment = Alignment.Center,
    ) {
        when {
            // Padded + centred: the admin-stop sentence ("Playback was
            // stopped by the server admin: …") runs to several lines. With a
            // way out on screen: the message alone on black left only the
            // system back gesture, which reads as a hung player. No Retry —
            // nothing here starts the item again, and most of what lands here
            // (an admin stop, a watch limit, a file the server can't read)
            // would only refuse again.
            ui.error != null -> Column(
                horizontalAlignment = Alignment.CenterHorizontally,
                modifier = Modifier.padding(24.dp),
            ) {
                // "Too many streams" over the server's sentence about the
                // user's concurrent-stream limit (StreamLimit).
                ui.errorTitle?.let { title ->
                    Text(
                        title.asString(),
                        color = Color.White,
                        style = MaterialTheme.typography.titleMedium,
                        textAlign = androidx.compose.ui.text.style.TextAlign.Center,
                        modifier = Modifier.semantics { heading() },
                    )
                    Spacer(Modifier.height(8.dp))
                }
                Text(
                    ui.error!!.asString(),
                    color = Color.White,
                    textAlign = androidx.compose.ui.text.style.TextAlign.Center,
                )
                Spacer(Modifier.height(16.dp))
                Button(onClick = onClose) { Text(stringResource(R.string.close)) }
            }
            ui.loading || ui.source == null -> CircularProgressIndicator()
            // Wait until the user has acknowledged cellular (or it
            // wasn't applicable). Without this gate, ExoPlayer fires
            // up + buffers before the dialog renders.
            isVideo && !cellularConfirmed -> CircularProgressIndicator()
            else -> PlayerHost(
                itemId = itemId,
                ui = ui,
                vm = vm,
                onClose = onClose,
                onNext = onNext,
                explicitStart = startMs != null,
            )
        }
    }
}

/** True when the active default network is cellular (or otherwise
 *  reports as metered). Used by the cellular-warn gate; falls
 *  back to false on any error so a misconfigured device doesn't
 *  see the prompt for every playback. */
private fun isOnCellular(context: android.content.Context): Boolean {
    return try {
        val cm = context.getSystemService(android.content.Context.CONNECTIVITY_SERVICE)
            as? android.net.ConnectivityManager ?: return false
        val net = cm.activeNetwork ?: return false
        val caps = cm.getNetworkCapabilities(net) ?: return false
        caps.hasTransport(android.net.NetworkCapabilities.TRANSPORT_CELLULAR) ||
            !caps.hasCapability(android.net.NetworkCapabilities.NET_CAPABILITY_NOT_METERED)
    } catch (_: Exception) {
        false
    }
}

@OptIn(UnstableApi::class, ExperimentalLayoutApi::class)
@Composable
private fun PlayerHost(
    itemId: String,
    ui: PlayerUiState,
    vm: PlayerViewModel,
    onClose: () -> Unit,
    onNext: (String) -> Unit,
    explicitStart: Boolean,
) {
    val context = LocalContext.current
    val source = ui.source!!
    val scope = rememberCoroutineScope()
    val itemType = ui.item?.type
    var showUpNext by remember { mutableStateOf(false) }
    val nextSibling = ui.nextSibling

    // Type-first audio detection — used by ActiveVideoTracker to gate
    // PiP, to pick the audio-vs-video layout, and to choose the player
    // backend. The offline-play synthetic ItemFile carries no codec
    // metadata, so a pure null-codec check would misclassify every
    // offline video as audio. A multi-file book's chapter is audio too,
    // even when its file carries a picture stream (an "illustrated"
    // edition's slideshow) — so it plays in the background service like
    // the book, and chains to the next chapter there.
    val codec = ui.item?.files?.firstOrNull()?.video_codec
    val isAudioOnly = when (itemType) {
        "track", "audiobook", "audiobook_chapter", "podcast" -> true
        "movie", "episode", "video", "photo" -> false
        null -> codec.isNullOrEmpty()
        else -> codec.isNullOrEmpty()
    }

    // Who OWNS playback (distinct from which LAYOUT renders, which stays
    // keyed on isAudioOnly). The background PlaybackService only plays
    // direct URLs — its auto-advance chains direct URLs too — so only
    // direct-play audio rides the service. Transcoded/remuxed audio
    // (PlaybackSource.Hls: DSD, ALAC, anything the device can't direct-
    // play) uses the screen-owned player exactly like video: correct HLS
    // handling, offset-aware progress, session teardown via the VM. The
    // trade is that it stops when the screen closes instead of playing in
    // the background. Before this gate, audio+Hls built NO player at all:
    // an eternal spinner with an orphaned server ffmpeg session behind it.
    // Also the service when it is ALREADY playing this item: the screen
    // followed the background queue onto it (see the transition follower
    // below). The queue plays the file directly, so even if this item's own
    // decision came back as a transcode, no second, screen-owned player may
    // start alongside it (and PlayerViewModel.prepare no longer starts that
    // transcode — for an item the service has current it binds at once,
    // before the item has even loaded; see bindToServiceItem).
    // The leaf actually playing: a container route (album → first / resumed
    // track) resolves to it in the VM. The service keys its queue on it.
    val playingId = ui.item?.id ?: itemId
    val alreadyInService = remember(playingId, source) { PlaybackService.currentItemId == playingId }
    val serviceAudio = isAudioOnly && (source is PlaybackSource.DirectPlay || alreadyInService)

    // Direct-play audio (music / audiobook / podcast) plays through the
    // background-capable PlaybackService via a MediaController, so it
    // survives this screen leaving the back stack and gets lockscreen /
    // Bluetooth / Android Auto controls + the OS now-playing widget.
    // Video keeps a screen-owned ExoPlayer (PiP is its background story).
    val audioController = rememberAudioController(
        enabled = serviceAudio,
        source = source,
        itemId = playingId,
        item = ui.item,
        explicitStart = explicitStart,
        bindOnly = ui.playingInService,
    )
    // MIME hint when we know the container — helps ExoPlayer pick the right
    // extractor for offline files where the file:// scheme carries no
    // Content-Type header.
    // An optimized version names its own container (an MP4, whatever the
    // source's): hinting the source's would point ExoPlayer at the wrong
    // extractor.
    val hintContainer = (source as? PlaybackSource.DirectPlay)?.container
        ?: ui.item?.files?.firstOrNull()?.container
    val containerHint = hintContainer?.let { c ->
        when (c.lowercase()) {
            "mp4", "m4v", "m4a", "m4b" -> "video/mp4"
            "mkv" -> "video/x-matroska"
            "webm" -> "video/webm"
            "mp3" -> "audio/mpeg"
            "flac" -> "audio/flac"
            "ogg" -> "audio/ogg"
            "wav" -> "audio/wav"
            "aac" -> "audio/aac"
            else -> null
        }
    }
    // The subtitles the picker offers for this source, and the ones the
    // player side-loads to make that true (see SubtitleTracks): on a remux /
    // transcode every subtitle comes in as a side-loaded WebVTT file, since
    // the server's HLS carries no text streams — without them the picker had
    // nothing to select there. Direct play reads the container's own streams
    // and side-loads only the attached ("downloaded") files.
    val isHls = source is PlaybackSource.Hls
    // An optimized version's MP4 carries no subtitles either: it takes them
    // side-loaded, as a session does.
    val sideLoadAll = isHls || source.isOptimized
    // A remux / transcode also lists the image-based streams: each plays its
    // OCR'd text version, else is burned into the video (see
    // PlayerViewModel.pickImageSubtitle). Direct play shows them from the
    // container.
    val subtitleRows = remember(ui.subtitleTracks, sideLoadAll, isHls) {
        SubtitleTracks.rows(ui.subtitleTracks, sideLoadAll, session = isHls)
    }
    val sideLoads = remember(ui.subtitleTracks, sideLoadAll) { SubtitleTracks.sideLoads(ui.subtitleTracks, sideLoadAll) }
    // The player before the one below, whose pause a switch keeps.
    val previous = remember { PreviousPlayer() }
    val videoPlayer: ExoPlayer? = remember(source, serviceAudio) {
        if (serviceAudio) {
            null
        } else ExoPlayer.Builder(context)
            .withoutStuckDetection()
            // Waits for 1.3.1's buffer before playing, not 1.9's thinner one:
            // a remux / transcode refills only as fast as the server makes it
            // (see BufferProfile).
            .withBufferProfile()
            // Render-time decoding for the side-loaded WebVTT (see
            // subtitleRenderersFactory) — Media3 1.4+ fails playback the moment
            // one is selected without it.
            .setRenderersFactory(subtitleRenderersFactory(context))
            .build().apply {
            setMediaSource(playerMediaSource(context, source, containerHint, sideLoads))
            // The one start seek, set before prepare. HLS: into the stream,
            // to the requested content time (see PlaybackSource.Hls.startMs) —
            // an ABR session covers the whole file, so its 0 played a resume
            // from the top. An audio-track switch lands here too (new source,
            // new player); a side-load swap and a retry keep the position.
            // A start of 0 holds on HLS only through the source's live
            // configuration (see hlsMediaItem): the player moves a 0 to the
            // live window's default, which is otherwise near the live edge.
            // Later trips to that default go through HlsSessionPlayer.
            val startMs = when (source) {
                is PlaybackSource.DirectPlay -> source.startMs
                is PlaybackSource.Hls -> source.startMs
            }
            // Apply server-side language preferences once at prepare
            // time. ExoPlayer's track selector handles direct-play
            // language switches; a remux / transcode carries the one
            // audio stream its session started with (the preferred
            // language's, see PlayerViewModel), so this is a no-op there.
            ui.preferredAudioLang?.let { lang ->
                trackSelectionParameters = trackSelectionParameters.buildUpon()
                    .setPreferredAudioLanguage(lang)
                    .build()
            }
            // The preferred subtitle is picked by the app and selected as
            // itself (preferenceChoice, below), the web's rule in each mode;
            // text stays off until its track loads, and when there is none —
            // even for a track the file flags default. Not while a subtitle
            // is burned into the picture: text on top of it would show every
            // line twice.
            ui.preferredSubtitleLang?.takeIf { ui.burnedSubtitleIndex == null }?.let {
                trackSelectionParameters = trackSelectionParameters.buildUpon()
                    .setTrackTypeDisabled(C.TRACK_TYPE_TEXT, true)
                    .build()
            }
            // Manage audio focus so starting a video pauses music playing
            // in the background through PlaybackService (which also handles
            // focus) — without this the two streams overlap. Also makes
            // video duck/pause for calls and other media, as expected.
            setAudioAttributes(
                androidx.media3.common.AudioAttributes.Builder()
                    .setUsage(androidx.media3.common.C.USAGE_MEDIA)
                    .setContentType(androidx.media3.common.C.AUDIO_CONTENT_TYPE_MOVIE)
                    .build(),
                /* handleAudioFocus = */ true,
            )
            seekTo(startMs)
            if (!isAudioOnly) setPlaybackSpeed(ui.videoSpeed)
            prepare()
            // A switch (audio track, night mode, a faster speed) carries on
            // from the player before: paused, if that was.
            playWhenReady = previous.player?.takeIf { vm.isSwappedOut(previous.source) }?.playWhenReady ?: true
            previous.player = this
            previous.source = source
        }
    }
    // A subtitle downloaded mid-play ("Find more online…") changes the list
    // without changing the source. Swap the SAME player onto a source with the
    // new side-load, where it is now, so the track can be picked at once. Not
    // a new player: that would end this one — a 'stopped' report, which also
    // makes the server drop the stream session this player is reading.
    val loadedSideLoads = remember(videoPlayer) { mutableStateOf(sideLoads) }
    LaunchedEffect(videoPlayer, sideLoads) {
        val p = videoPlayer ?: return@LaunchedEffect
        if (sideLoads == loadedSideLoads.value) return@LaunchedEffect
        loadedSideLoads.value = sideLoads
        p.setMediaSource(playerMediaSource(context, source, containerHint, sideLoads), p.currentPosition)
        p.prepare()
    }
    // A remux / transcode session's player goes through HlsSessionPlayer,
    // which keeps Media3 off the live window's default position (see there).
    // A prepare after an error builds its source anew, with the side-loads
    // loaded by then.
    val screenPlayer: Player? = remember(videoPlayer) {
        val exo = videoPlayer ?: return@remember null
        if (source is PlaybackSource.Hls) {
            HlsSessionPlayer(
                exo,
                seekBeyond = { sessionMs -> vm.seekBeyondSession(sessionMs + vm.hlsOffsetMs) },
            ) { playerMediaSource(context, source, containerHint, loadedSideLoads.value) }
        } else {
            exo
        }
    }

    // Unified Player the rest of this screen drives: the screen-owned
    // ExoPlayer for video (through HlsSessionPlayer on a remux / transcode),
    // or the background MediaController for audio.
    // Null only while the audio controller is still connecting.
    val player: Player = (screenPlayer ?: audioController) ?: run {
        Box(modifier = Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
            CircularProgressIndicator(color = Color.White)
        }
        return
    }

    // A video's speed is set by the toolbar's own control, which starts a
    // session that keeps up when it must (see withoutSpeedCommand).
    val ownsVideo = !serviceAudio && !isAudioOnly

    // What the PlayerView's controls see: on a remux / transcode session the
    // content's clock (position from the file's start, the file's length)
    // rather than the session's, which starts at 0 where the viewer resumed
    // and grows as the server writes it. See ContentTimePlayer.
    val viewPlayer: Player = remember(player, source, ownsVideo) {
        val timed = if (source is PlaybackSource.Hls) {
            ContentTimePlayer(
                inner = player,
                offsetMs = { vm.hlsOffsetMs },
                contentLengthMs = { vm.contentDurationMs(player.duration, false) },
                seekOutside = { contentMs -> vm.seekBeyondSession(contentMs) },
            )
        } else {
            player
        }
        if (ownsVideo) withoutSpeedCommand(timed) else timed
    }

    // Keyboard (Chromebooks, tablets with a keyboard): Space / K play-pause,
    // Left / J and Right / L the same skips as the on-screen buttons, M mute.
    // Esc is Back (MainActivity). Seeks go through viewPlayer so a remux /
    // transcode session seeks in content time and can leave the session,
    // like the seek bar.
    KeyShortcutHandler { e ->
        when (e.keyCode) {
            KeyEvent.KEYCODE_SPACE, KeyEvent.KEYCODE_K -> {
                if (e.repeatCount == 0) Util.handlePlayPauseButtonAction(viewPlayer)
                true
            }
            KeyEvent.KEYCODE_DPAD_LEFT, KeyEvent.KEYCODE_J -> {
                viewPlayer.seekTo((viewPlayer.currentPosition - viewPlayer.seekBackIncrement).coerceAtLeast(0))
                true
            }
            KeyEvent.KEYCODE_DPAD_RIGHT, KeyEvent.KEYCODE_L -> {
                val target = viewPlayer.currentPosition + viewPlayer.seekForwardIncrement
                val length = viewPlayer.duration
                viewPlayer.seekTo(if (length != C.TIME_UNSET && length > 0) target.coerceAtMost(length) else target)
                true
            }
            KeyEvent.KEYCODE_M -> {
                if (e.repeatCount == 0) viewPlayer.volume = if (viewPlayer.volume > 0f) 0f else 1f
                true
            }
            else -> false
        }
    }

    // A screen bound to the item the service is playing shows before that
    // item has loaded (PlayerViewModel.bindToServiceItem). Until it has, the
    // service's own metadata says what kind of item it is, so a book still
    // gets its speed control and the sleep timer's end-of-chapter mode.
    val kind = itemType ?: if (serviceAudio) serviceItemType(player) else null

    // The service's queue entry names the item's album or book. With that
    // already fetched (the page the player came from, the previous track's
    // cover), the cover shows at once: a screen that followed the queue to
    // the next track used to wait for the track to load first.
    LaunchedEffect(player, playingId, serviceAudio) {
        if (serviceAudio && player.currentMediaItem?.mediaId == playingId) {
            vm.primeArtwork(playingId, serviceItemType(player), serviceParentId(player))
        }
    }

    // Tell MainActivity whether to auto-enter PiP on
    // onUserLeaveHint. We mark "playing" only for video so audio
    // playback doesn't collapse to a black PiP window when the
    // user navigates home.
    DisposableEffect(isAudioOnly) {
        ActiveVideoTracker.set(!isAudioOnly)
        onDispose {
            ActiveVideoTracker.set(false)
            // Drop the source-rect hint along with the playing flag —
            // a stale rect would still be applied to setSourceRectHint
            // even when no video is on screen, which can confuse the
            // PiP animation on the next player session.
            ActiveVideoTracker.setSourceRect(null)
        }
    }

    // PiP mode (set by MainActivity.onPictureInPictureModeChanged
    // via the LocalInPipMode composition local). When true, hide
    // every UI affordance — the player surface keeps rendering
    // because Android composites it into the PiP window directly,
    // but overlays / dialogs / the built-in controller would just
    // clutter the floating frame.
    val inPip = LocalInPipMode.current

    // Chromecast. The controller is app-lifetime (casting carries on after
    // this screen closes); this screen starts casts, shows the remote
    // controls for the item it plays, and steps aside for the receiver.
    val castController = remember {
        dagger.hilt.android.EntryPointAccessors
            .fromApplication(context.applicationContext, CastEntryPoint::class.java)
            .castPlaybackController()
    }
    val castState by castController.state.collectAsStateWithLifecycle()
    val castingThis = castState.itemId == playingId
    // This screen handed the item to (or found it on) the receiver: when that
    // ends, the phone picks it up where the receiver left it.
    var castFromHere by remember(playingId) { mutableStateOf(false) }
    LaunchedEffect(castingThis) {
        if (castingThis) {
            castFromHere = true
            // Never both at once.
            player.pause()
        }
    }
    LaunchedEffect(castingThis, castState.loaded) {
        // The cast's session superseded this player's remux / transcode on
        // the server (one session per user and item): stop loading from it
        // rather than fail on its next segment.
        if (castingThis && castState.loaded && source is PlaybackSource.Hls) player.stop()
    }
    LaunchedEffect(castState.ended) {
        val ended = castState.ended ?: return@LaunchedEffect
        if (ended.itemId != playingId || !castFromHere) return@LaunchedEffect
        castController.consumeEnded()
        castFromHere = false
        // Played to the end on the receiver: nothing to pick up here.
        if (ended.finished) return@LaunchedEffect
        if (source is PlaybackSource.Hls || (vm.nightModeWanted && ui.nightModeOffered)) {
            // Its session is gone: a fresh one, from where the cast stopped.
            // A file played directly starts over too when night mode is on:
            // it may have been switched on while casting.
            previous.player = null
            vm.resumeAfterCast(ended.positionMs)
        } else {
            player.seekTo((ended.positionMs - vm.hlsOffsetMs).coerceAtLeast(0))
        }
    }

    // Pause screen-owned VIDEO when the app stops (screen off, or the user
    // switches apps without PiP). The screen-owned player has no
    // notification (its media session only takes the keys, and starts
    // nothing while the screen is down), so audio kept playing from a black
    // screen with no lockscreen control and no way to stop it short of
    // returning to the app — while still burning a transcode session. PiP
    // is exempt: it is on screen with its own controls. Service audio is
    // exempt too — background playback is the point there, and it has a
    // real notification.
    if (!serviceAudio) {
        val lifecycleOwner = androidx.lifecycle.compose.LocalLifecycleOwner.current
        DisposableEffect(lifecycleOwner, player, inPip) {
            // Two triggers, because neither covers the other.
            //
            // ON_STOP handles leaving the app (home, app switch). It does NOT
            // fire on screen-off for every device: one with an always-on
            // display goes to "Dozing" with the activity still STARTED, and a
            // Galaxy S24 kept emitting progress beacons for the entire
            // screen-off window — video playing audibly to a dark screen, the
            // reported bug.
            //
            // ACTION_SCREEN_OFF closes that gap and is deliberately used
            // INSTEAD of ON_PAUSE: entering PiP also delivers ON_PAUSE, and
            // isInPictureInPictureMode is not yet true at that moment, so an
            // ON_PAUSE handler pauses the video exactly as the PiP window
            // opens. A real screen-off never races PiP, since PiP only
            // matters while the screen is on.
            // ON_STOP, with PiP exempt (PiP keeps the activity STARTED, so
            // this never fires while the floating window is up — no race with
            // the PiP transition, unlike an ON_PAUSE handler).
            //
            // Verified on device: pressing power delivers ON_PAUSE then
            // ON_STOP, and the beacon loop reports playWhenReady=false
            // afterwards. An earlier round of "fixes" here chased a phantom —
            // the test device was running a months-old build under a stale
            // package id, so nothing being tried was ever installed.
            val observer = androidx.lifecycle.LifecycleEventObserver { _, event ->
                if (event == androidx.lifecycle.Lifecycle.Event.ON_STOP && !inPip) {
                    player.pause()
                }
            }
            lifecycleOwner.lifecycle.addObserver(observer)

            // Belt-and-braces for OEMs that keep the activity STARTED behind
            // an always-on display, where ON_STOP above would not arrive.
            // != STATE_ON covers OFF, DOZE and DOZE_SUSPEND. Harmless when
            // ON_STOP does fire — pause() is idempotent.
            val dm = context.getSystemService(android.content.Context.DISPLAY_SERVICE)
                as android.hardware.display.DisplayManager
            val displayListener = object : android.hardware.display.DisplayManager.DisplayListener {
                override fun onDisplayAdded(displayId: Int) {}
                override fun onDisplayRemoved(displayId: Int) {}
                override fun onDisplayChanged(displayId: Int) {
                    if (displayId != android.view.Display.DEFAULT_DISPLAY) return
                    val state = dm.getDisplay(displayId)?.state ?: return
                    if (state != android.view.Display.STATE_ON) player.pause()
                }
            }
            dm.registerDisplayListener(displayListener, null)

            onDispose {
                lifecycleOwner.lifecycle.removeObserver(observer)
                dm.unregisterDisplayListener(displayListener)
            }
        }
    }
    // Closing the player ends playback for every item type. The
    // earlier audio-handoff to a MediaSessionService was removed —
    // the simpler "back stops playback" model matches what users
    // expect (and avoided a class of foreground-service-startup
    // crashes the handoff was introducing).
    val keysLifecycle = androidx.lifecycle.compose.LocalLifecycleOwner.current
    DisposableEffect(player, serviceAudio) {
        // A screen-owned player gets a media session of its own, for the
        // media keys: without one, PlaybackService's was the app's only
        // session, and a headset / Bluetooth play key during a video
        // restarted an ended or paused book underneath it (see
        // VideoMediaKeys.kt). Only a MediaSessionService posts a
        // notification, so this adds none. It sees the item through
        // KeysOnlySessionPlayer, which keeps the url (a transcode token)
        // out of the platform session. A fresh id each time: ids must be
        // unique per process, and the service's session has the default.
        val keySession = if (serviceAudio) null else {
            // Keys start playback only while the screen is up (STARTED, which
            // PiP keeps): in the background the video is paused, and there is
            // nothing on screen to stop sound a headset key would start.
            val onScreen = {
                keysLifecycle.lifecycle.currentState.isAtLeast(androidx.lifecycle.Lifecycle.State.STARTED)
            }
            // The application context, like the audio controller's (see
            // rememberAudioController): the session may register a media-button
            // receiver on its context and unregisters it on release, which must
            // not depend on the Activity still being alive.
            val keyPlayer = if (isAudioOnly) player else withoutSpeedCommand(player)
            MediaSession.Builder(context.applicationContext, KeysOnlySessionPlayer(keyPlayer, onScreen))
                .setId("video-" + UUID.randomUUID())
                .setCallback(FullAccessSessionCallback())
                .build()
        }
        onDispose {
            // The session goes first, so it never outlives the player it
            // forwards to.
            keySession?.release()
            // Screen-owned players (video AND transcoded audio) are freed
            // here. Service audio: the MediaController is released by
            // rememberAudioController's awaitDispose, and leaving the
            // screen must NOT stop the background service player.
            if (!serviceAudio) player.release()
        }
    }

    // Cross-device resume: when another of the user's devices reports
    // progress for this item, the VM emits a position to seek to.
    // We consume + clear so a recomposition doesn't seek twice off
    // the same emission.
    val remoteResume by vm.remoteResumeMs.collectAsStateWithLifecycle()
    LaunchedEffect(remoteResume) {
        val target = remoteResume ?: return@LaunchedEffect
        val playerTarget = (target - vm.hlsOffsetMs).coerceAtLeast(0L)
        player.seekTo(playerTarget)
        vm.clearRemoteResume()
    }

    // EOS handling — episodes surface the Up Next overlay (or pop
    // the back stack if there's no next), tracks chain silently to
    // the next track without an overlay (the lead-in countdown
    // would clip the song's outro fade).
    DisposableEffect(player, itemType, nextSibling, serviceAudio) {
        if (serviceAudio) {
            // Service-owned audio auto-advances inside PlaybackService (it
            // owns the queue + chaining); the screen doesn't drive
            // end-of-track — it follows the queue (below). Screen-owned audio
            // (HLS) falls through to the listener here — its "track" branch
            // chains via onNext, which re-decides the next item and correctly
            // tears down this one.
            onDispose { }
        } else {
            val listener = object : Player.Listener {
                override fun onPlaybackStateChanged(state: Int) {
                    if (state == Player.STATE_ENDED) {
                        val nx = nextSibling
                        when {
                            nx == null -> onClose()
                            itemType == "track" -> onNext(nx.id)
                            else -> showUpNext = true
                        }
                    }
                }
            }
            player.addListener(listener)
            onDispose { player.removeListener(listener) }
        }
    }

    if (serviceAudio) {
        // The screen FOLLOWS the service's queue: when it moves to another
        // track (gapless hand-off, next / previous here or on the lock
        // screen), re-open the player on that track so title, lyrics and
        // badges match what's audible. The follow is flagged
        // (AudioQueueFollow) so the new screen binds to the queue as-is
        // rather than treating it as a "play this" request. Also runs once on
        // attach: a screen that composed after the service had already moved
        // on (a quick double-skip) catches up.
        DisposableEffect(player, playingId) {
            fun follow(id: String?) {
                if (!id.isNullOrEmpty() && id != playingId) {
                    // A running sleep timer goes along to the next screen —
                    // it lives in this one's ViewModel, which is about to go.
                    vm.handOffSleepTimer(id)
                    AudioQueueFollow.expect(id)
                    onNext(id)
                }
            }
            follow(player.currentMediaItem?.mediaId)
            val listener = object : Player.Listener {
                override fun onMediaItemTransition(mediaItem: MediaItem?, reason: Int) {
                    // Played off the end of the item into the next one — a
                    // gapless queue never reports STATE_ENDED in between, so
                    // this is where an end-of-item timer is due.
                    if (reason == Player.MEDIA_ITEM_TRANSITION_REASON_AUTO && vm.sleepsAtItemEnd()) {
                        vm.onPlayerEnded()
                    }
                    follow(mediaItem?.mediaId)
                }
            }
            player.addListener(listener)
            onDispose { player.removeListener(listener) }
        }
        // Background audio an admin stopped (Now Playing → Stop): the service
        // halts itself and drops the queue; show the admin's message here,
        // the same way a stopped video does.
        LaunchedEffect(Unit) {
            tv.onscreen.mobile.playback.BackgroundAudioEvents.adminStops.collect { stop ->
                vm.onStreamRefusedByAdminStop(stop.message)
            }
        }
    }

    // Lead-in Up Next overlay for episodes — surfaces in the last
    // ~25s of the stream so the user can confirm before the credits
    // finish (25 s on the clock: twice that much video at 2x). Skipped for
    // tracks (see EOS handler).
    // Dismissing the overlay has to STICK for the rest of the item. The
    // poll below re-evaluates every second inside the same 25 s window, so
    // without this the overlay reappeared immediately after every dismiss —
    // it could not be closed at all until the episode ended. Reset when the
    // item changes so the next episode gets its own lead-in.
    var upNextDismissed by remember(itemId) { mutableStateOf(false) }
    LaunchedEffect(player, itemType, nextSibling, upNextDismissed) {
        if (itemType != "episode" || nextSibling == null) return@LaunchedEffect
        if (upNextDismissed) return@LaunchedEffect
        // Captured with the player, like the progress reporter's offset.
        val offsetMs = vm.hlsOffsetMs
        while (isActive) {
            delay(1000)
            // In content time, against the CONTENT duration: on a remux /
            // transcode the player's duration is only what the server has
            // produced so far (see ContentDuration), so "25 s left" read true
            // whenever playback caught up with ffmpeg — the overlay popped up
            // minutes into the episode. Unknown duration: no lead-in (the
            // end-of-stream handler still offers the next episode).
            val dur = contentDurationOf(player, source, vm)
            val pos = player.currentPosition + offsetMs
            if (dur > 0) {
                val remaining = dur - pos
                if (remaining in 0..VideoSpeed.upNextLeadMs(player.playbackParameters.speed) && !showUpNext) {
                    showUpNext = true
                }
            }
        }
    }

    // Progress reporting — fires every 10s while playing, plus a
    // final "stopped" event when the screen leaves the back stack.
    // Same cadence the TV client uses; keeps the resume marker fresh
    // for cross-device handoff. The terminal "stopped" goes through
    // reportProgressFinal (app-lifetime scope): a track that
    // auto-advances pops this screen — cancelling the VM scope — at
    // the same instant we report, and that's the event the server
    // scrobbles on, so it must outlive the teardown.
    // Reported against the item PLAYING (playingId), not the route's: Play on
    // a show or season routes here with the container's id and the VM plays
    // an episode of it — reporting the container's id put the episode's
    // progress on the show, and the episode never got a resume point.
    DisposableEffect(playingId, source, serviceAudio) {
        if (serviceAudio) {
            // PlaybackService owns 'playing'/'stopped' reporting for
            // service audio so it survives this screen — and the whole
            // app — going away while music keeps playing in the
            // background. Screen-owned audio (HLS) reports below, where
            // offsetAtStart makes the positions content-absolute.
            onDispose { }
        } else {
            // Capture the offset THIS player was started with. Reading
            // vm.hlsOffsetMs at dispose time was wrong on an audio-track
            // switch: adoptSession has already set the field for the NEW
            // session to (old position + old offset), so the terminal report
            // for the OLD player came out at roughly double the true
            // position — far enough to cross the server's watched threshold
            // and corrupt the resume marker. The effect is keyed on `source`,
            // so each player generation captures its own correct offset.
            val offsetAtStart = vm.hlsOffsetMs
            val job = scope.launch {
                while (isActive) {
                    delay(10_000)
                    if (player.playWhenReady && player.duration > 0) {
                        val pos = player.currentPosition + offsetAtStart
                        // Content duration, never the player's on a remux /
                        // transcode: that session's playlist grows as the
                        // server works (and a resumed one covers only the
                        // rest of the file), so pairing a content-absolute
                        // position with it read as far further through the
                        // film than it was — a resumed movie was marked
                        // watched, its resume point cleared, four minutes in.
                        // Unknown (0): the beat goes without a duration to a
                        // server that takes that, and is skipped otherwise
                        // (see PlayerViewModel.reportProgress).
                        vm.reportProgress(
                            playingId, pos, contentDurationOf(player, source, vm), "playing",
                        )
                    }
                }
            }
            onDispose {
                job.cancel()
                // An audio-track switch replaced this source: playback goes
                // on in the new session, and this player reports nothing on
                // its way out (see PlayerViewModel.swappedOut).
                if (vm.swappedOut(source)) return@onDispose
                // The item plays on a Chromecast now, which reports for it: a
                // 'stopped' from here would make the server drop the cast's
                // session (it drops every stream session of the item).
                if (castController.isCasting(playingId)) return@onDispose
                if (player.duration > 0) {
                    val pos = player.currentPosition + offsetAtStart
                    vm.reportProgressFinal(
                        playingId, pos, contentDurationOf(player, source, vm),
                    )
                }
            }
        }
    }

    var showAudioPicker by remember { mutableStateOf(false) }
    var showSubtitlePicker by remember { mutableStateOf(false) }
    var showSubtitleStyle by remember { mutableStateOf(false) }
    var showSleepTimer by remember { mutableStateOf(false) }
    var showLyrics by remember { mutableStateOf(false) }
    var showChapters by remember { mutableStateOf(false) }
    var showSpeed by remember { mutableStateOf(false) }
    // Position (content time) the Add-bookmark dialog was opened at; null
    // while it's closed. Captured on tap — the moment the listener wants —
    // not when they finish typing a note.
    var bookmarkAtMs by remember { mutableStateOf<Long?>(null) }

    // Audiobooks: listening speed. The label reads the live value off the
    // player (a MediaController mirrors the service player), so it shows
    // what's audible whoever set it — this screen, the saved speed the
    // service applied, or the lock screen.
    val bookSpeed = AudiobookSpeed.hasSpeed(kind)
    var playerSpeed by remember(player) { mutableFloatStateOf(player.playbackParameters.speed) }
    DisposableEffect(player) {
        val listener = object : Player.Listener {
            override fun onPlaybackParametersChanged(playbackParameters: PlaybackParameters) {
                playerSpeed = playbackParameters.speed
            }
        }
        player.addListener(listener)
        onDispose { player.removeListener(listener) }
    }
    // A screen-owned player (a book the server transcodes) gets the book's
    // speed here once it's known; PlaybackService applies it to its own.
    LaunchedEffect(player, serviceAudio, bookSpeed, ui.listeningRate) {
        if (serviceAudio || !bookSpeed) return@LaunchedEffect
        ui.listeningRate?.let { player.setPlaybackSpeed(it) }
    }
    // Video: the speed picked here. Sound sent on undecoded, to a receiver
    // that decodes it itself, can't be sped up (Media3 plays it at 1x,
    // whatever is set), so the control goes while it is, and the speed comes
    // back with the next track that is decoded here.
    var bitstreaming by remember(player) { mutableStateOf(false) }
    DisposableEffect(videoPlayer) {
        val listener = object : AnalyticsListener {
            override fun onAudioTrackInitialized(
                eventTime: AnalyticsListener.EventTime,
                audioTrackConfig: AudioSink.AudioTrackConfig,
            ) {
                bitstreaming = !Util.isEncodingLinearPcm(audioTrackConfig.encoding)
            }
        }
        videoPlayer?.addAnalyticsListener(listener)
        onDispose { videoPlayer?.removeAnalyticsListener(listener) }
    }
    LaunchedEffect(player, ownsVideo, ui.videoSpeed, bitstreaming) {
        if (ownsVideo) player.setPlaybackSpeed(ui.videoSpeed)
    }
    // Not while a Chromecast plays it: the receiver has its own clock.
    val videoSpeedOffered = ownsVideo && !castingThis && !bitstreaming
    // Night mode or a speed the server turned out not to do.
    LaunchedEffect(vm) {
        vm.notices.collect { notice ->
            android.widget.Toast.makeText(context, notice.text, android.widget.Toast.LENGTH_LONG).show()
        }
    }
    // A subtitle burn-in the server refused (or a session that didn't start):
    // the stream playing carries on.
    LaunchedEffect(vm) {
        vm.burnInFailures.collect { failure ->
            val msg = when (failure) {
                BurnInFailure.UNSUPPORTED -> R.string.subtitles_burn_in_unsupported
                BurnInFailure.UNAVAILABLE -> R.string.subtitles_burn_in_unavailable
                BurnInFailure.SERVER -> R.string.subtitles_burn_in_server
                BurnInFailure.FAILED -> R.string.subtitles_burn_in_failed
            }
            android.widget.Toast.makeText(context, msg, android.widget.Toast.LENGTH_LONG).show()
        }
    }
    LaunchedEffect(vm) {
        vm.bookmarkNotices.collect { notice ->
            // Resolved at the moment the one-shot notice fires, never cached
            // across compositions, so the Configuration-staleness this lint
            // check (Compose UI 1.11+) guards against can't happen here.
            // LocalResources.current would be captured by this long-lived
            // effect and be the stale one.
            @SuppressLint("LocalContextGetResourceValueCall")
            val msg = when (notice) {
                is BookmarkNotice.Added -> context.getString(
                    R.string.bookmark_added,
                    ChapterNav.formatStart(notice.positionMs),
                )
                BookmarkNotice.LimitReached -> context.getString(R.string.bookmark_limit)
                BookmarkNotice.Unsupported -> context.getString(R.string.bookmark_unsupported)
                BookmarkNotice.Failed -> context.getString(R.string.bookmark_add_failed)
            }
            android.widget.Toast.makeText(context, msg, android.widget.Toast.LENGTH_SHORT).show()
        }
    }

    // Runtime playback error + buffering state. PlayerViewModel only
    // surfaces prepare-time errors (PlayerUiState.error); a mid-stream
    // ExoPlayer failure (network drop, bad segment) otherwise freezes on
    // a black frame with no feedback. Track both off the player itself.
    var playbackError by remember { mutableStateOf<PlaybackException?>(null) }
    var isBuffering by remember { mutableStateOf(false) }
    DisposableEffect(player) {
        // Seed from the current state so a player that's already
        // buffering/errored when this attaches reflects immediately.
        isBuffering = player.playbackState == Player.STATE_BUFFERING
        playbackError = player.playerError
        val listener = object : Player.Listener {
            override fun onPlayerError(error: PlaybackException) {
                // An admin stop refuses this stream's media requests with
                // 403 PLAYBACK_STOPPED: end playback with the admin's
                // message instead of the generic error overlay.
                val stopped = playbackStoppedMessage(error)
                if (stopped != null) {
                    vm.onStreamRefusedByAdminStop(stopped)
                    return
                }
                // The concurrent-stream limit, met at the stream itself: the
                // same "Too many streams" as at the decision — no retry, and
                // not an optimized fallback (that would be refused too).
                val limited = streamLimitMessage(error)
                if (limited != null) {
                    vm.onStreamLimited(limited)
                    return
                }
                // A direct play the server refused with 409
                // TRANSCODE_REQUIRED (it converts this file for this user):
                // the VM asks for a transcode once (a new source, so a new
                // player).
                if (transcodeRequired(error) && vm.escalateFromDirectPlay(player.currentPosition + vm.hlsOffsetMs)) {
                    return
                }
                // An optimized version that won't play: the VM moves to the
                // source's own verdict once (a new source, so a new player).
                if (source.isOptimized && vm.fallBackFromOptimized(player.currentPosition + vm.hlsOffsetMs)) {
                    return
                }
                playbackError = error
            }
            override fun onPlaybackStateChanged(playbackState: Int) {
                isBuffering = playbackState == Player.STATE_BUFFERING
                // A successful (re)prepare clears any stale error overlay.
                if (playbackState == Player.STATE_READY) playbackError = null
            }
        }
        player.addListener(listener)
        onDispose { player.removeListener(listener) }
    }

    // Mirror the built-in PlayerView controller's visibility. The
    // Media3 controller fades in on tap and auto-hides after a few
    // seconds — our overlay toolbar (subtitles / sleep timer / PiP /
    // cast) follows the same edge so it doesn't sit floating on the
    // video frame the whole time. Wired below in the PlayerView
    // factory via setControllerVisibilityListener.
    var controlsVisible by remember { mutableStateOf(true) }
    val sleepTimer by vm.sleepTimer.collectAsStateWithLifecycle()
    val sleepTimerFired by vm.sleepTimerFired.collectAsStateWithLifecycle()
    // When the sleep-timer countdown ends, the VM raises the
    // sleepTimerFired edge. We pause the player from the UI side
    // (the VM doesn't reach into ExoPlayer), then ack so the next
    // timer can fire cleanly.
    // Also hand the VM a direct pause action: the flow below is collected
    // with lifecycle awareness, so with the screen off (the timer's whole
    // point) nothing consumes the edge and playback runs on. The VM calls
    // this from its own coroutine, independent of UI lifecycle. The same
    // hooks give the end-of-chapter watch the content position and speed.
    DisposableEffect(player) {
        vm.setSleepTimerHooks(
            SleepTimerHooks(
                positionMs = { player.currentPosition + vm.hlsOffsetMs },
                speed = { player.playbackParameters.speed },
                pause = { player.pause() },
            ),
        )
        onDispose { vm.setSleepTimerHooks(null) }
    }
    LaunchedEffect(sleepTimerFired) {
        if (sleepTimerFired) {
            player.pause()
            vm.consumeSleepTimerFired()
        }
    }
    // EndOfTrack / EndOfChapter: subscribe to player state and forward
    // STATE_ENDED to the VM so it can raise the fired edge; seeks re-aim an
    // end-of-chapter timer at the chapter landed in. Listener removed on
    // composition leave so we don't double-attach.
    DisposableEffect(player) {
        val listener = object : Player.Listener {
            override fun onPlaybackStateChanged(playbackState: Int) {
                if (playbackState == Player.STATE_ENDED) vm.onPlayerEnded()
            }

            override fun onPositionDiscontinuity(
                oldPosition: Player.PositionInfo,
                newPosition: Player.PositionInfo,
                reason: Int,
            ) {
                if (reason == Player.DISCONTINUITY_REASON_SEEK) {
                    vm.onSleepTimerSeek(newPosition.positionMs + vm.hlsOffsetMs)
                }
            }
        }
        player.addListener(listener)
        onDispose { player.removeListener(listener) }
    }

    // The viewer's subtitle pick on this screen; null until they make one (the
    // saved preference applies). Re-applied whenever the player's tracks
    // change: a track override names one player's track, and an audio-track
    // switch on a remux / transcode builds a NEW player (a new session), whose
    // prepare-time preference would otherwise silently replace the pick — as
    // would a picked side-load that hadn't loaded when it was chosen.
    var subtitleChoice by remember { mutableStateOf<SubtitleChoice?>(null) }
    val currentSubtitleRows by rememberUpdatedState(subtitleRows)
    // The saved preference's pick (see the prepare-time comment above):
    // applied like a viewer's pick, which outranks it. Resolved each time it
    // applies, against the audio playing then — the "foreign" mode follows
    // its language, so a direct-play audio switch (only the player's tracks
    // change) re-picks too; a remux / transcode's switch is a new player.
    // A track, Off when none fits, or null with no preferred language (the
    // player's defaults).
    val subtitlePref by rememberUpdatedState(
        ui.preferredSubtitleLang?.takeIf { it.isNotBlank() }?.let { it to ui.subtitleMode },
    )
    val playingAudio by rememberUpdatedState(PlayingAudio(ui.audioStreams, ui.sessionAudioRow, ui.preferredAudioLang, ui.optimizedAudioLanguage))
    fun preferenceChoice(): SubtitleChoice? {
        val (lang, mode) = subtitlePref ?: return null
        val audioLang = playingAudio.language(player, isHls, source.isOptimized)
        return SubtitleTracks.preferred(currentSubtitleRows, lang, mode, audioLang, session = isHls)
            ?.let { SubtitleChoice.Track(it.trackId) } ?: SubtitleChoice.Off
    }
    // A subtitle burned into the picture keeps text tracks off, whatever the
    // pick: a text track on top would show every line twice.
    val burnedIn by rememberUpdatedState(ui.burnedSubtitleIndex != null)
    fun effectiveChoice(): SubtitleChoice? = if (burnedIn) SubtitleChoice.Off else subtitleChoice ?: preferenceChoice()
    DisposableEffect(player) {
        effectiveChoice()?.let { SubtitleSelection.apply(player, it, currentSubtitleRows) }
        val listener = object : Player.Listener {
            override fun onTracksChanged(tracks: Tracks) {
                effectiveChoice()?.let { SubtitleSelection.apply(player, it, currentSubtitleRows) }
            }
        }
        player.addListener(listener)
        onDispose { player.removeListener(listener) }
    }

    // Subtitle style is read once per render and pushed into the
    // SubtitleView on every change. The PlayerView reference is held
    // in a remember so the AndroidView factory and the LaunchedEffect
    // both see the same instance.
    val subtitleStyle by vm.subtitleStyle.collectAsStateWithLifecycle(initialValue = SubtitleStyle.DEFAULT)
    val playerViewRef = remember { mutableStateOf<PlayerView?>(null) }
    LaunchedEffect(subtitleStyle, playerViewRef.value) {
        playerViewRef.value?.applySubtitleStyle(subtitleStyle)
    }

    // PiP toggles the PlayerView's built-in controller off so the
    // floating window shows the video frame only. Re-enabling on
    // exit restores the seek bar / play-pause without a recompose.
    LaunchedEffect(inPip, playerViewRef.value) {
        playerViewRef.value?.let { pv ->
            pv.useController = !inPip
            if (inPip) pv.hideController()
        }
    }

    // Safe area for the player chrome (system bars + display cutout); the
    // video surface itself deliberately ignores it.
    val safeInsets = WindowInsets.safeDrawing
    val density = LocalDensity.current
    val layoutDirection = LocalLayoutDirection.current

    // Audio gets its own page (AudioNowPlaying): the cover and title above
    // the controls, which stay up — there is no picture under them. Video,
    // and a chapter that carries a picture (an illustrated edition's
    // slideshow), keep the full-bleed player and its auto-hiding controls.
    val audioLayout = isAudioOnly && !rememberShowsPicture(player)
    val landscape = LocalConfiguration.current.orientation ==
        android.content.res.Configuration.ORIENTATION_LANDSCAPE
    // Where the top bar ends: the audio page starts below it. The bar wraps
    // to a second row on a narrow phone with every action showing.
    var topBarBottomPx by remember { mutableIntStateOf(0) }

    val playerSurface: @Composable (Modifier) -> Unit = { surfaceModifier ->
        AndroidView(
            modifier = surfaceModifier
                // Feed the surface bounds to ActiveVideoTracker so
                // MainActivity can hand them to setSourceRectHint on the
                // PiP params. Without this the auto-enter animation
                // doesn't morph out of the player view — see the comment
                // on ActiveVideoTracker.setSourceRect.
                .onGloballyPositioned { coords ->
                    val r = coords.boundsInWindow()
                    ActiveVideoTracker.setSourceRect(
                        android.graphics.Rect(
                            r.left.toInt(), r.top.toInt(),
                            r.right.toInt(), r.bottom.toInt(),
                        ),
                    )
                },
            factory = { ctx ->
                // The player is attached in update, like any later one.
                PlayerView(ctx).apply {
                    useController = true
                    playerViewRef.value = this
                    applySubtitleStyle(subtitleStyle)
                    // Mirror the built-in controller's show/hide into our
                    // Compose state so the floating toolbar follows the
                    // same auto-hide timer instead of staying pinned to
                    // the screen during playback.
                    setControllerVisibilityListener(
                        PlayerView.ControllerVisibilityListener { visibility ->
                            controlsVisible = visibility == android.view.View.VISIBLE
                        },
                    )
                    // Hook the built-in TimeBar to drive trickplay
                    // previews. The id is part of Media3's public layout —
                    // exo_progress is the DefaultTimeBar inside the
                    // controller. addListener takes an OnScrubListener
                    // whose onScrubMove fires continuously while the user
                    // drags, perfect for thumbnail lookup.
                    val timeBar = findViewById<androidx.media3.ui.DefaultTimeBar?>(
                        androidx.media3.ui.R.id.exo_progress,
                    )
                    // The TimeBar reports content positions: on a session its
                    // player is ContentTimePlayer, which counts from the file's
                    // start, as trickplay's cues do.
                    timeBar?.addListener(object : androidx.media3.ui.TimeBar.OnScrubListener {
                        override fun onScrubStart(timeBar: androidx.media3.ui.TimeBar, position: Long) {
                            vm.onScrubMove(position)
                        }
                        override fun onScrubMove(timeBar: androidx.media3.ui.TimeBar, position: Long) {
                            vm.onScrubMove(position)
                        }
                        override fun onScrubStop(timeBar: androidx.media3.ui.TimeBar, position: Long, canceled: Boolean) {
                            vm.onScrubStop()
                        }
                    })
                }
            },
            // factory runs ONCE for this composable node, so a player created
            // later — an audio-track switch re-issues the transcode session and
            // builds a new ExoPlayer — never reached the view: PlayerView kept
            // rendering (and controlling) the released one, leaving a frozen
            // frame and dead transport controls for the rest of playback.
            update = { view ->
                val attached = view.player !== viewPlayer
                if (attached) view.player = viewPlayer
                // Background music plays a real queue (the album), so offer the
                // controller's shuffle toggle there; video has no queue.
                view.setShowShuffleButton(serviceAudio)
                // Audio keeps its controls up: there is no picture under them.
                // Video shows them for the usual few seconds.
                view.controllerShowTimeoutMs = if (audioLayout) 0 else PlayerControlView.DEFAULT_SHOW_TIMEOUT_MS
                view.controllerHideOnTouch = !audioLayout
                // The audio page draws the cover itself, above the controls.
                view.artworkDisplayMode =
                    if (audioLayout) PlayerView.ARTWORK_DISPLAY_MODE_OFF else PlayerView.ARTWORK_DISPLAY_MODE_FIT
                // PlayerView shows its controller by itself only for a player
                // that isn't playing. One attached already playing — audio the
                // service is playing (the mini player, the notification), a
                // video that resumed — opened on the top bar alone, over a black
                // page for audio, and for audio the first tap hid even that.
                if (!inPip && (audioLayout || attached)) view.showController()
                // Edge-to-edge is mandatory at targetSdk 35+ (Android 16 removed
                // the opt-out). The video stays full-bleed, but Media3's
                // controller has no inset handling: under 3-button navigation the
                // nav bar sat on the duration label and swallowed taps on the
                // settings gear (portrait) or the seek bar's end + gear
                // (landscape, bar on the side). Pad only the controller into the
                // safe area. The inset reads are snapshot-observed, so this block
                // re-runs on rotation / nav-mode changes. On the audio page the
                // controls sit below the cover (beside it in landscape), so the
                // edges they don't reach take no inset.
                val coverAtLeft = audioLayout && landscape && layoutDirection == LayoutDirection.Ltr
                val coverAtRight = audioLayout && landscape && layoutDirection == LayoutDirection.Rtl
                view.findViewById<android.view.View>(androidx.media3.ui.R.id.exo_controller)
                    ?.setPadding(
                        if (coverAtLeft) 0 else safeInsets.getLeft(density, layoutDirection),
                        if (audioLayout) 0 else safeInsets.getTop(density),
                        if (coverAtRight) 0 else safeInsets.getRight(density, layoutDirection),
                        safeInsets.getBottom(density),
                    )
            },
            // A view leaving the composition (the screen closing) lets go of
            // the player: PlayerView keeps its listeners on it until then.
            onRelease = { view -> view.player = null },
        )
    }
    // Below the top bar: at least its first row, measured once it lays out.
    val belowTopBar = maxOf(
        with(density) { safeInsets.getTop(density).toDp() } + 80.dp,
        with(density) { topBarBottomPx.toDp() },
    )
    PlayerPage(
        audio = audioLayout,
        landscape = landscape,
        player = player,
        artworkUrl = ui.artworkUrl,
        artworkChecked = ui.artworkChecked,
        fallbackTitle = ui.item?.title,
        topPadding = belowTopBar,
        surface = playerSurface,
    )

    // Trickplay scrub-preview overlay. Renders above the seekbar when
    // the user is dragging — disappears on scrub-end. Position-only
    // label always shown; bitmap shows once the sprite loads (it's
    // typically near-instant since trickplay sheets are <100 KB JPGs).
    if (!inPip) ScrubPreviewOverlay(vm)

    // Lyrics overlay. Renders only when the user has toggled it on
    // and the VM has lyrics. Polls the player's currentPosition on a
    // short cadence so synced LRC cues land near the active line.
    if (showLyrics && (ui.lyricsCues != null || ui.lyricsPlain != null) && !inPip) {
        var positionMs by remember { mutableStateOf(0L) }
        LaunchedEffect(player) {
            while (isActive) {
                positionMs = player.currentPosition + vm.hlsOffsetMs
                delay(250)
            }
        }
        LyricsOverlay(
            cues = ui.lyricsCues,
            plain = ui.lyricsPlain,
            positionMs = positionMs,
            onDismiss = { showLyrics = false },
            // The audio page keeps its top bar up: start below it.
            topPadding = if (controlsVisible) maxOf(LYRICS_EDGE, belowTopBar + 8.dp) else LYRICS_EDGE,
        )
    }

    // Skip-intro / skip-credits overlay. Polls the player position
    // on a short cadence and shows the button when position lands
    // inside a marker window. Clicking jumps the player past it.
    if (!inPip) {
        SkipMarkerOverlay(player = player, markers = ui.markers, hlsOffsetMs = vm.hlsOffsetMs)
    }

    // Remote controls while this item plays on a Chromecast, and the
    // controller's refusals (too many streams, Dolby Vision, ...).
    if (castingThis && !inPip) {
        Box(
            modifier = Modifier.fillMaxSize().safeDrawingPadding().padding(16.dp),
            contentAlignment = Alignment.Center,
        ) {
            CastControlsPanel(
                state = castState,
                onTogglePause = { castController.togglePause() },
                onSeek = { castController.seekTo(it) },
                onStop = { castController.stop() },
            )
        }
    }
    // The subtitle track showing (not one burned into the picture), and the
    // same track when it's a picture one.
    fun shownSubtitle(): String? = if (ui.burnedSubtitleIndex != null) {
        null
    } else {
        SubtitleSelection.selectedTrackId(
            player,
            subtitleRows + SubtitleTracks.textVersions(subtitleRows, ui.subtitleTracks),
        )
    }
    fun imageSubtitle(trackId: String?): SubtitleTrack? =
        ui.subtitleTracks.firstOrNull { it.trackId == trackId }?.takeIf { t ->
            t.streamIndex != null && (t.imageBased ||
                ui.subtitles.firstOrNull { it.index == t.streamIndex }
                    ?.let { SubtitleTracks.isImageBased(it.codec) } == true)
        }
    // Night mode: on the Chromecast while it plays this, else here, with what
    // shows and sounds now carried into the new session.
    val nightModeOn = if (castingThis) castState.nightMode else ui.nightModeOn
    val switchNightMode: (Boolean) -> Unit = { on ->
        if (castingThis) {
            vm.rememberNightMode(on)
            castController.setNightMode(on)
        } else {
            val shown = shownSubtitle()
            val image = imageSubtitle(shown)
            if (on && !isHls) {
                // The session's player loads the file's subtitles one by one,
                // and picks its own default among them: name what shows now.
                // A picture one has its text version there, else is burned in.
                val text = if (image != null) image.textTrackId else shown
                if (image?.textTrackId != null || (image == null && subtitleChoice == null && subtitlePref == null)) {
                    subtitleChoice = text?.let { SubtitleChoice.Track(it) } ?: SubtitleChoice.Off
                }
            }
            vm.setNightMode(
                on,
                player.currentPosition,
                directAudioRow = AudioSelection.selectedRow(player, ui.audioStreams, ui.targetAudioRow, isHls)
                    .takeIf { it >= 0 },
                directImageSubtitle = image?.takeIf { it.textTrackId == null }?.streamIndex,
            )
        }
    }
    // Hand the item to the Chromecast. What the phone shows is what the
    // receiver gets: the audio track and subtitle picked here. An image-based
    // subtitle (burned in on this session, or picked from the container on
    // direct play) is burned into the cast's.
    val sendToCast: () -> Unit = sendToCast@{
        val item = ui.item ?: return@sendToCast
        val castItemFile = item.files.firstOrNull() ?: return@sendToCast
        val selectedSub = shownSubtitle()
        val imageSub = imageSubtitle(selectedSub)
        val audioRow = AudioSelection.selectedRow(player, ui.audioStreams, ui.targetAudioRow, isHls)
        castController.cast(
            tv.onscreen.mobile.cast.CastPlaybackController.Request(
                item = CastMediaInfo.Item(
                    id = item.id,
                    type = item.type,
                    title = item.title,
                    posterPath = item.poster_path,
                    posterVersion = item.updated_at,
                    // ItemDetail doesn't yet carry parent_title;
                    // future enhancement: thread show.title for
                    // episodes through the API model so the Cast
                    // metadata gets a "Show · Episode" subtitle.
                    parentTitle = null,
                ),
                file = castItemFile,
                // WHY: hand the receiver the current playhead so
                // it resumes where we are instead of at 0:00.
                // Adding hlsOffsetMs makes the position
                // content-absolute on transcoded sessions (it's 0
                // on direct play).
                positionMs = player.currentPosition + vm.hlsOffsetMs,
                contentDurationMs = contentDurationOf(player, source, vm).takeIf { it > 0 },
                hasVideo = !isAudioOnly,
                audioStreamIndex = audioRow.takeIf { it >= 0 },
                subtitleTrackId = selectedSub?.takeIf { imageSub == null },
                burnSubtitleStreamIndex = ui.burnedSubtitleIndex ?: imageSub?.streamIndex,
                nightMode = vm.nightModeWanted && ui.nightModeOffered,
            ),
        )
    }
    // Picking a device in the Cast button's picker sends what's playing right
    // away, as other cast apps do — it only connected before, and the TV sat
    // on the receiver's idle screen until the Send button was found. A
    // resumed session (app restart, rejoin) is not a new pick: no auto-send.
    val latestSendToCast by rememberUpdatedState(sendToCast)
    DisposableEffect(Unit) {
        val sessions = runCatching {
            com.google.android.gms.cast.framework.CastContext.getSharedInstance(context).sessionManager
        }.getOrNull()
        val listener = object : com.google.android.gms.cast.framework.SessionManagerListener<
            com.google.android.gms.cast.framework.CastSession> {
            override fun onSessionStarted(
                session: com.google.android.gms.cast.framework.CastSession,
                sessionId: String,
            ) = latestSendToCast()
            override fun onSessionStarting(session: com.google.android.gms.cast.framework.CastSession) = Unit
            override fun onSessionStartFailed(session: com.google.android.gms.cast.framework.CastSession, error: Int) = Unit
            override fun onSessionEnding(session: com.google.android.gms.cast.framework.CastSession) = Unit
            override fun onSessionEnded(session: com.google.android.gms.cast.framework.CastSession, error: Int) = Unit
            override fun onSessionResuming(session: com.google.android.gms.cast.framework.CastSession, sessionId: String) = Unit
            override fun onSessionResumed(session: com.google.android.gms.cast.framework.CastSession, wasSuspended: Boolean) = Unit
            override fun onSessionResumeFailed(session: com.google.android.gms.cast.framework.CastSession, error: Int) = Unit
            override fun onSessionSuspended(session: com.google.android.gms.cast.framework.CastSession, reason: Int) = Unit
        }
        sessions?.addSessionManagerListener(listener, com.google.android.gms.cast.framework.CastSession::class.java)
        onDispose {
            sessions?.removeSessionManagerListener(listener, com.google.android.gms.cast.framework.CastSession::class.java)
        }
    }
    castState.notice?.let { notice ->
        if (!inPip) CastNoticeDialog(notice, onDismiss = { castController.consumeNotice() })
    }

    // Pin to top-right. Without the wrapping Box + align(TopEnd) the
    // outer PlayerScreen Box's contentAlignment = Center vertically
    // centers the Row, which sits right on top of Media3's centered
    // play / rewind / fast-forward chevrons and steals their taps.
    // safeDrawingPadding: the app is edge-to-edge, so a bare 16dp inset left
    // Back's touch target overlapping the status bar and the trailing icons
    // under a side-mounted 3-button nav bar in landscape.
    if (!inPip && controlsVisible) Box(modifier = Modifier.fillMaxSize().safeDrawingPadding()) {
      // Back / close — pinned top-left. Otherwise the only way out of the
      // player is the system back gesture, which a tablet/TV in immersive
      // fullscreen can hide entirely, leaving the viewer stuck. Auto-hides
      // with the rest of the controls (gated on controlsVisible).
      IconButton(
          onClick = onClose,
          modifier = Modifier
              .align(Alignment.TopStart)
              .padding(16.dp),
      ) {
          Icon(
              Icons.AutoMirrored.Filled.ArrowBack,
              contentDescription = stringResource(R.string.back),
              tint = Color.White,
          )
      }
      // FlowRow so a fully-loaded toolbar (audio + cast + subtitles +
      // style + chapters + lyrics + sleep + PiP) wraps onto a second
      // line on narrow phones instead of clipping the trailing icons.
      FlowRow(
        modifier = Modifier
            .align(Alignment.TopEnd)
            .onGloballyPositioned { topBarBottomPx = it.boundsInRoot().bottom.toInt() }
            .padding(16.dp),
        horizontalArrangement = Arrangement.End,
    ) {
        // The ReplayGain level the background player is applying to this
        // track (Settings → Playback). Hidden when it isn't acting on it.
        if (serviceAudio) {
            val rgDb by tv.onscreen.mobile.playback.BackgroundAudioEvents.replayGainDb
                .collectAsStateWithLifecycle()
            rgDb?.let { ReplayGainReadout(it) }
        }
        // On a Quest: the app's own volume, with mute (the panel has no volume
        // keys, and Meta asks media apps for a mute of their own).
        if (tv.onscreen.mobile.BuildConfig.IS_QUEST) {
            AppVolumeButton(player)
        }
        // The audio tracks, when there's a choice, and night mode.
        if (ui.audioStreams.size > 1 || ui.nightModeOffered) {
            IconButton(onClick = { showAudioPicker = true }) {
                Icon(
                    Icons.Default.Audiotrack,
                    contentDescription = stringResource(R.string.player_audio),
                    tint = if (nightModeOn) MaterialTheme.colorScheme.primary else Color.White,
                )
            }
        }
        // Cast / Chromecast. The MediaRouteButton is owned by the Cast
        // SDK — it handles device discovery, picker UI, and connection
        // state itself. We layer a separate "Cast this item" tap on
        // top: when the user is connected and presses it,
        // CastPlaybackController asks the server what the Chromecast can
        // play (its own capability profile, not the phone's) and casts the
        // file as it is or an HLS session made for the receiver — so any
        // item casts, not only the files Google's Default Media Receiver
        // plays as they are.
        // Not on a Quest: Horizon OS has no Google Play Services to cast with.
        val castItemFile = ui.item?.files?.firstOrNull()
        if (castItemFile != null && tv.onscreen.mobile.BuildConfig.CAST_ENABLED) {
            // The route button itself — Cast SDK draws it. MediaRouteButton's
            // theme helper reads colorBackground from the inflating context
            // and crashes with `background can not be translucent: #0` when
            // that resolves to a transparent value, which is exactly what
            // the Compose-hosted activity context surfaces. Wrap the
            // factory context in a Theme.AppCompat.* theme that has an
            // opaque background so the contrast calculation succeeds.
            AndroidView(
                factory = { ctx ->
                    // MediaRouterThemeHelper reads ?colorBackground at
                    // construction time and throws if it's translucent.
                    // The Compose-only host theme has a #0 value, so
                    // wrap in Theme.OnScreen.MediaRoute (defined in
                    // res/values/themes.xml) which hardcodes an opaque
                    // dark surface for both the framework + AppCompat
                    // attribute namespaces.
                    val themed = android.view.ContextThemeWrapper(
                        ctx,
                        tv.onscreen.mobile.R.style.Theme_OnScreen_MediaRoute,
                    )
                    androidx.mediarouter.app.MediaRouteButton(themed).also {
                        com.google.android.gms.cast.framework.CastButtonFactory
                            .setUpMediaRouteButton(ctx.applicationContext, it)
                    }
                },
                modifier = Modifier.padding(horizontal = 4.dp),
            )
            // "Send this item" — picking a device already sends it; this
            // re-sends (after a stop, or another track or subtitle picked).
            // Not gated on session state because connect/disconnect is
            // async; the controller says so when there's no session.
            IconButton(onClick = sendToCast) {
                Icon(
                    Icons.Default.Send,
                    contentDescription = stringResource(R.string.player_send_to_cast),
                    tint = Color.White,
                )
            }
        }
        // Any subtitle the file has, attached files included. On a remux /
        // transcode of a file whose only subtitles are image-based the picker
        // has no rows, but still offers Off and "Find more online…".
        if (ui.subtitleTracks.isNotEmpty()) {
            IconButton(onClick = { showSubtitlePicker = true }) {
                Icon(Icons.Default.Subtitles, contentDescription = stringResource(R.string.player_subtitles), tint = Color.White)
            }
            // Style adjuster — separate from the track picker because
            // they're orthogonal concerns. Always offered when at
            // least one subtitle track exists; hidden when there's no
            // text to style.
            IconButton(onClick = { showSubtitleStyle = true }) {
                Icon(
                    Icons.Default.FormatSize,
                    contentDescription = stringResource(R.string.player_subtitle_style),
                    tint = Color.White,
                )
            }
        }
        // Chapter picker. Only surfaces when the active file carries
        // chapter markers — meaningful for audiobooks (per-chapter
        // jump), some movies, and shows with chapter encoding.
        val chapters = ui.item?.files?.firstOrNull()?.chapters.orEmpty()
        if (chapters.isNotEmpty()) {
            IconButton(onClick = { showChapters = true }) {
                Icon(
                    // A list, not the bookmark glyph it used to be: books
                    // have real bookmarks now (Add bookmark, below).
                    Icons.AutoMirrored.Filled.List,
                    contentDescription = stringResource(R.string.player_chapters),
                    tint = Color.White,
                )
            }
        }

        // Playback speed, the current one as the label: an audiobook's, or
        // this video's.
        if (bookSpeed || videoSpeedOffered) {
            val speedLabel = AudiobookSpeed.label(if (bookSpeed) playerSpeed else ui.targetVideoSpeed)
            val speedDescription = stringResource(R.string.player_speed_button, speedLabel)
            TextButton(
                onClick = { showSpeed = true },
                modifier = Modifier.semantics { contentDescription = speedDescription },
            ) {
                Icon(Icons.Default.Speed, contentDescription = null, tint = Color.White)
                Spacer(Modifier.width(4.dp))
                Text(speedLabel, color = Color.White, style = MaterialTheme.typography.labelLarge)
            }
        }
        // Audiobooks: Add bookmark, on a server that takes bookmarks.
        if (bookSpeed && ui.bookmarksSupported) {
            IconButton(onClick = { bookmarkAtMs = player.currentPosition + vm.hlsOffsetMs }) {
                Icon(
                    Icons.Default.BookmarkAdd,
                    contentDescription = stringResource(R.string.bookmark_add),
                    tint = Color.White,
                )
            }
        }

        // Lyrics toggle. Only surfaces when the VM has lyrics for
        // this track (synced or plain). Tap toggles a full-screen
        // overlay that auto-scrolls to the current line for synced
        // lyrics, or scrolls statically for plain.
        if (ui.lyricsCues != null || ui.lyricsPlain != null) {
            IconButton(onClick = { showLyrics = !showLyrics }) {
                Icon(
                    Icons.Default.Lyrics,
                    contentDescription = stringResource(R.string.player_lyrics),
                    tint = if (showLyrics) MaterialTheme.colorScheme.primary else Color.White,
                )
            }
        }

        // Sleep-timer button. Always offered — users want to sleep on
        // music, audiobooks, AND that "one more episode" Netflix
        // habit equally. Active timer shows the remaining countdown
        // as a label on the chip; otherwise just the icon.
        IconButton(onClick = { showSleepTimer = true }) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Icon(
                    Icons.Default.Bedtime,
                    contentDescription = stringResource(R.string.player_sleep_timer),
                    tint = if (sleepTimer != null) MaterialTheme.colorScheme.primary else Color.White,
                )
                sleepTimer?.let { st ->
                    if (st.mode is SleepTimer.Minutes) {
                        Spacer(Modifier.width(4.dp))
                        Text(
                            text = SleepTimerMath.formatRemaining(st.remainingMs),
                            color = MaterialTheme.colorScheme.primary,
                            style = MaterialTheme.typography.labelSmall,
                        )
                    }
                }
            }
        }

        // Picture-in-picture only makes sense for video — audio items
        // just end playback when the user backs out. Gate on
        // video_codec so audiobooks and music don't surface a PiP
        // button that would just shrink the album art.
        val hasVideo = ui.item?.files?.firstOrNull()?.video_codec != null
        // None on a Quest: a panel has no picture-in-picture.
        if (hasVideo && Build.VERSION.SDK_INT >= Build.VERSION_CODES.O && !tv.onscreen.mobile.BuildConfig.IS_QUEST) {
            IconButton(onClick = { enterPip(context as? Activity) }) {
                Icon(Icons.Default.PictureInPicture, contentDescription = stringResource(R.string.player_pip), tint = Color.White)
            }
        }
    }
    }

    if (showAudioPicker && !inPip) {
        AudioPickerDialog(
            streams = ui.audioStreams,
            // What is playing, read each time the sheet opens — it used to
            // mark only a row picked on this screen, so it opened with none.
            // On a remux / transcode, a switch still starting marks its row.
            activeIndex = remember(player, ui.targetAudioRow) {
                AudioSelection.selectedRow(player, ui.audioStreams, ui.targetAudioRow, isHls)
            },
            onPick = { idx ->
                showAudioPicker = false
                applyAudioSelection(idx, ui.audioStreams, source, player, vm)
                // Night mode's session is still starting, with the track
                // playing when it was asked for: it takes this one instead.
                if (!isHls && ui.pendingNightMode != null) vm.switchAudioStream(idx, player.currentPosition)
            },
            nightMode = nightModeOn.takeIf { ui.nightModeOffered },
            // The cast it goes to is still starting.
            nightModeEnabled = !(castingThis && castState.starting),
            onNightMode = switchNightMode,
            onDismiss = { showAudioPicker = false },
        )
    }

    var showOnlineSubtitleSearch by remember { mutableStateOf(false) }

    if (showSubtitlePicker && !inPip) {
        SubtitlePickerDialog(
            rows = subtitleRows,
            // Read off the player's actual selection each time the sheet opens
            // (an image-based row stands for its text version, or the burn-in).
            selectedTrackId = remember(player, ui.burnedSubtitleIndex) {
                SubtitleTracks.pickerSelection(
                    subtitleRows,
                    SubtitleSelection.selectedTrackId(
                        player,
                        subtitleRows + SubtitleTracks.textVersions(subtitleRows, ui.subtitleTracks),
                    ),
                    ui.burnedSubtitleIndex,
                )
            },
            burnedIndex = ui.burnedSubtitleIndex,
            onPick = onPick@{ row ->
                showSubtitlePicker = false
                val pos = player.currentPosition
                val choice = when {
                    row == null -> SubtitleChoice.Off
                    row.imageBased && row.streamIndex != null ->
                        // Its text version; or nothing to select here: the
                        // session restarts with it burned in, and the pick
                        // before holds until that lands (or is refused).
                        SubtitleChoice.Track(vm.pickImageSubtitle(row.streamIndex, pos) ?: return@onPick)
                    else -> SubtitleChoice.Track(row.trackId)
                }
                // A burned-in subtitle comes off: the session restarts without
                // it, and this choice applies to the new player.
                if (row == null || !row.imageBased) vm.clearBurnedSubtitle(pos)
                subtitleChoice = choice
                if (burnedIn) return@onPick
                if (!SubtitleSelection.apply(player, choice, subtitleRows) && row != null && !row.imageBased) {
                    // Its track isn't among the player's yet (still preparing):
                    // steer by language meanwhile — the tracks listener above
                    // selects the exact track once it appears.
                    player.trackSelectionParameters = player.trackSelectionParameters.buildUpon()
                        .setTrackTypeDisabled(C.TRACK_TYPE_TEXT, false)
                        .setPreferredTextLanguage(row.language.ifBlank { null })
                        .build()
                }
            },
            onFindMore = {
                showSubtitlePicker = false
                showOnlineSubtitleSearch = true
            },
            onDismiss = { showSubtitlePicker = false },
        )
    }

    if (showChapters && !inPip) {
        val activeChapters = ui.item?.files?.firstOrNull()?.chapters.orEmpty()
        ChapterPickerDialog(
            chapters = activeChapters,
            serverUrl = vm.serverOrigin().orEmpty(),
            currentPositionMs = player.currentPosition + vm.hlsOffsetMs,
            onSeek = { ms ->
                // Chapter marks are CONTENT-absolute, the player's timeline
                // is session-relative — so on a resumed transcode/remux the
                // raw value lands hlsOffsetMs too late, or past the end of
                // the playlist entirely. Translate, and clamp at 0 for a
                // chapter that starts before this session's window.
                // The small +1 ms keeps us strictly inside the chapter
                // (matches activeIndex's inclusive-start contract).
                val target = (ms - vm.hlsOffsetMs + 1).coerceAtLeast(0L)
                player.seekTo(target)
                showChapters = false
            },
            onDismiss = { showChapters = false },
        )
    }

    if (showSleepTimer && !inPip) {
        SleepTimerDialog(
            active = sleepTimer,
            chapterMode = bookSpeed,
            onPick = { mode ->
                vm.setSleepTimer(mode)
                showSleepTimer = false
            },
            onDismiss = { showSleepTimer = false },
        )
    }

    if (showSpeed && !inPip && !bookSpeed && videoSpeedOffered) {
        SpeedDialog(
            speeds = VideoSpeed.PRESETS,
            current = ui.targetVideoSpeed,
            onPick = { speed ->
                vm.setVideoSpeed(speed, player.currentPosition)
                showSpeed = false
            },
            onDismiss = { showSpeed = false },
        )
    }

    if (showSpeed && !inPip && bookSpeed) {
        SpeedDialog(
            speeds = AudiobookSpeed.PRESETS,
            current = playerSpeed,
            onPick = { rate ->
                // Straight onto the live player (for service audio, the
                // controller forwards it to the service's player — and the
                // next chapter keeps it), then saved for the book.
                player.setPlaybackSpeed(rate)
                vm.setListeningRate(rate)
                showSpeed = false
            },
            onDismiss = { showSpeed = false },
        )
    }

    bookmarkAtMs?.let { atMs ->
        if (!inPip) {
            AddBookmarkDialog(
                positionMs = atMs,
                onAdd = { note ->
                    vm.addBookmark(atMs, note)
                    bookmarkAtMs = null
                },
                onDismiss = { bookmarkAtMs = null },
            )
        }
    }

    if (showSubtitleStyle && !inPip) {
        SubtitleStyleDialog(
            style = subtitleStyle,
            onSize = vm::setSubtitleSize,
            onColor = vm::setSubtitleColor,
            onBackground = vm::setSubtitleBackground,
            onOutline = vm::setSubtitleOutline,
            onDismiss = { showSubtitleStyle = false },
        )
    }

    if (showOnlineSubtitleSearch && !inPip) {
        OnlineSubtitleSearchDialog(
            // The item playing, not the route's: Play on a show or season
            // routes here with the container's id, and the server attaches a
            // download only to a file of the item it was asked for.
            itemId = playingId,
            preferredLang = ui.preferredSubtitleLang,
            vm = vm,
            onDismiss = {
                showOnlineSubtitleSearch = false
                vm.clearOnlineSubtitleSearch()
            },
        )
    }

    if (showUpNext && nextSibling != null && !inPip) {
        UpNextOverlay(
            title = nextSibling.title,
            onPlay = {
                vm.handOffSpeed(nextSibling.id)
                onNext(nextSibling.id)
            },
            onDismiss = {
                showUpNext = false
                upNextDismissed = true
            },
        )
    }

    // Buffering spinner — centered over the (possibly black) frame so a
    // stall reads as "loading" rather than "frozen". Suppressed once an
    // error overlay is up so we don't stack a spinner under it.
    if (isBuffering && playbackError == null && !inPip) {
        Box(modifier = Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
            CircularProgressIndicator(color = Color.White)
        }
    }

    // Runtime playback-error overlay. Replaces the frozen black frame
    // with a message + Retry (re-prepares the player at the current
    // position) and Close. Shown even in PiP — a dead PiP window is
    // worse than a small error card.
    playbackError?.let {
        PlaybackErrorOverlay(
            onRetry = {
                // Resume where the failure happened. seekToDefaultPosition()
                // sends a file back to its START, so retrying a network blip
                // 40 minutes into a film restarted the film — the comment
                // above always claimed "at the current position", the code
                // did the opposite. On a remux / transcode the prepare also
                // puts a new source in (see HlsSessionPlayer): the old one
                // would take a retry at its window's default position — 0,
                // after an error before the playlist first grew — as no
                // position at all, and start where that default had drifted.
                val resumeAt = player.currentPosition.coerceAtLeast(0L)
                playbackError = null
                player.prepare()
                player.seekTo(resumeAt)
                player.playWhenReady = true
            },
            onClose = onClose,
        )
    }
}

@Composable
private fun PlaybackErrorOverlay(
    onRetry: () -> Unit,
    onClose: () -> Unit,
) {
    Box(
        modifier = Modifier
            .fillMaxSize()
            .background(Color(0xCC000000))
            .padding(32.dp),
        contentAlignment = Alignment.Center,
    ) {
        Column(horizontalAlignment = Alignment.CenterHorizontally) {
            Text(
                stringResource(R.string.player_error_title),
                color = Color.White,
                style = MaterialTheme.typography.titleMedium,
            )
            Spacer(Modifier.height(8.dp))
            Text(
                stringResource(R.string.player_error_body),
                color = Color.White.copy(alpha = 0.8f),
                style = MaterialTheme.typography.bodyMedium,
            )
            Spacer(Modifier.height(16.dp))
            Row {
                Button(onClick = onRetry) { Text(stringResource(R.string.retry)) }
                Spacer(Modifier.width(8.dp))
                TextButton(onClick = onClose) {
                    Text(stringResource(R.string.close), color = Color.White)
                }
            }
        }
    }
}

@Composable
private fun UpNextOverlay(
    title: String,
    onPlay: () -> Unit,
    onDismiss: () -> Unit,
) {
    Box(
        modifier = Modifier
            .fillMaxSize()
            // Edge-to-edge: keep the card clear of a side nav bar.
            .safeDrawingPadding()
            .padding(32.dp),
        contentAlignment = Alignment.TopEnd,
    ) {
        Column(
            modifier = Modifier
                .background(
                    color = Color(0xCC000000),
                    shape = RoundedCornerShape(12.dp),
                )
                .padding(16.dp),
        ) {
            Text(stringResource(R.string.player_up_next), color = Color.White.copy(alpha = 0.6f))
            // These vertical gaps were Spacer(width=0) — zero-height in a
            // Column, so the label / title / buttons stacked flush. Give
            // them real height.
            Spacer(Modifier.height(4.dp))
            Text(title, color = Color.White, style = MaterialTheme.typography.titleMedium)
            Spacer(Modifier.height(12.dp))
            Row {
                Button(onClick = onPlay) { Text(stringResource(R.string.player_play_now)) }
                Spacer(Modifier.width(8.dp))
                TextButton(onClick = onDismiss) { Text(stringResource(R.string.player_dismiss)) }
            }
        }
    }
}

@OptIn(UnstableApi::class)
private fun applyAudioSelection(
    idx: Int,
    streams: List<AudioStream>,
    source: PlaybackSource,
    player: Player,
    vm: PlayerViewModel,
) {
    val stream = streams.getOrNull(idx) ?: return
    if (source is PlaybackSource.Hls) {
        // Transcoded HLS sessions carry a single audio stream — to
        // switch we re-issue the session at the current position with
        // a new audio_stream_index. Direct play falls through to
        // ExoPlayer's track selector which sees every audio track in
        // the source container. The ROW goes, not stream.index: the
        // server counts audio streams only (see AudioSelection).
        vm.switchAudioStream(idx, player.currentPosition)
    } else {
        // Select the exact track, not just its language. Preferring a
        // language is a no-op when the user is choosing BETWEEN tracks that
        // share one (commentary vs 5.1 vs stereo, all "eng") — the picker
        // showed the new row as selected while playback never changed.
        // Fall back to the language preference when the container's track
        // order doesn't line up with the server's stream list.
        val group = player.currentTracks.groups
            .filter { it.type == androidx.media3.common.C.TRACK_TYPE_AUDIO }
            .getOrNull(idx)
        if (group != null) {
            player.trackSelectionParameters = player.trackSelectionParameters.buildUpon()
                .setOverrideForType(
                    androidx.media3.common.TrackSelectionOverride(group.mediaTrackGroup, 0),
                )
                .build()
        } else {
            player.trackSelectionParameters = player.trackSelectionParameters.buildUpon()
                .setPreferredAudioLanguage(stream.language)
                .build()
        }
    }
}

/** The player before the one on screen (see PlayerHost). */
private class PreviousPlayer {
    var player: Player? = null
    var source: PlaybackSource? = null
}

/**
 * The audio sheet: the file's tracks, when there is a choice of them, and the
 * night mode switch, when [nightMode] (whether it's on) says there is one.
 */
@Composable
private fun AudioPickerDialog(
    streams: List<AudioStream>,
    activeIndex: Int,
    onPick: (Int) -> Unit,
    nightMode: Boolean?,
    nightModeEnabled: Boolean,
    onNightMode: (Boolean) -> Unit,
    onDismiss: () -> Unit,
) {
    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        title = { Text(stringResource(R.string.player_audio)) },
        text = {
            // Scrolls, like the subtitle sheet: a long track list in
            // landscape otherwise runs under the buttons.
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                if (nightMode != null) {
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .toggleable(
                                value = nightMode,
                                enabled = nightModeEnabled,
                                role = Role.Switch,
                                onValueChange = onNightMode,
                            )
                            .padding(vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Column(modifier = Modifier.weight(1f)) {
                            Text(stringResource(R.string.player_night_mode))
                            Text(
                                stringResource(R.string.player_night_mode_hint),
                                style = MaterialTheme.typography.bodySmall,
                            )
                        }
                        Spacer(Modifier.width(16.dp))
                        Switch(checked = nightMode, onCheckedChange = null, enabled = nightModeEnabled)
                    }
                }
                if (streams.size > 1) streams.forEachIndexed { i, s ->
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            // Whole row tappable (same fix as the subtitle
                            // sheet): taps beside the radio were dead.
                            .clickable(onClick = { onPick(i) })
                            .padding(vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        RadioButton(selected = i == activeIndex, onClick = null)
                        Spacer(Modifier.width(8.dp))
                        Text(formatAudioLabel(s))
                    }
                }
            }
        },
    )
}

/**
 * The subtitle sheet: Off, one row per track [rows] lists, and "Find more
 * online…". [selectedTrackId] is the row showing now (null: Off), read off the
 * player's actual selection — the sheet used to compare each stream's language
 * ("eng") with the player's preferred text language, which Media3 normalises
 * ("en"), so after any pick it reopened with nothing selected. [onPick] gets
 * the row itself (null for Off), and the caller selects exactly that track:
 * picking by language could never reach the second of two same-language
 * tracks (English full vs SDH vs PGS).
 */
@Composable
private fun SubtitlePickerDialog(
    rows: List<SubtitleTrack>,
    selectedTrackId: String?,
    burnedIndex: Int?,
    onPick: (SubtitleTrack?) -> Unit,
    onFindMore: () -> Unit,
    onDismiss: () -> Unit,
) {
    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        title = { Text(stringResource(R.string.player_subtitles)) },
        text = {
            // Scrolls: in landscape a file with a handful of tracks ran past
            // the dialog, and the last rows sat under the buttons, unreachable.
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                // Rows are clickable end-to-end (radio onClick = null, the
                // Row owns the action): on device, taps in the gap between
                // the radio and the label registered nothing, which reads
                // as a broken sheet. "Off" shows selected whenever no track
                // is — the sheet used to open with no selection at all.
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable(onClick = { onPick(null) })
                        .padding(vertical = 8.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    RadioButton(selected = selectedTrackId == null, onClick = null)
                    Spacer(Modifier.width(8.dp))
                    Text(stringResource(R.string.player_subtitles_off))
                }
                val words = subtitleWords()
                rows.forEach { row ->
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clickable(onClick = { onPick(row) })
                            .padding(vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        RadioButton(selected = row.trackId == selectedTrackId, onClick = null)
                        Spacer(Modifier.width(8.dp))
                        Text(SubtitleTracks.label(row, burnedIn = row.imageBased && row.streamIndex == burnedIndex, words = words))
                    }
                }
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(vertical = 8.dp),
                ) {
                    TextButton(onClick = onFindMore) {
                        Icon(Icons.Default.Search, contentDescription = null)
                        Spacer(Modifier.width(6.dp))
                        Text(stringResource(R.string.player_find_more_online))
                    }
                }
            }
        },
    )
}

@Composable
private fun OnlineSubtitleSearchDialog(
    itemId: String,
    preferredLang: String?,
    vm: PlayerViewModel,
    onDismiss: () -> Unit,
) {
    val ui by vm.onlineSubtitleSearch.collectAsStateWithLifecycle()
    var lang by remember { mutableStateOf(preferredLang ?: "en") }
    var query by remember { mutableStateOf("") }

    LaunchedEffect(Unit) {
        // Pre-seed a search on the user's preferred language so the
        // dialog isn't empty on open.
        vm.searchOnlineSubtitles(itemId, lang.ifEmpty { null }, null)
    }

    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        title = { Text(stringResource(R.string.player_find_subtitles)) },
        text = {
            // Scrolls, like the subtitle sheet: up to 20 results ran past the
            // dialog in landscape, the last ones unreachable under the buttons.
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    androidx.compose.material3.OutlinedTextField(
                        value = lang,
                        onValueChange = { lang = it.take(3).lowercase() },
                        singleLine = true,
                        label = { Text(stringResource(R.string.player_subtitle_lang)) },
                        modifier = Modifier.width(96.dp),
                    )
                    Spacer(Modifier.width(8.dp))
                    androidx.compose.material3.OutlinedTextField(
                        value = query,
                        onValueChange = { query = it },
                        singleLine = true,
                        label = { Text(stringResource(R.string.player_subtitle_title_optional)) },
                        modifier = Modifier.width(220.dp),
                    )
                    Spacer(Modifier.width(8.dp))
                    Button(onClick = {
                        vm.searchOnlineSubtitles(
                            itemId,
                            lang.ifEmpty { null },
                            query.ifBlank { null },
                        )
                    }) { Text(stringResource(R.string.search)) }
                }
                // A height: this was Spacer(width), no gap at all in a Column.
                Spacer(Modifier.height(8.dp))
                when {
                    ui.loading -> CircularProgressIndicator()
                    ui.error != null -> Text(ui.error!!)
                    ui.results.isEmpty() -> Text(stringResource(R.string.player_subtitle_no_matches))
                    else -> Column {
                        ui.results.take(20).forEach { sub ->
                            OnlineSubtitleRow(
                                sub = sub,
                                onPick = {
                                    vm.downloadOnlineSubtitle(itemId, sub) {
                                        // The server attaches it to the
                                        // playing file, and the VM has
                                        // re-read the file's subtitles:
                                        // the same player re-prepares
                                        // onto a source with the new
                                        // side-load, at its current
                                        // position (no new player or
                                        // stream session), and it's
                                        // listed in the subtitle sheet
                                        // to pick — not switched on by
                                        // itself.
                                        onDismiss()
                                    }
                                },
                            )
                        }
                    }
                }
            }
        },
    )
}

@Composable
private fun OnlineSubtitleRow(sub: OnlineSubtitle, onPick: () -> Unit) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(vertical = 6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Column(Modifier.padding(end = 8.dp)) {
            Text(sub.file_name, style = MaterialTheme.typography.bodyMedium)
            val trusted = stringResource(R.string.player_subtitle_trusted)
            val parts = mutableListOf<String>().apply {
                add(sub.language)
                if (sub.hd) add("HD")
                if (sub.hearing_impaired) add("CC")
                if (sub.from_trusted) add(trusted)
                if (sub.download_count > 0) add("⬇ ${sub.download_count}")
            }
            Text(
                parts.joinToString(" · "),
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        Spacer(Modifier.width(8.dp))
        Button(onClick = onPick) { Text(stringResource(R.string.player_subtitle_add)) }
    }
}

@Composable
private fun SkipMarkerOverlay(
    player: Player,
    markers: List<Marker>,
    hlsOffsetMs: Long,
) {
    if (markers.isEmpty()) return

    var activeMarker by remember { mutableStateOf<Marker?>(null) }
    // Session-scoped dismissed-marker set. A user who long-presses
    // the Skip button (or taps the × next to it) is saying "I want to
    // watch this; don't show me the button for this marker again."
    // Common case: post-credits scenes the user actually wants to see.
    // Keyed by SkipMarkers.markerKey so two markers at the same position
    // (intro + credits on a clip-show episode) don't shadow each other.
    val dismissed = remember { mutableStateOf(setOf<String>()) }

    // Keyed on player + offset as well as markers: an audio-track switch
    // re-issues the transcode session, which builds a NEW ExoPlayer and a
    // new hlsOffsetMs. Keyed on markers alone, this loop kept polling the
    // released player with the old offset, so the Skip button stopped
    // appearing (or appeared at the wrong time) for the rest of playback.
    LaunchedEffect(markers, player, hlsOffsetMs) {
        while (isActive) {
            val contentPos = player.currentPosition + hlsOffsetMs
            activeMarker = SkipMarkers.activeAt(markers, contentPos, dismissed.value)
            delay(500)
        }
    }

    val marker = activeMarker ?: return
    Box(
        modifier = Modifier
            .fillMaxSize()
            // Edge-to-edge: keep Skip clear of the nav bar (bottom or side).
            .safeDrawingPadding()
            .padding(32.dp),
        contentAlignment = Alignment.BottomEnd,
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Button(
                onClick = {
                    // Seek slightly past the end so we don't immediately
                    // re-enter the same marker window on the next tick.
                    val target = (marker.end_ms - hlsOffsetMs + 500).coerceAtLeast(0)
                    player.seekTo(target)
                    activeMarker = null
                },
                shape = RoundedCornerShape(24.dp),
            ) {
                Text(
                    stringResource(
                        if (marker.kind == "intro") R.string.player_skip_intro else R.string.player_skip_credits,
                    ),
                )
            }
            Spacer(Modifier.width(8.dp))
            // × to dismiss for the session. Smaller hit target than the
            // Skip button by design — accidental dismissals are worse
            // than accidental skips.
            IconButton(
                onClick = {
                    dismissed.value = dismissed.value + SkipMarkers.markerKey(marker)
                    activeMarker = null
                },
                modifier = Modifier
                    .background(
                        color = Color(0x66000000),
                        shape = RoundedCornerShape(50),
                    ),
            ) {
                Text("×", color = Color.White, style = MaterialTheme.typography.labelLarge)
            }
        }
    }
}

/** Small "RG −6.2 dB" tag in the player toolbar: the ReplayGain level being
 *  applied to the playing track. Display-only. */
@Composable
private fun ReplayGainReadout(db: Double) {
    val text = String.format(java.util.Locale.US, "%+.1f dB", db).replace('-', '−')
    val description = stringResource(
        R.string.player_replaygain_applied,
        String.format(java.util.Locale.US, "%.1f", db),
    )
    Box(
        modifier = Modifier
            .height(48.dp)
            .padding(horizontal = 4.dp),
        contentAlignment = Alignment.Center,
    ) {
        Text(
            text = "RG $text",
            color = Color.White,
            style = MaterialTheme.typography.labelMedium,
            modifier = Modifier
                .background(color = Color(0x66000000), shape = RoundedCornerShape(12.dp))
                .padding(horizontal = 8.dp, vertical = 4.dp)
                .semantics { contentDescription = description },
        )
    }
}

/**
 * Connect a [MediaController] to [PlaybackService] for audio and hand it
 * the current item, so music plays in the background — surviving this
 * screen leaving the back stack — with lockscreen / Bluetooth / Android
 * Auto controls + the OS now-playing widget. Returns null while
 * connecting, or for non-audio items ([enabled] = false).
 *
 * Only the controller (not the service player) is released when this
 * leaves the composition, so backing out keeps audio playing. Re-entering
 * for the item already playing in the service binds without restarting.
 * No artworkUri is set here: the screen shows the item's poster itself
 * (AudioNowPlaying), and art embedded in the file reaches it through the
 * service player's extracted metadata.
 *
 * The service builds the album queue around the one track handed over
 * (gapless — see PlaybackService / MusicQueue). A track that is already IN
 * that queue is jumped to rather than replacing the queue; a screen that
 * merely followed the queue onto its track ([AudioQueueFollow]) binds as-is.
 * The file's ReplayGain tags ride along in the extras so the service's gain
 * stage has them from the first sample.
 *
 * [explicitStart]: the screen was opened at a specific position (an
 * audiobook bookmark), so even the item already playing jumps there.
 *
 * [bindOnly]: the service already had this item current when the screen
 * prepared ([PlayerUiState.playingInService]) — bind to the queue as it is,
 * like a follower. Should the queue have moved on before the controller
 * connected, the follower in PlayerHost catches up with it; handing the item
 * over again would yank the queue back to a track that just ended.
 *
 * Built on the APPLICATION context, never the Activity's. A controller binds
 * to the service on the context it is given, and release() doesn't unbind
 * there and then: it posts the unbind (Media3's
 * SequencedFutureManager.lazyRelease, which holds it back up to 30 s while
 * commands are still unanswered). Swiping the task away from Recents with
 * this screen up destroyed the Activity; its context cleanup unbound the
 * "leaked ServiceConnection" itself, and the posted unbind then threw "Service
 * not registered" on the main thread — a crash (Galaxy S24 FE, Media3
 * 1.11.1). The application context outlives every screen, so the connection
 * is still registered whenever the unbind runs. MiniPlayerBar does the same.
 */
@Composable
private fun rememberAudioController(
    enabled: Boolean,
    source: PlaybackSource,
    itemId: String,
    item: ItemDetail?,
    explicitStart: Boolean,
    bindOnly: Boolean,
): MediaController? {
    val appContext = LocalContext.current.applicationContext
    return produceState<MediaController?>(initialValue = null, enabled, source, itemId) {
        if (!enabled) {
            value = null
            return@produceState
        }
        val following = AudioQueueFollow.consume(itemId)
        val token = SessionToken(appContext, ComponentName(appContext, PlaybackService::class.java))
        val future = MediaController.Builder(appContext, token).buildAsync()
        val controller: MediaController? = try {
            suspendCancellableCoroutine { cont ->
                future.addListener(
                    { cont.resumeWith(Result.success(runCatching { future.get() }.getOrNull())) },
                    ContextCompat.getMainExecutor(appContext),
                )
            }
        } catch (e: kotlinx.coroutines.CancellationException) {
            MediaController.releaseFuture(future)
            throw e
        } catch (_: Exception) {
            null
        }
        if (controller == null) {
            value = null
            return@produceState
        }

        // Don't restart the track that's already playing in the service
        // when the user re-opens the now-playing screen.
        val current = controller.currentMediaItem?.mediaId == itemId
        // An instant mix opened on this track (v2.6): the rest of the mix,
        // queued behind it as the whole playlist (see InstantMixQueue).
        val mixRest = if (following) null else {
            tv.onscreen.mobile.playback.InstantMixQueue.take(itemId, android.os.SystemClock.elapsedRealtime())
        }
        val mixItems = mixRest?.map { tv.onscreen.mobile.playback.QueueItems.placeholder(it.asChild(), it.albumId, mix = true) }
        if (mixItems != null && current) {
            // The mix starts with the track already playing: keep it going
            // and make the rest of the queue the mix.
            val at = controller.currentMediaItemIndex
            if (at + 1 < controller.mediaItemCount) controller.removeMediaItems(at + 1, controller.mediaItemCount)
            if (at > 0) controller.removeMediaItems(0, at)
            controller.addMediaItems(mixItems)
            if (controller.playbackState == Player.STATE_IDLE) controller.prepare()
            controller.playWhenReady = true
        } else if (mixItems != null && source is PlaybackSource.DirectPlay) {
            val extras = Bundle().apply {
                item?.type?.let { putString(PlaybackService.EXTRA_TYPE, it) }
                item?.parent_id?.let { putString(PlaybackService.EXTRA_PARENT_ID, it) }
                item?.index?.let { putInt(PlaybackService.EXTRA_INDEX, it) }
                putBoolean(PlaybackService.EXTRA_MIX, true)
                tv.onscreen.mobile.playback.ReplayGainExtras.write(
                    this,
                    tv.onscreen.mobile.playback.ReplayGain.fromFile(item?.files?.firstOrNull()),
                )
            }
            val first = MediaItem.Builder()
                .setUri(Uri.parse(source.url))
                .setMediaId(itemId)
                .setMediaMetadata(
                    MediaMetadata.Builder()
                        .setTitle(item?.title)
                        .apply { item?.index?.let { setTrackNumber(it) } }
                        .setExtras(extras)
                        .build(),
                )
                .build()
            // One call, so the service never sees the first track alone
            // (and wraps its album around it).
            controller.setMediaItems(listOf(first) + mixItems, 0, source.startMs)
            controller.prepare()
            controller.playWhenReady = true
        } else if (!current && !following && !bindOnly) {
            val startMs = (source as? PlaybackSource.DirectPlay)?.startMs ?: 0L
            val queuedAt = (0 until controller.mediaItemCount)
                .firstOrNull { controller.getMediaItemAt(it).mediaId == itemId }
            if (queuedAt != null) {
                // Already queued (another track of the playing album): jump,
                // keeping the queue — and its gapless hand-offs — intact.
                controller.seekTo(queuedAt, startMs)
                if (controller.playbackState == Player.STATE_IDLE) controller.prepare()
                controller.playWhenReady = true
            } else if (source is PlaybackSource.DirectPlay) {
                val extras = Bundle().apply {
                    item?.type?.let { putString(PlaybackService.EXTRA_TYPE, it) }
                    item?.parent_id?.let { putString(PlaybackService.EXTRA_PARENT_ID, it) }
                    item?.index?.let { putInt(PlaybackService.EXTRA_INDEX, it) }
                    tv.onscreen.mobile.playback.ReplayGainExtras.write(
                        this,
                        tv.onscreen.mobile.playback.ReplayGain.fromFile(item?.files?.firstOrNull()),
                    )
                }
                val mediaItem = MediaItem.Builder()
                    .setUri(Uri.parse(source.url))
                    .setMediaId(itemId)
                    .setMediaMetadata(
                        MediaMetadata.Builder()
                            .setTitle(item?.title)
                            .apply { item?.index?.let { setTrackNumber(it) } }
                            .setExtras(extras)
                            .build(),
                    )
                    .build()
                controller.setMediaItem(mediaItem, source.startMs)
                controller.prepare()
                controller.playWhenReady = true
            }
        } else if (current && explicitStart && !following) {
            // A bookmark in the item that's already playing: jump there
            // instead of carrying on from where it is.
            controller.seekTo((source as? PlaybackSource.DirectPlay)?.startMs ?: 0L)
            if (controller.playbackState == Player.STATE_IDLE) controller.prepare()
            controller.playWhenReady = true
        }
        value = controller
        awaitDispose { controller.release() }
    }.value
}

/** Lyrics keep this far from the screen's top and bottom edges. */
private val LYRICS_EDGE = 96.dp

/** The album or book the background service recorded its current item
 *  under ([PlaybackService.EXTRA_PARENT_ID]); null when it recorded none. */
private fun serviceParentId(player: Player): String? =
    (player.mediaMetadata.extras ?: player.currentMediaItem?.mediaMetadata?.extras)
        ?.getString(PlaybackService.EXTRA_PARENT_ID)

/** The OnScreen item type the background service recorded on its current
 *  item ([PlaybackService.EXTRA_TYPE]), read through a controller bound to
 *  it; null when it recorded none. */
private fun serviceItemType(player: Player): String? =
    (player.mediaMetadata.extras ?: player.currentMediaItem?.mediaMetadata?.extras)
        ?.getString(PlaybackService.EXTRA_TYPE)

/**
 * Marks a now-playing screen that was opened to FOLLOW the background queue
 * (the service moved to track Y, so the screen re-opens on Y) — as opposed to
 * the user asking to play Y. A follower binds to the queue as it is; without
 * the mark, a screen that composed after a quick second skip would "play" its
 * now-stale track and yank the queue back. Expires quickly so an abandoned
 * mark can't swallow a later real request.
 */
private object AudioQueueFollow {
    private const val TTL_MS = 10_000L
    @Volatile private var pending: Pair<String, Long>? = null

    fun expect(itemId: String) {
        pending = itemId to android.os.SystemClock.elapsedRealtime()
    }

    fun consume(itemId: String): Boolean {
        val p = pending ?: return false
        if (p.first != itemId) return false
        pending = null
        return android.os.SystemClock.elapsedRealtime() - p.second < TTL_MS
    }
}

/** Drop the host activity into PiP at a 16:9 aspect ratio. The
 *  Compose tree keeps rendering — Android composites the player
 *  surface into the floating window, controls automatically hide.
 *  Returning safely when the activity is null or the OS rejects the
 *  request keeps a misconfigured device from crashing the player. */
private fun enterPip(activity: Activity?) {
    if (activity == null || Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
    try {
        val params = PictureInPictureParams.Builder()
            .setAspectRatio(Rational(16, 9))
            .build()
        activity.enterPictureInPictureMode(params)
    } catch (_: Exception) {
        // Some launchers / form-factors reject PiP — swallow rather
        // than crash.
    }
}

/** The content duration progress and the Up Next lead-in count against, or
 *  [ContentDuration.UNKNOWN] — never the player's duration on a remux /
 *  transcode session, nor a dynamic or live window's (see ContentDuration). */
private fun contentDurationOf(player: Player, source: PlaybackSource, vm: PlayerViewModel): Long =
    vm.contentDurationMs(
        playerDurationMs = player.duration,
        playerDurationTrusted = ContentDuration.playerDurationTrusted(
            hlsSession = source is PlaybackSource.Hls,
            windowDynamic = player.isCurrentMediaItemDynamic,
            windowLive = player.isCurrentMediaItemLive,
        ),
    )

private fun formatAudioLabel(s: AudioStream): String {
    val parts = mutableListOf<String>()
    if (s.language.isNotEmpty()) parts += s.language
    if (s.title.isNotEmpty()) parts += s.title
    parts += "${s.channels}ch"
    parts += s.codec
    return parts.joinToString(" · ")
}

/** The thumbnail above the seekbar while the user drags it. It collects
 *  [PlayerViewModel.scrubPreview] itself, so a drag recomposes only this,
 *  not the player screen. */
@Composable
private fun ScrubPreviewOverlay(vm: PlayerViewModel) {
    val scrubPreview = vm.scrubPreview.collectAsStateWithLifecycle().value ?: return
    Box(
        modifier = Modifier
            .fillMaxSize()
            // Tracks the seek bar, which now sits inside the safe area.
            .safeDrawingPadding()
            .padding(bottom = 96.dp),
        contentAlignment = Alignment.BottomCenter,
    ) {
        androidx.compose.foundation.layout.Column(
            horizontalAlignment = Alignment.CenterHorizontally,
            modifier = Modifier
                .background(
                    color = Color(0xCC000000),
                    shape = RoundedCornerShape(6.dp),
                )
                .padding(8.dp),
        ) {
            val bitmap = scrubPreview.bitmap
            if (bitmap != null) {
                // Converted once per bitmap; moves within a cue keep it.
                val image = remember(bitmap) { bitmap.asImageBitmap() }
                androidx.compose.foundation.Image(
                    bitmap = image,
                    contentDescription = null,
                    modifier = Modifier.width(160.dp),
                )
                Spacer(Modifier.height(4.dp))
            }
            Text(
                text = formatScrubMs(scrubPreview.positionMs),
                color = Color.White,
                style = MaterialTheme.typography.labelMedium,
            )
        }
    }
}

/** Format a millisecond position as `H:MM:SS` (or `MM:SS` when under
 *  one hour). Used by the trickplay scrub-preview overlay so the label
 *  reads `1:23:45` not `5025000ms`. */
private fun formatScrubMs(ms: Long): String {
    val totalSec = ms / 1000
    val h = totalSec / 3600
    val m = (totalSec % 3600) / 60
    val s = totalSec % 60
    return if (h > 0) "%d:%02d:%02d".format(h, m, s) else "%d:%02d".format(m, s)
}

/**
 * Subtitle styling dialog. Mirrors the web client's panel: four pickers
 * (size, colour, background, outline) each driving a one-shot setter on
 * the VM that persists to DataStore. Style change reflects immediately
 * because [PlayerHost] subscribes to the prefs flow and re-applies on
 * each emission.
 */
@Composable
private fun SubtitleStyleDialog(
    style: SubtitleStyle,
    onSize: (SubtitleStyle.Size) -> Unit,
    onColor: (SubtitleStyle.TextColor) -> Unit,
    onBackground: (SubtitleStyle.Background) -> Unit,
    onOutline: (SubtitleStyle.Outline) -> Unit,
    onDismiss: () -> Unit,
) {
    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        title = { Text(stringResource(R.string.player_subtitle_style)) },
        text = {
            // Scrolls: four option rows outgrow a landscape phone.
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                StylePickerRow(
                    label = stringResource(R.string.player_style_size),
                    options = SubtitleStyle.Size.values().toList(),
                    active = style.size,
                    labelOf = ::styleLabel,
                    onPick = onSize,
                )
                StylePickerRow(
                    label = stringResource(R.string.player_style_color),
                    options = SubtitleStyle.TextColor.values().toList(),
                    active = style.color,
                    labelOf = ::styleLabel,
                    onPick = onColor,
                )
                StylePickerRow(
                    label = stringResource(R.string.player_style_background),
                    options = SubtitleStyle.Background.values().toList(),
                    active = style.background,
                    labelOf = ::styleLabel,
                    onPick = onBackground,
                )
                StylePickerRow(
                    label = stringResource(R.string.player_style_outline),
                    options = SubtitleStyle.Outline.values().toList(),
                    active = style.outline,
                    labelOf = ::styleLabel,
                    onPick = onOutline,
                )
            }
        },
    )
}

@Composable
private fun <T> StylePickerRow(
    label: String,
    options: List<T>,
    active: T,
    /** The option's name, as a string resource. */
    labelOf: (T) -> Int,
    onPick: (T) -> Unit,
) {
    Column(modifier = Modifier.padding(vertical = 6.dp)) {
        Text(label, style = MaterialTheme.typography.labelLarge)
        Spacer(Modifier.height(4.dp))
        Row {
            options.forEach { option ->
                val isActive = option == active
                TextButton(
                    onClick = { onPick(option) },
                ) {
                    Text(
                        text = stringResource(labelOf(option)),
                        // Active token gets the accent colour; the rest
                        // stay onSurfaceVariant so the row reads as
                        // "click any to change", not "this one's
                        // disabled".
                        color = if (isActive) MaterialTheme.colorScheme.primary
                            else MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

/**
 * Chapter list picker. Audiobooks especially benefit from this — a
 * 12-hour book with 24 chapters needs a "jump to chapter 7" surface
 * that the seekbar alone can't deliver. Active chapter is highlighted
 * in the primary colour; tap any row to seek there.
 */
@Composable
private fun ChapterPickerDialog(
    chapters: List<tv.onscreen.mobile.data.model.Chapter>,
    /** For the chapters' thumbnails (server-relative thumb_url). */
    serverUrl: String,
    currentPositionMs: Long,
    onSeek: (Long) -> Unit,
    onDismiss: () -> Unit,
) {
    val activeIdx = remember(chapters, currentPositionMs) {
        ChapterNav.activeIndex(chapters, currentPositionMs)
    }
    val listState = rememberLazyListState()
    // Auto-scroll so the user sees their current chapter on open.
    LaunchedEffect(activeIdx) {
        if (activeIdx >= 0) {
            val target = (activeIdx - 2).coerceAtLeast(0)
            listState.animateScrollToItem(target)
        }
    }
    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        title = { Text(stringResource(R.string.player_chapters)) },
        text = {
            LazyColumn(state = listState) {
                itemsIndexed(chapters) { idx, chapter ->
                    val isActive = idx == activeIdx
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clickable { onSeek(chapter.start_ms) }
                            .padding(vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        // The chapter's still, once the server has made the
                        // item's seek-bar sprites (v2.6). Decorative: the
                        // title says which chapter it is.
                        ChapterNav.thumbUrl(serverUrl, chapter)?.let { url ->
                            coil.compose.AsyncImage(
                                model = url,
                                contentDescription = null,
                                contentScale = androidx.compose.ui.layout.ContentScale.Crop,
                                modifier = Modifier
                                    .width(96.dp)
                                    .aspectRatio(16f / 9f)
                                    .background(MaterialTheme.colorScheme.surfaceVariant),
                            )
                            Spacer(Modifier.width(12.dp))
                        }
                        Text(
                            text = ChapterNav.formatStart(chapter.start_ms),
                            style = MaterialTheme.typography.labelMedium,
                            color = if (isActive) MaterialTheme.colorScheme.primary
                                else MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.width(72.dp),
                        )
                        Text(
                            text = ChapterNav.displayTitleText(chapter, idx).asString(),
                            style = MaterialTheme.typography.bodyMedium,
                            color = if (isActive) MaterialTheme.colorScheme.primary
                                else MaterialTheme.colorScheme.onSurface,
                        )
                    }
                }
            }
        },
    )
}

/**
 * Synced + plain lyrics overlay. When [cues] is non-null the renderer
 * highlights the cue covering [positionMs] (LRC line-by-line); when
 * only [plain] is present we show a static scroll. Tap-anywhere
 * dismisses so the overlay never traps the user.
 */
@Composable
private fun LyricsOverlay(
    cues: List<tv.onscreen.mobile.lyrics.LrcParser.Cue>?,
    plain: String?,
    positionMs: Long,
    onDismiss: () -> Unit,
    topPadding: androidx.compose.ui.unit.Dp,
) {
    val activeIndex = remember(cues, positionMs) {
        if (cues.isNullOrEmpty()) -1
        else {
            val active = tv.onscreen.mobile.lyrics.LrcParser.cueAt(cues, positionMs)
            if (active != null) cues.indexOf(active) else -1
        }
    }
    val listState = rememberLazyListState()
    // Auto-scroll to keep the active line near the top third of the
    // overlay. Skip when there's no active line yet (intro before
    // first cue) or when the user is dragging — they probably want
    // to read ahead.
    LaunchedEffect(activeIndex) {
        if (activeIndex >= 0) {
            // Place the active cue ~3 lines down so the user sees a
            // bit of context above (just-finished line).
            val target = (activeIndex - 3).coerceAtLeast(0)
            listState.animateScrollToItem(target)
        }
    }
    Box(
        modifier = Modifier
            .fillMaxSize()
            .background(Color(0xE6000000))
            .clickable(onClick = onDismiss),
        contentAlignment = Alignment.Center,
    ) {
        if (!cues.isNullOrEmpty()) {
            LazyColumn(
                state = listState,
                modifier = Modifier
                    .fillMaxSize()
                    .padding(start = 24.dp, end = 24.dp, top = topPadding, bottom = LYRICS_EDGE),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                itemsIndexed(cues) { idx, cue ->
                    val isActive = idx == activeIndex
                    Text(
                        text = if (cue.text.isEmpty()) "♪" else cue.text,
                        color = if (isActive) Color.White
                            else Color(0x99FFFFFF),
                        style = if (isActive) MaterialTheme.typography.titleMedium
                            else MaterialTheme.typography.bodyMedium,
                    )
                }
            }
        } else if (plain != null) {
            // Plain-text fallback: simple scrollable column. No
            // line-by-line highlight since we have no timing.
            val scroll = rememberScrollState()
            Text(
                text = plain,
                color = Color.White,
                style = MaterialTheme.typography.bodyLarge,
                modifier = Modifier
                    .fillMaxSize()
                    .padding(start = 24.dp, end = 24.dp, top = topPadding, bottom = LYRICS_EDGE)
                    .verticalScroll(scroll),
            )
        }
    }
}

/**
 * Playback-speed picker: an audiobook's [speeds] or a video's, the [current]
 * one marked. Whole rows are tappable, like the audio picker's.
 */
@Composable
private fun SpeedDialog(
    speeds: List<Float>,
    current: Float,
    onPick: (Float) -> Unit,
    onDismiss: () -> Unit,
) {
    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        title = { Text(stringResource(R.string.player_speed_title)) },
        text = {
            // Scrolls: in landscape the presets ran past the dialog and the
            // fastest ones sat under the Close button, unreachable.
            Column(modifier = Modifier.verticalScroll(rememberScrollState())) {
                speeds.forEach { rate ->
                    Row(
                        modifier = Modifier
                            .fillMaxWidth()
                            .clickable(onClick = { onPick(rate) })
                            .padding(vertical = 8.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        RadioButton(selected = AudiobookSpeed.same(rate, current), onClick = null)
                        Spacer(Modifier.width(8.dp))
                        Text(AudiobookSpeed.label(rate))
                    }
                }
            }
        },
    )
}

/**
 * "Add bookmark": the position it was opened at, plus an optional note
 * (the server's 500-character limit enforced as you type).
 */
@Composable
private fun AddBookmarkDialog(
    positionMs: Long,
    onAdd: (String) -> Unit,
    onDismiss: () -> Unit,
) {
    var note by remember { mutableStateOf("") }
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(stringResource(R.string.bookmark_add)) },
        text = {
            Column {
                Text(
                    stringResource(R.string.bookmark_add_at, ChapterNav.formatStart(positionMs)),
                    style = MaterialTheme.typography.bodyMedium,
                )
                Spacer(Modifier.height(12.dp))
                androidx.compose.material3.OutlinedTextField(
                    value = note,
                    onValueChange = { note = BookmarkFormat.limitNote(it) },
                    label = { Text(stringResource(R.string.bookmark_note_label)) },
                    supportingText = {
                        Text(stringResource(R.string.bookmark_note_count, BookmarkFormat.noteLength(note), BookmarkFormat.NOTE_MAX))
                    },
                    modifier = Modifier.fillMaxWidth(),
                )
            }
        },
        confirmButton = {
            TextButton(onClick = { onAdd(note) }) { Text(stringResource(R.string.bookmark_add_confirm)) }
        },
        dismissButton = {
            TextButton(onClick = onDismiss) { Text(stringResource(R.string.cancel)) }
        },
    )
}

/**
 * Sleep-timer picker. Quick-pick chips for the common minute durations
 * plus an "End of track" chip (for a book, [chapterMode]: "End of
 * chapter") and an "Off" cancel. Active selection is highlighted with the
 * primary colour. Dismiss without picking leaves the timer unchanged.
 */
@Composable
private fun SleepTimerDialog(
    active: SleepTimerState?,
    chapterMode: Boolean,
    onPick: (SleepTimer) -> Unit,
    onDismiss: () -> Unit,
) {
    val endOfChapter = stringResource(R.string.sleep_end_of_chapter)
    val endOfTrack = stringResource(R.string.player_sleep_end_of_track)
    val off = stringResource(R.string.player_sleep_off)
    AlertDialog(
        onDismissRequest = onDismiss,
        confirmButton = { TextButton(onClick = onDismiss) { Text(stringResource(R.string.close)) } },
        title = { Text(stringResource(R.string.player_sleep_timer)) },
        text = {
            Column {
                if (active != null) {
                    Text(
                        text = stringResource(
                            R.string.player_sleep_active,
                            when (active.mode) {
                                is SleepTimer.Minutes -> SleepTimerMath.formatRemaining(active.remainingMs)
                                SleepTimer.EndOfTrack -> endOfTrack
                                SleepTimer.EndOfChapter -> endOfChapter
                                SleepTimer.Off -> off
                            },
                        ),
                        style = MaterialTheme.typography.labelLarge,
                        color = MaterialTheme.colorScheme.primary,
                    )
                    Spacer(Modifier.height(8.dp))
                }
                // Quick-pick row. FlowRow would be ideal here; the
                // pickers fit on one phone-portrait line so a regular
                // Row keeps things terse.
                Row {
                    SleepTimerMath.QUICK_PICKS_MIN.forEach { mins ->
                        val isActive = (active?.mode as? SleepTimer.Minutes)?.total == mins
                        TextButton(onClick = { onPick(SleepTimer.Minutes(mins)) }) {
                            Text(
                                text = stringResource(R.string.player_sleep_minutes, mins),
                                color = if (isActive) MaterialTheme.colorScheme.primary
                                    else MaterialTheme.colorScheme.onSurfaceVariant,
                            )
                        }
                    }
                }
                Row {
                    // A book stops at the end of the chapter being heard
                    // (its embedded mark, or the chapter file's end).
                    val endMode = if (chapterMode) SleepTimer.EndOfChapter else SleepTimer.EndOfTrack
                    val isEot = active?.mode == endMode
                    TextButton(onClick = { onPick(endMode) }) {
                        Text(
                            if (chapterMode) endOfChapter else endOfTrack,
                            color = if (isEot) MaterialTheme.colorScheme.primary
                                else MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    TextButton(onClick = { onPick(SleepTimer.Off) }) {
                        Text(off, color = MaterialTheme.colorScheme.error)
                    }
                }
            }
        },
    )
}

/** A subtitle style option's name, as a string resource. */
private fun styleLabel(option: Any): Int = when (option) {
    SubtitleStyle.Size.SMALL -> R.string.player_style_size_small
    SubtitleStyle.Size.MEDIUM -> R.string.player_style_size_medium
    SubtitleStyle.Size.LARGE -> R.string.player_style_size_large
    SubtitleStyle.TextColor.WHITE -> R.string.player_style_color_white
    SubtitleStyle.TextColor.YELLOW -> R.string.player_style_color_yellow
    SubtitleStyle.TextColor.BLACK -> R.string.player_style_color_black
    SubtitleStyle.TextColor.RED -> R.string.player_style_color_red
    SubtitleStyle.Background.NONE -> R.string.player_style_background_none
    SubtitleStyle.Background.TRANSLUCENT -> R.string.player_style_background_translucent
    SubtitleStyle.Background.OPAQUE -> R.string.player_style_background_opaque
    SubtitleStyle.Outline.NONE -> R.string.player_style_outline_none
    SubtitleStyle.Outline.LIGHT -> R.string.player_style_outline_light
    SubtitleStyle.Outline.HEAVY -> R.string.player_style_outline_heavy
    else -> error("not a subtitle style option: $option")
}

/** The words of a subtitle track's label, in the app's language. */
@Composable
private fun subtitleWords(): SubtitleTracks.Words {
    val resources = LocalResources.current
    return SubtitleTracks.Words { id, args ->
        if (args.isEmpty()) resources.getString(id) else resources.getString(id, *args)
    }
}
