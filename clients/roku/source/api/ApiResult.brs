' Normalise an HTTP response into the shape the scenes read:
'
'   { code, ok, data, errorCode, errorMessage }
'
' OnScreen answers success with `{ "data": ... }` (or 204 No Content) and
' failure with `{ "error": { "code", "message", "request_id" } }`. code is
' the HTTP status (or roUrlTransfer's negative curl code on a network
' failure); ok is any 2xx; data is the unwrapped payload (invalid on 204 /
' failure); errorCode / errorMessage are "" unless the server sent an error
' envelope. Pure — unit-tested in tests/ApiResult_test.brs. Depends on
' Json.brs.
function ApiResult_From(code as Integer, raw as Dynamic) as Object
    result = { code: code, ok: code >= 200 and code < 300, data: invalid, errorCode: "", errorMessage: "" }
    if raw = invalid then return result
    if type(raw) <> "String" and type(raw) <> "roString" then return result
    if raw = "" then return result
    parsed = Json_Parse(raw)
    if parsed = invalid then return result
    if result.ok
        result.data = Json_UnwrapData(parsed)
        return result
    end if
    if type(parsed) = "roAssociativeArray"
        err = parsed["error"]
        if err <> invalid and type(err) = "roAssociativeArray"
            if err.code <> invalid and (type(err.code) = "String" or type(err.code) = "roString") then result.errorCode = err.code
            if err.message <> invalid and (type(err.message) = "String" or type(err.message) = "roString") then result.errorMessage = err.message
        end if
    end if
    return result
end function

' The message for a failed sign-in step (password or 2FA code), from an
' ApiResult_From result: the server's own message when it sent one (in the
' channel's language: Client.brs sends Accept-Language), else fallback. A
' 401's message is the server's generic "invalid credentials" / "invalid
' code", so fallback says it in the channel's words instead, except for
' TOTP_LOCKED: past the server's daily 2FA cap the right authenticator code
' is refused too, and "That code didn't match" kept the owner retyping it.
' That one says what still works: a recovery code (the code field takes one)
' or an admin's reset. Depends on I18n.brs.
function ApiResult_SignInError(res as Dynamic, fallback as String) as String
    if res = invalid or res.code <= 0 then return I18n_T("login.unreachable")
    if res.code = 429 then return I18n_T("login.tooManyAttempts")
    if res.code = 401 and res.errorCode = "TOTP_LOCKED" then return I18n_T("login.totpLocked")
    msg = res.errorMessage
    if res.code <> 401 and msg <> invalid and (type(msg) = "String" or type(msg) = "roString") and msg <> "" then return msg
    return fallback
end function

' The pair screen's sign-in hint, as the TV web app's: the federated
' providers this server has on (GET /auth/oidc/enabled and
' /auth/saml/enabled, each { enabled, display_name }) are offered on the
' web pair page, so name them. "" when neither is (or either probe
' failed). LDAP is left out: it signs in with the same form as a password.
' The provider names stay as the server sends them. Depends on I18n.brs.
function ApiResult_SsoHint(oidc as Dynamic, saml as Dynamic) as String
    names = []
    for each p in [{ r: oidc, fallback: "SSO" }, { r: saml, fallback: "SAML" }]
        d = p.r
        if d <> invalid and type(d) = "roAssociativeArray" and d.enabled = true
            n = d.display_name
            if n = invalid or (type(n) <> "String" and type(n) <> "roString") or n = "" then n = p.fallback
            names.push(n)
        end if
    end for
    if names.Count() = 0 then return ""
    return I18n_TP("pair.providers", { providers: names.Join(" / ") })
end function
