' Which server the channel uses, and when it changes (components/MainScene.brs,
' "The box at home"): the scene itself, its Tasks (tests/support/device.cjs) and
' the two servers of tests/support/household.cjs. The screens are empty ones.

sub Main()
    m.house = CreateObject("testHousehold")
    for each name in ["HomeScene", "DetailScene", "LoginScene", "ServerSetupScene", "SettingsScene", "WatchlistScene"]
        _brs_.mockComponent(name, {})
    end for
    _brs_.mockComponent("PlayerScene", { stopForHandoff: sub()
    end sub })

    testWithoutBox()
    testFindsIt()
    testLaunchOnBox()
    testLaunchWithoutBoxAnswer()
    testElsewhere()
    testUnderThePlayer()
    testSilent()
    testSlow()
    testRejected()
    testDeepLink()
    testComesBack()
    testTransfer()
    testSignOut()
    print "DONE: MainScene_test"
end sub

' The channel, just started: anna is signed in on the main server.
function launch() as Object
    m.house.CloseChannel()
    m.house.Clear()
    scene = CreateObject("roSGNode", "MainScene")
    scene.callFunc("start")
    return scene
end function

sub signIn()
    m.house.Reset()
    Prefs_ClearAuth()
    Prefs_Delete(PrefsKeyMissed())
    Prefs_Set(PrefsKeyServerUrl(), "https://films.example.net")
    Prefs_SetTokens("access-anna-1", "refresh-anna-1", "asset")
    Prefs_SetUserId("anna")
end sub

' And the box is known, from the last time.
sub signInOnBoth()
    signIn()
    scene = launch()
    fire(scene, "homeTimer")
    m.house.RunTasks()
end sub

sub fire(scene as Object, timer as String)
    t = scene.findNode(timer)
    t.fire = not t.fire
end sub

function screen(scene as Object) as String
    content = scene.findNode("content")
    if content.getChildCount() = 0 then return ""
    return content.getChild(0).subtype()
end function

function using() as String
    return m.house.Global("serverSlot")
end function

function asked(part as String) as Integer
    n = 0
    for each c in m.house.Calls()
        if Instr(1, c, part) > 0 then n = n + 1
    end for
    return n
end function

' A Task of a screen that asks for something.
sub request()
    t = CreateObject("roSGNode", "ApiCallTask")
    t.path = "/api/v1/hub"
    t.control = "RUN"
    m.house.RunTasks()
end sub

sub testWithoutBox()
    signIn()
    m.house.Set("boxes", 0)
    scene = launch()
    runStr("no box: Home at once", screen(scene), "HomeScene")
    runStr("no box: nothing asked", asked("").ToStr(), "0")
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runStr("no box: the one question", asked("").ToStr(), "1")
    runStr("no box: the main server", using(), "main")
    m.house.Set("mainUp", false)
    request()
    runStr("no box, no answer: as always", screen(scene) + using(), "HomeScenemain")
    runBool("no box, no answer: nothing to look for", m.house.RunTasks().Count() = 0, true)
end sub

sub testFindsIt()
    signIn()
    scene = launch()
    home = scene.findNode("content").getChild(0)
    home.addFields({ mark: "the first one" })
    fire(scene, "homeTimer")
    runStr("the first screen is the main server's", using(), "main")
    m.house.RunTasks()
    runStr("then the box is in use", using(), "box")
    runStr("over at Home", screen(scene), "HomeScene")
    runBool("a new one", scene.findNode("content").getChild(0).hasField("mark"), false)
    request()
    runStr("and is asked", asked("GET http://192.168.1.20:7070/api/v1/hub Bearer access-anna-1").ToStr(), "1")
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runStr("asking again changes nothing", using(), "box")
end sub

sub testLaunchOnBox()
    signInOnBoth()
    m.house.Set("mainUp", false) ' without internet
    scene = launch()
    runStr("launch: waits for the box", screen(scene), "")
    m.house.RunTasks()
    runStr("launch: Home from the box", screen(scene) + using(), "HomeScenebox")
end sub

sub testLaunchWithoutBoxAnswer()
    signInOnBoth()
    m.house.Set("up", false)
    scene = launch()
    m.house.RunTasks()
    runStr("launch: the box isn't there", screen(scene) + using(), "HomeScenemain")
end sub

sub testElsewhere()
    signIn()
    scene = launch()
    scene.callFunc("navigateToWithItem", "DetailScene", "x")
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runStr("somebody who looks at something stays there", screen(scene) + using(), "DetailScenemain")
    scene.callFunc("navigateTo", "HomeScene")
    m.house.RunTasks()
    runStr("and has the box from Home on", screen(scene) + using(), "HomeScenebox")
