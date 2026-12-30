' PlayerScene controller. itemId is set by the caller before mount;
' on init we fire ItemFetchTask, then route through Playback_Decide
' (for a video, overruled by the server's play decision when it
' answers — Playback_PlanFromServer) to pick one of three paths:
'
'   direct  → file is roku-friendly (mp4 / h264 / aac etc.); hand
'             /media/stream/{file.id} straight to the Video node.
'   remux   → video copy + audio re-encode via the server's ffmpeg
'             session. Output is HLS; we POST /items/{id}/transcode
'             with video_copy=true and feed the playlist URL into
'             the Video node with streamFormat=hls.
'   transcode → full re-encode. Same code path as remux but
'             video_copy=false; server picks bitrate + encoder.
'
' Direct play uses the per-file stream_token (24 h, file_id-bound)
' so a long movie doesn't die at the 1 h access-token expiry.
' Transcode + remux use the per-session token the server returns
' alongside the playlist URL.
'
' Cleanup: when the scene is left (back, EOS, error), if a transcode
' session was started we DELETE it so the server doesn't leave the
' ffmpeg process running until its idle-timeout sweep.
'
' Every request here runs on a Task thread: progress beacons on
' per-request ApiCallTasks, and the calls fired on the way out (the
' final "stopped" beacon, the session DELETE) through MainScene's
' runDetachedCall so they outlive this scene. The render thread never
' touches roUrlTransfer.
'
' Admin Stop (v2.5): the channel has no event-stream subscription, so it
' can't hear the playback.stop event. It learns from the server's
' 403 PLAYBACK_STOPPED instead — on the next "playing" beacon (≤ 10 s),
' on a transcode start / audio re-issue, or, when a direct-play Video
' node errors, from a one-byte probe of the stream URL — then stops and
' shows the admin's message (onAdminStop). A full transcode stopped by an
' admin is only torn down server-side (no 403 window), so it ends like
' any other playback error.
'
' Too many streams (v2.6): an account over its admin-set stream limit is
' refused with 429 TOO_MANY_SESSIONS by the play decision, transcode start
' and the stream routes (seen by the same probe). The server's sentence
' goes up in a "Too many streams" dialog (onStreamLimit) — no retry, no
' fallback.
'
' Versions (v2.6): m.top.fileId picks the version (Versions_Pick, default
' the first). A multi-part movie (files[].part_index) is one version that
' never direct-plays: its session starts from part 1's file_id and the
' server streams every part as one movie (item.duration_ms is the whole).
'
' Server play decision (v2.6): before a video plays, POST
' /items/{id}/playback-decision (onDecisionDone, Playback_PlanFromServer).
' Playback_Decide still picks direct vs. remux; the server can refuse the
' stream (too many streams), demote it to a transcode (the viewer's quality
' profile, bitrate caps), or hand over an optimized version — a pre-made
' MP4 played directly from its stream_url with its own stream_token. A
' failed optimized version falls back once to the source's verdict.
' Progress always reports against the item.
'
' Image subtitles (v2.6): a remux / transcode HLS carries no subtitles, so
' picking an image-based track (PGS, VobSub) while playing through a
' session re-issues it at the playhead with burn_subtitle_stream_index — a
' full re-encode with the subtitle painted in (Subtitles_PickPlan). Off or
' another track re-issues without it; an audio switch keeps it. A refused
' re-issue (400) shows why and keeps the current stream. A re-issued
' session starts at the playhead, so m.streamOffsetMs maps the Video
' node's 0-based clock back to the item's (playheadMs). Direct play leaves
' every track to the firmware, as before.
'
' Night mode (v3.3): this Roku's setting (Prefs_GetNightMode), also in the
' picker. The server filters a session's sound, so both the play decision
' and the session start ask for it (NightMode.brs), and m.nightActive, what
' the picker shows, is only ever the session's own answer. Switching it asks
' for a new decision while the video plays on, then restarts the stream at
' the playhead: as a session (startNightSwitch, landing in
' onTranscodeTaskState like a track switch), or as a direct play again when
' it goes off and nothing else needs a session (switchToDirect).

sub init()
    m.video = m.top.findNode("video")
    m.itemTask = m.top.findNode("itemTask")
    m.syncTask = m.top.findNode("syncTask")
    m.transcodeTask = m.top.findNode("transcodeTask")
    m.markersTask = m.top.findNode("markersTask")
    m.childrenTask = m.top.findNode("childrenTask")
    m.prefsTask = m.top.findNode("prefsTask")
    m.skipMarker = m.top.findNode("skipMarker")
    m.skipMarkerText = m.top.findNode("skipMarkerText")
    m.upNext = m.top.findNode("upNext")
    m.upNextTitle = m.top.findNode("upNextTitle")
    m.upNextHint = m.top.findNode("upNextHint")
    m.syncTimer = m.top.findNode("syncTimer")
    m.trackPicker = m.top.findNode("trackPicker")
    m.trackPickerTitle = m.top.findNode("trackPickerTitle")
    m.trackPickerList = m.top.findNode("trackPickerList")
    m.trackPickerAbout = m.top.findNode("trackPickerAbout")
    m.trackPickerAbout.text = I18n_T("settings.nightModeAbout")
    m.upNextHint.text = I18n_T("player.upNextHint")
    m.top.findNode("upNextLabel").text = I18n_T("player.upNext")
    m.top.findNode("npHint").text = I18n_T("player.optionsHint")

    ' Track-picker state. trackPickerMode is "" (closed), "audio",
    ' or "subtitle". The * (options) button cycles closed → audio
    ' → subtitle → closed; up/down navigates the LabelList; OK
    ' selects; back closes. Active indices track what the current
    ' transcode session was started for (audio_stream_index) and
    ' what the firmware Video node's subtitle selector is set to.
    ' -1 on subtitle means "off".
    m.trackPickerMode = ""
    m.activeAudioIndex = 0
    m.activeSubtitleIndex = -1
    ' Cache the transcode inputs needed for a re-issue (audio switch,
    ' subtitle burn-in), including the current session's
    ' audioStreamIndex / burnSubtitleStreamIndex. Set when a session
    ' starts; invalid on direct play (the firmware Video node's track
    ' selectors see every track in the container, so re-issue isn't
    ' needed).
    m.lastTranscodeRequest = invalid
    ' Absolute index of the image subtitle burned into the current
    ' session, -1 for none.
    m.burnSubtitleIndex = -1
    ' Where the current stream's 0-based clock starts in the item: 0 for
    ' a direct play or a first session start, the playhead for a
    ' re-issued session. See playheadMs.
    m.streamOffsetMs = 0
    m.reissuePositionMs = 0
    ' True when the server session's playlist covers the whole item from
    ' the start (full_timeline: a VOD remux or an ABR ladder): a seek
    ' anywhere lands natively, so a chapter jump doesn't re-issue.
    m.fullTimeline = false

    m.session = invalid ' { session_id, token } when remux/transcode
    ' True while an audio re-issue is in flight: the current m.session
    ' is kept live (as a deletable fallback) until the replacement
    ' session lands, then the old one is retired. See reissueAudioTrack.
    m.reissuing = false
    ' True from a TranscodeStartTask's RUN until its result is read here:
    ' a start this player gives up on meanwhile is handed to MainScene,
    ' which stops the session it opens (abandonTranscodeStart).
    m.transcodeStartInFlight = false
    m.item = invalid
    m.file = invalid
    ' The played version's files (Versions_Pick(...).files) — decides
    ' whether the item's seek thumbnails apply (Trickplay_Applies).
    m.versionFiles = invalid

    ' Admin stop. playbackMode is Playback_Decide's mode once playback
    ' starts; directStreamPath is the /media/stream path the direct-play
    ' probe re-requests. adminStopped latches once the stop message is up
    ' so later errors / beacons don't pile on. probing guards the one
    ' probe per error.
    m.playbackMode = ""
    m.directStreamPath = ""
    m.adminStopped = false
    m.probing = false
    m.exitDialog = invalid
    ' Whether dismissing m.exitDialog leaves the player (every dialog but a
    ' refused audio switch, which keeps the current stream playing).
    m.exitDialogLeaves = true
    ' The local Playback_Decide verdict while the server decision is in
    ' flight, and the source's verdict to fall back to once if an
    ' optimized version fails to play (invalid otherwise / once used).
    m.localDecision = invalid
    m.optimizedFallback = invalid
    ' True when m.file is part 1 of a multi-part movie.
    m.stacked = false
    ' Latched once the too-many-streams message is up.
    m.limitShown = false
    ' What was active before a re-issue — the audio row, the subtitle row,
    ' the burned subtitle and the request's audio index — restored when
    ' the re-issue is refused (restoreRefusedReissue).
    m.audioIndexBeforeReissue = 0
    m.subtitleIndexBeforeReissue = -1
    m.burnIndexBeforeReissue = -1
    m.audioRequestBeforeReissue = -1
    ' Night mode. nightWanted: sessions of this play ask for it.
    ' nightActive: the server says the stream playing is filtered.
    ' nightAsking: the play decision for a switch is in flight.
    ' nightSwitch: the switch whose session is starting, { on, mode,
    ' request, sideloadUrl }, taken over when it lands; the stream playing
    ' is untouched until then. nightDirectFallback: NightMode_Plan's.
    m.nightWanted = false
    m.nightActive = false
    m.nightAsking = false
    m.nightSwitch = invalid
    m.nightDirectFallback = invalid
    ' The stream replaced one that was paused: pause again once it plays.
    m.pauseOnStart = false
    ' In-flight ApiCallTasks (progress beacons, the probe), held so they
    ' aren't collected mid-request.
    m.playerCalls = []

    ' Markers + Up Next state. Markers come from /items/{id}/markers
    ' on init; the active one is recomputed on every position tick.
    ' dismissedMarkers prevents a skipped marker from re-popping if
    ' the user scrubs back into it.
    m.markers = []
    m.activeMarker = invalid
    m.dismissedMarkers = {}
    ' Lead window before EOS at which the Up Next overlay surfaces,
    ' and the countdown that runs once it's visible. Mirrors the
    ' Android PlaybackFragment defaults.
    m.UP_NEXT_LEAD_MS = 25000
    m.upNextShown = false
    m.nextSibling = invalid

    ' Cross-device sync: track the last position we reported via
    ' /progress so we can ignore self-loop echoes on the polled
    ' item-detail re-fetch. syncInFlight gates overlapping fetches so
    ' a slow response doesn't pile up at the 5 s timer cadence.
    m.lastReportedPositionMs = -1
    m.lastReportedState = ""
    m.syncInFlight = false
    ' The current pause and the last sync read in it (roTimespans), for
    ' the backoff (onSyncTimerFire).
    m.pausedSince = invalid
    m.lastSyncAt = invalid

    ' Progress reporting (PUT /items/{id}/progress): throttled
    ' "playing" heartbeats off the position observer, plus discrete
    ' reports on pause and terminal events (EOS / back / Up Next).
    ' See reportProgress.
    m.PROGRESS_INTERVAL_MS = 10000

    m.itemTask.observeField("state", "onItemTaskState")
    m.syncTask.observeField("state", "onSyncTaskState")
    m.transcodeTask.observeField("state", "onTranscodeTaskState")
    m.markersTask.observeField("state", "onMarkersTaskState")
    m.childrenTask.observeField("state", "onChildrenTaskState")
    m.prefsTask.observeField("state", "onPrefsTaskState")
    m.video.observeField("state", "onVideoState")
    m.video.observeField("position", "onVideoPosition")
    ' availableSubtitleTracks is populated by the firmware only once
    ' playback starts + the playlist is parsed. If the user picks a
    ' subtitle before then, applySubtitleSelection records the intent
    ' (m.pendingSubtitleIndex) and this observer applies it the moment
    ' the tracks surface — instead of silently dropping the pick.
    m.video.observeField("availableSubtitleTracks", "onAvailableSubtitleTracks")
    m.video.observeField("availableAudioTracks", "onAvailableAudioTracks")
    m.audioPrefApplied = false
    m.pendingSubtitleIndex = -1

    ' Preferred-subtitle auto-apply state. Fetched once on init from
    ' /users/me/preferences (off the render thread via prefsTask).
    ' m.preferredSubtitleLang is "" until that lands; m.subtitleMode is
    ' Show subtitles (always | forced | foreign, Subtitles_ModeOf).
    ' m.userSelectedSubtitle flips true the moment the user opens the
    ' picker and chooses a row (a track OR Off), which suppresses any later
    ' auto-apply for this session so we never override a deliberate manual
    ' choice. m.subtitleAutoApplied: the pick ran for the audio playing; an
    ' audio switch clears it, so the pick runs again for the new track.
    m.preferredSubtitleLang = ""
    ' The preferred audio language (GET /users/me/preferences): the first
    ' play of the item picks its track when the default isn't in it
    ' (preferredAudioPosition). Prefs that land after playback started
    ' don't restart it. m.pendingAudioPos: a direct play's pick, applied
    ' once the firmware lists the tracks.
    m.preferredAudioLang = ""
    m.pendingAudioPos = -1
    m.subtitleMode = "always"
    m.userSelectedSubtitle = false
    m.subtitleAutoApplied = false
    m.prefsLoaded = false

    m.syncTimer.observeField("fire", "onSyncTimerFire")
    m.trackPickerList.observeField("itemSelected", "onTrackPickerSelect")

    ' init() runs inside createObject, before MainScene sets itemId (and
    ' fileId / queue, which it sets first), so the start waits for the
    ' field, as DetailScene's and the browse scenes' do.
    m.started = false
    ' Audiobook speed: m.rate is the speed of the stream playing (its clock
    ' runs at content / rate), m.bookRate the book's chosen speed.
    m.rate = 1.0
    m.bookRate = 1.0
    m.top.observeField("itemId", "onItemIdSet")
    if m.top.itemId <> invalid and m.top.itemId <> "" then onItemIdSet()
