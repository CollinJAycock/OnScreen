' HomeScene controller. Mounts → fires HubFetchTask → on
' completion, builds a ContentNode tree from the response and
' binds it to the RowList. Pressing OK on a card routes to the
' player (or detail screen when we ship one).
'
' Rows come from HubRows_Build (source/util/HubRows.brs): Continue
' Watching, Next Up, Plan to Watch, Trending, Recently Added. The *
' (options) key on a Continue Watching card offers "Remove from Continue
' Watching" (POST /items/{id}/dismiss-continue-watching); the tile leaves
' the row once the server confirms.

sub init()
    m.rows = m.top.findNode("rows")
    m.loading = m.top.findNode("loading")
    m.optionsHint = m.top.findNode("optionsHint")
    m.hubTask = m.top.findNode("hubTask")
    m.searchBtn = m.top.findNode("searchBtn")
    m.settingsBtn = m.top.findNode("settingsBtn")
    m.favoritesBtn = m.top.findNode("favoritesBtn")
    m.watchlistBtn = m.top.findNode("watchlistBtn")
    m.historyBtn = m.top.findNode("historyBtn")
    m.librariesBtn = m.top.findNode("librariesBtn")
    m.librariesBtn.text = I18n_T("nav.libraries")
    m.favoritesBtn.text = I18n_T("nav.favorites")
    m.watchlistBtn.text = I18n_T("nav.watchlist")
    m.historyBtn.text = I18n_T("nav.history")
    m.searchBtn.text = I18n_T("nav.search")
    m.settingsBtn.text = I18n_T("nav.settings")
    m.loading.text = I18n_T("common.loadingDots")
    m.optionsHint.text = I18n_T("common.optionsHint")

    ' Plain-data rows (HubRows_Build) — rebuilt into ContentNodes on
    ' every change so the RowList always gets a fresh tree.
    m.hubRows = []
    ' The Continue Watching card the options menu is about:
    ' { rowIdx, id }.
    m.menuTarget = invalid
    m.menuDialog = invalid
    m.menuId = ""
    ' In-flight ApiCallTasks, held so they aren't collected mid-request.
    m.pendingCalls = []
    ' Header buttons, left to right. Up from the top row reaches them;
    ' down comes back to the rows.
    m.headerButtons = [m.librariesBtn, m.favoritesBtn, m.watchlistBtn, m.historyBtn, m.searchBtn, m.settingsBtn]
    m.headerIdx = 0
    m.inHeader = false

    m.hubTask.observeField("state", "onHubTaskState")
    m.rows.observeField("rowItemSelected", "onCardSelected")
    m.rows.observeField("rowItemFocused", "onRowItemFocused")
    m.searchBtn.observeField("buttonSelected", "onSearchPressed")
    m.settingsBtn.observeField("buttonSelected", "onSettingsPressed")
    m.favoritesBtn.observeField("buttonSelected", "onFavoritesPressed")
    m.watchlistBtn.observeField("buttonSelected", "onWatchlistPressed")
    m.historyBtn.observeField("buttonSelected", "onHistoryPressed")
    m.librariesBtn.observeField("buttonSelected", "onLibrariesPressed")

    ' Kick off the fetches. Task nodes start when control=RUN. The rows
    ' render once both the hub and the preferences (the saved row order)
    ' are in; a failed preferences fetch means the default order.
    m.prefsTask = m.top.findNode("prefsTask")
    m.prefsTask.observeField("state", "onPrefsTaskState")
    ' The language changes made on this Roku so far: an answer to a read
    ' taken before a newer one is stale (MainScene applyAccountLanguage).
    m.langEpoch = m.global.i18nEpoch
    m.layout = invalid
    m.prefsDone = false
    m.pendingHub = invalid
    m.colsTask = m.top.findNode("colsTask")
    m.colsTask.observeField("state", "onColsTaskState")
    m.colsTask.path = "/api/v1/collections"
    m.collections = invalid
    m.colsDone = false
    m.hubTask.control = "RUN"
    m.prefsTask.control = "RUN"
    m.colsTask.control = "RUN"
end sub

sub onColsTaskState()
    if m.colsTask.state <> "done" then return
    m.collections = m.colsTask.result
    m.colsDone = true
    maybeShowHub()
end sub

