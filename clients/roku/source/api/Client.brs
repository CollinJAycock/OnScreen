' OnScreen API client wrapping roUrlTransfer.
'
' Two paths:
'   - Synchronous (Client_GetSync, Client_PostSync) — block the
'     calling task on the response. Fine for setup / login flows
'     where the user is staring at a "Connecting..." spinner anyway.
'   - Async via message port (Client_StartAsync) — the caller hands
'     us a message port; we fire the request and return the
'     transfer object. The calling Task node then waits for an
'     roUrlEvent on the port. This is the only pattern that works
'     inside SceneGraph Tasks (BrightScript Tasks are cooperative —
'     blocking calls freeze the UI).
'
' All requests get the Authorization header injected from the
' stored bearer token (Prefs.brs). Login / refresh skip auth
' explicitly via the `auth` argument so they don't carry the
' previous (expired) token.
'
' Token expiry: the access token lives ~1 h. The synchronous helpers
' catch HTTP 401, run one refresh-token exchange (Client_RefreshSync)
' and replay the request once with the new pair. A refresh the server
' definitively rejects clears the stored auth so Prefs_IsLoggedIn()
' goes false and the UI routes back to LoginScene instead of leaving
' the user in a dead session.
'
' Two servers: everything here goes to the one that Prefs_Slot() names,
' with its address and its sign-in. In a Task that is fixed when the Task
' is made (m.apiSlot).
'
' SSL / cert validation: roUrlTransfer's defaults are sane on RokuOS
' 11+ — system trust store, hostname verification on. No equivalent
' to the OCSP soft-fail dance the Android client needed; Roku's
' firmware doesn't enforce strict OCSP and the chain check is
' identical to what every Roku channel uses.

function HttpOk() as Integer
    return 200
end function

function HttpUnauthorized() as Integer
    return 401
end function

' Build a roUrlTransfer pointed at the configured server with the
' bearer header already attached (when auth=true and a token
' exists). The caller fires the request via AsyncGetToString /
' GetToString / PostFromString and reads the response.
function Client_BuildTransfer(path as String, auth as Boolean) as Object
    serverUrl = Prefs_GetServerUrl()
    if serverUrl = invalid or serverUrl = "" then return invalid

    transfer = CreateObject("roUrlTransfer")
    transfer.SetUrl(serverUrl + path)
    transfer.SetCertificatesFile("common:/certs/ca-bundle.crt")
    ' Bound every request so a black-holed / unreachable server can't
    ' hang the calling thread indefinitely: a transfer that moves under
    ' 1 byte/s for 15 s is aborted. roUrlTransfer has no SetTimeout (it
    ' isn't in ifUrlTransfer / ifHttpAgent — calling it is a "member
    ' function not found" crash on the first request); the minimum
    ' transfer rate is the documented equivalent. Client_SendOnce also
    ' caps its own wait (Client_RequestTimeoutMs). 15 s is generous for
    ' the JSON API calls that use this builder (transcode-start has its
    ' own longer server-side budget but still returns its session JSON
    ' quickly).
    transfer.SetMinimumTransferRate(1, 15)
    transfer.AddHeader("Accept", "application/json")
    transfer.AddHeader("Content-Type", "application/json")
    ' The channel's language, so the server's own messages (errors, the
    ' play decision's sentences) come in it (docs/i18n.md).
    transfer.AddHeader("Accept-Language", I18n_Lang())
    ' Declarative capability profile (docs/capability-profiles.md), mirroring the
    ' web client. Drives server-side transcode target selection.
    transfer.AddHeader("X-Client-Capabilities", Client_CapabilitiesHeader())

    if auth
        token = Prefs_GetAccessToken()
        if token <> invalid and token <> ""
            transfer.AddHeader("Authorization", "Bearer " + token)
        end if
    end if

    return transfer
end function

