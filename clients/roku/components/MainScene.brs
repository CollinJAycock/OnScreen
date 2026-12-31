' MainScene controller. Decides on launch which sub-scene to show
' (Setup → Login → Home) and exposes a navigateTo() helper sub-
' scenes call when they finish their step.
'
' The scene graph itself is declared in MainScene.xml; this file
' wires behaviour. Keep view structure in the XML, behaviour here.
'
' Navigation back-stack (Roku certification requires Back to return
' to the previous screen, only exiting the channel at the root home
' screen): every navigateTo/navigateToWithItem pushes a frame
' { name, itemId } onto m.navStack and mounts the scene. onKeyEvent
' handles key="back" by popping to the parent frame; only the root
' frame allows the Back press to bubble out (which exits the
' channel). Child scenes leave "back" unhandled (return false) so
' the event reaches MainScene's onKeyEvent and the stack drives the
' transition.
'
' Roku certification also needs:
' - Launch beacons (reportReady): AppLaunchComplete once the first screen
'   the user can use is up (Home's rows, a deep-linked title page, or its
'   playback). A sign-in or server screen at launch is a dialog, bracketed
'   by AppDialogInitiate / AppDialogComplete, and doesn't count.
' - Deep links (onDeepLink): open the linked title, playing it for movies
'   and episodes, with Home under it so Back leads there.
'
' The server in use is the main one, or the box at home (see "The box at
' home" below, and source/api/Home.brs).

sub init()
    ' The interface language, before any screen is created: this Roku's
    ' choice (or the account's, remembered), else the device's language
    ' (source/util/I18n.brs). The account's own arrives with Home's
    ' preferences read (applyAccountLanguage).
    I18n_Install(I18n_Resolve(Prefs_Get(PrefsKeyUiLanguage()), I18n_DeviceLocale()))
    ' One token refresh at a time across the Tasks: Client_RefreshSync takes
    ' this gate (components/common/AuthGate) before it rotates the tokens.
    ' Each server has its own.
    if not m.global.hasField("authGate") then m.global.addFields({ authGate: CreateObject("roSGNode", "AuthGate"), boxAuthGate: CreateObject("roSGNode", "AuthGate") })
    initHome()
    ' The Settings › Language save in flight, and a newer choice to send
    ' once it lands.
    m.uiLangTask = invalid
    m.uiLangPending = invalid
    m.content = m.top.findNode("content")
    m.detached = m.top.findNode("detached")
    m.currentChild = invalid
    ' Back-stack of { name, itemId } frames. The bottom frame is the
    ' root (channel-exit) screen; everything above it pops on Back.
    m.navStack = []
    ' Launch beacons, each sent once (reportReady, navigateToWithParams).
    m.launchReported = false
    m.launchDialog = false
    ' A parsed deep link waiting for start() or for sign-in to finish.
    m.pendingDeepLink = invalid
    m.starting = false
    m.started = false
end sub

' Called by main.brs after it has set any launch deep link (init runs inside
' CreateScene, before that). With a box at home that is known, the first
' screen waits for whether it's there, a second and a half at most. A deep
' link doesn't (openDeepLink), and without a box there's nothing to wait for.
sub start()
    if m.starting then return
    m.starting = true
    m.transferTimer = m.top.findNode("transferTimer")
    m.transferTimer.observeField("fire", "onTransferTimer")
    m.transferTimer.control = "start"
    if m.pendingDeepLink = invalid and HomeBox_Usable()
        chooseServer()
    else
        route()
    end if
end sub

' The first routing.
sub route()
    m.started = true
    if not Prefs_HasServer()
        navigateTo("ServerSetupScene")
    else if not Prefs_IsLoggedIn()
        navigateTo("LoginScene")
    else
        navigateTo("HomeScene")
    end if
end sub

' The deepLink field changed: a launch link (before start) or an
' roInputEvent while running. A link that isn't an item is dropped. Before
' start, or while signed out, it waits: navigateToWithParams opens it in
' place of Home once there is a session.
sub onDeepLink()
    dl = DeepLink_Parse(m.top.deepLink)
    if dl = invalid then return
    if not m.started or not Prefs_HasServer() or not Prefs_IsLoggedIn()
        m.pendingDeepLink = dl
        return
    end if
    openDeepLink(dl)
end sub