' The rows render once the hub, the preferences and the collections are
' all in (a failed one leaves its part out).
sub maybeShowHub()
    if m.pendingHub = invalid or not m.prefsDone or not m.colsDone then return
    hub = m.pendingHub
    m.pendingHub = invalid
    showHub(hub)
end sub

sub onPrefsTaskState()
    if m.prefsTask.state <> "done" then return
    p = m.prefsTask.result
    ' The account's interface language (ui_language): when it changes the
    ' channel's, MainScene mounts Home again in it and this one stops.
    if p <> invalid and m.top.getParent() <> invalid
        if WatchState_IsTrue(getMainScene().callFunc("applyAccountLanguage", p.ui_language, m.langEpoch)) then return
    end if
    if p <> invalid then m.layout = p.hub_layout
    m.prefsDone = true
    maybeShowHub()
end sub

sub onSearchPressed()
    saveFocus()
    getMainScene().callFunc("navigateTo", "SearchScene")
end sub

sub onFavoritesPressed()
    saveFocus()
    getMainScene().callFunc("navigateTo", "FavoritesScene")
end sub

sub onWatchlistPressed()
    saveFocus()
    getMainScene().callFunc("navigateTo", "WatchlistScene")
end sub

sub onHistoryPressed()
    saveFocus()
    getMainScene().callFunc("navigateTo", "HistoryScene")
end sub

sub onLibrariesPressed()
    saveFocus()
    getMainScene().callFunc("navigateTo", "LibraryListScene")
end sub

sub onHubTaskState()
    if m.hubTask.state <> "done" then return

    hub = m.hubTask.result
    if hub = invalid or hub.Count() = 0
        m.loading.text = I18n_T("hub.loadFailed")
        focusHeader()
        ' The error screen is still the channel, launched (its menu works).
        getMainScene().callFunc("reportReady")
        return
    end if

    m.pendingHub = hub
    maybeShowHub()
end sub

sub showHub(hub as Object)
    m.loading.visible = false
    rows = HubRows_Build(hub)
    HubRows_AddCollections(rows, m.collections)
    m.hubRows = HubRows_Order(rows, m.layout)
    renderRows()
    restoreFocus()
    getMainScene().callFunc("reportReady")
end sub

sub focusHeader()
    m.inHeader = true
    m.optionsHint.visible = false
    m.headerButtons[m.headerIdx].setFocus(true)
end sub

' The rows when there are any (a new server with nothing watched or
' added yet has none), else the header so the page isn't a dead end.
sub focusRowsOrHeader()
    if m.hubRows.Count() = 0
        focusHeader()
        return
    end if
    m.inHeader = false
    m.rows.setFocus(true)
    updateOptionsHint()
end sub

' Build a SceneGraph ContentNode tree from m.hubRows. The RowList
' expects: root ContentNode → row ContentNodes (one per section) → item
' ContentNodes (one per card). Rows whose tiles carry a second line
' (episode tiles: "S2 · E5 — Title") get the extra height for it.
sub renderRows()
    root = createObject("roSGNode", "ContentNode")
    heights = []
    ' Read once, not per card: each Prefs_Get opens the registry, on the
    ' render thread.
    art = { serverUrl: Prefs_GetServerUrl(), token: Prefs_GetAccessToken(), asset: Prefs_GetAssetTokenStr() }
    for each r in m.hubRows
        ' Row kinds stay in m.hubRows (same index as the row node) —
        ' focusedContinueTarget reads them there.
        row = root.createChild("ContentNode")
        row.title = r.title
        hasSubtitle = false
        for each item in r.items
            if addItemToRow(row, item, art) then hasSubtitle = true
        end for
        if hasSubtitle
            heights.push(470)
        else
            heights.push(430)
        end if
    end for
    if heights.Count() = 0 then heights.push(430)
    m.rows.rowHeights = heights
    m.rows.content = root
    updateOptionsHint()
end sub