end sub

sub testUnderThePlayer()
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    scene.callFunc("navigateToWithItem", "PlayerScene", "x")
    m.house.Set("up", false)
    request()
    m.house.RunTasks()
    runStr("never under the player", screen(scene) + using(), "PlayerScenebox")
    scene.callFunc("navigateToWithItem", "DetailScene", "x") ' the player is left
    m.house.RunTasks()
    runStr("afterwards", screen(scene) + using(), "HomeScenemain")

    ' The player opens while the channel still looks.
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    m.house.Set("up", false)
    request()
    scene.callFunc("navigateToWithItem", "PlayerScene", "x")
    m.house.RunTasks()
    runStr("nor when it opens meanwhile", screen(scene) + using(), "PlayerScenebox")
end sub

sub testSilent()
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    m.house.Set("up", false)
    request()
    m.house.RunTasks()
    runStr("the box gives no answer: the main server", screen(scene) + using(), "HomeScenemain")
    m.house.Set("up", true)
    m.house.Set("mainUp", false)
    request()
    m.house.RunTasks()
    runStr("the main server gives no answer: the box", screen(scene) + using(), "HomeScenebox")
end sub

' The box takes long: it's asked whether it's there, and the request goes on.
sub testSlow()
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    scene.callFunc("navigateToWithItem", "DetailScene", "x")
    m.house.Set("speed", 50)
    m.house.Set("late", 5000)
    m.house.Clear()
    request()
    runStr("a slow box: not asked yet", asked("hello").ToStr(), "0")
    m.house.RunTasks()
    runBool("a slow box is asked whether it's there", asked("hello") > 0, true)
    runStr("it is: nothing changes", screen(scene) + using(), "DetailScenebox")

    ' It's busy, and takes a while for that too.
    m.house.Set("helloLate", 2000)
    request()
    m.house.RunTasks()
    runStr("a busy box is still there", screen(scene) + using(), "DetailScenebox")
    m.house.Set("helloLate", 0)

    m.house.Set("late", 2000)
    m.house.Clear()
    request()
    m.house.RunTasks()
    runStr("an answer in time: nobody asks", asked("hello").ToStr(), "0")

    ' It lost its power: nothing answers any more.
    m.house.Set("late", 0)
    m.house.Set("up", false)
    m.house.Set("hangs", true)
    request()
    m.house.RunTasks()
    runStr("it isn't there: the main server", screen(scene) + using(), "HomeScenemain")

    ' A slow main server is no reason to look for another one.
    m.house.Set("up", true)
    m.house.Set("hangs", false)
    m.house.Set("late", 5000)
    m.house.Clear()
    request()
    m.house.RunTasks()
    runStr("a slow main server", asked("hello").ToStr() + using(), "0main")
end sub

sub testRejected()
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    m.house.Set("boxExpired", "access-anna-1")
    m.house.Set("boxDead", true)
    request()
    m.house.RunTasks()
    runStr("signed out on the box alone: the main server", screen(scene) + using(), "HomeScenemain")
    runBool("still signed in there", Prefs_IsLoggedIn("main"), true)

    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    m.house.Set("mainExpired", "access-anna-1")
    m.house.Set("mainDead", true)
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runStr("signed out on the main server: on both", screen(scene) + using(), "LoginScenemain")
    runBool("and the box is forgotten", HomeBox_Stored() = invalid and not Prefs_IsLoggedIn("box"), true)

    ' Set up again: what is on the screen came from the old one.
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    m.house.Set("homeKey", "ab" + Mid(HomeBox_Key(), 3))
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runStr("the box was set up again: the main server", screen(scene) + using(), "HomeScenemain")
end sub