end sub

sub onItemIdSet()
    if m.started then return
    if m.top.itemId = invalid or m.top.itemId = ""
        bailToHome()
        return
    end if
    m.started = true
    m.nowPlaying = m.top.findNode("nowPlaying")

    m.itemTask.itemId = m.top.itemId
    m.itemTask.control = "RUN"

    ' Fetch the user's language preferences in parallel — independent
    ' of the item resolve, off the render thread. The result feeds the
    ' subtitle auto-apply once both the prefs and the firmware's
    ' availableSubtitleTracks have landed (order doesn't matter; either
    ' arrival re-runs maybeAutoApplyPreferredSubtitle).
    m.prefsTask.control = "RUN"
end sub

sub onItemTaskState()
    if m.itemTask.state <> "done" then return
    item = m.itemTask.result
    ' [player] lines on the debug console (8085) trace each step of a start.
    ' A reply that isn't a playable item (a deleted title's error body has
    ' no files) is a failed fetch: reading files.Count() on it crashed the
    ' channel, from a deep link to a title that's gone.
    if item <> invalid and (type(item) <> "roAssociativeArray" or type(item.files) <> "roArray") then item = invalid
    if item = invalid then print "[player] item fetch failed: "; m.top.itemId else print "[player] item "; m.top.itemId; " files="; item.files.Count(); " chapters="; chapterCount(item)
    if item = invalid or item.files.Count() = 0
        bailToHome()
        return
    end if
    m.item = item
    if m.top.startPositionMs >= 0 then m.item.view_offset_ms = m.top.startPositionMs
    ' A book (EPUB / PDF / comic archive) can't go through the video
    ' pipeline: reached from Favorites, History, a collection or a deep
    ' link, say where to read it, as the TV web app does.
    if item.type = "book"
        showUnsupportedDialog(I18n_T("item.bookNote"))
        return
    end if
    version = Versions_Pick(item.files, m.top.fileId)
    if version = invalid
        bailToHome()
        return
    end if
    ' Part 1 of a multi-part movie, else the version's one file.
    m.file = version.primary
    m.versionFiles = version.files
    m.stacked = version.files.Count() > 1

    ' Fire markers + children fetches in parallel — neither blocks
    ' the playback start. Markers come back as an array (often
    ' empty for non-episodes); children may be empty for movies /
    ' standalone tracks, which the code paths handle gracefully.
    m.markersTask.path = "/api/v1/items/" + m.top.itemId + "/markers"
    m.markersTask.control = "RUN"

    if hasQueue()
        ' An instant mix: the next track is the queue's, not the album's.
        m.nextSibling = nextInQueue(m.top.queue, m.top.itemId)
    else if item.parent_id <> invalid and item.parent_id <> ""
        m.childrenTask.path = ApiItemChildren(item.parent_id)
        m.childrenTask.control = "RUN"
    end if

    ' Cross-device sync timer kicks now and stays running for the
    ' life of the scene; the tick handler short-circuits when the
    ' player is actively playing locally.
    m.syncTimer.control = "start"

    decision = Playback_Decide(m.file, Playback_SupportsHevc())

    ' Dolby Vision profile 5 asks the server too: it tone-maps it to SDR where
    ' a worker can. Playback_Decide's "unsupported" is only the fallback for
    ' a failed decision call (Playback_PlanFromServer shows the message).

    ' Everything asks the server first (onDecisionDone), whose verdict is
    ' final: direct, remux or transcode, a refusal (too many streams,
    ' unsupported, damaged) or an optimized version. Audio too: the server
    ' judges the codec, its depth and the container against what this Roku
    ' declares (Client_CapabilitiesHeader), where the local verdict played
    ' every audio file directly and a hi-res one wouldn't open.
    m.localDecision = decision
    if lcaseSafe(m.file.video_codec) = "" then showNowPlaying()
    m.nightWanted = Prefs_GetNightMode() and NightMode_Offered(m.item.type, m.file)
    startPlayerCall("POST", ApiItemPlaybackDecision(m.top.itemId), NightMode_DecisionBody(m.file.id, m.nightWanted), { action: "decision" }, true, invalid)
end sub

function isBook() as Boolean
    if m.item = invalid or m.item.type = invalid then return false
    return m.item.type = "audiobook" or m.item.type = "audiobook_chapter"
end function

' Play the book at rate from posMs: direct at 1x, else a session with the
' server's audio_rate. Stops whatever is playing first.
sub playBookAt(rate as Float, posMs as Integer)
    m.bookRate = rate
    st = m.video.state
    if st = "playing" or st = "paused" or st = "buffering" then m.video.control = "stop"
    stopTranscodeSession()
    m.item.view_offset_ms = posMs
    if Abs(rate - 1) < 0.005
        m.rate = 1.0
        startPlayback(m.localDecision, -1)
        return
    end if
    m.playbackMode = "transcode"
    m.streamOffsetMs = 0
    m.burnSubtitleIndex = -1
    m.lastTranscodeRequest = {
        itemId: m.top.itemId,
        fileId: m.file.id,
        height: 0,
        videoCopy: false,
        supportsHevc: false,
        audioStreamIndex: -1,
        burnSubtitleStreamIndex: -1,
        audioRate: rate
    }
    m.sessionStartMs = posMs
    runTranscodeStart(m.lastTranscodeRequest, posMs)
end sub

' The server's play decision landed: refuse (too many streams, or a file
' nothing can play), play its optimized version, or play its verdict. A
' failed call plays the local decision.
sub onDecisionDone(result as Dynamic)
    if m.adminStopped or m.limitShown then return
    plan = NightMode_Plan(result, m.localDecision, m.nightWanted)
    m.nightDirectFallback = plan.directFallback
    code = -1
    if result <> invalid and result.code <> invalid then code = result.code
    print "[player] server decision http="; code; " plan="; plan.kind; " night="; plan.night
    if plan.kind = "limit"
        onStreamLimit(plan.message)
    else if plan.kind = "unplayable"
        showUnsupportedDialog(plan.message)
    else if plan.kind = "optimized" and preferredAudioPosition() >= 0 and plan.fallback <> invalid
        ' The optimized version carries only the default audio track.
        startPlayback(plan.fallback, -1)
    else if plan.kind = "optimized"
        startOptimizedPlayback(plan)
    else if isBook()
        ' A book starts at its saved speed (onPlayerCallDone "rate"); at 1x
        ' it plays this verdict (playBookAt).
        m.localDecision = plan.decision
        startPlayerCall("GET", ApiItemPlaybackRate(m.top.itemId), invalid, { action: "rate" }, true, invalid)
    else
        startPlayback(plan.decision, -1)
    end if
end sub

' Start decision (a Playback_Decide-shaped { mode, height, videoCopy,
' supportsHevc }): direct play, or a remux / transcode session.
' audioStreamIndex is the transcode's audio_stream_index — the track's
' position among the audio streams (TranscodeRequest_AudioIndex); -1 =
' server default.
sub startPlayback(decision as Object, audioStreamIndex as Integer)
    serverUrl = Prefs_GetServerUrl()
    if serverUrl = invalid
        bailToHome()
        return
    end if

    ' A re-issue still on its way was for the stream this replaces.
    m.reissuing = false
    m.nightSwitch = invalid
    m.nightActive = false
    m.pauseOnStart = false

    ' One part of a multi-part movie is never the movie: every path that
    ' plays the source comes through here, so this is the one place a
    ' stack turns a direct play into a session over all its parts.
    if m.stacked then decision = Playback_ForStack(decision)

    ' The first play of the item picks the preferred audio language's
    ' track; a re-issue or fallback passes its own. m.activeAudioIndex is
    ' the track that plays (the subtitle pick reads its language): a direct
    ' play starts on the file's default track, a session on the first one
    ' (-map 0:a:0) unless told, so a session always gets the preferred
    ' track's index, even when the default is in that language too.
    if audioStreamIndex < 0 and not m.audioPrefApplied
        m.audioPrefApplied = true
        if decision.mode = "direct"
            m.activeAudioIndex = SettingsPrefs_DefaultAudioPosition(m.file.audio_streams)
            audioPos = preferredAudioPosition()
            if audioPos >= 0 then m.pendingAudioPos = audioPos
        else
            m.activeAudioIndex = 0
            audioPos = -1
            if m.prefsLoaded then audioPos = SettingsPrefs_LangAudioPosition(m.file.audio_streams, m.preferredAudioLang)
            if audioPos >= 0 then audioStreamIndex = TranscodeRequest_AudioIndex(m.file.audio_streams, audioPos)
        end if
        if audioPos >= 0
            print "[player] preferred audio "; m.preferredAudioLang; " -> track "; audioPos
            m.activeAudioIndex = audioPos
        end if
    end if
    print "[player] start mode="; decision.mode; " height="; decision.height; " videoCopy="; decision.videoCopy
    m.playbackMode = decision.mode
    m.streamOffsetMs = 0
    m.burnSubtitleIndex = -1
    m.rate = 1.0
    if decision.mode = "direct"
        m.lastTranscodeRequest = invalid
        startDirectPlayback(serverUrl)
        return
    end if

    ' Remux / transcode: kick the per-session ffmpeg job. Video
    ' node sits idle until the task lands and we wire its content.
    ' Cache the inputs so the pickers can re-issue at a new
    ' audio_stream_index or burned subtitle without re-running
    ' Playback_Decide.
    m.lastTranscodeRequest = {
        itemId: m.top.itemId,
        fileId: m.file.id,
        height: decision.height,
        videoCopy: decision.videoCopy,
        supportsHevc: decision.supportsHevc,
        audioStreamIndex: audioStreamIndex,
        burnSubtitleStreamIndex: -1,
        nightMode: m.nightWanted
    }
    ' Resume: the session itself starts at the saved position, as a
    ' re-issue starts at the playhead. Asking the Video node to seek there
    ' in a playlist that starts at 0 and is still being written left it
    ' playing from the beginning (seen on a Streaming Stick 4K).
    m.sessionStartMs = 0
    if m.item.view_offset_ms <> invalid and m.item.view_offset_ms > 0 then m.sessionStartMs = m.item.view_offset_ms
    runTranscodeStart(m.lastTranscodeRequest, m.sessionStartMs)
end sub

' Fire the transcode start for a cached request at positionMs.
sub runTranscodeStart(req as Object, positionMs as Integer)
    ' A re-issue (track switch, burn-in, speed) runs it again; one still in
    ' flight is superseded, and its session must not be left running.
    abandonTranscodeStart()
    m.transcodeTask = renewTask(m.transcodeTask, "TranscodeStartTask", "onTranscodeTaskState")
    m.transcodeTask.itemId = req.itemId
    m.transcodeTask.fileId = req.fileId
    m.transcodeTask.height = req.height
    m.transcodeTask.videoCopy = req.videoCopy
    m.transcodeTask.supportsHevc = req.supportsHevc
    m.transcodeTask.audioStreamIndex = req.audioStreamIndex
    m.transcodeTask.burnSubtitleStreamIndex = req.burnSubtitleStreamIndex
    m.transcodeTask.positionMs = positionMs
    m.transcodeTask.audioRate = 0
    if req.audioRate <> invalid then m.transcodeTask.audioRate = req.audioRate
    m.transcodeTask.nightMode = (req.nightMode = true)
    m.transcodeTask.control = "RUN"
    m.transcodeStartInFlight = true
end sub

' A transcode start still in flight that this player no longer wants (a
' newer start replaced it, or the player is going away): MainScene, which
' outlives this scene, stops the session it opens as soon as it lands.
' Before, its ffmpeg ran until the server's idle reap (~1 min), holding
' one of the account's streams.
sub abandonTranscodeStart()
    if not m.transcodeStartInFlight or m.transcodeTask = invalid then return
    m.transcodeStartInFlight = false
    t = m.transcodeTask
    m.transcodeTask = invalid
    t.unobserveField("state")
    getMainScene().callFunc("adoptTranscodeStart", t)
end sub

sub startDirectPlayback(serverUrl as String)
    ' Prefer the per-file stream token (24 h, file_id-bound) from
    ' item-detail. Fall back to the purpose=asset token — NOT the
    ' access token, which the server now rejects in a `?token=` URL.
    streamToken = m.file.stream_token
    if streamToken = invalid or streamToken = ""
        streamToken = Prefs_GetAssetTokenStr()
    end if
    if streamToken = invalid or streamToken = ""
        bailToHome()
        return
    end if

    content = createObject("roSGNode", "ContentNode")
    content.title = m.item.title
    ' Kept for the admin-stop probe (onVideoState "error").
    m.directStreamPath = AssetStreamPath(m.file.id, streamToken)
    content.url = serverUrl + m.directStreamPath
    content.streamFormat = guessStreamFormat(m.file.path)
    attachSideloadSubtitles(content, serverUrl, false)
    if m.item.view_offset_ms <> invalid and m.item.view_offset_ms > 0
        content.playStart = Int(m.item.view_offset_ms / 1000)
    end if
    attachTrickplay(content, serverUrl)

    print "[player] direct play format="; content.streamFormat; " start="; content.playStart
    m.video.content = content
    m.video.control = "play"
    m.video.setFocus(true)
end sub


' Play the optimized version the server chose: an MP4 (H.264 / AAC) served
' from its own stream_url, authenticated by its stream_token in ?token=
' like a file stream (the purpose=asset token when an older build sent
' none). Errors fall back once to the source's verdict (onVideoState →
' probe → fallBackFromOptimized).
sub startOptimizedPlayback(plan as Object)
    serverUrl = Prefs_GetServerUrl()
    if serverUrl = invalid
        bailToHome()
        return
    end if
    token = plan.token
    if token = "" then token = Prefs_GetAssetTokenStr()
    if token = invalid or token = ""
        startPlayback(plan.fallback, -1)
        return
    end if

    m.playbackMode = "optimized"
    m.nightActive = false
    m.optimizedFallback = plan.fallback
    ' The version carries the default audio track only.
    if m.file <> invalid then m.activeAudioIndex = SettingsPrefs_DefaultAudioPosition(m.file.audio_streams)
    m.streamOffsetMs = 0
    ' Probed like a direct play when the Video node errors.
    m.directStreamPath = AssetOptimizedPath(plan.url, token)

    content = createObject("roSGNode", "ContentNode")
    content.title = m.item.title
    content.url = serverUrl + m.directStreamPath
    content.streamFormat = "mp4"
    if m.item.view_offset_ms <> invalid and m.item.view_offset_ms > 0
        content.playStart = Int(m.item.view_offset_ms / 1000)
    end if
    attachTrickplay(content, serverUrl)

    m.video.content = content
    m.video.control = "play"
    m.video.setFocus(true)
end sub

' The optimized version didn't play (or the viewer wants an audio track it
' doesn't carry): play the source's own verdict instead, once, from where
' the version got to.
sub fallBackFromOptimized(audioStreamIndex as Integer)
    fb = m.optimizedFallback
    if fb = invalid then return
    m.optimizedFallback = invalid
    posMs = playheadMs()
    if posMs > 0 then m.item.view_offset_ms = posMs
    m.video.control = "stop"
    m.directStreamPath = ""
    startPlayback(fb, audioStreamIndex)
end sub

sub onTranscodeTaskState()
    if m.transcodeTask.state <> "done" then return
    m.transcodeStartInFlight = false
    r = m.transcodeTask.result
    if r = invalid then print "[player] transcode start failed" else print "[player] transcode session "; r.session_id
    if m.adminStopped
        ' A start (audio re-issue) that was in flight when the stop landed:
        ' nothing will play it, so don't leave its ffmpeg running.
        late = m.transcodeTask.result
        if late <> invalid and late.session_id <> invalid then deleteTranscodeSession({ session_id: late.session_id, token: late.token })
        return
    end if
    ' Refused because an admin stopped this stream (a restart inside the
    ' stop window, or an audio re-issue after the stop): say so.
    stopMsg = m.transcodeTask.stopMessage
    if stopMsg <> invalid and stopMsg <> ""
        m.reissuing = false
        onAdminStop(stopMsg)
        return
    end if
    parentalMsg = m.transcodeTask.parentalMessage
    if parentalMsg <> invalid and parentalMsg <> ""
        m.reissuing = false
        onParentalLimit(parentalMsg)
        return
    end if
    ' Refused over the account's stream limit. A first start can't play at
    ' all; a refused track switch leaves the current session playing.
    limitMsg = m.transcodeTask.limitMessage
    if limitMsg <> invalid and limitMsg <> ""
        if m.reissuing
            restoreRefusedReissue()
            showPlayerDialog(PlaybackLimit_Title(), limitMsg, false)
        else
            onStreamLimit(limitMsg)
        end if
        return
    end if
    ' A track switch the server refused with 400 (an audio track out of
    ' range, a subtitle it can't burn in): say why and keep playing.
    refusal = m.transcodeTask.refusal
    if m.reissuing and refusal <> invalid and refusal <> ""
        title = TranscodeRequest_RefusalTitle()
        if m.nightSwitch <> invalid then title = I18n_T("settings.nightMode")
        restoreRefusedReissue()
        showPlayerDialog(title, refusal, false)
        return
    end if
    sess = m.transcodeTask.result
    if sess = invalid or sess.session_id = invalid
        if m.nightSwitch <> invalid and m.session = invalid
            ' Night mode on over a direct play, which plays on.
            restoreRefusedReissue()
            showNightUnavailable()
            return
        end if
        if m.nightDirectFallback <> invalid
            ' A session only this Roku wanted, for night mode: the file
            ' plays without one.
            fb = m.nightDirectFallback
            m.nightDirectFallback = invalid
            m.audioPrefApplied = false
            startPlayback(fb, -1)
            return
        end if
        ' Session start failed — bail rather than silently fall
        ' back to direct play, which would error in the same way.
        bailToHome()
        return
    end if

    serverUrl = Prefs_GetServerUrl()
    if serverUrl = invalid
        bailToHome()
        return
    end if

    ' If this completion is the result of a re-issue, the previous
    ' session is still live (we deliberately didn't DELETE it up front
    ' so a mid-flight bail had something to clean up). Now that the
    ' replacement has landed, retire the old one.
    reissued = m.reissuing = true
    if reissued
        m.reissuing = false
        retired = m.session
        m.session = { session_id: sess.session_id, token: sess.token }
        deleteTranscodeSession(retired)
    else
        m.session = { session_id: sess.session_id, token: sess.token }
    end if
    m.nightDirectFallback = invalid
    sw = m.nightSwitch
    m.nightSwitch = invalid
    if sw <> invalid then takeOverNightSwitch(sw)
    m.nightActive = NightMode_Applied(sess)
    print "[player] night mode asked="; m.nightWanted; " applied="; m.nightActive
    ' A server that predates full_timeline doesn't send it (invalid).
    ft = sess.full_timeline
    m.fullTimeline = (type(ft) = "Boolean" or type(ft) = "roBoolean") and ft

    ' Server returns playlist_url already-relative + already-tokenised
    ' (?token=<seg-token>). Prepend the origin to make absolute.
    streamUrl = serverUrl + sess.playlist_url
    streamFormat = "hls"

    content = createObject("roSGNode", "ContentNode")
    content.title = m.item.title
    content.url = streamUrl
    content.streamFormat = streamFormat
    attachSideloadSubtitles(content, serverUrl, true)
    ' Where the session was asked to start: the playhead for a re-issue,
    ' the resume position for a first start (startPlayback).
    wantMs = 0
    if reissued
        wantMs = m.reissuePositionMs
    else if m.sessionStartMs <> invalid
        wantMs = m.sessionStartMs
    end if
    ' A book's session runs at the speed the server applied (audio_rate in
    ' the reply; 0 or none = it couldn't, so the stream is at 1x).
    m.rate = 1.0
    if m.lastTranscodeRequest <> invalid and m.lastTranscodeRequest.audioRate <> invalid
        applied = sess.audio_rate
        if TranscodeRequest_IsNumber(applied) and applied > 0
            m.rate = applied
        else
            m.bookRate = 1.0
        end if
    end if
    if reissued or wantMs > 0
        ' The session's content begins at start_offset_sec — the position
        ' it was asked for, the keyframe before it on a remux, or 0 for a
        ' full-timeline ABR playlist — and its clock starts at 0 there.
        ' Map positions back through m.streamOffsetMs and seek the rest of
        ' the way. A server that sends no offset started exactly there.
        m.streamOffsetMs = wantMs
        startSec = sess.start_offset_sec
        if startSec <> invalid and (type(startSec) = "Float" or type(startSec) = "Double" or type(startSec) = "Integer" or type(startSec) = "roFloat" or type(startSec) = "roDouble" or type(startSec) = "roInt") and startSec >= 0
            m.streamOffsetMs = Int(startSec * 1000)
        end if
        if wantMs - m.streamOffsetMs >= 1000
            content.playStart = Int((wantMs - m.streamOffsetMs) / 1000 / m.rate)
        end if
    end if
    ' After m.streamOffsetMs is final: a session clock that starts
    ' mid-item gets no thumbnails (they'd be offset).
    attachTrickplay(content, serverUrl)

    print "[player] session stream format="; content.streamFormat; " start="; content.playStart; " offsetMs="; m.streamOffsetMs
    m.video.content = content
    m.video.control = "play"
    m.video.setFocus(true)
    if sw <> invalid and sw.on
        if m.nightActive
            Prefs_SetNightMode(true)
        else
            ' The decision promised it and the session came without it
            ' (its worker went away between the two). This stream has
            ' replaced the old one on the server, so it plays; the switch
            ' stays off.
            m.nightWanted = false
            m.lastTranscodeRequest.nightMode = false
            showNightUnavailable()
        end if
    end if
end sub

' Seek thumbnails on the firmware's trick-play bar: the item's BIF
' (Trickplay.brs), when they match what this content plays. Call once
' m.streamOffsetMs is final for the content.
sub attachTrickplay(content as Object, serverUrl as String)
    if m.item = invalid then return
    applies = Trickplay_Applies(m.item.type, m.item.files, m.versionFiles, m.streamOffsetMs)
    Trickplay_AttachBif(content, serverUrl, m.top.itemId, Prefs_GetAssetTokenStr(), applies)
end sub

sub onVideoState()
    state = m.video.state
    if state = "error" then print "[player] video error "; m.video.errorCode; " "; m.video.errorMsg; " "; m.video.errorStr else print "[player] video "; state
    ' Stopped by an admin: the message is up and the player is on its
    ' way out — the stop's own state changes mean nothing more. Same once
    ' the too-many-streams message is up.
    if m.adminStopped or m.limitShown then return
    ' After an error the Video node also reports "finished". That isn't the
    ' end of the item: reporting it at full length marked it played, and
    ' auto-advancing went on to fail every track of an album in turn.
    if state = "error" then m.videoErrored = true
    if state = "playing" then m.videoErrored = false
    if state = "finished" and m.videoErrored = true then return
    ' A deep link straight to playback has launched once the video plays.
    if state = "playing" then getMainScene().callFunc("reportReady")
    if state = "playing" and m.pauseOnStart
        m.pauseOnStart = false
        m.video.control = "pause"
        return
    end if
    if state = "paused"
        m.pauseOnStart = false
        ' Discrete pause report — pushes the resume offset to the
        ' server immediately (a paused player is exactly when another
        ' device goes looking for it).
        reportProgress(playheadMs(), "paused")
    else if state = "finished"
        ' Terminal report at full duration so the server scrobbles
        ' the item watched instead of leaving a dangling resume
        ' offset just shy of the end.
        endMs = itemDurationMs()
        if endMs <= 0 then endMs = playheadMs()
        reportProgress(endMs, "stopped")
        ' Auto-advance at end-of-stream for any item type that
        ' has a meaningful "next sibling" — episodes, podcast
        ' episodes, music tracks, audiobook chapters. Movies and
        ' standalone items intentionally bail to home instead;
        ' there's no obvious next thing to play.
        '
        ' For episodes / podcast episodes, the Up Next overlay has
        ' already been rendered ahead of EOS via maybeShowUpNext
        ' so the user could accept early or dismiss. Reaching
        ' EOS without dismissal means: auto-play the next.
        ' Dismissal clears m.nextSibling, falling through to bail.
        ' Music + audiobook chapters skip the overlay (the closing
        ' seconds carry the outro / final line) and chain silently.
        if m.nextSibling <> invalid and (m.item <> invalid) and (m.item.type = "track" or m.item.type = "audiobook_chapter" or m.item.type = "podcast_episode" or m.item.type = "episode")
            goToNext(m.nextSibling)
            return
        end if
        stopTranscodeSession()
        bailToHome()
    else if state = "error"
        ' The Video node's error carries no HTTP status, so a direct play
        ' the server refused after an admin stop looks like any broken
        ' stream. Re-request one byte of the stream URL (same token) and
        ' read the answer: 403 PLAYBACK_STOPPED → the admin's message;
        ' anything else → the usual bail (onPlayerCallDone "probe").
        if (m.playbackMode = "direct" or m.playbackMode = "optimized") and m.directStreamPath <> "" and not m.probing
            m.probing = true
            startPlayerCall("GET", m.directStreamPath, invalid, { action: "probe" }, false, { Range: "bytes=0-0" })
            return
        end if
        stopTranscodeSession()
        bailToHome()
    end if
end sub

' Position tick handler. Roku's Video node updates `position`
' (in seconds, float) several times per second during playback;
' we use it as our universal scheduler for marker windows and the
' Up Next overlay lead-in.
sub onVideoPosition()
    posMs = playheadMs()
    if m.nowPlaying <> invalid and m.nowPlaying.visible then updateNowPlayingTime(posMs)
    updateActiveMarker(posMs)
    maybeShowUpNext(posMs)
    maybeReportProgress(posMs)
end sub

' The playhead in the item, in ms. The Video node's clock starts at 0
' where its stream starts, which for a re-issued session (audio switch,
' subtitle burn-in) is m.streamOffsetMs into the item.
function playheadMs() as Integer
    return m.streamOffsetMs + Int(m.video.position * 1000 * m.rate)
end function

' The item's duration as the stream knows it, in ms; 0 when unknown.
function streamDurationMs() as Integer
    if m.video.duration <= 0 then return 0
    return m.streamOffsetMs + Int(m.video.duration * 1000 * m.rate)
end function

' The item's length in ms: its own duration_ms, else its file's, else what
' the stream knows (0 when none). A server session's playlist grows while
' the remux or transcode runs, so the stream's duration is only what has
' been written so far: right after a seek it put the playhead within Up
' Next's 25 s lead (the overlay came up 90 s into an episode), and a
' progress report with it can pass the server's 90 % watched mark early.
function itemDurationMs() as Integer
    if m.item <> invalid and m.item.duration_ms <> invalid and m.item.duration_ms > 0 then return Int(m.item.duration_ms)
    if m.file <> invalid and m.file.duration_ms <> invalid and m.file.duration_ms > 0 then return Int(m.file.duration_ms)
    if m.video = invalid then return 0
    return streamDurationMs()
end function

' Seek to a position in the item. A re-issued stream can't go back past
' its own start.
sub seekToMs(ms as Dynamic)
    rel = (ms - m.streamOffsetMs) / m.rate
    if rel < 0 then rel = 0
    m.video.seek = rel / 1000
end sub

' ── Markers ────────────────────────────────────────────────────────

sub onMarkersTaskState()
    if m.markersTask.state <> "done" then return
    list = m.markersTask.result
    if list = invalid then list = []
    m.markers = list
end sub

' ── User preferences ───────────────────────────────────────────────

' Preferences fetch landed (off the render thread). Stash the subtitle
' preference + Show subtitles mode, then re-attempt the auto-apply: the
' firmware's availableSubtitleTracks may already be populated (prefs
' arrived late), in which case this is where the track gets selected.
sub onPrefsTaskState()
    if m.prefsTask.state <> "done" then return
    prefs = m.prefsTask.result
    if prefs <> invalid and type(prefs) = "roAssociativeArray"
        lang = prefs.preferred_subtitle_lang
        if Prefs_IsNonEmptyString(lang) then m.preferredSubtitleLang = lang
        if Prefs_IsNonEmptyString(prefs.preferred_audio_lang) then m.preferredAudioLang = prefs.preferred_audio_lang
        m.subtitleMode = Subtitles_ModeOf(prefs)
    end if
    m.prefsLoaded = true
    maybeAutoApplyPreferredSubtitle()
end sub

sub updateActiveMarker(posMs as Integer)
    if m.markers = invalid or m.markers.Count() = 0
        if m.skipMarker.visible then m.skipMarker.visible = false
        m.activeMarker = invalid
        return
    end if
    found = invalid
    for each m_ in m.markers
        ' Guard malformed records: a marker row missing start_ms /
        ' end_ms would throw on the render thread (this runs on every
        ' position tick) and kill playback. Skip it instead.
        if m_ <> invalid and m_.start_ms <> invalid and m_.end_ms <> invalid
            if posMs >= m_.start_ms and posMs < m_.end_ms
                key = m_.start_ms.ToStr()
                if not m.dismissedMarkers.DoesExist(key)
                    found = m_
                    exit for
                end if
            end if
        end if
    end for
    if found = invalid
        if m.skipMarker.visible then m.skipMarker.visible = false
        m.activeMarker = invalid
        return
    end if
    if m.activeMarker = invalid or m.activeMarker.start_ms <> found.start_ms
        m.activeMarker = found
        if found.kind = "credits"
            m.skipMarkerText.text = I18n_T("player.skipCredits")
        else
            m.skipMarkerText.text = I18n_T("player.skipIntro")
        end if
        fitSkipMarker()
        m.skipMarker.visible = true
    end if
end sub

' Skip-marker invocation. Called from onKeyEvent when the user
' presses * with an active marker.
sub skipActiveMarker()
    if m.activeMarker = invalid then return
    key = m.activeMarker.start_ms.ToStr()
    m.dismissedMarkers[key] = true
    seekToMs(m.activeMarker.end_ms)
    m.skipMarker.visible = false
    m.activeMarker = invalid
end sub

' ── Up Next ────────────────────────────────────────────────────────

sub onChildrenTaskState()
    if m.childrenTask.state <> "done" then return
    kids = m.childrenTask.result
    if kids = invalid or m.item = invalid then return
    nxt = nextSiblingOf(m.item, kids)
    if nxt <> invalid then m.nextSibling = nxt
    updateNowPlayingNext()
end sub

sub maybeShowUpNext(posMs as Integer)
    if m.upNextShown then return
    if m.nextSibling = invalid or m.item = invalid then return
    ' Music tracks + audiobook chapters chain silently at EOS — no
    ' overlay because the closing seconds are part of the content.
    if m.item.type = "track" or m.item.type = "audiobook_chapter" then return
    durationMs = itemDurationMs()
    if durationMs <= 0 then return
    if durationMs - posMs > m.UP_NEXT_LEAD_MS then return

    m.upNextShown = true
    m.upNextTitle.text = m.nextSibling.title
    m.upNext.visible = true
end sub

' Skip / accept Up Next from a key press. Wired in onKeyEvent.
sub acceptUpNext()
    if m.nextSibling = invalid then return
    ' The user is abandoning the tail of the current item — record a
    ' terminal report at the playhead so the server closes it out.
    posMs = playheadMs()
    if posMs > 0 then reportProgress(posMs, "stopped")
    goToNext(m.nextSibling)
end sub

sub dismissUpNext()
    m.upNext.visible = false
    m.nextSibling = invalid
end sub

sub goToNext(target as Object)
    stopTranscodeSession()
    if hasQueue()
        ' Carry the queue on, so the track after next is the queue's too.
        getMainScene().callFunc("navigateToWithParams", "PlayerScene", target.id, { queue: m.top.queue })
    else
        getMainScene().callFunc("navigateToWithItem", "PlayerScene", target.id)
    end if
end sub

function hasQueue() as Boolean
    q = m.top.queue
    return q <> invalid and type(q) = "roArray" and q.Count() > 0
end function

' ── Progress reporting ─────────────────────────────────────────────

' Throttled "playing" heartbeat. The position observer fires several
' times a second; report at most every 10 s so the server gets a
' steady resume offset without being flooded. Abs() so a backward
' seek (skip-marker undo, sync snap) re-anchors the throttle window
' instead of muting it.
sub maybeReportProgress(posMs as Integer)
    if m.adminStopped then return
    if m.video = invalid or m.video.state <> "playing" then return
    if m.lastReportedPositionMs >= 0 and Abs(posMs - m.lastReportedPositionMs) < m.PROGRESS_INTERVAL_MS then return
    reportProgress(posMs, "playing")
end sub

' PUT /items/{id}/progress with { view_offset_ms, duration_ms, state,
' client_name } — the same body the web client sends. state is
' "playing" (periodic heartbeat), "paused", or "stopped" (terminal:
' EOS / back / Up Next accept / admin stop).
'
' "playing" / "paused" go out on an ApiCallTask this scene watches: a
' 403 PLAYBACK_STOPPED on a "playing" beat is how an admin stop reaches
' a player with no event stream (onPlayerCallDone). "stopped" is sent as
' the player leaves, so it goes through MainScene's runDetachedCall and
' survives the unmount. m.lastReportedPositionMs doubles as the
' self-loop guard the paused sync fetch (onSyncTaskState) checks before
' snapping to a remote offset.
sub reportProgress(posMs as Integer, state as String)
    if m.item = invalid then return
    if m.top.itemId = invalid or m.top.itemId = "" then return
    ' Identical position + state is noise (e.g. an EOS report followed
    ' immediately by the bail path) — skip the duplicate.
    if posMs = m.lastReportedPositionMs and state = m.lastReportedState then return

    durationMs = itemDurationMs()

    body = {
        view_offset_ms: posMs
        duration_ms: durationMs
        state: state
        client_name: DeepLink_ClientName()
    }
    if state = "stopped"
        getMainScene().callFunc("runDetachedCall", { method: "PUT", path: ApiItemProgress(m.top.itemId), body: body })
    else
        startPlayerCall("PUT", ApiItemProgress(m.top.itemId), body, { action: "progress", state: state }, true, invalid)
    end if

    m.lastReportedPositionMs = posMs
    m.lastReportedState = state
end sub

' One-shot ApiCallTask owned by this scene; the result lands in
' onPlayerCallDone.
sub startPlayerCall(verb as String, path as String, body as Dynamic, ctx as Object, auth as Boolean, headers as Dynamic)
    t = createObject("roSGNode", "ApiCallTask")
    t.method = verb
    t.path = path
    if body <> invalid then t.body = body
    if headers <> invalid then t.headers = headers
    t.auth = auth
    t.context = ctx
    t.observeField("state", "onPlayerCallDone")
    m.playerCalls.push(t)
    ' Beacons are >= 10 s apart and each request is bounded, so more than
    ' a few in flight means old ones hung; don't let the list grow.
    while m.playerCalls.Count() > 6
        m.playerCalls.Shift()
    end while
    t.control = "RUN"
end sub

sub onPlayerCallDone(evt as Object)
    t = evt.getRoSGNode()
    if t.state <> "done" then return
    kept = []
    for each p in m.playerCalls
        if not p.isSameNode(t) then kept.push(p)
    end for
    m.playerCalls = kept

    ctx = t.context
    if ctx = invalid then return
    stopMsg = PlaybackStop_FromResult(t.result)
    parentalMsg = PlaybackParental_FromResult(t.result)
    if ctx.action = "progress"
        if stopMsg <> ""
            onAdminStop(stopMsg)
        else if parentalMsg <> ""
            onParentalLimit(parentalMsg)
        end if
    else if ctx.action = "rate"
        rate = 1.0
        res = t.result
        if res <> invalid and res.ok = true and res.data <> invalid
            rv = res.data.rate
            if TranscodeRequest_IsNumber(rv) and rv >= 0.5 and rv <= 3 then rate = rv
        end if
        startPos = 0
        if m.item.view_offset_ms <> invalid then startPos = m.item.view_offset_ms
        print "[player] book rate="; rate; " from "; startPos
        playBookAt(rate, startPos)
    else if ctx.action = "decision"
        if parentalMsg <> ""
            onParentalLimit(parentalMsg)
            return
        end if
        onDecisionDone(t.result)
    else if ctx.action = "nightDecision"
        m.nightAsking = false
        if stopMsg <> ""
            onAdminStop(stopMsg)
        else if parentalMsg <> ""
            onParentalLimit(parentalMsg)
        else
            onNightDecision(t.result, ctx.on = true)
        end if
    else if ctx.action = "probe"
        m.probing = false
        if m.adminStopped or m.limitShown then return
        limitMsg = PlaybackLimit_FromResult(t.result)
        if stopMsg <> ""
            onAdminStop(stopMsg)
        else if limitMsg <> ""
            ' The stream route refused a direct play over the account's
            ' stream limit.
            onStreamLimit(limitMsg)
        else if m.playbackMode = "optimized" and m.optimizedFallback <> invalid
            ' The optimized version itself failed: the source's verdict.
            fallBackFromOptimized(-1)
        else if m.playbackMode = "direct" and m.directFellBack <> true
            ' The Roku couldn't open the file itself: once, have the server
            ' convert it, from where it got to.
            m.directFellBack = true
            print "[player] direct play failed; falling back to a server transcode"
            posMs = playheadMs()
            if posMs > 0 then m.item.view_offset_ms = posMs
            m.video.control = "stop"
            m.directStreamPath = ""
            startPlayback({ mode: "transcode", height: m.localDecision.height, videoCopy: false, supportsHevc: m.localDecision.supportsHevc }, -1)
        else
            ' A real playback error — the pre-probe behaviour.
            stopTranscodeSession()
            bailToHome()
        end if
    end if
end sub

' ── Admin stop ─────────────────────────────────────────────────────

' An admin stopped this stream from Now Playing. Stop the video, record
' where the viewer got to (the server still accepts a "stopped" report
' inside the stop window), tear down any session, and show the admin's
' message; OK / Back leaves the player. Latched: the first signal wins.
' A parental watch limit refused the start or a heartbeat: end playback
' with the reason, like an admin stop (no retry, no local fallback).
sub onParentalLimit(message as String)
    if m.adminStopped then return
    m.adminStopped = true
    m.syncTimer.control = "stop"
    m.nextSibling = invalid
    m.upNext.visible = false
    m.skipMarker.visible = false
    if m.trackPickerMode <> "" then closeTrackPicker()
    m.video.control = "stop"
    stopTranscodeSession()
    showExitDialog(PlaybackParental_Title(), message)
end sub

sub onAdminStop(message as String)
    if m.adminStopped then return
    m.adminStopped = true
    m.syncTimer.control = "stop"
    m.nextSibling = invalid
    m.upNext.visible = false
    m.skipMarker.visible = false
    if m.trackPickerMode <> "" then closeTrackPicker()
    posMs = playheadMs()
    if posMs > 0 then reportProgress(posMs, "stopped")
    m.video.control = "stop"
    stopTranscodeSession()
    showExitDialog(I18n_T("player.stoppedTitle"), message)
end sub

' The account is already playing as many streams as it may: show the
' server's sentence in a "Too many streams" dialog; OK / Back leaves the
' player. Never retried and never played some other way. Latched.
sub onStreamLimit(message as String)
    if m.adminStopped or m.limitShown then return
    m.limitShown = true
    m.syncTimer.control = "stop"
    m.nextSibling = invalid
    m.upNext.visible = false
    m.video.control = "stop"
    stopTranscodeSession()
    showExitDialog(PlaybackLimit_Title(), message)
end sub

' ── Cross-device sync ──────────────────────────────────────────────

' Polls /items/{id} while the player is paused: every 5 s tick at first,
' backing off the longer the pause lasts (PausedSync_IntervalMs). Snaps
' the playhead to view_offset_ms when it diverges from local —
' the convention is "the device that's actively playing wins, the
' paused player accepts updates from elsewhere." Self-loop guard
' ignores echoes within 2 s of our own most recent progress write.
'
' The actual fetch runs in syncTask (a Task node) — Client_GetSync
' is synchronous and MUST NOT run on this render thread, or the UI
' freezes for the duration of the request. The timer only kicks the
' task; onSyncTaskState applies the result.
sub onSyncTimerFire()
    if m.video = invalid then return
    if m.video.state <> "paused"
        m.pausedSince = invalid
        return
    end if
    if m.top.itemId = invalid or m.top.itemId = "" then return
    if m.pausedSince = invalid
        m.pausedSince = CreateObject("roTimespan")
        m.lastSyncAt = invalid
    end if
    sinceLast = -1
    if m.lastSyncAt <> invalid then sinceLast = m.lastSyncAt.TotalMilliseconds()
    if not PausedSync_Due(m.pausedSince.TotalMilliseconds(), sinceLast) then return
    ' Skip if a sync fetch is still in flight — at a 5 s cadence a
    ' slow/black-holed response shouldn't pile up overlapping runs.
    if m.syncInFlight = true then return
    m.syncInFlight = true
    m.lastSyncAt = CreateObject("roTimespan")
    m.syncTask = renewTask(m.syncTask, "ItemFetchTask", "onSyncTaskState")
    m.syncTask.itemId = m.top.itemId
    m.syncTask.control = "RUN"
end sub

' Sync fetch landed (off the render thread). Apply the cross-device
' offset using the same guards the synchronous version used: only
' while paused, ignore self-loop echoes within 2 s of our own
' progress write, and only seek when the remote offset diverges from
' local by more than 2 s.
sub onSyncTaskState()
    if m.syncTask.state <> "done" then return
    m.syncInFlight = false
    if m.video = invalid then return
    if m.video.state <> "paused" then return
    parsed = m.syncTask.result
    if parsed = invalid then return
    ' PausedSync_SeekTarget never seeks to 0 (no resume point: a pause
    ' before the started floor reads as 0 and used to rewind to the start).
    target = PausedSync_SeekTarget(parsed.view_offset_ms, playheadMs(), m.lastReportedPositionMs)
    if target < 0 then return
    seekToMs(target)
end sub

' Routed by the channel's onKeyEvent in the application. Roku
' delivers key strings: "OK", "back", "options" (the * button),
' "right" / "left" / etc. We handle the overlay-specific keys here
' so the user can interact without focus tricks (the Video node
' captures focus during playback).
function onKeyEvent(key as String, press as Boolean) as Boolean
    if not press then return false
    ' During playback the focused Video node keeps OK, Left, Right, Up and
    ' the * (options) key for its own controls and Roku's Options panel:
    ' on a Streaming Stick 4K only Down (and Back) ever reached here. So
    ' Down is the player's key: it skips the intro / credits while that
    ' button shows, plays Up Next while that shows, and otherwise opens the
    ' picker. In the picker (a LabelList with the focus) Left / Right move
    ' between Audio, Subtitles, Chapters and Night mode, Back closes it.
    if m.trackPickerMode <> ""
        if key = "back"
            closeTrackPicker()
            return true
        end if
        if key = "right" or key = "options" or key = "*"
            cycleTrackPicker()
            return true
        end if
        if key = "left"
            prev = prevPickerMode(m.trackPickerMode)
            if prev <> "" then openTrackPicker(prev)
            return true
        end if
        ' Let LabelList swallow up/down/OK natively.
        return false
    end if
    if m.activeMarker <> invalid and (key = "down" or key = "options" or key = "*")
        skipActiveMarker()
        return true
    end if
    if m.upNextShown
        if key = "down" or key = "OK"
            acceptUpNext()
            return true
        end if
        if key = "back"
            dismissUpNext()
            return true
        end if
    end if
    if key = "down" or key = "options" or key = "*"
        modes = pickerModes()
        if modes.Count() > 0
            openTrackPicker(modes[0])
            return true
        end if
    end if
    ' Back during normal playback (no overlay open) leaves the player for
    ' the screen it was opened from (Roku certification): stop playback,
    ' tear down any transcode session, and leave the press to MainScene,
    ' whose back-stack pops to the previous frame (the title page, also
    ' under a deep-linked player). The player is never the root frame, so
    ' the press can't exit the channel.
    if key = "back"
        stopForHandoff()
        return false
    end if
    return false
end function

' Leaving: Back, or MainScene swapping in another title. Terminal progress
' report before teardown — the resume offset the user expects on every
' other device. posMs = 0 means playback never actually started (or the
' user backed out at the head); skip the write so a stopped@0 doesn't
' clobber an existing resume offset.
sub stopForHandoff()
    if m.handedOff = true then return
    m.handedOff = true
    posMs = playheadMs()
    if posMs > 0 then reportProgress(posMs, "stopped")
    m.video.control = "stop"
    stopTranscodeSession()
end sub

' ── Audio + subtitle + night mode picker ───────────────────────────

function hasMultiAudio() as Boolean
    if m.file = invalid or m.file.audio_streams = invalid then return false
    return m.file.audio_streams.Count() > 1
end function

function hasExternalSubtitles() as Boolean
    if m.file = invalid or m.file.external_subtitles = invalid or type(m.file.external_subtitles) <> "roArray" then return false
    return m.file.external_subtitles.Count() > 0
end function

function hasSubtitles() as Boolean
    if hasExternalSubtitles() then return true
    if m.file = invalid or m.file.subtitle_streams = invalid then return false
    return m.file.subtitle_streams.Count() > 0
end function

' The picker's modes with something to offer, in * order.
function pickerModes() as Object
    modes = []
    if hasMultiAudio() then modes.push("audio")
    if hasSubtitles() then modes.push("subtitle")
    if hasChapters() then modes.push("chapter")
    if m.item <> invalid and NightMode_Offered(m.item.type, m.file) then modes.push("night")
    if isBook() then modes.push("speed")
    return modes
end function

' The mode * moves to from mode ("" = close).
function nextPickerMode(mode as String) as String
    modes = pickerModes()
    for i = 0 to modes.Count() - 1
        if modes[i] = mode
            if i + 1 < modes.Count() then return modes[i + 1]
            return ""
        end if
    end for
    return ""
end function

' The mode Left moves to from mode ("" = none).
function prevPickerMode(mode as String) as String
    modes = pickerModes()
    for i = 0 to modes.Count() - 1
        if modes[i] = mode
            if i > 0 then return modes[i - 1]
            return ""
        end if
    end for
    return ""
end function

function pickerHint(mode as String) as String
    modes = pickerModes()
    if modes.Count() < 2 then return I18n_T("player.closeHint")
    names = { audio: "player.modeAudio", subtitle: "player.modeSubtitles", chapter: "player.modeChapters", night: "player.modeNight", speed: "player.modeSpeed" }
    listed = []
    for each md in modes
        listed.push(I18n_T(names[md]))
    end for
    return I18n_TP("player.switchHint", { modes: listed.Join(", ") })
end function

function hasChapters() as Boolean
    if m.file = invalid or m.file.chapters = invalid or type(m.file.chapters) <> "roArray" then return false
    return m.file.chapters.Count() > 1
end function

sub openTrackPicker(mode as String)
    m.trackPickerMode = mode
    m.trackPickerAbout.visible = (mode = "night")
    if mode = "night"
        m.trackPickerTitle.text = I18n_TP("player.nightTitle", { hint: pickerHint(mode) })
        root = createObject("roSGNode", "ContentNode")
        off = "● "
        on = "  "
        cur = 0
        if m.nightActive
            off = "  "
            on = "● "
            cur = 1
        end if
        root.createChild("ContentNode").title = off + I18n_T("common.off")
        root.createChild("ContentNode").title = on + I18n_T("common.on")
        m.trackPickerList.content = root
        m.trackPickerList.jumpToItem = cur
    else if mode = "audio"
        m.trackPickerTitle.text = I18n_TP("player.audioTitle", { hint: pickerHint(mode) })
        m.trackPickerList.content = buildAudioContent()
        m.trackPickerList.jumpToItem = m.activeAudioIndex
    else if mode = "speed"
        m.trackPickerTitle.text = I18n_TP("player.speedTitle", { hint: pickerHint(mode) })
        root = createObject("roSGNode", "ContentNode")
        cur = 0
        speeds = bookSpeeds()
        for i = 0 to speeds.Count() - 1
            root.createChild("ContentNode").title = speedLabel(speeds[i])
            if Abs(speeds[i] - m.bookRate) < 0.01 then cur = i
        end for
        m.trackPickerList.content = root
        m.trackPickerList.jumpToItem = cur
    else if mode = "chapter"
        m.trackPickerTitle.text = I18n_TP("player.chaptersTitle", { hint: pickerHint(mode) })
        root = createObject("roSGNode", "ContentNode")
        for each label in Chapters_Rows(m.file.chapters)
            root.createChild("ContentNode").title = label
        end for
        m.trackPickerList.content = root
        cur = Chapters_IndexAt(m.file.chapters, playheadMs())
        if cur < 0 then cur = 0
        m.trackPickerList.jumpToItem = cur
    else
        m.trackPickerTitle.text = I18n_TP("player.subtitlesTitle", { hint: pickerHint(mode) })
        m.trackPickerList.content = buildSubtitleContent()
        ' +1 because index 0 in the LabelList is the synthetic "Off" row.
        cursor = 0
        if m.activeSubtitleIndex >= 0 then cursor = m.activeSubtitleIndex + 1
        m.trackPickerList.jumpToItem = cursor
    end if
    m.trackPicker.visible = true
    m.trackPickerList.setFocus(true)
end sub

' * moves audio → subtitles → chapters → night mode → closed, skipping
' modes with nothing to offer.
sub cycleTrackPicker()
    nxt = nextPickerMode(m.trackPickerMode)
    if nxt = ""
        closeTrackPicker()
    else
        openTrackPicker(nxt)
    end if
end sub

sub closeTrackPicker()
    m.trackPickerMode = ""
    m.trackPicker.visible = false
    m.video.setFocus(true)
end sub

function buildAudioContent() as Object
    root = createObject("roSGNode", "ContentNode")
    if m.file = invalid or m.file.audio_streams = invalid then return root
    for i = 0 to m.file.audio_streams.Count() - 1
        s = m.file.audio_streams[i]
        node = root.createChild("ContentNode")
        prefix = "  "
        if i = m.activeAudioIndex then prefix = "● "
        lang = "und"
        if s.language <> invalid and s.language <> "" then lang = s.language
        codec = ""
        if s.codec <> invalid then codec = s.codec
        ch = ""
        if s.channels <> invalid then ch = I18n_TP("track.channels", { channels: s.channels })
        parts = [lang]
        if codec <> "" then parts.push(codec)
        if ch <> "" then parts.push(ch)
        if s.title <> invalid and s.title <> "" then parts.push(s.title)
        node.title = prefix + buildJoin(parts, " · ")
    end for
    return root
end function

function buildSubtitleContent() as Object
    root = createObject("roSGNode", "ContentNode")
    offNode = root.createChild("ContentNode")
    if m.activeSubtitleIndex < 0
        offNode.title = "● " + I18n_T("player.subtitlesOff")
    else
        offNode.title = "  " + I18n_T("player.subtitlesOff")
    end if
    if m.file = invalid or m.file.subtitle_streams = invalid then return root
    ' Through a session an image track is burned in when picked — say so
    ' on its row. Not on a multi-part movie, which can't be burned.
    burnable = inServerSession() and not m.stacked
    for i = 0 to m.file.subtitle_streams.Count() - 1
        s = m.file.subtitle_streams[i]
        node = root.createChild("ContentNode")
        prefix = "  "
        if i = m.activeSubtitleIndex then prefix = "● "
        parts = [Subtitles_LangLabel(s, Subtitles_WillBurn(s, burnable))]
        if s.forced = true then parts.push(I18n_T("track.forced"))
        ' SDH (Subtitles for the Deaf and Hard-of-hearing). The server
        ' now flags these per stream (subtitle_streams[].sdh); mark the
        ' row so the user can tell SDH tracks apart, mirroring the web
        ' client's " (SDH)" badge.
        if s.sdh = true then parts.push("sdh")
        if s.title <> invalid and s.title <> "" then parts.push(s.title)
        node.title = prefix + buildJoin(parts, " · ")
    end for
    ext = m.file.external_subtitles
    if ext <> invalid and type(ext) = "roArray"
        n = m.file.subtitle_streams.Count()
        for j = 0 to ext.Count() - 1
            node = root.createChild("ContentNode")
            prefix = "  "
            if n + j = m.activeSubtitleIndex then prefix = "● "
            node.title = prefix + Subtitles_ExternalLabel(ext[j])
        end for
    end if
    return root
end function

function buildJoin(parts as Object, sep as String) as String
    out = ""
    first = true
    for each p in parts
        if first
            out = p
            first = false
        else
            out = out + sep + p
        end if
    end for
    return out
end function

' LabelList delivers itemSelected when the user presses OK on a row.
sub onTrackPickerSelect()
    idx = m.trackPickerList.itemSelected
    ' A night mode switch is on its way: the next stream takes over the
    ' tracks and position of this one, so nothing changes until it plays.
    if m.nightAsking or m.nightSwitch <> invalid
        closeTrackPicker()
        return
    end if
    if m.trackPickerMode = "night"
        closeTrackPicker()
        pickNightMode(idx = 1)
        return
    end if
    ' A speed (books): save it for the book and replay from here at it.
    if m.trackPickerMode = "speed"
        speeds = bookSpeeds()
        if idx >= 0 and idx < speeds.Count() and Abs(speeds[idx] - m.bookRate) > 0.01
            rate = speeds[idx]
            startPlayerCall("PUT", ApiItemPlaybackRate(m.top.itemId), { rate: rate }, { action: "rateSaved" }, true, invalid)
            playBookAt(rate, playheadMs())
        end if
        closeTrackPicker()
        return
    end if
    ' A chapter: jump to its start. Direct play seeks; a server session
    ' (remux / transcode) restarts at the chapter, as a track switch
    ' restarts at the playhead: its playlist holds only what the server
    ' has written so far, so a seek minutes ahead has nothing to land on.
    ' A full-timeline session (VOD remux, ABR) seeks like direct play.
    if m.trackPickerMode = "chapter"
        if hasChapters() and idx >= 0 and idx < m.file.chapters.Count()
            c = m.file.chapters[idx]
            if c <> invalid and c.start_ms <> invalid
                if inServerSession() and not m.fullTimeline and m.lastTranscodeRequest <> invalid and not m.reissuing
                    reissueSessionAt(m.lastTranscodeRequest.audioStreamIndex, m.burnSubtitleIndex, c.start_ms)
                else
                    seekToMs(c.start_ms)
                end if
            end if
        end if
        closeTrackPicker()
        return
    end if
    ' One re-issue at a time: the start task is busy until the new
    ' session lands, and a second pick would race it.
    if m.reissuing
        closeTrackPicker()
        return
    end if
    m.audioIndexBeforeReissue = m.activeAudioIndex
    m.subtitleIndexBeforeReissue = m.activeSubtitleIndex
    if m.trackPickerMode = "audio"
        if m.file <> invalid and m.file.audio_streams <> invalid
            picked = m.file.audio_streams[idx]
            if picked <> invalid and idx <> m.activeAudioIndex
                m.activeAudioIndex = idx
                ' Show subtitles picks again for the new track's language
                ' (foreign audio → the full track), unless the viewer chose
                ' a subtitle: at once on a direct play, when the new
                ' session's tracks land otherwise.
                if not m.userSelectedSubtitle then m.subtitleAutoApplied = false
                ' audio_stream_index counts audio streams (`-map 0:a:N`):
                ' the track's position, not its ffprobe stream index.
                streamIdx = TranscodeRequest_AudioIndex(m.file.audio_streams, idx)
                if m.playbackMode = "direct"
                    ' The container's own tracks: the firmware switches.
                    avail = m.video.availableAudioTracks
                    if avail <> invalid and idx < avail.Count()
                        m.video.audioTrack = avail[idx].Track
                    else
                        m.pendingAudioPos = idx
                    end if
                    maybeAutoApplyPreferredSubtitle()
                else if m.playbackMode = "optimized" and m.optimizedFallback <> invalid
                    ' The optimized version carries only the default audio
                    ' track: switch to the source for the picked one.
                    fallBackFromOptimized(streamIdx)
                else
                    ' A burned-in subtitle stays burned in.
                    reissueSession(streamIdx, m.burnSubtitleIndex)
                end if
            end if
        end if
        closeTrackPicker()
    else if m.trackPickerMode = "subtitle"
        ' Any deliberate subtitle pick (a track OR Off) locks out the
        ' preferred-language auto-apply for the rest of this session, so
        ' a late-arriving prefs/track event can't override the user.
        m.userSelectedSubtitle = true
        closeTrackPicker()
        pickSubtitle(idx - 1)
    end if
end sub

' Apply a subtitle pick: rowPos is the track's position in subtitle_streams,
' -1 for Off. Through a session an image track is burned in by a re-issue,
' and turning it off (Off, or any other track) re-issues without it;
' everything else goes to the firmware's track selector (Subtitles_PickPlan).
sub pickSubtitle(rowPos as Integer)
    streams = invalid
    if m.file <> invalid then streams = m.file.subtitle_streams
    nStreams = 0
    if streams <> invalid then nStreams = streams.Count()
    if rowPos >= nStreams
        ' An external file: side-loaded; a burned-in track stops burning.
        m.activeSubtitleIndex = rowPos
        if m.burnSubtitleIndex >= 0 and inServerSession()
            audioIdx = -1
            if m.lastTranscodeRequest.audioStreamIndex <> invalid then audioIdx = m.lastTranscodeRequest.audioStreamIndex
            m.pendingSideloadUrl = sideloadUrlForRow(rowPos)
            reissueSession(audioIdx, -1)
            return
        end if
        selectSideloaded(sideloadUrlForRow(rowPos))
        return
    end if
    plan = Subtitles_PickPlan(streams, rowPos, {
        serverSession: inServerSession(),
        stacked: m.stacked,
        burnIndex: m.burnSubtitleIndex
    })
    if plan.kind = "none" then return
    if plan.kind = "unsupported"
        showPlayerDialog(TranscodeRequest_RefusalTitle(), TranscodeRequest_BurnUnsupportedText(), false)
        return
    end if
    m.activeSubtitleIndex = rowPos
    if plan.kind = "reissue"
        audioIdx = -1
        if m.lastTranscodeRequest.audioStreamIndex <> invalid then audioIdx = m.lastTranscodeRequest.audioStreamIndex
        reissueSession(audioIdx, plan.burnIndex)
        if plan.burnIndex >= 0
            ' The picture carries this one: nothing for the firmware.
            m.pendingSubtitleIndex = -1
            m.video.subtitleTrack = ""
            return
        end if
    end if
    if rowPos < 0
        ' Roku's Video node uses globalCaptionMode + the
        ' selected subtitle index from `availableSubtitleTracks`.
        ' Setting subtitleTrack to "" disables. Clear any deferred
        ' pick so a not-yet-applied selection doesn't re-enable
        ' subtitles after the user turned them off.
        m.pendingSubtitleIndex = -1
        m.video.subtitleTrack = ""
    else
        url = sideloadUrlForRow(rowPos)
        if url <> ""
            selectSideloaded(url)
        else
            applySubtitleSelection(rowPos)
        end if
    end if
end sub

' True while playing through a remux / transcode session (the cached
' request a re-issue starts from), false on a direct or optimized play.
function inServerSession() as Boolean
    if m.lastTranscodeRequest = invalid then return false
    return m.playbackMode = "remux" or m.playbackMode = "transcode"
end function

' Re-issue the active transcode session at the current playhead with a
' new audio_stream_index (relative; -1 = server default) and burned-in
' subtitle (absolute; -1 = none). The server emits one audio track and no
' subtitles per transcode / remux session, so switching language or
' burning in a subtitle can't ride the player's track selectors — only a
' fresh session carries the change.
'
' Leak guard: the old code DELETEd the current session and nulled
' m.session immediately, then fired the new task. If the user left
' during the gap (before the new session id landed), bailToHome's
' stopTranscodeSession saw m.session = invalid and skipped the DELETE,
' leaking the old session. Instead we KEEP m.session pointing at the
' current session until the new one is confirmed in onTranscodeTaskState,
' so there is always a live, deletable session for cleanup to tear
' down. The replaced session is DELETEd the moment its successor lands.
sub reissueSession(audioStreamIndex as Integer, burnIndex as Integer)
    reissueSessionAt(audioStreamIndex, burnIndex, playheadMs())
end sub

' Restart the session at positionMs with these tracks (a chapter jump, or
' the playhead for a track switch).
sub reissueSessionAt(audioStreamIndex as Integer, burnIndex as Integer, positionMs as Integer)
    if m.lastTranscodeRequest = invalid then return
    req = m.lastTranscodeRequest
    m.audioRequestBeforeReissue = req.audioStreamIndex
    m.burnIndexBeforeReissue = m.burnSubtitleIndex
    req.audioStreamIndex = audioStreamIndex
    req.burnSubtitleStreamIndex = burnIndex
    m.burnSubtitleIndex = burnIndex
    m.reissuePositionMs = positionMs
    ' Mark the current session as the one to retire once the new one
    ' arrives; leave m.session intact as the cleanup fallback.
    m.reissuing = true
    runTranscodeStart(req, m.reissuePositionMs)
end sub

' The server refused a re-issue: the current session keeps playing, so
' put the pickers and the cached request back the way they were.
sub restoreRefusedReissue()
    m.reissuing = false
    if m.nightSwitch <> invalid
        ' Nothing had changed yet (takeOverNightSwitch).
        m.nightSwitch = invalid
        return
    end if
    m.activeAudioIndex = m.audioIndexBeforeReissue
    m.activeSubtitleIndex = m.subtitleIndexBeforeReissue
    m.burnSubtitleIndex = m.burnIndexBeforeReissue
    if m.lastTranscodeRequest <> invalid
        m.lastTranscodeRequest.audioStreamIndex = m.audioRequestBeforeReissue
        m.lastTranscodeRequest.burnSubtitleStreamIndex = m.burnIndexBeforeReissue
    end if
end sub

' ── Night mode ─────────────────────────────────────────────────────

' A pick in the Night mode picker. Off is remembered at once, On when the
' server has applied it. Turning it on or off changes what the server would
' decide (a direct play has no session to filter), so ask again; the video
' plays on meanwhile.
sub pickNightMode(on as Boolean)
    if not on then Prefs_SetNightMode(false)
    if on = m.nightActive
        if not on
            ' Asked for and not applied: stop asking.
            m.nightWanted = false
            if m.lastTranscodeRequest <> invalid then m.lastTranscodeRequest.nightMode = false
        end if
        return
    end if
    if m.reissuing or not isStreamUp() then return
    m.nightAsking = true
    startPlayerCall("POST", ApiItemPlaybackDecision(m.top.itemId), NightMode_DecisionBody(m.file.id, on), { action: "nightDecision", on: on }, true, invalid)
end sub

function isStreamUp() as Boolean
    st = m.video.state
    return st = "playing" or st = "paused" or st = "buffering"
end function

' The decision the current stream plays by.
function currentDecision() as Object
    if inServerSession()
        req = m.lastTranscodeRequest
        return { mode: m.playbackMode, height: req.height, videoCopy: req.videoCopy, supportsHevc: req.supportsHevc }
    end if
    return { mode: "direct", height: m.localDecision.height, videoCopy: false, supportsHevc: m.localDecision.supportsHevc }
end function

' The decision for a switch landed. A refusal, or no night mode for this
' video, leaves the stream alone and says so.
sub onNightDecision(result as Dynamic, on as Boolean)
    if m.adminStopped or m.limitShown or m.handedOff = true then return
    if m.reissuing or not isStreamUp() then return
    plan = NightMode_Plan(result, currentDecision(), on)
    print "[player] night mode switch on="; on; " plan="; plan.kind; " night="; plan.night
    if plan.kind = "limit"
        showPlayerDialog(PlaybackLimit_Title(), plan.message, false)
        return
    end if
    if on and (plan.kind <> "play" or not plan.night)
        showNightUnavailable()
        return
    end if
    decision = currentDecision()
    if plan.kind = "play"
        decision = plan.decision
    else if plan.kind = "optimized" and plan.fallback <> invalid
        ' The source itself, which has the audio track that's playing.
        decision = plan.fallback
    end if
    ' This Roku couldn't open the file itself: stay on the transcode.
    if m.directFellBack = true then decision = currentDecision()
    if m.stacked then decision = Playback_ForStack(decision)
    if decision.mode = "direct"
        switchToDirect(decision)
    else
        startNightSwitch(decision, on)
    end if
end sub

' Restart the stream at the playhead as a session with (or without) night
' mode, keeping the audio track and subtitles.
sub startNightSwitch(decision as Object, on as Boolean)
    running = invalid
    if inServerSession() then running = m.lastTranscodeRequest
    req = NightMode_SwitchRequest({
        itemId: m.top.itemId,
        file: m.file,
        audioRow: m.activeAudioIndex,
        subtitleRow: m.activeSubtitleIndex,
        request: running
    }, decision, on)
    url = ""
    if req.burnSubtitleStreamIndex < 0 then url = subtitleUrlIn(true)
    m.nightSwitch = { on: on, mode: decision.mode, request: req, sideloadUrl: url }
    m.reissuePositionMs = playheadMs()
    m.reissuing = true
    runTranscodeStart(req, m.reissuePositionMs)
end sub

' The switch's session is here: stop the old stream and make the session's
' request, tracks and mode the player's.
sub takeOverNightSwitch(sw as Object)
    paused = (m.video.state = "paused")
    m.video.control = "stop"
    m.pauseOnStart = paused
    m.nightWanted = sw.on
    m.playbackMode = sw.mode
    m.lastTranscodeRequest = sw.request
    m.burnSubtitleIndex = sw.request.burnSubtitleStreamIndex
    m.optimizedFallback = invalid
    m.directStreamPath = ""
    m.pendingAudioPos = -1
    m.pendingSubtitleIndex = -1
    ' Selected with the session's content (attachSideloadSubtitles).
    m.pendingSideloadUrl = sw.sideloadUrl
    if m.burnSubtitleIndex >= 0 then m.video.subtitleTrack = ""
end sub

' Night mode went off and the file plays by itself: back to a direct play at
' the playhead, on the same audio track and subtitle.
sub switchToDirect(decision as Object)
    paused = (m.video.state = "paused")
    m.item.view_offset_ms = playheadMs()
    m.video.control = "stop"
    stopTranscodeSession()
    m.nightWanted = false
    ' The tracks playing are kept, not picked again.
    m.audioPrefApplied = true
    url = subtitleUrlIn(false)
    m.pendingSideloadUrl = url
    startPlayback(decision, -1)
    m.pauseOnStart = paused
    if m.activeAudioIndex <> SettingsPrefs_DefaultAudioPosition(m.file.audio_streams) then m.pendingAudioPos = m.activeAudioIndex
    ' The container's own track, once the firmware lists them.
    if m.activeSubtitleIndex >= 0 and url = "" then m.pendingSubtitleIndex = m.activeSubtitleIndex
end sub

' The side-loaded URL of the subtitle that's on, as a session (or a direct
' play) carries it; "" when none is on or it isn't side-loaded there.
function subtitleUrlIn(serverSession as Boolean) as String
    serverUrl = Prefs_GetServerUrl()
    if m.activeSubtitleIndex < 0 or serverUrl = invalid then return ""
    url = Subtitles_Sideload(m.file, serverUrl, Prefs_GetAssetTokenStr(), serverSession).urlByRow[m.activeSubtitleIndex.ToStr()]
    if url = invalid then return ""
    return url
end function

sub showNightUnavailable()
    showPlayerDialog(I18n_T("settings.nightMode"), I18n_T("player.nightUnavailable"), false)
end sub

' Map the user's pick to the firmware Video node's subtitle selector.
' availableSubtitleTracks is populated by Roku once playback starts;
' setting subtitleTrack to one of its TrackName entries enables it.
sub applySubtitleSelection(streamIdx as Integer)
    avail = m.video.availableSubtitleTracks
    if avail = invalid or avail.Count() = 0
        ' Subtitles aren't surfaced yet (race during initial playlist
        ' parse) — record the intent and let onAvailableSubtitleTracks
        ' apply it the moment the firmware populates the track list,
        ' rather than dropping the pick until the next interaction.
        m.pendingSubtitleIndex = streamIdx
        return
    end if
    ' availableSubtitleTracks order matches the file's subtitle_streams
    ' order. Roku's TrackName field is what subtitleTrack expects.
    if streamIdx >= 0 and streamIdx < avail.Count()
        m.video.subtitleTrack = avail[streamIdx].TrackName
        ' Applied — clear any recorded intent so it isn't re-applied.
        m.pendingSubtitleIndex = -1
    end if
end sub

' Fires when the firmware finishes populating availableSubtitleTracks
' (shortly after playback starts). If the user picked a subtitle track
' before it was ready, apply that deferred intent now.
sub onAvailableSubtitleTracks()
    ' An explicit deferred user pick takes priority over any preferred-
    ' language auto-apply: if the user chose a track before the firmware
    ' surfaced the list, honor that and stop.
    if m.pendingSubtitleIndex >= 0
        avail = m.video.availableSubtitleTracks
        if avail = invalid or avail.Count() = 0 then return
        idx = m.pendingSubtitleIndex
        if idx >= 0 and idx < avail.Count()
            m.video.subtitleTrack = avail[idx].TrackName
            m.pendingSubtitleIndex = -1
        end if
        return
    end if
    ' No pending manual pick — try the preferred-language auto-apply now
    ' that the track list is (or may be) populated.
    maybeAutoApplyPreferredSubtitle()
end sub

' Turn on the subtitle Show subtitles calls for (Subtitles_PreferredRow:
' the preferred language, the mode, and the language of the audio that
' plays), once per audio track: at the start, and again after an audio
' switch, until the viewer picks a row themselves. Runs once both the prefs
' and the firmware's availableSubtitleTracks have landed (either arrival
' calls it). A row with a side-loaded URL is selected by it (a session's
' text tracks, every external file); a direct play's own text track by its
' position in availableSubtitleTracks, which lists them in the file's order
' (as applySubtitleSelection assumes). Never burns a track in.
sub maybeAutoApplyPreferredSubtitle()
    if m.userSelectedSubtitle or m.subtitleAutoApplied then return
    if not m.prefsLoaded then return
    if m.file = invalid then return
    if m.burnSubtitleIndex <> invalid and m.burnSubtitleIndex >= 0 then return
    avail = m.video.availableSubtitleTracks
    if avail = invalid or avail.Count() = 0 then return
    m.subtitleAutoApplied = true
    audioLang = playingAudioLang()
    row = Subtitles_PreferredRow(m.file, m.preferredSubtitleLang, m.subtitleMode, audioLang)
    print "[player] subtitle pick mode="; m.subtitleMode; " audio="; audioLang; " -> row "; row
    if row < 0
        ' Nothing for this audio: off again if the last track's pick is on.
        if m.activeSubtitleIndex >= 0
            m.activeSubtitleIndex = -1
            m.pendingSubtitleIndex = -1
            m.video.subtitleTrack = ""
        end if
        return
    end if
    url = sideloadUrlForRow(row)
    if url <> ""
        m.activeSubtitleIndex = row
        selectSideloaded(url)
    else if row < avail.Count()
        m.activeSubtitleIndex = row
        m.video.subtitleTrack = avail[row].TrackName
    end if
end sub

' The language of the audio track that plays ("" when untagged).
function playingAudioLang() as String
    if m.file = invalid then return ""
    streams = m.file.audio_streams
    if streams = invalid or type(streams) <> "roArray" then return ""
    if m.activeAudioIndex < 0 or m.activeAudioIndex >= streams.Count() then return ""
    s = streams[m.activeAudioIndex]
    if s = invalid or type(s) <> "roAssociativeArray" then return ""
    return Subtitles_Str(s.language)
end function

' Tear down the active transcode session via DELETE. Best-effort —
' we don't block on the response, and a server idle-timeout sweep
' eventually cleans up any leaked sessions anyway. The point is to
' free the GPU / CPU slot promptly when the user navigates off. A start
' still in flight is given up too (abandonTranscodeStart): every caller
' is leaving this stream, and it would otherwise land as a live session
' nothing tracks.
sub stopTranscodeSession()
    abandonTranscodeStart()
    if m.session = invalid then return
    deleteTranscodeSession(m.session)
    m.session = invalid
end sub

' Fire-and-forget DELETE for a single { session_id, token } session.
' Runs on an ApiCallTask parented to MainScene (runDetachedCall), so it
' goes out even when this scene is being torn down right after — and off
' the render thread, where roUrlTransfer isn't available. With the user's
' bearer, as the server's stop route expects (the session token in the
' query is revoked with the session). Through 1.1 this went without a
' bearer and every stop was a 401, leaving the server's ffmpeg running until
' its idle sweep; servers since then also accept the session token alone,
' which is what fixes those older builds.
sub deleteTranscodeSession(sess as Object)
    if sess = invalid or sess.session_id = invalid then return
    getMainScene().callFunc("runDetachedCall", {
        method: "DELETE"
        path: ApiTranscodeStop(sess.session_id, sess.token)
        auth: true
    })
end sub

' Best-effort stream-format guess from file extension. Roku's Video
' node uses streamFormat to pick mp4 / hls / dash demuxers. Item
' detail's files[] carry no `path`, so path is usually invalid (→ mp4,
' which is what direct play's mp4 / mov / m4v containers need); typed
' Dynamic because an invalid passed to an `as String` parameter is a
' Type Mismatch that would end every direct play.
function guessStreamFormat(path as Dynamic) as String
    if path = invalid or (type(path) <> "String" and type(path) <> "roString") then return "mp4"
    lower = LCase(path)
    if Right(lower, 5) = ".m3u8" then return "hls"
    if Right(lower, 4) = ".mpd" then return "dash"
    if Right(lower, 4) = ".mkv" then return "mkv"
    if Right(lower, 4) = ".mov" then return "mp4"
    if Right(lower, 4) = ".m4v" then return "mp4"
    return "mp4"
end function

' The Skip pill is 380 wide with its right edge at 1880; a label wider than
' that (a longer translation) gets a pill that fits it, growing leftwards.
sub fitSkipMarker()
    m.skipMarkerText.width = 0
    natural = m.skipMarkerText.boundingRect().width
    w = 380
    if natural > w then w = natural + 40
    m.skipMarkerText.width = w
    m.top.findNode("skipMarkerPill").width = w
    m.skipMarker.translation = [1880 - w, 940]
end sub

sub bailToHome()
    print "[player] bail to Home"
    stopTranscodeSession()
    getMainScene().callFunc("navigateTo", "HomeScene")
end sub

' Show a one-button dialog (e.g. "Dolby Vision is not supported." or the
' damaged-file message) on the main scene, then return to Home when the user
' dismisses it.
sub showUnsupportedDialog(msg as String)
    showExitDialog(I18n_T("player.cantPlayTitle"), msg)
end sub

' One-button dialog that leaves the player when dismissed — the Dolby
' Vision and damaged-file refusals, an admin stop and too many streams.
' Every other failure bails silently.
sub showExitDialog(title as String, msg as String)
    showPlayerDialog(title, msg, true)
end sub

' One-button dialog; leaves the player when dismissed if leave is true,
' else hands the keys back to the video.
sub showPlayerDialog(title as String, msg as String, leave as Boolean)
    dlg = createObject("roSGNode", "Dialog")
    dlg.title = title
    dlg.message = msg
    dlg.buttons = [I18n_T("common.ok")]
    m.exitDialog = dlg
    m.exitDialogLeaves = leave
    ' OK press fires buttonSelected; Back press fires wasClosed. Either way we
    ' tear down + go Home (the handler guards against a double bail).
    dlg.observeField("buttonSelected", "onExitDialogClosed")
    dlg.observeField("wasClosed", "onExitDialogClosed")
    scene = getMainScene()
    if scene <> invalid then scene.dialog = dlg
end sub

sub onExitDialogClosed()
    if m.exitDialog = invalid then return
    m.exitDialog.close = true
    m.exitDialog = invalid
    if m.exitDialogLeaves
        bailToHome()
    else
        m.video.setFocus(true)
    end if
end sub

function getMainScene() as Object
    node = m.top
    while node.getParent() <> invalid
        node = node.getParent()
    end while
    return node
end function

' A fresh Task for every run: on a device a Task that has finished
' ("done") never runs again when set to RUN (a second search hung on
' "Searching..."; the library's second page never came).
function renewTask(old as Dynamic, component as String, callback as String) as Object
    if old <> invalid then old.unobserveField("state")
    t = createObject("roSGNode", component)
    t.observeField("state", callback)
    return t
end function

function chapterCount(item as Object) as Integer
    if item = invalid or item.files = invalid or item.files.Count() = 0 then return 0
    f = item.files[0]
    if f = invalid or f.chapters = invalid or type(f.chapters) <> "roArray" then return 0
    return f.chapters.Count()
end function

function bookSpeeds() as Object
    return [0.75, 1.0, 1.25, 1.5, 1.75, 2.0]
end function

' "1.25x"; 1 is "1x (normal)".
function speedLabel(rate as Float) as String
    if Abs(rate - 1) < 0.01 then return I18n_T("player.speedNormal")
    return I18n_TP("player.speed", { rate: I18n_Decimal(Str(rate).Trim()) })
end function

' ── Now playing (audio) ────────────────────────────────────────────

sub showNowPlaying()
    m.nowPlaying.visible = true
    m.top.findNode("npTitle").text = WatchState_Str(m.item.title)
    m.top.findNode("npLine2").text = ""
    m.top.findNode("npLine3").text = ""
    setNowPlayingArt(nowPlayingArtPath(m.item), m.item.updated_at)
    updateNowPlayingNext()
    ' The parent (album / book / podcast) and its parent (artist), for the
    ' lines under the title and a cover when the item has none.
    if m.item.parent_id <> invalid and m.item.parent_id <> ""
        m.npParentTask = createObject("roSGNode", "ItemFetchTask")
        m.npParentTask.observeField("state", "onNowPlayingParent")
        m.npParentTask.itemId = m.item.parent_id
        m.npParentTask.control = "RUN"
    end if
end sub

function nowPlayingArtPath(it as Dynamic) as String
    if it = invalid then return ""
    for each p in [it.poster_path, it.thumb_path, it.fanart_path]
        if p <> invalid and (type(p) = "String" or type(p) = "roString") and p <> "" then return p
    end for
    return ""
end function

sub setNowPlayingArt(path as String, version as Dynamic)
    if path = "" then return
    serverUrl = Prefs_GetServerUrl()
    if serverUrl = invalid then return
    url = AssetArtwork(serverUrl, path, 720, Prefs_GetAssetTokenStr(), version)
    m.top.findNode("npArt").uri = url
    m.top.findNode("npBackdrop").uri = url
end sub

sub onNowPlayingParent()
    t = m.npParentTask
    if t = invalid or t.state <> "done" then return
    parent = t.result
    m.npParentTask = invalid
    if parent = invalid then return
    line = WatchState_Str(parent.title)
    if m.top.findNode("npArt").uri = "" then setNowPlayingArt(nowPlayingArtPath(parent), parent.updated_at)
    if m.item.type = "track" and parent.parent_id <> invalid and parent.parent_id <> ""
        ' Album known; its parent is the artist.
        m.top.findNode("npLine3").text = line
        m.npArtistTask = createObject("roSGNode", "ItemFetchTask")
        m.npArtistTask.observeField("state", "onNowPlayingArtist")
        m.npArtistTask.itemId = parent.parent_id
        m.npArtistTask.control = "RUN"
    else
        m.top.findNode("npLine2").text = line
    end if
end sub

sub onNowPlayingArtist()
    t = m.npArtistTask
    if t = invalid or t.state <> "done" then return
    artist = t.result
    m.npArtistTask = invalid
    if artist <> invalid then m.top.findNode("npLine2").text = WatchState_Str(artist.title)
end sub

sub updateNowPlayingTime(posMs as Integer)
    total = itemDurationMs()
    fill = 0
    if total > 0 then fill = Int(900 * posMs / total)
    if fill > 900 then fill = 900
    if fill < 0 then fill = 0
    m.top.findNode("npFill").width = fill
    label = Chapters_FormatTime(posMs)
    if total > 0 then label = label + " / " + Chapters_FormatTime(total)
    if Abs(m.rate - 1) > 0.01 then label = label + "    " + speedLabel(m.rate)
    m.top.findNode("npTime").text = label
end sub

sub updateNowPlayingNext()
    if m.nowPlaying = invalid or not m.nowPlaying.visible then return
    txt = ""
    if m.nextSibling <> invalid then txt = I18n_TP("player.upNextLine", { title: WatchState_Str(m.nextSibling.title) })
    m.top.findNode("npNext").text = txt
end sub

' ── Side-loaded subtitles (Subtitles_Sideload) ─────────────────────

sub attachSideloadSubtitles(content as Object, serverUrl as String, serverSession as Boolean)
    m.sideloadUrlByRow = {}
    if m.file = invalid then return
    sl = Subtitles_Sideload(m.file, serverUrl, Prefs_GetAssetTokenStr(), serverSession)
    m.sideloadUrlByRow = sl.urlByRow
    if sl.tracks.Count() > 0 then content.SubtitleTracks = sl.tracks
    ' A pick made before this stream (an external file chosen while a
    ' burned-in track was being dropped) applies to it.
    if m.pendingSideloadUrl <> invalid and m.pendingSideloadUrl <> ""
        url = m.pendingSideloadUrl
        m.pendingSideloadUrl = ""
        selectSideloaded(url)
    end if
end sub

function sideloadUrlForRow(rowPos as Integer) as String
    if m.sideloadUrlByRow = invalid then return ""
    url = m.sideloadUrlByRow[rowPos.ToStr()]
    if url = invalid then return ""
    return url
end function

sub selectSideloaded(url as String)
    if url = "" then return
    m.pendingSubtitleIndex = -1
    m.video.globalCaptionMode = "On"
    m.video.subtitleTrack = url
end sub

' ── Preferred audio language ───────────────────────────────────────

' The track for the preferred audio language, -1 for the file's default.
function preferredAudioPosition() as Integer
    if not m.prefsLoaded or m.file = invalid then return -1
    return SettingsPrefs_AudioPosition(m.file.audio_streams, m.preferredAudioLang)
end function

' A direct play's preferred track, once the firmware lists them (in the
' file's order, as the subtitle tracks are).
sub onAvailableAudioTracks()
    if m.pendingAudioPos < 0 then return
    avail = m.video.availableAudioTracks
    if avail = invalid or m.pendingAudioPos >= avail.Count() then return
    m.video.audioTrack = avail[m.pendingAudioPos].Track
    m.pendingAudioPos = -1
end sub