' Adds the card; returns true when it has a second line. art is
' renderRows' { serverUrl, token, asset }.
function addItemToRow(row as Object, item as Object, art as Object) as Boolean
    if item = invalid then return false
    node = row.createChild("ContentNode")
    text = WatchState_HubTileText(item)
    node.title = text.title
    node.id = item.id
    ' Stash the original item dict on the node so the click handler
    ' can read fields not in the standard ContentNode schema (type,
    ' fileId for stream URL, etc.). SceneGraph nodes accept
    ' arbitrary dynamic fields via setField().
    node.addField("itemType", "string", false)
    node.itemType = item.type
    ' Watch state for the card: Continue Watching tiles carry the resume
    ' point, which PosterCard draws as a progress bar.
    CardFields_Apply(node, item, text.subtitle)
    artPath = item.poster_path
    if artPath = invalid then artPath = item.thumb_path
    if artPath <> invalid
        if art.token <> invalid and art.serverUrl <> invalid
            node.HDPosterUrl = AssetArtwork(art.serverUrl, artPath, ArtworkCardWidth(), art.asset, item.updated_at)
        end if
    else if item.poster_url <> invalid
        node.HDPosterUrl = item.poster_url
    end if
    return text.subtitle <> ""
end function

' Card pressed. RowList sets `rowItemSelected = [rowIdx, itemIdx]`
' before firing the observer; pull the corresponding ContentNode
' off m.rows.content and route based on item type.
sub onCardSelected()
    selected = m.rows.rowItemSelected
    if selected = invalid then return
    rowIdx = selected[0]
    itemIdx = selected[1]
    rowNode = m.rows.content.getChild(rowIdx)
    if rowNode = invalid then return
    itemNode = rowNode.getChild(itemIdx)
    if itemNode = invalid then return

    ' Type-aware routing — same model the Android Navigator uses.
    ' Containers (show / season / artist / album / podcast / multi-
    ' file audiobook parent) drill into DetailScene so the user can
    ' pick a child to play. Leaf items (movie / episode / track /
    ' single-file audiobook / podcast_episode) go straight to
    ' playback — by the time the user clicked them they've already
    ' chosen what they want. Movies route to detail too so fanart +
    ' summary appear before the Play button (matches the Android
    ' modern UX). Photos + collections deferred until their own
    ' scenes ship.
    routeForType(itemNode.itemType, itemNode.id)
end sub

' ── Continue Watching options ──────────────────────────────────────

sub onRowItemFocused()
    updateOptionsHint()
end sub

' The "* Options" hint shows only while a Continue Watching card has
' focus — the one row where * does something.
sub updateOptionsHint()
    m.optionsHint.visible = (not m.inHeader and focusedContinueTarget() <> invalid)
end sub

' { rowIdx, id, title } for the focused card when it's on a Continue
' Watching row, else invalid.
function focusedContinueTarget() as Dynamic
    if m.rows.content = invalid then return invalid
    focused = m.rows.rowItemFocused
    if focused = invalid or focused.Count() < 2 then return invalid
    rowIdx = focused[0]
    if rowIdx < 0 or rowIdx >= m.hubRows.Count() then return invalid
    if m.hubRows[rowIdx].kind <> "continue" then return invalid
    rowNode = m.rows.content.getChild(rowIdx)
    if rowNode = invalid then return invalid
    itemNode = rowNode.getChild(focused[1])
    if itemNode = invalid then return invalid
    return { rowIdx: rowIdx, id: itemNode.id, title: itemNode.title }
end function

' The RowList handles its own rows; an "up" it doesn't use (top row)
' bubbles here and moves to the header buttons, where left / right step
' along and "down" returns to the rows.
function onKeyEvent(key as String, press as Boolean) as Boolean
    if not press then return false
    if m.inHeader
        if key = "left" and m.headerIdx > 0
            m.headerIdx = m.headerIdx - 1
            m.headerButtons[m.headerIdx].setFocus(true)
            return true
        end if
        if key = "right" and m.headerIdx < m.headerButtons.Count() - 1
            m.headerIdx = m.headerIdx + 1
            m.headerButtons[m.headerIdx].setFocus(true)
            return true
        end if
        if key = "down" and m.hubRows.Count() > 0
            focusRowsOrHeader()
            return true
        end if
        return key = "left" or key = "right"
    end if
    if key = "up" and m.rows.isInFocusChain()
        m.inHeader = true
        m.optionsHint.visible = false
        m.headerButtons[m.headerIdx].setFocus(true)
        return true
    end if
    if key = "options" or key = "*"
        if not m.rows.isInFocusChain() then return false
        target = focusedContinueTarget()
        if target = invalid then return false
        m.menuTarget = target
        Menu_Show("cw", target.title, "", [I18n_T("hub.removeContinue"), I18n_T("common.cancel")])
        return true
    end if
    return false
end function

