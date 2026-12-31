' Persistent prefs backed by roRegistrySection. Roku's registry is a
' per-channel key/value store that survives reboots and channel
' updates — equivalent to AndroidX DataStore on the Android client
' or tauri-plugin-store on the desktop.
'
' Section name + key names live as zero-arg functions (BrightScript
' has no `const` keyword in plain mode; functions returning string
' literals are the standard idiom for module-scoped constants).
' Keys are scoped under the "OnScreen" section so a future second
' OnScreen-related channel (e.g., a Roku TV-only variant) couldn't
' accidentally collide.
'
' SECURITY NOTE: roRegistrySection isn't encrypted. The refresh
' token sits as plaintext in NVRAM, readable by the channel itself
' (and only that channel — Roku enforces section isolation). Same
' threat model the Android client documented before its keychain
' migration; revisit if Roku ever adds a Keystore equivalent.

function PrefsSection() as String
    return "OnScreen"
end function

function PrefsKeyServerUrl() as String
    return "server_url"
end function

function PrefsKeyAccessToken() as String
    return "access_token"
end function

function PrefsKeyRefreshToken() as String
    return "refresh_token"
end function

' purpose=asset token. Carried in `?token=` on asset URLs (artwork,
' stream, subtitles) instead of the general access token, which the
' server now rejects in a URL.
function PrefsKeyAssetToken() as String
    return "asset_token"
end function

function PrefsKeyUsername() as String
    return "username"
end function

' Who is signed in. The same on the main server and on the box at home.
function PrefsKeyUserId() as String
    return "user_id"
end function

' ── Two servers ────────────────────────────────────────────────────
'
' The main server, whose address was typed in, and the box at home that
' belongs to it (source/api/Home.brs). Each has its own address and
' sign-in: the main server's under the plain keys, as always, the box's
' under "box_". In the functions below, slot says which: "main", "box", or
' "" for the one in use.

' The box as it was last heard of (JSON, HomeBox_Stored).
function PrefsKeyBox() as String
    return "home_box"
end function

' What this Roku calls itself to the page of the box (made up, kept), and
' whether that page lists it as one that couldn't reach the box ("1").
function PrefsKeyDeviceId() as String
    return "home_device_id"
end function

function PrefsKeyMissed() as String
    return "home_missed"
end function

' The server in use: "main" or "box". MainScene decides, and has it in
' m.global.serverSlot. A Task keeps the one that was in use when it was made
' (m.apiSlot, set in its init): what it asks for, and a token it renews on
' the way, belong to that server, whichever is in use by the time it's done.
function Prefs_Slot() as String
    if Prefs_IsNonEmptyString(m.apiSlot) then return m.apiSlot
    g = m.global
    if g <> invalid
        slot = g.serverSlot
        if Prefs_IsNonEmptyString(slot) then return slot
    end if
    return "main"
end function

' Where a server's part of what is stored is.
function Prefs_KeyIn(key as String, slot = "" as String) as String
    if slot = "" then slot = Prefs_Slot()
    if slot = "box" then return "box_" + key
    return key
end function

' The interface language chosen for this Roku: "en" or "es", from Settings ›
' Language or the account's ui_language (source/util/I18n.brs); absent =
' the device's language. A device setting: signing out keeps it.
function PrefsKeyUiLanguage() as String
    return "ui_language"
end function

' Night mode ("1" = on; absent = off, the default), switched in Settings or
' in the player. A device setting like the language: signing out keeps it.
function PrefsKeyNightMode() as String
    return "night_mode"
end function

' True when v is a non-invalid BrightScript string. Used to guard
' values pulled out of a parsed JSON response before they cross into
' the typed setters below (which declare `as String` and would raise
' a Type Mismatch on invalid). JSON parsing yields roString for
' string fields, so Type() must accept both the boxed and intrinsic
' forms.
function Prefs_IsString(v as Dynamic) as Boolean
    if v = invalid then return false
    t = Type(v)
    return t = "String" or t = "roString"
end function

function Prefs_IsNonEmptyString(v as Dynamic) as Boolean
    return Prefs_IsString(v) and v <> ""
end function

function Prefs_Get(key as String) as Dynamic
    section = CreateObject("roRegistrySection", PrefsSection())
    if section.Exists(key) then return section.Read(key)
    return invalid
end function