' Builds the X-Client-Capabilities header from this Roku's decode capabilities.
' Self-contained (HEVC probe inlined) so it's in scope wherever Client.brs is —
' the fetch Tasks include Client.brs but not the playback Decide.brs. Mirrors
' Playback_SupportsHevc's roDeviceInfo probe. The server uses this for transcode
' target selection and the POST /items/{id}/playback-decision endpoint, which
' the player asks before every video and whose verdict is final
' (Playback_PlanFromServer) — so the header never claims more than this
' Roku plays: mp4 / mov / m4v only, like Playback_Decide (no mkv, no ts —
' the Video node gets streamFormat "mp4"). ac3 / eac3 are declared on
' purpose although the local Decide leaves them out: the server copies them
' into a remux (Dolby passthrough), which Rokus have played since this
' header shipped, so an mp4 + ac3 direct play uses the same decoder. The
' local exclusion is about ac3 inside mkv and pre-2018 boxes without OS
' passthrough; that fallback Decide stays conservative, and mkv stays
' undeclared. flac is left out (not direct-played in a video). Resolution,
' bit depth and HDR follow this Roku and the TV it is plugged into (see
' Client_DeviceCaps), so an HD Roku, or a 4K one on a non-HDR TV, gets a
' tone-mapped transcode instead of an HDR stream it would show washed out.
' See docs/capability-profiles.md for the grammar.
function Client_CapabilitiesHeader() as String
    return Client_CapabilitiesHeaderFor(Client_DeviceCaps())
end function

' What this Roku decodes and its display shows. Anything the firmware
' doesn't report counts as unsupported: a missing claim costs a transcode,
' a wrong one a broken picture.
'   hevc   - decodes HEVC
'   hevc10 - decodes HEVC Main 10
'   uhd    - the video output is 2160p (Settings > Display type)
'   hdr10  - the display takes HDR10
'   hlg    - the display takes HLG
function Client_DeviceCaps() as Object
    caps = { hevc: false, hevc10: false, uhd: false, hdr10: false, hlg: false, aacChannels: 2, passthrough: [] }
    info = CreateObject("roDeviceInfo")
    if info = invalid then return caps
    ' Called directly: naming a method to test it (info.CanDecodeVideo <>
    ' invalid) is a runtime error on a device, though brs accepts it.
    ' Roku OS 11, the floor, has every method used here.
    r = info.CanDecodeVideo({ Codec: "hevc" })
    if r <> invalid then caps.hevc = Client_IsTrue(r.Result)
    r = info.CanDecodeVideo({ Codec: "hevc", Profile: "main 10" })
    if r <> invalid then caps.hevc10 = Client_IsTrue(r.Result)
    mode = info.GetVideoMode()
    caps.uhd = Prefs_IsString(mode) and Instr(1, mode, "2160") = 1
    props = info.GetDisplayProperties()
    if props <> invalid
        caps.hdr10 = Client_IsTrue(props.Hdr10)
        caps.hlg = Client_IsTrue(props.HLG)
    end if
    ' AAC's channel limit: stereo on a Streaming Stick 4K. maxAudioChannels
    ' caps every codec but the passthrough ones, so a 5.1 source is
    ' downmixed to a stereo AAC the Roku can decode, while Dolby for a
    ' receiver keeps its channels. CanDecodeAudio with a channel count
    ' (GetAudioDecodeInfo, which reported it directly, is deprecated).
    for each ch in [8, 6]
        r = info.CanDecodeAudio({ Codec: "aac", ChCnt: ch })
        if r <> invalid and Client_IsTrue(r.result)
            caps.aacChannels = ch
            exit for
        end if
    end for
    ' What the HDMI sink takes as a bitstream (a receiver, or the TV):
    ' AC-3 and E-AC-3 on that Roku, never TrueHD or DTS.
    for each codec in ["ac3", "eac3"]
        r = info.CanDecodeAudio({ Codec: codec, PassThru: 1 })
        if r <> invalid and Client_IsTrue(r.result) then caps.passthrough.Push(codec)
    end for
    return caps
end function

' True only for a Boolean true: a field an older firmware doesn't report is
' invalid, and comparing invalid with true is a type mismatch.
function Client_IsTrue(v as Dynamic) as Boolean
    t = type(v)
    if t <> "Boolean" and t <> "roBoolean" then return false
    return v
