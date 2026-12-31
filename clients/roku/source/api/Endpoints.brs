' OnScreen API path constants. Mirrors the Go server's router.go
' surface. Keep in sync when bumping the server API version.
'
' Defined as zero-arg functions instead of `const` declarations
' because plain BrightScript (vs. BrighterScript) has no const
' keyword. The function-returning-literal pattern is the standard
' Roku-channel idiom for module-scoped constants.
'
' Paths are joined to the configured server URL by Client.brs; do
' NOT prepend a host here.

function ApiBase() as String
    return "/api/v1"
end function

' Auth
function ApiAuthLogin() as String
    return "/api/v1/auth/login"
end function

' Second step of a two-factor login: challenge token + code (or recovery
' code) in exchange for a real token pair.
function ApiTotpVerify() as String
    return "/api/v1/auth/totp/verify"
end function

function ApiAuthRefresh() as String
    return "/api/v1/auth/refresh"
end function

function ApiAuthLogout() as String
    return "/api/v1/auth/logout"
end function

' Hub / browse
function ApiHub() as String
    return "/api/v1/hub"
end function

function ApiLibraries() as String
    return "/api/v1/libraries"
end function

' Items inside a single library. Backs LibraryScene's poster grid.
' limit/offset pagination matches the rest of the read endpoints;
' 200 is the comfortable per-fetch ceiling for a poster grid before
' the focus-feedback render starts dropping frames on lower-tier
' Roku hardware. Bigger libraries page on scroll once that lands.
function ApiLibraryItems(libraryId as String) as String
    return ApiLibraryItemsPage(libraryId, 0, 200)
end function

' One page of a library (the server caps limit at 200), by title.
function ApiLibraryItemsPage(libraryId as String, offset as Integer, limit as Integer) as String
    return "/api/v1/libraries/" + libraryId + "/items?sort=title&sort_dir=asc&limit=" + limit.ToStr() + "&offset=" + offset.ToStr()
end function

' An audiobook's saved speed (GET -> { rate, source }) and saving one (PUT { rate }).
function ApiItemPlaybackRate(itemId as String) as String
    return "/api/v1/items/" + itemId + "/playback-rate"
end function

' Favorite (POST) / unfavorite (DELETE) an item.
function ApiItemFavorite(itemId as String) as String
    return "/api/v1/items/" + itemId + "/favorite"
end function

function ApiSearch() as String
    return "/api/v1/search"
end function

' Items
function ApiItem(id as String) as String
    return "/api/v1/items/" + id
end function

function ApiItemChildren(id as String) as String
    return "/api/v1/items/" + id + "/children"
end function

function ApiItemProgress(id as String) as String
    return "/api/v1/items/" + id + "/progress"
end function

function ApiItemMarkers(id as String) as String
    return "/api/v1/items/" + id + "/markers"
end function

function ApiItemTrickplay(id as String) as String
    return "/api/v1/items/" + id + "/trickplay"
end function

' POST { file_id } → { decision, file_id, reason?, optimized_version?,
' source_decision? } — the server's play verdict for this client's
' X-Client-Capabilities. 429 TOO_MANY_SESSIONS when the account is over its
' stream limit. See Playback_PlanFromServer.
function ApiItemPlaybackDecision(id as String) as String
    return "/api/v1/items/" + id + "/playback-decision"
end function

' Asset routes (auth via ?token= query param via the asset-route
' middleware on the Go server; the Roku Video / Poster nodes can't
' attach an Authorization header to their HTTP fetches). The server
' accepts purpose-scoped tokens (per-file `stream`, user-scoped
' `asset`) in ?token= but REJECTS the general access token there, so
' callers must pass a stream or asset token — never Prefs_GetAccessToken.
'
' AssetStream takes whichever token the caller has. PlayerScene
' prefers the per-file `stream_token` returned in item-detail
' (24 h TTL, file_id-bound — survives a long movie without
' expiring mid-segment) and falls back to the purpose=asset token
' (Prefs_GetAssetTokenStr). Roku's Video node has no token-refresh
' hook, so without the per-file token a 90-minute movie used to die
' at the 1 h mark with HTTP 401.
function AssetStream(serverUrl as String, fileId as String, token as String) as String
    return serverUrl + AssetStreamPath(fileId, token)
