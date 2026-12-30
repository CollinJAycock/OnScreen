' CollectionScene controller — fetches /collections/{id}/items via
' ListFetchTask and renders the result as a single-row grid.
' Type-aware routing on click matches HomeScene / SearchScene /
' FavoritesScene.

sub init()
    m.rows = m.top.findNode("rows")
    m.empty = m.top.findNode("empty")
    m.task = m.top.findNode("itemsTask")
    m.top.findNode("title").text = I18n_T("collection.title")
    m.empty.text = I18n_T("collection.empty")

    ' Re-entrancy guard (mirrors DetailScene / PhotoScene): MainScene
    ' sets itemId before mount AND init() reads it, so both init and
    ' the itemId observer can fire for the same id. Without this the
    ' fetch kicks off twice and the second result re-renders the grid
    ' and yanks focus.
    m.kickedOff = false

    m.task.observeField("state", "onTaskState")
    m.rows.observeField("rowItemSelected", "onCardSelected")
    m.top.observeField("itemId", "onItemIdSet")

    if m.top.itemId <> invalid and m.top.itemId <> ""
        kickoff()
    end if
end sub

sub onItemIdSet()
    if m.top.itemId <> invalid and m.top.itemId <> "" and not m.kickedOff
        kickoff()
    end if
end sub

sub kickoff()
    m.kickedOff = true
    m.task.path = ApiCollectionItems(m.top.itemId)
    m.task.control = "RUN"
end sub

sub onTaskState()
    if m.task.state <> "done" then return
    items = m.task.result
    if items = invalid or items.Count() = 0
        m.empty.visible = true
        return
    end if
    m.empty.visible = false

    serverUrl = Prefs_GetServerUrl()
    token = Prefs_GetAccessToken()
    assetToken = Prefs_GetAssetTokenStr()

    root = createObject("roSGNode", "ContentNode")
    ' A grid: rows of six cards (the select handler reads the card
    ' through its row).
    row = invalid
    n = 0
    for each it in items
        if n mod 6 = 0 then row = root.createChild("ContentNode")
        n = n + 1
        node = row.createChild("ContentNode")
        node.title = it.title
        node.id = it.id
        node.addField("itemType", "string", false)
        node.itemType = it.type
        if it.poster_path <> invalid and serverUrl <> invalid and token <> invalid
            node.HDPosterUrl = AssetArtwork(serverUrl, it.poster_path, ArtworkCardWidth(), assetToken, it.updated_at)
        end if
    end for
    m.rows.content = root
    m.rows.setFocus(true)
end sub

sub onCardSelected()
    selected = m.rows.rowItemSelected
    if selected = invalid then return
    rowNode = m.rows.content.getChild(selected[0])
    if rowNode = invalid then return
    item = rowNode.getChild(selected[1])
    if item = invalid then return
    routeCollectionSelection(item.itemType, item.id)
end sub

sub routeCollectionSelection(itemType as String, itemId as String)
    if itemType = "photo"
        getMainScene().callFunc("navigateToWithItem", "PhotoScene", itemId)
        return
    end if
    if itemType = "collection" or itemType = "playlist"
        getMainScene().callFunc("navigateToWithItem", "CollectionScene", itemId)
        return
    end if
    if itemType = "show" or itemType = "season" or itemType = "artist" or itemType = "album" or itemType = "podcast" or itemType = "audiobook" or itemType = "book_author" or itemType = "book_series" or itemType = "movie"
        getMainScene().callFunc("navigateToWithItem", "DetailScene", itemId)
    else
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