end function

' The header for a device with the given Client_DeviceCaps. Pure -
' tests/Capabilities_test.brs. optimized=1 (v2.6) says this player can
' play an optimized version the play decision hands it (an MP4, H.264 /
' AAC, direct-played from its own stream_url). vodRemux=1 (v3) asks for a
' remux as one complete VOD playlist: Roku OS 16 labels the growing EVENT
' playlist a remux otherwise gets "Rewind live TV" on its trickplay bar.
' The session then starts at 0 and the player seeks to the resume point
' (start_offset_sec 0, full_timeline), the path ABR sessions already use.
function Client_CapabilitiesHeaderFor(caps as Object) as String
    video = "h264"
    if caps.hevc = true then video = video + ":h265"
    header = "videoDecoder=" + video
    ' Playback_DirectAudioCodecs plus ac3 / eac3 (passthrough, see above);
    ' Playback_DirectContainers (the server's "mp4" covers mov and m4v).
    header = header + ",audioDecoder=aac:mp3:ac3:eac3"
    header = header + ",protocols=mp4"
    if caps.uhd = true
        header = header + ",maxWidth=3840,maxHeight=2160"
    else
        header = header + ",maxWidth=1920,maxHeight=1080"
    end if
    aacCh = 2
    if caps.aacChannels <> invalid and caps.aacChannels >= 1 then aacCh = caps.aacChannels
    header = header + ",maxAudioChannels=" + aacCh.ToStr()
    if caps.hevc = true and caps.hevc10 = true
        header = header + ",maxbitdepth=10"
    else
        header = header + ",maxbitdepth=8"
    end if
    ' HDR needs the 10-bit decoder as well as the display. hlg is sent
    ' only with hdr=1: without it hdr=0 already tone-maps HLG.
    if caps.hdr10 = true and caps.hevc10 = true
        header = header + ",hdr=1"
        if caps.hlg = true
            header = header + ",hlg=1"
        else
            header = header + ",hlg=0"
        end if
    else
        header = header + ",hdr=0"
    end if
    if caps.passthrough <> invalid and caps.passthrough.Count() > 0
        header = header + ",audioPassthrough=" + caps.passthrough.Join(":")
    end if
    header = header + ",optimized=1,vodRemux=1"
    return header
end function

' Synchronous GET. Returns the parsed JSON envelope unwrapped to
' .data, or invalid on failure (network, non-200, parse error). Task
' threads only, like every call here. Built on Client_RequestSync (async
' transfer + wait): a synchronous GetToString gives no status code, and
' roUrlTransfer has no GetResponseCode, so the old version crashed on a
' device. The 401 refresh + single replay is RequestSync's.
function Client_GetSync(path as String, auth as Boolean) as Dynamic
    res = Client_RequestSync("GET", path, invalid, invalid, auth)
    if res.code < 200 or res.code >= 300 then return invalid
    return Json_UnwrapData(Json_Parse(res.raw))
end function

' Synchronous POST with a JSON body. Same caveats as GetSync.
'
' Goes through Client_RequestSync: roUrlTransfer.PostFromString returns
' the HTTP status as an Integer and discards the response body, so the
' old "raw = PostFromString(...) → Json_Parse(raw)" read never had a body
' to parse (and handed Json_Parse an Integer — a Type Mismatch). The async
' POST + wait in Client_SendOnce is how a POST response is read. Any 2xx
' counts: POST /auth/pair/code answers 201 Created.
function Client_PostSync(path as String, body as Object, auth as Boolean) as Dynamic
    res = Client_RequestSync("POST", path, body, invalid, auth)
    if res.code < 200 or res.code >= 300 then return invalid
    return Json_UnwrapData(Json_Parse(res.raw))
end function

' Upper bound on one request in Client_SendOnce, on top of the transfer's
' minimum-rate abort.
function Client_RequestTimeoutMs() as Integer
    return 20000
end function

' How long the box at home may take before MainScene asks whether it is
' still there. One that lost its power refuses nothing, it just never
' answers, and Client_RequestTimeoutMs is long to look at an empty screen.
function Client_BoxSlowMs() as Integer
    return 3000