' Mount the linked title over a stack of Home → title page (→ player), so
' Back from playback reaches the title's page and then Home, which exits.
' Only the top frame is mounted; the others mount when Back reaches them.
'
' The id in a link is taken to be the main server's, whose address people
' know, so the link opens there also while the box at home is in use.
sub openDeepLink(dl as Object)
    handOffPlayer()
    useServer("main")
    openedFromOutside()
    m.navStack = [{ name: "HomeScene", itemId: "", params: {} }, { name: "DetailScene", itemId: dl.contentId, params: {} }]
    if dl.play then m.navStack.push({ name: "PlayerScene", itemId: dl.contentId, params: {} })
    top = m.navStack.peek()
    mountScene(top.name, top.itemId, top.params)
end sub

' A scene the user can use is on screen: Home's rows (or its error),
' a title page, or playback. Sends AppLaunchComplete the first time.
sub reportReady()
    if m.launchReported then return
    m.launchReported = true
    m.top.signalBeacon("AppLaunchComplete")
end sub

' Replace the active child with a fresh instance of `name`. Sub-
' scenes call this on their controller via getScene().callFunc()
' rather than navigating themselves — keeps routing in one place.
sub navigateTo(name as String)
    navigateToWithItem(name, "")
end sub

' navigateToWithItem mounts a fresh `name` and sets `itemId` on it
' before attaching. The scene's init() has already run by then (it runs
' inside createObject), so a scene observes itemId rather than reading it
' in init(). Item-aware sub-scenes (DetailScene, PlayerScene)
' need the id available before mount; the previous pattern of "create
' a node here, set itemId, then call navigateTo (which then creates
' ANOTHER node and discards the first)" was both a leak AND broken
' — the second node had no itemId so init() bailed straight to
' HomeScene. Setting the field on the surviving instance fixes both.
'
' This is the public (forward) navigation entry point: it records a
' new frame on the back-stack. The "root" scenes (HomeScene plus the
' setup-flow entry points) reset the stack to a single frame — they
' are launch / bail targets, not destinations you Back into, so the
' user exits the channel from there.
sub navigateToWithItem(name as String, itemId as String)
    navigateToWithParams(name, itemId, {})
end sub

' navigateToWithItem plus more interface fields for the new scene, set
' before mount like itemId: params is { field: value } (e.g. PlayerScene's
' fileId for a chosen version). Fields the scene doesn't declare are
' skipped. Kept on the frame, so Back re-mounts the scene the same way.
sub navigateToWithParams(name as String, itemId as String, params as Object)
    if isSignedOutScene(name)
        leaveHome()
    else if name = "HomeScene"
        startHomeTimer()
    end if
    ' Setup or sign-in before the channel has launched is a launch dialog.
    if not m.launchReported
        if name = "ServerSetupScene" or name = "LoginScene"
            if not m.launchDialog then m.top.signalBeacon("AppDialogInitiate")
            m.launchDialog = true
        else if m.launchDialog
            m.top.signalBeacon("AppDialogComplete")
            m.launchDialog = false
        end if
    end if
    ' Home with a deep link waiting (launch, or one that came in signed
    ' out): the linked title instead, with Home under it.
    if name = "HomeScene" and m.pendingDeepLink <> invalid
        dl = m.pendingDeepLink
        m.pendingDeepLink = invalid
        openDeepLink(dl)
        return
    end if
    if isRootScene(name)
        m.navStack = []
    else if m.navStack.Count() > 0 and m.currentChild <> invalid and m.currentChild.hasField("focusState")
        ' The scene being left records where the viewer was (its focused
        ' card, a search query); Back hands it back as restoreState.
        m.navStack.peek().saved = m.currentChild.focusState
    end if
    m.navStack.push({ name: name, itemId: itemId, params: params })
    mountScene(name, itemId, params)
end sub

' True for the scenes that form the bottom of the back-stack. Pressing
' Back on any of these exits the channel (the certification-required
' behaviour for the home screen) rather than popping further.
function isRootScene(name as String) as Boolean
    return name = "HomeScene" or name = "ServerSetupScene" or name = "LoginScene"
end function

' Swap the active child for a fresh instance of `name` with `itemId`
' (and any params fields) pre-set. Does NOT touch the back-stack — both
' forward navigation and Back-pop funnel through here for the actual
' mount.
sub mountScene(name as String, itemId as String, params as Dynamic)
    if m.currentChild <> invalid
        m.content.removeChild(m.currentChild)
    end if
    child = createObject("roSGNode", name)
    if child = invalid
        ' Bad name (typo, missing component) — log and bail; better
        ' than mounting an invalid pointer.
        print "MainScene: unknown child scene "; name
        return
    end if
    if params <> invalid and type(params) = "roAssociativeArray"
        for each field in params
            if child.hasField(field) then child.setField(field, params[field])
        end for
    end if
    if itemId <> "" and child.hasField("itemId")
        child.itemId = itemId
    end if
    m.currentChild = child
    m.content.appendChild(child)
    ' A scene names the node it wants focused (initialFocus): its own
    ' setFocus in init() ran before it was attached, and focusing the scene
    ' Group itself would leave its keyboard or field without the keys.
    target = invalid
    if child.hasField("initialFocus") then target = child.initialFocus
    if target <> invalid
        target.setFocus(true)
    else
        child.setFocus(true)
    end if
    ' A change of server that waited (reconsider, onLearned).
    if m.homeWaiting = "any" and name <> "PlayerScene"
        reconsider()
    else if m.homeWaiting = "home" and name = "HomeScene"
        reconsider()
    end if
end sub

' Fire-and-forget API call that must outlive the scene asking for it —
' the player's final progress report and its transcode-session DELETE go
' out right before the player unmounts. req is { method, path, body?,
' auth?, slot? } (slot: the server, when it isn't the one in use). The
' ApiCallTask is parented here (MainScene lives as long as the channel) and
' dropped once it finishes; nobody reads the result.
sub runDetachedCall(req as Object)
    if req = invalid or req.path = invalid or req.path = "" then return
    t = createObject("roSGNode", "ApiCallTask")
    if req.method <> invalid then t.method = req.method
    t.path = req.path
    if req.body <> invalid then t.body = req.body
    if req.auth <> invalid then t.auth = req.auth
    if req.slot <> invalid then t.slot = req.slot
    t.observeField("state", "onDetachedCallState")
    m.detached.appendChild(t)
    t.control = "RUN"