sub onMenuChoice(menuId as String, index as Integer)
    if menuId = "cw" and index = 0 and m.menuTarget <> invalid
        dismissContinueWatching(m.menuTarget)
    end if
    focusRowsOrHeader()
end sub

sub dismissContinueWatching(target as Object)
    t = createObject("roSGNode", "ApiCallTask")
    t.method = "POST"
    t.path = ApiItemDismissContinueWatching(target.id)
    t.context = { rowIdx: target.rowIdx, id: target.id }
    t.observeField("state", "onDismissDone")
    m.pendingCalls.push(t)
    t.control = "RUN"
end sub

sub onDismissDone(evt as Object)
    t = evt.getRoSGNode()
    if t.state <> "done" then return
    dropPendingCall(t)
    res = t.result
    ctx = t.context
    if res <> invalid and res.ok = true and ctx <> invalid
        out = HubRows_RemoveItem(m.hubRows, ctx.rowIdx, ctx.id)
        if out.removed
            m.hubRows = out.rows
            renderRows()
            if m.hubRows.Count() > 0 then m.rows.jumpToRowItem = out.focus
            ' Don't pull focus back if the user has moved on (header, a
            ' new menu) while the request was out.
            if not m.inHeader and not Menu_IsOpen() then focusRowsOrHeader()
        end if
        return
    end if
    Menu_ShowMessage("cwFailed", I18n_T("hub.continueWatching"), WatchState_WriteErrorText(res, I18n_T("hub.removeContinueFailed")))
end sub

sub dropPendingCall(t as Object)
    kept = []
    for each p in m.pendingCalls
        if not p.isSameNode(t) then kept.push(p)
    end for
    m.pendingCalls = kept
end sub

' Centralised type → destination mapping. DetailScene + SearchScene
' + FavoritesScene + HistoryScene + CollectionScene all share
' equivalents of this routine — adding a new type later means
' updating each, which is why the Android client kept this in a
' single Navigator object.
sub routeForType(itemType as String, itemId as String)
    if itemType = "collection" or itemType = "playlist"
        saveFocus()
        getMainScene().callFunc("navigateToWithItem", "CollectionScene", itemId)
        return
    end if
    if itemType = "photo"
        saveFocus()
        getMainScene().callFunc("navigateToWithItem", "PhotoScene", itemId)
        return
    end if
    detail = false
    if itemType = "show" or itemType = "season" or itemType = "artist" or itemType = "album" or itemType = "podcast" or itemType = "audiobook" or itemType = "book_author" or itemType = "book_series" or itemType = "book" or itemType = "movie"
        detail = true
    end if
    if detail
        saveFocus()
        getMainScene().callFunc("navigateToWithItem", "DetailScene", itemId)
    else
        saveFocus()
        getMainScene().callFunc("navigateToWithItem", "PlayerScene", itemId)
    end if
end sub

function getMainScene() as Object
    node = m.top
    while node.getParent() <> invalid
        node = node.getParent()
    end while
    return node
end function

sub onSettingsPressed()
    saveFocus()
    getMainScene().callFunc("navigateTo", "SettingsScene")
end sub

' ── Back to where the viewer was (MainScene's focusState / restoreState) ──

sub saveFocus()
    if m.inHeader
        m.top.focusState = { header: m.headerIdx }
        return
    end if
    f = m.rows.rowItemFocused
    if f <> invalid and f.Count() >= 2 then m.top.focusState = { row: f[0], item: f[1] }
end sub

' The hub is fetched afresh, so a row may have gone or shrunk: clamp.
sub restoreFocus()
    rs = invalid
    if m.restoreDone <> true then rs = m.top.restoreState
    m.restoreDone = true
    if rs <> invalid and rs.header <> invalid and rs.header >= 0 and rs.header < m.headerButtons.Count()
        m.headerIdx = rs.header
        focusHeader()
        return
    end if
    if rs <> invalid and rs.row <> invalid and m.rows.content <> invalid and m.rows.content.getChildCount() > 0
        r = rs.row
        if r >= m.rows.content.getChildCount() then r = m.rows.content.getChildCount() - 1
        n = m.rows.content.getChild(r).getChildCount()
        i = rs.item
        if i >= n then i = n - 1
        if i < 0 then i = 0
        m.rows.jumpToRowItem = [r, i]
    end if
    focusRowsOrHeader()
end sub