end function

' Synchronous request that keeps the status code and the response body,
' error bodies included — for callers that must tell a 403
' PLAYBACK_STOPPED or a 409 ALREADY_REPORTED from a network failure (the
' GetSync / PostSync helpers collapse every failure to invalid).
' Returns { code, raw }: code is the HTTP status, a negative curl code on a
' network failure, or 0 when the request never completed (no server URL,
' timed out); raw is the body ("" when none). Feed it to ApiResult_From.
'
' method is GET, POST, PUT or DELETE. body is sent as JSON for POST / PUT
' (invalid → "{}"); ignored otherwise. headers (optional AA) are added on
' top of Client_BuildTransfer's. Same 401 refresh + single replay as the
' other *Sync helpers, and the same rule: Task threads only.
function Client_RequestSync(method as String, path as String, body as Dynamic, headers as Dynamic, auth as Boolean) as Object
    res = Client_SendOnce(method, path, body, headers, auth)
    if res.code = HttpUnauthorized() and auth
        if not Client_RefreshSync() then return res
        ' Rebuilt inside SendOnce, so the replay carries the new bearer.
        res = Client_SendOnce(method, path, body, headers, auth)
    end if
    ' No answer at all: MainScene may have another server (onServerSilent).
    if res.code <= 0 then Client_TellApp("serverSilent")
    return res
end function

' Tell MainScene about the server of this Task through a field of m.global,
' which exists only while the channel runs.
sub Client_TellApp(field as String)
    g = m.global
    if m.leaving = true or g = invalid then return
    if g.hasField(field) then g.setField(field, Prefs_Slot())
end sub

' One attempt, no refresh. Fired async on a private port and waited on,
' because the synchronous PostFromString discards the response body; GET /
' DELETE ride the same path so every method honours the same timeout.
function Client_SendOnce(method as String, path as String, body as Dynamic, headers as Dynamic, auth as Boolean) as Object
    failed = { code: 0, raw: "" }
    transfer = Client_BuildTransfer(path, auth)
    if transfer = invalid then return failed
    ' Without this roUrlTransfer drops the body of any non-2xx response,
    ' and with it the error envelope's code + message.
    transfer.RetainBodyOnError(true)
    if headers <> invalid and type(headers) = "roAssociativeArray"
        for each name in headers
            value = headers[name]
            if value <> invalid then transfer.AddHeader(name, value)
        end for
    end if
    port = CreateObject("roMessagePort")
    transfer.SetMessagePort(port)
    verb = UCase(method)
    started = false
    if verb = "POST" or verb = "PUT" or verb = "PATCH"
        payload = "{}"
        if body <> invalid then payload = FormatJson(body)
        ' SetRequest turns the POST call into a PUT / PATCH.
        if verb <> "POST" then transfer.SetRequest(verb)
        started = transfer.AsyncPostFromString(payload)
    else
        if verb <> "GET" then transfer.SetRequest(verb)
        started = transfer.AsyncGetToString()
    end if
    if not started then return failed
    patience = Client_RequestTimeoutMs()
    slow = 0
    if Prefs_Slot() = "box" then slow = Client_BoxSlowMs()
    while true
        msg = invalid
        if slow > 0
            msg = wait(slow, port)
            if msg = invalid then Client_TellApp("serverSilent")
            ' It goes on: a box that is there may only be slow.
            patience = patience - slow
            slow = 0
        end if
        if msg = invalid then msg = wait(patience, port)
        if msg = invalid
            transfer.AsyncCancel()
            return failed
        end if
        ' GetInt() = 1 is "transfer complete" (2 would be "started").
        if type(msg) = "roUrlEvent" and msg.GetInt() = 1
            raw = msg.GetString()
            if raw = invalid then raw = ""
            return { code: msg.GetResponseCode(), raw: raw }
        end if
    end while
    return failed
end function