sub testDeepLink()
    id = "11111111-2222-4333-8444-555555555555"
    signInOnBoth()
    m.house.CloseChannel()
    scene = CreateObject("roSGNode", "MainScene")
    scene.deepLink = { contentId: id, mediaType: "series" }
    scene.callFunc("start")
    runStr("a link at launch waits for nothing", screen(scene) + using(), "DetailScenemain")

    scene = launch()
    m.house.RunTasks()
    runStr("(on the box)", using(), "box")
    scene.deepLink = { contentId: id, mediaType: "movie" }
    runStr("a link's id is the main server's", screen(scene) + using(), "PlayerScenemain")
    m.house.Press(scene, "back")
    m.house.RunTasks()
    runStr("Back leads to its title", screen(scene) + using(), "DetailScenemain")
    m.house.Press(scene, "back")
    m.house.RunTasks()
    runStr("and at Home the box is in use again", screen(scene) + using(), "HomeScenebox")

    ' The channel is looking for the box when the link comes in.
    scene = launch()
    m.house.RunTasks()
    m.house.Set("up", false)
    request()
    m.house.Set("up", true)
    scene.deepLink = { contentId: id, mediaType: "series" }
    m.house.RunTasks()
    runStr("nothing takes the title away", screen(scene) + using(), "DetailScenemain")

    ' The box missed an answer during a film.
    scene = launch()
    m.house.RunTasks()
    scene.callFunc("navigateToWithItem", "PlayerScene", "x")
    m.house.Set("up", false)
    request()
    m.house.Set("up", true)
    scene.deepLink = { contentId: id, mediaType: "series" }
    m.house.RunTasks()
    runStr("nor does what waited for the film", screen(scene) + using(), "DetailScenemain")

    ' The main server misses an answer during the film of a link, and is back.
    scene = launch()
    m.house.RunTasks()
    scene.deepLink = { contentId: id, mediaType: "movie" }
    m.house.Set("mainUp", false)
    request()
    m.house.Set("mainUp", true)
    m.house.Press(scene, "back")
    m.house.RunTasks()
    runStr("after the film its title stays", screen(scene) + using(), "DetailScenemain")
    m.house.Set("mainUp", false)
    request()
    m.house.RunTasks()
    runStr("unless the main server is gone", screen(scene) + using(), "HomeScenebox")
end sub

' The box was away for a moment, and is back.
sub testComesBack()
    signInOnBoth()
    m.house.Set("up", false)
    scene = launch()
    m.house.RunTasks()
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runStr("(the box is away)", screen(scene) + using(), "HomeScenemain")
    m.house.Clear()
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runBool("it's looked for every few minutes", asked("hello") > 0, true)
    runStr("the main server isn't bothered", asked("outposts/home").ToStr(), "0")
    m.house.Set("up", true)
    scene.callFunc("navigateToWithItem", "DetailScene", "x")
    fire(scene, "homeTimer")
    m.house.RunTasks()
    runStr("back while somebody looks at a title", screen(scene) + using(), "DetailScenemain")
    scene.callFunc("navigateTo", "HomeScene")
    scene.callFunc("navigateToWithItem", "DetailScene", "x") ' before there's an answer
    m.house.RunTasks()
    runStr("who has gone on stays there", screen(scene) + using(), "DetailScenemain")
    scene.callFunc("navigateTo", "HomeScene")
    m.house.RunTasks()
    runStr("at Home the box is in use", screen(scene) + using(), "HomeScenebox")
    m.house.Clear()
    fire(scene, "homeTimer")
    runBool("and nothing is looked for", m.house.RunTasks().Count() = 0, true)
end sub

sub testTransfer()
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    m.house.Clear()
    fire(scene, "transferTimer")
    m.house.RunTasks()
    runStr("play on this TV: the server in use is asked", asked("POST http://192.168.1.20:7070/api/v1/playback/transfer/claim").ToStr(), "1")
    ' Its answer comes when the channel is on the other one: the title is the box's.
    m.house.Set("transfer", "11111111-2222-4333-8444-555555555555")
    fire(scene, "transferTimer")
    scene.deepLink = { contentId: "11111111-2222-4333-8444-555555555556", mediaType: "series" }
    runStr("(on the main server)", using(), "main")
    m.house.RunTasks()
    runStr("it plays from the server that sent it", screen(scene) + using(), "PlayerScenebox")
end sub

sub testSignOut()
    signInOnBoth()
    scene = launch()
    m.house.RunTasks()
    m.house.Set("boxExpired", "access-anna-1")
    m.house.Set("boxDead", true) ' it ends while signing out: no reason to go Home
    t = CreateObject("roSGNode", "LogoutTask")
    t.control = "RUN"
    scene.callFunc("navigateTo", "SettingsScene")
    m.house.RunTasks()
    runStr("signing out stays where it is", screen(scene), "SettingsScene")
    scene.callFunc("navigateTo", "LoginScene")
    runStr("and ends on the main server", screen(scene) + using(), "LoginScenemain")
    runBool("signed out on both", Prefs_IsLoggedIn("main") or Prefs_IsLoggedIn("box"), false)
    fire(scene, "homeTimer")
    runBool("nothing is looked for", m.house.RunTasks().Count() = 0, true)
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
