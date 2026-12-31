' The box at home (an outpost, docs/outposts.md): a small server in the
' household's own home that keeps part of what the main server has, and plays
' it without internet too. The channel is signed in on the main server and
' hears from it where the box is. At home it uses the box, and otherwise the
' main server.
'
' Two sign-ins are kept, one for each (Prefs.brs), always the same person's.
' Another device can have the box's address on another network, so before the
' channel says anything about itself the box proves that it is the one
' (HomeBox_Proof).
'
' Task threads only (HomeTask, LogoutTask): everything here waits for the
' network.

' Client_RequestSync on one of the two servers. json: the answer's body is
' an object, as OnScreen's always are, errors too.
function Home_Request(slot as String, method as String, path as String, body as Dynamic) as Object
    before = m.apiSlot
    m.apiSlot = slot
    res = Client_RequestSync(method, path, body, invalid, true)
    m.apiSlot = before
    result = ApiResult_From(res.code, res.raw)
    result.json = Prefs_IsNonEmptyString(res.raw) and HomeBox_IsAA(Json_Parse(res.raw))
    return result
end function

' One attempt on the box with another token than the stored one, or none:
' signing in there.
function Home_SendBox(method as String, path as String, token as String) as Object
    before = m.apiSlot
    m.apiSlot = "box"
    headers = {}
    if token <> "" then headers.Authorization = "Bearer " + token
    res = Client_SendOnce(method, path, invalid, headers, false)
    m.apiSlot = before
    return ApiResult_From(res.code, res.raw)
end function

' The first of the box's addresses at which it proves that it is the one, or
' "" when none has within ms. All are asked at once. The question carries no
' token and no name; roUrlTransfer follows a redirect by itself, so an answer
' counts only when it came from the address that was asked.
function Home_Ask(outpost as Object, ms as Integer) as String
    person = Prefs_Get(Prefs_KeyIn(PrefsKeyUserId(), "main"))
    if not Prefs_IsNonEmptyString(person) then return ""
    port = CreateObject("roMessagePort")
    asked = []
    for each address in outpost.addresses
        if HomeBox_IsHomeAddress(address)
            nonce = HomeBox_Nonce()
            transfer = CreateObject("roUrlTransfer")
            transfer.SetUrl(address + ApiOutpostHello(person, address, nonce))
            transfer.AddHeader("User-Agent", "OnScreen")
            transfer.SetMessagePort(port)
            if transfer.AsyncGetToString() then asked.push({ transfer: transfer, address: address, nonce: nonce })
        end if
    end for
    found = ""
    waiting = asked.Count()
    clock = CreateObject("roTimespan")
    while waiting > 0 and found = ""
        left = ms - clock.TotalMilliseconds()
        if left <= 0 then exit while ' wait(0) would wait for good
        msg = wait(left, port)
        if msg = invalid then exit while
        if type(msg) = "roUrlEvent" and msg.GetInt() = 1
            waiting = waiting - 1
            for each a in asked
                if a.transfer.GetIdentity() = msg.GetSourceIdentity() and msg.GetResponseCode() = HttpOk() and Home_CameFrom(msg, a.address)
                    if HomeBox_Proves(msg.GetString(), outpost, person, a.address, a.nonce) then found = a.address
                end if
            end for
        end if
    end while
    for each a in asked
        a.transfer.AsyncCancel()
    end for
    return found
end function

' Whether an answer came from the address that was asked. A Roku that doesn't
' say where it came from has to be believed; an IPv6 address can be written
' in more than one way, so those aren't compared.
function Home_CameFrom(msg as Object, address as String) as Boolean
    ip = msg.GetTargetIpAddress()
    if not Prefs_IsNonEmptyString(ip) or Instr(1, ip, ":") > 0 then return true
    return ip = HomeBox_Host(address)
end function

' Which server to use now, "main" or "box". Without a box, or a sign-in on
' both, nothing is asked, and it costs no time. inUse: the box is the one in
' use, and gets twice the time, because it may only be busy.
function Home_Choose(inUse = false as Boolean) as String
    if not HomeBox_Usable() then return "main"
    ms = HomeBox_FindMs()
    if inUse then ms = 2 * ms
    at = Home_Ask(HomeBox_Stored(), ms)
    if at = "" then return "main"
    Prefs_Set(Prefs_KeyIn(PrefsKeyServerUrl(), "box"), at)
    return "box"
end function