end sub

sub onDetachedCallState(evt as Object)
    t = evt.getRoSGNode()
    if t.state = "done" or t.state = "stop" then m.detached.removeChild(t)
end sub

' The player gave up on a TranscodeStartTask that was still in flight
' (Back during the start, or a newer start — a track switch, a speed
' change — replaced it): nothing will play the session it opens, so stop
' it as soon as it lands instead of leaving its ffmpeg running until the
' server's idle reap. Kept under `detached`, which outlives the player.
sub adoptTranscodeStart(task as Object)
    if task = invalid then return
    m.detached.appendChild(task)
    task.observeFieldScoped("state", "onAdoptedStartState")
    ' It may have landed before the observer was in.
    if task.state = "done" then reapTranscodeStart(task)
end sub

sub onAdoptedStartState(evt as Object)
    task = evt.getRoSGNode()
    if task <> invalid and task.state = "done" then reapTranscodeStart(task)
end sub

' Once per task: it is still under `detached` until reaped.
sub reapTranscodeStart(task as Object)
    if task.getParent() = invalid then return
    task.unobserveFieldScoped("state")
    m.detached.removeChild(task)
    r = task.result
    if r = invalid or not Prefs_IsNonEmptyString(r.session_id) then return
    token = r.token
    if not Prefs_IsString(token) then token = ""
    runDetachedCall({ method: "DELETE", path: ApiTranscodeStop(r.session_id, token), auth: true, slot: task.slot })
end sub

' Back handling for the whole channel. Child scenes (Group-based) sit
' under this Scene in the focus chain; when they leave "back"
' unhandled the event bubbles here. If there's a parent frame on the
' stack, pop to it and consume the press (return true). At the root
' frame we return false so the firmware exits the channel — the only
' place a Back press is allowed to leave OnScreen.
function onKeyEvent(key as String, press as Boolean) as Boolean
    if not press then return false
    if key <> "back" then return false
    if m.navStack.Count() <= 1 then return false

    ' Drop the current frame and re-mount the one beneath it.
    m.navStack.pop()
    parent = m.navStack.peek()
    params = {}
    if parent.params <> invalid then params.Append(parent.params)
    if parent.saved <> invalid then params.restoreState = parent.saved
    mountScene(parent.name, parent.itemId, params)
    return true
end function

' ── "Play on this TV" ──────────────────────────────────────────────
'
' A transfer from another device is an SSE event, and a Roku can't hold
' the stream open (roUrlTransfer only hands over a finished body; the raw
' socket has no TLS). The server keeps it for POST
' /playback/transfer/claim too, which this asks every 5 s while signed in,
' one request at a time. A claimed transfer plays as a deep link does
' (Home → title → player), from the sender's position.

