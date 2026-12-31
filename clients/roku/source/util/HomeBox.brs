' The box at home (an outpost, docs/outposts.md): what this Roku knows about
' it, and the rules that need no network. The network part is in
' source/api/Home.brs; MainScene decides when either is used.

' The longest the channel waits for the box before it uses the main server.
function HomeBox_FindMs() as Integer
    return 1500
end function

function HomeBox_IsAA(v as Dynamic) as Boolean
    return v <> invalid and type(v) = "roAssociativeArray"
end function

function HomeBox_Matches(v as Dynamic, pattern as String) as Boolean
    if not Prefs_IsNonEmptyString(v) then return false
    re = CreateObject("roRegex", pattern, "")
    return re.IsMatch(v)
end function

' True only for an address in a home: http, a private IP address and a port.
' Whatever the main server's answer says, the channel goes nowhere else by
' itself.
function HomeBox_IsHomeAddress(address as Dynamic) as Boolean
    if not Prefs_IsNonEmptyString(address) then return false
    ' "$" lets a line break at the end pass.
    if Instr(1, address, Chr(10)) > 0 or Instr(1, address, Chr(13)) > 0 then return false
    if HomeBox_Matches(address, "^http://\[f[cd][0-9a-f:]+\]:[0-9]{1,5}$") then return true
    if not HomeBox_Matches(address, "^http://[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}:[0-9]{1,5}$") then return false
    parts = HomeBox_Host(address).Split(".")
    n = []
    for each p in parts
        v = p.ToInt()
        if v > 255 then return false
        n.push(v)
    end for
    return n[0] = 10 or (n[0] = 192 and n[1] = 168) or (n[0] = 172 and n[1] >= 16 and n[1] <= 31)
end function

' "192.168.1.20" of "http://192.168.1.20:7070".
function HomeBox_Host(address as String) as String
    rest = Mid(address, Len("http://") + 1)
    colon = Instr(1, rest, ":")
    if colon > 0 then rest = Left(rest, colon - 1)
    return rest
end function

' An outpost of the main server's answer, or the stored one, with what the
' channel relies on checked; invalid when it isn't one.
function HomeBox_From(d as Dynamic) as Dynamic
    if not HomeBox_IsAA(d) then return invalid
    if not Prefs_IsNonEmptyString(d.id) or not HomeBox_Matches(d.key, "^[0-9a-f]{64}$") then return invalid
    if d.addresses = invalid or type(d.addresses) <> "roArray" then return invalid
    name = ""
    if Prefs_IsString(d.name) then name = d.name
    addresses = []
    for each a in d.addresses
        if HomeBox_IsHomeAddress(a) then addresses.push(a)
    end for
    return { id: d.id, name: name, key: d.key, addresses: addresses }
end function

' The outpost to go by, of the main server's list: the one in this home, else
' the one that is known already, else the first. { box, near } with near
' false only when the server says that this Roku isn't at home; invalid when
' there is none.
function HomeBox_Pick(homes as Dynamic, known as Dynamic) as Dynamic
    if homes = invalid or type(homes) <> "roArray" then return invalid
    first = invalid
    same = invalid
    for each d in homes
        outpost = HomeBox_From(d)
        if outpost <> invalid
            ' near is null when the server can't tell.
            told = type(d.near) = "Boolean" or type(d.near) = "roBoolean"
            pick = { box: outpost, near: not told }
            if told and d.near
                pick.near = true
                return pick
            end if
            if known <> invalid and known.id = outpost.id then same = pick
            if first = invalid then first = pick
        end if
    end for
    if same <> invalid then return same
    return first
end function

' ── What is stored ─────────────────────────────────────────────────

function HomeBox_Stored() as Dynamic
    raw = Prefs_Get(PrefsKeyBox())
    if not Prefs_IsNonEmptyString(raw) then return invalid
    return HomeBox_From(ParseJson(raw))
end function

' The stored box's key, "" without one. It changes when the box is another
' one, or was set up again: nothing that came from it is good any more.
function HomeBox_Key() as String
    outpost = HomeBox_Stored()
    if outpost = invalid then return ""
    return outpost.key
end function

sub HomeBox_Store(outpost as Object)
    raw = FormatJson(outpost)
    known = Prefs_Get(PrefsKeyBox())
    if Prefs_IsString(known) and known = raw then return
    Prefs_Set(PrefsKeyBox(), raw)
end sub

' Never as somebody else: both sign-ins have to be the same person's.
function HomeBox_SamePerson() as Boolean
    here = Prefs_Get(Prefs_KeyIn(PrefsKeyUserId(), "main"))
    there = Prefs_Get(Prefs_KeyIn(PrefsKeyUserId(), "box"))
    if not Prefs_IsNonEmptyString(here) or not Prefs_IsNonEmptyString(there) then return false
    return here = there and Prefs_IsLoggedIn("main") and Prefs_IsLoggedIn("box")
end function

' There is a box, and a sign-in on both: worth looking for.
function HomeBox_Usable() as Boolean
    return HomeBox_Stored() <> invalid and HomeBox_SamePerson()
end function

' ── Is it the right one? ───────────────────────────────────────────

' 32 hexadecimal digits, made up for each question.
function HomeBox_Nonce() as String
    id = LCase(CreateObject("roDeviceInfo").GetRandomUUID())
    out = ""
    for i = 1 to Len(id)
        ch = Mid(id, i, 1)
        if ch <> "-" then out = out + ch
    end for
    return out
end function

' What the box answers a question with (internal/linkshare/home.go):
' HMAC-SHA256 over who asks, where, and the number they made up. "" when
' that can't be worked out.
function HomeBox_Proof(key as String, person as String, address as String, nonce as String) as String
    secret = CreateObject("roByteArray")
    secret.FromHexString(UCase(key))
    if secret.Count() <> 32 then return ""
    mac = CreateObject("roHMAC")
    if mac.Setup("sha256", secret) <> 0 then return ""
    text = CreateObject("roByteArray")
    text.FromAsciiString("onscreen outpost at home" + Chr(10) + person + Chr(10) + address + Chr(10) + nonce)
    ' A Roku writes it in upper case.
    return LCase(mac.Process(text).ToHexString())
end function

' Whether an answer (its body) proves that the box is at address.
function HomeBox_Proves(raw as Dynamic, outpost as Object, person as String, address as String, nonce as String) as Boolean
    if not Prefs_IsNonEmptyString(raw) then return false
    data = Json_UnwrapData(Json_Parse(raw))
    if not HomeBox_IsAA(data) or not Prefs_IsNonEmptyString(data.proof) then return false
    want = HomeBox_Proof(outpost.key, person, address, nonce)
    return want <> "" and data.proof = want
end function

' ── What this Roku is called ───────────────────────────────────────

' For the page of the box and its list of devices: "Roku (Living room)".
function HomeBox_DeviceName() as String
    name = CreateObject("roDeviceInfo").GetFriendlyName()
    if not Prefs_IsNonEmptyString(name) then return DeepLink_ClientName()
    if Instr(1, LCase(name), "roku") > 0 then return name
    return DeepLink_ClientName() + " (" + name + ")"
end function

' Made up the first time, and kept.
function HomeBox_DeviceId() as String
    id = Prefs_Get(PrefsKeyDeviceId())
    if Prefs_IsNonEmptyString(id) then return id
    id = HomeBox_Nonce()
    Prefs_Set(PrefsKeyDeviceId(), id)
    return id
end function