end function

' The same stream URL without the origin — what the ApiCallTask probe
' takes (it prepends the configured server itself).
function AssetStreamPath(fileId as String, token as String) as String
    return "/media/stream/" + fileId + "?token=" + token
end function

' An optimized version's stream (optimized_version.stream_url, a path like
' /media/optimized/{id}) with its token as ?token= — stream_token, bound to
' the version, or the purpose=asset token when an older build sent none.
function AssetOptimizedPath(streamUrl as String, token as String) as String
    sep = "?"
    if Instr(1, streamUrl, "?") > 0 then sep = "&"
    return streamUrl + sep + "token=" + token
end function

' Pairing endpoints. PairCode mints a PIN + device_token for the
' user to redeem on a phone / laptop; PairPoll long-polls until the
' redemption returns the signed-in token pair. Same flow as the
' Android client's PairingFragment.
function ApiPairCode() as String
    return "/api/v1/auth/pair/code"
end function

function ApiPairPoll() as String
    return "/api/v1/auth/pair/poll"
end function

' POST { pin, device_name, outpost }: approve a code on the server where this
' Roku is signed in. outpost is the box whose code it has to be
' (source/api/Home.brs), and is never left out.
function ApiPairClaim() as String
    return "/api/v1/auth/pair/claim"
end function

' ── The box at home (source/api/Home.brs) ─────────────────────────────

' GET on the main server: the household's outposts, [{ id, name, addresses,
' key, near }].
function ApiOutpostsHome() as String
    return "/api/v1/outposts/home"
end function

' POST { device_id, device, address, reached, stays }: whether this Roku
' could reach the box there.
function ApiOutpostTried(id as String) as String
    return "/api/v1/outposts/" + UrlEncodePath(id) + "/tried"
end function

' GET at an address in the home, without credentials: is this the box?
' { proof }.
function ApiOutpostHello(person as String, address as String, nonce as String) as String
    return "/api/v1/outpost/hello?person=" + UrlEncodePath(person) + "&at=" + UrlEncodePath(address) + "&nonce=" + nonce
end function

' Transcode session endpoints. Start POSTs a per-session ffmpeg job
' and returns { session_id, playlist_url, token, … } — the playlist
' URL is relative, so callers must prepend the configured server
' origin before handing it to the Video node. Stop tears down the
' session on player exit so the server doesn't leave the ffmpeg
' process running until the idle-timeout sweep.
function ApiItemTranscode(itemId as String) as String
    return "/api/v1/items/" + itemId + "/transcode"
end function

function ApiTranscodeStop(sessionId as String, token as String) as String
    return "/api/v1/transcode/sessions/" + sessionId + "?token=" + token
end function

' Favorites + History + Collections — read-only list endpoints
' backing the dedicated grid scenes.
function ApiFavorites() as String
    return "/api/v1/favorites?limit=50"
end function

function ApiHistory() as String
    return "/api/v1/history?limit=50"
end function

function ApiCollection(id as String) as String
    return "/api/v1/collections/" + id
end function

function ApiCollectionItems(id as String) as String
    return "/api/v1/collections/" + id + "/items?limit=200"
end function

' ── System (v2.2) ────────────────────────────────────────────────────────
' Public capabilities feed. Lets the TV discover whether optional
' features (live_tv, dvr, requests, lyrics) are wired on the server
' before rendering tabs that would otherwise 5xx on first call.
' Server promises forward-compat: new flags land in v2.x without
' breaking older Roku binaries.
function ApiSystemCapabilities() as String
    return "/api/v1/system/capabilities"
end function

' ── Watch-status mirror (v2.2) ──────────────────────────────────────────
' Plan to Watch / Watching / Completed / On Hold / Dropped — generic
' across every type, not anime-only. Distinct from playback progress.
' GET returns the row (or null), PUT { status } sets, DELETE clears.
function ApiItemWatchStatus(itemId as String) as String
    return "/api/v1/items/" + itemId + "/watch-status"
end function

' ── Watchlist (v2.6) ────────────────────────────────────────────────────
' The caller's statuses as a list: { data: [item…], meta: { total } }, one
' status per call (plan_to_watch | watching | on_hold | completed | dropped),
' newest status change first. Items carry id, type, title, year?, index?,
' parent_* / grandparent_* (an episode's season + show), poster_path?,
' thumb_path?, watch_state and status. No paging on the Roku yet: 200 (the
' server's max) per status in one request, like ApiLibraryItems.
function ApiWatchlist(status as String) as String
    return "/api/v1/watchlist?status=" + status + "&sort=recent&limit=200"
end function

' { total, statuses: { <status>: { total, types: { <type>: n } } } } — a
' status with nothing in it may be missing.
function ApiWatchlistCounts() as String
    return "/api/v1/watchlist/counts"
end function

' ── Watch state (v2.5) ──────────────────────────────────────────────────
' POST marks played, DELETE marks unplayed (204 either way). A season or
' show marks every episode underneath within the caller's rating ceiling;
' only videos, seasons and shows accept it (422 otherwise). Marks don't
' count as plays.
function ApiItemWatched(itemId as String) as String
    return "/api/v1/items/" + itemId + "/watched"
end function

' POST hides the item from every Continue Watching row until it's played
' again (an episode dismisses its show's tile). 204, or 404 when it wasn't
' on Continue Watching.
function ApiItemDismissContinueWatching(itemId as String) as String
    return "/api/v1/items/" + itemId + "/dismiss-continue-watching"
