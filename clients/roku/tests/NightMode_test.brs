' Unit tests for source/playback/NightMode.brs: where night mode is
' offered, what the server's answers mean, and the session a switch during
' playback starts. Decisions are real response bodies through
' ApiResult_From, the way the player's ApiCallTask sees them.

sub Main()
    testOffered()
    testApplied()
    testDecisionBody()
    testPlanOff()
    testPlanApplied()
    testPlanNotApplied()
    testPlanWithoutAnAnswer()
    testSwitchFromDirect()
    testSwitchWithinASession()

    print "DONE: NightMode_test"
end sub

function direct() as Object
    return { mode: "direct", height: 2160, videoCopy: false, supportsHevc: true }
end function

function planFor(code as Integer, raw as String, on as Boolean) as Object
    return NightMode_Plan(ApiResult_From(code, raw), direct(), on)
end function

sub testOffered()
    movie = ParseJson("{""id"":""f1"",""video_codec"":""h264"",""audio_codec"":""eac3"",""audio_streams"":[{""index"":1}]}")
    runBool("offered: a movie", NightMode_Offered("movie", movie), true)
    runBool("offered: an episode", NightMode_Offered("episode", movie), true)
    runBool("offered: only the track list names the sound", NightMode_Offered("movie", ParseJson("{""video_codec"":""h264"",""audio_streams"":[{""index"":1}]}")), true)
    runBool("offered: not without sound", NightMode_Offered("movie", ParseJson("{""video_codec"":""h264"",""audio_codec"":null,""audio_streams"":[]}")), false)
    runBool("offered: not for an audio file", NightMode_Offered("track", ParseJson("{""audio_codec"":""flac""}")), false)
    ' An MP3's cover reads as a video stream.
    cover = ParseJson("{""video_codec"":""mjpeg"",""audio_codec"":""mp3""}")
    for each t in ["track", "audiobook", "audiobook_chapter", "podcast_episode"]
        runBool("offered: not for a " + t, NightMode_Offered(t, cover), false)
    end for
    runBool("offered: no file", NightMode_Offered("movie", invalid), false)
end sub

sub testApplied()
    runBool("applied: echoed", NightMode_Applied(ParseJson("{""session_id"":""s"",""night_mode"":true}")), true)
    runBool("applied: absent (older server)", NightMode_Applied(ParseJson("{""session_id"":""s""}")), false)
    runBool("applied: false", NightMode_Applied(ParseJson("{""night_mode"":false}")), false)
    runBool("applied: null", NightMode_Applied(ParseJson("{""night_mode"":null}")), false)
    runBool("applied: not a boolean", NightMode_Applied(ParseJson("{""night_mode"":""true""}")), false)
    runBool("applied: no answer", NightMode_Applied(invalid), false)
end sub

sub testDecisionBody()
    runStr("body: on", FormatJson(NightMode_DecisionBody("f1", true)), "{""file_id"":""f1"",""night_mode"":true}")
    runStr("body: off leaves the key out", FormatJson(NightMode_DecisionBody("f1", false)), "{""file_id"":""f1""}")
end sub

sub testPlanOff()
    p = planFor(200, "{""data"":{""decision"":""directPlay""}}", false)
    runStr("off: the server's verdict", p.decision.mode, "direct")
    runBool("off: nothing to ask for", p.night, false)
    p = planFor(500, "", false)
    runStr("off: a failed call plays the local decision", p.decision.mode, "direct")
    runBool("off: no fallback", p.directFallback = invalid, true)
end sub

sub testPlanApplied()
    p = planFor(200, "{""data"":{""decision"":""directStream"",""night_mode"":true}}", true)
    runStr("applied: a remux", p.decision.mode, "remux")
    runBool("applied: copies the video", p.decision.videoCopy, true)
    runBool("applied: night", p.night, true)
    runBool("applied: the server asked for the session", p.directFallback = invalid, true)
    p = planFor(200, "{""data"":{""decision"":""transcode"",""night_mode"":true}}", true)
    runStr("applied: a transcode stands", p.decision.mode, "transcode")
    ' Never a direct play, whatever the verdict says.
    p = planFor(200, "{""data"":{""decision"":""directPlay"",""night_mode"":true}}", true)
    runStr("applied: a direct verdict becomes a remux", p.decision.mode, "remux")
    runInt("applied: keeps the height hint", p.decision.height, 2160)
    p = planFor(200, "{""data"":{""decision"":""somethingNew"",""night_mode"":true}}", true)
    runStr("applied: so does the local direct play", p.decision.mode, "remux")