sub onTransferTimer()
    if m.claimTask <> invalid then return
    if not Prefs_HasServer() or not Prefs_IsLoggedIn() then return
    if m.navStack.Count() > 0 and isSignedOutScene(m.navStack.peek().name) then return
    t = createObject("roSGNode", "ApiCallTask")
    t.method = "POST"
    t.path = ApiPlaybackTransferClaim()
    t.body = { client_name: DeepLink_ClientName() }
    t.observeField("state", "onClaimDone")
    m.claimTask = t
    t.control = "RUN"
end sub

sub onClaimDone()
    t = m.claimTask
    if t = invalid or t.state <> "done" then return
    m.claimTask = invalid
    tr = DeepLink_FromTransfer(t.result)
    if tr = invalid then return
    print "[transfer] play "; tr.contentId; " at "; tr.positionMs
    handOffPlayer()
    if t.slot <> Prefs_Slot() then useServer(t.slot) ' the server that was asked
    openedFromOutside()
    m.navStack = [{ name: "HomeScene", itemId: "", params: {} }, { name: "DetailScene", itemId: tr.contentId, params: {} }]
    m.navStack.push({ name: "PlayerScene", itemId: tr.contentId, params: { startPositionMs: tr.positionMs } })
    top = m.navStack.peek()
    mountScene(top.name, top.itemId, top.params)
end sub

' A player being swapped out stops as Back stops it (its last progress
' report, its transcode session).
sub handOffPlayer()
    if m.currentChild <> invalid and m.currentChild.subtype() = "PlayerScene" then m.currentChild.callFunc("stopForHandoff")
end sub

function isSignedOutScene(name as String) as Boolean
    return name = "ServerSetupScene" or name = "LoginScene" or name = "PairScene"
end function

' ── The box at home (source/api/Home.brs) ─────────────────────────
'
' The channel uses the box when it's there, and the main server otherwise.
' Whatever has an id is only good on the server it came from, so a change
' starts over at Home, and never happens under the player: it waits until
' that is left. m.global.serverSlot has the server in use (Prefs_Slot). The
' Tasks say in m.global.serverSilent when a server gave no answer, and in
' serverRejected when one ended the sign-in.

sub initHome()
    if not m.global.hasField("serverSlot")
        m.global.addField("serverSlot", "string", false)
        m.global.addField("serverSilent", "string", true)
        m.global.addField("serverRejected", "string", true)
    end if
    m.global.serverSlot = "main"
    m.global.observeField("serverSilent", "onServerSilent")
    m.global.observeField("serverRejected", "onServerRejected")
    m.homeTimer = m.top.findNode("homeTimer")
    m.homeTimer.observeField("fire", "onHomeTimer")
    m.homeTimerOn = false
    m.chooseTask = invalid
    m.learnTask = invalid
    ' The main server has heard in this run that the box wasn't reached.
    m.homeTold = false
    ' A change that waits: "any" for the player to be left, "home" for Home.
    m.homeWaiting = ""
    ' The one that is looked for is only meant for somebody at Home.
    m.chooseHome = false
    ' How often homeTimer still fires until the main server is asked.
    m.learnIn = 0
    ' The key of the box in use, "" while the main server is.
    m.boxKey = ""
end sub

sub useServer(slot as String)
    m.boxKey = ""
    if slot = "box" then m.boxKey = HomeBox_Key()
    if m.global.serverSlot <> slot then print "[home] using "; slot
    m.global.serverSlot = slot
end sub

' Use the other server from now on (or the box after it was set up again).
sub changeServer(slot as String)
    if slot = Prefs_Slot() and (slot = "main" or m.boxKey = HomeBox_Key()) then return
    useServer(slot)
    if m.top.dialog <> invalid then m.top.dialog.close = true
    navigateTo("HomeScene")
end sub

' A title was opened from outside, by a deep link or another device: what
' is still being looked for doesn't replace it. Back at Home, the channel
' looks for the box.
sub openedFromOutside()
    m.chooseTask = invalid
    m.homeWaiting = ""
    if Prefs_Slot() = "main" and HomeBox_Usable() then m.homeWaiting = "home"
end sub

function atHome() as Boolean
    return m.navStack.Count() > 0 and m.navStack.peek().name = "HomeScene" and m.top.dialog = invalid
end function