end function

' GET on a show or season: { mode: resume|next|start|rewatch|none,
' episode?: { id, title, season_id, season_number, episode_number,
' view_offset_ms? } } — what the Play button starts.
function ApiItemUpNext(itemId as String) as String
    return "/api/v1/items/" + itemId + "/up-next"
end function

' POST { kind, file_id? } reports a problem (201). 409 ALREADY_REPORTED for
' a second open report of one kind; 429 TOO_MANY_OPEN_ISSUES past the
' per-user cap.
function ApiItemIssues(itemId as String) as String
    return "/api/v1/items/" + itemId + "/issues"
end function

' ── Cross-device playback transfer (v2.2) ──────────────────────────────
' Roku is a typical receiver — phone-to-TV is the canonical use case.
' The transfer event arrives at the notifications stream as
' { type: "playback.transfer", data: { item_id, position_ms,
' target_client_name } }; the receiver compares target_client_name
' against its own registered client_name before loading the item.
function ApiPlaybackTransfer() as String
    return "/api/v1/playback/transfer"
end function

' ── Music discovery (v2.6) ──────────────────────────────────────────────
' Similar artists: [{ id, title, poster_path?, score, shared_genres,
' co_listened }], best first. Appears on: tracks on other artists' albums
' the artist is credited on, [{ id, title, album_title, album_poster_path?,
' album_artist_title?, … }]. Instant mix: ~50 tracks to play in order,
' [{ id, title, album_title, artist_title?, file_id, … }], seeded by a
' track, album or artist id. All list envelopes; see Music.brs.
function ApiMusicSimilarArtists(artistId as String) as String
    return "/api/v1/music/artists/" + artistId + "/similar?limit=20"
end function

function ApiMusicAppearsOn(artistId as String) as String
    return "/api/v1/music/artists/" + artistId + "/appears-on?limit=50"
end function

function ApiMusicMix(seedId as String) as String
    return "/api/v1/music/mix?seed=" + seedId
end function

' ── User language preferences ───────────────────────────────────────────
' GET returns { preferred_audio_lang, preferred_subtitle_lang,
' subtitle_mode, forced_subtitles_only, … }. PlayerScene reads them on
' playback start to auto-apply the matching subtitle track
' (Subtitles_PreferredRow). Mirrors the web client's /users/me/preferences GET.
' POST { client_name }: the "Play on this TV" transfer waiting for this
' channel (200 { item_id, position_ms }), or 204.
function ApiPlaybackTransferClaim() as String
    return "/api/v1/playback/transfer/claim"
end function

function ApiPreferences() as String
    return "/api/v1/users/me/preferences"
end function

' The quality limits and forced-subtitles flag (PUT replaces them all).
function ApiQualityProfile() as String
    return "/api/v1/users/me/quality-profile"
end function

