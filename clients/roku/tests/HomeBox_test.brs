' Unit tests for the box at home (source/util/HomeBox.brs, source/api/Home.brs)
' against the two servers of tests/support/household.cjs: the cases of the LG
' app's clients/webos/src/lib/home.test.ts, and the two sign-ins.

sub Main()
    m.house = CreateObject("testHousehold")
    testProof()
    testAddresses()
    testPick()
    testLearn()
    testWithoutInternet()
    testAnotherServer()
    testSamePerson()
    testTold()
    testAway()
    testGone()
    testAnotherAnswer()
    testRenewal()
    testRejected()
    testSignOut()
    print "DONE: HomeBox_test"
end sub

function mainUrl() as String
    return "https://films.example.net"
end function

function boxUrl() as String
    return "http://192.168.1.20:7070"
end function

' anna on the main server, who has never heard of a box.
sub fresh()
    m.apiSlot = "main"
    m.leaving = invalid
    Prefs_ClearAuth()
    Prefs_Delete(PrefsKeyMissed())
    Prefs_Set(PrefsKeyServerUrl(), mainUrl())
    Prefs_SetTokens("access-anna-1", "refresh-anna-1", "asset")
    Prefs_SetUserId("anna")
    m.house.Reset()
end sub

sub testProof()
    ' The one that the server's test has (internal/linkshare/home_test.go).
    proof = HomeBox_Proof("481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0", "11111111-2222-4333-8444-555555555555", boxUrl(), repeat("a1", 16))
    runStr("proof: the server's", proof, "e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9")
    runStr("proof: no key, no proof", HomeBox_Proof("", "anna", boxUrl(), "a1"), "")
    nonce = HomeBox_Nonce()
    runBool("nonce: 32 hexadecimal digits", HomeBox_Matches(nonce, "^[0-9a-f]{32}$"), true)
    runBool("nonce: another each time", nonce = HomeBox_Nonce(), false)
end sub

sub testAddresses()
    for each a in [boxUrl(), "http://10.0.0.1:80", "http://172.16.0.1:7070", "http://172.31.255.1:1", "http://[fd00::7]:7070"]
        runBool("at home: " + a, HomeBox_IsHomeAddress(a), true)
    end for
    for each a in ["", "http://203.0.113.7:7070", "https://192.168.1.20:7070", "http://172.32.0.1:7070", "http://192.168.1.20:7070/x", "http://192.168.1.20", "http://nas:7070", "http://127.0.0.1:7070", "http://100.64.0.1:7070", "http://[fe80::1]:7070", "http://192.168.1.20.example.net:7070", "http://a@192.168.1.20:7070", "http://192.168.1.999:7070", "http://192.168.1.20:7070" + Chr(10)]
        runBool("not at home: " + a, HomeBox_IsHomeAddress(a), false)
    end for
    runBool("not at home: no address", HomeBox_IsHomeAddress(invalid), false)
    runStr("host", HomeBox_Host(boxUrl()), "192.168.1.20")
end sub

sub testPick()
    a = { id: "a", name: "A", key: repeat("0a", 32), addresses: [boxUrl(), "http://evil.example:80"], near: false }
    b = { id: "b", name: "B", key: repeat("0b", 32), addresses: [], near: invalid }
    c = { id: "c", name: "C", key: repeat("0c", 32), addresses: [], near: true }
    runStr("pick: the one in this home", HomeBox_Pick([a, b, c], { id: "a" }).box.id, "c")
    runStr("pick: the known one", HomeBox_Pick([a, b], { id: "b" }).box.id, "b")
    runStr("pick: the first", HomeBox_Pick([a, b], invalid).box.id, "a")
    runBool("pick: not at home", HomeBox_Pick([a], invalid).near, false)
    runBool("pick: can't be told", HomeBox_Pick([b], invalid).near, true)
    runBool("pick: only addresses in a home", HomeBox_Pick([a], invalid).box.addresses.Count() = 1, true)
    runBool("pick: none", HomeBox_Pick([], invalid) = invalid, true)
    runBool("pick: no list", HomeBox_Pick({}, invalid) = invalid, true)
    runBool("pick: not outposts", HomeBox_Pick([invalid, "x", { id: "x" }, { id: "x", key: "short", addresses: [] }, { id: "x", key: repeat("0a", 32) }], invalid) = invalid, true)