' Exchange the stored refresh token for a fresh token pair after a
' 401. Returns true when the caller should rebuild + replay its
' request (new tokens persisted, or another thread already rotated
' them). When the server definitively rejects the refresh token the
' stored auth is cleared — Prefs_IsLoggedIn() goes false and the UI
' lands on LoginScene at the next launch / navigation — and the
' in-flight request surfaces to its caller as a plain failure.
'
' Single-flight: several Tasks hit their 401 together once the access
' token lapses (Home starts three at once), and the server rotates the
' refresh token on first use and answers 401 to the others. So only the
' Task holding m.global.authGate (components/common/AuthGate) asks; the
' rest wait for it and replay with the pair it stored — a loser's 401
' used to clear that fresh session.
'
' Synchronous, same rules as the other *Sync helpers: fine inside a
' Task thread, never on the render thread.
function Client_RefreshSync() as Boolean
    refresh = Client_StoredRefresh()
    if not Prefs_IsNonEmptyString(refresh)
        ' Nothing to refresh with — the session is unrecoverable.
        Prefs_ClearAuth(Prefs_Slot())
        return false
    end if

    gate = Client_AuthGate()
    if gate = invalid then return Client_RefreshWith(refresh)

    ticket = gate.callFunc("tryBeginRefresh", {})
    if not Client_IsTicket(ticket)
        ' Another Task is refreshing: wait for it, then go by what it stored.
        Client_WaitForRefresh(gate)
        if Client_RefreshRotated(refresh, false) then return true
        ' It ended the session (cleared the tokens).
        if not Prefs_IsNonEmptyString(Client_StoredRefresh()) then return false
        ' It failed without rotating (a network error): try ourselves.
        ticket = gate.callFunc("tryBeginRefresh", {})
        if not Client_IsTicket(ticket) then return false
    end if

    ' Re-read under the gate: a refresh may have finished between our read
    ' and taking it.
    current = Client_StoredRefresh()
    if not Prefs_IsNonEmptyString(current)
        ok = false
    else if current <> refresh
        ok = true
    else
        ok = Client_RefreshWith(refresh)
    end if
    gate.callFunc("endRefresh", ticket)
    return ok
end function

' The refresh token stored for this Task's server.
function Client_StoredRefresh() as Dynamic
    return Prefs_Get(Prefs_KeyIn(PrefsKeyRefreshToken()))
end function

' The render-thread gate MainScene publishes on m.global (AuthGate.xml), one
' for each server. invalid in the brs tests and before MainScene has made
' it; the refresh then runs ungated.
function Client_AuthGate() as Dynamic
    g = m.global
    if g = invalid then return invalid
    if Prefs_Slot() = "box" then gate = g.boxAuthGate else gate = g.authGate
    if type(gate) <> "roSGNode" then return invalid
    return gate
end function

' AuthGate.tryBeginRefresh's answer: a ticket (> 0) when this Task holds
' the refresh.
function Client_IsTicket(ticket as Dynamic) as Boolean
    t = type(ticket)
    if t <> "Integer" and t <> "roInt" and t <> "roInteger" then return false
    return ticket > 0
end function

' Waits while another Task holds the gate, at most Client_RefreshWaitMs.
sub Client_WaitForRefresh(gate as Object)
    waited = 0
    while gate.refreshing = true and waited < Client_RefreshWaitMs()
        sleep(50)
        waited = waited + 50
    end while
end sub

' Longer than one refresh request can take (Client_RequestTimeoutMs).
function Client_RefreshWaitMs() as Integer
    return 25000
end function

' True when the stored refresh token is no longer `used`: another Task
' rotated the pair. With `settle`, keeps looking for ~1.5 s, for a pair
' that's on its way into the registry.
function Client_RefreshRotated(used as String, settle as Boolean) as Boolean
    tries = 1
    if settle then tries = 16
    for i = 1 to tries
        current = Client_StoredRefresh()
        if Prefs_IsNonEmptyString(current) and current <> used then return true
        if i < tries then sleep(100)
    end for
    return false
end function

