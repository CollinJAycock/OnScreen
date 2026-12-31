<script lang="ts">
  import { onMount, onDestroy, tick } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '#lib/stores/page.svelte.ts';
  import { itemApi, mediaApi, libraryApi, peopleApi, transcodeApi, userApi, subtitleApi, assetUrl, apiBeacon, ApiRequestError, type ItemDetail, type ChildItem, type ItemFile, type MediaItem, type MatchCandidate, type PosterCandidate, type AudioStream, type SubtitleStream, type ExternalSubtitle, type SubtitleSearchResult, type Credit, type EpisodeOrder, type MetadataEditResult, type OptimizedVersion } from '#lib/api.ts';
  import { externalRatingChips } from '#lib/externalRatings.ts';
  import { heroLogoPath, studioKindLabel } from '#lib/studios.ts';
  import { cssUrl } from '#lib/cssurl.ts';
  import { progressUpdates } from '#lib/stores/notifications.ts';
  // Admin stop (Now Playing): playback.stop SSE + PLAYBACK_STOPPED refusals.
  import { playbackStops } from '#lib/stores/notifications.ts';
  import { getClientName, getRemoteAssetToken } from '#lib/api.ts';
  import { fetchHere, hlsProof } from '#lib/serverProof.ts';
  import { isStopForPlayer, adminStopText, PLAYBACK_STOPPED_CODE } from '#lib/playback-stop.ts';
  import { parentalBlockMessage, isParentalLimitError } from '#lib/parental.ts';
  import { parseAtParam } from '#lib/playback-transfer.ts';
  import { detectClientCaps, demoteCodec, isCodecDemoted, canDirectPlay as canDirectPlayDecision, canRemuxVideo as canRemuxVideoDecision, settleWithin, VERDICT_WAIT_MS } from '#lib/playback-decision.ts';
  import { groupVersions, keepPlayingVersion, playableDurationMs, promoteVersion, versionLabel } from '#lib/fileVersions.ts';
  import { capabilities } from '#lib/stores/capabilities.ts';
  import { onlineSubtitlesVisible } from '#lib/featureGates.ts';
  import { confirmAction } from '#lib/native.ts';
  import {
    sleepTimer,
    startSleepTimer,
    cancelSleepTimer,
    formatRemaining,
    type SleepTimerMode,
  } from '#lib/stores/sleepTimer.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { t, tn, i18n, locale, type MessageKey } from '#lib/i18n/index.svelte.ts';
  import {
    pollForItemChange, updatedSince, matchApplied, matchAppliedMsg,
    refreshUpdatedMsg, refreshNoChangeMsg, matchPendingMsg,
  } from '#lib/itemRefresh.ts';
  import Hls from 'hls.js';
  import { hlsWorkerUrl } from '#lib/hlsWorker.ts';
  import PlaylistPicker from '#lib/components/PlaylistPicker.svelte';
  import CollectionPicker from '#lib/components/CollectionPicker.svelte';
  import ItemLabels from '#lib/components/ItemLabels.svelte';
  import PlayOnButton from '#lib/components/PlayOnButton.svelte';
  import FranchiseShelf from '#lib/components/FranchiseShelf.svelte';
  import ReportProblemButton from '#lib/components/ReportProblemButton.svelte';
  import DownloadMenu from '#lib/components/DownloadMenu.svelte';
  import OptimizePanel from '#lib/components/OptimizePanel.svelte';
  import RequestMoreSeasonsButton from '#lib/components/RequestMoreSeasonsButton.svelte';
  import LinkedFrom from '#lib/components/LinkedFrom.svelte';
  import OutpostPin from '#lib/components/OutpostPin.svelte';
  import MetadataEditor from '#lib/components/MetadataEditor.svelte';
  import ItemMetadataEditor from '#lib/components/ItemMetadataEditor.svelte';
  import { withSavedMetadata } from '#lib/metadataEdit.ts';
  // Subtitle styling: full preference set (size, color, background,
  // outline) lives in ./subtitle-style. Helper handles localStorage
  // load / save, schema migration from the v1 size-only key, and the
  // CSS-string emit consumed by the cue overlay below. Direct unit
  // tests in subtitle-style.test.ts.
  import {
    loadSubtitleStyle,
    saveSubtitleStyle,
    subtitleCueStyle,
    escapeCueText,
    type SubtitleStyle,
    type SubtitleSize,
    type SubtitleColor,
    type SubtitleBackground,
    type SubtitleOutline,
  } from './subtitle-style';
  import { pickPreferredSubtitle, subtitleModeOf, langMatches, type SubtitleMode } from './subtitle-select';
  import { distinctLabels, formatName, languageName, orderTracks } from './track-labels';
  import { watchForPicture } from './picture-check';
  import { formatRate } from '#lib/audiobook.ts';
  import {
    VIDEO_SPEEDS, carrySpeed, loadNightMode, nightModeOffered, saveNightMode, speedNeedsRestart, speedOffered, takeCarriedSpeed,
  } from '#lib/videoPlayback.ts';
  // Image subtitles (PGS / VobSub): OCR text version if there is one, else
  // burned into a transcode. Decisions tested in #lib/subtitleBurn.test.ts.
  import {
    BURN_ERROR_CODES,
    applyBurn,
    imageSubtitleOptions,
    planSubtitlePick,
    type ImageSubtitleOption,
    type SubtitlePick,
  } from '#lib/subtitleBurn.ts';
  // Subtitle sync: the session-only adjustment and the admin's
  // "Save for everyone" server offset. Tested in subtitle-offset.test.ts.
  import { OFFSET_STEPS_MS, stepDelay, formatOffset, offsetToSave } from './subtitle-offset';
  // Watched marks + the show / season Play target. Pure helpers, tested
  // in #lib/watchState.test.ts.
  import type { UpNext } from '#lib/api.ts';
  import { upNextLabel, markAllOptions, detailWatched } from '#lib/watchState.ts';
  import {
    nextEpisode as nextEpisodeAfter,
    previousEpisode as previousEpisodeBefore,
    episodeHeading,
    episodeNumberLabel
  } from '#lib/episodeRange.ts';
  // Chromecast / Google Cast sender. Pure helpers (profiles, plan, LOAD
  // payloads, timeline math) live in #lib/cast and the per-cast SDK glue in
  // #lib/castSession, both unit-tested; this page connects the device and
  // routes its controls to the cast while one runs.
  import { canCastFile, type CastSubtitleChoice } from '#lib/cast.ts';
  import { CastController, type CastState } from '#lib/castSession.ts';
  import { AUTO_SKIP_ADS_KEY, commercialAt, commercialId, fileCommercials } from '#lib/commercials.ts';

  let showPlaylistPicker = false;
  let showCollectionPicker = false;

  $: id = $page.params.id!;

  let mounted = false;
  let prevId = '';
  // Page generation: bumped when the page moves to another title (the
  // id-change block) and when it is destroyed. Async work for the current
  // title captures it before an await and stops when it has changed: the
  // answer belongs to a title the viewer has left. A transcode session that
  // started that late is stopped (switchToTranscode).
  let pageGen = 0;

  let item: ItemDetail | null = null;
  // The clear logo replaces the text title on movie / show details; a logo
  // that fails to load falls back to the title (keyed by item, so the next
  // item tries its own).
  let logoFailedFor: string | null = null;
  $: heroLogo = item && logoFailedFor !== item.id ? heroLogoPath(item) : null;
  let siblings: ChildItem[] = []; // other episodes in the same season
  let cast: Credit[] = [];
  let playRequested = false; // movies: detail page until user hits Play
  let loading = true;
  let error = '';
  let tonemapWarning = '';

  // Parental watch-limit block. Set when the server returns 403
  // PARENTAL_LIMIT — either pre-flight at playback start, or on a
  // progress heartbeat once the daily cap is hit / the allowed-hours
  // window closes mid-session. When true, the player tears down the
  // stream and shows blockedMessage in place of the video.
  let blocked = false;
  let blockedMessage = '';

  // Admin stop from Now Playing: set when a playback.stop event targets this
  // player, or the server refuses the stream with 403 PLAYBACK_STOPPED. The
  // video is torn down and replaced by this message (#lib/playback-stop).
  let adminStopMessage = '';
  // Set when the server refuses playback because the account is at its
  // concurrent-stream limit (429 TOO_MANY_SESSIONS) — from the play decision
  // or from transcode start. Shown in place of the video.
  let streamLimitMessage = '';
  // "Play on…" sent this title to another device (handleHandoff): playback
  // here is torn down and this names where it went. The receiver's session
  // supersedes ours on the server anyway (a new session from the same user
  // on the same item replaces the old), so a player left paused here would
  // only go on to fail its next segment fetch (fragLoadError).
  let handedOffTo = '';

  // Video element reference
  let videoEl: HTMLVideoElement;
  let containerEl: HTMLDivElement;

  // Playback state
  let paused = true;
  let currentTime = 0;
  let duration = 0;
  let volume = 1;
  let muted = false;
  let buffered = 0; // 0-1
  let fullscreen = false;
  let ended = false;

  // Controls visibility
  let showControls = true;
  let hideTimer: ReturnType<typeof setTimeout> | null = null;

  // Seeking via drag
  let seeking = false;
  // The content position (seconds) shown while switchToTranscode replaces the
  // stream, or null: the old stream's clock is meaningless once it's torn down.
  let restartHoldSec: number | null = null;
  let seekBarEl: HTMLDivElement;

  // Trickplay (seekbar thumbnail previews). Cues come from a WebVTT index
  // served at /trickplay/{id}/index.vtt; each cue points at a region of a
  // sprite sheet via #xywh=x,y,w,h. When unavailable, hover preview falls
  // back to a time label only.
  type TrickplayCue = {
    start: number; // seconds
    end: number;
    url: string; // resolved sprite URL
    x: number;
    y: number;
    w: number;
    h: number;
  };
  let trickplayCues: TrickplayCue[] = [];
  let trickplayBaseURL = ''; // e.g. /trickplay/<itemID>/
  let hoverVisible = false;
  let hoverX = 0; // px from left of seek bar
  let hoverTime = 0; // seconds in content time

  // Progress save timer
  let progressTimer: ReturnType<typeof setInterval> | null = null;

  // Quality picker — width is used for filtering (stable across aspect ratios),
  // height is sent to the backend for the actual transcode resolution.
  type QualityOption = { label: string; height: number; width: number };
  const qualityOptions: QualityOption[] = [
    { label: 'Auto (Direct Play)', height: 0,    width: 0 },
    { label: '4K (2160p)',         height: 2160, width: 3840 },
    { label: '1080p',              height: 1080, width: 1920 },
    { label: '720p',               height: 720,  width: 1280 },
    { label: '480p',               height: 480,  width: 854 },
    { label: '360p',               height: 360,  width: 640 },
  ];
  let selectedQuality: QualityOption = qualityOptions[0];
  let showQualityMenu = false;
  let showVersionMenu = false;
  let showSleepTimerMenu = false;

  // Night mode: this browser's saved choice, and whether the stream on screen
  // really has it (its start answered so). The control shows the second.
  let nightMode = loadNightMode();
  let nightModeActive = false;
  let nightModeBusy = false;
  // Night mode took over from the optimized version, so off goes back to it.
  let nightLeftOptimized = false;
  // Video speed, for this title and the next episode it runs into. A
  // converting session keeps up with sessionRate at most.
  let showSpeedMenu = false;
  let playbackSpeed = 1;
  let sessionRate = 1;
  // Neither switch starts a paused video: the stream it brings waits.
  let keepPaused = false;

  // Sleep-timer menu options: time-based plus an "end of episode" mode
  // for TV shows where the natural item boundary is the right place to
  // stop. The episode option appears in the menu only when the current
  // item is an episode (sleep-after-this-movie isn't a useful thing).
  const sleepTimerOptions: { mode: SleepTimerMode; label: MessageKey }[] = [
    { mode: '15m', label: 'player.sleep.15m' },
    { mode: '30m', label: 'player.sleep.30m' },
    { mode: '45m', label: 'player.sleep.45m' },
    { mode: '60m', label: 'player.sleep.60m' },
    { mode: 'episode', label: 'player.sleep.episode' },
  ];

  // Pause + toast when the duration timer fires. Episode mode never
  // calls this — it gates the auto-next-episode handler instead.
  function onSleepTimerFire() {
    if (videoEl && !videoEl.paused) videoEl.pause();
    toast.success(t('player.sleep.endedPaused'));
  }

  function pickSleepTimer(mode: SleepTimerMode) {
    showSleepTimerMenu = false;
    if (mode === 'off') {
      cancelSleepTimer();
      return;
    }
    startSleepTimer(mode, onSleepTimerFire);
    if (mode === 'episode') {
      toast.success(t('player.sleep.setEpisode'));
    } else {
      const opt = sleepTimerOptions.find((o) => o.mode === mode);
      toast.success(t('player.sleep.setFor', { duration: opt ? t(opt.label) : '' }));
    }
  }

  // Subtitle picker
  let showSubtitleMenu = false;
  // A picked subtitle is either an embedded stream (served via
  // /media/subtitles/{fileId}/{streamIndex}) or an external one (served via
  // /media/external-subtitles/{subId}). The unified shape lets the renderer
  // load cues from one URL without caring where it came from.
  type PickedSubtitle = {
    key: string;        // stable id for active highlight
    label: string;
    language: string;
    forced: boolean;
    sdh: boolean;
    /** The file flags the track default: the pick with no preferred language. */
    default?: boolean;
    url: string;
    origin: 'embedded' | 'external';
    // Where an admin's "Save for everyone" sends the offset, and the
    // server offset already baked into the cues at url.
    fileId: string;
    streamIndex?: number; // embedded
    subId?: string;       // external
    offsetMs: number;
  };
  let selectedSubtitle: PickedSubtitle | null = null;
  // The preference the subtitle was auto-picked by, kept for the re-pick an
  // audio switch makes in the "foreign" mode; and whether the viewer chose a
  // subtitle on this title, which no re-pick overrides.
  let subtitlePref: { lang: string | null; mode: SubtitleMode } | null = null;
  let subtitlePickedByViewer = false;
  // The image subtitle stream (absolute index) burned into the current
  // transcode, or null. Mutually exclusive with selectedSubtitle: a burned
  // track has no cues for the overlay. Every session restart carries it
  // (applyBurn in switchToTranscode) until the viewer picks something else.
  let burnedStreamIndex: number | null = null;
  const subtitleSizes = ['small', 'medium', 'large'] as const satisfies readonly SubtitleSize[];
  const subtitleColors = ['white', 'yellow', 'black', 'red'] as const satisfies readonly SubtitleColor[];
  const subtitleBackgrounds = ['none', 'translucent', 'opaque'] as const satisfies readonly SubtitleBackground[];
  const subtitleOutlines = ['none', 'light', 'heavy'] as const satisfies readonly SubtitleOutline[];

  let subtitleStyle: SubtitleStyle = loadSubtitleStyle();
  // Convenience accessor — keeps the existing template references
  // (`subs-{subtitleSize}`) wiring during the refactor.
  $: subtitleSize = subtitleStyle.size;
  // Helper to commit a single-field update + persist. Keeps each
  // button's click handler a one-liner.
  function updateSubtitleStyle(patch: Partial<SubtitleStyle>) {
    subtitleStyle = { ...subtitleStyle, ...patch };
    saveSubtitleStyle(subtitleStyle);
  }
  // Subtitle delay in seconds (positive = subs appear later, negative = earlier).
  // Session-only and local to this player; it applies on top of the cues the
  // server sends, which already carry any saved server offset.
  let subtitleDelay = 0;
  // Server offsets saved from this page, by picked-subtitle key — the item
  // payload behind textSubtitles still has the old value.
  let savedSubtitleOffsets: Record<string, number> = {};
  let savingSubtitleOffset = false;
  $: selectedServerOffset = selectedSubtitle
    ? (savedSubtitleOffsets[selectedSubtitle.key] ?? selectedSubtitle.offsetMs)
    : 0;

  // Admin "Save for everyone": fold the local adjustment into the server
  // offset, reload the (now server-shifted) cues, then drop the local
  // adjustment so the timing on screen doesn't jump.
  async function saveSubtitleOffset() {
    const sel = selectedSubtitle;
    if (!sel || savingSubtitleOffset || subtitleDelay === 0) return;
    const next = offsetToSave(selectedServerOffset, subtitleDelay);
    savingSubtitleOffset = true;
    try {
      if (sel.origin === 'external' && sel.subId) {
        await subtitleApi.setOffset(sel.subId, next);
      } else if (sel.streamIndex !== undefined) {
        await subtitleApi.setStreamOffset(sel.fileId, sel.streamIndex, next);
      } else {
        return;
      }
      savedSubtitleOffsets = { ...savedSubtitleOffsets, [sel.key]: next };
      await loadSubtitleCues(sel.url);
      subtitleDelay = 0;
      toast.success(t('player.subtitles.offsetSaved', { offset: formatOffset(next) }));
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('player.subtitles.offsetSaveFailed'));
    } finally {
      savingSubtitleOffset = false;
    }
  }

  // ── Cast / Chromecast ──────────────────────────────────────────────
  // SDK loaded asynchronously via cast_sender.js — only available on
  // Chrome and Edge (Chromium with Cast support). castAvailable goes
  // true once the framework loads; castConnected goes true while a
  // session is active. The button surface only appears when the SDK
  // exists, so a non-Cast browser sees nothing.
  let castAvailable = false;
  let castConnected = false;
  let castReceiverName = '';
  let castSessionLoading = false;
  // Track listener so we can detach in onDestroy without leaking.
  let castSessionListener: ((evt: any) => void) | null = null;

  // initCast loads cast_sender.js and registers our session-state
  // listener. The script and its one __onGCastApiAvailable call happen once
  // per page load, but this component mounts once per visit to a title: a
  // later visit finds the API's verdict recorded (window
  // __onscreenCastAvailable) and sets up its own listener directly, which
  // onDestroy removes. Failures swallow: a non-Cast browser, an offline LAN,
  // or a blocked Google CDN simply leaves castAvailable=false and the UI
  // hides the button. No error surface needed.
  function initCast() {
    if (castAvailable) return;
    if (typeof window === 'undefined') return;
    const w = window as any;
    if (w.__onscreenCastAvailable === true) { setupCast(); return; }
    if (w.__onscreenCastAvailable === false) return;
    // The Cast framework calls back through this global once the
    // script finishes loading and probes for receivers. Define it
    // BEFORE injecting the script so the callback isn't missed. Still
    // loading from an earlier visit: the callback is this visit's now.
    w.__onGCastApiAvailable = (avail: boolean) => {
      w.__onscreenCastAvailable = !!avail;
      if (avail) setupCast();
    };
    // Inject the SDK script. The query string asks for the framework
    // (not just the legacy bare API) so cast.framework is available.
    const existing = document.querySelector('script[data-cast-sdk]');
    if (existing) return;
    const s = document.createElement('script');
    s.src = 'https://www.gstatic.com/cv/js/sender/v1/cast_sender.js?loadCastFramework=1';
    s.async = true;
    s.setAttribute('data-cast-sdk', '1');
    document.head.appendChild(s);
  }

  function setupCast() {
    const w = window as any;
    try {
      const ctx = w.cast.framework.CastContext.getInstance();
      // Options are the page load's, set by the first visit.
      if (!w.__onscreenCastConfigured) {
        ctx.setOptions({
          // Default Media Receiver — Google's pre-published receiver
          // app that handles MP4/HLS without us shipping a custom one.
          receiverApplicationId: w.chrome.cast.media.DEFAULT_MEDIA_RECEIVER_APP_ID,
          autoJoinPolicy: w.chrome.cast.AutoJoinPolicy.ORIGIN_SCOPED,
        });
        w.__onscreenCastConfigured = true;
      }
      castSessionListener = (evt: any) => {
        // SESSION_STATE_CHANGED — track CONNECTED / DISCONNECTED so
        // the UI button can switch label and the local <video> can
        // pause/resume in sync with the receiver.
        const state = evt?.sessionState ?? '';
        castConnected = state === 'SESSION_STARTED' || state === 'SESSION_RESUMED';
        if (castConnected) {
          castReceiverName = ctx.getCurrentSession()?.getCastDevice?.()?.friendlyName ?? 'Cast';
          // Pause local playback once the receiver takes over —
          // otherwise audio plays from both surfaces.
          if (videoEl && !videoEl.paused) videoEl.pause();
        } else {
          castReceiverName = '';
        }
        // The receiver went away (stopped from here, the TV, the Home
        // app, or the connection dropped): stop the server side and hand
        // playback back to this page.
        if (state === 'SESSION_ENDED' && castCtl) void onCastEnded();
      };
      ctx.addEventListener(
        w.cast.framework.CastContextEventType.SESSION_STATE_CHANGED,
        castSessionListener,
      );
      castAvailable = true;
    } catch {
      // SDK loaded but the framework didn't initialise (e.g. cast
      // is blocked by enterprise policy). Leave castAvailable false.
    }
  }

  // The running cast (null when this page isn't casting). While it's set the
  // player's controls (play/pause, seek bar, keys) drive the receiver, the
  // scrubber shows the receiver's position, and the controller — not this
  // page — reports progress, as the Chromecast.
  let castCtl: CastController | null = null;
  // The local player was on an HLS session when the cast took over: it was
  // torn down (the cast's own session supersedes it server-side anyway, and
  // a paused hls.js polling a dead session would restart it), so the way
  // back starts a fresh one.
  let castTookLocalHls = false;
  // Set when the page moved to another title mid-cast: that title's start
  // goes to the still-connected device instead of this page's player.
  let castFollowNext = false;

  // castStart casts the current item: opens the device picker when no
  // receiver is connected yet, hands the local playhead over, and lets the
  // CastController (#lib/castSession) pick direct cast or an HLS session
  // from the server's decision for the Chromecast's profile.
  async function castStart() {
    if (!castAvailable || !item || !item.files?.length || castCtl) return;
    const file = item.files[0];
    if (!canCastFile(file)) return;
    castSessionLoading = true;
    try {
      const w = window as any;
      const ctx = w.cast.framework.CastContext.getInstance();
      if (!ctx.getCurrentSession()) {
        // Opens the device picker; resolves once the user picks a device
        // and rejects on cancel.
        try {
          await ctx.requestSession();
        } catch {
          return;
        }
      }
      if (!ctx.getCurrentSession() || !item) return;

      // Hand off the local playhead in CONTENT time (an offset HLS session's
      // element time is stream-relative).
      const positionSec = videoEl && Number.isFinite(videoEl.currentTime) && (videoEl.currentTime > 0 || hlsActive)
        ? videoEl.currentTime + hlsOffsetSec
        : (item.view_offset_ms ?? 0) / 1000;
      if (videoEl && !videoEl.paused) videoEl.pause();
      stopProgressTimer();
      if (hlsActive) {
        castTookLocalHls = true;
        destroyHls();
        await stopTranscodeSession();
      }
      const sel = selectedSubtitle;
      const subtitle: CastSubtitleChoice | null = sel
        ? { origin: sel.origin, fileId: sel.fileId, streamIndex: sel.streamIndex, subId: sel.subId, label: sel.label, language: sel.language }
        : null;
      const ctl = new CastController(window, window.location.origin, {
        decide: (itemId, caps, fileId, night) => transcodeApi.decideFor(itemId, caps, fileId, night),
        start: (itemId, caps, body) => transcodeApi.startFor(itemId, caps, body),
        stop: (sid, token) => transcodeApi.stop(sid, token),
        progress: (itemId, posMs, durMs, state, decision, clientName) =>
          itemApi.progress(itemId, posMs, durMs, state, decision, clientName),
        fetchText: async (url, signal) => {
          const r = await fetch(url, { signal, cache: 'no-store' });
          if (!r.ok) throw new Error(`playlist: HTTP ${r.status}`);
          return r.text();
        },
        assetToken: getRemoteAssetToken,
      }, onCastState, (msg) => toast.error(msg));
      castCtl = ctl;
      const ok = await ctl.start({
        item,
        file,
        positionSec,
        durationSec: duration > 0 ? duration : (item.duration_ms ?? file.duration_ms ?? 0) / 1000,
        audioStreamIndex: selectedAudioIndex >= 0 ? selectedAudioIndex : undefined,
        subtitle,
        burnStreamIndex: burnedStreamIndex,
        nightMode: nightMode && nightModeOffered(item),
      });
      // Refused or failed (the controller has said why): nothing plays on
      // the receiver, so control comes back here. The device stays
      // connected; the Cast button tries again.
      if (!ok && castCtl === ctl) await onCastEnded();
    } catch (e) {
      toast.error(e instanceof Error && e.message ? e.message : t('player.cast.startFailed'));
    } finally {
      castSessionLoading = false;
    }
  }

  function onCastState(s: CastState) {
    if (!castCtl) return;
    if (!seeking) currentTime = s.positionSec;
    paused = s.paused || s.ended;
    buffering = s.buffering;
  }

  // The receiver session ended: stop the cast's server session and report
  // where it got to, then leave the local player paused at that point.
  async function onCastEnded() {
    const ctl = castCtl;
    castCtl = null;
    if (!ctl) return;
    const pos = await ctl.end();
    buffering = false;
    paused = true;
    if (!item) return;
    currentTime = pos;
    item.view_offset_ms = Math.round(pos * 1000);
    if (castTookLocalHls) {
      castTookLocalHls = false;
      skipAutoSeek = true;
      await playAtQuality(selectedQuality, Math.round(pos * 1000));
      if (videoEl && !videoEl.paused) videoEl.pause();
    } else if (videoEl && Number.isFinite(videoEl.duration)) {
      videoEl.currentTime = Math.max(0, pos - hlsOffsetSec);
    }
  }

  // castStop ends the active session; onCastEnded (via the session-state
  // listener) stops the server side and leaves local playback paused where
  // the cast was.
  function castStop() {
    try {
      const w = window as any;
      const ctx = w.cast?.framework?.CastContext?.getInstance?.();
      ctx?.endCurrentSession?.(true);
    } catch {
      // No session, no SDK, nothing to do.
    }
  }

  // Online subtitle search modal state. openSubtitleSearch triggers a search
  // using the item title (and S/E for episodes). Users can refine the query,
  // pick a result, and download — the result is appended to external_subtitles
  // on the file and auto-selected.
  let showSubtitleSearch = false;
  let subtitleSearchQuery = '';
  let subtitleSearchLang = 'en';
  let subtitleSearchResults: SubtitleSearchResult[] = [];
  let subtitleSearchLoading = false;
  let subtitleSearchError = '';
  let subtitleDownloadingId: number | null = null;

  // Audio track picker
  let showAudioMenu = false;
  let selectedAudioIndex = -1; // -1 = default (first track)

  // Chapter menu
  let showChapterMenu = false;

  // Text-based subtitle codecs that ffmpeg can convert to WebVTT.
  const textSubCodecs = new Set(['srt', 'subrip', 'ass', 'ssa', 'mov_text', 'webvtt', 'text']);

  // ── JavaScript subtitle renderer ─────────────────────────────────────────
  // Native <track> elements are unreliable with HLS.js/MSE. Instead, we fetch
  // the WebVTT, parse cues, and render them in a <div> overlay synced to
  // currentTime via onTimeUpdate.
  interface SubCue { start: number; end: number; text: string; }
  let activeCues: SubCue[] = [];
  let allCues: SubCue[] = [];
  let subtitleFetchId = 0; // dedup concurrent fetches

  // Load cues when subtitle selection changes.
  $: if (selectedSubtitle) {
    loadSubtitleCues(selectedSubtitle.url);
  } else {
    allCues = [];
    activeCues = [];
  }

  async function loadSubtitleCues(url: string) {
    const fetchId = ++subtitleFetchId;
    try {
      // no-cache: revalidate (a 304 when unchanged) so a server offset an
      // admin just saved is picked up instead of a cached copy.
      const resp = await fetchHere(url, { cache: 'no-cache' });
      if (!resp.ok || fetchId !== subtitleFetchId) return;
      const vtt = await resp.text();
      allCues = parseWebVTT(vtt);
    } catch {
      allCues = [];
    }
  }

  function openSubtitleSearch() {
    if (!item) return;
    subtitleSearchQuery = item.title;
    subtitleSearchResults = [];
    subtitleSearchError = '';
    showSubtitleSearch = true;
    runSubtitleSearch();
  }

  async function runSubtitleSearch() {
    if (!item) return;
    subtitleSearchLoading = true;
    subtitleSearchError = '';
    try {
      const { items } = await subtitleApi.search(item.id, {
        lang: subtitleSearchLang || undefined,
        query: subtitleSearchQuery || undefined,
      });
      subtitleSearchResults = items;
    } catch (e: unknown) {
      const msg = e instanceof Error ? e.message : t('player.searchFailed');
      const notConfigured =
        (e instanceof ApiRequestError && e.code === 'SUBTITLES_NOT_CONFIGURED') ||
        msg.toLowerCase().includes('not configured');
      subtitleSearchError = notConfigured
        ? t('player.subsearch.notConfigured')
        : msg;
    } finally {
      subtitleSearchLoading = false;
    }
  }

  // Per-user star rating. The 5-star UI maps each star to two points (2..10).
  // Clicking the current rating toggles it off. After any change we re-fetch the
  // item so the community average + count stay in sync.
  async function setMyRating(score: number) {
    if (!item) return;
    if (score === item.user_rating) {
      await clearMyRating();
      return;
    }
    const itemId = item.id;
    try {
      await itemApi.setRating(itemId, score);
      const fresh = withPlayingVersion(await itemApi.get(itemId));
      if (item?.id === itemId) item = fresh;
    } catch (e: unknown) {
      console.error('rating update failed', e);
    }
  }

  async function clearMyRating() {
    if (!item) return;
    const itemId = item.id;
    try {
      await itemApi.clearRating(itemId);
      const fresh = withPlayingVersion(await itemApi.get(itemId));
      if (item?.id === itemId) item = fresh;
    } catch (e: unknown) {
      console.error('rating clear failed', e);
    }
  }

  // A refetched item in the order playback had it: the version playing (put
  // first by selectVersion) stays files[0], which the picker, subtitles and
  // every later switch read. The server's order would quietly put another
  // version there.
  function withPlayingVersion(fresh: ItemDetail): ItemDetail {
    const playingId = item?.id === fresh.id ? item.files?.[0]?.id : undefined;
    if (!fresh.files?.length || !playingId) return fresh;
    const files = keepPlayingVersion(fresh.files, playingId);
    return files === fresh.files ? fresh : { ...fresh, files };
  }

  async function downloadSubtitle(res: SubtitleSearchResult) {
    if (!item?.files?.[0]) return;
    const itemId = item.id;
    subtitleDownloadingId = res.provider_file_id;
    try {
      const ext = await subtitleApi.download(itemId, {
        file_id: item.files[0].id,
        provider_file_id: res.provider_file_id,
        language: res.language || subtitleSearchLang,
        title: res.release || res.file_name,
        hearing_impaired: res.hearing_impaired,
        rating: res.rating,
        download_count: res.download_count,
      });
      // Refresh the item so the new external sub appears in the picker.
      const fresh = withPlayingVersion(await itemApi.get(itemId));
      if (item?.id !== itemId) return; // the viewer moved to another title
      item = fresh;
      // Auto-select the newly downloaded subtitle.
      const picked = (fresh.files?.[0]?.external_subtitles ?? [])
        .find(e => e.id === ext.id);
      showSubtitleSearch = false;
      if (picked) void pickSubtitle({ kind: 'text', sub: externalToPicked(picked, uiLocale) });
    } catch (e: unknown) {
      subtitleSearchError = e instanceof Error ? e.message : t('player.subsearch.downloadFailed');
    } finally {
      subtitleDownloadingId = null;
    }
  }

  // escapeCueText lives in subtitle-style.ts (pure module, unit-tested):
  // strips WebVTT markup, escapes the remainder, newlines → <br>.

  function parseWebVTT(vtt: string): SubCue[] {
    const cues: SubCue[] = [];
    const blocks = vtt.split(/\n\n+/);
    for (const block of blocks) {
      const lines = block.trim().split('\n');
      for (let i = 0; i < lines.length; i++) {
        const match = lines[i].match(/^(\d{2}):(\d{2}):(\d{2})\.(\d{3})\s*-->\s*(\d{2}):(\d{2}):(\d{2})\.(\d{3})/);
        if (!match) {
          // Try MM:SS.mmm format (no hours)
          const m2 = lines[i].match(/^(\d{2}):(\d{2})\.(\d{3})\s*-->\s*(\d{2}):(\d{2})\.(\d{3})/);
          if (m2) {
            const start = parseInt(m2[1]) * 60 + parseInt(m2[2]) + parseInt(m2[3]) / 1000;
            const end = parseInt(m2[4]) * 60 + parseInt(m2[5]) + parseInt(m2[6]) / 1000;
            const text = lines.slice(i + 1).join('\n').trim();
            if (text) cues.push({ start, end, text });
          }
          continue;
        }
        const start = parseInt(match[1]) * 3600 + parseInt(match[2]) * 60 + parseInt(match[3]) + parseInt(match[4]) / 1000;
        const end = parseInt(match[5]) * 3600 + parseInt(match[6]) * 60 + parseInt(match[7]) + parseInt(match[8]) / 1000;
        const text = lines.slice(i + 1).join('\n').trim();
        if (text) cues.push({ start, end, text });
      }
    }
    return cues;
  }

  // Disable native text tracks to avoid double rendering.
  $: if (videoEl?.textTracks?.length) {
    for (let i = 0; i < videoEl.textTracks.length; i++) {
      videoEl.textTracks[i].mode = 'hidden';
    }
  }

  // The UI language, re-read when it changes ($i18n), for track names.
  $: uiLocale = localeOf($i18n);
  function localeOf(_store: unknown): string {
    return locale();
  }

  function embeddedToPicked(file: ItemFile, s: SubtitleStream, loc: string): PickedSubtitle {
    return {
      key: `e:${s.index}`,
      label: s.title || languageName(s.language, loc) || t('player.trackN', { n: s.index }),
      language: s.language || '',
      forced: s.forced,
      sdh: s.sdh ?? false,
      default: s.default ?? false,
      url: assetUrl(`/media/subtitles/${file.id}/${s.index}`),
      origin: 'embedded',
      fileId: file.id,
      streamIndex: s.index,
      offsetMs: s.offset_ms ?? 0,
    };
  }
  function externalToPicked(ext: ExternalSubtitle, loc: string): PickedSubtitle {
    return {
      key: `x:${ext.id}`,
      label: ext.title || languageName(ext.language, loc) || 'External',
      language: ext.language || '',
      forced: ext.forced,
      sdh: ext.sdh ?? false,
      // Wrap through assetUrl so the cross-origin native client gets
      // the bearer appended as `?token=` for the <track src=> /
      // bare-fetch loadSubtitleCues path. Same-origin browser builds
      // get the URL back unchanged and rely on the auth cookie.
      url: assetUrl(ext.url),
      origin: 'external',
      fileId: ext.file_id,
      subId: ext.id,
      offsetMs: ext.offset_ms ?? 0,
    };
  }

  $: textSubtitles = (() => {
    const file = item?.files?.[0];
    if (!file) return [] as PickedSubtitle[];
    const loc = uiLocale;
    const streams = (file.subtitle_streams ?? []).filter(s => textSubCodecs.has(s.codec.toLowerCase()));
    const externals = file.external_subtitles ?? [];
    const picked = [
      ...streams.map(s => embeddedToPicked(file, s, loc)),
      ...externals.map(e => externalToPicked(e, loc)),
    ];
    // Tracks that would read the same are told apart (format, then a number).
    const formats = [...streams.map(s => formatName(s.codec)), ...externals.map(() => '')];
    const labels = distinctLabels(picked.map((s, i) => ({
      label: s.label, shown: `${s.forced}|${s.sdh}|${s.origin}`, format: formats[i],
    })));
    return picked.map((s, i) => ({ ...s, label: labels[i] }));
  })();

  // Image-based subtitle tracks (PGS, VOBSUB, DVB) the player can't render.
  // Each is listed in the picker: one with an OCR text version plays that
  // version, one without is burned into a transcode. Their OCR'd external
  // rows are folded into the image row instead of listed twice.
  $: imageSubOptions = imageSubtitleOptions(item?.files?.[0]);
  // The menus list the viewer's subtitle language first and commentary last
  // (file order otherwise); the auto-pick keeps reading textSubtitles in file
  // order.
  $: menuTextSubtitles = (() => {
    const folded = new Set(
      imageSubOptions.flatMap((o) => (o.textVersion ? [`x:${o.textVersion.id}`] : [])),
    );
    return orderTracks(
      textSubtitles.filter((s) => !folded.has(s.key)),
      (s) => s.language, (s) => s.label, subtitlePref?.lang ?? null,
    );
  })();
  $: menuImageSubOptions = (() => {
    const loc = uiLocale;
    const named = imageSubOptions.map((o) => ({
      ...o,
      label: o.stream.title || languageName(o.stream.language, loc) || t('player.trackN', { n: o.stream.index }),
    }));
    const labels = distinctLabels(named.map((o) => ({
      label: o.label, shown: `${o.stream.forced}|${o.textVersion ? 'text' : 'burn'}`, format: formatName(o.stream.codec),
    })));
    return orderTracks(
      named.map((o, i) => ({ ...o, label: labels[i] })),
      (o) => o.stream.language, (o) => o.stream.title, subtitlePref?.lang ?? null,
    );
  })();
  $: audioLabels = distinctLabels(audioStreams.map((s) => ({
    label: s.title || languageName(s.language, uiLocale) || t('player.trackN', { n: s.index }),
    shown: String(s.channels ?? ''), format: formatName(s.codec),
  })));
  // Tracks still without a text version: the "Convert to text (OCR)" action,
  // named and ordered like their rows above, so four Spanish tracks offer
  // "Convert Spanish 2 to text" and on rather than the same line four times.
  $: ocrOptions = menuImageSubOptions.filter((o) => !o.textVersion);
  // A track with only a number reads lowercase mid-sentence ("Convert track 3
  // to text").
  function ocrTrackName(o: ImageSubtitleOption): string {
    return o.stream.title || o.stream.language ? o.label : t('player.subtitles.trackLower', { n: o.stream.index });
  }
  $: burnedOption = burnedStreamIndex === null
    ? undefined
    : imageSubOptions.find((o) => o.stream.index === burnedStreamIndex);
  // The picker button's label: the text subtitle's language, else the burned
  // track's, else Off.
  $: subtitleButtonLabel = selectedSubtitle
    ? (languageName(selectedSubtitle.language, uiLocale) || $i18n('player.subtitles.short'))
    : burnedOption
      ? (languageName(burnedOption.stream.language, uiLocale) || $i18n('player.subtitles.short'))
      : $i18n('player.off');

  function imageOptionActive(o: ImageSubtitleOption, sel: PickedSubtitle | null, burned: number | null): boolean {
    return o.textVersion ? sel?.key === `x:${o.textVersion.id}` : burned === o.stream.index;
  }

  // pickSubtitle is every subtitle choice the viewer (or an OCR / download
  // finishing) makes. A text pick just swaps the cue overlay — unless a track
  // is burned in, in which case playback restarts without the burn through
  // the normal play decision for the current quality and audio track (back
  // to direct play, remux, the optimized version or a plain transcode). An
  // image pick without a text version restarts as a burn-in transcode at the
  // current position, whatever was playing.
  async function pickSubtitle(pick: SubtitlePick<PickedSubtitle>) {
    showSubtitleMenu = false;
    subtitlePickedByViewer = true;
    const plan = planSubtitlePick(pick, burnedStreamIndex);
    if (plan.action === 'none' || !item?.files?.length) return;
    // Both restarts go through switchToTranscode's re-entrancy guard; don't
    // flip the subtitle state for a restart that would be swallowed.
    if ((plan.action === 'burn' || plan.unburn) && switchingTranscode) return;
    const posMs = Math.floor(currentTime * 1000);
    if (plan.action === 'burn') {
      const prevSelected = selectedSubtitle;
      burnedStreamIndex = plan.streamIndex;
      selectedSubtitle = null;
      skipAutoSeek = true;
      await switchToTranscode(selectedQuality.height, posMs, false);
      // A refused burn (400) clears burnedStreamIndex again and leaves the
      // viewer on their stream (see switchToTranscode) — and their subtitle.
      if (burnedStreamIndex === null) selectedSubtitle = prevSelected;
      return;
    }
    const text = plan.text;
    selectedSubtitle = text === null ? null : 'sub' in text ? text.sub : externalToPicked(text.external, uiLocale);
    if (plan.unburn) {
      burnedStreamIndex = null;
      skipAutoSeek = true;
      await playAtQuality(selectedQuality, posMs);
    }
  }

  let ocrInFlight: number | null = null;
  let ocrError = '';

  // OCR is job-queued: POST returns 202 + job_id immediately, then we
  // poll GET .../ocr/{jobId} every 5 s for the terminal state. The
  // synchronous v2.0 path 524'd behind reverse proxies with sub-
  // multi-minute response timeouts (Cloudflare Tunnel free tier =
  // 100 s) for feature-length PGS tracks. 30-minute outer timeout
  // covers feature-length OCR on slower hosts; the user can close
  // the modal and the background job still completes — they'll see
  // the new track on next page load.
  async function ocrSubtitle(streamIndex: number, lang: string) {
    if (!item?.files?.[0]) return;
    // The poll belongs to this title on this page: leaving either ends it
    // (the job itself finishes on the server either way).
    const gen = pageGen;
    const itemId = item.id;
    const gone = () => gen !== pageGen || item?.id !== itemId;
    ocrInFlight = streamIndex;
    ocrError = '';
    try {
      const job = await subtitleApi.ocr(itemId, {
        file_id: item.files[0].id,
        stream_index: streamIndex,
        language: lang || undefined,
      });

      const deadline = Date.now() + 30 * 60 * 1000;
      // eslint-disable-next-line no-constant-condition
      while (true) {
        if (gone()) return;
        if (Date.now() > deadline) {
          throw new Error(t('player.ocr.timedOut'));
        }
        await new Promise((r) => setTimeout(r, 5000));
        if (gone()) return;
        const status = await subtitleApi.ocrStatus(itemId, job.job_id);
        if (gone()) return;
        if (status.status === 'failed') {
          const msg = (status.error || 'OCR failed').toLowerCase();
          throw new Error(
            msg.includes('not configured') || msg.includes('not available')
              ? t('player.ocr.notInstalled')
              : status.error || t('player.ocr.failed'),
          );
        }
        if (status.status === 'completed' && status.subtitle) {
          const fresh = withPlayingVersion(await itemApi.get(itemId));
          if (gone()) return;
          item = fresh;
          const picked = (fresh.files?.[0]?.external_subtitles ?? [])
            .find((e) => e.id === status.subtitle!.id);
          showSubtitleMenu = false;
          // Through pickSubtitle: a burned copy of this track comes off.
          if (picked) void pickSubtitle({ kind: 'text', sub: externalToPicked(picked, uiLocale) });
          break;
        }
        // status === 'running' — keep polling
      }
    } catch (e: unknown) {
      if (gone()) return;
      ocrError = e instanceof Error ? e.message : t('player.ocr.failed');
    } finally {
      // Left: the id-change block already cleared it for the next title.
      if (!gone()) ocrInFlight = null;
    }
  }

  $: audioStreams = item?.files?.[0]?.audio_streams ?? [];

  // Skip the auto-seek in onVideoLoaded during quality switches
  let skipAutoSeek = false;

  // Tracks whether this is the first loadedmetadata for the current
  // session. The codec-escalation check (videoWidth === 0 → switch
  // pipeline) must only fire on the initial decode attempt — after
  // that, hls.js's recoverMediaError() detaches and reattaches
  // MediaSource which fires loadedmetadata again with videoWidth=0
  // *before* any frame decodes, and we'd spuriously escalate to a
  // brand-new transcode session that resets currentTime to 0.
  let codecEscalationArmed = true;
  // Cancels the pending "is a picture coming?" check that onVideoLoaded starts
  // (see picture-check.ts). destroyHls calls it, so a verdict never lands on
  // a pipeline that has since been replaced.
  let stopPictureWatch: () => void = () => {};
  // True while switchToTranscode/switchToDirectPlay is mid-flight
  // (between destroyHls and attachHls/source assignment). loadedmetadata
  // events that fire in this window have stale videoEl state — both
  // hlsActive and videoWidth are zeroed by the destroy step but the
  // *new* attach hasn't run yet, so the codec-escalation heuristic
  // would mistake the gap for a direct-play decode failure and
  // downgrade a forced 4K HEVC transcode to remux mid-switch.
  let switchingTranscode = false;

  // ── Stall watchdog ──────────────────────────────────────────────────────
  // A transcode session can die under a playing stream — most often when the
  // tab is backgrounded during a long pause, which throttles hls.js's playlist
  // polling so the server's 60 s idle-kill reaps ffmpeg. The buffer then drains
  // and the stream stalls silently at the live edge with no HLS error to
  // recover from. This watchdog notices a *playing* HLS-transcode whose
  // currentTime has stopped advancing and restarts the transcode at the current
  // position. It only fires on a real stall (after playback has progressed at
  // least once), so healthy pause/resume and cold-start seg-0 buffering are
  // untouched and a still-alive session is never restarted needlessly.
  let stallWatchdog: ReturnType<typeof setInterval> | null = null;
  let stallLastCt = 0;          // last currentTime seen advancing
  let stallProgressed = false;  // playback advanced at least once this session
  let stallSinceMs = 0;         // wall-clock when progress stopped (0 = progressing)
  let stallLastRestartMs = 0;   // cooldown anchor against restart loops
  // Total stall-triggered restarts for the CURRENT item (reset on item
  // change). One restart fixes the healthy case (idle-reaped session); a
  // stream that keeps stalling is unplayable at the source — e.g. a damaged
  // file no decoder can read — and unbounded restarts churned server
  // sessions forever behind a spinner.
  let stallRestarts = 0;
  const maxStallRestarts = 3;
  const STALL_RESTART_MS = 8000;    // no progress this long while playing → restart
  const STALL_COOLDOWN_MS = 15000;  // min gap between stall-triggered restarts

  // Browser decode capabilities (probed once) + the play-decision helpers,
  // extracted to #lib/playback-decision so they're unit-testable. Thin local
  // wrappers keep every call site (canDirectPlay(file) / canRemuxVideo(file))
  // unchanged. clientSupportsHEVC / clientSupportsAV1 are still reported to the
  // server when starting a transcode (output-codec selection).
  const clientCaps = detectClientCaps();
  // MUTABLE, not const: MediaSource.isTypeSupported is a claim, not a promise.
  // Windows Chrome reports HEVC support from platform decoder enumeration and
  // still fails the actual decode when the Microsoft HEVC Video Extensions
  // aren't installed — the append is rejected outright. When a decode failure
  // proves the claim wrong we demote it for the rest of the page, so the
  // fallback transcode isn't re-encoded to the very codec that just failed
  // (the server picks HEVC output for an HEVC source whenever the client says
  // it can decode it).
  let clientSupportsHEVC = clientCaps.hevc;
  let clientSupportsAV1 = clientCaps.av1;
  const clientSupportsHDR = clientCaps.hdr;

  /** demoteCodecClaim marks a codec undecodable after a real decode failure —
   *  in EVERY place the claim lives, because a partial demotion is no demotion:
   *  - page-local caps + booleans (the local play-decision heuristics and the
   *    supports_hevc/av1 body flags on transcode-start);
   *  - the module-level demotion registry (demoteCodec), which invalidates the
   *    memoized X-Client-Capabilities header — the one the server's preferHEVC
   *    actually trusts. Demoting only page state left that header claiming
   *    h265 on the escalation request itself, so the "fallback" transcode came
   *    back as HEVC again and failed identically;
   *  - the cached server verdict, which was computed from the undemoted claim
   *    (clearing decisionFetchedFor lets the reactive fetch re-run against the
   *    rebuilt header). */
  function demoteCodecClaim(codec: string | undefined) {
    const c = (codec ?? '').toLowerCase();
    if (c === 'hevc' || c === 'h265') {
      clientCaps.hevc = false;
      clientCaps.hevc10bit = false;
      clientSupportsHEVC = false;
      demoteCodec('hevc');
    } else if (c === 'av1') {
      clientCaps.av1 = false;
      clientSupportsAV1 = false;
      demoteCodec('av1');
    } else {
      return; // not a demotable claim — keep the cached verdict
    }
    serverDecision = null;
    decisionSettledFor = null;
    decisionFetchedFor = ''; // re-fetch the verdict with the demoted header
  }
  // Play-decision wrappers. The server's capability-profile decision
  // (POST /items/{id}/playback-decision, from the X-Client-Capabilities header)
  // is authoritative for codec / container / audio / HDR / bit-depth, and the
  // page follows it as is: an MP4/MOV whose index (moov) sits at the end plays
  // directly too — the browser reads the index with one range request to the
  // file's tail before it starts. Falls back to the local heuristic when
  // the server verdict isn't available (fetch failed, slower than
  // VERDICT_WAIT_MS, or a non-source file) — the initial start waits for it
  // (awaitServerVerdict), so the heuristic is a fallback, not a head start.
  // See docs/capability-profiles.md.
  // decision is the verdict for the SOURCE file (source_decision when the
  // server offered an optimized version instead), so every helper below keeps
  // judging the source; optimized is the pre-made version to play in place
  // of a transcode, when the server chose one (reason optimized_version).
  let serverDecision: { fileId: string; decision: string; optimized?: OptimizedVersion; nightMode?: boolean } | null = null;
  let decisionFetchedFor = '';
  // The verdict fetch currently on the wire, so the playback start waits on
  // the reactive fetch instead of issuing a second one.
  let decisionInFlight: { fileId: string; night: boolean; done: Promise<void> } | null = null;

  function serverDecisionFor(file: ItemFile | undefined): string | null {
    // A verdict for a file whose codec has since been runtime-demoted is
    // stale by construction — it was computed from the capability claim the
    // decode failure just disproved. Ignoring it (rather than trusting a
    // fetch that resolved after the demotion) drops us to the local
    // heuristics, which are demotion-aware.
    if (file && isCodecDemoted(file.video_codec)) return null;
    return file && serverDecision && serverDecision.fileId === file.id ? serverDecision.decision : null;
  }
  function canDirectPlay(file: ItemFile | undefined): boolean {
    const d = serverDecisionFor(file);
    if (d !== null) return d === 'directPlay';
    // Fallback: no server verdict. Night mode's sound only exists in a session.
    return !nightModeWanted() && canDirectPlayDecision(file, clientCaps);
  }
  /** The optimized version the server chose for this file in place of a
   *  transcode, if any. It carries only the default audio track. */
  function optimizedFor(file: ItemFile | undefined): OptimizedVersion | null {
    if (!file || !serverDecision || serverDecision.fileId !== file.id) return null;
    return serverDecision.optimized ?? null;
  }
  /** The server answered for this file and night mode isn't part of it. */
  function verdictWithoutNightMode(file: ItemFile): boolean {
    return serverDecision?.fileId === file.id && !serverDecision.nightMode;
  }
  // The optimized version currently on screen (direct play of its MP4).
  let playingOptimized: OptimizedVersion | null = null;
  function playOptimized(v: OptimizedVersion) {
    playingOptimized = v;
    nightModeActive = false;
    videoEl.src = assetUrl(v.stream_url);
    videoEl.load();
  }
  function canRemuxVideo(file: ItemFile | undefined): boolean {
    const d = serverDecisionFor(file);
    if (d !== null) {
      return d === 'directStream';
    }
    return canRemuxVideoDecision(file, clientCaps) // fallback
      || (nightModeWanted() && canDirectPlayDecision(file, clientCaps));
  }
  /** Night mode is on in this browser and this title has sound to filter. */
  function nightModeWanted(): boolean {
    return nightMode && nightModeOffered(item);
  }
  // _verdict is the serverDecision dependency (read inside the wrappers); it's
  // passed only so Svelte tracks it for canAuto's reactivity.
  function autoPlayable(file: ItemFile | undefined, _verdict: unknown): boolean {
    return canDirectPlay(file) || canRemuxVideo(file);
  }
  // Dolby Vision profile 5 (hdr_type 'dolby_vision'): the server tone-maps it
  // to SDR where a worker can (docs/dolby-vision.md) and otherwise answers
  // 'unsupported', which shows a message instead of a broken transcode. Its
  // verdict decides — read raw, not through serverDecisionFor, because a codec
  // demotion doesn't change whether the server can tone-map. Only once the
  // decision call has finished without a verdict (settled) does the file's
  // hdr_type stand in, so a playable profile 5 file never flashes the message
  // while the verdict is on its way.
  let decisionSettledFor: string | null = null;
  function isUnsupported(file: ItemFile | undefined, settled = decisionSettledFor === file?.id): boolean {
    if (!file) return false;
    const verdict = serverDecision && serverDecision.fileId === file.id ? serverDecision.decision : null;
    if (verdict !== null) return verdict === 'unsupported';
    return settled && (file.hdr_type ?? '').toLowerCase() === 'dolby_vision';
  }
  // _verdict and _settled are the reactivity dependencies (serverDecision and
  // decisionSettledFor, read inside isUnsupported).
  function unsupportedReactive(file: ItemFile | undefined, _verdict: unknown, _settled: unknown): boolean {
    return isUnsupported(file);
  }
  // Damaged file: the scan-time integrity probe found the bitstream
  // undecodable mid-stream (fake/broken release). No playback path exists —
  // direct play stalls, remux feeds MSE garbage, transcode green-frames —
  // so show a clear message instead of letting the user retry. The server
  // returns decision 'damaged'; the file row's integrity_status covers the
  // window before that verdict resolves (and decision-fetch failures).
  // Set when transcode-start rejects with FILE_DAMAGED — the authoritative
  // server gate. Kept separate from serverDecision so the panel still shows
  // if the decision fetch failed or the verdict is ignored (codec demotion).
  let serverSaidDamaged = false;
  function isDamaged(file: ItemFile | undefined): boolean {
    if (!file) return false;
    if (serverSaidDamaged) return true;
    if (serverDecisionFor(file) === 'damaged') return true;
    return file.integrity_status === 'damaged';
  }
  // _verdict is the serverDecision reactivity dependency (read inside isDamaged);
  // _flag is serverSaidDamaged, likewise only read indirectly.
  function damagedReactive(file: ItemFile | undefined, _verdict: unknown, _flag: unknown): boolean {
    return isDamaged(file);
  }

  async function fetchServerDecision(file: ItemFile) {
    if (!item) return;
    const night = nightModeWanted();
    try {
      const srv = await transcodeApi.decide(item.id, file.id, night);
      if (night !== nightModeWanted()) return; // switched meanwhile: another verdict is on its way
      serverDecision = {
        fileId: srv.file_id || file.id,
        decision: srv.source_decision ?? srv.decision,
        optimized: srv.reason === 'optimized_version' ? srv.optimized_version : undefined,
        nightMode: srv.night_mode === true,
      };
      const local = canDirectPlayDecision(file, clientCaps)
        ? 'directPlay'
        : canRemuxVideoDecision(file, clientCaps)
          ? 'directStream'
          : 'transcode';
      if (srv.decision !== local) {
        console.info(`[capability] ${file.video_codec}/${file.audio_codec}: server=${srv.decision} local=${local} faststart=${file.faststart}`);
      }
    } catch (e) {
      if (night !== nightModeWanted()) return;
      serverDecision = null; // fall back to the local heuristic
      if (e instanceof ApiRequestError && e.code === 'TOO_MANY_SESSIONS') {
        handleStreamLimit(e.message);
        return;
      }
      // The decision runs transcode Start's own gates: a parental watch
      // limit or an admin stop refuses here exactly as Start would. Say so
      // now. Falling back to the local guess only reached the same refusal
      // one call later — or, for a direct play (audio-only files always),
      // a bare media error with no reason at all.
      if (isParentalLimitError(e)) {
        handleParentalBlock(e.message);
        return;
      }
      if (e instanceof ApiRequestError && e.code === PLAYBACK_STOPPED_CODE) {
        handleAdminStop(e.message);
        return;
      }
      console.warn('[capability] decision fetch failed, using local: ' + String(e));
    } finally {
      if (night === nightModeWanted()) decisionSettledFor = file.id;
    }
  }

  /** requestServerDecision starts the verdict fetch for the current item's
   *  source file and records it as in flight. The one entry point for the
   *  fetch — the reactive per-item trigger and awaitServerVerdict both go
   *  through it — so a verdict is never requested twice for one file. */
  function requestServerDecision(file: ItemFile): Promise<void> {
    if (!item) return Promise.resolve();
    decisionFetchedFor = item.id;
    const done = fetchServerDecision(file); // never rejects
    decisionInFlight = { fileId: file.id, night: nightModeWanted(), done };
    void done.then(() => {
      if (decisionInFlight?.done === done) decisionInFlight = null;
    });
    return done;
  }

  /** awaitServerVerdict holds a playback start until the server's verdict for
   *  `file` is in, so the start follows the server rather than racing it with
   *  the local heuristic. Bounded by VERDICT_WAIT_MS; past that (or when the
   *  fetch already failed for this item) the caller proceeds on the local
   *  fallback, as it always has. A late verdict still lands in serverDecision
   *  for later quality / version switches. */
  async function awaitServerVerdict(file: ItemFile): Promise<void> {
    if (!item || serverDecisionFor(file) !== null) return;
    // A runtime-demoted codec's verdict is ignored anyway (serverDecisionFor).
    if (isCodecDemoted(file.video_codec)) return;
    let pending: Promise<void>;
    if (decisionInFlight?.fileId === file.id && decisionInFlight.night === nightModeWanted()) {
      pending = decisionInFlight.done; // the reactive fetch — don't double up
    } else if (decisionFetchedFor !== item.id) {
      pending = requestServerDecision(file); // nothing asked for this file yet
    } else {
      return; // fetched for this item and failed — local fallback
    }
    if (!(await settleWithin(pending, VERDICT_WAIT_MS))) {
      console.warn(`[capability] no decision after ${VERDICT_WAIT_MS} ms, using local`);
    }
  }

  // HLS transcode state
  let hlsInstance: Hls | null = null;
  let transcodeSessionId: string | null = null;
  let transcodeToken: string | null = null;
  // Offset (seconds) of where the current HLS stream starts within the content.
  // videoEl.currentTime + hlsOffsetSec = real content position.
  let hlsOffsetSec = 0;
  // True while an HLS session is active. Needed to distinguish HLS-at-offset-0
  // from direct play (both have hlsOffsetSec === 0).
  let hlsActive = false;
  // PTS offset: some source files shift MPEG-TS timestamps (edit lists, chapter
  // tracks). videoEl.currentTime includes this offset, but subtitle timestamps
  // from the source file don't. Captured on first play to correct subtitle sync.
  let hlsPtsOffset = 0;
  // Armed by attachHls, consumed by the FIRST `playing` event. The capture
  // used to re-fire on every resume/rebuffer while hlsPtsOffset was still 0:
  // pause at 40:00 and press play, and 40:00 became the "PTS offset" —
  // permanently desyncing every subtitle by the pause position.
  let hlsPtsCapturePending = false;
  // Fatal MEDIA_ERROR recovery budget per attach.
  let mediaErrorRecoveries = 0;
  const maxMediaErrorRecoveries = 2;
  // When the last fatal media error happened. The budget is refilled only
  // after a QUIET stretch of real playback — see onPlaying. Refilling on any
  // `playing` made the bound useless: hls.js's recoverMediaError flushes and
  // re-appends, which decodes just enough to fire `playing` before failing
  // again, so an undecodable stream reset the counter every cycle and looped
  // "recovery (1/2)" forever — the exact unbounded churn the budget exists to
  // stop, with the escalation never reached.
  let lastMediaErrorAt = 0;
  const mediaErrorQuietMs = 30_000;
  // One codec escalation per item. Survives the re-attach that escalation
  // itself performs (unlike codecEscalationArmed, which re-arms per attach),
  // so a codec the browser truly cannot decode can't loop us through session
  // after session. Reset when the watched item changes.
  let mediaErrorEscalated = false;

  /** canEscalateAfterMediaError reports whether a full re-encode is still an
   *  option: we haven't already escalated for this item, and the current
   *  stream isn't already a plain H.264 transcode (which would mean the
   *  failure is something a re-encode can't fix). */
  function canEscalateAfterMediaError(): boolean {
    // A pipeline switch is mid-flight: this fatal came from the dying
    // instance. Don't burn the once-per-item escalation on it — the call
    // would no-op against switchToTranscode's re-entrancy guard, latching
    // mediaErrorEscalated without any escalation actually happening, and the
    // NEW pipeline (which gets its own decode attempt) would then be denied
    // its one legitimate escalation.
    if (switchingTranscode) return false;
    if (mediaErrorEscalated) return false;
    const file = item?.files?.[0];
    if (!file) return false;
    // A remux hands the browser the SOURCE codec — always worth re-encoding.
    if (hlsIsRemux) return true;
    // Otherwise only if the source codec is one the server might have
    // preserved on the way out (HEVC/AV1 source + a client claiming support).
    const c = (file.video_codec ?? '').toLowerCase();
    return c === 'hevc' || c === 'h265' || c === 'av1';
  }
  // True when the current HLS session is a remux (video copy). Used to detect
  // when the browser can't decode the remuxed video and escalate to full transcode.
  let hlsIsRemux = false;

  // Reactive: available quality options filtered to source resolution.
  // Use width for filtering — it's a stable indicator of quality tier regardless
  // of aspect ratio (a 1920x800 scope movie is still "1080p" quality).
  // Allow 5% tolerance so files like 1918x796 still qualify as "1080p tier".
  // Hide "Auto (Direct Play)" when the file requires transcoding.
  $: sourceWidth = item?.files?.[0]?.resolution_w ?? 0;
  $: sourceFile = item?.files?.[0];
  // Pass serverDecision so Svelte re-evaluates canAuto when the verdict resolves
  // (the wrappers read it internally, which Svelte can't see through the call).
  $: dvUnsupported = unsupportedReactive(sourceFile, serverDecision, decisionSettledFor);
  $: fileDamaged = damagedReactive(sourceFile, serverDecision, serverSaidDamaged);
  $: canAuto = !dvUnsupported && !fileDamaged && autoPlayable(sourceFile, serverDecision);
  // Fetch the server play decision once per item (sourceFile is item.files[0]).
  // startPlayback waits on this same fetch (awaitServerVerdict).
  $: if (sourceFile && item && decisionFetchedFor !== item.id) {
    decisionFetchedFor = item.id;
    serverDecision = null; // reset until the new item's verdict resolves
    decisionSettledFor = null;
    serverSaidDamaged = false; // per-file gate result; new item starts clean
    void requestServerDecision(sourceFile);
  }
  $: availableQualities = qualityOptions.filter(
    q => {
      if (q.height === 0) return canAuto;
      return sourceWidth === 0 || q.width <= sourceWidth * 1.05;
    }
  );

  // The episode after this one: after a multi-episode file (E01–E02) it's
  // the one numbered after its last episode (E03).
  $: nextEpisode = (() => {
    if (!item || item.type !== 'episode' || item.index == null) return null;
    return nextEpisodeAfter(siblings, item);
  })();

  // Previous episode lookup — same shape as nextEpisode but stepping
  // back (to the file covering the episode before, E01–E02 for E03).
  // Surfaced as an explicit "Previous" button on the player so users can
  // navigate without bouncing back to the season list, matching the
  // next-episode affordance.
  $: prevEpisode = (() => {
    if (!item || item.type !== 'episode' || item.index == null || item.index <= 1) return null;
    return previousEpisodeBefore(siblings, item);
  })();

  // Chapters from the source file (already parsed by ffprobe at scan time).
  $: chapters = item?.files?.[0]?.chapters ?? [];
  // Chapter thumbnails (generated with the seek-bar sprites) — when any
  // chapter has one, the chapter menu and the detail strip show pictures.
  $: chapterThumbs = chapters.some((c) => !!c.thumb_url);
  // Versions for the picker: a multi-part movie's parts are one version.
  $: fileVersions = groupVersions(item?.files ?? []);
  // The playing version's edition (and part count) on the movie's tags,
  // when its name gives one or it has parts; plain files show nothing.
  $: primaryVersionTag = (() => {
    const v = fileVersions[0];
    if (!v || item?.type !== 'movie' || (!v.primary.edition && v.files.length < 2)) return '';
    return versionLabel(v, fileLabel);
  })();
  // currentTime already includes hlsOffsetSec (set in onTimeUpdate +
  // line 1518 "currentTime is content-relative"). Don't add the offset
  // again — that double-counted in HLS-with-offset sessions and
  // pushed intro/credits markers out of sync the moment a mid-stream
  // transcode session re-segmented from a non-zero start.
  $: contentTimeSec = currentTime;
  $: currentChapter = (() => {
    if (chapters.length === 0) return null;
    const tMs = contentTimeSec * 1000;
    return chapters.find(c => tMs >= c.start_ms && tMs < c.end_ms) ?? null;
  })();

  // Admin gate for the manual marker editor. Non-admin users see only the
  // Skip Intro/Skip Credits buttons; the editor panel is hidden entirely.
  let isAdmin = false;
  // What a linked server shares is looked after there: none of its details,
  // artwork or files can be changed here.
  $: canEdit = isAdmin && !item?.linked_from;
  onMount(() => {
    try {
      const raw = typeof localStorage !== 'undefined' ? localStorage.getItem('onscreen_user') : null;
      if (raw) isAdmin = !!JSON.parse(raw)?.is_admin;
    } catch {}
  });

  // Intro/credits markers — episodes only; movies omit this field.
  $: markers = item?.markers ?? [];
  // The marker we're currently inside, if any. Intro wins over credits when
  // they overlap (shouldn't happen, but be deterministic).
  $: currentMarker = (() => {
    if (markers.length === 0) return null;
    const tMs = contentTimeSec * 1000;
    return (
      markers.find(m => m.kind === 'intro' && tMs >= m.start_ms && tMs < m.end_ms) ??
      markers.find(m => m.kind === 'credits' && tMs >= m.start_ms && tMs < m.end_ms) ??
      null
    );
  })();
  function skipMarker() {
    if (!currentMarker) return;
    seekToContentTime(currentMarker.end_ms / 1000);
  }

  // Per-user "always skip intros" preference. Persisted in localStorage
  // — server-side preference would be cleaner but this keeps the change
  // self-contained and matches how subtitle styling already works.
  // Toggle lives next to the visible Skip button so users discover it
  // when they first see the prompt.
  let autoSkipIntros = false;
  if (typeof window !== 'undefined') {
    autoSkipIntros = window.localStorage.getItem('onscreen_auto_skip_intros') === '1';
  }
  function toggleAutoSkipIntros() {
    autoSkipIntros = !autoSkipIntros;
    if (typeof window !== 'undefined') {
      window.localStorage.setItem('onscreen_auto_skip_intros', autoSkipIntros ? '1' : '0');
    }
  }

  // When auto-skip is on AND we just entered an intro region, seek
  // past it. Credits skip stays manual — auto-skipping credits would
  // jump out of the episode entirely and feels surprising; the Skip
  // Credits button + auto-next-episode handle that path together.
  // Track the last marker we auto-skipped so a user-driven seek back
  // into the same intro doesn't trigger an immediate re-skip loop.
  // Not before there is something to seek in, the loaded video or the TV's:
  // an intro that starts at 0:00 counts as entered from the first moment.
  let lastAutoSkippedIntroId = '';
  $: {
    if (autoSkipIntros && currentMarker?.kind === 'intro' && (castCtl ? !castSessionLoading : videoEl?.readyState > 0)) {
      const id = `${currentMarker.start_ms}-${currentMarker.end_ms}`;
      if (id !== lastAutoSkippedIntroId) {
        lastAutoSkippedIntroId = id;
        skipMarker();
      }
    }
  }

  // DVR ad breaks (files[].commercials, from commercial detection) for the
  // playing file. "Skip Ad" works like Skip Intro; intro/credits win when
  // they overlap. Auto-skip is its own per-browser preference, off by
  // default, next to the button like the intro one.
  $: commercials = fileCommercials(item?.files);
  $: currentCommercial = commercials.length === 0 ? null : commercialAt(commercials, contentTimeSec * 1000);
  function skipCommercial() {
    if (!currentCommercial) return;
    seekToContentTime(currentCommercial.end_ms / 1000);
  }
  let autoSkipAds = false;
  if (typeof window !== 'undefined') {
    try { autoSkipAds = window.localStorage.getItem(AUTO_SKIP_ADS_KEY) === '1'; } catch {}
  }
  function toggleAutoSkipAds() {
    autoSkipAds = !autoSkipAds;
    try { window.localStorage.setItem(AUTO_SKIP_ADS_KEY, autoSkipAds ? '1' : '0'); } catch {}
  }
  // Skip each break once: a seek back into one the player already skipped
  // plays it.
  let lastAutoSkippedAdId = '';
  $: {
    if (autoSkipAds && currentCommercial && !currentMarker && (castCtl ? !castSessionLoading : videoEl?.readyState > 0)) {
      const id = commercialId(currentCommercial);
      if (id !== lastAutoSkippedAdId) {
        lastAutoSkippedAdId = id;
        skipCommercial();
      }
    }
  }

  // ── Admin manual marker editor ─────────────────────────────────────────────
  // Popover UI that lets an admin set/clear intro and credits markers on the
  // current episode. Partial edits (start set, end not yet set) are kept in
  // local state and only PUT to the API once both ends are valid.
  let showMarkerEditor = false;
  let markerError = '';
  let markerBusy = false;
  // Pending edits keyed by kind, keeping start and end in ms. Both must be set
  // (and end > start) before we hit the server.
  type PendingMarker = { startMs?: number; endMs?: number };
  let pending: { intro: PendingMarker; credits: PendingMarker } = { intro: {}, credits: {} };

  function findMarker(kind: 'intro' | 'credits') {
    return markers.find(m => m.kind === kind) ?? null;
  }

  function fmtMs(ms?: number): string {
    if (ms == null || !isFinite(ms)) return '—';
    const s = Math.max(0, Math.round(ms / 1000));
    const m = Math.floor(s / 60);
    return `${m.toString().padStart(2, '0')}:${(s % 60).toString().padStart(2, '0')}`;
  }

  function captureNow(kind: 'intro' | 'credits', edge: 'start' | 'end') {
    const ms = Math.max(0, Math.round(contentTimeSec * 1000));
    pending = {
      ...pending,
      [kind]: { ...pending[kind], [edge === 'start' ? 'startMs' : 'endMs']: ms },
    };
  }

  function currentStart(kind: 'intro' | 'credits'): number | undefined {
    return pending[kind].startMs ?? findMarker(kind)?.start_ms;
  }
  function currentEnd(kind: 'intro' | 'credits'): number | undefined {
    return pending[kind].endMs ?? findMarker(kind)?.end_ms;
  }

  async function saveMarker(kind: 'intro' | 'credits') {
    if (!item) return;
    const start = currentStart(kind);
    const end = currentEnd(kind);
    markerError = '';
    if (start == null || end == null) {
      markerError = t('player.markers.needBoth');
      return;
    }
    if (end <= start) {
      markerError = t('player.markers.endAfterStart');
      return;
    }
    markerBusy = true;
    try {
      const saved = await itemApi.upsertMarker(item.id, kind, start, end);
      const rest = (item.markers ?? []).filter(m => m.kind !== kind);
      item = { ...item, markers: [...rest, saved].sort((a, b) => a.start_ms - b.start_ms) };
      pending = { ...pending, [kind]: {} };
    } catch (e: unknown) {
      markerError = e instanceof Error ? e.message : t('player.saveFailed');
    } finally {
      markerBusy = false;
    }
  }

  async function clearMarker(kind: 'intro' | 'credits') {
    if (!item) return;
    markerError = '';
    markerBusy = true;
    try {
      await itemApi.deleteMarker(item.id, kind);
      item = { ...item, markers: (item.markers ?? []).filter(m => m.kind !== kind) };
      pending = { ...pending, [kind]: {} };
    } catch (e: unknown) {
      markerError = e instanceof Error ? e.message : t('player.deleteFailed');
    } finally {
      markerBusy = false;
    }
  }

  // Favorites: optimistically toggle, server is source of truth on next load.
  let favoriteBusy = false;
  async function toggleFavorite() {
    if (!item || favoriteBusy) return;
    favoriteBusy = true;
    const wasFavorite = item.is_favorite;
    item = { ...item, is_favorite: !wasFavorite };
    try {
      if (wasFavorite) await itemApi.removeFavorite(item.id);
      else await itemApi.addFavorite(item.id);
    } catch {
      if (item) item = { ...item, is_favorite: wasFavorite };
    } finally {
      favoriteBusy = false;
    }
  }

  function jumpToChapter(startMs: number) {
    seekToContentTime(startMs / 1000);
  }

  // Next-episode autoplay countdown.
  let autoplayCountdown = 0;
  let autoplayTimer: ReturnType<typeof setInterval> | null = null;
  let autoplayCancelled = false;
  // pageEnteredAt is the timestamp the current item began loading.
  // Used to gate the autoplay countdown so navigating BACK to an
  // already-watched episode (whose view_offset_ms sits near the end)
  // doesn't immediately trigger the next-episode countdown and
  // bounce the user right back to the episode they came from.
  let pageEnteredAt = 0;

  function cancelAutoplay(permanent = false) {
    if (permanent) autoplayCancelled = true;
    if (autoplayTimer) { clearInterval(autoplayTimer); autoplayTimer = null; }
    autoplayCountdown = 0;
  }

  function startAutoplayCountdown() {
    if (autoplayTimer || autoplayCancelled || !nextEpisode) return;
    // Sleep-timer "end of episode" mode short-circuits auto-advance —
    // the user explicitly asked us to stop after this one. Surface a
    // toast so they know the timer is what stopped the chain rather
    // than a bug.
    if ($sleepTimer.mode === 'episode') {
      cancelSleepTimer();
      toast.success(t('player.sleep.endedEpisode'));
      return;
    }
    // Suppress autoplay when the user has just landed on this page —
    // an already-watched episode loads with view_offset_ms near
    // duration, which would fire showNextEpisodePrompt immediately
    // and yank the user forward before they could even react.
    // 10 s is the same window as the visible countdown itself, so
    // no UX is hidden behind this guard.
    if (pageEnteredAt > 0 && Date.now() - pageEnteredAt < 10_000) return;
    autoplayCountdown = 10;
    autoplayTimer = setInterval(() => {
      autoplayCountdown -= 1;
      if (autoplayCountdown <= 0) {
        if (autoplayTimer) { clearInterval(autoplayTimer); autoplayTimer = null; }
        if (nextEpisode && !autoplayCancelled) goto(`/watch/${nextEpisode.id}`);
      }
    }, 1000);
  }

  onMount(async () => {
    if (!localStorage.getItem('onscreen_user')) { goto('/login'); return; }
    // Safari uses the prefixed event name for fullscreen changes.
    document.addEventListener('webkitfullscreenchange', onFullscreenChange);
    prevId = id;
    pageEnteredAt = Date.now();
    playbackSpeed = takeCarriedSpeed(id);
    // Cast SDK loads asynchronously and only flips castAvailable
    // when a receiver is reachable. Safe on every browser (Safari,
    // Firefox just ignore — no error surface).
    initCast();
    // Before the first load, not after it: a move to another title while it
    // is still loading (or starting its stream) goes through the id-change
    // block like any other, instead of waiting for the first title to play.
    mounted = true;
    await load();
  });

  // Cross-device resume sync. When another of the user's devices
  // posts new progress for this item, we want to update the resume
  // position offer (and seek the paused-but-loaded video element)
  // so the user picks up where they left off cross-device. Skipped
  // during local active playback — the user driving this device has
  // authoritative position.
  const unsubProgress = progressUpdates.subscribe((evt) => {
    if (!evt || !item || evt.itemId !== item.id) return;
    // Self-loop guard: every saveProgress on this device round-trips
    // back as a sync event we'd otherwise re-apply. ±2 s tolerance
    // covers a server round-trip + clock skew.
    const now = Date.now();
    if (selfReports.some((r) => now - r.at < SELF_ECHO_WINDOW_MS && Math.abs(evt.positionMs - r.positionMs) < 2000)) return;
    // Don't fight the local user mid-playback. If they're actively
    // watching, their position wins; cross-device sync only matters
    // when this device is idle/paused.
    if (videoEl && !videoEl.paused) return;
    item.view_offset_ms = evt.positionMs;
    item = item; // trigger Svelte reactivity for the Resume button
    if (videoEl && Number.isFinite(videoEl.duration)) {
      // positionMs is ABSOLUTE content time; the media element's timeline is
      // STREAM time. On an offset HLS session (mid-stream remux) the two
      // differ by hlsOffsetSec — writing the absolute value seeked the paused
      // player to (position + offset), a point past where the other device
      // was, doubled up on short streams and clamped to the end on long ones.
      videoEl.currentTime = Math.max(0, evt.positionMs / 1000 - hlsOffsetSec);
    }
  });

  // Admin stop. The store replays its last value on subscribe; skip that so a
  // stop from an earlier visit to this title can't end a fresh playback.
  let playbackStopsPrimed = false;
  const unsubPlaybackStop = playbackStops.subscribe((evt) => {
    if (!playbackStopsPrimed || !evt || adminStopMessage) return;
    if (!isStopForPlayer(evt, { itemId: item?.id ?? null, sessionId: transcodeSessionId, clientName: getClientName() })) return;
    handleAdminStop(adminStopText(evt.message));
  });
  playbackStopsPrimed = true;

  $: if (mounted && id && id !== prevId) {
    prevId = id;
    // Whatever is still in flight for the previous title is stale now.
    pageGen++;
    switchingTranscode = false;
    restartHoldSec = null;
    ocrInFlight = null;
    ocrError = '';
    musicScanning = false;
    // A new title while casting (next episode, a pick from the page): the
    // old cast's server side stops here, and startPlayback casts the new
    // one to the still-connected device instead of playing it locally.
    if (castCtl) {
      void castCtl.end();
      castCtl = null;
      castTookLocalHls = false;
      castFollowNext = true;
    }
    clearTimers();
    if (videoEl && !videoEl.paused) saveProgress('stopped');
    stopTranscodeSession();
    destroyHls();
    item = null;
    siblings = [];
    musicChildren = [];
    hlsOffsetSec = 0;
    hlsActive = false;
    selectedQuality = qualityOptions[0];
    skipAutoSeek = false;
    ended = false;
    error = '';
    blocked = false;
    blockedMessage = '';
    adminStopMessage = '';
    streamLimitMessage = '';
    handedOffTo = '';
    loading = true;
    transcodeSessionId = null;
    transcodeToken = null;
    autoplayCancelled = false;
    nightModeActive = false;
    nightLeftOptimized = false;
    sessionRate = 1;
    keepPaused = false;
    lastAutoSkippedIntroId = '';
    lastAutoSkippedAdId = '';
    if (!leadsOnFromPlaying(id)) playbackSpeed = 1;
    // New item — a codec that failed on the last one says nothing about this
    // one, so the single-shot escalation is re-armed. Same for the stall-
    // restart budget: one damaged title must not exhaust it for the next.
    mediaErrorEscalated = false;
    directPlayRetried = false;
    stallRestarts = 0;
    // A burned-in track belongs to the previous item's file, and so do the
    // picked subtitle and audio track: this title picks its own from the
    // preferences (load), which a kept pick would skip.
    burnedStreamIndex = null;
    selectedSubtitle = null;
    selectedAudioIndex = -1;
    subtitlePref = null;
    subtitlePickedByViewer = false;
    pageEnteredAt = Date.now();
    cancelAutoplay();
    load();
  }

  /** The title just opened is the episode after the one that was playing: the
   *  speed carries on. (A function, so the reset block above doesn't depend on
   *  nextEpisode, which depends on what it resets.) */
  function leadsOnFromPlaying(newId: string): boolean {
    return newId === nextEpisode?.id;
  }

  onDestroy(() => {
    pageGen++;
    clearTimers();
    // A next-episode countdown left running would goto() from whatever page
    // the viewer went to (browser Back).
    cancelAutoplay(true);
    cancelSleepTimer();
    unsubProgress();
    unsubPlaybackStop();
    // Leaving the page doesn't stop the TV: the receiver keeps playing (its
    // segment fetches keep the session alive); this page just stops
    // reporting for it.
    if (castCtl) {
      castCtl.detach();
      castCtl = null;
    }
    // The Cast SDK outlives the page: a listener left on its CastContext
    // would keep this instance alive and keep reacting to sessions.
    if (castSessionListener) {
      try {
        const w = window as any;
        w.cast.framework.CastContext.getInstance().removeEventListener(
          w.cast.framework.CastContextEventType.SESSION_STATE_CHANGED,
          castSessionListener,
        );
      } catch { /* the framework never came up */ }
      castSessionListener = null;
    }
    document.removeEventListener('webkitfullscreenchange', onFullscreenChange);
    window.removeEventListener('mousemove', onSeekMouseMove);
    window.removeEventListener('mouseup', onSeekMouseUp);
    reportStoppedOnLeave();
    stopTranscodeSession();
    destroyHls();
  });

  // The final 'stopped' report when the viewer leaves mid-playback. A
  // keepalive request (apiBeacon) survives the unmount and the tab closing,
  // and routes through the same auth path as regular calls (cookie for
  // browser, Authorization for Tauri).
  function reportStoppedOnLeave() {
    if (videoEl && !videoEl.paused && item) {
      apiBeacon('PUT', `/items/${item.id}/progress`, {
        view_offset_ms: Math.round((videoEl.currentTime + hlsOffsetSec) * 1000),
        duration_ms: item.duration_ms ?? 0,
        state: 'stopped',
        decision: transcodeSessionId ? (hlsIsRemux ? 'remux' : 'transcode') : 'directPlay',
      });
    }
  }

  // Closing or reloading the tab runs no onDestroy. Without this the server
  // session kept its stream slot until the idle reaper (60 s) and the resume
  // point was up to a heartbeat (5 s) old. Both requests are keepalive, so
  // they outlive the page. A page put in the back/forward cache (persisted)
  // can come back and play on, so it keeps its session.
  function onPageHide(e: PageTransitionEvent) {
    if (e.persisted) return;
    reportStoppedOnLeave();
    if (transcodeSessionId && transcodeToken) {
      apiBeacon('DELETE', `/transcode/sessions/${transcodeSessionId}?token=${encodeURIComponent(transcodeToken)}`);
      transcodeSessionId = null;
      transcodeToken = null;
    }
  }

  // ── Detail view state (shows / seasons) ──────────────────────────────────
  let seasons: ChildItem[] = [];
  let seasonEpisodes: Map<string, ChildItem[]> = new Map();
  let selectedSeasonId: string | null = null;
  $: isDetailView = item != null && (item.type === 'show' || item.type === 'season' || item.type === 'artist' || item.type === 'album' || (item.type === 'movie' && !playRequested));

  // Music detail state
  let musicChildren: ChildItem[] = []; // albums (for artist) or tracks (for album)
  let musicScanning = false;

  async function scanMusicLibrary() {
    if (!item || musicScanning) return;
    // Polls for this title only: a move to another title or off the page
    // ends it (and the id-change block clears musicScanning).
    const gen = pageGen;
    musicScanning = true;
    try {
      await libraryApi.scan(item.library_id);
      // Poll for updated children a few times.
      for (let i = 0; i < 10; i++) {
        await new Promise(r => setTimeout(r, 3000));
        if (gen !== pageGen) return;
        await loadMusicDetail();
        if (musicChildren.length > 0) break;
      }
    } catch { /* ignore */ } finally {
      if (gen === pageGen) musicScanning = false;
    }
  }
  $: isPhoto = item != null && item.type === 'photo';

  // Photo viewer state
  let photoSiblings: MediaItem[] = [];
  $: photoIndex = photoSiblings.findIndex(p => p.id === id);
  $: prevPhoto = photoIndex > 0 ? photoSiblings[photoIndex - 1] : null;
  $: nextPhoto = photoIndex >= 0 && photoIndex < photoSiblings.length - 1 ? photoSiblings[photoIndex + 1] : null;

  let photoZoom = 1;
  let photoPanning = false;
  let photoPanX = 0;
  let photoPanY = 0;
  let photoPanStartX = 0;
  let photoPanStartY = 0;

  function onPhotoWheel(e: WheelEvent) {
    e.preventDefault();
    const delta = e.deltaY > 0 ? -0.1 : 0.1;
    photoZoom = Math.max(0.5, Math.min(5, photoZoom + delta));
    if (photoZoom <= 1) { photoPanX = 0; photoPanY = 0; }
  }
  function onPhotoPanStart(e: MouseEvent) {
    if (photoZoom <= 1) return;
    photoPanning = true;
    photoPanStartX = e.clientX - photoPanX;
    photoPanStartY = e.clientY - photoPanY;
  }
  function onPhotoPanMove(e: MouseEvent) {
    if (!photoPanning) return;
    photoPanX = e.clientX - photoPanStartX;
    photoPanY = e.clientY - photoPanStartY;
  }
  function onPhotoPanEnd() { photoPanning = false; }
  function resetPhotoZoom() { photoZoom = 1; photoPanX = 0; photoPanY = 0; }
  $: selectedEpisodes = selectedSeasonId ? (seasonEpisodes.get(selectedSeasonId) ?? []) : [];

  // ── Fix Match modal state ──────────────────────────────────────────────────
  let showMatchModal = false;
  let matchQuery = '';
  let matchYear = ''; // optional release-year filter, prefilled from the item
  let matchCandidates: MatchCandidate[] = [];
  let matchSearching = false;
  let matchApplying = false;
  let matchError = '';

  async function openMatchModal() {
    showMatchModal = true;
    matchQuery = item?.title ?? '';
    // Prefill the year filter — TMDB ranks by popularity, so generic
    // titles need it to surface the right film. Clear to search all years.
    matchYear = item?.year ? String(item.year) : '';
    matchCandidates = [];
    matchError = '';
    matchSearching = false;
    matchApplying = false;
    // Auto-search with current title.
    if (matchQuery && item) {
      await searchMatch();
    }
  }

  async function searchMatch() {
    if (!item || !matchQuery.trim()) return;
    matchSearching = true;
    matchError = '';
    try {
      const y = parseInt(matchYear, 10);
      const year = Number.isInteger(y) && y >= 1870 && y <= 2100 ? y : undefined;
      matchCandidates = await itemApi.searchMatch(item.id, matchQuery.trim(), year);
    } catch (e: unknown) {
      matchError = e instanceof Error ? e.message : t('player.searchFailed');
    } finally {
      matchSearching = false;
    }
  }

  async function applyMatch(tmdbId: number) {
    if (!item) return;
    matchApplying = true;
    matchError = '';
    try {
      await itemApi.applyMatch(item.id, tmdbId);
    } catch (e: unknown) {
      matchError = e instanceof Error ? e.message : t('player.match.applyFailed');
      matchApplying = false;
      return;
    }
    matchApplying = false;
    showMatchModal = false;
    // The match is applied in the background (metadata, then credits).
    // Poll for the row carrying the new TMDB id, then re-render in place
    // instead of reloading the page after a guessed delay.
    await pollAndApply(matchApplied(tmdbId, item.updated_at), {
      onChange: (fresh) => toast.success(matchAppliedMsg(fresh.title)),
      onTimeout: () => toast.info(matchPendingMsg(), 8000),
      errorMsg: t('player.match.reloadFailed'),
      reloadCredits: true,
    });
  }

  // Shared by Refresh and Fix Match: poll GET /items/{id} until `changed`
  // says the background work landed, then swap the fresh row in and reload
  // what hangs off it (children for shows/seasons, cast for a new match).
  async function pollAndApply(
    changed: (fresh: ItemDetail) => boolean,
    o: {
      onChange: (fresh: ItemDetail) => void;
      onTimeout: () => void;
      errorMsg: string;
      reloadCredits?: boolean;
    },
  ) {
    if (!item) return;
    const itemId = item.id;
    try {
      const fresh = await pollForItemChange(() => itemApi.get(itemId), changed, {
        cancelled: () => item?.id !== itemId,
      });
      if (item?.id !== itemId) return; // navigated away mid-poll
      if (!fresh) {
        o.onTimeout();
        return;
      }
      item = withPlayingVersion(fresh);
      itemWatched = detailWatched(item);
      // For shows / seasons, also reload the children so OVA badges,
      // episode titles, and thumbnails refresh inline.
      if (item.type === 'show' || item.type === 'season') {
        await loadShowDetail();
      }
      if (o.reloadCredits) {
        peopleApi.credits(itemId)
          .then(c => { if (item?.id === itemId) cast = c; })
          .catch(() => { /* keep the old strip */ });
      }
      o.onChange(fresh);
    } catch (e: unknown) {
      toast.error(e instanceof Error && e.message ? e.message : o.errorMsg);
    }
  }

  // ── Poster picker modal ────────────────────────────────────────────────────
  // Two-step flow: pick a TMDB record (reuses the match search), then pick
  // one of its poster variants. Skips step 1 when the item already has a
  // tmdb_id — drops straight into the variants list.
  // Metadata editor modal — title/summary/taken_at for home_video
  // (and photo on the photo detail page; this page only opens it for
  // home_video). Bound to MetadataEditor's `open` prop, closed via the
  // modal's `close` event.
  let editMetadataOpen = false;

  // Admin metadata editor (movie / show / season, and an episode from the
  // season list): ItemMetadataEditor loads the item it's given and saves
  // with field locks. metaEditId is the item being edited.
  let metaEditOpen = false;
  let metaEditId = '';
  function openMetaEditor(id: string) {
    metaEditId = id;
    metaEditOpen = true;
  }
  function onMetaSaved(res: MetadataEditResult) {
    if (item && res.id === item.id) {
      item = withSavedMetadata(item, res);
      return;
    }
    for (const [sid, eps] of seasonEpisodes) {
      const i = eps.findIndex((e) => e.id === res.id);
      if (i < 0) continue;
      eps[i] = { ...eps[i], title: res.title, summary: res.summary ?? undefined };
      seasonEpisodes.set(sid, [...eps]);
      seasonEpisodes = seasonEpisodes;
    }
  }

  let showPosterModal = false;
  let posterStep: 'pick-tmdb' | 'pick-poster' = 'pick-tmdb';
  let posterTmdbId: number | null = null;
  let posterTmdbTitle = '';
  let posterCandidates: PosterCandidate[] = [];
  let posterMatchQuery = '';
  let posterMatchResults: MatchCandidate[] = [];
  let posterLoading = false;
  let posterApplying = false;
  let posterError = '';
  let posterPasteUrl = '';

  async function openPosterModal() {
    if (!item) return;
    showPosterModal = true;
    posterError = '';
    posterCandidates = [];
    posterMatchResults = [];
    posterApplying = false;
    posterPasteUrl = '';
    posterMatchQuery = item.title ?? '';
    // Skip the TMDB-pick step if the item already has a confirmed match.
    const tid = item.tmdb_id;
    if (tid && tid > 0) {
      posterTmdbId = tid;
      posterTmdbTitle = item.title ?? '';
      posterStep = 'pick-poster';
      await loadPosterCandidates();
    } else {
      posterStep = 'pick-tmdb';
      await searchPosterMatches();
    }
  }

  async function searchPosterMatches() {
    if (!item || !posterMatchQuery.trim()) return;
    posterLoading = true;
    posterError = '';
    try {
      posterMatchResults = await itemApi.searchMatch(item.id, posterMatchQuery.trim());
    } catch (e: unknown) {
      posterError = e instanceof Error ? e.message : t('player.searchFailed');
    } finally {
      posterLoading = false;
    }
  }

  async function chooseTmdbForPoster(c: MatchCandidate) {
    posterTmdbId = c.tmdb_id;
    posterTmdbTitle = c.title;
    posterStep = 'pick-poster';
    await loadPosterCandidates();
  }

  async function loadPosterCandidates() {
    if (!item || !posterTmdbId) return;
    posterLoading = true;
    posterError = '';
    try {
      posterCandidates = await itemApi.listPosters(item.id, posterTmdbId);
      if (posterCandidates.length === 0) {
        posterError = t('player.poster.none');
      }
    } catch (e: unknown) {
      posterError = e instanceof Error ? e.message : t('player.poster.loadFailed');
    } finally {
      posterLoading = false;
    }
  }

  async function applyPoster(url: string) {
    if (!item) return;
    posterApplying = true;
    posterError = '';
    try {
      await itemApi.applyPoster(item.id, url);
      showPosterModal = false;
      setTimeout(() => { load(); }, 800);
    } catch (e: unknown) {
      posterError = e instanceof Error ? e.message : t('player.poster.applyFailed');
    } finally {
      posterApplying = false;
    }
  }

  // ── Refresh metadata (admin) ────────────────────────────────────────────────
  // Triggers POST /items/{id}/enrich, which re-runs the agent chain
  // against this item's existing IDs (TMDB → TVDB → AniList for anime
  // libraries). Useful when:
  //  - the operator just fixed a broken TMDB / TVDB API key and wants
  //    to backfill metadata on a row matched at the broken-key time;
  //  - a new fallback path landed (e.g. AniList streamingEpisodes) and
  //    the operator wants to pull the data without a full rescan.
  let refreshing = false;
  async function refreshMetadata() {
    if (!item || refreshing) return;
    refreshing = true;
    try {
      await mediaApi.enrichItem(item.id);
      // Background work — poll for the row updating, then re-render.
      // 12 × 2 s = 24 s ceiling; AniList is fast, TMDB cascades with
      // children take longer. Bail out as soon as we see a change, and
      // say so either way: a toast on success, "no changes" at the end.
      await pollAndApply(updatedSince(item.updated_at), {
        onChange: () => toast.success(refreshUpdatedMsg()),
        onTimeout: () => toast.info(refreshNoChangeMsg(), 8000),
        errorMsg: t('player.refreshFailed'),
      });
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('player.refreshFailed'));
    } finally {
      refreshing = false;
    }
  }

  // ── Episode order (admin, shows) ──────────────────────────────────────────
  // Aired / DVD / absolute: which numbering the show's files follow.
  // "" = the library's default. The server re-enriches the show's
  // episodes in the background when it changes; refresh the episode list
  // after a pause so the new titles show up.
  let episodeOrderSaving = false;
  async function changeEpisodeOrder(value: string) {
    if (!item || episodeOrderSaving) return;
    const order = value === '' ? null : (value as EpisodeOrder);
    episodeOrderSaving = true;
    try {
      await itemApi.setEpisodeOrder(item.id, order);
      item = { ...item, episode_order: order ?? undefined };
      toast.success(t('player.detail.episodeOrderSaved'));
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('player.detail.episodeOrderFailed'));
    } finally {
      episodeOrderSaving = false;
    }
  }

  // ── Watching status (per-user) ────────────────────────────────────────────
  // Plan to Watch / Watching / On Hold / Completed / Dropped. Anime-
  // tracker convention shipped as a generic per-(user, item) feature
  // — every type benefits, surfaced first on shows / movies but the
  // backend handles audiobooks / albums / etc. equally.
  type WatchStatusValue = 'plan_to_watch' | 'watching' | 'on_hold' | 'completed' | 'dropped' | '';
  let watchStatus: WatchStatusValue = '';
  let watchStatusLoading = false;

  const watchStatusLabels: Record<Exclude<WatchStatusValue, ''>, string> = {
    plan_to_watch: 'Plan to Watch',
    watching: 'Watching',
    on_hold: 'On Hold',
    completed: 'Completed',
    dropped: 'Dropped',
  };

  async function loadWatchStatus(itemId: string) {
    try {
      const r = await itemApi.getWatchStatus(itemId);
      watchStatus = r.status;
    } catch (e: unknown) {
      // 404 = no status set yet. Anything else, leave the dropdown blank
      // and silently swallow — this is a non-critical UI surface.
      watchStatus = '';
    }
  }

  async function changeWatchStatus(next: WatchStatusValue) {
    if (!item) return;
    watchStatusLoading = true;
    try {
      if (next === '') {
        await itemApi.clearWatchStatus(item.id);
        watchStatus = '';
      } else {
        const r = await itemApi.setWatchStatus(item.id, next);
        watchStatus = r.status;
      }
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('player.detail.statusFailed'));
    } finally {
      watchStatusLoading = false;
    }
  }

  // ── Watched marks + Up Next ───────────────────────────────────────────────
  // Show / season pages ask the server which episode Play should start
  // (resume / next / first / rewatch) and open the season holding it.
  // Movies and episodes get a watched toggle; shows and seasons get
  // "Mark all watched / unwatched"; each episode row gets a quick toggle.
  let upNext: UpNext | null = null;
  $: upNextText = upNextLabel(upNext, $i18n);
  $: markAllOpts = markAllOptions(upNext);
  let itemWatched = false; // movie / episode page toggle state
  let markBusy = false;
  let episodeMarkBusy = new Set<string>();

  // Best-effort: a failure (or an older server without the endpoint)
  // just means no up-next button and the first season opens.
  async function fetchUpNext(itemId: string): Promise<UpNext | null> {
    try { return await itemApi.upNext(itemId); } catch { return null; }
  }

  async function refreshUpNext() {
    if (!item || (item.type !== 'show' && item.type !== 'season')) return;
    const forId = item.id;
    const u = await fetchUpNext(forId);
    if (item?.id === forId) upNext = u;
  }

  function playUpNext() {
    if (upNext?.episode) goto(`/watch/${upNext.episode.id}`);
  }

  // Re-read episode lists (watched pills + progress bars) for the given
  // seasons, default every season of this page opened so far.
  async function refreshSeasonEpisodes(seasonIds?: string[]) {
    const ids = seasonIds ?? seasons.map(s => s.id).filter(sid => seasonEpisodes.has(sid));
    await Promise.all(ids.map(async (sid) => {
      try {
        const r = await itemApi.children(sid);
        seasonEpisodes.set(sid, r.items
          .filter(c => c.type === 'episode')
          .sort((a, b) => (a.index ?? 0) - (b.index ?? 0)));
      } catch { /* keep the old list */ }
    }));
    seasonEpisodes = seasonEpisodes;
  }

  function patchEpisode(seasonId: string, epId: string, patch: Partial<ChildItem>) {
    const eps = seasonEpisodes.get(seasonId);
    if (!eps) return;
    seasonEpisodes.set(seasonId, eps.map(e => e.id === epId ? { ...e, ...patch } : e));
    seasonEpisodes = seasonEpisodes;
  }

  // Movie / episode: flip watched ⇄ unwatched. Either way the resume
  // point goes away server-side, so the detail page's Resume label too.
  async function toggleItemWatched() {
    if (!item || markBusy) return;
    const target = item;
    const next = !itemWatched;
    markBusy = true;
    itemWatched = next;
    try {
      if (next) await itemApi.markWatched(target.id);
      else await itemApi.markUnwatched(target.id);
      if (item?.id !== target.id) return;
      siblings = siblings.map(s => s.id === target.id ? { ...s, watched: next, view_offset_ms: 0 } : s);
      if (isDetailView) item = { ...item, view_offset_ms: 0 };
      toast.success(next ? t('player.markedWatched') : t('player.markedUnwatched'));
    } catch (e: unknown) {
      if (item?.id === target.id) itemWatched = !next;
      toast.error(e instanceof Error ? e.message : t('player.watchedFailed'));
    } finally {
      markBusy = false;
    }
  }

  // Show / season: every episode underneath (the server applies it).
  async function markAllEpisodes(watched: boolean) {
    if (!item || markBusy) return;
    if (!watched && item.type === 'show' && !(await confirmAction(
      t('player.detail.confirmUnwatchAll', { title: item.title })
    ))) return;
    markBusy = true;
    try {
      if (watched) await itemApi.markWatched(item.id);
      else await itemApi.markUnwatched(item.id);
      await Promise.all([refreshSeasonEpisodes(), refreshUpNext()]);
      toast.success(watched ? t('player.markedAllWatched') : t('player.markedAllUnwatched'));
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('player.watchedFailed'));
    } finally {
      markBusy = false;
    }
  }

  // Episode row quick toggle — optimistic, rolled back on failure.
  async function toggleEpisodeWatched(ep: ChildItem, seasonId: string) {
    if (episodeMarkBusy.has(ep.id)) return;
    const next = !ep.watched;
    episodeMarkBusy = new Set(episodeMarkBusy).add(ep.id);
    patchEpisode(seasonId, ep.id, { watched: next, view_offset_ms: 0 });
    try {
      if (next) await itemApi.markWatched(ep.id);
      else await itemApi.markUnwatched(ep.id);
      await Promise.all([refreshSeasonEpisodes([seasonId]), refreshUpNext()]);
    } catch (e: unknown) {
      patchEpisode(seasonId, ep.id, { watched: ep.watched, view_offset_ms: ep.view_offset_ms });
      toast.error(e instanceof Error ? e.message : t('player.watchedFailed'));
    } finally {
      const rest = new Set(episodeMarkBusy);
      rest.delete(ep.id);
      episodeMarkBusy = rest;
    }
  }

  // ── Remove (admin) ─────────────────────────────────────────────────────────
  async function removeItem() {
    if (!item) return;
    const confirmed = await confirmAction(
      t('player.detail.confirmRemove', { title: item.title })
    );
    if (!confirmed) return;
    try {
      await itemApi.remove(item.id);
      // Bounce back to the library listing — the item no longer exists.
      goto('/');
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('player.detail.removeFailed'));
    }
  }

  async function loadShowDetail() {
    if (!item) return;
    // Answers for a title the viewer has since left are dropped.
    const itemId = item.id;

    if (item.type === 'show') {
      const [r, un] = await Promise.all([itemApi.children(item.id), fetchUpNext(item.id)]);
      if (item?.id !== itemId) return;
      upNext = un;
      seasons = r.items
        .filter(c => c.type === 'season')
        .sort((a, b) => (a.index ?? 0) - (b.index ?? 0));

      // Open the season holding the up-next episode (falls back to the
      // first season) and load its episodes.
      if (seasons.length > 0) {
        const upNextSeason = un?.episode ? seasons.find(s => s.id === un.episode!.season_id) : undefined;
        await selectSeason((upNextSeason ?? seasons[0]).id);
      }
    } else if (item.type === 'season') {
      // Landed directly on a season — load its episodes.
      const [r, un] = await Promise.all([itemApi.children(item.id), fetchUpNext(item.id)]);
      if (item?.id !== itemId) return;
      upNext = un;
      const eps = r.items
        .filter(c => c.type === 'episode')
        .sort((a, b) => (a.index ?? 0) - (b.index ?? 0));
      seasons = [{ ...item as unknown as ChildItem }]; // single-season view
      seasonEpisodes.set(item.id, eps);
      selectedSeasonId = item.id;
    }
  }

  async function loadMusicDetail() {
    if (!item) return;
    const itemId = item.id;
    const r = await itemApi.children(item.id);
    if (item?.id !== itemId) return; // the viewer moved to another title
    if (item.type === 'artist') {
      musicChildren = r.items.filter(c => c.type === 'album').sort((a, b) => (a.year ?? 0) - (b.year ?? 0));
    } else if (item.type === 'album') {
      musicChildren = r.items.filter(c => c.type === 'track')
        .sort((a, b) => (a.disc_number ?? 1) - (b.disc_number ?? 1) || (a.index ?? 0) - (b.index ?? 0));
    }
  }

  async function selectSeason(seasonId: string) {
    selectedSeasonId = seasonId;
    if (!seasonEpisodes.has(seasonId)) {
      const r = await itemApi.children(seasonId);
      const eps = r.items
        .filter(c => c.type === 'episode')
        .sort((a, b) => (a.index ?? 0) - (b.index ?? 0));
      seasonEpisodes.set(seasonId, eps);
      seasonEpisodes = seasonEpisodes; // trigger reactivity
    }
  }

  // Bumped per load(): a second load of the same title (applyPoster) makes
  // the first one's answers stale too.
  let loadSeq = 0;

  async function load() {
    // The title this load is for. A move to another title while an answer
    // is on the wire bumps pageGen; the late answer is dropped, or it would
    // put the previous title (and its stream) under the new URL.
    const want = id;
    const gen = pageGen;
    const seq = ++loadSeq;
    const stale = () => gen !== pageGen || seq !== loadSeq;
    loading = true;
    error = '';
    cast = [];
    playRequested = false;
    watchStatus = '';
    upNext = null;
    itemWatched = false;
    try {
      const fresh = await itemApi.get(want);
      if (stale()) return;
      item = fresh;
      // "Play on…" transfer (/watch/{id}?at=<ms>, see #lib/playback-transfer):
      // start at the sender's position rather than the saved resume point.
      const transferAt = parseAtParam($page.url.searchParams.get('at'));
      if (transferAt !== null) item.view_offset_ms = transferAt;
      itemWatched = detailWatched(item);

      // Per-user watching status. Loaded async alongside credits so a
      // 404 (no status set) doesn't slow page render. Status dropdown
      // renders blank until the response lands.
      loadWatchStatus(want);

      // Credits are fetched lazily on the server (TMDB round-trip on the
      // first view of an item), which can take several seconds. Don't
      // block the detail page on it — render now, populate the strip
      // when it arrives.
      peopleApi.credits(want)
        .then(c => { if (item?.id === want) cast = c; })
        .catch(() => { /* strip stays empty */ });

      // Shows and seasons: load detail view instead of trying to play.
      if (item.type === 'show' || item.type === 'season') {
        await loadShowDetail();
        return;
      }

      // Artists and albums: load music detail view.
      if (item.type === 'artist' || item.type === 'album') {
        await loadMusicDetail();
        return;
      }

      // Photos: no video to set up, just display the image.
      if (item.type === 'photo') {
        photoZoom = 1;
        photoPanX = 0;
        photoPanY = 0;
        // Load siblings for arrow navigation (only once per library).
        if (!photoSiblings.length || !photoSiblings.some(p => p.id === item!.id)) {
          const r = await mediaApi.listItems(item.library_id, 500, 0, { sort: 'title', sort_dir: 'asc' });
          if (stale()) return;
          photoSiblings = r.items;
        }
        return;
      }

      if (item.type === 'episode' && item.parent_id) {
        const r = await itemApi.children(item.parent_id);
        if (stale()) return;
        siblings = r.items.sort((a, b) => (a.index ?? 0) - (b.index ?? 0));
        // The season listing carries this episode's watched flag.
        const self = siblings.find(s => s.id === item!.id);
        if (self) itemWatched = !!self.watched;
      }

    } catch (e: unknown) {
      if (stale()) return;
      const msg = e instanceof Error ? e.message : t('player.loadFailed');
      error = msg.toLowerCase().includes('forbidden') || msg.toLowerCase().includes('insufficient permissions')
        ? t('player.restricted')
        : msg;
    } finally {
      // A stale load leaves the spinner to the load that replaced it.
      if (!stale()) loading = false;
    }
    if (stale()) return;
    // Movies wait for the user to hit Play; everything else auto-starts.
    if (item?.type !== 'movie') {
      await startPlayback();
    }
  }

  // Stop playback and surface the block message. Idempotent — a repeated
  // heartbeat 403 while already blocked just refreshes the message.
  function handleParentalBlock(reason: string) {
    blocked = true;
    blockedMessage = parentalBlockMessage(reason);
    error = '';
    buffering = false;
    if (videoEl && !videoEl.paused) videoEl.pause();
    stopProgressTimer();
    cancelAutoplay(true);
    void stopTranscodeSession();
    destroyHls();
  }

  // Stop playback because an admin stopped this stream. Saves the resume
  // position first (a 'stopped' report is never refused), then tears down
  // like handleParentalBlock. Idempotent.
  function handleAdminStop(text: string) {
    if (!adminStopMessage && videoEl && !videoEl.paused) void saveProgress('stopped');
    adminStopMessage = text;
    error = '';
    buffering = false;
    if (videoEl && !videoEl.paused) videoEl.pause();
    stopProgressTimer();
    cancelAutoplay(true);
    void stopTranscodeSession();
    destroyHls();
  }

  // "Play on…" handed this title to deviceName. Saves the resume position
  // (the receiver starts from it and reports its own from then on), then
  // tears down like handleAdminStop. Idempotent.
  function handleHandoff(deviceName: string) {
    if (!handedOffTo && videoEl) void saveProgress('stopped');
    handedOffTo = deviceName;
    error = '';
    buffering = false;
    if (videoEl && !videoEl.paused) videoEl.pause();
    stopProgressTimer();
    cancelAutoplay(true);
    void stopTranscodeSession();
    destroyHls();
  }

  // The account is at its concurrent-stream limit: stop whatever started and
  // say so. A direct play refused by the stream route has no message of its
  // own (the <video> element only sees a failed request), so the play
  // decision's refusal is the one the viewer reads.
  function handleStreamLimit(text: string) {
    streamLimitMessage = text;
    error = '';
    buffering = false;
    paused = true;
    if (videoEl && !videoEl.paused) videoEl.pause();
    stopProgressTimer();
    cancelAutoplay(true);
    void stopTranscodeSession();
    destroyHls();
  }

  async function startPlayback() {
    // Parental watch-limit pre-flight — block before any stream or
    // transcode starts so a restricted child never sees even a few
    // seconds of content. Unrestricted users get allowed=true instantly.
    // Fail open: if the limit service is unreachable, let playback
    // proceed (the heartbeat 403 below still catches a mid-session cap).
    // Every await below can outlast the viewer's stay on this title (pageGen).
    const gen = pageGen;
    try {
      const wl = await userApi.getMyWatchLimit();
      if (gen !== pageGen) return;
      if (!wl.allowed) {
        handleParentalBlock(wl.reason ?? '');
        return;
      }
    } catch { /* limit lookup failed — fail open, don't block playback */ }
    if (gen !== pageGen) return;

    // Seekbar thumbnail previews (best-effort — silent when not generated).
    if (item && (item.type === 'movie' || item.type === 'episode')) {
      loadTrickplay(item.id);
    }
    // Auto-select preferred audio/subtitle tracks based on user preferences.
    try {
      const prefs = await userApi.getPreferences();
      if (gen !== pageGen) return;
      // Audio first: the "foreign" subtitle mode depends on the language of
      // the track that plays (the preferred one if the file has it, else
      // the first).
      const streams = item?.files?.[0]?.audio_streams ?? [];
      if (prefs.preferred_audio_lang && streams.length) {
        const idx = streams.findIndex(s => langMatches(s.language, prefs.preferred_audio_lang));
        if (idx >= 0 && idx !== 0) selectedAudioIndex = idx;
      }
      // With no preference the file's default track still shows (as on the
      // Android apps): pickPreferredSubtitle handles both. Normalized
      // matching (eng↔en↔en-US) and the three modes (always / forced /
      // foreign): see subtitle-select.ts.
      subtitlePref = { lang: prefs.preferred_subtitle_lang, mode: subtitleModeOf(prefs) };
      if (!selectedSubtitle && burnedStreamIndex === null) {
        const audio = streams[selectedAudioIndex >= 0 ? selectedAudioIndex : 0];
        const match = pickPreferredSubtitle(textSubtitles, subtitlePref.lang, subtitlePref.mode, audio?.language);
        if (match) selectedSubtitle = match;
      }
    } catch { /* preferences unavailable — use defaults */ }

    // Wait for Svelte to render the <video> element (gated on item && streamURL).
    await tick();
    if (gen !== pageGen || !item?.files?.[0]?.stream_url || !videoEl) return;

    const file = item.files[0];
    // The server's play decision is final: hold the start until its verdict
    // is in (bounded — a slow server falls back to the local heuristic), so
    // we never begin a direct play the server would refuse with 409
    // TRANSCODE_REQUIRED. Usually already resolved: the reactive fetch went
    // out when the item loaded, in parallel with the pre-flights above.
    const startedFor = item.id;
    buffering = true;
    await awaitServerVerdict(file);
    buffering = false;
    // While we waited the viewer may have moved on, or the decision refused
    // the stream outright (429 TOO_MANY_SESSIONS → handleStreamLimit).
    if (gen !== pageGen || item?.id !== startedFor || item.files?.[0]?.id !== file.id || streamLimitMessage || !videoEl) return;
    // Dolby Vision — refuse rather than play a broken transcode. The dvUnsupported
    // player branch shows "Dolby Vision is not supported"; don't start a stream.
    // The wait is over, so with no verdict the file's own hdr_type decides.
    if (isUnsupported(file, true)) {
      paused = true;
      return;
    }
    // Damaged file — the fileDamaged player branch shows the message; a
    // stream attempt would only reproduce the stall/green-frame failure the
    // integrity probe already diagnosed.
    if (isDamaged(file)) {
      paused = true;
      return;
    }
    // Moved here from another title mid-cast: this one plays on the TV too.
    if (castFollowNext) {
      castFollowNext = false;
      if (castConnected && castAvailable && canCastFile(file)) {
        paused = true;
        await castStart();
        return;
      }
    }
    // Signal intent to auto-play so controls don't flash a paused state.
    paused = false;
    // Non-default audio track selected — must go through transcode even for direct-playable files.
    const needsAudioSwitch = selectedAudioIndex > 0;

    // Default the quality picker to the source's resolution tier so a 4K
    // movie shows "4K" selected from the start, regardless of which path
    // (direct-play / remux / transcode) actually serves it. The picker
    // label should reflect what's on the wire, not the playback strategy.
    //
    // Tier check uses width OR height: anamorphic UHD (2.40:1 / scope —
    // most theatrical movies) lands at 3840×~1600, not 3840×2160, so a
    // height-only check would misclassify a real 4K source as 1080p.
    const sourceW = file.resolution_w ?? 0;
    const sourceH = file.resolution_h ?? 0;
    const tierHeight =
      sourceW >= 3840 || sourceH >= 2160 ? 2160 :
      sourceW >= 1920 || sourceH >= 1080 ? 1080 :
      sourceW >= 1280 || sourceH >= 720 ? 720 : 0;
    const tierMatch = tierHeight > 0
      ? availableQualities.find(q => q.height === tierHeight)
      : undefined;
    if (tierMatch) selectedQuality = tierMatch;

    if (!file.video_codec) {
      // Audio-only file (FLAC, MP3, AAC, Opus) — browser <video> element can play
      // these natively from the raw stream without any transcoding.
      videoEl.src = assetUrl(file.stream_url);
      videoEl.load();
    } else if (canDirectPlay(file) && !needsAudioSwitch) {
      // Direct play — browser handles container + codecs natively.
      videoEl.src = assetUrl(file.stream_url);
      videoEl.load();
    } else if (canRemuxVideo(file) || (canDirectPlay(file) && needsAudioSwitch)) {
      // Video is browser-compatible (H.264) but audio or container is not,
      // or a non-default audio track was selected.
      // Stream-copy the video and only transcode audio → fast, lossless video.
      const posMs = item.view_offset_ms > 0 ? item.view_offset_ms : 0;
      await switchToTranscode(0, posMs, true);
    } else if (!needsAudioSwitch && optimizedFor(file)) {
      // The source would need a full transcode (codec, HDR, or over the
      // streaming limit) and the server has an optimized version that fits:
      // direct-play the pre-made MP4 instead. Same resume handling as any
      // direct play (loadedmetadata seeks to view_offset_ms).
      playOptimized(optimizedFor(file)!);
    } else {
      // Full transcode needed (non-browser video codec like HEVC/VC-1/MPEG-2/AV1).
      // Match source resolution tier: 4K sources default to 4K (server's
      // scale filter preserves source aspect, so anamorphic 3840×1604
      // stays 3840×1604 even though we ask for height=2160).
      const defaultHeight = sourceW >= 3840 || sourceH >= 2160 ? 2160 : 1080;
      const match = availableQualities.find(q => q.height === defaultHeight)
                 ?? availableQualities.find(q => q.height > 0)
                 ?? qualityOptions[2]; // 1080p fallback
      selectedQuality = match;
      const posMs = item.view_offset_ms > 0 ? item.view_offset_ms : 0;
      await switchToTranscode(match.height, posMs);
    }
  }

  async function startMoviePlayback() {
    playRequested = true;
    await startPlayback();
  }

  // The detail page's chapter strip: start the movie at that chapter, the
  // same way a playback hand-off's ?at= start does (via view_offset_ms).
  async function playFromChapter(startMs: number) {
    if (!item) return;
    item.view_offset_ms = startMs;
    await startMoviePlayback();
  }

  // ── Quality switching ────────────────────────────────────────────────────────

  // Short human label for a file version, built from its tech specs. The
  // version picker shows the file's edition instead when its name gives one
  // (versionLabel), so same-spec editions (Theatrical vs Director's Cut, both
  // 1080p H.264) read apart.
  function fileLabel(f: ItemFile): string {
    const parts: string[] = [];
    const h = f.resolution_h ?? 0;
    if (h >= 2000) parts.push('4K');
    else if (h >= 1) parts.push(`${h}p`);
    if (f.hdr_type) parts.push(f.hdr_type.replace(/_/g, ' ').toUpperCase());
    if (f.video_codec) parts.push(f.video_codec.toUpperCase());
    if (f.container) parts.push(f.container.toUpperCase());
    // Integrity verdict, so a multi-version item warns before the switch.
    if (f.integrity_status === 'damaged') parts.push(t('player.version.damaged'));
    return parts.join(' · ') || t('player.version.source');
  }

  // Switch to a different file/version of the same item. Reordering item.files so
  // the chosen file is primary (files[0]) reuses the entire existing play
  // pipeline — every path already keys off files[0] — then we re-run the "Auto"
  // play decision for the new source.
  async function selectVersion(f: ItemFile) {
    showVersionMenu = false;
    if (!item || !item.files?.length || f.id === item.files[0].id) return;
    // A multi-part version moves to the front whole, part 1 leading; the
    // server streams every part from any of them.
    item = { ...item, files: promoteVersion(item.files, f) };
    selectedQuality = qualityOptions[0];
    decisionFetchedFor = ''; // force the server play-decision to refetch for the new file
    serverSaidDamaged = false; // the gate verdict belonged to the previous file
    const posMs = Math.floor(currentTime * 1000);
    skipAutoSeek = true;
    const file = item.files[0];
    // Same as the initial start: follow the server's verdict for the new
    // file, not the local heuristic (bounded wait, local fallback).
    await awaitServerVerdict(file);
    if (item?.files?.[0]?.id !== file.id || streamLimitMessage) return;
    if (canDirectPlay(file)) {
      await switchToDirectPlay(posMs);
    } else if (canRemuxVideo(file)) {
      await switchToTranscode(0, posMs, true);
    } else {
      await switchToTranscode(file.resolution_h ?? 1080, posMs, false);
    }
  }

  async function selectQuality(q: QualityOption) {
    // Short-circuit only when this click would truly change nothing.
    // The picker is auto-initialized to the source's resolution tier so
    // a 4K movie shows "4K" selected from the start — but the underlying
    // playback may be direct-play or remux (HLS). A user clicking the
    // explicit quality is asking for a real transcode at that height
    // (which is the codepath that emits DASH on HEVC sessions); treat
    // the click as a state-change request unless we're already in a
    // forced transcode at that quality.
    const inForcedTranscode = hlsActive && !hlsIsRemux;
    if (q === selectedQuality && (q.height === 0 || inForcedTranscode)) {
      showQualityMenu = false;
      return;
    }
    selectedQuality = q;
    showQualityMenu = false;
    nightLeftOptimized = false;

    if (!item || !item.files?.length) return;

    const posMs = Math.floor(currentTime * 1000); // currentTime is content-relative

    skipAutoSeek = true;
    await playAtQuality(q, posMs);
  }

  // playAtQuality runs the play decision for quality q at posMs: the quality
  // picker's, and the way back from a burned-in subtitle. A non-default
  // audio track can't direct play (the source plays its default track), so
  // it remuxes instead. With a burn active every branch lands on a burn-in
  // transcode (switchToDirectPlay / switchToOptimized defer to it).
  async function playAtQuality(q: QualityOption, posMs: number) {
    if (!item || !item.files?.length) return;
    const needsAudioSwitch = selectedAudioIndex > 0;
    if (q.height === 0) {
      const file = item.files[0];
      if (canDirectPlay(file) && !needsAudioSwitch) {
        await switchToDirectPlay(posMs);
      } else if (canRemuxVideo(file) || canDirectPlay(file)) {
        // "Auto" but can't direct-play → remux (video copy + audio transcode).
        await switchToTranscode(0, posMs, true);
      } else if (selectedAudioIndex <= 0 && optimizedFor(file)) {
        // "Auto" and the server has an optimized version: play it directly.
        await switchToOptimized(optimizedFor(file)!, posMs);
      } else {
        // "Auto" but nothing is browser-compatible → full transcode.
        // Match source resolution so 4K sources stay 4K instead of being
        // silently downsampled to 1080p. Width-or-height check covers
        // anamorphic UHD (3840×~1600) too.
        const sourceW = item.files[0]?.resolution_w ?? 0;
        const sourceH = item.files[0]?.resolution_h ?? 0;
        const defaultHeight = sourceW >= 3840 || sourceH >= 2160 ? 2160 : 1080;
        await switchToTranscode(defaultHeight, posMs);
      }
    } else {
      // Explicit resolution pick. Picking the SOURCE tier (the top quality)
      // means "full quality" — prefer direct-play / remux when the client can
      // handle the source, instead of a full transcode. A full transcode at
      // source resolution is pure overhead, and for a 4K HDR source it can't
      // sustain realtime (software tonemap at 4K) and times out. A LOWER pick
      // is a deliberate downscale → transcode as before.
      const file = item.files[0];
      const srcH = file?.resolution_h ?? 0;
      const srcW = file?.resolution_w ?? 0;
      const isSourceTier = q.height >= srcH || q.width >= srcW;
      if (isSourceTier && canDirectPlay(file) && !needsAudioSwitch) {
        await switchToDirectPlay(posMs);
      } else if (isSourceTier && (canRemuxVideo(file) || canDirectPlay(file))) {
        await switchToTranscode(0, posMs, true); // remux (video copy), no re-encode/tonemap
      } else {
        await switchToTranscode(q.height, posMs);
      }
    }
  }

  // switchToOptimized moves playback onto an optimized version's MP4 (direct
  // play), resuming at posMs.
  async function switchToOptimized(v: OptimizedVersion, posMs: number) {
    // A burned-in subtitle exists only in a transcode.
    if (burnedStreamIndex !== null) return switchToTranscode(selectedQuality.height, posMs, false);
    const wasPlaying = videoEl && !videoEl.paused;
    const gen = pageGen;
    destroyHls();
    await stopTranscodeSession();
    if (gen !== pageGen) return; // the viewer left this title meanwhile
    hlsOffsetSec = 0;
    hlsActive = false;
    playOptimized(v);
    const restore = () => {
      videoEl.removeEventListener('loadedmetadata', restore);
      if (posMs > 0) videoEl.currentTime = posMs / 1000;
      if (wasPlaying) void videoEl.play().catch(() => {});
    };
    videoEl.addEventListener('loadedmetadata', restore);
  }

  async function switchToDirectPlay(posMs: number) {
    // A burned-in subtitle exists only in a transcode.
    if (burnedStreamIndex !== null) return switchToTranscode(selectedQuality.height, posMs, false);
    const wasPlaying = videoEl && !videoEl.paused;
    codecEscalationArmed = true; // re-arm: new pipeline gets one decode attempt
    switchingTranscode = true; // gate codec-escalation during the destroy→attach gap
    const gen = pageGen;
    destroyHls();
    await stopTranscodeSession();
    // The viewer left this title meanwhile; the flag is the next title's now.
    if (gen !== pageGen) return;
    hlsOffsetSec = 0;
    hlsActive = false;

    const file = item!.files[0];
    playingOptimized = null;
    nightModeActive = false;
    videoEl.src = assetUrl(file.stream_url);
    videoEl.load();

    // Restore position once metadata loads. The codec-escalation gate
    // (switchingTranscode=false) lifts here too — by loadedmetadata
    // the new src is bound and any decode failure from this point on
    // is real, not a destroy→attach race.
    // The gate MUST come down even if loadedmetadata never fires — an
    // undecodable source never reaches metadata, and switchingTranscode also
    // guards switchToTranscode against re-entry, so a stuck flag silently
    // swallowed every later switch: the codec escalation AND the user's own
    // quality picks, with no error anywhere. Clear it on metadata, on error,
    // or on a timeout, whichever comes first.
    let gateCleared = false;
    const clearGate = () => {
      if (gateCleared) return;
      gateCleared = true;
      switchingTranscode = false;
      videoEl.removeEventListener('loadedmetadata', restorePos);
      videoEl.removeEventListener('error', clearGate);
      clearTimeout(gateTimer);
    };
    const restorePos = () => {
      videoEl.currentTime = posMs / 1000;
      if (wasPlaying) videoEl.play().catch(() => {});
      clearGate();
    };
    const gateTimer = setTimeout(clearGate, 15000);
    videoEl.addEventListener('loadedmetadata', restorePos);
    videoEl.addEventListener('error', clearGate);
  }

  async function switchToTranscode(height: number, posMs: number, videoCopy: boolean = false) {
    if (!item) return;
    // Re-entrancy guard. Two overlapping calls (codec escalation firing while
    // a quality change is in flight, double-click on a quality entry) each
    // started a server session, and the loser's session was orphaned — never
    // stopped, holding a stream slot — while its hls.js instance leaked
    // attached to a detached media element.
    if (switchingTranscode) return;
    // The viewer can leave this title (another title, or the page) while the
    // stop or the start below is on the wire; see pageGen. Stale, this call
    // touches nothing: switchingTranscode and the player belong to the next
    // title by then (the id-change block cleared the flag).
    const gen = pageGen;
    // An active burn rides every restart (audio / quality switch, seek,
    // stall) and turns a remux into a full transcode.
    const burn = applyBurn({ height, videoCopy }, burnedStreamIndex, item.files?.[0]);
    height = burn.height;
    videoCopy = burn.videoCopy;
    // What was on screen before teardown: a refused burn puts it back.
    const wasHls = hlsActive;
    const prevOptimized = playingOptimized;
    const prevEscalationArmed = codecEscalationArmed;
    playingOptimized = null;
    const wasPlaying = videoEl && !videoEl.paused;
    codecEscalationArmed = true; // re-arm: new pipeline gets one decode attempt
    switchingTranscode = true; // gate codec-escalation during the destroy→attach gap
    // Hold the position on screen through the restart. destroyHls below zeroes
    // hlsOffsetSec, so until the new stream attaches every timeupdate read the
    // dead element's clock: the bar and the clock showed 0:00 for the whole
    // API wait (~4.5 s on a 4K HDR seek on QA), and a progress report in that
    // gap saved 0 as the resume point.
    restartHoldSec = posMs / 1000;
    currentTime = restartHoldSec;
    // Surface a spinner during the API wait. The transcode start call
    // can block for several seconds while the server waits for seg 0 to
    // be finalized and probes its audio gap — without this flag the
    // video element stays frozen/black with no loading indicator, and
    // users think the page is broken.
    buffering = true;
    // Destroy the old hls.js instance BEFORE the async stop: it mirrors
    // switchToDirectPlay's order and closes the window where the dying
    // instance keeps firing fatal events into the error handler while the
    // stop request is on the wire.
    destroyHls();
    await stopTranscodeSession();
    if (gen !== pageGen) return;

    // Warn admin when HDR content on an SDR screen requires tonemapping transcode.
    const file = item.files?.[0];
    const prevTonemapWarning = tonemapWarning;
    if (!videoCopy && file?.hdr_type && !clientSupportsHDR) {
      tonemapWarning = t('player.tonemapWarning', { height: String(file.resolution_h) });
    } else {
      tonemapWarning = '';
    }

    let burnRefused = '';
    const askedSpeed = speedOffered(item) ? playbackSpeed : 1;
    try {
      const audioIdx = selectedAudioIndex >= 0 ? selectedAudioIndex : undefined;
      const sess = await transcodeApi.start(item.id, height, posMs, item.files[0]?.id, videoCopy, audioIdx, clientSupportsHEVC, clientSupportsAV1, burn.burnSubtitleStreamIndex,
        { nightMode: nightModeWanted(), playbackRate: askedSpeed });
      if (gen !== pageGen) {
        // Started for a title the viewer has left: nothing else will stop
        // this session, and it holds one of the account's stream slots.
        void transcodeApi.stop(sess.session_id, sess.token).catch(() => {});
        return;
      }
      transcodeSessionId = sess.session_id;
      transcodeToken = sess.token;
      nightModeActive = sess.night_mode === true;
      sessionRate = sess.playback_rate ?? 1;
      if (askedSpeed > sessionRate) {
        // An older server, or no worker that can: faster would only run dry.
        applySpeed(1);
        toast.error(t('player.speedRefused'));
      }
      // The server may snap the start time back to the previous keyframe
      // when video-copy is in use — trust its number for the scrubber
      // mapping so the UI matches what's on screen, not what we asked
      // for. seg0_audio_gap_sec (when non-zero) is how far into the
      // stream to begin playback so we skip silent video while the
      // AAC encoder warms up on a mid-stream -ss.
      const playlistUrl = assetUrl(sess.playlist_url);
      const seg0Gap = sess.seg0_audio_gap_sec ?? 0;
      const offsetSec = sess.start_offset_sec ?? 0;
      // Where in the STREAM the requested content position lives. For a
      // mid-stream remux the server baked the offset into the stream
      // (offsetSec ≈ posMs/1000 → desired ≈ 0: start at the head). For a
      // full-timeline stream — the ABR ladder and the pre-encoded static
      // ladder both report start_offset_sec 0 — the stream begins at 0:00 and
      // resuming means SEEKING: without this, "resume at 45:00" played from
      // the beginning while the scrubber claimed otherwise and then saved the
      // phantom position over the user's real progress.
      const desiredStartSec = Math.max(0, posMs / 1000 - offsetSec);
      attachHls(playlistUrl, offsetSec, wasPlaying, videoCopy, seg0Gap, desiredStartSec);
    } catch (e) {
      // A refusal for the title the viewer left says nothing about this one.
      if (gen !== pageGen) return;
      if (e instanceof ApiRequestError && e.code === 'PARENTAL_LIMIT') {
        handleParentalBlock(e.message);
      } else if (e instanceof ApiRequestError && e.code === PLAYBACK_STOPPED_CODE) {
        handleAdminStop(e.message);
      } else if (e instanceof ApiRequestError && e.code === 'TOO_MANY_SESSIONS') {
        handleStreamLimit(e.message);
      } else if (e instanceof ApiRequestError && e.code === 'FILE_DAMAGED') {
        // Server integrity gate (422): flip to the fileDamaged panel — a
        // decision-skipping start attempt ends at the same message a
        // decision-following one pre-empts with.
        serverSaidDamaged = true;
        paused = true;
        buffering = false;
      } else if (e instanceof ApiRequestError && burn.burnSubtitleStreamIndex !== undefined && BURN_ERROR_CODES.has(e.code)) {
        // The server can't burn this track (400): say why, drop the burn,
        // and stay on the stream the viewer had.
        burnRefused = e.message || t('player.subtitles.burnRefused');
        buffering = false;
      } else {
        error = e instanceof Error ? e.message : t('player.transcodeFailed');
        buffering = false;
      }
    } finally {
      if (gen === pageGen) {
        switchingTranscode = false;
        restartHoldSec = null;
      }
    }
    if (burnRefused) {
      toast.error(burnRefused);
      burnedStreamIndex = null;
      if (wasHls) {
        // The old HLS session is already torn down: restart what the
        // viewer had, without the burn, at the same position.
        await playAtQuality(selectedQuality, posMs);
      } else {
        // Direct play / the optimized MP4 never left the <video>.
        playingOptimized = prevOptimized;
        tonemapWarning = prevTonemapWarning;
        codecEscalationArmed = prevEscalationArmed;
      }
    }
    // buffering stays true until the video element fires `playing`,
    // so the spinner covers both the API wait AND the subsequent
    // HLS.js init/first-fragment buffering window.
  }

  async function selectAudioTrack(index: number) {
    if (index === selectedAudioIndex) { showAudioMenu = false; return; }
    selectedAudioIndex = index;
    showAudioMenu = false;
    // In the "foreign" mode the subtitles follow the audio's language (on
    // for Japanese, off again for English), unless the viewer chose them.
    if (subtitlePref?.mode === 'foreign' && !subtitlePickedByViewer && burnedStreamIndex === null) {
      const audio = item?.files?.[0]?.audio_streams?.[index >= 0 ? index : 0];
      selectedSubtitle = pickPreferredSubtitle(textSubtitles, subtitlePref.lang, 'foreign', audio?.language);
    }

    if (!item || !item.files?.length) return;
    const posMs = Math.floor(currentTime * 1000);
    skipAutoSeek = true;

    if (index <= 0 && canDirectPlay(item.files[0])) {
      // Switching back to default track on a direct-playable file — go back to direct play.
      await switchToDirectPlay(posMs);
    } else {
      // Non-default audio → transcode. Use remux if video is browser-compatible.
      const file = item.files[0];
      if (canRemuxVideo(file) || canDirectPlay(file)) {
        await switchToTranscode(0, posMs, true);
      } else {
        const h = selectedQuality.height > 0 ? selectedQuality.height : (file.resolution_h ?? 1080);
        await switchToTranscode(h, posMs);
      }
    }
  }

  // Night mode on or off, at the position on screen. The server's verdict is
  // asked again first: with it on, a direct play becomes a session. When the
  // verdict says it can't be had, the stream on screen is left alone.
  async function toggleNightMode() {
    showAudioMenu = false;
    if (!item?.files?.length || switchingTranscode || nightModeBusy || castCtl) return;
    nightModeBusy = true;
    try {
      await setNightMode(!nightModeActive, item.files[0]);
    } finally {
      nightModeBusy = false;
    }
  }
  async function setNightMode(on: boolean, file: ItemFile) {
    const gen = pageGen;
    const before = nightMode;
    nightMode = on;
    serverDecision = null;
    decisionSettledFor = null;
    decisionFetchedFor = '';
    await awaitServerVerdict(file);
    if (gen !== pageGen || item?.files?.[0]?.id !== file.id || streamLimitMessage || blocked || adminStopMessage) return;
    const refused = () => {
      nightMode = before;
      toast.error(t('player.nightModeRefused'));
    };
    if (on && verdictWithoutNightMode(file)) return refused();
    skipAutoSeek = true;
    keepPaused = paused; // not videoEl.paused: that is true while a video is still loading
    // Until a direct play has loaded, the clock stands at 0 and not where this
    // title resumes.
    const posMs = !hlsActive && videoEl.readyState === 0 ? Math.max(0, item.view_offset_ms ?? 0) : Math.floor(currentTime * 1000);
    const optimized = optimizedFor(file);
    if (!on && nightLeftOptimized && optimized && selectedAudioIndex <= 0) {
      nightLeftOptimized = false;
      await switchToOptimized(optimized, posMs);
    } else {
      if (on) nightLeftOptimized = playingOptimized !== null;
      await playAtQuality(selectedQuality, posMs);
    }
    if (gen !== pageGen) return;
    if (on && !nightModeActive) return refused();
    saveNightMode(on);
  }

  // The rate of the <video> itself. The default rate too: a new source resets
  // the rate to it.
  function applySpeed(speed: number) {
    playbackSpeed = speed;
    if (!videoEl) return;
    videoEl.defaultPlaybackRate = speed;
    videoEl.playbackRate = speed;
  }

  async function selectSpeed(speed: number) {
    showSpeedMenu = false;
    if (switchingTranscode || speed === playbackSpeed) return;
    applySpeed(speed);
    if (!speedNeedsRestart(speed, hlsActive, sessionRate)) return;
    skipAutoSeek = true;
    keepPaused = paused; // as in setNightMode
    await switchToTranscode(selectedQuality.height, Math.floor(currentTime * 1000), hlsIsRemux);
  }

  function attachHls(playlistUrl: string, startSec: number, autoPlay: boolean, isRemux: boolean = false, seg0AudioGapSec: number = 0, desiredStartSec: number = 0) {
    // The HLS stream begins at t=0 representing content position startSec.
    // We track the offset ourselves; seeking happens only via startPosition
    // for full-timeline streams (see desiredStartSec at the call site).
    hlsOffsetSec = startSec;
    hlsActive = true;
    hlsIsRemux = isRemux;
    // PTS-offset capture is armed exactly once per attach — see onPlaying.
    hlsPtsCapturePending = true;
    mediaErrorRecoveries = 0;

    // Use file-level duration (from ffprobe) first, then fall back to item-level.
    // A multi-part movie's stream runs through every part: its length is
    // the parts' total.
    const file = item?.files?.[0];
    const fileDurMs = (file && item ? playableDurationMs(item.files, file) : undefined) ?? item?.duration_ms;
    if (fileDurMs) duration = fileDurMs / 1000;

    if (Hls.isSupported()) {
      hlsInstance = new Hls({
        // Transmux in a Web Worker, off the UI thread (#lib/hlsWorker).
        workerPath: hlsWorkerUrl,
        ...hlsProof(),
        // Cap the forward buffer to 60 s and lock maxMaxBufferLength to match.
        // If maxMaxBufferLength > maxBufferLength, HLS.js can expand its target
        // up to that ceiling, race ahead to FFmpeg's live edge, and stall when
        // there are no more segments to fetch. Jellyfin uses this same pattern.
        // 60 s matches the server's ReadRateInitialBurst (transcode/ffmpeg.go):
        // ffmpeg front-loads ~60 s, so the client can fill a full 60 s cushion
        // at startup. After a transient network dip the player falls behind the
        // live edge but the missing segments are already on disk, so it refills
        // at network speed rather than the 1x encoder pace — the fix for the
        // "playback stops and buffers for a while" stall.
        maxBufferLength: 60,
        maxMaxBufferLength: 60,
        // The real cap on buffer DEPTH is bytes, not seconds: hls.js stops
        // loading at whichever of maxBufferLength / maxBufferSize it hits
        // first, and the 60 MB default is far less than 60 s at higher
        // bitrates — so the 60 s target was silently byte-truncated. Raise to
        // 100 MB so the 60 s cushion actually fills, staying under the browser
        // MSE SourceBuffer quota (Chrome ~150 MB).
        maxBufferSize: 100 * 1000 * 1000,
        startFragPrefetch: true,
        lowLatencyMode: false,
        // Finite back-buffer. Infinity never evicts played media, so on a long
        // film the SourceBuffer grows until it hits the MSE quota and the
        // browser evicts/stalls mid-playback (a documented hls.js memory leak).
        // 90 s covers short seek-backs; server-side seeks handle the rest.
        backBufferLength: 90,
        // Cold-start transcode window. ffmpeg can take 10–20 s to
        // open AV1 / HEVC sources with full decode setup before the
        // first segment lands; over Cloudflare Tunnel free tier the
        // first byte can take longer still. The hls.js defaults
        // (10 s TTFB / 20 s total per fragment) trip out before
        // ffmpeg has produced segment 0, surfacing the user-visible
        // `fragLoadTimeOut` errors. The Android TV client runs at
        // 30 s connect / 60 s read for the same reason; matching
        // those budgets here.
        fragLoadPolicy: {
          default: {
            maxTimeToFirstByteMs: 30000,
            maxLoadTimeMs: 60000,
            timeoutRetry: { maxNumRetry: 4, retryDelayMs: 1000, maxRetryDelayMs: 8000 },
            errorRetry: { maxNumRetry: 6, retryDelayMs: 1000, maxRetryDelayMs: 8000 },
          },
        },
        manifestLoadPolicy: {
          default: {
            maxTimeToFirstByteMs: 30000,
            maxLoadTimeMs: 60000,
            timeoutRetry: { maxNumRetry: 2, retryDelayMs: 1000, maxRetryDelayMs: 8000 },
            errorRetry: { maxNumRetry: 4, retryDelayMs: 1000, maxRetryDelayMs: 8000 },
          },
        },
        // When the server measured an audio warmup gap for seg 0, seek
        // forward into the stream by that amount on open so the player
        // skips the silent-video head and starts at the first audible
        // frame. A full-timeline stream resuming mid-content (ABR/static
        // ladders — desiredStartSec > 0) seeks to the resume point instead.
        // Otherwise let HLS.js auto-detect (-1) — forcing 0 previously
        // caused recoverMediaError to re-snap the player back to an empty
        // buffer on every media hiccup (the "scrubber rewinds 5 seconds
        // every 5 seconds" symptom).
        startPosition: seg0AudioGapSec > 0 ? seg0AudioGapSec
          : desiredStartSec > 0.5 ? desiredStartSec
          : -1,
        // Disable live-edge sync until ENDLIST appears. Without this, HLS.js
        // seeks the player forward toward the live edge and stalls.
        liveSyncDurationCount: 999,
        liveMaxLatencyDurationCount: 1002,
        // nudgeMaxRetry was 0 here ("skip the nudge loop, seek
        // immediately"), which hls.js 1.5 honoured: skipping a buffer hole
        // always seeked. In 1.7 the hole skip counts against this budget
        // too, so 0 made the very first skip fatal without seeking.
        // Our streams start ~0.125 s in (B-frame delay); Chrome jumps that
        // start gap itself, but Safari waits for the player to, and got
        // bufferSeekOverHole ("after 0 attempts") on every stream. The hole
        // skip already seeks on the first stall, so the default budget
        // costs nothing.
        nudgeMaxRetry: 3,
      });
      hlsInstance.loadSource(playlistUrl);
      hlsInstance.attachMedia(videoEl);
      hlsInstance.on(Hls.Events.MANIFEST_PARSED, () => {
        if (autoPlay) videoEl.play().catch(() => {});
      });
      hlsInstance.on(Hls.Events.ERROR, (_event: any, data: any) => {
        console.warn('[HLS] error', data.type, data.details, data.fatal, data);
        if (!data.fatal) return;
        if (data.type === Hls.ErrorTypes.MEDIA_ERROR) {
          lastMediaErrorAt = Date.now();
          // bufferAppendError is MSE REFUSING THE BYTES — a codec/format
          // rejection, not a buffer hiccup. recoverMediaError is built for
          // stalls and gaps and cannot fix a codec the decoder won't take, so
          // retrying it is pure churn. Escalate on the first one, before the
          // recovery dance, whenever a re-encode is still an option.
          //
          // Measured on QA with this title: every path — direct play, remux,
          // and even an explicit 480p transcode — came back as HEVC, because
          // the server's source-preservation (preferHEVC) trusts the client's
          // own HEVC claim. MediaSource.isTypeSupported returns true for every
          // HEVC probe on that browser and the append still fails, so nothing
          // plays until the claim is demoted. That demotion is what makes the
          // escalation land on H.264 instead of another HEVC stream.
          if (data.details === 'bufferAppendError' && canEscalateAfterMediaError()) {
            const file = item?.files?.[0];
            mediaErrorEscalated = true;
            demoteCodecClaim(file?.video_codec);
            const posMs = hlsActive
              ? Math.round((videoEl.currentTime + hlsOffsetSec) * 1000)
              : (item?.view_offset_ms ?? 0);
            console.warn('[HLS] bufferAppendError — codec rejected by MSE; escalating to full transcode');
            switchToTranscode(file?.resolution_h ?? 1080, posMs);
            return;
          }
          // Media decode error — attempt HLS.js recovery, BOUNDED. On a
          // genuinely undecodable stream every recovery attempt fails with
          // another fatal MEDIA_ERROR, and the unbounded retry spun
          // recover → fail → recover forever: black screen, pegged CPU, a
          // live server session, and no error ever surfaced. The budget is
          // refilled only after a quiet stretch of real playback (see
          // onPlaying), so an occasional mid-stream hiccup still gets a
          // second chance later while a storm marches to the escalation.
          if (mediaErrorRecoveries < maxMediaErrorRecoveries) {
            mediaErrorRecoveries++;
            console.warn(`[HLS] attempting media error recovery (${mediaErrorRecoveries}/${maxMediaErrorRecoveries})`);
            hlsInstance?.recoverMediaError();
          } else if (canEscalateAfterMediaError()) {
            // Recovery is exhausted and the stream still won't decode: the
            // browser cannot play this codec, whatever isTypeSupported said.
            //
            // Escalate to a full re-encode rather than giving up. The player
            // already had this fallback (onVideoLoaded → videoWidth === 0),
            // but it only fires on a metadata event — and a rejected
            // SourceBuffer append means metadata never arrives, so the
            // designed escalation could never run for exactly the case it
            // exists for (a stream-copied HEVC source on a browser that
            // can't decode HEVC). Demote the codec claim first, or the
            // server re-encodes an HEVC source straight back to HEVC.
            const file = item?.files?.[0];
            mediaErrorEscalated = true;
            demoteCodecClaim(file?.video_codec);
            const posMs = hlsActive
              ? Math.round((videoEl.currentTime + hlsOffsetSec) * 1000)
              : (item?.view_offset_ms ?? 0);
            console.warn('[HLS] media error unrecoverable — escalating to full transcode');
            switchToTranscode(file?.resolution_h ?? 1080, posMs);
          } else {
            console.warn('[HLS] media error unrecoverable — tearing down');
            error = t('player.playbackError', { details: data.details ?? 'media error' });
            buffering = false;
            destroyHls();
            stopTranscodeSession();
          }
        } else {
          // Network or other fatal error — surface to user.
          error = t('player.playbackError', { details: data.details ?? 'unknown' });
        }
      });
    } else if (videoEl.canPlayType('application/vnd.apple.mpegURL')) {
      // Safari native HLS
      videoEl.src = playlistUrl;
      videoEl.load();
      const onMeta = () => {
        // Same full-timeline resume as the hls.js startPosition above.
        if (desiredStartSec > 0.5) videoEl.currentTime = desiredStartSec;
        if (autoPlay) videoEl.play().catch(() => {});
        videoEl.removeEventListener('loadedmetadata', onMeta);
      };
      videoEl.addEventListener('loadedmetadata', onMeta);
    } else {
      error = t('player.hlsUnsupported');
    }
    startStallWatchdog();
  }

  function destroyHls() {
    stopPictureWatch();
    stopStallWatchdog();
    if (hlsInstance) {
      hlsInstance.destroy();
      hlsInstance = null;
    }
    hlsActive = false;
    hlsOffsetSec = 0;
    hlsPtsOffset = 0;
    hlsIsRemux = false;
  }

  async function stopTranscodeSession() {
    if (transcodeSessionId && transcodeToken) {
      try {
        await transcodeApi.stop(transcodeSessionId, transcodeToken);
      } catch (e) { console.warn(e); }
      transcodeSessionId = null;
      transcodeToken = null;
    }
  }

  // ── Video events ──────────────────────────────────────────────────────────────

  // Buffering indicator — shown while the browser is waiting for data.
  let buffering = false;

  function onVideoLoaded() {
    applySpeed(speedOffered(item) ? playbackSpeed : 1);
    // videoWidth 0 here MAY mean the browser can't decode the video codec
    // (e.g. Hi10P H.264, HEVC in remux) — or, on Safari, only that no frame
    // has been decoded yet: WebKit reports 0 at loadedmetadata for an MSE
    // stream. Deciding on this one reading looped Safari through transcode
    // after transcode until the start rate limit refused (429), so watch for
    // an actual picture and escalate only on evidence (picture-check.ts).
    // Skip this check for audio-only files — they legitimately have no video track.
    // Only armed on the first decode attempt for the current session: hls.js's
    // recoverMediaError detaches/reattaches MediaSource which re-fires this
    // event before any frame has decoded.
    if (codecEscalationArmed && !switchingTranscode && videoEl.videoWidth === 0 && item?.files?.[0] && item.files[0].video_codec) {
      codecEscalationArmed = false;
      const file = item.files[0];
      stopPictureWatch();
      stopPictureWatch = watchForPicture(videoEl, (verdict) => {
        stopPictureWatch = () => {};
        if (verdict === 'no-picture' && !switchingTranscode && item?.files?.[0] === file) {
          escalateNoPicture(file);
        }
      });
      // Fall through: play() is what gets the first frame decoded.
    }
    if (videoEl.videoWidth > 0) {
      // Successful decode — disarm escalation so future re-attaches
      // (recovery, source-buffer flush) don't retrigger it.
      codecEscalationArmed = false;
    }

    if (!hlsActive) {
      if (isFinite(videoEl.duration) && videoEl.duration > 0) {
        duration = videoEl.duration;
      }
      // Resume from last saved position.
      //
      // Audiobook special case: snap back to the start of the chapter
      // that contains the saved offset, instead of dropping the user
      // mid-sentence. The saved-position scrobble lands on whatever
      // second the user paused; for movies that's correct, but for
      // narration the natural rejoin point is the chapter boundary.
      // No-op when the file has no chapter markers (most movies in
      // most homes — fine, falls through to per-second resume).
      if (!skipAutoSeek && item && item.view_offset_ms > 0) {
        let offsetSec = item.view_offset_ms / 1000;
        if (item.type === 'audiobook' && chapters.length > 0) {
          const offsetMs = item.view_offset_ms;
          // Walk chapters in order; the last chapter whose start_ms is
          // ≤ offset is the one we should rejoin at.
          let snapMs = 0;
          for (const ch of chapters) {
            if (ch.start_ms <= offsetMs) snapMs = ch.start_ms;
            else break;
          }
          offsetSec = snapMs / 1000;
        }
        if (duration - offsetSec > 30) {
          videoEl.currentTime = offsetSec;
        }
      }
      // The page's clock goes along: the next timeupdate comes when the seek is
      // done, and until then this title would seem to be at 0:00.
      if (!skipAutoSeek && !seeking) currentTime = videoEl.currentTime;
      skipAutoSeek = false;
    }
    if (keepPaused) {
      keepPaused = false;
      buffering = false; // no `playing` will come to clear it
      return;
    }
    videoEl.play().catch(() => {});
  }

  /** escalateNoPicture moves off a pipeline that produced no picture: a failed
   *  direct play tries a remux, anything else a full re-encode — at most once
   *  per item (the same budget the media-error path spends), so a stream that
   *  won't show a picture even as H.264 ends at an error, not in a loop of
   *  new sessions. */
  function escalateNoPicture(file: ItemFile) {
    const posMs = hlsActive
      ? Math.round((videoEl.currentTime + hlsOffsetSec) * 1000)
      : videoEl.currentTime > 0
        ? Math.round(videoEl.currentTime * 1000)
        : (item && item.view_offset_ms > 0 ? item.view_offset_ms : 0);
    if (!hlsActive && canRemuxVideo(file)) {
      // Direct play failed — try remux first. No demotion yet: a failed
      // progressive <src> play is at least as likely a CONTAINER problem
      // (browser can't demux Matroska) as a codec one, and the remux
      // resolves exactly that.
      void switchToTranscode(0, posMs, true);
      return;
    }
    // A failed direct play may always try one re-encode; a failed HLS stream
    // only when a re-encode could change what the browser is handed
    // (canEscalateAfterMediaError: a remux, or an HEVC/AV1 source).
    if (hlsActive ? !canEscalateAfterMediaError() : mediaErrorEscalated) {
      console.warn('[capability] no picture and no re-encode left to try — giving up');
      error = t('player.cannotDisplay');
      buffering = false;
      destroyHls();
      void stopTranscodeSession();
      return;
    }
    // Remux also failed (hlsIsRemux) or no remux option — full transcode.
    // When the failed stream came through HLS, MSE accepted the bytes and
    // the decoder produced zero frames: that's the codec claim disproven,
    // same as a rejected append. Demote it, or the server's
    // source-preservation re-encodes an HEVC source straight back to the
    // codec that just produced no pictures.
    mediaErrorEscalated = true;
    if (hlsActive) demoteCodecClaim(file.video_codec);
    void switchToTranscode(file.resolution_h ?? 1080, posMs);
  }

  // One transcode retry per item for a direct play that failed on the
  // local-fallback path (no server verdict). The server refuses a direct
  // /media/stream request for a video it would convert for this user (quality
  // profile, remote bitrate cap, damaged file) with 409 TRANSCODE_REQUIRED —
  // the <video> element only sees a failed load, never reaches
  // loadedmetadata, so onVideoLoaded's escalation can't catch it and the
  // player sat on a black frame. The transcode start applies the same rules
  // (and answers FILE_DAMAGED for a damaged file, which flips to its panel).
  let directPlayRetried = false;
  function onVideoError() {
    if (directPlayRetried || hlsActive || switchingTranscode || playingOptimized) return;
    if (blocked || adminStopMessage || streamLimitMessage || handedOffTo) return; // torn down on purpose
    const file = item?.files?.[0];
    // Only a direct play of the source (hls.js attaches a blob: URL). Audio-
    // only plays through the same element and never transcodes here; with a
    // server verdict in hand the direct play was the server's call.
    if (!item || !file?.video_codec || videoEl.getAttribute('src') !== assetUrl(file.stream_url)) return;
    if (serverDecisionFor(file) !== null) return;
    directPlayRetried = true;
    const posMs = videoEl.currentTime > 0
      ? Math.round(videoEl.currentTime * 1000)
      : (item.view_offset_ms > 0 ? item.view_offset_ms : 0);
    console.warn(`[capability] direct play failed (media error ${videoEl.error?.code ?? '?'}), retrying via transcode`);
    void switchToTranscode(file.resolution_h ?? 1080, posMs);
  }

  function onWaiting()  { buffering = true; }
  function onPlaying()  {
    buffering = false;
    // Refill the media-error budget only after a QUIET stretch of playback.
    // A `playing` during an error storm proves nothing — recoverMediaError
    // decodes a frame or two before the next failed append — so refilling on
    // every one of them let a broken stream churn forever without ever
    // reaching the escalation. Sustained playback is the real signal.
    if (mediaErrorRecoveries > 0 && Date.now() - lastMediaErrorAt > mediaErrorQuietMs) {
      mediaErrorRecoveries = 0;
    }
    // Capture PTS offset on the FIRST play of an HLS session only. If
    // videoEl.currentTime is well above 0 but hlsOffsetSec is 0 (started from
    // the beginning), the source has shifted MPEG-TS timestamps; subtract it
    // from subtitle matching. The pending latch matters: this used to re-fire
    // on any resume while hlsPtsOffset was still 0, so pausing at 40:00 and
    // resuming turned 40:00 into the "container shift" and desynced every
    // subtitle from then on.
    if (hlsPtsCapturePending) {
      hlsPtsCapturePending = false;
      if (hlsActive && hlsOffsetSec === 0 && videoEl.currentTime > 0.5) {
        hlsPtsOffset = videoEl.currentTime;
      }
    }
  }

  function onTimeUpdate() {
    if (!seeking && restartHoldSec === null) currentTime = videoEl.currentTime + hlsOffsetSec;
    if (videoEl.buffered.length > 0 && duration > 0) {
      buffered = Math.min(1, (videoEl.buffered.end(videoEl.buffered.length - 1) + hlsOffsetSec) / duration);
    }
    // Direct play only: keep duration in sync with the video element.
    // In HLS mode, duration is fixed from item.duration_ms (set in attachHls).
    if (!hlsActive && isFinite(videoEl.duration) && videoEl.duration > 0) {
      duration = videoEl.duration;
    }
    // Update active subtitle cues. Subtract PTS offset (container timestamp shift)
    // and add subtitle delay (user adjustment for poorly synced source subs).
    if (allCues.length > 0) {
      const t = currentTime - hlsPtsOffset - subtitleDelay;
      activeCues = allCues.filter(c => t >= c.start && t <= c.end);
    } else if (activeCues.length > 0) {
      activeCues = [];
    }
  }

  function onPlay()  { paused = false; ended = false; startProgressTimer(); }
  function onPause() { paused = true; stopProgressTimer(); saveProgress('paused'); }
  function onEnded() { ended = true; paused = true; stopProgressTimer(); saveProgress('stopped'); stopTranscodeSession(); }

  function startProgressTimer() {
    stopProgressTimer();
    progressTimer = setInterval(() => saveProgress('playing'), 5000);
  }
  function stopProgressTimer() {
    if (progressTimer) { clearInterval(progressTimer); progressTimer = null; }
  }
  function clearTimers() {
    stopProgressTimer();
    stopStallWatchdog();
    if (hideTimer) { clearTimeout(hideTimer); hideTimer = null; }
  }

  // ── Stall watchdog (see state declarations near the top of <script>) ──────
  function startStallWatchdog() {
    stopStallWatchdog();
    stallLastCt = videoEl ? videoEl.currentTime : 0;
    stallProgressed = false;
    stallSinceMs = 0;
    stallWatchdog = setInterval(checkStall, 3000);
  }
  function stopStallWatchdog() {
    if (stallWatchdog) { clearInterval(stallWatchdog); stallWatchdog = null; }
  }
  function checkStall() {
    // Only watch a playing HLS-transcode that isn't mid-switch.
    if (!hlsActive || !transcodeSessionId || switchingTranscode) { stallSinceMs = 0; return; }
    if (!videoEl || videoEl.paused || videoEl.seeking || videoEl.ended) { stallSinceMs = 0; return; }
    const ct = videoEl.currentTime;
    if (ct > stallLastCt + 0.25) {        // progressing normally
      stallLastCt = ct;
      stallProgressed = true;
      stallSinceMs = 0;
      return;
    }
    // Not advancing. Ignore until playback has actually started — cold-start
    // seg-0 buffering legitimately sits at 0 with no HLS error.
    if (!stallProgressed) return;
    const now = Date.now();
    if (stallSinceMs === 0) { stallSinceMs = now; return; }    // start the clock
    if (now - stallSinceMs < STALL_RESTART_MS) return;         // not stalled long enough
    if (now - stallLastRestartMs < STALL_COOLDOWN_MS) return;  // recently restarted; back off
    // BOUNDED. A healthy stall (idle-reaped session) is fixed by one restart;
    // a stream that stalls again and again is unplayable at the source — the
    // observed case is a damaged file whose bitstream no decoder can read
    // past the first seconds, where every restarted session drains and stalls
    // identically. Without a bound this loop churned server sessions forever
    // with the user staring at a spinner; surface a real error instead.
    if (stallRestarts >= maxStallRestarts) {
      console.warn('[HLS] repeated stalls — giving up after', stallRestarts, 'restarts');
      error = t('player.stalling');
      buffering = false;
      destroyHls();
      stopTranscodeSession();
      stopStallWatchdog();
      return;
    }
    // Genuine stall: the transcode session died (idle-reaped, etc.) and the
    // buffer drained. Restart the transcode at the current content position.
    stallRestarts++;
    stallLastRestartMs = now;
    stallSinceMs = 0;
    const posMs = Math.round((ct + hlsOffsetSec) * 1000);
    console.warn('[HLS] playback stalled — restarting transcode at', posMs, 'ms');
    switchToTranscode(selectedQuality.height, posMs, hlsIsRemux);
  }

  // The positions this device most recently published, so the cross-device
  // sync subscriber can ignore the SSE echo of its own progress events.
  // Without this, every saveProgress would round-trip back as a sync event
  // and re-set the same position. Several, not just the last: a pause right
  // after a 'playing' beat reports again before that beat's echo is back,
  // and comparing the echo with the pause position alone read it as another
  // device and sought the paused player back to the beat. Echoes arrive
  // within a round trip, so a report older than SELF_ECHO_WINDOW_MS no
  // longer hides another device's position near it.
  let selfReports: { positionMs: number; at: number }[] = [];
  const SELF_ECHO_WINDOW_MS = 10_000;

  // The live playback mode for analytics — reflects what is actually
  // happening right now (quality switches and stall fallbacks can move a
  // direct-play start into a transcode session mid-watch), not the server's
  // initial decision verdict.
  function activeDecision(): 'directPlay' | 'remux' | 'transcode' {
    if (transcodeSessionId) return hlsIsRemux ? 'remux' : 'transcode';
    return 'directPlay';
  }

  async function saveProgress(state: 'playing' | 'paused' | 'stopped') {
    // While casting, the cast controller reports (as the Chromecast).
    if (castCtl) return;
    if (!item || !videoEl || duration === 0) return;
    const positionMs = Math.floor(currentTime * 1000);
    const now = Date.now();
    selfReports = [{ positionMs, at: now }, ...selfReports.filter((r) => now - r.at < SELF_ECHO_WINDOW_MS)];
    try {
      await itemApi.progress(item.id, positionMs, Math.floor(duration * 1000), state, activeDecision());
    } catch (e) {
      // A daily cap reached (or the allowed-hours window closing) mid-
      // session surfaces here as a 403 on the `playing` heartbeat —
      // stop playback and show the block message.
      if (e instanceof ApiRequestError && e.code === 'PARENTAL_LIMIT') {
        handleParentalBlock(e.message);
        return;
      }
      // An admin stopped this stream and the SSE event didn't reach us.
      if (e instanceof ApiRequestError && e.code === PLAYBACK_STOPPED_CODE) {
        handleAdminStop(e.message);
        return;
      }
      console.warn(e);
    }
  }

  function togglePlay() {
    if (castCtl) {
      castCtl.togglePlay();
      return;
    }
    if (!videoEl) return;
    if (videoEl.paused) videoEl.play().catch(() => {});
    else videoEl.pause();
  }

  function onKeyDown(e: KeyboardEvent) {
    // Keys typed into a field (the subtitle search, the playlist picker's
    // name) are text, not player shortcuts.
    const target = e.target as HTMLElement | null;
    if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT' || target.isContentEditable)) return;
    // Photo viewer keys
    if (isPhoto) {
      if (e.key === 'ArrowRight' && nextPhoto) { e.preventDefault(); goto(`/watch/${nextPhoto.id}`); }
      if (e.key === 'ArrowLeft' && prevPhoto) { e.preventDefault(); goto(`/watch/${prevPhoto.id}`); }
      if (e.key === 'Escape') { e.preventDefault(); goBackToLibrary(); }
      return;
    }
    if (!videoEl) return;
    // Close menus on Escape
    if (e.key === 'Escape') { showQualityMenu = false; showVersionMenu = false; showSubtitleMenu = false; showAudioMenu = false; showSleepTimerMenu = false; showSpeedMenu = false; return; }
    switch (e.key) {
      case ' ':
      case 'k':
        e.preventDefault();
        togglePlay();
        break;
      case 'ArrowRight':
        e.preventDefault();
        seekToContentTime(currentTime + 10);
        break;
      case 'ArrowLeft':
        e.preventDefault();
        seekToContentTime(currentTime - 10);
        break;
      case 'ArrowUp':
        e.preventDefault();
        videoEl.volume = Math.min(videoEl.volume + 0.1, 1);
        volume = videoEl.volume;
        break;
      case 'ArrowDown':
        e.preventDefault();
        videoEl.volume = Math.max(videoEl.volume - 0.1, 0);
        volume = videoEl.volume;
        break;
      case 'f':
        e.preventDefault();
        toggleFullscreen();
        break;
      case 'm':
        e.preventDefault();
        videoEl.muted = !videoEl.muted;
        muted = videoEl.muted;
        break;
      case 's':
      case 'S':
        // Skip-intro / skip-credits shortcut. Plex / Netflix users
        // expect 'S' to skip while inside a marker region — fires the
        // same seek the visible button does, no-op otherwise.
        if (currentMarker) {
          e.preventDefault();
          skipMarker();
        } else if (currentCommercial) {
          e.preventDefault();
          skipCommercial();
        }
        break;
    }
  }

  function getSeekFraction(e: MouseEvent | TouchEvent): number {
    const rect = seekBarEl.getBoundingClientRect();
    const clientX = 'touches' in e ? e.touches[0].clientX : e.clientX;
    return Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
  }

  // ── Trickplay hover preview ───────────────────────────────────────────────
  // parseTrickplayVTT turns a WebVTT trickplay index into cue objects. Payload
  // lines look like "sprite_000.jpg#xywh=0,0,320,180". Sprite URLs flow
  // through assetUrl so the cross-origin Tauri client gets the bearer
  // appended as `?token=` — CSS background-image can't carry an
  // Authorization header.
  function parseTrickplayVTT(text: string, baseURL: string): TrickplayCue[] {
    const cues: TrickplayCue[] = [];
    const lines = text.split(/\r?\n/);
    for (let i = 0; i < lines.length; i++) {
      const arrow = lines[i].indexOf('-->');
      if (arrow < 0) continue;
      const start = parseVTTTime(lines[i].slice(0, arrow).trim());
      const end = parseVTTTime(lines[i].slice(arrow + 3).trim());
      const payload = (lines[i + 1] ?? '').trim();
      const hash = payload.indexOf('#xywh=');
      if (start < 0 || end < 0 || hash < 0) continue;
      const file = payload.slice(0, hash);
      const coords = payload.slice(hash + 6).split(',').map(n => parseInt(n, 10));
      if (coords.length < 4 || coords.some(Number.isNaN)) continue;
      cues.push({
        start,
        end,
        url: assetUrl(baseURL + file),
        x: coords[0],
        y: coords[1],
        w: coords[2],
        h: coords[3],
      });
    }
    return cues;
  }

  // parseVTTTime accepts HH:MM:SS.mmm or MM:SS.mmm. Returns -1 on bad input.
  function parseVTTTime(s: string): number {
    const m = s.match(/^(?:(\d+):)?(\d+):(\d+)(?:\.(\d+))?$/);
    if (!m) return -1;
    const h = m[1] ? parseInt(m[1], 10) : 0;
    const mi = parseInt(m[2], 10);
    const se = parseInt(m[3], 10);
    const ms = m[4] ? parseInt(m[4].padEnd(3, '0').slice(0, 3), 10) : 0;
    return h * 3600 + mi * 60 + se + ms / 1000;
  }

  async function loadTrickplay(itemId: string) {
    trickplayCues = [];
    trickplayBaseURL = `/trickplay/${itemId}/`;
    try {
      // Probe the status endpoint first so we don't 404 the static
      // /trickplay/{id}/index.vtt path on items that simply haven't
      // had thumbnails generated yet. Otherwise every videos-without-
      // trickplay session prints a console error and CSP-noise on the
      // beta deployment, even though the player handles the miss
      // gracefully — see the live console report on adf2810d.
      const status = await itemApi.trickplayStatus(itemId);
      if (status?.status !== 'done') return;

      // index.vtt rides through assetUrl: same-origin browser falls
      // back to the cookie, Tauri cross-origin gets `?token=` so the
      // RequiredAllowQueryToken middleware lets the static file serve
      // through.
      const r = await fetchHere(assetUrl(trickplayBaseURL + 'index.vtt'));
      if (!r.ok) return;
      const text = await r.text();
      trickplayCues = parseTrickplayVTT(text, trickplayBaseURL);
    } catch {
      // Trickplay is optional — silent failure keeps the player working.
    }
  }

  // findTrickplayCue does a linear scan. Cue lists are short (100s of entries
  // for a 2h movie at 10s intervals); a binary search isn't worth the code.
  function findTrickplayCue(t: number): TrickplayCue | null {
    for (const c of trickplayCues) {
      if (t >= c.start && t < c.end) return c;
    }
    return null;
  }

  function onSeekHoverMove(e: MouseEvent) {
    if (!seekBarEl || !duration) return;
    const rect = seekBarEl.getBoundingClientRect();
    hoverX = Math.max(0, Math.min(rect.width, e.clientX - rect.left));
    hoverTime = (hoverX / rect.width) * duration;
    hoverVisible = true;
  }

  function onSeekHoverLeave() {
    hoverVisible = false;
  }

  function formatHoverTime(t: number): string {
    if (!isFinite(t) || t < 0) return '0:00';
    const h = Math.floor(t / 3600);
    const m = Math.floor((t % 3600) / 60);
    const s = Math.floor(t % 60);
    return h > 0
      ? `${h}:${m.toString().padStart(2, '0')}:${s.toString().padStart(2, '0')}`
      : `${m}:${s.toString().padStart(2, '0')}`;
  }

  $: hoverCue = hoverVisible ? findTrickplayCue(hoverTime) : null;

  function onSeekMouseDown(e: MouseEvent) {
    seeking = true;
    currentTime = getSeekFraction(e) * duration; // preview in content time
    window.addEventListener('mousemove', onSeekMouseMove);
    window.addEventListener('mouseup', onSeekMouseUp);
  }
  function onSeekMouseMove(e: MouseEvent) {
    if (!seeking) return;
    currentTime = getSeekFraction(e) * duration;
  }
  function onSeekMouseUp(e: MouseEvent) {
    if (!seeking) return;
    seeking = false;
    const targetSec = getSeekFraction(e) * duration;
    window.removeEventListener('mousemove', onSeekMouseMove);
    window.removeEventListener('mouseup', onSeekMouseUp);
    seekToContentTime(targetSec);
    saveProgress(videoEl.paused ? 'paused' : 'playing');
  }

  // Touch-specific seek bar handlers — prevent the overlay's swipe-gesture
  // system from hijacking drags that start on the seek bar.
  function onSeekTouchStart(e: TouchEvent) {
    e.stopPropagation();
    seeking = true;
    currentTime = getSeekFraction(e) * duration;
  }
  function onSeekTouchMove(e: TouchEvent) {
    if (!seeking) return;
    e.stopPropagation();
    e.preventDefault();
    currentTime = getSeekFraction(e) * duration;
  }
  function onSeekTouchEnd(e: TouchEvent) {
    if (!seeking) return;
    e.stopPropagation();
    seeking = false;
    const rect = seekBarEl.getBoundingClientRect();
    const clientX = e.changedTouches[0].clientX;
    const frac = Math.max(0, Math.min(1, (clientX - rect.left) / rect.width));
    seekToContentTime(frac * duration);
    saveProgress(videoEl.paused ? 'paused' : 'playing');
  }

  // Seek to an absolute content position (seconds).
  // In HLS mode, restarts the transcode session if the target is outside
  // the current stream window; otherwise seeks within the stream directly.
  //
  // Stream window sizing: the transcoded playlist grows as FFmpeg produces
  // segments, but we never emit #EXT-X-ENDLIST until encoding finishes,
  // so videoEl.duration reports Infinity for the whole session. The
  // browser's seekable.end() then only reflects HLS.js's forward buffer
  // (capped at ~30s by our config), NOT the full playlist FFmpeg has
  // already produced. That made every forward scrub past the buffer
  // tail trigger a full transcode restart — users felt this as "the
  // scrubber doesn't work" because the 3-5s of black screen on each
  // session restart masked the seek.
  //
  // Fix: read the playlist-known duration out of HLS.js directly. Every
  // fragment FFmpeg has produced is in hls.levels[i].details.fragments,
  // with accurate start + duration values. Summing those gives the real
  // seekable upper bound, which grows in lock-step with FFmpeg. We only
  // restart the session when the target is beyond what FFmpeg has
  // actually encoded.
  function seekToContentTime(targetSec: number) {
    targetSec = Math.max(0, Math.min(targetSec, duration));
    if (castCtl) {
      // The receiver seeks, or a new cast session starts there.
      void castCtl.seek(targetSec);
      return;
    }
    if (!hlsActive) {
      videoEl.currentTime = targetSec;
      return;
    }

    const streamDur = hlsPlaylistDurationSec();
    const streamEnd = hlsOffsetSec + streamDur;
    const streamTime = targetSec - hlsOffsetSec;
    if (targetSec >= hlsOffsetSec && targetSec <= streamEnd && streamTime >= 0) {
      videoEl.currentTime = streamTime;
    } else {
      // Outside the current HLS window — restart transcode at new position.
      // Preserve remux mode if we were in it (videoCopy).
      switchToTranscode(selectedQuality.height, Math.floor(targetSec * 1000), hlsIsRemux);
    }
  }

  // hlsPlaylistDurationSec returns how far into the stream the player
  // can actually seek without outrunning ffmpeg — read out of the
  // parsed HLS playlist (every fragment ffmpeg has produced is in
  // hls.levels[i].details.fragments).
  function hlsPlaylistDurationSec(): number {
    const level = hlsInstance?.levels?.[hlsInstance.currentLevel];
    const frags = level?.details?.fragments;
    if (frags && frags.length > 0) {
      const last = frags[frags.length - 1];
      return last.start + last.duration;
    }
    if (isFinite(videoEl.duration) && videoEl.duration > 0) return videoEl.duration;
    if (videoEl.seekable?.length) return videoEl.seekable.end(videoEl.seekable.length - 1);
    if (videoEl.buffered?.length) return videoEl.buffered.end(videoEl.buffered.length - 1);
    return 0;
  }

  function onVolumeChange(e: Event) {
    volume = (e.target as HTMLInputElement).valueAsNumber;
    videoEl.volume = volume;
    if (volume > 0) videoEl.muted = false;
    muted = videoEl.muted;
  }

  async function toggleFullscreen() {
    if (!document.fullscreenElement) {
      await (containerEl.requestFullscreen || (containerEl as any).webkitRequestFullscreen)?.call(containerEl).catch(() => {});
      fullscreen = true;
      // Lock to landscape on mobile.
      try { await (screen.orientation as any)?.lock?.('landscape'); } catch {}
    } else {
      await (document.exitFullscreen || (document as any).webkitExitFullscreen)?.call(document).catch(() => {});
      fullscreen = false;
      try { screen.orientation?.unlock?.(); } catch {}
    }
  }

  function onFullscreenChange() { fullscreen = !!(document.fullscreenElement || (document as any).webkitFullscreenElement); }

  function resetHideTimer() {
    showControls = true;
    if (hideTimer) clearTimeout(hideTimer);
    if (!paused) {
      hideTimer = setTimeout(() => {
        if (!showQualityMenu && !showAudioMenu && !showSpeedMenu) showControls = false;
      }, 3000);
    }
  }

  function onMouseMove() { resetHideTimer(); }
  function onMouseLeave() {
    if (!paused && hideTimer) clearTimeout(hideTimer);
    if (!paused && !showQualityMenu && !showSubtitleMenu && !showAudioMenu && !showSpeedMenu) showControls = false;
  }

  function fmtTime(sec: number): string {
    if (!isFinite(sec)) return '0:00';
    const h = Math.floor(sec / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = Math.floor(sec % 60);
    if (h > 0) return `${h}:${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`;
    return `${m}:${String(s).padStart(2, '0')}`;
  }

  function goBack() {
    saveProgress('stopped');
    // For an episode the show id lives at grandparent_id (episode → season
    // → show). Jump straight to the show page so the back arrow doesn't
    // bounce to the previously-played episode via history.back().
    if (item?.type === 'episode' && item.grandparent_id) {
      goto(`/watch/${item.grandparent_id}`);
      return;
    }
    history.back();
  }

  function goBackToLibrary() {
    if (item?.library_id) {
      goto(`/libraries/${item.library_id}`);
    } else {
      history.back();
    }
  }

  // Back button on the show/movie detail page. history.back() is wrong here:
  // the player exits by navigating to the show page (see goBack), so a raw
  // back would bounce straight into the episode just watched. A season sits
  // under its show, so step up to it; everything else returns to the home
  // screen.
  function detailBack() {
    if (item?.type === 'season' && item.parent_id) {
      goto(`/watch/${item.parent_id}`);
      return;
    }
    goto('/');
  }

  // ── Mobile touch gestures ──────────────────────────────────────────────────
  let isMobile = false;
  let touchStartX = 0;
  let touchStartY = 0;
  let touchStartTime = 0;
  let touchGesture: 'none' | 'seek' | 'volume' | 'brightness' | 'swipe-down' = 'none';
  let gestureLabel = '';
  let showGestureLabel = false;
  // Double-tap state
  let lastTapTime = 0;
  let lastTapX = 0;
  let rippleX = 0;
  let rippleY = 0;
  let rippleSide: 'left' | 'right' | '' = '';
  let showRipple = false;
  let rippleTimeout: ReturnType<typeof setTimeout> | null = null;
  // Bottom sheet state (mobile menus)
  let showBottomSheet: 'quality' | 'subtitle' | 'audio' | 'speed' | '' = '';
  // Brightness overlay
  let brightnessLevel = 1;

  $: if (typeof window !== 'undefined') {
    isMobile = window.matchMedia('(max-width: 768px), (pointer: coarse)').matches;
  }

  function onTouchStart(e: TouchEvent) {
    if (!videoEl || isDetailView || isPhoto) return;
    const t = e.touches[0];
    touchStartX = t.clientX;
    touchStartY = t.clientY;
    touchStartTime = Date.now();
    touchGesture = 'none';
  }

  function onTouchMove(e: TouchEvent) {
    if (!videoEl || touchGesture === 'none' && !e.touches.length) return;
    const touch = e.touches[0];
    const dx = touch.clientX - touchStartX;
    const dy = touch.clientY - touchStartY;
    const absDx = Math.abs(dx);
    const absDy = Math.abs(dy);

    // Determine gesture direction if not yet locked in.
    if (touchGesture === 'none') {
      if (absDx < 10 && absDy < 10) return; // dead zone
      if (absDx > absDy) {
        touchGesture = 'seek';
      } else if (dy > 0 && absDy > absDx * 2) {
        touchGesture = 'swipe-down';
      } else {
        // Vertical gesture: left half = brightness, right half = volume
        const w = containerEl?.clientWidth ?? window.innerWidth;
        touchGesture = touchStartX < w / 2 ? 'brightness' : 'volume';
      }
    }

    e.preventDefault();

    if (touchGesture === 'seek') {
      const seekDelta = dx / 3; // ~3px per second
      const target = Math.max(0, Math.min(duration, currentTime + seekDelta));
      gestureLabel = `${seekDelta >= 0 ? '+' : ''}${Math.round(seekDelta)}s`;
      showGestureLabel = true;
    } else if (touchGesture === 'volume') {
      const volDelta = -dy / 200;
      const newVol = Math.max(0, Math.min(1, volume + volDelta));
      videoEl.volume = newVol;
      volume = newVol;
      if (volume > 0) { videoEl.muted = false; muted = false; }
      gestureLabel = t('player.gesture.volume', { percent: Math.round(volume * 100) });
      showGestureLabel = true;
      // Reset touch origin for continuous adjustment.
      touchStartY = touch.clientY;
    } else if (touchGesture === 'brightness') {
      const brDelta = -dy / 200;
      brightnessLevel = Math.max(0.2, Math.min(1, brightnessLevel + brDelta));
      gestureLabel = t('player.gesture.brightness', { percent: Math.round(brightnessLevel * 100) });
      showGestureLabel = true;
      touchStartY = touch.clientY;
    }
  }

  function onTouchEnd(e: TouchEvent) {
    if (!videoEl || isDetailView || isPhoto) return;
    const now = Date.now();
    const elapsed = now - touchStartTime;

    if (touchGesture === 'seek') {
      // Apply final seek position.
      const t = e.changedTouches[0];
      const dx = t.clientX - touchStartX;
      const seekDelta = dx / 3;
      seekToContentTime(currentTime + seekDelta);
    } else if (touchGesture === 'swipe-down') {
      const t = e.changedTouches[0];
      const dy = t.clientY - touchStartY;
      if (dy > 100) {
        // Swipe down = dismiss player
        goBack();
        showGestureLabel = false;
        touchGesture = 'none';
        return;
      }
    } else if (touchGesture === 'none' && elapsed < 300) {
      // Tap — check for double-tap.
      const t = e.changedTouches[0];
      const timeSinceLastTap = now - lastTapTime;
      const distFromLastTap = Math.abs(t.clientX - lastTapX);

      if (timeSinceLastTap < 350 && distFromLastTap < 80) {
        // Double-tap detected
        const w = containerEl?.clientWidth ?? window.innerWidth;
        const third = w / 3;
        rippleX = t.clientX;
        rippleY = t.clientY;

        if (t.clientX < third) {
          seekToContentTime(currentTime - 10);
          rippleSide = 'left';
          triggerRipple();
        } else if (t.clientX > w - third) {
          seekToContentTime(currentTime + 10);
          rippleSide = 'right';
          triggerRipple();
        } else {
          // Center double-tap = toggle play.
          togglePlay();
        }
        lastTapTime = 0;
      } else {
        lastTapTime = now;
        lastTapX = t.clientX;
        // Single tap — toggle controls after a short delay.
        setTimeout(() => {
          if (Date.now() - lastTapTime >= 300 && lastTapTime === now) {
            resetHideTimer();
          }
        }, 310);
      }
    }

    showGestureLabel = false;
    touchGesture = 'none';
  }

  function triggerRipple() {
    showRipple = true;
    if (rippleTimeout) clearTimeout(rippleTimeout);
    rippleTimeout = setTimeout(() => { showRipple = false; rippleSide = ''; }, 500);
  }

  // Open bottom sheet on mobile instead of popup menus.
  function openMobileMenu(menu: 'quality' | 'subtitle' | 'audio' | 'speed') {
    showBottomSheet = menu;
    showSpeedMenu = false;
    showQualityMenu = false;
    showSubtitleMenu = false;
    showAudioMenu = false;
  }

  // Both belong to this browser's own player: hidden while casting.
  $: canNightMode = nightModeOffered(item) && !castCtl;
  $: canSpeed = speedOffered(item) && !castCtl;
  $: if (showQualityMenu || showVersionMenu || showSubtitleMenu || showAudioMenu || showChapterMenu || showSleepTimerMenu) showSpeedMenu = false;

  $: progress = duration > 0 ? currentTime / duration : 0;
  $: showNextEpisodePrompt = nextEpisode != null && duration > 0 && (ended || duration - currentTime < 60);
  $: if (showNextEpisodePrompt && !autoplayTimer && !autoplayCancelled) startAutoplayCountdown();
  $: if (!showNextEpisodePrompt) cancelAutoplay();
  $: streamURL = item?.files?.[0]?.stream_url ?? '';
</script>

<svelte:head><title>{item?.title ?? $i18n('player.watch')} — OnScreen</title></svelte:head>

<!-- svelte-ignore avoid-is -->
<svelte:window on:keydown={onKeyDown} on:pagehide={onPageHide} on:fullscreenchange={onFullscreenChange} on:click={() => { showQualityMenu = false; showVersionMenu = false; showSubtitleMenu = false; showAudioMenu = false; showChapterMenu = false; showSleepTimerMenu = false; showSpeedMenu = false; }} />

{#if isPhoto && item}
<!-- Photo viewer -->
<!-- svelte-ignore a11y-no-static-element-interactions -->
<div class="photo-viewer" on:wheel={onPhotoWheel} on:mousedown={onPhotoPanStart} on:mousemove={onPhotoPanMove} on:mouseup={onPhotoPanEnd} on:mouseleave={onPhotoPanEnd}>
  {#if loading}
    <div class="center-msg"><div class="spinner"></div></div>
  {:else if error}
    <div class="center-msg">
      <p class="err-text">{error}</p>
      <button class="back-btn" on:click={goBackToLibrary}>← {$i18n('common.back')}</button>
    </div>
  {:else}
    <img
      class="photo-image"
      src={assetUrl(`/artwork/${encodeURI(item.poster_path ?? '')}?v=${item.updated_at}`)}
      alt={item.title}
      draggable="false"
      style="transform: scale({photoZoom}) translate({photoPanX / photoZoom}px, {photoPanY / photoZoom}px);"
    />
    <div class="photo-toolbar">
      <button class="photo-btn" on:click={goBackToLibrary} title={$i18n('player.photo.close')}>
        <svg viewBox="0 0 24 24" fill="currentColor" width="24" height="24"><path d="M19 6.41L17.59 5 12 10.59 6.41 5 5 6.41 10.59 12 5 17.59 6.41 19 12 13.41 17.59 19 19 17.59 13.41 12z"/></svg>
      </button>
      <span class="photo-title">{item.title}</span>
      <button class="photo-btn" on:click={resetPhotoZoom} title={$i18n('player.photo.resetZoom')}>
        <svg viewBox="0 0 24 24" fill="currentColor" width="20" height="20"><path d="M15.5 14h-.79l-.28-.27a6.5 6.5 0 0 0 1.48-5.34c-.47-2.78-2.79-5-5.59-5.34a6.505 6.505 0 0 0-7.27 7.27c.34 2.8 2.56 5.12 5.34 5.59a6.5 6.5 0 0 0 5.34-1.48l.27.28v.79l4.26 4.25a1 1 0 0 0 1.41-1.41L15.5 14zm-6 0C7.01 14 5 11.99 5 9.5S7.01 5 9.5 5 14 7.01 14 9.5 11.99 14 9.5 14z"/></svg>
        {Math.round(photoZoom * 100)}%
      </button>
      <button class="photo-btn" on:click={() => { photoZoom = Math.min(5, photoZoom + 0.25); }} title={$i18n('player.photo.zoomIn')}>+</button>
      <button class="photo-btn" on:click={() => { photoZoom = Math.max(0.5, photoZoom - 0.25); if (photoZoom <= 1) { photoPanX = 0; photoPanY = 0; } }} title={$i18n('player.photo.zoomOut')}>−</button>
      {#if photoSiblings.length > 1}
        <span class="photo-counter">{photoIndex + 1} / {photoSiblings.length}</span>
      {/if}
    </div>
    {#if prevPhoto}
      <button class="photo-nav photo-nav-left" on:click={() => goto(`/watch/${prevPhoto.id}`)} title={$i18n('player.photo.previous')}>
        <svg viewBox="0 0 24 24" fill="currentColor" width="32" height="32"><path d="M15.41 7.41L14 6l-6 6 6 6 1.41-1.41L10.83 12z"/></svg>
      </button>
    {/if}
    {#if nextPhoto}
      <button class="photo-nav photo-nav-right" on:click={() => goto(`/watch/${nextPhoto.id}`)} title={$i18n('player.photo.next')}>
        <svg viewBox="0 0 24 24" fill="currentColor" width="32" height="32"><path d="M10 6L8.59 7.41 13.17 12l-4.58 4.59L10 18l6-6z"/></svg>
      </button>
    {/if}
  {/if}
</div>
{:else if !isDetailView}
<!-- svelte-ignore a11y-no-static-element-interactions -->
<div
  class="player-container"
  class:hide-cursor={!showControls && !paused}
  bind:this={containerEl}
  on:mousemove={onMouseMove}
  on:mouseleave={onMouseLeave}
  on:touchstart={onTouchStart}
  on:touchmove={onTouchMove}
  on:touchend={onTouchEnd}
  style={brightnessLevel < 1 ? `filter: brightness(${brightnessLevel})` : ''}
  role="region"
  aria-label={$i18n('player.videoPlayer')}
>
  {#if loading}
    <div class="center-msg">
      <div class="spinner"></div>
    </div>
  {:else if blocked}
    <div class="center-msg">
      <svg class="blocked-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" width="44" height="44">
        <rect x="3" y="11" width="18" height="11" rx="2" ry="2"/>
        <path d="M7 11V7a5 5 0 0 1 10 0v4"/>
      </svg>
      <p class="blocked-title">{$i18n('player.blocked.watchLimit')}</p>
      <p class="blocked-text">{blockedMessage}</p>
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {:else if adminStopMessage}
    <div class="center-msg" role="alert">
      <svg class="blocked-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" width="44" height="44">
        <circle cx="12" cy="12" r="9"/>
        <rect x="9" y="9" width="6" height="6" rx="1"/>
      </svg>
      <p class="blocked-title">{$i18n('player.blocked.stopped')}</p>
      <p class="blocked-text">{adminStopMessage}</p>
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {:else if handedOffTo}
    <div class="center-msg" role="status">
      <svg class="blocked-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" width="44" height="44">
        <rect x="2" y="4" width="20" height="13" rx="2"/>
        <path d="M8 21h8M12 17v4"/>
      </svg>
      <p class="blocked-title">{$i18n('player.playingOn', { name: handedOffTo })}</p>
      <p class="blocked-text">{$i18n('player.blocked.handedOff', { name: handedOffTo })}</p>
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {:else if streamLimitMessage}
    <div class="center-msg" role="alert">
      <svg class="blocked-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" width="44" height="44">
        <rect x="2" y="4" width="20" height="13" rx="2"/>
        <path d="M8 21h8M12 17v4"/>
      </svg>
      <p class="blocked-title">{$i18n('player.blocked.tooManyStreams')}</p>
      <p class="blocked-text">{streamLimitMessage}</p>
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {:else if fileDamaged}
    <div class="center-msg">
      <svg class="blocked-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" width="44" height="44">
        <path d="M12 3l10 18H2L12 3z"/>
        <path d="M12 10v5"/>
        <path d="M12 18.5v.01"/>
      </svg>
      <p class="blocked-title">{$i18n('player.blocked.damagedTitle')}</p>
      <p class="blocked-text">{$i18n('player.blocked.damagedText')}</p>
      {#if sourceFile?.integrity_detail}
        <p class="blocked-text damaged-detail">{sourceFile.integrity_detail}</p>
      {/if}
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {:else if dvUnsupported}
    <div class="center-msg">
      <svg class="blocked-icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" width="44" height="44">
        <circle cx="12" cy="12" r="9"/>
        <path d="M9 9l6 6M15 9l-6 6"/>
      </svg>
      <p class="blocked-title">{$i18n('player.blocked.dvTitle')}</p>
      <p class="blocked-text">{$i18n('player.blocked.dvText')}</p>
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {:else if error}
    <div class="center-msg">
      <p class="err-text">{error}</p>
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {:else if item && streamURL}
    <!-- Video -->
    <video
      bind:this={videoEl}
      class="video"
      on:loadedmetadata={onVideoLoaded}
      on:error={onVideoError}
      on:timeupdate={onTimeUpdate}
      on:play={onPlay}
      on:pause={onPause}
      on:ended={onEnded}
      on:waiting={onWaiting}
      on:playing={onPlaying}
      preload="auto"
    >
      <track kind="captions" />
    </video>

    <!-- JS-rendered subtitle overlay (native <track> is unreliable with HLS.js/MSE).
         Cue style comes from subtitleCueStyle() — see ./subtitle-style. -->
    {#if activeCues.length > 0}
      <div class="subtitle-overlay">
        {#each activeCues as cue}
          <span class="subtitle-cue" style={subtitleCueStyle(subtitleStyle)}>{@html escapeCueText(cue.text)}</span>
        {/each}
      </div>
    {/if}

    {#if tonemapWarning}
      <div class="tonemap-banner">{tonemapWarning}</div>
    {/if}

    {#if buffering}
      <div class="buffer-overlay">
        <div class="spinner"></div>
      </div>
    {/if}

    {#if castCtl}
      <div class="cast-overlay">{castReceiverName ? $i18n('player.playingOn', { name: castReceiverName }) : $i18n('player.playingOnTv')}</div>
    {/if}

    <!-- Fanart background (blurred, behind controls) -->
    {#if item.fanart_path}
      <div class="fanart-bg" style="background-image:{cssUrl(assetUrl(`/artwork/${item.fanart_path}?v=${item.updated_at}&w=640`))}"></div>
    {/if}

    <!-- Controls overlay -->
    <!-- svelte-ignore a11y-click-events-have-key-events -->
    <!-- svelte-ignore a11y-no-static-element-interactions -->
    <div class="controls-overlay" class:visible={showControls || paused} on:click={togglePlay}>

      <!-- Top bar -->
      <div class="top-bar" on:click|stopPropagation>
        <button class="back-btn icon-btn" on:click={goBack} title={$i18n('common.back')}>
          <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" width="20" height="20">
            <polyline points="15 18 9 12 15 6"/>
          </svg>
        </button>
        <div class="top-title">
          <span class="top-title-main">{item.title}</span>
          {#if item.type === 'episode' && item.index != null}
            <span class="top-title-sub">{episodeHeading(item.index, item.index_end)}</span>
          {/if}
          {#if currentChapter}
            <span class="top-title-sub">· {currentChapter.title}</span>
          {/if}
        </div>
        {#if item.type === 'movie' || item.type === 'episode'}
          <button
            class="icon-btn small watched-btn"
            class:is-watched={itemWatched}
            on:click={toggleItemWatched}
            disabled={markBusy}
            title={itemWatched ? $i18n('player.markUnwatched') : $i18n('player.markWatched')}
            aria-label={itemWatched ? $i18n('player.markUnwatched') : $i18n('player.markWatched')}
          >
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="20" height="20" aria-hidden="true">
              <circle cx="12" cy="12" r="9" fill={itemWatched ? 'currentColor' : 'none'}/>
              <polyline points="8 12.5 11 15.5 16.5 9.5" stroke={itemWatched ? '#fff' : 'currentColor'}/>
            </svg>
          </button>
        {/if}
        <button
          class="icon-btn small favorite-btn"
          class:is-favorite={item.is_favorite}
          on:click={toggleFavorite}
          disabled={favoriteBusy}
          title={item.is_favorite ? $i18n('player.removeFavorite') : $i18n('player.addFavorite')}
          aria-label={item.is_favorite ? $i18n('player.removeFavorite') : $i18n('player.addFavorite')}
        >
          {#if item.is_favorite}
            <svg viewBox="0 0 24 24" fill="currentColor" width="20" height="20"><path d="M12 21.35l-1.45-1.32C5.4 15.36 2 12.28 2 8.5 2 5.42 4.42 3 7.5 3c1.74 0 3.41.81 4.5 2.09C13.09 3.81 14.76 3 16.5 3 19.58 3 22 5.42 22 8.5c0 3.78-3.4 6.86-8.55 11.54L12 21.35z"/></svg>
          {:else}
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="20" height="20"><path d="M12 21.35l-1.45-1.32C5.4 15.36 2 12.28 2 8.5 2 5.42 4.42 3 7.5 3c1.74 0 3.41.81 4.5 2.09C13.09 3.81 14.76 3 16.5 3 19.58 3 22 5.42 22 8.5c0 3.78-3.4 6.86-8.55 11.54L12 21.35z"/></svg>
          {/if}
        </button>
      </div>

      <!-- Bottom bar -->
      <div class="bottom-bar" on:click|stopPropagation>
        <!-- Seek bar -->
        <div
          class="seek-bar"
          bind:this={seekBarEl}
          on:mousedown={onSeekMouseDown}
          on:mousemove={onSeekHoverMove}
          on:mouseleave={onSeekHoverLeave}
          on:touchstart={onSeekTouchStart}
          on:touchmove={onSeekTouchMove}
          on:touchend={onSeekTouchEnd}
          role="slider"
          aria-label={$i18n('player.seek')}
          aria-valuemin={0}
          aria-valuemax={duration}
          aria-valuenow={currentTime}
          tabindex="0"
        >
          <div class="seek-track">
            <div class="seek-buffered" style="width:{buffered * 100}%"></div>
            <div class="seek-progress" style="width:{progress * 100}%"></div>
            {#if duration > 0 && chapters.length > 0}
              {#each chapters.slice(1) as ch}
                <div class="seek-chapter" style="left:{Math.min(100, (ch.start_ms / 1000 / duration) * 100)}%"></div>
              {/each}
            {/if}
            <div class="seek-thumb" style="left:{progress * 100}%"></div>
          </div>
          {#if hoverVisible && duration > 0}
            <div class="seek-preview" style="left:{hoverX}px">
              {#if hoverCue}
                <div
                  class="seek-preview-thumb"
                  style="width:{hoverCue.w}px;height:{hoverCue.h}px;background-image:{cssUrl(hoverCue.url)};background-position:-{hoverCue.x}px -{hoverCue.y}px"
                ></div>
              {/if}
              <div class="seek-preview-time">{formatHoverTime(hoverTime)}</div>
            </div>
          {/if}
        </div>

        <!-- Controls row -->
        <div class="controls-row">
          <div class="controls-left">
            <!-- Volume -->
            <button class="icon-btn small" on:click={() => { videoEl.muted = !videoEl.muted; muted = videoEl.muted; }} title={$i18n('player.mute')}>
              {#if muted || volume === 0}
                <svg viewBox="0 0 24 24" fill="currentColor" width="18" height="18">
                  <path d="M11 5L6 9H2v6h4l5 4V5zM23 9l-6 6M17 9l6 6" stroke="currentColor" stroke-width="2" fill="none"/>
                </svg>
              {:else}
                <svg viewBox="0 0 24 24" fill="currentColor" width="18" height="18">
                  <path d="M11 5L6 9H2v6h4l5 4V5z"/>
                  <path d="M15.54 8.46a5 5 0 0 1 0 7.07M19.07 4.93a10 10 0 0 1 0 14.14" stroke="currentColor" stroke-width="2" fill="none"/>
                </svg>
              {/if}
            </button>
            <input
              class="volume-slider"
              type="range"
              min="0"
              max="1"
              step="0.05"
              value={muted ? 0 : volume}
              on:input={onVolumeChange}
              aria-label={$i18n('player.volume')}
            />

            <!-- Time -->
            <span class="time">{fmtTime(currentTime)} / {fmtTime(duration)}</span>
          </div>

          <!-- Centre transport cluster: prev episode · −10s · play/pause · +10s · next episode.
               Episode-only buttons are visible-but-disabled on episodes
               where a sibling doesn't exist (S1E1 prev, season finale
               next) so the cluster keeps a stable shape across the
               season. Movies / standalones get the three middle
               buttons only. -->
          <div class="controls-center">
            {#if item?.type === 'episode'}
              <a
                class="icon-btn small ep-nav-btn"
                class:disabled={!prevEpisode}
                href={prevEpisode ? `/watch/${prevEpisode.id}` : '#'}
                on:click={(e) => { if (!prevEpisode) e.preventDefault(); }}
                title={prevEpisode ? $i18n('player.previousTitle', { title: prevEpisode.title }) : $i18n('player.noPreviousEpisode')}
                aria-label={$i18n('player.previousEpisode')}
              >
                <svg viewBox="0 0 24 24" fill="currentColor" width="20" height="20">
                  <polygon points="20,4 9,12 20,20"/>
                  <rect x="4" y="4" width="2" height="16"/>
                </svg>
              </a>
            {/if}

            <!-- Skip back 10s -->
            <button class="icon-btn small" on:click={() => seekToContentTime(currentTime - 10)} title={$i18n('player.back10')}>
              <svg viewBox="0 0 24 24" fill="currentColor" width="18" height="18">
                <path d="M12.5 3a9 9 0 1 0 9 9h-2a7 7 0 1 1-7-7V3z"/>
                <path d="M12.5 1 8 5l4.5 4V1z"/>
                <text x="12" y="14.5" text-anchor="middle" font-size="5" font-family="sans-serif" fill="currentColor">10</text>
              </svg>
            </button>

            <!-- Play/pause (centre, larger) -->
            <button class="icon-btn play-pause-center" on:click={togglePlay} title={paused ? $i18n('player.play') : $i18n('player.pause')}>
              {#if paused}
                <svg viewBox="0 0 24 24" fill="currentColor" width="26" height="26">
                  <polygon points="5,3 19,12 5,21"/>
                </svg>
              {:else}
                <svg viewBox="0 0 24 24" fill="currentColor" width="26" height="26">
                  <rect x="6" y="4" width="4" height="16"/><rect x="14" y="4" width="4" height="16"/>
                </svg>
              {/if}
            </button>

            <!-- Skip forward 10s -->
            <button class="icon-btn small" on:click={() => seekToContentTime(currentTime + 10)} title={$i18n('player.forward10')}>
              <svg viewBox="0 0 24 24" fill="currentColor" width="18" height="18">
                <path d="M11.5 3a9 9 0 1 1-9 9h2a7 7 0 1 0 7-7V3z"/>
                <path d="M11.5 1l4.5 4-4.5 4V1z"/>
                <text x="12" y="14.5" text-anchor="middle" font-size="5" font-family="sans-serif" fill="currentColor">10</text>
              </svg>
            </button>

            {#if item?.type === 'episode'}
              <a
                class="icon-btn small ep-nav-btn"
                class:disabled={!nextEpisode}
                href={nextEpisode ? `/watch/${nextEpisode.id}` : '#'}
                on:click={(e) => { if (nextEpisode) carrySpeed(nextEpisode.id, playbackSpeed); else e.preventDefault(); }}
                title={nextEpisode ? $i18n('player.nextTitle', { title: nextEpisode.title }) : $i18n('player.noNextEpisode')}
                aria-label={$i18n('player.nextEpisode')}
              >
                <svg viewBox="0 0 24 24" fill="currentColor" width="20" height="20">
                  <polygon points="4,4 15,12 4,20"/>
                  <rect x="18" y="4" width="2" height="16"/>
                </svg>
              </a>
            {/if}
          </div>

          <div class="controls-right">
            <!-- Admin: manual intro/credits markers (episodes only) -->
            {#if canEdit && item?.type === 'episode'}
              <div class="quality-picker" on:click|stopPropagation>
                <button
                  class="icon-btn small quality-btn"
                  on:click|stopPropagation={() => { showMarkerEditor = !showMarkerEditor; showChapterMenu = false; showQualityMenu = false; showSubtitleMenu = false; showAudioMenu = false; }}
                  title={$i18n('player.markers.editTitle')}
                >
                  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                    <path d="M12 20l9-9-5-5L3 14v6h6z"/>
                    <path d="M14 7l3 3"/>
                  </svg>
                  <span class="quality-label">{$i18n('player.markers.label')}</span>
                </button>
                {#if showMarkerEditor}
                  <!-- svelte-ignore a11y-no-static-element-interactions -->
                  <div class="quality-menu marker-menu" on:click|stopPropagation role="menu" aria-label={$i18n('player.markers.menu')}>
                    {#each ['intro', 'credits'] as kind}
                      {@const existing = findMarker(kind as 'intro' | 'credits')}
                      {@const startMs = currentStart(kind as 'intro' | 'credits')}
                      {@const endMs = currentEnd(kind as 'intro' | 'credits')}
                      <div class="marker-row">
                        <div class="marker-head">
                          <span class="marker-kind">{kind === 'intro' ? $i18n('player.markers.intro') : $i18n('player.markers.credits')}</span>
                          {#if existing}
                            <span class="marker-src">{existing.source}</span>
                          {:else}
                            <span class="marker-src none">{$i18n('player.markers.none')}</span>
                          {/if}
                        </div>
                        <div class="marker-times">
                          <button type="button" class="marker-set" on:click={() => captureNow(kind as 'intro' | 'credits', 'start')}>
                            {$i18n('player.markers.start', { time: fmtMs(startMs) })}
                          </button>
                          <button type="button" class="marker-set" on:click={() => captureNow(kind as 'intro' | 'credits', 'end')}>
                            {$i18n('player.markers.end', { time: fmtMs(endMs) })}
                          </button>
                        </div>
                        <div class="marker-actions">
                          <button type="button" class="marker-save" disabled={markerBusy} on:click={() => saveMarker(kind as 'intro' | 'credits')}>
                            {$i18n('player.markers.save')}
                          </button>
                          {#if existing}
                            <button type="button" class="marker-clear" disabled={markerBusy} on:click={() => clearMarker(kind as 'intro' | 'credits')}>
                              {$i18n('player.markers.clear')}
                            </button>
                          {/if}
                        </div>
                      </div>
                    {/each}
                    {#if markerError}
                      <div class="marker-error">{markerError}</div>
                    {/if}
                    <div class="marker-hint">{$i18n('player.markers.hint')}</div>
                  </div>
                {/if}
              </div>
            {/if}

            <!-- Chapter picker -->
            {#if chapters.length > 0}
              <div class="quality-picker" on:click|stopPropagation>
                <button
                  class="icon-btn small quality-btn"
                  on:click|stopPropagation={() => { showChapterMenu = !showChapterMenu; showQualityMenu = false; showSubtitleMenu = false; showAudioMenu = false; }}
                  title={$i18n('player.chapters')}
                >
                  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                    <path d="M4 6h16M4 12h16M4 18h10"/>
                  </svg>
                  <span class="quality-label">{$i18n('player.chapterShort', { n: chapters.findIndex(c => c === currentChapter) + 1 || 1, total: chapters.length })}</span>
                </button>
                {#if showChapterMenu}
                  <!-- svelte-ignore a11y-no-static-element-interactions -->
                  <div class="quality-menu chapter-menu" class:with-thumbs={chapterThumbs} on:click|stopPropagation role="menu" aria-label={$i18n('player.chapters')}>
                    {#each chapters as ch, i}
                      <button
                        class="quality-option"
                        class:active={ch === currentChapter}
                        on:click={() => { jumpToChapter(ch.start_ms); showChapterMenu = false; }}
                        role="menuitem"
                      >
                        {#if chapterThumbs}
                          {#if ch.thumb_url}
                            <img class="chapter-thumb" src={assetUrl(ch.thumb_url)} alt="" loading="lazy" decoding="async" />
                          {:else}
                            <span class="chapter-thumb chapter-thumb-empty" aria-hidden="true"></span>
                          {/if}
                        {/if}
                        <span class="chapter-num">{i + 1}.</span>
                        <span class="chapter-title">{ch.title || $i18n('player.chapterN', { n: i + 1 })}</span>
                        <span class="chapter-time">{fmtTime(ch.start_ms / 1000)}</span>
                      </button>
                    {/each}
                  </div>
                {/if}
              </div>
            {/if}

            <!-- Add to playlist -->
            <button class="icon-btn small" on:click|stopPropagation={() => showPlaylistPicker = true} title={$i18n('player.addToPlaylist')}>
              <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                <path d="M12 5v14M5 12h14"/>
              </svg>
            </button>

            <!-- Subtitle picker -->
            <div class="quality-picker" on:click|stopPropagation>
                <button
                  class="icon-btn small quality-btn"
                  on:click|stopPropagation={() => { if (isMobile) { openMobileMenu('subtitle'); } else { showSubtitleMenu = !showSubtitleMenu; showQualityMenu = false; showAudioMenu = false; } }}
                  title={$i18n('player.subtitles.title')}
                >
                  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                    <rect x="2" y="4" width="20" height="16" rx="2"/>
                    <path d="M7 15h4M13 15h4M7 11h10"/>
                  </svg>
                  <span class="quality-label">{subtitleButtonLabel}</span>
                </button>

                {#if showSubtitleMenu}
                  <!-- svelte-ignore a11y-no-static-element-interactions -->
                  <div class="quality-menu" on:click|stopPropagation role="menu" aria-label={$i18n('player.subtitles.options')}>
                    <button
                      class="quality-option"
                      class:active={selectedSubtitle === null && burnedStreamIndex === null}
                      on:click={() => pickSubtitle({ kind: 'off' })}
                      role="menuitem"
                    >{$i18n('player.off')}</button>
                    {#each menuTextSubtitles as sub (sub.key)}
                      <button
                        class="quality-option"
                        class:active={selectedSubtitle?.key === sub.key}
                        on:click={() => pickSubtitle({ kind: 'text', sub })}
                        role="menuitem"
                      >
                        {sub.label}
                        {#if sub.forced} {$i18n('player.subtitles.forced')}{/if}
                        {#if sub.sdh} (SDH){/if}
                        {#if sub.origin === 'external'} · {$i18n('player.subtitles.online')}{/if}
                      </button>
                    {/each}
                    <!-- Image tracks: the OCR text version when there is one,
                         else burned into a transcode. -->
                    {#each menuImageSubOptions as opt (opt.stream.index)}
                      <button
                        class="quality-option"
                        class:active={imageOptionActive(opt, selectedSubtitle, burnedStreamIndex)}
                        on:click={() => pickSubtitle({ kind: 'image', option: opt })}
                        role="menuitem"
                      >
                        {opt.label}
                        {#if opt.stream.forced} {$i18n('player.subtitles.forced')}{/if}
                        {#if opt.textVersion} · {$i18n('player.subtitles.text')}{:else} {$i18n('player.subtitles.burnedIn')}{/if}
                      </button>
                    {/each}
                    {#each ocrOptions as opt (opt.stream.index)}
                      <button
                        class="quality-option search-online-option"
                        on:click|stopPropagation={() => ocrSubtitle(opt.stream.index, opt.stream.language || 'en')}
                        disabled={ocrInFlight !== null}
                        role="menuitem"
                      >
                        {ocrInFlight === opt.stream.index
                          ? (opt.stream.language ? $i18n('player.subtitles.ocrRunning', { language: languageName(opt.stream.language, uiLocale) }) : $i18n('player.subtitles.ocrRunningGeneric'))
                          : $i18n('player.subtitles.ocrConvert', { track: ocrTrackName(opt) })}
                      </button>
                    {/each}
                    {#if ocrError}
                      <div class="subtitle-size-row" style="color: #a89ffa">{ocrError}</div>
                    {/if}
                    <!-- Only when the server has OpenSubtitles set up: there is
                         nothing to search otherwise. -->
                    {#if onlineSubtitlesVisible($capabilities)}
                      <button
                        class="quality-option search-online-option"
                        on:click={() => { showSubtitleMenu = false; openSubtitleSearch(); }}
                        role="menuitem"
                      >{$i18n('player.subtitles.searchOnline')}</button>
                    {/if}
                    {#if selectedSubtitle}
                      <div class="subtitle-size-row">
                        <span class="subtitle-size-label">{$i18n('player.subStyle.size')}</span>
                        {#each subtitleSizes as sz}
                          <button
                            class="subtitle-size-btn"
                            class:active={subtitleStyle.size === sz}
                            on:click|stopPropagation={() => updateSubtitleStyle({ size: sz })}
                          >{$i18n(`player.subStyle.${sz}`)}</button>
                        {/each}
                      </div>
                      <div class="subtitle-size-row">
                        <span class="subtitle-size-label">{$i18n('player.subStyle.color')}</span>
                        {#each subtitleColors as c}
                          <button
                            class="subtitle-size-btn"
                            class:active={subtitleStyle.color === c}
                            on:click|stopPropagation={() => updateSubtitleStyle({ color: c })}
                          >{$i18n(`player.subStyle.${c}`)}</button>
                        {/each}
                      </div>
                      <div class="subtitle-size-row">
                        <span class="subtitle-size-label">{$i18n('player.subStyle.background')}</span>
                        {#each subtitleBackgrounds as b}
                          <button
                            class="subtitle-size-btn"
                            class:active={subtitleStyle.background === b}
                            on:click|stopPropagation={() => updateSubtitleStyle({ background: b })}
                          >{$i18n(`player.subStyle.${b}`)}</button>
                        {/each}
                      </div>
                      <div class="subtitle-size-row">
                        <span class="subtitle-size-label">{$i18n('player.subStyle.outline')}</span>
                        {#each subtitleOutlines as o}
                          <button
                            class="subtitle-size-btn"
                            class:active={subtitleStyle.outline === o}
                            on:click|stopPropagation={() => updateSubtitleStyle({ outline: o })}
                          >{$i18n(`player.subStyle.${o}`)}</button>
                        {/each}
                      </div>
                      <div class="subtitle-size-row subtitle-sync-row">
                        <span class="subtitle-size-label">{$i18n('player.subStyle.sync')}</span>
                        {#each OFFSET_STEPS_MS.slice(0, 2) as step}
                          <button class="subtitle-size-btn" aria-label={Math.abs(step) >= 1000 ? $i18n('player.subtitles.earlier1s') : $i18n('player.subtitles.earlier100ms')}
                            on:click|stopPropagation={() => subtitleDelay = stepDelay(subtitleDelay, step)}>{step <= -1000 ? '−1s' : '−0.1'}</button>
                        {/each}
                        <span class="subtitle-delay-value" aria-live="polite">{formatOffset(subtitleDelay * 1000)}</span>
                        {#each OFFSET_STEPS_MS.slice(2) as step}
                          <button class="subtitle-size-btn" aria-label={step >= 1000 ? $i18n('player.subtitles.later1s') : $i18n('player.subtitles.later100ms')}
                            on:click|stopPropagation={() => subtitleDelay = stepDelay(subtitleDelay, step)}>{step >= 1000 ? '+1s' : '+0.1'}</button>
                        {/each}
                        {#if subtitleDelay !== 0}
                          <button class="subtitle-size-btn" on:click|stopPropagation={() => subtitleDelay = 0}>{$i18n('player.subtitles.reset')}</button>
                        {/if}
                      </div>
                      {#if canEdit}
                        <div class="subtitle-size-row subtitle-sync-row">
                          <span class="subtitle-size-label">{$i18n('player.subStyle.server')}</span>
                          <span class="subtitle-delay-value" title={$i18n('player.subtitles.serverOffsetTitle')}>{formatOffset(selectedServerOffset)}</span>
                          <button class="subtitle-size-btn"
                            disabled={subtitleDelay === 0 || savingSubtitleOffset}
                            title={$i18n('player.subtitles.saveForEveryoneTitle')}
                            on:click|stopPropagation={saveSubtitleOffset}>{savingSubtitleOffset ? $i18n('player.saving') : $i18n('player.subtitles.saveForEveryone')}</button>
                        </div>
                      {/if}
                    {/if}
                  </div>
                {/if}
              </div>

            <!-- Audio track picker -->
            {#if audioStreams.length > 1 || canNightMode}
              <div class="quality-picker" on:click|stopPropagation>
                <button
                  class="icon-btn small quality-btn lit-btn"
                  class:active={canNightMode && nightModeActive}
                  on:click|stopPropagation={() => { if (isMobile) { openMobileMenu('audio'); } else { showAudioMenu = !showAudioMenu; showQualityMenu = false; showSubtitleMenu = false; } }}
                  title={$i18n('player.audio.title')}
                >
                  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                    <path d="M9 18V5l12-2v13"/>
                    <circle cx="6" cy="18" r="3"/><circle cx="18" cy="16" r="3"/>
                  </svg>
                  <span class="quality-label">{selectedAudioIndex >= 0 ? (audioStreams[selectedAudioIndex]?.language || $i18n('player.trackN', { n: selectedAudioIndex })) : (audioStreams[0]?.language || $i18n('player.audio.default'))}</span>
                </button>

                {#if showAudioMenu}
                  <!-- svelte-ignore a11y-no-static-element-interactions -->
                  <div class="quality-menu" on:click|stopPropagation role="menu" aria-label={$i18n('player.audio.options')}>
                    {#each audioStreams as stream, i}
                      <button
                        class="quality-option"
                        class:active={(selectedAudioIndex < 0 && i === 0) || selectedAudioIndex === i}
                        on:click={() => selectAudioTrack(i)}
                        role="menuitem"
                      >
                        {audioLabels[i] ?? ''}
                        {#if stream.language && stream.title} — {languageName(stream.language, uiLocale)}{/if}
                        {#if stream.channels} ({stream.channels}ch){/if}
                      </button>
                    {/each}
                    {#if canNightMode}
                      <button
                        class="quality-option night-option"
                        class:active={nightModeActive}
                        disabled={switchingTranscode || nightModeBusy}
                        on:click={toggleNightMode}
                        role="menuitemcheckbox"
                        aria-checked={nightModeActive}
                      >
                        {nightModeActive ? '✓ ' : ''}{$i18n('player.nightMode')}
                        <span class="night-hint">{$i18n('player.nightModeHint')}</span>
                      </button>
                    {/if}
                  </div>
                {/if}
              </div>
            {/if}

            <!-- "Play on…" another OnScreen device (cross-device
                 transfer). Hands over the content-time playhead (HLS
                 offset included) and pauses here once the server
                 accepts it. -->
            {#if item?.id && (item.type === 'movie' || item.type === 'episode')}
              <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
              <div class="play-on-slot" style="display:flex" on:click|stopPropagation>
                <PlayOnButton
                  variant="overlay"
                  itemId={item.id}
                  getPositionMs={() => (videoEl ? (videoEl.currentTime + hlsOffsetSec) * 1000 : 0)}
                  onsent={handleHandoff}
                />
              </div>
            {/if}

            <!-- Report a problem with what's playing (sends the playing file). -->
            {#if item?.id && (item.type === 'movie' || item.type === 'episode')}
              <!-- svelte-ignore a11y-click-events-have-key-events a11y-no-static-element-interactions -->
              <div class="report-problem-slot" style="display:flex" on:click|stopPropagation>
                <ReportProblemButton variant="overlay" itemId={item.id} fileId={item.files?.[0]?.id} itemLabel={item.title} />
              </div>
            {/if}

            <!-- Cast / Chromecast. Only renders once the SDK reports a
                 receiver reachable. Any playable file: one the receiver
                 can't play itself goes over as an HLS session (see
                 #lib/cast planCast). With a device connected but nothing
                 of ours playing on it, a click casts this title there. -->
            {#if castAvailable && item?.files?.[0] && canCastFile(item.files[0])}
              <button
                class="icon-btn small cast-btn"
                class:active={castConnected}
                on:click|stopPropagation={castCtl ? castStop : castStart}
                disabled={castSessionLoading}
                title={castCtl ? $i18n('player.cast.castingTo', { name: castReceiverName }) : castConnected ? $i18n('player.cast.castTo', { name: castReceiverName }) : $i18n('player.cast.castToTv')}
                aria-label={castCtl ? $i18n('player.cast.stop') : $i18n('player.cast.castToTv')}
              >
                <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                  <path d="M2 16.1A5 5 0 0 1 5.9 20M2 12.05A9 9 0 0 1 9.95 20M2 8V6a2 2 0 0 1 2-2h16a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2h-6"/>
                  <line x1="2" y1="20" x2="2.01" y2="20"/>
                </svg>
              </button>
            {/if}

            <!-- Version picker (multiple files/editions of this item) -->
            {#if fileVersions.length > 1}
              <div class="quality-picker" on:click|stopPropagation>
                <button
                  class="icon-btn small quality-btn"
                  on:click|stopPropagation={() => { showVersionMenu = !showVersionMenu; showQualityMenu = false; showSubtitleMenu = false; showAudioMenu = false; }}
                  title={$i18n('player.version')}
                >
                  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                    <path d="M4 6h16M4 12h16M4 18h10"/>
                  </svg>
                  <span class="quality-label">{$i18n('player.version')}</span>
                </button>

                {#if showVersionMenu}
                  <!-- svelte-ignore a11y-no-static-element-interactions -->
                  <div class="quality-menu" on:click|stopPropagation role="menu" aria-label={$i18n('player.versions')}>
                    {#each fileVersions as v (v.primary.id)}
                      <button
                        class="quality-option"
                        class:active={v.files.some(f => f.id === item?.files?.[0]?.id)}
                        on:click={() => selectVersion(v.primary)}
                        role="menuitem"
                      >{versionLabel(v, fileLabel)}</button>
                    {/each}
                  </div>
                {/if}
              </div>
            {/if}

            <!-- Quality picker -->
            <div class="quality-picker" on:click|stopPropagation>
              <button
                class="icon-btn small quality-btn"
                on:click|stopPropagation={() => { if (isMobile) { openMobileMenu('quality'); } else { showQualityMenu = !showQualityMenu; showSubtitleMenu = false; showAudioMenu = false; } }}
                title={playingOptimized ? $i18n('player.quality.optimizedTitle', { label: playingOptimized.label }) : $i18n('player.quality.title')}
              >
                <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                  <path d="M12 20h9M16.5 3.5a2.121 2.121 0 0 1 3 3L7 19l-4 1 1-4L16.5 3.5z"/>
                </svg>
                <span class="quality-label">{playingOptimized ? $i18n('player.quality.optimized') : selectedQuality.label === 'Auto (Direct Play)' ? $i18n('player.quality.auto') : selectedQuality.label}</span>
              </button>

              {#if showQualityMenu}
                <!-- svelte-ignore a11y-no-static-element-interactions -->
                <div
                  class="quality-menu"
                  on:click|stopPropagation
                  role="menu"
                  aria-label={$i18n('player.quality.options')}
                >
                  {#each availableQualities as q}
                    <button
                      class="quality-option"
                      class:active={q === selectedQuality}
                      on:click={() => selectQuality(q)}
                      role="menuitem"
                    >
                      {q.height === 0 ? $i18n('player.quality.autoDirect') : q.label}
                    </button>
                  {/each}
                </div>
              {/if}
            </div>

            <!-- Playback speed. The <video> element does it; a stream being
                 converted is restarted when it has to be made faster. -->
            {#if canSpeed}
              <div class="quality-picker" on:click|stopPropagation>
                <button
                  class="icon-btn small quality-btn lit-btn"
                  class:active={playbackSpeed !== 1}
                  on:click|stopPropagation={() => { if (isMobile) { openMobileMenu('speed'); } else { const open = !showSpeedMenu; showQualityMenu = false; showVersionMenu = false; showSubtitleMenu = false; showAudioMenu = false; showChapterMenu = false; showSleepTimerMenu = false; showSpeedMenu = open; } }}
                  title={$i18n('player.speed')}
                  aria-label={$i18n('player.speed')}
                >
                  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                    <path d="M4.9 19a10 10 0 1 1 14.2 0"/>
                    <path d="M12 14l4-5"/>
                  </svg>
                  {#if playbackSpeed !== 1}<span class="quality-label">{formatRate(playbackSpeed)}</span>{/if}
                </button>

                {#if showSpeedMenu}
                  <!-- svelte-ignore a11y-no-static-element-interactions -->
                  <div class="quality-menu" on:click|stopPropagation role="menu" aria-label={$i18n('player.speed')}>
                    {#each VIDEO_SPEEDS as speed}
                      <button
                        class="quality-option"
                        class:active={speed === playbackSpeed}
                        disabled={switchingTranscode}
                        on:click={() => selectSpeed(speed)}
                        role="menuitemradio"
                        aria-checked={speed === playbackSpeed}
                      >
                        {formatRate(speed)}
                      </button>
                    {/each}
                  </div>
                {/if}
              </div>
            {/if}

            <!-- Sleep timer -->
            <div class="quality-picker" on:click|stopPropagation>
              <button
                class="icon-btn small quality-btn sleep-btn"
                class:active={$sleepTimer.mode !== 'off'}
                on:click|stopPropagation={() => { showSleepTimerMenu = !showSleepTimerMenu; showQualityMenu = false; showSubtitleMenu = false; showAudioMenu = false; }}
                title={$sleepTimer.mode === 'off' ? $i18n('player.sleep.title') : ($sleepTimer.mode === 'episode' ? $i18n('player.sleep.titleEpisode') : $i18n('player.sleep.titleLeft', { time: formatRemaining($sleepTimer.remainingMs) }))}
                aria-label={$i18n('player.sleep.title')}
              >
                <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="16" height="16">
                  <path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/>
                </svg>
                {#if $sleepTimer.mode === 'episode'}
                  <span class="quality-label">{$i18n('player.sleep.epShort')}</span>
                {:else if $sleepTimer.mode !== 'off'}
                  <span class="quality-label">{formatRemaining($sleepTimer.remainingMs)}</span>
                {/if}
              </button>

              {#if showSleepTimerMenu}
                <!-- svelte-ignore a11y-no-static-element-interactions -->
                <div
                  class="quality-menu"
                  on:click|stopPropagation
                  role="menu"
                  aria-label={$i18n('player.sleep.options')}
                >
                  <button
                    class="quality-option"
                    class:active={$sleepTimer.mode === 'off'}
                    on:click={() => pickSleepTimer('off')}
                    role="menuitem"
                  >
                    {$i18n('player.off')}
                  </button>
                  {#each sleepTimerOptions as opt}
                    {#if opt.mode !== 'episode' || item?.type === 'episode'}
                      <button
                        class="quality-option"
                        class:active={$sleepTimer.mode === opt.mode}
                        on:click={() => pickSleepTimer(opt.mode)}
                        role="menuitem"
                      >
                        {$i18n(opt.label)}
                      </button>
                    {/if}
                  {/each}
                </div>
              {/if}
            </div>

            <!-- Fullscreen -->
            <button class="icon-btn small" on:click={toggleFullscreen} title={$i18n('player.fullscreen')}>
              {#if fullscreen}
                <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="18" height="18">
                  <path d="M8 3v3a2 2 0 0 1-2 2H3m18 0h-3a2 2 0 0 1-2-2V3m0 18v-3a2 2 0 0 1 2-2h3M3 16h3a2 2 0 0 1 2 2v3"/>
                </svg>
              {:else}
                <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="18" height="18">
                  <path d="M8 3H5a2 2 0 0 0-2 2v3m18 0V5a2 2 0 0 0-2-2h-3m0 18h3a2 2 0 0 0 2-2v-3M3 16v3a2 2 0 0 0 2 2h3"/>
                </svg>
              {/if}
            </button>
          </div>
        </div>
      </div>
    </div>

    <!-- Skip Intro / Skip Credits.
         Slide-in animation so it feels like a deliberate prompt, not
         a flicker. The auto-skip toggle is intro-only — auto-skipping
         credits would surprise users by yanking them out of the
         episode prematurely. Toggle persists per-browser via
         localStorage; surfaces the preference exactly when it's
         relevant (during an intro). -->
    {#if currentMarker}
      <div class="skip-marker-wrap">
        <button class="skip-marker" on:click={skipMarker} title={currentMarker.kind === 'intro' ? $i18n('player.skip.introTitle') : $i18n('player.skip.creditsTitle')}>
          {currentMarker.kind === 'intro' ? $i18n('player.skip.intro') : $i18n('player.skip.credits')} →
        </button>
        {#if currentMarker.kind === 'intro'}
          <button
            class="skip-marker-pref"
            class:active={autoSkipIntros}
            on:click={toggleAutoSkipIntros}
            title={autoSkipIntros ? $i18n('player.skip.autoIntrosOn') : $i18n('player.skip.autoIntrosOff')}
          >
            {autoSkipIntros ? '✓ ' : ''}{$i18n('player.skip.alwaysIntros')}
          </button>
        {/if}
      </div>
    {:else if currentCommercial}
      <div class="skip-marker-wrap">
        <button class="skip-marker" on:click={skipCommercial} title={$i18n('player.skip.adTitle')}>
          {$i18n('player.skip.ad')} →
        </button>
        <button
          class="skip-marker-pref"
          class:active={autoSkipAds}
          on:click={toggleAutoSkipAds}
          title={autoSkipAds ? $i18n('player.skip.autoAdsOn') : $i18n('player.skip.autoAdsOff')}
        >
          {autoSkipAds ? '✓ ' : ''}{$i18n('player.skip.alwaysAds')}
        </button>
      </div>
    {/if}

    <!-- Next episode prompt -->
    {#if showNextEpisodePrompt && nextEpisode}
      <div class="next-episode">
        <span class="next-label">{autoplayCountdown > 0 ? $i18n('player.upNextIn', { seconds: autoplayCountdown }) : $i18n('player.upNext')}</span>
        <span class="next-title">{nextEpisode.title}</span>
        <a href="/watch/{nextEpisode.id}" class="next-btn">
          {$i18n('player.playArrow')} →
        </a>
        {#if autoplayCountdown > 0}
          <button class="next-cancel" on:click={() => cancelAutoplay(true)}>{$i18n('player.cancel')}</button>
        {/if}
      </div>
    {/if}

    <!-- Double-tap ripple animation -->
    {#if showRipple}
      <div class="ripple-overlay {rippleSide}">
        <div class="ripple-circle" style="left:{rippleX}px;top:{rippleY}px"></div>
        <span class="ripple-label">{rippleSide === 'left' ? '−10s' : '+10s'}</span>
      </div>
    {/if}

    <!-- Touch gesture label -->
    {#if showGestureLabel}
      <div class="gesture-label">{gestureLabel}</div>
    {/if}

    <!-- Mobile bottom sheet menus -->
    {#if showBottomSheet}
      <!-- svelte-ignore a11y-click-events-have-key-events -->
      <!-- svelte-ignore a11y-no-static-element-interactions -->
      <div class="bottom-sheet-backdrop" on:click={() => { showBottomSheet = ''; }}>
        <!-- svelte-ignore a11y-click-events-have-key-events -->
        <!-- svelte-ignore a11y-no-static-element-interactions -->
        <div class="bottom-sheet" on:click|stopPropagation>
          <div class="bottom-sheet-handle"></div>
          {#if showBottomSheet === 'quality'}
            <div class="bottom-sheet-title">{$i18n('player.quality.title')}</div>
            {#each availableQualities as q}
              <button
                class="bottom-sheet-option"
                class:active={q === selectedQuality}
                on:click={() => { selectQuality(q); showBottomSheet = ''; }}
              >{q.height === 0 ? $i18n('player.quality.autoDirect') : q.label}</button>
            {/each}
          {:else if showBottomSheet === 'subtitle'}
            <div class="bottom-sheet-title">{$i18n('player.subtitles.title')}</div>
            <button
              class="bottom-sheet-option"
              class:active={selectedSubtitle === null && burnedStreamIndex === null}
              on:click={() => { showBottomSheet = ''; pickSubtitle({ kind: 'off' }); }}
            >{$i18n('player.off')}</button>
            {#each menuTextSubtitles as sub (sub.key)}
              <button
                class="bottom-sheet-option"
                class:active={selectedSubtitle?.key === sub.key}
                on:click={() => { showBottomSheet = ''; pickSubtitle({ kind: 'text', sub }); }}
              >
                {sub.label}
                {#if sub.forced} {$i18n('player.subtitles.forced')}{/if}
                {#if sub.sdh} (SDH){/if}
                {#if sub.origin === 'external'} · {$i18n('player.subtitles.online')}{/if}
              </button>
            {/each}
            {#each menuImageSubOptions as opt (opt.stream.index)}
              <button
                class="bottom-sheet-option"
                class:active={imageOptionActive(opt, selectedSubtitle, burnedStreamIndex)}
                on:click={() => { showBottomSheet = ''; pickSubtitle({ kind: 'image', option: opt }); }}
              >
                {opt.label}
                {#if opt.stream.forced} {$i18n('player.subtitles.forced')}{/if}
                {#if opt.textVersion} · {$i18n('player.subtitles.text')}{:else} {$i18n('player.subtitles.burnedIn')}{/if}
              </button>
            {/each}
            {#if onlineSubtitlesVisible($capabilities)}
              <button
                class="bottom-sheet-option search-online-option"
                on:click={() => { showBottomSheet = ''; openSubtitleSearch(); }}
              >{$i18n('player.subtitles.searchOnline')}</button>
            {/if}
            {#if selectedSubtitle}
              <div class="subtitle-size-row" style="padding: 0.5rem 1.25rem;">
                <span class="subtitle-size-label">{$i18n('player.subStyle.size')}</span>
                {#each subtitleSizes as sz}
                  <button
                    class="subtitle-size-btn"
                    class:active={subtitleStyle.size === sz}
                    on:click|stopPropagation={() => updateSubtitleStyle({ size: sz })}
                  >{$i18n(`player.subStyle.${sz}`)}</button>
                {/each}
              </div>
              <div class="subtitle-size-row" style="padding: 0.5rem 1.25rem;">
                <span class="subtitle-size-label">{$i18n('player.subStyle.color')}</span>
                {#each subtitleColors as c}
                  <button
                    class="subtitle-size-btn"
                    class:active={subtitleStyle.color === c}
                    on:click|stopPropagation={() => updateSubtitleStyle({ color: c })}
                  >{$i18n(`player.subStyle.${c}`)}</button>
                {/each}
              </div>
              <div class="subtitle-size-row" style="padding: 0.5rem 1.25rem;">
                <span class="subtitle-size-label">{$i18n('player.subStyle.background')}</span>
                {#each subtitleBackgrounds as b}
                  <button
                    class="subtitle-size-btn"
                    class:active={subtitleStyle.background === b}
                    on:click|stopPropagation={() => updateSubtitleStyle({ background: b })}
                  >{$i18n(`player.subStyle.${b}`)}</button>
                {/each}
              </div>
              <div class="subtitle-size-row" style="padding: 0.5rem 1.25rem;">
                <span class="subtitle-size-label">{$i18n('player.subStyle.outline')}</span>
                {#each subtitleOutlines as o}
                  <button
                    class="subtitle-size-btn"
                    class:active={subtitleStyle.outline === o}
                    on:click|stopPropagation={() => updateSubtitleStyle({ outline: o })}
                  >{$i18n(`player.subStyle.${o}`)}</button>
                {/each}
              </div>
              <div class="subtitle-size-row subtitle-sync-row" style="padding: 0.5rem 1.25rem;">
                <span class="subtitle-size-label">{$i18n('player.subStyle.sync')}</span>
                {#each OFFSET_STEPS_MS.slice(0, 2) as step}
                  <button class="subtitle-size-btn" aria-label={Math.abs(step) >= 1000 ? $i18n('player.subtitles.earlier1s') : $i18n('player.subtitles.earlier100ms')}
                    on:click|stopPropagation={() => subtitleDelay = stepDelay(subtitleDelay, step)}>{step <= -1000 ? '−1s' : '−0.1'}</button>
                {/each}
                <span class="subtitle-delay-value" aria-live="polite">{formatOffset(subtitleDelay * 1000)}</span>
                {#each OFFSET_STEPS_MS.slice(2) as step}
                  <button class="subtitle-size-btn" aria-label={step >= 1000 ? $i18n('player.subtitles.later1s') : $i18n('player.subtitles.later100ms')}
                    on:click|stopPropagation={() => subtitleDelay = stepDelay(subtitleDelay, step)}>{step >= 1000 ? '+1s' : '+0.1'}</button>
                {/each}
                {#if subtitleDelay !== 0}
                  <button class="subtitle-size-btn" on:click|stopPropagation={() => subtitleDelay = 0}>{$i18n('player.subtitles.reset')}</button>
                {/if}
              </div>
              {#if canEdit && selectedSubtitle}
                <div class="subtitle-size-row subtitle-sync-row" style="padding: 0.5rem 1.25rem;">
                  <span class="subtitle-size-label">{$i18n('player.subStyle.server')}</span>
                  <span class="subtitle-delay-value" title={$i18n('player.subtitles.serverOffsetTitle')}>{formatOffset(selectedServerOffset)}</span>
                  <button class="subtitle-size-btn"
                    disabled={subtitleDelay === 0 || savingSubtitleOffset}
                    on:click|stopPropagation={saveSubtitleOffset}>{savingSubtitleOffset ? $i18n('player.saving') : $i18n('player.subtitles.saveForEveryone')}</button>
                </div>
              {/if}
            {/if}
          {:else if showBottomSheet === 'audio'}
            <div class="bottom-sheet-title">{$i18n('player.audio.title')}</div>
            {#each audioStreams as stream, i}
              <button
                class="bottom-sheet-option"
                class:active={(selectedAudioIndex < 0 && i === 0) || selectedAudioIndex === i}
                on:click={() => { selectAudioTrack(i); showBottomSheet = ''; }}
              >
                {audioLabels[i] ?? ''}
                {#if stream.language && stream.title} — {languageName(stream.language, uiLocale)}{/if}
                {#if stream.channels} ({stream.channels}ch){/if}
              </button>
            {/each}
            {#if canNightMode}
              <button
                class="bottom-sheet-option"
                class:active={nightModeActive}
                disabled={switchingTranscode || nightModeBusy}
                aria-pressed={nightModeActive}
                on:click={() => { showBottomSheet = ''; void toggleNightMode(); }}
              >
                {nightModeActive ? '✓ ' : ''}{$i18n('player.nightMode')}
                <span class="night-hint">{$i18n('player.nightModeHint')}</span>
              </button>
            {/if}
          {:else if showBottomSheet === 'speed'}
            <div class="bottom-sheet-title">{$i18n('player.speed')}</div>
            {#each VIDEO_SPEEDS as speed}
              <button
                class="bottom-sheet-option"
                class:active={speed === playbackSpeed}
                disabled={switchingTranscode}
                aria-pressed={speed === playbackSpeed}
                on:click={() => { showBottomSheet = ''; void selectSpeed(speed); }}
              >{formatRate(speed)}</button>
            {/each}
          {/if}
        </div>
      </div>
    {/if}

  {:else if item}
    <div class="center-msg">
      <p class="err-text">{$i18n('player.noPlayableFile')}</p>
      <button class="back-btn" on:click={goBack}>← {$i18n('common.back')}</button>
    </div>
  {/if}
</div>
{/if}

{#if isDetailView && item}
<!-- Show / Season detail view -->
<div class="detail-page">
  <!-- Fanart hero -->
  {#if item.fanart_path}
    <div class="detail-hero" style="background-image:{cssUrl(assetUrl(`/artwork/${item.fanart_path}?v=${item.updated_at}&w=1280`))}">
      <div class="detail-hero-fade"></div>
    </div>
  {/if}

  <div class="detail-content" class:no-hero={!item.fanart_path}>
    <button class="detail-back" on:click={detailBack}>
      <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" width="18" height="18"><polyline points="15 18 9 12 15 6"/></svg>
      {$i18n('common.back')}
    </button>

    <div class="detail-header">
      {#if item.poster_path}
        <img class="detail-poster" src={assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)}
             srcset="{assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=150`)} 150w, {assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)} 300w, {assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=600`)} 600w"
             sizes="(max-width: 768px) 120px, 220px"
             alt="{item.title}" />
      {/if}
      <div class="detail-meta">
        {#if heroLogo}
          <!-- The logo's alt text is the heading's accessible name. -->
          <h1 class="detail-title detail-title-logo">
            <img class="detail-logo" src={assetUrl(`/artwork/${encodeURI(heroLogo)}?v=${item.updated_at}`)}
                 alt={item.title} title={item.title} on:error={() => (logoFailedFor = item?.id ?? null)} />
          </h1>
        {:else}
          <h1 class="detail-title">{item.title}</h1>
        {/if}
        <div class="detail-tags">
          {#if item.year}<span>{item.year}</span>{/if}
          {#if item.content_rating}<span>{item.content_rating}</span>{/if}
          {#if item.rating}<span title={$i18n('player.detail.criticRating')}>&#9733; {item.rating.toFixed(1)}</span>{/if}
          {#if item.audience_rating}<span title={$i18n('player.detail.audienceRating')}>&#128101; {item.audience_rating.toFixed(1)}</span>{/if}
          {#if item.community_rating}<span title={$i18n.n('player.detail.communityRating', item.rating_count ?? 0)}>OnScreen {item.community_rating.toFixed(1)}</span>{/if}
          {#each externalRatingChips(item.external_ratings) as chip (chip.key)}
            {#if chip.href}
              <a class="ext-rating" href={chip.href} target="_blank" rel="noopener noreferrer" title={chip.title}>{chip.label}</a>
            {:else}
              <span class="ext-rating" title={chip.title}>{chip.label}</span>
            {/if}
          {/each}
          {#if primaryVersionTag}
            <span title={$i18n('player.version')}>{primaryVersionTag}</span>
          {/if}
          {#if fileDamaged}
            <span class="damaged-pill"
              title={sourceFile?.integrity_detail ?? $i18n('player.detail.damagedTitle')}>
              ⚠ {$i18n('player.detail.damagedPill')}
            </span>
          {/if}
        </div>
        {#if item.linked_from}<div class="detail-linked"><LinkedFrom info={item.linked_from} /></div>{/if}
        <div class="detail-tags" aria-label={$i18n('player.detail.yourRating')} style="align-items:center;gap:2px;">
          <span style="margin-right:4px;">{$i18n('player.detail.yourRating')}</span>
          {#each [1, 2, 3, 4, 5] as s}
            <button type="button" class="rate-star" class:lit={(item.user_rating ?? 0) >= s * 2} title="{s * 2}/10" aria-label={$i18n('player.detail.rateOutOf10', { n: s * 2 })}
              on:click={() => setMyRating(s * 2)}
              style="background:none;border:none;cursor:pointer;font-size:1.15rem;line-height:1;padding:0 1px;">&#9733;</button>
          {/each}
          {#if item.user_rating}
            <button type="button" on:click={clearMyRating} title={$i18n('player.detail.clearRating')}
              style="background:none;border:none;cursor:pointer;margin-left:6px;font-size:0.8rem;opacity:0.7;">{$i18n('player.detail.clear')}</button>
          {/if}
        </div>
        {#if item.genres?.length}
          <div class="detail-genres">{item.genres.join(', ')}</div>
        {/if}
        {#if (item.type === 'movie' || item.type === 'show') && item.studios?.length}
          <div class="detail-studios" aria-label={studioKindLabel(item.studios[0].kind, item.studios.length > 1, $i18n)}>
            {#each item.studios.slice(0, 4) as s, i (s.id)}{#if i > 0}<span class="studio-sep">, </span>{/if}<a href="/studios/{s.id}">{s.name}</a>{/each}
          </div>
        {/if}
        {#if item.summary}
          <p class="detail-summary">{item.summary}</p>
        {/if}
        <!-- One wrapping row, so every action shares a height, a gap and a
             left edge (a wrapped "Report a problem" used to land indented). -->
        <div class="detail-actions">
        {#if item.type === 'movie' && item.files?.length}
          <button class="play-btn" on:click={startMoviePlayback}>
            <svg viewBox="0 0 24 24" fill="currentColor" width="16" height="16"><polygon points="6 4 20 12 6 20 6 4"/></svg>
            {item.view_offset_ms > 0 ? $i18n('player.detail.resumeAt', { time: fmtTime(item.view_offset_ms / 1000) }) : $i18n('player.playArrow')}
          </button>
          <!-- Send to another device at the same point the Play button
               would start from (the saved resume position, else 0). -->
          <PlayOnButton itemId={item.id} getPositionMs={() => item?.view_offset_ms ?? 0} />
        {/if}
        <!-- Show / season: play whatever the server says is up next. -->
        {#if (item.type === 'show' || item.type === 'season') && upNextText && upNext?.episode}
          <button class="play-btn" on:click={playUpNext} title={upNext.episode.title}>
            <svg viewBox="0 0 24 24" fill="currentColor" width="16" height="16" aria-hidden="true"><polygon points="6 4 20 12 6 20 6 4"/></svg>
            {upNextText}
          </button>
        {/if}
        {#if item.type === 'movie' && item.files?.length}
          <button class="mark-watched-btn" class:is-watched={itemWatched} disabled={markBusy} on:click={toggleItemWatched}>
            <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13" aria-hidden="true"><path d="M13.78 4.22a.75.75 0 010 1.06l-7.25 7.25a.75.75 0 01-1.06 0L2.22 9.28a.75.75 0 011.06-1.06L6 10.94l6.72-6.72a.75.75 0 011.06 0z"/></svg>
            {itemWatched ? $i18n('player.markUnwatched') : $i18n('player.markWatched')}
          </button>
        {:else if item.type === 'show' || item.type === 'season'}
          {#if markAllOpts.watched}
            <button class="mark-watched-btn" disabled={markBusy} on:click={() => markAllEpisodes(true)}>
              <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13" aria-hidden="true"><path d="M13.78 4.22a.75.75 0 010 1.06l-7.25 7.25a.75.75 0 01-1.06 0L2.22 9.28a.75.75 0 011.06-1.06L6 10.94l6.72-6.72a.75.75 0 011.06 0z"/></svg>
              {$i18n('player.detail.markAllWatched')}
            </button>
          {/if}
          {#if markAllOpts.unwatched}
            <button class="mark-watched-btn" disabled={markBusy} on:click={() => markAllEpisodes(false)}>
              {$i18n('player.detail.markAllUnwatched')}
            </button>
          {/if}
        {/if}
        <!-- Download for offline playback: the original file, or a smaller
             converted copy the server prepares first (DownloadMenu). The
             server adds Content-Disposition: attachment so the browser
             triggers save-as; the original carries the stream token in the
             query so it works from a mobile browser that can't carry
             cookies. Gated on the public capabilities flag — admin can
             disable server-wide via Settings → General. -->
        {#if $capabilities?.features?.web_downloads && (!item.linked_from || item.linked_from.downloads) && item.files?.[0]?.id && item.files[0].stream_token}
          <DownloadMenu
            itemId={item.id}
            title={item.title}
            fileId={item.files[0].id}
            streamToken={item.files[0].stream_token}
            container={item.files[0].container}
          />
        {/if}
        <!-- Report a problem (any user): broken video/audio/subtitles or
             the wrong title. Admins work reports on Settings ▸ Library health. -->
        {#if item.type === 'movie' || item.type === 'episode' || item.type === 'show' || item.type === 'season'}
          <ReportProblemButton itemId={item.id} fileId={item.files?.[0]?.id} itemLabel={item.title} />
          <OutpostPin kind="item" id={item.id} />
        {/if}
        <!-- Aired seasons the library is missing: request them (hidden when
             there are none, or the user can't request). -->
        {#if item.type === 'show' && item.tmdb_id}
          <RequestMoreSeasonsButton tmdbId={item.tmdb_id} title={item.title} />
        {/if}
        </div>
      </div>
    </div>

    <!-- Chapters with thumbnails (movies): click one to start playing there. -->
    {#if item.type === 'movie' && chapterThumbs}
      <div class="chapter-strip">
        <h3 class="cast-heading">{$i18n('player.chapters')}</h3>
        <div class="chapter-row">
          {#each chapters as ch, i}
            <button type="button" class="chapter-card" on:click={() => playFromChapter(ch.start_ms)}
              title={$i18n('player.detail.playFrom', { chapter: ch.title || $i18n('player.chapterN', { n: i + 1 }) })}>
              {#if ch.thumb_url}
                <img src={assetUrl(ch.thumb_url)} alt="" loading="lazy" decoding="async" />
              {:else}
                <span class="chapter-card-empty" aria-hidden="true"></span>
              {/if}
              <span class="chapter-card-title">{i + 1}. {ch.title || $i18n('player.chapterN', { n: i + 1 })}</span>
              <span class="chapter-card-time">{fmtTime(ch.start_ms / 1000)}</span>
            </button>
          {/each}
        </div>
      </div>
    {/if}

    {#if cast.length}
      <div class="cast-strip">
        <h3 class="cast-heading">{$i18n('player.detail.castCrew')}</h3>
        <div class="cast-row">
          {#each cast.slice(0, 12) as c (c.person.id + c.role + (c.character ?? '') + (c.job ?? ''))}
            <a class="cast-card" href="/people/{c.person.id}" title={c.person.name}>
              {#if c.person.profile_path}
                <img class="cast-photo" src="https://image.tmdb.org/t/p/w185{c.person.profile_path}" alt={c.person.name} loading="lazy" referrerpolicy="no-referrer" />
              {:else}
                <div class="cast-photo cast-photo-placeholder">{c.person.name.charAt(0)}</div>
              {/if}
              <div class="cast-name">{c.person.name}</div>
              {#if c.character}
                <div class="cast-role">{$i18n('player.detail.asCharacter', { character: c.character })}</div>
              {:else if c.job}
                <div class="cast-role">{c.job}</div>
              {:else}
                <div class="cast-role">{c.role}</div>
              {/if}
            </a>
          {/each}
        </div>
      </div>
    {/if}

    <!-- "Part of the <Name>" — the movie's TMDB franchise (other films, owned first). -->
    {#if item.type === 'movie' && item.collection}
      <FranchiseShelf collection={item.collection} currentItemId={item.id} />
    {/if}

    <!-- The admin-curated collections this movie / show is in. -->
    {#if (item.type === 'movie' || item.type === 'show') && item.collections?.length}
      <div class="in-collections">
        <span class="in-collections-label">{$i18n('player.detail.inCollections')}</span>
        {#each item.collections as c (c.id)}
          <a class="collection-chip" href="/collections/{c.id}">{c.name}</a>
        {/each}
      </div>
    {/if}

    <!-- Admin labels (what per-user label restrictions match). -->
    {#if isAdmin}
      <ItemLabels itemId={item.id} labels={item.labels ?? []} />
    {/if}

    <!-- Optimize… (admin): pre-made lower-bitrate MP4 versions the player
         direct-plays instead of transcoding; with their progress. -->
    {#if canEdit && ['movie', 'episode', 'show', 'season', 'home_video', 'music_video'].includes(item.type)}
      <OptimizePanel itemId={item.id} itemType={item.type} title={item.title} />
    {/if}

    <!-- Item tools: the admin buttons, episode order, the user's watching
         status and tracker links share one wrapping row, so they line up
         at one height instead of stacking with per-button margins. -->
    {#if item.type === 'show' || item.type === 'movie' || (canEdit && (item.type === 'season' || item.type === 'home_video'))}
    <div class="detail-tools">
    <!-- Edit Metadata (movies, shows and seasons, admin): edits lock the
         fields so refreshes and Fix Match keep them. Episodes are edited
         from the pencil on their row below. -->
    {#if (item.type === 'show' || item.type === 'movie' || item.type === 'season') && canEdit}
      <button class="fix-match-btn" on:click={() => item && openMetaEditor(item.id)}
              title={$i18n('player.detail.editMetadataTitle')}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><path d="M12 20h9"/><path d="M16.5 3.5a2.121 2.121 0 0 1 3 3L7 19l-4 1 1-4Z"/></svg>
        {$i18n('player.detail.editMetadata')}
      </button>
    {/if}

    <!-- Fix Match + Choose Poster + Refresh + Remove (shows and movies, admin) -->
    {#if (item.type === 'show' || item.type === 'movie') && isAdmin}
      {#if canEdit}
      <button class="fix-match-btn" on:click={openMatchModal}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><circle cx="11" cy="11" r="8"/><line x1="21" y1="21" x2="16.65" y2="16.65"/></svg>
        {$i18n('player.detail.fixMatch')}
      </button>
      <button class="fix-match-btn" class:refreshing on:click={refreshMetadata} disabled={refreshing}
              title={$i18n('player.detail.refreshTitle')}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><polyline points="23 4 23 10 17 10"/><polyline points="1 20 1 14 7 14"/><path d="M3.51 9a9 9 0 0 1 14.85-3.36L23 10M1 14l4.64 4.36A9 9 0 0 0 20.49 15"/></svg>
        {refreshing ? $i18n('player.detail.refreshing') : $i18n('player.detail.refresh')}
      </button>
      <button class="fix-match-btn" on:click={openPosterModal} title={$i18n('player.detail.choosePosterTitle')}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><rect x="3" y="3" width="18" height="18" rx="2"/><circle cx="9" cy="9" r="2"/><path d="M21 15l-5-5-11 11"/></svg>
        {$i18n('player.detail.choosePoster')}
      </button>
      {/if}
      <button class="fix-match-btn" on:click={() => showCollectionPicker = true} title={$i18n('player.detail.addToCollectionTitle')}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><rect x="3" y="3" width="7" height="7"/><rect x="14" y="3" width="7" height="7"/><rect x="3" y="14" width="7" height="7"/><path d="M17.5 14v7M14 17.5h7"/></svg>
        {$i18n('player.detail.addToCollection')}
      </button>
      {#if canEdit}
      <button class="fix-match-btn fix-match-btn--danger" on:click={removeItem} title={$i18n('player.detail.removeTitleTree')}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
        {$i18n('player.detail.remove')}
      </button>
      {/if}
    {/if}

    <!-- Episode order (admin, shows): which numbering the show's files
         follow — aired, DVD or absolute — or the library's default. -->
    {#if item.type === 'show' && canEdit}
      <div class="watch-status-control">
        <label for="episode-order-select" class="watch-status-label">{$i18n('player.detail.episodeOrder')}</label>
        <select
          id="episode-order-select"
          class="watch-status-select"
          value={item.episode_order ?? ''}
          disabled={episodeOrderSaving}
          on:change={(e) => changeEpisodeOrder(e.currentTarget.value)}
        >
          <option value="">{$i18n('player.detail.order.default')}</option>
          <option value="aired">{$i18n('player.detail.order.aired')}</option>
          <option value="dvd">{$i18n('player.detail.order.dvd')}</option>
          <option value="absolute">{$i18n('player.detail.order.absolute')}</option>
        </select>
      </div>
    {/if}

    <!-- Per-user watching status. Visible on shows / movies for any
         signed-in user (not admin-gated — it's their own list).
         Distinct surface from the watched / in-progress markers the
         player generates automatically: this is the user's explicit
         classification, anime-tracker convention applied to every
         type. -->
    {#if (item.type === 'show' || item.type === 'movie')}
      <div class="watch-status-control">
        <label for="watch-status-select" class="watch-status-label">{$i18n('player.detail.status')}</label>
        <select
          id="watch-status-select"
          class="watch-status-select"
          value={watchStatus}
          disabled={watchStatusLoading}
          on:change={(e) => changeWatchStatus(e.currentTarget.value as WatchStatusValue)}
        >
          <option value="">— {$i18n('player.detail.statusNone')} —</option>
          <option value="plan_to_watch">{$i18n('player.status.plan_to_watch')}</option>
          <option value="watching">{$i18n('player.status.watching')}</option>
          <option value="on_hold">{$i18n('player.status.on_hold')}</option>
          <option value="completed">{$i18n('player.status.completed')}</option>
          <option value="dropped">{$i18n('player.status.dropped')}</option>
        </select>
      </div>
    {/if}

    <!-- External provider deep-links. Visible to all users (not gated
         on isAdmin) since they're a navigation aid, not an admin
         action. Render only when the corresponding ID is set so
         non-anime rows don't get an empty AniList button.
         Type-gated to show / movie so episode pages don't sprout
         show-level deep-links — episode rows don't have the IDs
         set anyway since we only cross-harvest at the show level. -->
    {#if (item.type === 'show' || item.type === 'movie') && (item.anilist_id || item.mal_id)}
      <div class="external-links" aria-label={$i18n('player.detail.externalLinks')}>
        {#if item.anilist_id}
          <a class="external-link external-link--anilist"
             href={`https://anilist.co/${item.type === 'movie' ? 'anime' : 'anime'}/${item.anilist_id}`}
             target="_blank" rel="noopener noreferrer"
             title={$i18n('player.detail.openOn', { site: 'AniList' })}>AniList</a>
        {/if}
        {#if item.mal_id}
          <a class="external-link external-link--mal"
             href={`https://myanimelist.net/anime/${item.mal_id}`}
             target="_blank" rel="noopener noreferrer"
             title={$i18n('player.detail.openOn', { site: 'MyAnimeList' })}>MyAnimeList</a>
        {/if}
      </div>
    {/if}

    <!-- Edit Metadata + Remove (home_video — no external metadata source,
         so the user owns title/summary/taken_at outright). -->
    {#if item.type === 'home_video' && isAdmin}
      <button class="fix-match-btn" on:click={() => editMetadataOpen = true}
              title={$i18n('player.detail.editHomeVideoTitle')}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><path d="M12 20h9"/><path d="M16.5 3.5a2.121 2.121 0 0 1 3 3L7 19l-4 1 1-4Z"/></svg>
        {$i18n('player.detail.editMetadata')}
      </button>
      <button class="fix-match-btn fix-match-btn--danger" on:click={removeItem} title={$i18n('player.detail.removeTitle')}>
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
        {$i18n('player.detail.remove')}
      </button>
    {/if}
    </div>
    {/if}

    <!-- Same web_downloads gate as the player-bar download button above: this
         second link used to be unconditional and pointed at /media/stream,
         which quietly defeated the admin "Allow web downloads" kill switch.
         Only a fallback: when the file has a stream token the Download menu
         in the actions row already offers the original. -->
    {#if $capabilities?.features?.web_downloads && (!item.linked_from || item.linked_from.downloads) && item.files?.length && !item.files[0].stream_token}
      <a
        class="download-btn"
        href="{assetUrl('/media/stream/' + item.files[0].id)}"
        download={`${item.title}.${item.files[0].container ?? 'mkv'}`}
        title={$i18n('player.detail.downloadOriginal')}
      >
        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" y1="15" x2="12" y2="3"/></svg>
        {$i18n('player.detail.download')}
      </a>
    {/if}

    <!-- Season selector (shows only) -->
    {#if item.type === 'show' && seasons.length > 1}
      {#if seasons.length <= 9}
        <div class="season-tabs">
          {#each seasons as season}
            <button
              class="season-tab"
              class:active={selectedSeasonId === season.id}
              on:click={() => selectSeason(season.id)}
            >
              {season.title || $i18n('player.detail.seasonN', { n: season.index ?? '—' })}
            </button>
          {/each}
        </div>
      {:else}
        <div class="season-dropdown">
          <select
            value={selectedSeasonId}
            on:change={(e) => selectSeason(e.currentTarget.value)}
          >
            {#each seasons as season}
              <option value={season.id}>{season.title || $i18n('player.detail.seasonN', { n: season.index ?? '—' })}</option>
            {/each}
          </select>
        </div>
      {/if}
    {/if}

    <!-- Episode list (shows/seasons) -->
    {#if item.type === 'show' || item.type === 'season'}
      <div class="episode-list">
        {#each selectedEpisodes as ep}
          {@const epProgressPct = (!ep.watched && ep.view_offset_ms && ep.duration_ms)
            ? Math.min(100, Math.max(0, (ep.view_offset_ms / ep.duration_ms) * 100))
            : 0}
          <!-- Row link + a sibling quick toggle (not nested in the link, so
               it's its own tab stop and doesn't navigate). -->
          <div class="episode-row-wrap" class:has-edit={canEdit}>
          <a href="/watch/{ep.id}" class="episode-row has-watch-toggle" class:ep-watched={ep.watched}>
            <div class="ep-number">{ep.index != null ? episodeNumberLabel(ep.index, ep.index_end) : '—'}</div>
            <div class="ep-info">
              <div class="ep-title">
                {ep.title}
                {#if ep.kind && ep.kind !== 'episode'}
                  <!-- Anime episode subtype badge. Scanner detects
                       OVA / ONA / Special / movie episodes by folder
                       (Specials/) and filename markers ([Special],
                       OVA1, S00E01) so the reader can group them
                       distinctly from main-run episodes. -->
                  <span class="ep-kind-pill ep-kind-{ep.kind}">{ep.kind.toUpperCase()}</span>
                {/if}
                {#if ep.watched}
                  <!-- Inline check + "Watched" pill: Plex / Jellyfin
                       convention so a finished episode is obvious at
                       a glance without focusing on the row. -->
                  <span class="ep-watched-pill" aria-label={$i18n('player.episodes.watched')}>
                    <svg viewBox="0 0 16 16" fill="currentColor" width="11" height="11"
                         aria-hidden="true"><path d="M13.78 4.22a.75.75 0 010 1.06l-7.25 7.25a.75.75 0 01-1.06 0L2.22 9.28a.75.75 0 011.06-1.06L6 10.94l6.72-6.72a.75.75 0 011.06 0z"/></svg>
                    {$i18n('player.episodes.watched')}
                  </span>
                {/if}
              </div>
              {#if ep.summary}
                <div class="ep-summary">{ep.summary}</div>
              {/if}
              {#if epProgressPct > 0}
                <div class="ep-progress" aria-hidden="true">
                  <div class="ep-progress-fill" style="width: {epProgressPct}%"></div>
                </div>
              {/if}
            </div>
            {#if ep.duration_ms}
              <div class="ep-duration">{$i18n('player.minutesShort', { n: Math.round(ep.duration_ms / 60000) })}</div>
            {/if}
          </a>
          <button
            type="button"
            class="ep-watch-toggle"
            class:on={ep.watched}
            disabled={episodeMarkBusy.has(ep.id) || !selectedSeasonId}
            on:click={() => selectedSeasonId && toggleEpisodeWatched(ep, selectedSeasonId)}
            title={ep.watched ? $i18n('player.markUnwatched') : $i18n('player.markWatched')}
            aria-label={ep.index != null
              ? $i18n(ep.watched ? 'player.episodes.markUnwatchedNumbered' : 'player.episodes.markWatchedNumbered', { episode: episodeHeading(ep.index, ep.index_end).toLowerCase(), title: ep.title })
              : $i18n(ep.watched ? 'player.episodes.markUnwatchedTitle' : 'player.episodes.markWatchedTitle', { title: ep.title })}
          >
            <svg viewBox="0 0 16 16" fill="currentColor" width="12" height="12" aria-hidden="true"><path d="M13.78 4.22a.75.75 0 010 1.06l-7.25 7.25a.75.75 0 01-1.06 0L2.22 9.28a.75.75 0 011.06-1.06L6 10.94l6.72-6.72a.75.75 0 011.06 0z"/></svg>
          </button>
          {#if canEdit}
            <button
              type="button"
              class="ep-edit-btn"
              on:click={() => openMetaEditor(ep.id)}
              title={$i18n('player.episodes.editTitle')}
              aria-label={ep.index != null
                ? $i18n('player.episodes.editNumbered', { episode: episodeHeading(ep.index, ep.index_end).toLowerCase(), title: ep.title })
                : $i18n('player.episodes.edit', { title: ep.title })}
            >
              <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="12" height="12" aria-hidden="true"><path d="M12 20h9"/><path d="M16.5 3.5a2.121 2.121 0 0 1 3 3L7 19l-4 1 1-4Z"/></svg>
            </button>
          {/if}
          </div>
        {/each}
        {#if selectedEpisodes.length === 0}
          <div class="ep-empty">{$i18n('player.episodes.none')}</div>
        {/if}
      </div>
    {/if}

    <!-- Music scan button -->
    {#if item.type === 'artist' || item.type === 'album'}
      <button class="music-scan-btn" class:running={musicScanning} disabled={musicScanning} on:click={scanMusicLibrary}>
        {#if musicScanning}
          <span class="spin">⟳</span> {$i18n('player.music.scanning')}
        {:else}
          <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13"><path fill-rule="evenodd" d="M8 2.5A5.5 5.5 0 1013.5 8a.75.75 0 011.5 0 7 7 0 11-3.5-6.062V.75a.75.75 0 011.5 0v3a.75.75 0 01-.75.75h-3a.75.75 0 010-1.5h1.335A5.472 5.472 0 008 2.5z" clip-rule="evenodd"/></svg>
          {$i18n('player.music.scan')}
        {/if}
      </button>
    {/if}

    <!-- Music: album grid (artist) or track list (album) -->
    {#if item.type === 'artist'}
      <div class="music-album-grid">
        {#each musicChildren as album}
          <a class="music-album-card" href="/watch/{album.id}">
            {#if album.poster_path}
              <img src={assetUrl(`/artwork/${encodeURI(album.poster_path)}?v=${album.updated_at}&w=300`)} alt={album.title} loading="lazy" />
            {:else}
              <div class="music-album-blank">♪</div>
            {/if}
            <div class="music-album-title">{album.title}</div>
            {#if album.year}<div class="music-album-year">{album.year}</div>{/if}
          </a>
        {/each}
        {#if musicChildren.length === 0}
          <div class="ep-empty">{$i18n('player.music.noAlbums')}</div>
        {/if}
      </div>
    {:else if item.type === 'album'}
      <div class="episode-list">
        {#each musicChildren as track}
          <a href="/watch/{track.id}" class="episode-row">
            <div class="ep-number">{track.index ?? '—'}</div>
            <div class="ep-info">
              <div class="ep-title">{track.title}</div>
            </div>
            {#if track.duration_ms}
              <div class="ep-duration">{Math.floor(track.duration_ms / 60000)}:{String(Math.floor((track.duration_ms % 60000) / 1000)).padStart(2, '0')}</div>
            {/if}
          </a>
        {/each}
        {#if musicChildren.length === 0}
          <div class="ep-empty">{$i18n('player.music.noTracks')}</div>
        {/if}
      </div>
    {/if}
  </div>
</div>
{/if}

<!-- Fix Match modal -->
{#if showMatchModal}
<!-- svelte-ignore a11y-click-events-have-key-events -->
<!-- svelte-ignore a11y-no-static-element-interactions -->
<div class="match-overlay" on:click={() => showMatchModal = false}>
  <!-- svelte-ignore a11y-click-events-have-key-events -->
  <!-- svelte-ignore a11y-no-static-element-interactions -->
  <div class="match-modal" on:click|stopPropagation>
    <h2>{$i18n('player.detail.fixMatch')}</h2>
    <p class="match-hint">{$i18n('player.match.hint')}</p>

    <form class="match-search-form" on:submit|preventDefault={searchMatch}>
      <input
        type="text"
        bind:value={matchQuery}
        placeholder={$i18n('player.match.searchPlaceholder')}
        class="match-input"
        autofocus
      />
      <input
        type="text"
        bind:value={matchYear}
        placeholder={$i18n('player.match.year')}
        inputmode="numeric"
        maxlength="4"
        title={$i18n('player.match.yearTitle')}
        class="match-input match-year-input"
      />
      <button type="submit" class="match-search-btn" disabled={matchSearching}>
        {matchSearching ? $i18n('player.searching') : $i18n('player.search')}
      </button>
    </form>

    {#if matchError}
      <div class="match-error">{matchError}</div>
    {/if}

    <div class="match-results">
      {#each matchCandidates as c}
        <button
          class="match-result"
          disabled={matchApplying}
          on:click={() => applyMatch(c.tmdb_id)}
        >
          {#if c.poster_url}
            <img referrerpolicy="no-referrer" class="match-poster" src={c.poster_url} alt="" />
          {:else}
            <div class="match-poster-blank"></div>
          {/if}
          <div class="match-result-info">
            <div class="match-result-title">{c.title}</div>
            <div class="match-result-meta">
              {#if c.year}<span>{c.year}</span>{/if}
              {#if c.rating}<span>&#9733; {c.rating.toFixed(1)}</span>{/if}
            </div>
            {#if c.summary}
              <div class="match-result-summary">{c.summary}</div>
            {/if}
          </div>
        </button>
      {/each}
      {#if !matchSearching && matchCandidates.length === 0 && matchQuery}
        <div class="match-empty">{$i18n('player.match.noResults')}</div>
      {/if}
    </div>

    <button class="match-cancel" on:click={() => showMatchModal = false}>{$i18n('player.cancel')}</button>
  </div>
</div>
{/if}

{#if showPosterModal}
<!-- svelte-ignore a11y-click-events-have-key-events -->
<!-- svelte-ignore a11y-no-static-element-interactions -->
<div class="match-overlay" on:click={() => showPosterModal = false}>
  <!-- svelte-ignore a11y-click-events-have-key-events -->
  <!-- svelte-ignore a11y-no-static-element-interactions -->
  <div class="match-modal poster-modal" on:click|stopPropagation>
    {#if posterStep === 'pick-tmdb'}
      <h2>{$i18n('player.poster.step1')}</h2>
      <p class="match-hint">{$i18n('player.poster.step1Hint')}</p>

      <form class="match-search-form" on:submit|preventDefault={searchPosterMatches}>
        <input
          type="text"
          bind:value={posterMatchQuery}
          placeholder={$i18n('player.match.searchPlaceholder')}
          class="match-input"
          autofocus
        />
        <button type="submit" class="match-search-btn" disabled={posterLoading}>
          {posterLoading ? $i18n('player.searching') : $i18n('player.search')}
        </button>
      </form>

      {#if posterError}<div class="match-error">{posterError}</div>{/if}

      <div class="match-results">
        {#each posterMatchResults as c}
          <button class="match-result" on:click={() => chooseTmdbForPoster(c)}>
            {#if c.poster_url}
              <img referrerpolicy="no-referrer" class="match-poster" src={c.poster_url} alt="" />
            {:else}
              <div class="match-poster-blank"></div>
            {/if}
            <div class="match-result-info">
              <div class="match-result-title">{c.title}</div>
              <div class="match-result-meta">
                {#if c.year}<span>{c.year}</span>{/if}
                {#if c.rating}<span>&#9733; {c.rating.toFixed(1)}</span>{/if}
              </div>
              {#if c.summary}<div class="match-result-summary">{c.summary}</div>{/if}
            </div>
          </button>
        {/each}
        {#if !posterLoading && posterMatchResults.length === 0 && posterMatchQuery}
          <div class="match-empty">{$i18n('player.match.noResults')}</div>
        {/if}
      </div>
    {:else}
      <h2>
        {$i18n('player.poster.step2', { title: posterTmdbTitle || $i18n('player.poster.pickVariant') })}
        <button
          class="poster-back"
          on:click={() => { posterStep = 'pick-tmdb'; posterCandidates = []; }}
          title={$i18n('player.poster.changeTitle')}
        >
          ← {$i18n('player.poster.change')}
        </button>
      </h2>
      <p class="match-hint">{$i18n('player.poster.step2Hint')}</p>

      {#if posterError}<div class="match-error">{posterError}</div>{/if}

      {#if posterLoading}
        <div class="match-empty">{$i18n('player.loading')}</div>
      {:else}
        <div class="poster-grid">
          {#each posterCandidates as p}
            <button
              class="poster-tile"
              disabled={posterApplying}
              on:click={() => applyPoster(p.url)}
              title={p.language ? `${p.language.toUpperCase()} • ${p.width}×${p.height}` : `${p.width}×${p.height}`}
            >
              <img referrerpolicy="no-referrer" src={p.url} alt="" loading="lazy" />
              <div class="poster-meta">
                {#if p.language}<span class="poster-lang">{p.language.toUpperCase()}</span>{/if}
                <span class="poster-dims">{p.width}×{p.height}</span>
              </div>
            </button>
          {/each}
        </div>
      {/if}

      <h3 class="poster-paste-h">{$i18n('player.poster.pasteHeading')}</h3>
      <p class="poster-paste-hint">
        {$i18n('player.poster.pasteHint')}
      </p>
      <form
        class="poster-paste-form"
        on:submit|preventDefault={() => applyPoster(posterPasteUrl.trim())}
      >
        <input
          type="url"
          class="poster-paste-input"
          placeholder="https://example.com/poster.jpg"
          bind:value={posterPasteUrl}
          required
        />
        <button
          type="submit"
          class="poster-paste-btn"
          disabled={posterApplying || !posterPasteUrl.trim()}
        >
          {posterApplying ? $i18n('player.poster.applying') : $i18n('player.poster.apply')}
        </button>
      </form>
    {/if}

    <button class="match-cancel" on:click={() => showPosterModal = false}>{$i18n('player.cancel')}</button>
  </div>
</div>
{/if}

{#if item}
  <PlaylistPicker
    mediaItemId={item.id}
    open={showPlaylistPicker}
    on:close={() => showPlaylistPicker = false}
  />
  {#if isAdmin && (item.type === 'movie' || item.type === 'show')}
    <CollectionPicker
      mediaItemIds={[item.id]}
      open={showCollectionPicker}
      on:close={() => showCollectionPicker = false}
      on:added={(e) => {
        if (item && !item.collections?.some(c => c.id === e.detail.collectionId)) {
          item.collections = [...(item.collections ?? []), { id: e.detail.collectionId, name: e.detail.name }]
            .sort((a, b) => a.name.localeCompare(b.name));
        }
      }}
    />
  {/if}
  {#if isAdmin && metaEditId}
    <ItemMetadataEditor itemId={metaEditId} bind:open={metaEditOpen} onsaved={onMetaSaved} />
  {/if}
  <MetadataEditor
    itemId={item.id}
    initialTitle={item.title}
    initialSummary={item.summary}
    initialTakenAt={item.taken_at}
    open={editMetadataOpen}
    on:close={() => editMetadataOpen = false}
    on:saved={(e) => {
      if (item) {
        item = { ...item, title: e.detail.title, summary: e.detail.summary ?? undefined, taken_at: e.detail.taken_at ?? undefined };
      }
    }}
  />
{/if}

{#if showSubtitleSearch}
  <!-- svelte-ignore a11y-click-events-have-key-events -->
  <!-- svelte-ignore a11y-no-static-element-interactions -->
  <div class="subsearch-backdrop" on:click={() => { showSubtitleSearch = false; }}>
    <div class="subsearch-modal" on:click|stopPropagation>
      <div class="subsearch-header">
        <h2>{$i18n('player.subsearch.title')}</h2>
        <button class="subsearch-close" on:click={() => { showSubtitleSearch = false; }} aria-label={$i18n('common.close')}>×</button>
      </div>
      <form class="subsearch-form" on:submit|preventDefault={runSubtitleSearch}>
        <input
          class="subsearch-input"
          type="text"
          placeholder={$i18n('player.subsearch.titlePlaceholder')}
          bind:value={subtitleSearchQuery}
        />
        <select class="subsearch-lang" bind:value={subtitleSearchLang}>
          <option value="en">{$i18n('player.lang.en')}</option>
          <option value="es">{$i18n('player.lang.es')}</option>
          <option value="fr">{$i18n('player.lang.fr')}</option>
          <option value="de">{$i18n('player.lang.de')}</option>
          <option value="it">{$i18n('player.lang.it')}</option>
          <option value="pt">{$i18n('player.lang.pt')}</option>
          <option value="ja">{$i18n('player.lang.ja')}</option>
          <option value="ko">{$i18n('player.lang.ko')}</option>
          <option value="zh">{$i18n('player.lang.zh')}</option>
          <option value="ru">{$i18n('player.lang.ru')}</option>
          <option value="ar">{$i18n('player.lang.ar')}</option>
          <option value="hi">{$i18n('player.lang.hi')}</option>
          <option value="nl">{$i18n('player.lang.nl')}</option>
          <option value="sv">{$i18n('player.lang.sv')}</option>
          <option value="pl">{$i18n('player.lang.pl')}</option>
        </select>
        <button type="submit" class="subsearch-submit" disabled={subtitleSearchLoading}>
          {subtitleSearchLoading ? $i18n('player.searching') : $i18n('player.search')}
        </button>
      </form>
      {#if subtitleSearchError}
        <div class="subsearch-error">{subtitleSearchError}</div>
      {/if}
      <div class="subsearch-results">
        {#if subtitleSearchLoading && subtitleSearchResults.length === 0}
          <div class="subsearch-empty">{$i18n('player.loading')}</div>
        {:else if subtitleSearchResults.length === 0 && !subtitleSearchError}
          <div class="subsearch-empty">{$i18n('player.subsearch.noResults')}</div>
        {:else}
          {#each subtitleSearchResults as res (res.provider_file_id)}
            <button
              class="subsearch-result"
              on:click={() => downloadSubtitle(res)}
              disabled={subtitleDownloadingId !== null}
            >
              <div class="subsearch-result-top">
                <span class="subsearch-result-title">{res.release || res.file_name}</span>
                <span class="subsearch-result-lang">{res.language}</span>
              </div>
              <div class="subsearch-result-meta">
                {#if res.hd}<span>HD</span>{/if}
                {#if res.from_trusted}<span>{$i18n('player.subsearch.trusted')}</span>{/if}
                {#if res.hearing_impaired}<span>SDH</span>{/if}
                {#if res.download_count > 0}<span>↓ {res.download_count.toLocaleString()}</span>{/if}
                {#if res.rating > 0}<span>★ {res.rating.toFixed(1)}</span>{/if}
                {#if res.uploader_name}<span>@{res.uploader_name}</span>{/if}
              </div>
              {#if subtitleDownloadingId === res.provider_file_id}
                <div class="subsearch-result-downloading">{$i18n('player.subsearch.downloading')}</div>
              {/if}
            </button>
          {/each}
        {/if}
      </div>
    </div>
  </div>
{/if}

<style>
  .player-container {
    position: fixed;
    inset: 0;
    background: #000;
    display: flex;
    align-items: center;
    justify-content: center;
    overflow: hidden;
  }
  .player-container.hide-cursor { cursor: none; }

  .video {
    width: 100%;
    height: 100%;
    object-fit: contain;
    display: block;
    position: relative;
    z-index: 1;
  }
  /* ── JS subtitle overlay ────────────────────────────── */
  .subtitle-overlay {
    position: absolute;
    bottom: 10%;
    left: 5%;
    right: 5%;
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.2em;
    z-index: 4;
    pointer-events: none;
    text-align: center;
  }
  .subtitle-cue {
    /* font-size / color / background / text-shadow set inline via
       subtitleCueStyle() so user prefs reflect immediately. Padding
       and corner-rounding stay class-driven so they never disappear
       under a "no background" pref. */
    padding: 0.15em 0.5em;
    border-radius: 3px;
    line-height: 1.4;
  }

  /* Cast button — borrows the existing icon-btn shell; .active
     turns the chrome accent on so the user can see at a glance
     that a session is running. */
  .cast-btn.active {
    color: var(--accent, #4dd0e1);
  }

  .fanart-bg {
    position: absolute;
    inset: 0;
    background-size: cover;
    background-position: center;
    filter: blur(40px) brightness(0.2);
    transform: scale(1.1);
    z-index: 0;
    pointer-events: none;
  }

  /* ── Controls overlay ─────────────────────────────────── */
  .controls-overlay {
    position: absolute;
    inset: 0;
    display: flex;
    flex-direction: column;
    justify-content: space-between;
    opacity: 0;
    transition: opacity 0.25s;
    z-index: 10;
  }
  .controls-overlay.visible { opacity: 1; }

  .top-bar {
    display: flex;
    align-items: center;
    gap: 0.75rem;
    padding: 1.25rem 1.5rem;
    padding-top: max(1.25rem, env(safe-area-inset-top, 0px));
    padding-left: max(1.5rem, env(safe-area-inset-left, 0px));
    padding-right: max(1.5rem, env(safe-area-inset-right, 0px));
    background: linear-gradient(to bottom, rgba(0,0,0,0.7) 0%, transparent 100%);
  }

  .top-title {
    display: flex;
    flex-direction: column;
    flex: 1;
    min-width: 0;
  }
  .watched-btn { color: rgba(255,255,255,0.85); }
  .watched-btn.is-watched { color: var(--accent); }
  .watched-btn:disabled { opacity: 0.6; cursor: progress; }
  .favorite-btn { color: rgba(255,255,255,0.85); }
  .favorite-btn.is-favorite { color: #f87171; }
  .favorite-btn:disabled { opacity: 0.6; cursor: progress; }
  .top-title-main {
    font-size: 0.95rem;
    font-weight: 600;
    color: #fff;
    line-height: 1.2;
  }
  .top-title-sub {
    font-size: 0.75rem;
    color: rgba(255,255,255,0.55);
  }

  .bottom-bar {
    padding: 0 1.5rem 1.25rem;
    padding-bottom: max(1.25rem, env(safe-area-inset-bottom, 0px));
    padding-left: max(1.5rem, env(safe-area-inset-left, 0px));
    padding-right: max(1.5rem, env(safe-area-inset-right, 0px));
    background: linear-gradient(to top, rgba(0,0,0,0.8) 0%, transparent 100%);
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }

  /* ── Seek bar ─────────────────────────────────────────── */
  .seek-bar {
    width: 100%;
    height: 18px;
    cursor: pointer;
    display: flex;
    align-items: center;
    padding: 6px 0;
    box-sizing: border-box;
    position: relative;
  }

  /* Hover preview: sprite crop + time label, anchored above the cursor. */
  .seek-preview {
    position: absolute;
    bottom: 22px;
    transform: translateX(-50%);
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 4px;
    pointer-events: none;
    z-index: 2;
  }
  .seek-preview-thumb {
    background-repeat: no-repeat;
    border: 1px solid rgba(255,255,255,0.25);
    border-radius: 4px;
    box-shadow: 0 4px 12px rgba(0,0,0,0.6);
  }
  .seek-preview-time {
    background: rgba(0,0,0,0.8);
    color: #fff;
    font-size: 0.75rem;
    font-variant-numeric: tabular-nums;
    padding: 2px 6px;
    border-radius: 3px;
  }
  .seek-track {
    position: relative;
    width: 100%;
    height: 4px;
    background: rgba(255,255,255,0.2);
    border-radius: 2px;
    overflow: visible;
  }
  .seek-buffered {
    position: absolute;
    top: 0; left: 0;
    height: 100%;
    background: rgba(255,255,255,0.3);
    border-radius: 2px;
    pointer-events: none;
  }
  .seek-progress {
    position: absolute;
    top: 0; left: 0;
    height: 100%;
    background: #7c6af7;
    border-radius: 2px;
    pointer-events: none;
  }
  .seek-chapter {
    position: absolute;
    top: -1px;
    width: 2px;
    height: calc(100% + 2px);
    background: rgba(255,255,255,0.85);
    transform: translateX(-1px);
    pointer-events: none;
    border-radius: 1px;
  }
  .seek-thumb {
    position: absolute;
    top: 50%;
    transform: translate(-50%, -50%);
    width: 14px;
    height: 14px;
    background: #fff;
    border-radius: 50%;
    pointer-events: none;
    box-shadow: 0 1px 4px rgba(0,0,0,0.5);
    transition: transform 0.1s;
  }
  .seek-bar:hover .seek-thumb { transform: translate(-50%, -50%) scale(1.3); }
  .seek-bar:hover .seek-track { height: 5px; }

  /* ── Controls row ─────────────────────────────────────── */
  .controls-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
  }
  .controls-left, .controls-right {
    display: flex;
    align-items: center;
    gap: 0.25rem;
    flex: 1; /* let center stay centered while sides absorb extra width */
  }
  .controls-right { justify-content: flex-end; }
  /* Centre transport cluster — prev / −10s / play / +10s / next.
     Pinned to the geometric centre via flex:1 on the side rails;
     internal gap is tighter than the side clusters so the buttons
     read as a single grouped affordance. */
  .controls-center {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-shrink: 0;
  }
  .play-pause-center {
    /* Larger circle so the centre button reads as the primary
       transport control. Subtle background lifts it off the row. */
    width: 44px; height: 44px;
    border-radius: 999px;
    background: rgba(255,255,255,0.08);
  }
  .play-pause-center:hover {
    background: rgba(255,255,255,0.14);
  }
  .controls-center .ep-nav-btn {
    color: rgba(255,255,255,0.85);
    text-decoration: none;
  }
  .controls-center .ep-nav-btn.disabled {
    opacity: 0.3;
    cursor: not-allowed;
    pointer-events: none;
  }

  .icon-btn {
    background: none;
    border: none;
    color: rgba(255,255,255,0.9);
    cursor: pointer;
    padding: 0.4rem;
    border-radius: 6px;
    display: flex;
    align-items: center;
    justify-content: center;
    transition: background 0.12s, color 0.12s;
  }
  .icon-btn:hover { background: rgba(255,255,255,0.1); color: #fff; }
  .icon-btn.small { padding: 0.3rem; }

  .back-btn {
    background: none;
    border: none;
    color: rgba(255,255,255,0.85);
    cursor: pointer;
    padding: 0.35rem 0.5rem;
    border-radius: 6px;
    display: flex;
    align-items: center;
    gap: 0.25rem;
    transition: background 0.12s;
  }
  .back-btn:hover { background: rgba(255,255,255,0.1); color: #fff; }

  .volume-slider {
    width: 70px;
    height: 4px;
    -webkit-appearance: none;
    appearance: none;
    background: rgba(255,255,255,0.3);
    border-radius: 2px;
    cursor: pointer;
    outline: none;
  }
  .volume-slider::-webkit-slider-thumb {
    -webkit-appearance: none;
    width: 12px; height: 12px;
    border-radius: 50%;
    background: #fff;
    cursor: pointer;
  }

  .time {
    font-size: 0.78rem;
    color: rgba(255,255,255,0.75);
    font-variant-numeric: tabular-nums;
    white-space: nowrap;
    padding-left: 0.25rem;
  }

  /* ── Quality picker ───────────────────────────────────── */
  .quality-picker {
    position: relative;
  }

  .quality-btn {
    gap: 0.3rem;
    font-size: 0.72rem;
    font-weight: 600;
    color: rgba(255,255,255,0.85);
  }

  .quality-label {
    font-size: 0.72rem;
    font-weight: 600;
    letter-spacing: 0.01em;
  }

  /* Active state for the sleep-timer button — coloured outline tells the
     user a timer is running without taking the button out of the row. */
  .sleep-btn.active, .lit-btn.active {
    color: #7c6af7;
    border-color: rgba(124,106,247,0.4);
    background: rgba(124,106,247,0.12);
  }

  .quality-menu {
    position: absolute;
    bottom: calc(100% + 8px);
    right: 0;
    background: rgba(15,15,25,0.95);
    border: 1px solid rgba(255,255,255,0.12);
    border-radius: 8px;
    padding: 0.35rem;
    display: flex;
    flex-direction: column;
    min-width: 160px;
    z-index: 30;
    backdrop-filter: blur(12px);
    box-shadow: 0 4px 24px rgba(0,0,0,0.5);
  }

  .quality-option {
    background: none;
    border: none;
    color: rgba(255,255,255,0.8);
    cursor: pointer;
    padding: 0.45rem 0.75rem;
    border-radius: 5px;
    text-align: left;
    font-size: 0.8rem;
    transition: background 0.1s, color 0.1s;
    white-space: nowrap;
  }
  .quality-option:hover { background: rgba(255,255,255,0.1); color: #fff; }
  .quality-option.active { color: #7c6af7; font-weight: 600; }
  .quality-option:disabled, .bottom-sheet-option:disabled { opacity: 0.5; cursor: default; }
  .night-option { border-top: 1px solid rgba(255,255,255,0.12); border-radius: 0 0 5px 5px; margin-top: 0.25rem; }
  .night-option:first-child { border-top: none; border-radius: 5px; margin-top: 0; }
  .night-hint { display: block; font-size: 0.7rem; font-weight: 400; color: rgba(255,255,255,0.55); }

  .chapter-menu { min-width: 240px; max-height: 280px; overflow-y: auto; }
  .chapter-menu .quality-option {
    display: grid;
    grid-template-columns: auto 1fr auto;
    gap: 0.5rem;
    align-items: baseline;
  }
  .chapter-menu.with-thumbs { min-width: 320px; max-height: 360px; }
  .chapter-menu.with-thumbs .quality-option {
    grid-template-columns: auto auto 1fr auto;
    align-items: center;
  }
  .chapter-thumb {
    width: 80px; height: 45px;
    object-fit: cover;
    border-radius: 3px;
    background: rgba(255,255,255,0.06);
    display: block;
  }
  .chapter-num { color: rgba(255,255,255,0.45); font-variant-numeric: tabular-nums; }
  .chapter-title { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .chapter-time { color: rgba(255,255,255,0.45); font-size: 0.7rem; font-variant-numeric: tabular-nums; }

  /* ── Marker editor (admin) ───────────────────────────── */
  .marker-menu { min-width: 280px; padding: 0.5rem; gap: 0.4rem; }
  .marker-row {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
    padding: 0.5rem;
    border-radius: 6px;
    background: rgba(255,255,255,0.03);
    border: 1px solid rgba(255,255,255,0.06);
  }
  .marker-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .marker-kind {
    color: #fff;
    font-size: 0.8rem;
    font-weight: 600;
    letter-spacing: 0.02em;
  }
  .marker-src {
    color: rgba(255,255,255,0.55);
    font-size: 0.65rem;
    text-transform: uppercase;
    letter-spacing: 0.08em;
  }
  .marker-src.none { color: rgba(255,255,255,0.3); }
  .marker-times { display: flex; gap: 0.35rem; }
  .marker-set {
    flex: 1;
    background: rgba(255,255,255,0.06);
    border: 1px solid rgba(255,255,255,0.1);
    color: rgba(255,255,255,0.85);
    cursor: pointer;
    padding: 0.35rem 0.5rem;
    border-radius: 5px;
    font-size: 0.72rem;
    font-variant-numeric: tabular-nums;
    transition: background 0.1s, border-color 0.1s;
  }
  .marker-set:hover { background: rgba(124,106,247,0.25); border-color: rgba(124,106,247,0.5); }
  .marker-actions { display: flex; gap: 0.35rem; }
  .marker-save,
  .marker-clear {
    flex: 1;
    border: none;
    padding: 0.4rem 0.5rem;
    border-radius: 5px;
    font-size: 0.75rem;
    font-weight: 600;
    cursor: pointer;
    transition: background 0.1s, opacity 0.1s;
  }
  .marker-save { background: #7c6af7; color: #fff; }
  .marker-save:hover:not(:disabled) { background: #8c7bff; }
  .marker-clear {
    background: rgba(255,90,90,0.15);
    color: #ff8a8a;
    border: 1px solid rgba(255,90,90,0.25);
  }
  .marker-clear:hover:not(:disabled) { background: rgba(255,90,90,0.25); }
  .marker-save:disabled,
  .marker-clear:disabled { opacity: 0.5; cursor: not-allowed; }
  .marker-error {
    color: #ff8a8a;
    font-size: 0.72rem;
    padding: 0.25rem 0.35rem;
  }
  .marker-hint {
    color: rgba(255,255,255,0.45);
    font-size: 0.68rem;
    line-height: 1.35;
    padding: 0.25rem 0.35rem;
  }

  /* ── Next episode ─────────────────────────────────────── */
  .skip-marker-wrap {
    position: absolute;
    bottom: 5rem;
    right: 1.5rem;
    z-index: 21;
    display: flex;
    flex-direction: column;
    align-items: flex-end;
    gap: 0.4rem;
    animation: skip-marker-slide 220ms cubic-bezier(0.2, 0.8, 0.2, 1);
  }
  @keyframes skip-marker-slide {
    from { opacity: 0; transform: translateX(40px); }
    to   { opacity: 1; transform: translateX(0); }
  }
  .skip-marker {
    padding: 0.6rem 1.1rem;
    background: rgba(15,15,25,0.85);
    border: 1px solid rgba(255,255,255,0.18);
    border-radius: 8px;
    color: #fff;
    font-size: 0.85rem;
    font-weight: 600;
    cursor: pointer;
    backdrop-filter: blur(8px);
    transition: background 0.12s, border-color 0.12s;
  }
  .skip-marker:hover {
    background: rgba(124,106,247,0.9);
    border-color: rgba(124,106,247,0.9);
  }
  /* Smaller, lower-contrast pref toggle. Sits right under the main
     button so the user discovers it at the moment it's most useful. */
  .skip-marker-pref {
    padding: 0.3rem 0.7rem;
    background: rgba(15,15,25,0.75);
    border: 1px solid rgba(255,255,255,0.1);
    border-radius: 6px;
    color: rgba(255,255,255,0.7);
    font-size: 0.7rem;
    font-weight: 500;
    cursor: pointer;
    backdrop-filter: blur(8px);
    transition: background 0.12s, border-color 0.12s, color 0.12s;
  }
  .skip-marker-pref:hover {
    color: #fff;
    border-color: rgba(255,255,255,0.25);
  }
  .skip-marker-pref.active {
    color: #7c6af7;
    border-color: rgba(124,106,247,0.4);
    background: rgba(124,106,247,0.18);
  }

  .next-episode {
    position: absolute;
    bottom: 5rem;
    right: 1.5rem;
    background: rgba(15,15,25,0.9);
    border: 1px solid rgba(255,255,255,0.1);
    border-radius: 10px;
    padding: 0.75rem 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
    z-index: 20;
    backdrop-filter: blur(8px);
  }
  .next-label {
    font-size: 0.65rem;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: #7c6af7;
    font-weight: 700;
  }
  .next-title {
    font-size: 0.8rem;
    color: #eeeef8;
    font-weight: 500;
    max-width: 200px;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .next-btn {
    align-self: flex-end;
    padding: 0.3rem 0.7rem;
    background: #7c6af7;
    border-radius: 6px;
    color: #fff;
    font-size: 0.75rem;
    font-weight: 600;
    text-decoration: none;
    transition: background 0.12s;
  }
  .next-btn:hover { background: #8f7ef9; }
  .next-cancel {
    align-self: flex-end;
    padding: 0.25rem 0.6rem;
    background: transparent;
    border: 1px solid rgba(255,255,255,0.18);
    border-radius: 6px;
    color: rgba(255,255,255,0.7);
    font-size: 0.7rem;
    cursor: pointer;
    transition: background 0.12s, color 0.12s;
  }
  .next-cancel:hover { background: rgba(255,255,255,0.08); color: #fff; }

  /* ── Loading / error ─────────────────────────────────── */
  .center-msg {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 1rem;
    color: #eeeef8;
  }
  .err-text { font-size: 0.9rem; color: #fca5a5; margin: 0; }

  .blocked-icon { color: #facc15; opacity: 0.9; }
  .blocked-title { font-size: 1.05rem; font-weight: 600; color: #f4f4fb; margin: 0; }
  .blocked-text {
    font-size: 0.88rem; color: #b7b7c8; margin: 0;
    max-width: 28rem; line-height: 1.5; text-align: center;
  }
  /* Probe forensics under the damaged-file message (admins only — the
     server omits integrity_detail for non-admins). */
  .damaged-detail { font-size: 0.72rem; opacity: 0.6; max-width: 34rem; }

  .spinner {
    width: 36px; height: 36px;
    border: 3px solid rgba(255,255,255,0.15);
    border-top-color: #7c6af7;
    border-radius: 50%;
    animation: spin 0.8s linear infinite;
  }
  @keyframes spin { to { transform: rotate(360deg); } }

  .tonemap-banner {
    position: absolute;
    top: 12px;
    left: 50%;
    transform: translateX(-50%);
    background: rgba(0, 0, 0, 0.8);
    color: #fbbf24;
    font-size: 0.8rem;
    padding: 8px 16px;
    border-radius: 6px;
    border: 1px solid rgba(251, 191, 36, 0.3);
    z-index: 20;
    max-width: 90%;
    text-align: center;
    pointer-events: none;
    animation: fadeout 0s 10s forwards;
  }
  @keyframes fadeout { to { opacity: 0; } }

  .cast-overlay {
    position: absolute;
    top: 50%;
    left: 50%;
    transform: translate(-50%, calc(-50% + 3rem));
    padding: 0.4rem 0.9rem;
    border-radius: 999px;
    background: rgba(0, 0, 0, 0.6);
    color: #fff;
    font-size: 0.9rem;
    pointer-events: none;
    z-index: 5;
  }
  .buffer-overlay {
    position: absolute;
    inset: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    pointer-events: none;
    z-index: 5;
  }

  /* ── Subtitle size control ─────────────────────────── */
  .subtitle-size-row {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    padding: 0.5rem 0.75rem;
    border-top: 1px solid rgba(255,255,255,0.08);
    margin-top: 0.25rem;
  }
  .subtitle-size-label {
    font-size: 0.72rem;
    color: rgba(255,255,255,0.5);
    margin-right: 0.25rem;
  }
  .subtitle-size-btn {
    background: rgba(255,255,255,0.08);
    border: 1px solid rgba(255,255,255,0.12);
    color: rgba(255,255,255,0.7);
    border-radius: 4px;
    padding: 0.2rem 0.5rem;
    font-size: 0.7rem;
    cursor: pointer;
  }
  .subtitle-size-btn.active {
    background: #7c6af7;
    border-color: #7c6af7;
    color: #fff;
  }
  .subtitle-delay-value {
    font-size: 0.72rem;
    color: rgba(255,255,255,0.7);
    min-width: 2.5rem;
    text-align: center;
    font-variant-numeric: tabular-nums;
  }
  /* Sync: four steps, the value, Reset, and the admin's server row. */
  .subtitle-sync-row { flex-wrap: wrap; }
  .subtitle-size-btn:disabled { opacity: 0.45; cursor: default; }

  /* ── Detail view (shows / seasons) ───────────────── */
  .detail-page {
    position: fixed; inset: 0;
    background: var(--bg-primary);
    overflow-y: auto;
    color: var(--text-primary);
  }
  .detail-hero {
    position: relative;
    width: 100%; height: 340px;
    background-size: cover;
    background-position: center top;
  }
  .detail-hero-fade {
    position: absolute; inset: 0;
    background: linear-gradient(to bottom, transparent 30%, var(--bg-primary) 100%);
  }
  .detail-content {
    position: relative;
    max-width: 900px;
    margin: -100px auto 0;
    padding: 0 2rem 3rem;
    z-index: 1;
  }
  .detail-content.no-hero {
    margin-top: 2rem;
  }
  .detail-back {
    display: inline-flex; align-items: center; gap: 0.35rem;
    background: none; border: none;
    color: var(--text-secondary); font-size: 0.8rem;
    cursor: pointer; margin-bottom: 1.25rem;
    padding: 0;
  }
  .detail-back:hover { color: var(--text-primary); }

  .detail-header {
    display: flex; gap: 1.5rem;
    margin-bottom: 2rem;
  }
  .detail-poster {
    width: 160px; height: auto;
    border-radius: 8px;
    object-fit: cover;
    flex-shrink: 0;
    box-shadow: 0 4px 24px var(--shadow);
  }
  .detail-meta { flex: 1; min-width: 0; }
  .detail-title {
    font-size: 1.6rem; font-weight: 700;
    letter-spacing: -0.02em;
    margin: 0 0 0.5rem;
  }
  .detail-linked { margin: 0.35rem 0; }
  .detail-tags {
    display: flex; flex-wrap: wrap; gap: 0.3rem 0.75rem;
    font-size: 0.8rem; color: var(--text-muted);
    margin-bottom: 0.4rem;
  }
  .rate-star { color: var(--text-muted); }
  /* Gold alone fades on a light page: a dark edge there, none in dark mode. */
  .rate-star.lit {
    color: #f5c518;
    -webkit-text-stroke: 1px color-mix(in srgb, transparent var(--dark-share), var(--warning));
  }
  /* IMDb / Rotten Tomatoes / Metacritic scores; the IMDb one links out. */
  .ext-rating { color: var(--text-muted); text-decoration: none; white-space: nowrap; }
  a.ext-rating:hover { color: var(--text-secondary); text-decoration: underline; }
  /* Integrity-probe verdict badge (same hue family as .ep-kind-movie). The
     title attribute carries the probe detail for admins. */
  .damaged-pill {
    display: inline-flex; align-items: center;
    padding: 0.05rem 0.5rem 0.1rem;
    background: #d63031; color: white;
    border-radius: 999px;
    font-size: 0.65rem; font-weight: 700;
    text-transform: uppercase; letter-spacing: 0.04em;
    cursor: help;
  }
  .detail-genres { font-size: 0.78rem; color: var(--text-muted); margin-bottom: 0.75rem; }
  /* Clear logo in place of the text title: bounded so a tall logo doesn't
     push the meta down and a wide one doesn't overflow. */
  .detail-title-logo { line-height: 0; }
  .detail-logo {
    display: block;
    max-width: min(420px, 100%); max-height: 120px;
    width: auto; height: auto; object-fit: contain;
    filter: drop-shadow(0 2px 8px rgba(0, 0, 0, 0.45));
  }
  .detail-studios { font-size: 0.78rem; color: var(--text-muted); margin: -0.5rem 0 0.75rem; }
  .detail-studios a { color: var(--text-secondary); text-decoration: none; }
  .detail-studios a:hover { color: var(--text-primary); text-decoration: underline; }
  .detail-summary {
    font-size: 0.82rem; color: var(--text-secondary);
    line-height: 1.6; margin: 0;
    display: -webkit-box;
    -webkit-line-clamp: 4;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }

  .cast-strip { margin-bottom: 2rem; }
  .chapter-strip { margin-bottom: 2rem; }
  .chapter-row {
    display: flex; gap: 0.75rem;
    overflow-x: auto;
    padding-bottom: 0.5rem;
    scrollbar-width: thin;
  }
  .chapter-card {
    flex: 0 0 auto;
    width: 176px;
    display: flex; flex-direction: column; gap: 0.25rem;
    padding: 0; border: none; background: none;
    color: inherit; font: inherit; text-align: left;
    cursor: pointer;
  }
  .chapter-card img, .chapter-card-empty {
    width: 176px; height: 99px;
    object-fit: cover;
    border-radius: 6px;
    background: var(--bg-hover);
    display: block;
    transition: outline-color 0.12s;
    outline: 2px solid transparent;
  }
  .chapter-card:hover img, .chapter-card:focus-visible img { outline-color: var(--accent); }
  .chapter-card-title {
    font-size: 0.78rem; color: var(--text-primary);
    overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  }
  .chapter-card-time { font-size: 0.7rem; color: var(--text-muted); font-variant-numeric: tabular-nums; }
  .cast-heading {
    font-size: 0.85rem; font-weight: 600;
    color: var(--text-secondary);
    margin: 0 0 0.75rem; letter-spacing: 0.02em;
  }
  .cast-row {
    display: flex; gap: 0.75rem;
    overflow-x: auto; padding-bottom: 0.5rem;
    scrollbar-width: thin;
  }
  .cast-card {
    flex: 0 0 110px;
    text-decoration: none; color: inherit;
    display: flex; flex-direction: column;
    transition: transform 0.15s ease;
  }
  .cast-card:hover { transform: translateY(-2px); }
  .cast-photo {
    width: 110px; height: 165px;
    border-radius: 6px;
    object-fit: cover;
    background: var(--bg-secondary);
    margin-bottom: 0.4rem;
  }
  .cast-photo-placeholder {
    display: flex; align-items: center; justify-content: center;
    font-size: 2rem; font-weight: 600;
    color: var(--text-muted);
  }
  .cast-name {
    font-size: 0.78rem; font-weight: 500;
    color: var(--text-primary);
    line-height: 1.25;
    overflow: hidden; text-overflow: ellipsis;
    display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical;
  }
  .cast-role {
    font-size: 0.72rem; color: var(--text-muted);
    line-height: 1.25; margin-top: 0.15rem;
    overflow: hidden; text-overflow: ellipsis;
    display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical;
  }

  /* Season tabs */
  .season-tabs {
    display: flex; gap: 0.25rem;
    margin-bottom: 1.25rem;
    overflow-x: auto;
    scrollbar-width: none;
  }
  .season-tabs::-webkit-scrollbar { display: none; }
  .season-tab {
    padding: 0.4rem 0.9rem;
    background: var(--input-bg);
    border: 1px solid var(--border);
    border-radius: 6px;
    color: var(--text-muted); font-size: 0.78rem; font-weight: 500;
    cursor: pointer; white-space: nowrap;
    transition: all 0.12s;
  }
  .season-tab:hover { color: var(--text-secondary); border-color: var(--border-strong); }
  .season-tab.active {
    background: var(--accent-bg);
    border-color: var(--accent);
    color: var(--accent-text);
  }
  .season-dropdown {
    margin-bottom: 1.25rem;
  }
  .season-dropdown select {
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 6px;
    color: var(--text-primary);
    font-size: 0.82rem;
    font-weight: 500;
    padding: 0.45rem 2rem 0.45rem 0.75rem;
    cursor: pointer;
    appearance: none;
    background-image: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' width='12' height='12' fill='%23777' viewBox='0 0 16 16'%3E%3Cpath d='M8 11L3 6h10z'/%3E%3C/svg%3E");
    background-repeat: no-repeat;
    background-position: right 0.6rem center;
  }
  .season-dropdown select:focus {
    outline: none;
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-bg);
  }
  .season-dropdown select option {
    background: var(--bg-elevated);
    color: var(--text-primary);
  }

  /* Episode list */
  .episode-list {
    display: flex; flex-direction: column;
  }
  .episode-row {
    display: flex; align-items: flex-start; gap: 1rem;
    padding: 0.85rem 0.5rem;
    border-bottom: 1px solid var(--border);
    text-decoration: none; color: inherit;
    transition: background 0.1s;
  }
  .episode-row:hover { background: var(--bg-hover); }
  .ep-number {
    min-width: 2rem; flex-shrink: 0; white-space: nowrap; /* "1–2" for a multi-episode file */
    font-size: 0.85rem; font-weight: 600;
    color: var(--text-muted); text-align: center;
    padding-top: 0.1rem;
  }
  .ep-info { flex: 1; min-width: 0; }
  .ep-title {
    font-size: 0.88rem; font-weight: 500;
    color: var(--text-primary); margin-bottom: 0.2rem;
  }
  .ep-summary {
    font-size: 0.75rem; color: var(--text-muted);
    line-height: 1.5;
    display: -webkit-box;
    -webkit-line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .ep-duration {
    font-size: 0.75rem; color: var(--text-muted);
    flex-shrink: 0; padding-top: 0.15rem;
  }
  .ep-empty {
    padding: 2rem; text-align: center;
    font-size: 0.85rem; color: var(--text-muted);
  }
  /* Watched-treatment for the episode row: dim the whole row so a
     finished episode is obvious at a glance even without focusing on
     the inline pill. Pill itself stays full-opacity (overridden
     below) so it remains the obvious affordance. Matches Plex /
     Jellyfin convention. */
  .episode-row.ep-watched { opacity: 0.55; }
  .episode-row.ep-watched:hover { opacity: 0.85; }
  .ep-watched-pill {
    display: inline-flex; align-items: center; gap: 0.25rem;
    margin-left: 0.5rem;
    padding: 0.05rem 0.45rem 0.1rem;
    background: var(--accent); color: white;
    border-radius: 999px;
    font-size: 0.65rem; font-weight: 600;
    text-transform: uppercase; letter-spacing: 0.04em;
    vertical-align: middle;
    opacity: 1;
  }
  .episode-row.ep-watched .ep-watched-pill { opacity: 1; }
  /* Anime episode-subtype badges. OVA / ONA / Special / Movie
     are visually distinct from the watched pill so the eye can
     scan the kind column at a glance — different hue per subtype
     lets a Specials cluster pop without reading every label. */
  .ep-kind-pill {
    display: inline-block;
    margin-left: 0.5rem;
    padding: 0.05rem 0.45rem 0.1rem;
    border-radius: 999px;
    font-size: 0.6rem; font-weight: 700;
    letter-spacing: 0.04em;
    vertical-align: middle;
    color: var(--text-primary);
    background: var(--bg-hover); /* PV, OAD: no color of their own */
  }
  .ep-kind-pill:is(.ep-kind-ova, .ep-kind-ona, .ep-kind-special, .ep-kind-movie) { color: white; }
  .ep-kind-pill.ep-kind-ova     { background: #6c5ce7; } /* purple */
  .ep-kind-pill.ep-kind-ona     { background: #00b894; } /* teal */
  .ep-kind-pill.ep-kind-special { background: #e17055; } /* coral */
  .ep-kind-pill.ep-kind-movie   { background: #d63031; } /* red */
  /* In-progress bar under the title for episodes the user has
     started but not finished. Hidden for watched episodes. */
  .ep-progress {
    margin-top: 0.4rem;
    height: 3px; width: 100%;
    background: var(--bg-elevated);
    border-radius: 2px;
    overflow: hidden;
  }
  .ep-progress-fill {
    height: 100%;
    background: var(--accent);
    border-radius: 2px;
  }

  /* Episode-row quick watched toggle: a sibling of the row link, pinned
     to the row's right edge (the link reserves room for it). Stays full
     opacity on dimmed watched rows. */
  .episode-row-wrap { position: relative; }
  .episode-row.has-watch-toggle { padding-right: 2.9rem; }
  .ep-watch-toggle {
    position: absolute;
    top: 0.8rem;
    right: 0.6rem;
    display: flex; align-items: center; justify-content: center;
    width: 26px; height: 26px;
    padding: 0;
    border-radius: 50%;
    border: 1.5px solid var(--border-strong);
    background: transparent;
    color: var(--text-muted);
    cursor: pointer;
    transition: background 0.12s, color 0.12s, border-color 0.12s;
  }
  .ep-watch-toggle:hover:not(:disabled) { border-color: var(--accent); color: var(--text-primary); }
  .ep-watch-toggle.on { background: var(--accent); border-color: var(--accent); color: #fff; }
  .ep-watch-toggle:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
  .ep-watch-toggle:disabled { opacity: 0.6; cursor: progress; }
  /* Admin: edit an episode's metadata, left of the watched toggle (the row
     reserves room for both; under it overflowed rows without a thumbnail). */
  .episode-row-wrap.has-edit .episode-row.has-watch-toggle { padding-right: 4.8rem; }
  .ep-edit-btn {
    position: absolute;
    top: 0.8rem;
    right: 2.55rem;
    display: flex; align-items: center; justify-content: center;
    width: 26px; height: 26px;
    padding: 0;
    border-radius: 50%;
    border: 1px solid transparent;
    background: transparent;
    color: var(--text-muted);
    cursor: pointer;
  }
  .ep-edit-btn:hover { border-color: var(--border-strong); color: var(--text-primary); }
  .ep-edit-btn:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }

  /* The detail page's action row: Play, Play on, Mark watched, Download,
     Report a problem, Request seasons. The row owns the spacing; every
     button in it is --detail-action-h tall (the components read the same
     variable for their detail variant). */
  .detail-actions {
    --detail-action-h: 2.25rem;
    display: flex; flex-wrap: wrap; align-items: center;
    gap: 0.5rem;
    margin-top: 1rem;
  }

  /* Watched toggle / "Mark all" buttons beside Play on the detail page. */
  .mark-watched-btn {
    display: inline-flex; align-items: center; gap: 0.35rem;
    height: var(--detail-action-h);
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 6px;
    color: var(--text-secondary); font-size: 0.8rem; font-weight: 500;
    cursor: pointer; padding: 0 0.9rem;
    transition: all 0.12s;
  }
  .mark-watched-btn:hover:not(:disabled) { color: var(--text-primary); border-color: var(--accent); background: var(--bg-hover); }
  .mark-watched-btn.is-watched { color: var(--accent-text, var(--accent)); border-color: var(--accent); }
  .mark-watched-btn:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
  .mark-watched-btn:disabled { opacity: 0.55; cursor: progress; }

  .play-btn {
    display: inline-flex; align-items: center; gap: 0.5rem;
    height: var(--detail-action-h);
    background: var(--accent);
    border: none;
    border-radius: 6px;
    color: white; font-size: 0.95rem; font-weight: 600;
    cursor: pointer; padding: 0 1.4rem;
    transition: filter 0.12s, background 0.12s, transform 0.12s;
  }
  .play-btn:hover { filter: brightness(1.1); }
  :global([data-theme="light"]) .play-btn:hover { filter: none; background: var(--accent-hover); }
  .play-btn:active { transform: scale(0.98); }

  /* Item tools row below the cast: admin buttons, episode order, watching
     status, tracker links. Same idea as .detail-actions, one size down. */
  .detail-tools {
    --detail-tool-h: 1.75rem;
    display: flex; flex-wrap: wrap; align-items: center;
    gap: 0.4rem;
    margin-bottom: 1.5rem;
  }

  .fix-match-btn {
    display: inline-flex; align-items: center; gap: 0.35rem;
    height: var(--detail-tool-h);
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 6px;
    color: var(--text-muted); font-size: 0.75rem; font-weight: 500;
    cursor: pointer; padding: 0 0.7rem;
    transition: all 0.12s;
  }
  .fix-match-btn:hover { color: var(--text-secondary); border-color: var(--border-strong); background: var(--bg-hover); }
  .fix-match-btn:disabled { opacity: 0.55; cursor: not-allowed; }
  .in-collections { display: flex; align-items: center; flex-wrap: wrap; gap: 0.4rem; margin-bottom: 1.25rem; }
  .in-collections-label { font-size: 0.72rem; color: var(--text-muted); margin-right: 0.2rem; }
  .collection-chip {
    font-size: 0.74rem; color: var(--accent-text); text-decoration: none;
    background: var(--accent-bg); border: 1px solid rgba(124,106,247,0.25);
    border-radius: 999px; padding: 0.2rem 0.65rem;
  }
  .collection-chip:hover { background: rgba(124,106,247,0.2); }
  /* Spin the refresh icon while the request is in flight. SVG is
     the first child of the button — `> svg:first-child` keeps the
     selector tight enough that other admin buttons that happen to
     lead with an SVG don't get rotated. */
  .fix-match-btn.refreshing > svg:first-child {
    animation: refresh-spin 1s linear infinite;
  }
  @keyframes refresh-spin { from { transform: rotate(0deg); } to { transform: rotate(360deg); } }

  /* External tracker deep-links. Brand colours per provider so they
     read as third-party affordances rather than admin controls. */
  .external-links {
    display: inline-flex;
    gap: 0.4rem;
  }
  .external-link {
    display: inline-flex; align-items: center;
    height: var(--detail-tool-h);
    padding: 0 0.7rem;
    border-radius: 6px;
    font-size: 0.7rem; font-weight: 600;
    letter-spacing: 0.02em;
    text-decoration: none;
    color: white;
    transition: filter 0.12s;
  }
  .external-link:hover { filter: brightness(1.15); }
  .external-link--anilist { background: #02a9ff; }     /* AniList brand blue */
  .external-link--mal     { background: #2e51a2; }     /* MAL brand navy */

  /* Per-user watching-status dropdown. Inline with the action-button
     row, but visually distinct (pill-shaped, accent-bordered) so
     users register it as a state control rather than another
     one-shot button. */
  .watch-status-control {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    height: var(--detail-tool-h);
    padding: 0 0.7rem 0 0.85rem;
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 6px;
  }
  .watch-status-label {
    font-size: 0.7rem; font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-muted);
  }
  .watch-status-select {
    background: transparent;
    border: none;
    color: var(--text-primary);
    font-size: 0.8rem;
    font-weight: 500;
    cursor: pointer;
    padding: 0.15rem 0.25rem;
  }
  .watch-status-select:disabled { opacity: 0.55; cursor: not-allowed; }
  .watch-status-select:focus { outline: 1px solid var(--accent); outline-offset: 2px; }

  .download-btn {
    display: inline-flex; align-items: center; gap: 0.35rem;
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 6px;
    color: var(--text-muted); font-size: 0.75rem; font-weight: 500;
    cursor: pointer; padding: 0.35rem 0.7rem;
    margin-bottom: 1.5rem;
    text-decoration: none;
    transition: all 0.12s;
  }
  .download-btn:hover { color: var(--text-secondary); border-color: var(--border-strong); background: var(--bg-hover); }

  /* Match modal overlay */
  .match-overlay {
    position: fixed; inset: 0;
    background: rgba(0,0,0,0.7);
    z-index: 100;
    display: flex; align-items: center; justify-content: center;
    padding: 1rem;
  }
  .match-modal {
    background: var(--bg-elevated);
    border: 1px solid var(--border-strong);
    border-radius: 12px;
    width: 100%; max-width: 520px; max-height: 80vh;
    display: flex; flex-direction: column;
    padding: 1.5rem;
    overflow: hidden;
  }
  .match-modal h2 {
    font-size: 1.1rem; font-weight: 700; color: var(--text-primary);
    margin: 0 0 0.25rem;
  }
  .match-hint {
    font-size: 0.75rem; color: var(--text-muted); margin: 0 0 1rem;
  }
  .match-search-form {
    display: flex; gap: 0.5rem; margin-bottom: 0.75rem;
  }
  .match-input {
    flex: 1;
    background: var(--input-bg);
    border: 1px solid var(--border);
    border-radius: 7px;
    padding: 0.45rem 0.7rem;
    font-size: 0.85rem; color: var(--text-primary);
    outline: none;
  }
  .match-input:focus { border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-bg); }
  .match-year-input { flex: 0 0 5rem; text-align: center; }
  .match-search-btn {
    padding: 0.45rem 0.8rem;
    background: var(--accent); border: none; border-radius: 7px;
    color: #fff; font-size: 0.8rem; font-weight: 600;
    cursor: pointer; white-space: nowrap;
  }
  .match-search-btn:hover { background: var(--accent-hover); }
  .match-search-btn:disabled { opacity: 0.5; cursor: not-allowed; }
  .match-error {
    font-size: 0.78rem; color: var(--error);
    padding: 0.4rem 0; margin-bottom: 0.5rem;
  }
  .match-results {
    flex: 1; overflow-y: auto; min-height: 0;
    display: flex; flex-direction: column; gap: 0.25rem;
    margin-bottom: 1rem;
  }
  .match-result {
    display: flex; align-items: flex-start; gap: 0.75rem;
    padding: 0.65rem 0.5rem;
    background: none; border: 1px solid transparent;
    border-radius: 8px; cursor: pointer;
    text-align: left; color: inherit;
    transition: all 0.1s;
  }
  .match-result:hover { background: var(--bg-hover); border-color: var(--border); }
  .match-result:disabled { opacity: 0.5; cursor: wait; }
  .match-poster {
    width: 48px; height: 72px; object-fit: cover;
    border-radius: 4px; flex-shrink: 0;
    background: var(--bg-elevated);
  }
  .match-poster-blank {
    width: 48px; height: 72px;
    border-radius: 4px; flex-shrink: 0;
    background: var(--bg-elevated);
  }
  .match-result-info { flex: 1; min-width: 0; }
  .match-result-title { font-size: 0.85rem; font-weight: 500; color: var(--text-primary); }
  .match-result-meta {
    display: flex; gap: 0.5rem;
    font-size: 0.75rem; color: var(--text-secondary);
    margin-top: 0.15rem;
  }
  .match-result-summary {
    font-size: 0.72rem; color: var(--text-muted); line-height: 1.5;
    margin-top: 0.3rem;
    display: -webkit-box;
    -webkit-line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .match-empty {
    padding: 1.5rem; text-align: center;
    font-size: 0.8rem; color: var(--text-secondary);
  }
  .match-cancel {
    align-self: flex-end;
    background: none; border: 1px solid var(--border);
    border-radius: 6px; padding: 0.35rem 0.8rem;
    color: var(--text-secondary); font-size: 0.78rem; cursor: pointer;
  }
  .match-cancel:hover { color: var(--text-primary); border-color: var(--border-strong); }

  .fix-match-btn--danger { color: var(--error); border-color: rgba(204,102,102,0.3); }
  .fix-match-btn--danger:hover { color: var(--error); border-color: rgba(232,136,136,0.5); }

  .poster-modal { max-width: 980px; }
  .poster-modal h2 {
    display: flex; align-items: baseline; gap: 0.6rem; flex-wrap: wrap;
  }
  .poster-back {
    background: none; border: none; color: var(--accent-ink);
    font-size: 0.78rem; cursor: pointer; padding: 0;
  }
  .poster-back:hover { text-decoration: underline; }

  .poster-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(140px, 1fr));
    gap: 0.75rem;
    margin: 0.6rem 0 1rem;
    max-height: 60vh;
    overflow-y: auto;
    padding-right: 0.4rem;
  }
  .poster-tile {
    position: relative;
    background: var(--bg-subtle);
    border: 2px solid transparent;
    border-radius: 6px;
    padding: 0;
    cursor: pointer;
    overflow: hidden;
    transition: border-color 0.12s, transform 0.12s;
  }
  .poster-tile:hover { border-color: var(--accent); transform: scale(1.02); }
  .poster-tile:disabled { opacity: 0.5; cursor: wait; }
  .poster-tile img {
    width: 100%; aspect-ratio: 2/3; object-fit: cover; display: block;
  }
  .poster-meta {
    position: absolute; left: 0; right: 0; bottom: 0;
    display: flex; justify-content: space-between;
    padding: 0.25rem 0.4rem;
    background: linear-gradient(transparent, rgba(0,0,0,0.85));
    color: #fff;
    font-size: 0.7rem;
  }
  .poster-lang { font-weight: 700; letter-spacing: 0.5px; }
  .poster-dims { opacity: 0.85; }

  .poster-paste-h {
    font-size: 0.78rem;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--text-muted);
    margin: 0.5rem 0 0.5rem;
    font-weight: 600;
  }
  .poster-paste-hint {
    color: var(--text-muted);
    font-size: 0.75rem;
    line-height: 1.5;
    margin: 0 0 0.6rem;
  }
  .poster-paste-form { display: flex; gap: 0.5rem; margin-bottom: 0.75rem; }
  .poster-paste-input {
    flex: 1;
    padding: 0.55rem 0.75rem;
    background: var(--bg-primary);
    border: 1px solid var(--border-strong);
    border-radius: 6px;
    color: var(--text-primary);
    font-size: 0.85rem;
    outline: none;
    box-sizing: border-box;
  }
  .poster-paste-input:focus { border-color: rgba(124,106,247,0.5); }
  .poster-paste-btn {
    padding: 0.55rem 1rem;
    background: var(--accent);
    color: #fff;
    border: none;
    border-radius: 6px;
    font-size: 0.85rem;
    font-weight: 500;
    cursor: pointer;
  }
  .poster-paste-btn:hover:not(:disabled) { background: #6b5ce6; }
  .poster-paste-btn:disabled { opacity: 0.5; cursor: not-allowed; }

  /* ── Photo viewer ───────────────────────────────────── */
  .photo-viewer {
    position: fixed;
    inset: 0;
    background: #000;
    display: flex;
    align-items: center;
    justify-content: center;
    overflow: hidden;
    cursor: grab;
  }
  .photo-viewer:active { cursor: grabbing; }
  .photo-image {
    max-width: 100%;
    max-height: 100%;
    object-fit: contain;
    user-select: none;
    transition: transform 0.1s ease-out;
  }
  .photo-toolbar {
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.75rem 1rem;
    background: linear-gradient(to bottom, rgba(0,0,0,0.7), transparent);
    z-index: 10;
    opacity: 0;
    transition: opacity 0.3s;
  }
  .photo-viewer:hover .photo-toolbar { opacity: 1; }
  .photo-title {
    flex: 1;
    color: #fff;
    font-size: 0.95rem;
    font-weight: 500;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .photo-btn {
    display: flex;
    align-items: center;
    gap: 0.25rem;
    background: rgba(255,255,255,0.1);
    border: none;
    border-radius: 6px;
    color: #fff;
    padding: 0.4rem 0.6rem;
    cursor: pointer;
    font-size: 0.85rem;
  }
  .photo-btn:hover { background: rgba(255,255,255,0.2); }
  .photo-btn svg { width: 20px; height: 20px; }
  .photo-counter {
    color: rgba(255,255,255,0.6);
    font-size: 0.8rem;
    white-space: nowrap;
  }
  .photo-nav {
    position: absolute;
    top: 50%;
    transform: translateY(-50%);
    background: rgba(0,0,0,0.4);
    border: none;
    border-radius: 50%;
    color: #fff;
    width: 48px;
    height: 48px;
    display: flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    z-index: 10;
    opacity: 0;
    transition: opacity 0.3s, background 0.2s;
  }
  .photo-viewer:hover .photo-nav { opacity: 1; }
  .photo-nav:hover { background: rgba(0,0,0,0.7); }
  .photo-nav-left { left: 1rem; }
  .photo-nav-right { right: 1rem; }

  /* ── Music ──────────────────────────────────────────── */
  .music-scan-btn {
    display: inline-flex; align-items: center; gap: 6px;
    margin: 0 1.5rem 1rem;
    padding: 6px 14px;
    background: transparent;
    border: 1px solid var(--border-strong);
    border-radius: 6px;
    color: color-mix(in srgb, var(--text-primary) 75%, transparent);
    font-size: 0.78rem;
    cursor: pointer;
    transition: border-color 0.15s, color 0.15s;
  }
  .music-scan-btn:hover { border-color: rgba(124,106,247,0.5); color: var(--text-primary); }
  .music-scan-btn.running { opacity: 0.6; cursor: not-allowed; }
  .music-scan-btn:disabled { cursor: not-allowed; }
  .music-album-grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(140px, 1fr));
    gap: 1rem;
    padding: 0 1.5rem 2rem;
  }
  .music-album-card {
    text-decoration: none;
    color: inherit;
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .music-album-card img {
    width: 100%;
    aspect-ratio: 1;
    object-fit: cover;
    border-radius: 8px;
    background: var(--bg-elevated);
  }
  .music-album-blank {
    width: 100%;
    aspect-ratio: 1;
    border-radius: 8px;
    background: var(--bg-elevated);
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 2.5rem;
    color: #333;
  }
  .music-album-title {
    font-size: 0.85rem;
    font-weight: 500;
    color: color-mix(in srgb, #e0e0e0 var(--dark-share), var(--text-primary));
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .music-album-year {
    font-size: 0.75rem;
    color: var(--text-secondary);
  }
  .music-album-card:hover .music-album-title { color: var(--text-primary); }

  /* ── Double-tap ripple ───────────────────────────────── */
  .ripple-overlay {
    position: absolute;
    inset: 0;
    pointer-events: none;
    z-index: 15;
    display: flex;
    align-items: center;
  }
  .ripple-overlay.left { justify-content: flex-start; padding-left: 3rem; }
  .ripple-overlay.right { justify-content: flex-end; padding-right: 3rem; }
  .ripple-circle {
    position: absolute;
    width: 80px;
    height: 80px;
    border-radius: 50%;
    background: rgba(255,255,255,0.15);
    transform: translate(-50%, -50%) scale(0);
    animation: rippleExpand 0.5s ease-out forwards;
  }
  @keyframes rippleExpand {
    0% { transform: translate(-50%, -50%) scale(0); opacity: 1; }
    100% { transform: translate(-50%, -50%) scale(3); opacity: 0; }
  }
  .ripple-label {
    color: #fff;
    font-size: 1.1rem;
    font-weight: 700;
    text-shadow: 0 1px 4px rgba(0,0,0,0.6);
    animation: rippleFade 0.5s ease-out forwards;
  }
  @keyframes rippleFade {
    0% { opacity: 1; transform: scale(1); }
    100% { opacity: 0; transform: scale(1.2); }
  }

  /* ── Touch gesture label ─────────────────────────────── */
  .gesture-label {
    position: absolute;
    top: 50%;
    left: 50%;
    transform: translate(-50%, -50%);
    background: rgba(0,0,0,0.7);
    color: #fff;
    font-size: 1rem;
    font-weight: 600;
    padding: 0.5rem 1rem;
    border-radius: 8px;
    pointer-events: none;
    z-index: 16;
    backdrop-filter: blur(4px);
  }

  /* ── Online subtitle search modal ─────────────────────── */
  .search-online-option {
    border-top: 1px solid rgba(255,255,255,0.08);
    font-weight: 500;
    color: #8ab4ff;
  }
  .subsearch-backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0,0,0,0.72);
    z-index: 90;
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 1rem;
    backdrop-filter: blur(4px);
  }
  .subsearch-modal {
    background: rgba(18,18,28,0.98);
    border: 1px solid rgba(255,255,255,0.08);
    border-radius: 12px;
    width: 100%;
    max-width: 640px;
    max-height: 80vh;
    display: flex;
    flex-direction: column;
    color: #fff;
    overflow: hidden;
  }
  .subsearch-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 1rem 1.25rem 0.5rem;
  }
  .subsearch-header h2 {
    margin: 0;
    font-size: 1.05rem;
    font-weight: 600;
  }
  .subsearch-close {
    background: none;
    border: none;
    color: rgba(255,255,255,0.6);
    font-size: 1.6rem;
    line-height: 1;
    cursor: pointer;
    padding: 0 0.25rem;
  }
  .subsearch-close:hover { color: #fff; }
  .subsearch-form {
    display: flex;
    gap: 0.5rem;
    padding: 0.5rem 1.25rem 0.75rem;
  }
  .subsearch-input {
    flex: 1;
    background: rgba(255,255,255,0.06);
    border: 1px solid rgba(255,255,255,0.1);
    color: #fff;
    padding: 0.5rem 0.75rem;
    border-radius: 6px;
    font-size: 0.9rem;
  }
  .subsearch-lang {
    background: rgba(255,255,255,0.06);
    border: 1px solid rgba(255,255,255,0.1);
    color: #fff;
    padding: 0.5rem;
    border-radius: 6px;
    font-size: 0.9rem;
  }
  .subsearch-submit {
    background: #3b82f6;
    border: none;
    color: #fff;
    padding: 0.5rem 1rem;
    border-radius: 6px;
    cursor: pointer;
    font-size: 0.9rem;
    font-weight: 500;
  }
  .subsearch-submit:disabled { opacity: 0.5; cursor: default; }
  .subsearch-error {
    margin: 0 1.25rem 0.75rem;
    padding: 0.5rem 0.75rem;
    background: rgba(239,68,68,0.15);
    border: 1px solid rgba(239,68,68,0.3);
    border-radius: 6px;
    color: #fca5a5;
    font-size: 0.85rem;
  }
  .subsearch-results {
    overflow-y: auto;
    flex: 1;
    padding: 0 0.5rem 0.75rem;
  }
  .subsearch-empty {
    text-align: center;
    color: rgba(255,255,255,0.5);
    padding: 2rem 0;
    font-size: 0.9rem;
  }
  .subsearch-result {
    display: block;
    width: 100%;
    text-align: left;
    background: transparent;
    border: 1px solid transparent;
    border-radius: 8px;
    color: #fff;
    padding: 0.65rem 0.75rem;
    cursor: pointer;
    margin-bottom: 0.25rem;
  }
  .subsearch-result:hover {
    background: rgba(255,255,255,0.05);
    border-color: rgba(255,255,255,0.1);
  }
  .subsearch-result:disabled { opacity: 0.6; cursor: default; }
  .subsearch-result-top {
    display: flex;
    justify-content: space-between;
    gap: 0.5rem;
    align-items: baseline;
    margin-bottom: 0.25rem;
  }
  .subsearch-result-title {
    font-size: 0.9rem;
    font-weight: 500;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    min-width: 0;
    flex: 1;
  }
  .subsearch-result-lang {
    font-size: 0.75rem;
    text-transform: uppercase;
    color: rgba(255,255,255,0.6);
    letter-spacing: 0.05em;
    flex: none;
  }
  .subsearch-result-meta {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
    font-size: 0.75rem;
    color: rgba(255,255,255,0.55);
  }
  .subsearch-result-downloading {
    font-size: 0.75rem;
    color: #8ab4ff;
    margin-top: 0.25rem;
  }

  /* ── Bottom sheet (mobile menus) ─────────────────────── */
  .bottom-sheet-backdrop {
    position: absolute;
    inset: 0;
    background: rgba(0,0,0,0.5);
    z-index: 40;
    display: flex;
    align-items: flex-end;
    justify-content: center;
  }
  .bottom-sheet {
    background: rgba(15,15,25,0.97);
    border-top-left-radius: 16px;
    border-top-right-radius: 16px;
    width: 100%;
    max-width: 420px;
    max-height: 60vh;
    overflow-y: auto;
    padding: 0.5rem 0 1rem;
    backdrop-filter: blur(16px);
    animation: sheetUp 0.2s ease-out;
  }
  @keyframes sheetUp {
    from { transform: translateY(100%); }
    to { transform: translateY(0); }
  }
  .bottom-sheet-handle {
    width: 36px;
    height: 4px;
    border-radius: 2px;
    background: rgba(255,255,255,0.25);
    margin: 0.5rem auto 0.75rem;
  }
  .bottom-sheet-title {
    font-size: 0.82rem;
    font-weight: 600;
    color: rgba(255,255,255,0.6);
    text-transform: uppercase;
    letter-spacing: 0.06em;
    padding: 0 1.25rem 0.5rem;
  }
  .bottom-sheet-option {
    display: block;
    width: 100%;
    background: none;
    border: none;
    color: rgba(255,255,255,0.85);
    font-size: 0.92rem;
    padding: 0.75rem 1.25rem;
    text-align: left;
    cursor: pointer;
    transition: background 0.12s;
  }
  .bottom-sheet-option:hover { background: rgba(255,255,255,0.06); }
  .bottom-sheet-option.active {
    color: #7c6af7;
    font-weight: 600;
  }

  /* ── Mobile responsive ───────────────────────────────── */
  @media (max-width: 768px), (pointer: coarse) {
    /* Larger touch targets */
    .icon-btn {
      padding: 0.6rem;
      min-width: 44px;
      min-height: 44px;
    }
    .icon-btn.small {
      padding: 0.5rem;
      min-width: 44px;
      min-height: 44px;
    }

    /* Wider seek bar touch target */
    .seek-bar {
      height: 28px;
      padding: 8px 0;
    }
    .seek-track {
      height: 8px;
      border-radius: 4px;
    }
    .seek-thumb {
      width: 18px;
      height: 18px;
    }

    /* Hide volume slider on mobile (replaced by gesture) */
    .volume-slider { display: none; }

    /* Compact controls for smaller screens */
    .top-bar { padding: 0.75rem 1rem; }
    .bottom-bar { padding: 0 1rem 0.75rem; }

    .controls-left, .controls-right { gap: 0; }
    /* More buttons than fit beside the transport: they go below it. */
    .controls-row { flex-wrap: wrap; row-gap: 0; }

    .time { font-size: 0.72rem; }

    .quality-label { display: none; }

    /* Next episode card */
    .next-episode {
      right: 0.75rem;
      bottom: 4.5rem;
    }

    /* Detail page mobile adjustments */
    .detail-content { padding: 0 1rem 2rem; }
    .detail-header { flex-direction: column; gap: 1rem; }
    .detail-poster { width: 120px; }
    .detail-title { font-size: 1.3rem; }
  }

  /* A phone held upright. The app's menu bar sits at the bottom there, over
     the player's own controls. */
  @media (max-width: 768px) {
    :global(body:has(.player-container) .sidebar) { display: none; }
  }
  @media (max-width: 600px) {
    .controls-right { flex-basis: 100%; flex-wrap: wrap; }
    .next-episode, .skip-marker-wrap { bottom: 11rem; }
  }
</style>