end sub

sub testLearn()
    fresh()
    runStr("nothing is known: the main server", Home_Choose(), "main")
    runCalls("and nothing is asked", "", 0)
    runBool("learn: it can be used", Home_Learn(false).usable, true)
    runStr("learn: its address", Prefs_GetServerUrl("box"), boxUrl())
    runStr("learn: signed in there", Prefs_GetAccessToken("box"), "access-anna-1")
    runStr("learn: as the same person", Prefs_Get("box_user_id"), "anna")
    runCalls("the code is approved on the main server", "POST " + mainUrl() + "/api/v1/auth/pair/claim Bearer access-anna-1", 1)
    claim = ParseJson(m.house.Sent("/api/v1/auth/pair/claim"))
    runStr("only as one of this box's", claim.outpost, "o1")
    runStr("with the code", claim.pin, "123456")
    runCalls("the box is asked with its own token", "GET " + boxUrl() + "/api/v1/auth/pair/poll Bearer device", 2)
    hello = ParseJson(m.house.Sent("hello"))
    runStr("the question carries nothing about this Roku", FormatJson(hello.headers), "{" + Chr(34) + "User-Agent" + Chr(34) + ":" + Chr(34) + "OnScreen" + Chr(34) + "}")
    runStr("the question names the address", hello.query.at, boxUrl())
    runStr("choose: the box", Home_Choose(), "box")
    m.apiSlot = "box"
    runStr("in use: its address", Prefs_GetServerUrl(), boxUrl())
    m.apiSlot = "main"
    runStr("the main server is still there", Prefs_GetServerUrl(), mainUrl())
    m.house.Clear()
    runBool("learn again", Home_Learn(false).usable, true)
    runCalls("once is enough", "POST " + boxUrl() + "/api/v1/auth/pair/code", 0)

    fresh()
    m.house.Set("onMain", false)
    runBool("a code that the main server doesn't know", Home_Learn(false).usable, false)
    runCalls("isn't approved", "POST " + mainUrl() + "/api/v1/auth/pair/claim Bearer access-anna-1", 0)

    ' A sign-in from before this version doesn't say whose it is.
    fresh()
    Prefs_Delete(PrefsKeyUserId())
    runBool("a sign-in that doesn't say whose", Home_Learn(false).usable, true)
    runStr("is renewed, and says it then", Prefs_Get(PrefsKeyUserId()), "anna")
end sub

sub testWithoutInternet()
    fresh()
    Home_Learn(false)
    m.house.Set("up", false)
    runStr("the box gives no answer: the main server", Home_Choose(), "main")
    m.house.Set("hangs", true)
    clock = CreateObject("roTimespan")
    runStr("nobody at its address: the main server", Home_Choose(), "main")
    waited = clock.TotalMilliseconds()
    runBool("after a second and a half", waited >= 1400 and waited < 2500, true)
    m.house.Set("hangs", false)
    m.house.Set("up", true)
    m.house.Set("mainUp", false)
    runBool("no internet: nothing to learn", Home_Learn(false).usable, false)
    runStr("no internet: the box", Home_Choose(), "box")
end sub

sub testAnotherServer()
    fresh()
    m.house.Set("key", repeat("ab", 32))
    runBool("another server at the address", Home_Learn(false).usable, false)
    others = 0
    for each c in m.house.Calls()
        if Instr(1, c, boxUrl()) > 0 and Instr(1, c, "/outpost/hello") = 0 then others = others + 1
    end for
    runStr("is told nothing", others.ToStr(), "0")
    fresh()
    m.house.Set("ip", "192.168.1.66")
    runBool("an answer from elsewhere (a redirect)", Home_Learn(false).usable, false)
    fresh()
    m.house.Set("ip", "")
    runBool("a Roku that doesn't say from where", Home_Learn(false).usable, true)
end sub