' The refresh request itself, with `refresh`. See Client_RefreshSync.
function Client_RefreshWith(refresh as String) as Boolean
    ' Client_SendOnce, not PostFromString: the new token pair is in the
    ' response body, which PostFromString discards. auth=false so the
    ' expired bearer isn't sent alongside.
    res = Client_SendOnce("POST", ApiAuthRefresh(), { refresh_token: refresh }, invalid, false)
    raw = res.raw
    code = res.code

    if code <> HttpOk()
        ' If the stored token changed while ours was in flight, another
        ' thread already won (no gate, or one taken over after a stall) —
        ' replay with its tokens instead of wiping the fresh session it
        ' persisted. Before a 401 ends the session, give such a pair a
        ' moment to land in the registry.
        if Client_RefreshRotated(refresh, code = HttpUnauthorized()) then return true
        ' 401 is the server's definitive "this refresh token is dead" —
        ' end the session. Anything else (5xx, curl-level network code)
        ' keeps the tokens so a flaky LAN doesn't log the user out.
        if code = HttpUnauthorized()
            Prefs_ClearAuth(Prefs_Slot())
            Client_TellApp("serverRejected")
        end if
        return false
    end if

    pair = Json_UnwrapData(Json_Parse(raw))
    if pair = invalid or type(pair) <> "roAssociativeArray" then return false
    access = pair["access_token"]
    newRefresh = pair["refresh_token"]
    ' Guard every value before it crosses into the typed Prefs setters
    ' (same pattern LoginScene's persistAndGoHome uses) — a partial
    ' response would otherwise be a Type Mismatch crash.
    if not Prefs_IsNonEmptyString(access) or not Prefs_IsNonEmptyString(newRefresh) then return false
    ' Signed out, or in again, while this was out: the pair is nobody's now.
    current = Client_StoredRefresh()
    if not Prefs_IsNonEmptyString(current) then return false
    if current <> refresh then return true
    assetTok = pair["asset_token"]
    if not Prefs_IsString(assetTok) then assetTok = ""
    Prefs_SetTokens(access, newRefresh, assetTok, Prefs_Slot())
    Prefs_SetUserId(pair["user_id"], Prefs_Slot())
    return true
end function

' Best-effort server-side revoke of the stored refresh token, then a
' local clear. The server only honours a body refresh_token on
' /auth/logout when the request carries a VALID bearer (an expired one
' is silently treated as anonymous and the body ignored), so rotate
' first to get a fresh bearer, then revoke the rotated token. Without
' this, a "signed out" device's 30-day refresh token stays live on the
' server. Must run BEFORE the server URL changes so the revoke reaches
' the server that issued the token. Synchronous (same rules as the
' other *Sync helpers).
sub Client_LogoutSync()
    if Prefs_IsNonEmptyString(Client_StoredRefresh())
        if Client_RefreshSync()
            refresh = Client_StoredRefresh()
            if Prefs_IsNonEmptyString(refresh)
                transfer = Client_BuildTransfer(ApiAuthLogout(), true)
                if transfer <> invalid then transfer.PostFromString(FormatJson({ refresh_token: refresh }))
            end if
        end if
    end if
    Prefs_ClearAuth(Prefs_Slot())
end sub

' Async GET. Caller provides a message port (typically the Task
' node's port); we wire it onto the transfer and fire the request.
' Caller waits on the port for an roUrlEvent — when it arrives,
' GetResponseCode + GetString on `transfer` gives the result.
'
' We return the transfer object so the caller holds a reference
' (the BrightScript GC would otherwise free it mid-flight and
' silently drop the response).
function Client_StartAsync(path as String, port as Object, auth as Boolean) as Object
    transfer = Client_BuildTransfer(path, auth)
    if transfer = invalid then return invalid

    transfer.SetMessagePort(port)
    transfer.AsyncGetToString()
    return transfer
end function

' Convenience: drain a response from an roUrlEvent + transfer pair
' the caller pulled off their port. Returns unwrapped JSON or
' invalid.
function Client_DrainAsync(event as Object) as Dynamic
    if event = invalid then return invalid
    if event.GetResponseCode() <> HttpOk() then return invalid
    return Json_UnwrapData(Json_Parse(event.GetString()))
end function