' Which server to use now, on a Task; onServerChosen goes on. onlyHome:
' nothing is wrong with the one in use, so nobody is taken away from a
' title for it.
sub chooseServer(onlyHome = false as Boolean)
    if m.chooseTask <> invalid
        m.chooseHome = m.chooseHome and onlyHome
        return
    end if
    m.chooseHome = onlyHome
    m.chooseTask = createObject("roSGNode", "HomeTask")
    m.chooseTask.job = "choose"
    m.chooseTask.inUse = (Prefs_Slot() = "box")
    m.chooseTask.observeField("state", "onServerChosen")
    m.chooseTask.control = "RUN"
end sub

sub onServerChosen()
    t = m.chooseTask
    if t = invalid or t.state <> "done" then return
    m.chooseTask = invalid
    if not m.started
        ' Launch. A deep link that came in meanwhile is the main server's.
        if m.pendingDeepLink = invalid then useServer(t.slot)
        route()
    else if m.navStack.Count() > 0 and not isSignedOutScene(m.navStack.peek().name)
        if m.chooseHome and not atHome()
            if t.slot <> Prefs_Slot() then m.homeWaiting = "home"
        else if isPlaying()
            m.homeWaiting = "any"
        else
            changeServer(t.slot)
        end if
    end if
end sub

' The server in use gave no answer, or ended the sign-in: decide again.
sub reconsider()
    onlyHome = (m.homeWaiting = "home")
    m.homeWaiting = ""
    if not m.started or m.navStack.Count() = 0 or isSignedOutScene(m.navStack.peek().name) then return
    if isPlaying()
        m.homeWaiting = "any"
    else if not Prefs_IsLoggedIn("main")
        navigateTo("LoginScene")
    else if HomeBox_Usable()
        chooseServer(onlyHome)
    else
        changeServer("main")
    end if
end sub

function isPlaying() as Boolean
    return m.navStack.Count() > 0 and m.navStack.peek().name = "PlayerScene"
end function

sub onServerSilent(evt as Object)
    if evt.getData() <> Prefs_Slot() or HomeBox_Stored() = invalid then return
    ' Under the player, with the box to be looked for at Home anyway: the title
    ' page after it shows whether the server is back.
    if isPlaying() and m.homeWaiting = "home" then return
    m.homeWaiting = "any"
    reconsider()
end sub

' Signed out on the box alone: the main server. On the main server: on both
' (Prefs_ClearAuth). Without a box the scenes deal with it, as always.
sub onServerRejected(evt as Object)
    if evt.getData() <> "box" and Prefs_Slot() <> "box" then return
    m.homeWaiting = "any"
    reconsider()
end sub

' Asks the main server about the box a moment after the first Home, when
' that has what it needs, and every few hours after that: a sign-in there
' that isn't used for 30 days ends, and the box may be in use for longer.
' In between it looks every five minutes whether a box is back that wasn't
' there.
sub startHomeTimer()
    if m.homeTimerOn then return
    m.homeTimerOn = true
    m.learnIn = 0
    m.homeTimer.duration = 3
    m.homeTimer.control = "start"
end sub

' Signed out: there is the main server only, and nothing to look for. What
' the Tasks still find is no longer waited for.
sub leaveHome()
    useServer("main")
    m.chooseTask = invalid
    m.learnTask = invalid
    m.homeWaiting = ""
    m.homeTimerOn = false
    m.homeTimer.control = "stop"
end sub

sub onHomeTimer()
    m.homeTimer.duration = 5 * 60
    m.homeTimer.control = "start"
    if m.learnTask <> invalid or not Prefs_IsLoggedIn("main") then return
    m.learnIn = m.learnIn - 1
    if m.learnIn > 0
        if Prefs_Slot() = "main" and m.homeWaiting <> "any" and HomeBox_Usable()
            m.homeWaiting = "home"
            if atHome() then reconsider()
        end if
        return
    end if
    m.learnTask = createObject("roSGNode", "HomeTask")
    m.learnTask.job = "learn"
    m.learnTask.told = m.homeTold
    m.learnTask.observeField("state", "onLearned")
    m.learnTask.control = "RUN"
end sub