end sub

sub testPlanNotApplied()
    p = planFor(200, "{""data"":{""decision"":""directPlay""}}", true)
    runStr("not applied: plays normally", p.decision.mode, "direct")
    runBool("not applied: not night", p.night, false)
    raw = "{""error"":{""code"":""TOO_MANY_SESSIONS"",""message"":""Two streams.""}}"
    runStr("refused: too many streams stands", planFor(429, raw, true).kind, "limit")
    runStr("refused: a damaged file stands", planFor(200, "{""data"":{""decision"":""damaged""}}", true).kind, "unplayable")
end sub

' The decision call failed: the session's own answer will tell, and the
' direct play stands behind it.
sub testPlanWithoutAnAnswer()
    p = planFor(500, "", true)
    runStr("alone: a session", p.decision.mode, "remux")
    runBool("alone: ask it for night mode", p.night, true)
    runStr("alone: the direct play behind it", p.directFallback.mode, "direct")
    p = NightMode_Plan(invalid, { mode: "transcode", height: 1080, videoCopy: false, supportsHevc: false }, true)
    runStr("alone: a transcode stands", p.decision.mode, "transcode")
    runBool("alone: with nothing behind it", p.directFallback = invalid, true)
end sub

function subFile() as Object
    raw = "{""id"":""f1"",""audio_streams"":[{""index"":1},{""index"":2}],"
    raw = raw + """subtitle_streams"":[{""index"":3,""codec"":""subrip""},{""index"":4,""codec"":""hdmv_pgs_subtitle"",""image_based"":true}],"
    raw = raw + """external_subtitles"":[{""id"":""e1"",""url"":""/x.vtt""}]}"
    return ParseJson(raw)
end function

function switchReq(audioRow as Integer, subtitleRow as Integer, running as Dynamic, on as Boolean) as Object
    remux = { mode: "remux", height: 1080, videoCopy: true, supportsHevc: true }
    return NightMode_SwitchRequest({ itemId: "i1", file: subFile(), audioRow: audioRow, subtitleRow: subtitleRow, request: running }, remux, on)
end function

sub testSwitchFromDirect()
    r = switchReq(1, -1, invalid, true)
    runStr("from direct: item", r.itemId, "i1")
    runInt("from direct: the audio track that plays", r.audioStreamIndex, 1)
    runInt("from direct: nothing to burn", r.burnSubtitleStreamIndex, -1)
    runInt("from direct: a text subtitle isn't burned", switchReq(0, 0, invalid, true).burnSubtitleStreamIndex, -1)
    runInt("from direct: an image subtitle is, by its stream index", switchReq(0, 1, invalid, true).burnSubtitleStreamIndex, 4)
    runInt("from direct: an external one isn't", switchReq(0, 2, invalid, true).burnSubtitleStreamIndex, -1)
    b = TranscodeRequest_Body(r, 61000)
    runBool("from direct: the body asks for it", b.night_mode = true, true)
    runBool("from direct: and copies the video", b.video_copy, true)
    runInt("from direct: at the playhead", b.position_ms, 61000)
end sub

sub testSwitchWithinASession()
    running = switchReq(1, 1, invalid, true)
    r = switchReq(1, 1, running, false)
    runInt("in a session: the same audio request", r.audioStreamIndex, 1)
    runInt("in a session: the same burned subtitle", r.burnSubtitleStreamIndex, 4)
    runBool("in a session: off leaves the key out", TranscodeRequest_Body(r, 0).DoesExist("night_mode"), false)
    runBool("in a session: the running request is untouched", running.nightMode, true)
    running.audioStreamIndex = -1
    runInt("in a session: the server's default track stays that", switchReq(0, -1, running, true).audioStreamIndex, -1)
end sub

sub runStr(name as String, got as String, expected as String)
    if got = expected
        print "PASS: "; name
    else
        print "FAIL: "; name; " — got "; got; ", expected "; expected
    end if
end sub

sub runInt(name as String, got as Integer, expected as Integer)
    runStr(name, got.ToStr(), expected.ToStr())
end sub

sub runBool(name as String, got as Boolean, expected as Boolean)
    if got = expected
        print "PASS: "; name
    else
        print "FAIL: "; name; " — got "; got; ", expected "; expected
    end if
end sub