' Ask the main server about the box, and sign in there if it can be reached.
' True when the box can be used. told: the main server has heard in this run
' of the channel that the box couldn't be reached; the answer says it again.
' (Asking also keeps the sign-in on the main server alive while the box is
' used: it renews an access token that has run out.)
' Returns { usable, told }.
function Home_Learn(told as Boolean) as Object
    out = { usable: false, told: told }
    if not Prefs_HasServer("main") or not Prefs_IsLoggedIn("main") then return out
    res = Home_Request("main", "GET", ApiOutpostsHome(), invalid)
    if res.code = 404 and res.json
        ' An older main server, or the box itself, whose address was typed in.
        ' Only when OnScreen says so: a proxy in front of a main server that is
        ' stopped can answer 404 too, and that is when the box is needed.
        Prefs_ForgetBox()
        return out
    end if
    if not res.ok or type(res.data) <> "roArray" then return out
    known = HomeBox_Stored()
    pick = HomeBox_Pick(res.data, known)
    if pick = invalid
        Prefs_ForgetBox()
        return out
    end if
    person = Home_Person()
    if person = "" then return out
    outpost = pick.box
    ' Another box, or one that was set up again, or another person.
    if known <> invalid and known.key <> outpost.key then Prefs_ForgetBox()
    HomeBox_Store(outpost)
    if not pick.near then return out
    at = Home_Ask(outpost, 2 * HomeBox_FindMs())
    if at = ""
        ' Whoever looks after the box sees which Roku can't reach it.
        if not told and outpost.addresses.Count() > 0 then out.told = Home_Tell(outpost, false)
        return out
    end if
    if Prefs_Get(PrefsKeyMissed()) <> invalid
        if Home_Tell(outpost, true) then out.told = false
    end if
    Prefs_Set(Prefs_KeyIn(PrefsKeyServerUrl(), "box"), at)
    out.usable = HomeBox_SamePerson()
    if not out.usable then out.usable = Home_SignIn(outpost, person)
    return out
end function

' Who is signed in on the main server. A sign-in from a version that didn't
' note it gets it with the next renewal, so that is made now.
function Home_Person() as String
    key = Prefs_KeyIn(PrefsKeyUserId(), "main")
    person = Prefs_Get(key)
    if not Prefs_IsNonEmptyString(person)
        before = m.apiSlot
        m.apiSlot = "main"
        Client_RefreshSync()
        m.apiSlot = before
        person = Prefs_Get(key)
    end if
    if not Prefs_IsNonEmptyString(person) or not Prefs_IsLoggedIn("main") then return ""
    return person
end function

' Tell the main server whether this Roku could reach the box. A TV never
' leaves the home, so that counts even where the server can't tell. True when
' the server has heard it.
function Home_Tell(outpost as Object, reached as Boolean) as Boolean
    address = ""
    if outpost.addresses.Count() > 0 then address = outpost.addresses[0]
    res = Home_Request("main", "POST", ApiOutpostTried(outpost.id), {
        device_id: HomeBox_DeviceId(),
        device: HomeBox_DeviceName(),
        address: address,
        reached: reached,
        stays: true
    })
    if not res.ok then return false ' the next time
    if reached then Prefs_Delete(PrefsKeyMissed()) else Prefs_Set(PrefsKeyMissed(), "1")
    return true
end function

' Sign in on the box as the one who is signed in on the main server: the box
' makes a code, and the channel approves it there. It says which box the code
' is for: a fake one could pass on a code of the main server, and be signed
' in there.
function Home_SignIn(outpost as Object, person as String) as Boolean
    code = Home_SendBox("POST", ApiPairCode(), "")
    if not code.ok or not HomeBox_IsAA(code.data) then return false
    if not Client_IsTrue(code.data.on_main) then return false
    if not Prefs_IsNonEmptyString(code.data.pin) or not Prefs_IsNonEmptyString(code.data.device_token) then return false
    claim = Home_Request("main", "POST", ApiPairClaim(), { pin: code.data.pin, device_name: HomeBox_DeviceName(), outpost: outpost.id })
    if not claim.ok then return false
    for i = 1 to 20
        poll = Home_SendBox("GET", ApiPairPoll(), code.data.device_token)
        if poll.code = 200 then return Home_KeepSignIn(poll.data, person)
        if poll.code <> 202 and poll.code > 0 then return false
        sleep(1000) ' the account is still on its way to the box
    end for
    return false
end function

' Keep a sign-in on the box, if it is this person's and they are still
' signed in on the main server. Any other ends at once.
function Home_KeepSignIn(pair as Dynamic, person as String) as Boolean
    if not HomeBox_IsAA(pair) then return false
    if not Prefs_IsNonEmptyString(pair.access_token) or not Prefs_IsNonEmptyString(pair.refresh_token) then return false
    asset = pair.asset_token
    if not Prefs_IsString(asset) then asset = ""
    Prefs_SetTokens(pair.access_token, pair.refresh_token, asset, "box")
    Prefs_SetUserId(pair.user_id, "box")
    if Prefs_IsString(pair.username) then Prefs_Set(Prefs_KeyIn(PrefsKeyUsername(), "box"), pair.username)
    now = Prefs_Get(Prefs_KeyIn(PrefsKeyUserId(), "main"))
    if Prefs_IsNonEmptyString(now) and now = person and HomeBox_SamePerson() then return true
    Home_Logout("box")
    return false
end function

' Revoke the sign-in on one of the two servers, and forget it.
sub Home_Logout(slot as String)
    before = m.apiSlot
    m.apiSlot = slot
    Client_LogoutSync()
    m.apiSlot = before
end sub

' Sign out on both. The box's sign-in goes only to a server that proves to
' be the box; one that isn't there keeps a sign-in that ends by itself.
sub Home_SignOut()
    m.leaving = true ' MainScene needn't hear of a sign-in that ends here (Client_TellApp)
    if Home_Choose() = "box" then Home_Logout("box")
    Home_Logout("main") ' forgets the box too (Prefs_ClearAuth)
end sub