sub testSamePerson()
    fresh()
    Home_Learn(false)
    Prefs_SetUserId("ben")
    runStr("somebody else on the main server", Home_Choose(), "main")
    Prefs_SetUserId("anna")
    runStr("the same person again", Home_Choose(), "box")
    Prefs_ClearAuth("box")
    runStr("signed out on the box", Home_Choose(), "main")
    runBool("the box is still known", HomeBox_Stored() <> invalid, true)

    fresh()
    m.house.Set("signsIn", "ben")
    runBool("the box signs in somebody else", Home_Learn(false).usable, false)
    runBool("that isn't kept", Prefs_IsLoggedIn("box"), false)

    fresh()
    m.house.Set("signOutOn", "/api/v1/auth/pair/poll")
    runBool("signed out while the box signs in", Home_Learn(false).usable, false)
    runBool("nothing is left on the box", Prefs_IsLoggedIn("box"), false)
end sub

sub testTold()
    tried = "POST " + mainUrl() + "/api/v1/outposts/o1/tried Bearer access-anna-1"
    fresh()
    m.house.Set("up", false)
    m.house.Set("near", "null") ' a TV never leaves the home, so it says so all the same
    out = Home_Learn(false)
    runBool("not reached", out.usable, false)
    runBool("the main server hears of it", out.told, true)
    runBool("once", Home_Learn(out.told).told, true)
    runCalls("and only once", tried, 1)
    said = ParseJson(m.house.Sent("/api/v1/outposts/o1/tried"))
    runBool("reached", said.reached, false)
    runBool("stays", said.stays, true)
    runStr("address", said.address, "http://192.168.1.99:7070")
    runBool("a clear name", Instr(1, said.device, "Roku") > 0, true)
    id = said.device_id
    runBool("an id of its own", HomeBox_Matches(id, "^[0-9a-f]{32}$"), true)
    m.house.Set("up", true)
    runBool("reached again", Home_Learn(false).usable, true)
    said = ParseJson(m.house.Sent("/api/v1/outposts/o1/tried"))
    runBool("the main server hears of that too", said.reached, true)
    runStr("with the same id", said.device_id, id)
    m.house.Clear()
    Home_Learn(false)
    runCalls("once", tried, 0)
end sub

sub testAway()
    fresh()
    m.house.Set("near", "false")
    runBool("away from home", Home_Learn(false).usable, false)
    asked = 0
    for each c in m.house.Calls()
        if Instr(1, c, "192.168.") > 0 then asked = asked + 1
    end for
    runStr("nobody there is asked", asked.ToStr(), "0")
    runStr("the box is kept for the next time at home", HomeBox_Stored().name, "Cabin")
end sub

sub testGone()
    fresh()
    Home_Learn(false)
    m.house.Set("homeKey", repeat("cd", 32))
    runBool("set up again: the old one isn't it", Home_Learn(false).usable, false)
    runBool("its sign-in is forgotten", Prefs_IsLoggedIn("box"), false)
    runStr("the new one is known", HomeBox_Key(), repeat("cd", 32))
    m.house.Set("key", repeat("cd", 32))
    runBool("and learned anew", Home_Learn(false).usable, true)
    m.house.Set("boxes", 0)
    runBool("no box any more", Home_Learn(false).usable, false)
    runBool("forgotten", HomeBox_Stored() = invalid and not Prefs_IsLoggedIn("box") and Prefs_GetServerUrl("box") = invalid, true)
    fresh()
    m.house.Set("homesCode", 404)
    runBool("an older main server", Home_Learn(false).usable, false)
    runBool("has none", HomeBox_Stored() = invalid, true)
    m.house.Set("homesCode", 503)
    runBool("a main server in trouble", Home_Learn(false).usable, false)
    runBool("signs nobody out", Prefs_IsLoggedIn("main"), true)
end sub

' A proxy answers for a main server that is stopped: the box is still known.
sub testAnotherAnswer()
    for each code in [404, 200]
        fresh()
        Home_Learn(false)
        m.house.Set("page", true)
        m.house.Set("homesCode", code)
        runBool("a page with " + code.ToStr() + ": nothing learned", Home_Learn(false).usable, false)
        runBool("a page with " + code.ToStr() + ": the box is still known", HomeBox_Usable(), true)
    end for
end sub