function Prefs_Set(key as String, value as String) as Boolean
    section = CreateObject("roRegistrySection", PrefsSection())
    section.Write(key, value)
    return section.Flush()
end function

function Prefs_Delete(key as String) as Boolean
    section = CreateObject("roRegistrySection", PrefsSection())
    section.Delete(key)
    return section.Flush()
end function

' Convenience helpers — typed accessors for the well-known keys
' rather than scattering string literals across the codebase.

function Prefs_GetServerUrl(slot = "" as String) as Dynamic
    return Prefs_Get(Prefs_KeyIn(PrefsKeyServerUrl(), slot))
end function

function Prefs_HasServer(slot = "" as String) as Boolean
    url = Prefs_GetServerUrl(slot)
    return url <> invalid and url <> ""
end function

function Prefs_GetAccessToken(slot = "" as String) as Dynamic
    return Prefs_Get(Prefs_KeyIn(PrefsKeyAccessToken(), slot))
end function

' The purpose=asset token for `?token=` on asset URLs. Falls back to
' invalid (empty) when the server predates the asset-token work or the
' user hasn't logged in since the upgrade — callers treat invalid as
' "no token" and let the resulting 401 trigger re-auth.
function Prefs_GetAssetToken() as Dynamic
    return Prefs_Get(Prefs_KeyIn(PrefsKeyAssetToken()))
end function

' String form of the asset token for direct use in URL builders that
' take a `String` param (AssetArtwork / AssetStream). Returns "" when
' unset so callers don't have to coerce invalid at every call site.
function Prefs_GetAssetTokenStr() as String
    t = Prefs_GetAssetToken()
    if t = invalid then return ""
    return t
end function

function Prefs_GetNightMode() as Boolean
    v = Prefs_Get(PrefsKeyNightMode())
    return Prefs_IsString(v) and v = "1"
end function

function Prefs_SetNightMode(on as Boolean) as Boolean
    if on then return Prefs_Set(PrefsKeyNightMode(), "1")
    return Prefs_Delete(PrefsKeyNightMode())
end function

function Prefs_IsLoggedIn(slot = "" as String) as Boolean
    token = Prefs_GetAccessToken(slot)
    return token <> invalid and token <> ""
end function

' asset may be an empty string when talking to a pre-asset-token
' server; we still write it (clearing any stale value) so a downgrade
' doesn't leave an old asset token behind.
'
' The refresh token goes first: another Task that just lost a refresh
' race checks it to see the pair was rotated (Client_RefreshRotated), and
' written last it looked unchanged while the new access token was in.
function Prefs_SetTokens(access as String, refresh as String, asset as String, slot = "main" as String) as Boolean
    b = Prefs_Set(Prefs_KeyIn(PrefsKeyRefreshToken(), slot), refresh)
    a = Prefs_Set(Prefs_KeyIn(PrefsKeyAccessToken(), slot), access)
    c = Prefs_Set(Prefs_KeyIn(PrefsKeyAssetToken(), slot), asset)
    return a and b and c
end function

' Who a sign-in is for: user_id of the token pair (invalid from a server
' that doesn't say).
sub Prefs_SetUserId(userId as Dynamic, slot = "main" as String)
    if not Prefs_IsNonEmptyString(userId) then return
    key = Prefs_KeyIn(PrefsKeyUserId(), slot)
    known = Prefs_Get(key)
    if Prefs_IsString(known) and known = userId then return
    Prefs_Set(key, userId)
end sub

' Forget the sign-in on a server. Signed out on the main server is signed
' out on the box too, whoever finds out.
function Prefs_ClearAuth(slot = "main" as String) as Boolean
    for each key in [PrefsKeyAccessToken(), PrefsKeyRefreshToken(), PrefsKeyAssetToken(), PrefsKeyUsername(), PrefsKeyUserId()]
        Prefs_Delete(Prefs_KeyIn(key, slot))
    end for
    if slot = "main" then Prefs_ForgetBox()
    return true
end function

' Forget the box at home, and the sign-in there.
sub Prefs_ForgetBox()
    if Prefs_Get(PrefsKeyBox()) = invalid and Prefs_Get(Prefs_KeyIn(PrefsKeyRefreshToken(), "box")) = invalid then return
    Prefs_Delete(PrefsKeyBox())
    Prefs_ClearAuth("box")
    Prefs_Delete(Prefs_KeyIn(PrefsKeyServerUrl(), "box"))
end sub