sub onLearned()
    t = m.learnTask
    if t = invalid or t.state <> "done" then return
    m.learnTask = invalid
    m.homeTold = t.told
    m.learnIn = 72 ' six hours
    if not t.usable and HomeBox_Stored() <> invalid then m.learnIn = 6 ' half an hour: it can't be used yet
    if Prefs_Slot() = "box"
        if m.boxKey <> HomeBox_Key() then reconsider()
    else if t.usable
        ' The first time the channel moves there by itself, but only from
        ' Home: elsewhere somebody is looking at something.
        if atHome() then changeServer("box") else m.homeWaiting = "home"
    end if
end sub

' ── Interface language (source/util/I18n.brs) ──────────────────────
'
' m.global.i18nEpoch counts the language changes made on this Roku (and
' the saves that land); a preferences read taken before the latest one is
' ignored, since its answer would put the old language back.
' m.global.i18nSave is the last Settings › Language save: "saving", "saved"
' or "failed" ("" before any).

' Settings › Language: choice is "" (the device's language), "en" or "es".
' Switches at once — the screen on top is mounted again, drawn in the new
' language — then saves it to the account. A failed save (a server before
' v3 answers 404) keeps the choice on this Roku, and Settings says so.
sub setUiLanguage(choice as String)
    if I18n_IsLanguage(choice)
        Prefs_Set(PrefsKeyUiLanguage(), choice)
    else
        choice = ""
        Prefs_Delete(PrefsKeyUiLanguage())
    end if
    m.global.i18nEpoch = m.global.i18nEpoch + 1
    m.global.i18nSave = "saving"
    lang = I18n_Resolve(choice, I18n_DeviceLocale())
    if lang <> I18n_Lang() then I18n_Install(lang)
    remountTop()
    saveUiLanguage(choice)
end sub

' PUT /users/me/ui-language { ui_language: "en" | "es" | null }, one at a
' time: a choice made while one is out is sent when it lands, so the
' account ends on the last one.
sub saveUiLanguage(choice as String)
    if m.uiLangTask <> invalid
        m.uiLangPending = choice
        return
    end if
    body = { ui_language: invalid }
    if choice <> "" then body.ui_language = choice
    t = createObject("roSGNode", "ApiCallTask")
    t.method = "PUT"
    t.path = ApiUiLanguage()
    t.body = body
    t.observeField("state", "onUiLanguageSaved")
    m.uiLangTask = t
    t.control = "RUN"
end sub

sub onUiLanguageSaved()
    t = m.uiLangTask
    if t = invalid or t.state <> "done" then return
    m.uiLangTask = invalid
    if m.uiLangPending <> invalid
        choice = m.uiLangPending
        m.uiLangPending = invalid
        saveUiLanguage(choice)
        return
    end if
    res = t.result
    state = "failed"
    if res <> invalid and res.ok = true then state = "saved"
    if state = "failed" then print "[language] save failed: "; FormatJson(res)
    m.global.i18nEpoch = m.global.i18nEpoch + 1
    m.global.i18nSave = state
    if m.currentChild <> invalid and m.currentChild.hasField("languageSave") then m.currentChild.languageSave = state
end sub

' Home's preferences read (taken at epoch): the account's ui_language wins
' when it is one this channel ships. It is remembered on this Roku; when it
' changes the language the screen is mounted again (Home, normally), and
' this returns true so the caller stops. A read older than the latest
' change, or one that crossed a save in flight, is ignored.
function applyAccountLanguage(uiLanguage as Dynamic, epoch as Integer) as Boolean
    if epoch <> m.global.i18nEpoch or m.uiLangTask <> invalid then return false
    choice = I18n_AccountChoice(uiLanguage)
    if choice = "" then return false
    stored = Prefs_Get(PrefsKeyUiLanguage())
    if not Prefs_IsString(stored) or stored <> choice then Prefs_Set(PrefsKeyUiLanguage(), choice)
    if choice = I18n_Lang() then return false
    I18n_Install(choice)
    return remountTop()
end function

' Mount the top frame afresh (its state handed back as on Back) so it is
' drawn in the new language; the frames under it mount when Back reaches
' them. Not the player: that would restart playback, and the next screen
' comes in the new language anyway.
function remountTop() as Boolean
    if m.navStack.Count() = 0 then return false
    top = m.navStack.peek()
    if top.name = "PlayerScene" then return false
    if m.top.dialog <> invalid then m.top.dialog.close = true
    params = {}
    if top.params <> invalid then params.Append(top.params)
    if m.currentChild <> invalid and m.currentChild.hasField("focusState") and m.currentChild.focusState <> invalid then params.restoreState = m.currentChild.focusState
    mountScene(top.name, top.itemId, params)
    return true
end function