sub testRenewal()
    fresh()
    Home_Learn(false)
    ' While the box is in use the main server's access token runs out.
    m.apiSlot = "box"
    m.house.Set("mainExpired", "access-anna-1")
    runBool("learn renews the main sign-in", Home_Learn(false).usable, true)
    runBool("with a new token", Prefs_Get("refresh_token") <> "refresh-anna-1", true)
    runStr("and leaves the box's alone", Prefs_Get("box_refresh_token"), "refresh-anna-1")
    runStr("the Task's own server is as before", m.apiSlot, "box")
    ' And the other way round.
    fresh()
    Home_Learn(false)
    m.house.Set("boxExpired", "access-anna-1")
    m.apiSlot = "box"
    runBool("a request on the box renews the box's", Client_RequestSync("GET", ApiHub(), invalid, invalid, true).code = 200, true)
    runStr("and leaves the main server's alone", Prefs_Get("refresh_token"), "refresh-anna-1")
    runBool("box: a new token", Prefs_Get("box_refresh_token") <> "refresh-anna-1", true)
end sub

sub testRejected()
    fresh()
    Home_Learn(false)
    m.house.Set("boxExpired", "access-anna-1")
    m.house.Set("boxDead", true)
    m.apiSlot = "box"
    Client_RequestSync("GET", ApiHub(), invalid, invalid, true)
    runBool("signed out on the box alone", Prefs_IsLoggedIn("box"), false)
    runBool("not on the main server", Prefs_IsLoggedIn("main"), true)
    runBool("the box is still known", HomeBox_Stored() <> invalid, true)
    fresh()
    Home_Learn(false)
    m.house.Set("mainExpired", "access-anna-1")
    m.house.Set("mainDead", true)
    Home_Learn(false)
    runBool("signed out on the main server", Prefs_IsLoggedIn("main"), false)
    runBool("is signed out on the box", Prefs_IsLoggedIn("box"), false)
    runBool("which is forgotten", HomeBox_Stored() = invalid, true)
end sub

sub testSignOut()
    fresh()
    Home_Learn(false)
    m.apiSlot = "box"
    m.house.Clear()
    Home_SignOut()
    runBool("sign out: on both", Prefs_IsLoggedIn("main") or Prefs_IsLoggedIn("box") or HomeBox_Stored() <> invalid, false)
    revoked = { main: 0, box: 0 }
    for each c in m.house.Calls()
        if Instr(1, c, "POST " + mainUrl() + "/api/v1/auth/logout Bearer ") = 1 then revoked.main = revoked.main + 1
        if Instr(1, c, "POST " + boxUrl() + "/api/v1/auth/logout Bearer ") = 1 then revoked.box = revoked.box + 1
    end for
    runStr("sign out: the servers know", FormatJson(revoked.main) + FormatJson(revoked.box), "11")
    runStr("the server's address stays", Prefs_GetServerUrl("main"), mainUrl())
    ' Another device has the address here: it doesn't get the sign-in.
    fresh()
    Home_Learn(false)
    m.house.Set("key", repeat("ab", 32))
    m.house.Clear()
    Home_SignOut()
    others = 0
    for each c in m.house.Calls()
        if Instr(1, c, boxUrl()) > 0 and Instr(1, c, "/outpost/hello") = 0 then others = others + 1
    end for
    runStr("sign out away from home: the box's sign-in goes to nobody", others.ToStr(), "0")
    runBool("and is forgotten", Prefs_IsLoggedIn("box"), false)
end sub

function repeat(s as String, n as Integer) as String
    out = ""
    for i = 1 to n
        out = out + s
    end for
    return out
end function

' How often `call` is among the calls ("" counts them all).
sub runCalls(name as String, call as String, times as Integer)
    n = 0
    for each c in m.house.Calls()
        if call = "" or c = call then n = n + 1
    end for
    runStr(name, n.ToStr(), times.ToStr())
end sub

sub runStr(name as String, actual as Dynamic, expected as String)
    if Prefs_IsString(actual) and actual = expected
        print "PASS: " + name
    else
        print "FAIL: " + name + " — expected=[" + expected + "] actual=[" + FormatJson(actual) + "]"
    end if
end sub

sub runBool(name as String, actual as Boolean, expected as Boolean)
    if actual = expected
        print "PASS: " + name
    else
        print "FAIL: " + name + " — expected=" + expected.ToStr() + " actual=" + actual.ToStr()
    end if
end sub
