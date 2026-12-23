' Night mode: quieter loud scenes, clearer speech. The server filters the
' sound of a session (stereo AAC, the picture untouched), so nothing here
' touches audio: the player asks for it with "night_mode": true on the play
' decision and on the session start, and the start's echo is the only proof
' that what plays is filtered. A server without the feature, or none of
' whose workers has it, leaves the echo out and the title plays as before.
'
' On or off is this Roku's own setting (Prefs_GetNightMode). Pure —
' tests/NightMode_test.brs. Depends on Decide.brs, TranscodeRequest.brs and
' Subtitles.brs.

' Whether to offer it: a video with a sound track. Never music, audiobooks
' or podcasts, whatever their file looks like (an MP3's cover reads as a
' video stream).
function NightMode_Offered(itemType as Dynamic, file as Dynamic) as Boolean
    if file = invalid or type(file) <> "roAssociativeArray" then return false
    if playbackStr(file.video_codec) = "" then return false
    t = playbackStr(itemType)
    if t = "track" or t = "audiobook" or t = "audiobook_chapter" or t = "podcast_episode" then return false
    if playbackStr(file.audio_codec) <> "" then return true
    streams = file.audio_streams
    return streams <> invalid and type(streams) = "roArray" and streams.Count() > 0
end function

' True when a decision or a session start says the sound is filtered.
function NightMode_Applied(data as Dynamic) as Boolean
    if data = invalid or type(data) <> "roAssociativeArray" then return false
    v = data.night_mode
    if type(v) <> "Boolean" and type(v) <> "roBoolean" then return false
    return v
end function

' The playback-decision body; the key is left out when off, so an older
' server sees the body it always did.
function NightMode_DecisionBody(fileId as String, on as Boolean) as Object
    body = { file_id: fileId }
    if on then body.night_mode = true
    return body
end function

' Playback_PlanFromServer for a decision asked with night mode on (on true)
' or off, plus:
'   night           worth asking the session for: the server said it
'                   applies, or the call failed and only the session's own
'                   answer can tell. False when the server answered without
'                   it: play normally.
'   directFallback  set when this Roku chose a session itself only for
'                   night mode (the call failed): the direct play to go back
'                   to if that session won't start.
' A direct play can't be filtered, so with night true it becomes a remux.
function NightMode_Plan(result as Dynamic, localDecision as Object, on as Boolean) as Object
    plan = Playback_PlanFromServer(result, localDecision)
    plan.night = false
    if not on then return plan
    data = invalid
    if result <> invalid and type(result) = "roAssociativeArray" and result.ok = true then data = result.data
    answered = data <> invalid and type(data) = "roAssociativeArray"
    plan.night = not answered or NightMode_Applied(data)
    if plan.night and plan.kind = "play" and plan.decision.mode = "direct"
        if not answered then plan.directFallback = plan.decision
        plan.decision = Playback_ForStack(plan.decision)
    end if
    return plan
end function

' The session request a switch during playback starts with: the same item,
' audio track and subtitles as the stream it replaces. cur is
'   { itemId, file, audioRow, subtitleRow,
'     request }   ' the running session's request, invalid on a direct play
' A direct play has every track in the file; a session carries one audio
' track, and an image subtitle only burned in.
function NightMode_SwitchRequest(cur as Object, decision as Object, on as Boolean) as Object
    if cur.request <> invalid
        audioIdx = cur.request.audioStreamIndex
        burn = TranscodeRequest_BurnIndex(cur.request)
    else
        audioIdx = TranscodeRequest_AudioIndex(cur.file.audio_streams, cur.audioRow)
        burn = -1
        pick = Subtitles_PickPlan(cur.file.subtitle_streams, cur.subtitleRow, { serverSession: true, stacked: false, burnIndex: -1 })
        if pick.kind = "reissue" then burn = pick.burnIndex
    end if
    return {
        itemId: cur.itemId,
        fileId: cur.file.id,
        height: decision.height,
        videoCopy: decision.videoCopy,
        supportsHevc: decision.supportsHevc,
        audioStreamIndex: audioIdx,
        burnSubtitleStreamIndex: burn,
        nightMode: on
    }
end function