' PUT { ui_language: "en" | "es" | null }: the account's interface language
' (204). Servers before v3 answer 404.
function ApiUiLanguage() as String
    return "/api/v1/users/me/ui-language"
end function

' The width a poster grid asks for: PosterCard's slot is 240 x 360 and it
' decodes the bitmap at that size (loadWidth), so anything wider is
' downloaded only to be scaled away. 240 is on the server's width ladder.
function ArtworkCardWidth() as Integer
    return 240
end function

' version is the updated_at that the API gives with the path. A picture that
' is replaced keeps its path, and Roku keeps pictures by their address without
' asking again, so the address has to be another one then.
function AssetArtwork(serverUrl as String, path as String, width as Integer, accessToken as String, version = invalid as Dynamic) as String
    url = serverUrl + "/artwork/" + UrlEncodePath(path) + "?w=" + width.ToStr()
    v = ArtworkVersion(version)
    if v <> "" then url = url + "&v=" + v
    return url + "&token=" + accessToken
end function

' An updated_at (Unix ms, a LongInteger) as text; "" without one, as from an
' older server.
function ArtworkVersion(version as Dynamic) as String
    t = type(version)
    if t <> "LongInteger" and t <> "roLongInteger" and t <> "Integer" and t <> "roInt" then return ""
    if version <= 0 then return ""
    return version.ToStr()
end function

' Artwork at its original size and format — for clear logos (logo_path,
' v2.6), which are transparent PNGs: ?w= / ?h= re-encode as JPEG and lose
' the transparency, so no resize params.
function AssetArtworkOriginal(serverUrl as String, path as String, accessToken as String) as String
    return serverUrl + "/artwork/" + UrlEncodePath(path) + "?token=" + accessToken
end function

' Encode a slash-preserving path segment. Roku has no built-in
' equivalent of JavaScript's encodeURIComponent — write our own
' lightweight one so spaces and other chars don't break the URL.
' encodeURIComponent's rule with "/" kept (LibraryView_Encode's logic):
' every character outside A-Z a-z 0-9 - _ . ~ / becomes the %XX of each
' of its UTF-8 bytes. Asc gives the character's code point, not a byte,
' so "é" is %C3%A9 (it was %E9, which the server doesn't read as UTF-8).
' A UTF-16 surrogate pair (how brs splits a character outside the BMP)
' is joined back into its code point first.
function UrlEncodePath(path as String) as String
    out = ""
    n = Len(path)
    i = 1
    while i <= n
        ch = Mid(path, i, 1)
        c = Asc(ch)
        if (ch >= "a" and ch <= "z") or (ch >= "A" and ch <= "Z") or (ch >= "0" and ch <= "9") or ch = "/" or ch = "-" or ch = "_" or ch = "." or ch = "~"
            out = out + ch
        else if c < &H80
            out = out + UrlEncode_Hex(c)
        else if c < &H800
            out = out + UrlEncode_Hex(&HC0 or (c >> 6)) + UrlEncode_Hex(&H80 or (c and &H3F))
        else
            if c >= &HD800 and c <= &HDBFF and i < n
                low = Asc(Mid(path, i + 1, 1))
                if low >= &HDC00 and low <= &HDFFF
                    c = &H10000 + ((c - &HD800) << 10) + (low - &HDC00)
                    i = i + 1
                end if
            end if
            if c < &H10000
                out = out + UrlEncode_Hex(&HE0 or (c >> 12)) + UrlEncode_Hex(&H80 or ((c >> 6) and &H3F)) + UrlEncode_Hex(&H80 or (c and &H3F))
            else
                out = out + UrlEncode_Hex(&HF0 or (c >> 18)) + UrlEncode_Hex(&H80 or ((c >> 12) and &H3F)) + UrlEncode_Hex(&H80 or ((c >> 6) and &H3F)) + UrlEncode_Hex(&H80 or (c and &H3F))
            end if
        end if
        i = i + 1
    end while
    return out
end function

function UrlEncode_Hex(b as Integer) as String
    digits = "0123456789ABCDEF"
    return "%" + Mid(digits, ((b >> 4) and &HF) + 1, 1) + Mid(digits, (b and &HF) + 1, 1)
end function
