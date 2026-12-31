' Unit tests for the token-refresh helpers in source/api/Client.brs: how a
' Task that lost a refresh race tells the pair was rotated by another one
' (instead of clearing the fresh session), and the AuthGate ticket; and that a
' pair ends up with the server it is from. The registry and the servers are
' the ones of tests/support.

sub Main()
    Prefs_Set("refresh_token", "old")

    runBool("rotated: unchanged token", Client_RefreshRotated("old", false), false)
    Prefs_Set("refresh_token", "new")
    runBool("rotated: another Task stored a new pair", Client_RefreshRotated("old", false), true)
    runBool("rotated: settling sees it at once", Client_RefreshRotated("old", true), true)
    Prefs_Delete("refresh_token")
    runBool("rotated: a cleared session is not a rotation", Client_RefreshRotated("old", false), false)
    Prefs_Set("refresh_token", "")
    runBool("rotated: an empty token is not a rotation", Client_RefreshRotated("old", false), false)

    runBool("ticket: a held refresh", Client_IsTicket(3), true)
    runBool("ticket: another Task holds it", Client_IsTicket(0), false)
    runBool("ticket: callFunc answered nothing", Client_IsTicket(invalid), false)
    runBool("ticket: not a number", Client_IsTicket("1"), false)

    ' No m.global here (as on the render thread before MainScene): ungated.
    runBool("gate: none outside SceneGraph", Client_AuthGate() = invalid, true)

    testTwoServers()
    testSignedOutMeanwhile()
    print "DONE: Refresh_test"
end sub

' anna is signed in on both servers.
sub signIn()
    m.house = CreateObject("testHousehold")
    m.house.Reset()
    m.apiSlot = invalid
    Prefs_ClearAuth()
    Prefs_Set("server_url", "https://films.example.net")
    Prefs_Set("box_server_url", "http://192.168.1.20:7070")
    Prefs_SetTokens("access-anna-1", "refresh-anna-1", "asset")
    Prefs_SetTokens("access-anna-1", "refresh-anna-1", "asset", "box")
end sub

function hub() as Integer
    return Client_RequestSync("GET", ApiHub(), invalid, invalid, true).code
end function

' The channel changes to the box while a Task renews the main server's
' sign-in: the new pair is stored for the main server.
sub testTwoServers()
    signIn()
    m.house.Set("mainExpired", "access-anna-1")
    m.global = CreateObject("roSGNode", "Node")
    m.global.addFields({ serverSlot: "main" })
    runBool("in use: the main server", Prefs_Slot() = "main", true)
    m.apiSlot = Prefs_Slot() ' as a Task's init does
    m.global.serverSlot = "box"
    runBool("a Task keeps its server", hub() = 200, true)
    runBool("the main server's pair is new", Prefs_Get("refresh_token") <> "refresh-anna-1", true)
    runBool("the box's is what it was", Prefs_Get("box_refresh_token") = "refresh-anna-1", true)
    m.apiSlot = invalid
    runBool("the next Task has the box", Prefs_Slot() = "box" and Prefs_GetServerUrl() = "http://192.168.1.20:7070", true)
    m.global = invalid
end sub

' A pair that comes back after somebody has signed out isn't kept.
sub testSignedOutMeanwhile()
    signIn()
    m.house.Set("mainExpired", "access-anna-1")
    m.house.Set("signOutOn", ApiAuthRefresh())
    runBool("signed out during a refresh", hub() = 401, true)
    runBool("stays signed out", Prefs_IsLoggedIn("main"), false)
end sub

sub runBool(name as String, actual as Boolean, expected as Boolean)
    if actual = expected
        print "PASS: " + name
    else
        print "FAIL: " + name + " — expected=" + expected.ToStr() + " actual=" + actual.ToStr()
    end if
end sub
