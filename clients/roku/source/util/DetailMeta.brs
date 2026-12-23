' The detail page's meta line: "2019  ·  PG-13  ·  2h 12m  ·  ★ 7.5  ·
' IMDb 7.9  ·  RT 91%  ·  Metacritic 82  ·  Drama  ·  A24, Plan B", and
' the action-button widths. Pure —
' tests/DetailMeta_test.brs. The runtime and rating are written by the
' catalog (source/util/I18n.brs): "2 h 12 min" in Spanish.

function DetailMeta_Line(item as Object) as String
    parts = []
    if item.year <> invalid then parts.push(item.year.ToStr())
    if item.content_rating <> invalid and item.content_rating <> "" then parts.push(item.content_rating)
    if item.duration_ms <> invalid and item.duration_ms >= 60000
        mins = Int(item.duration_ms / 60000)
        if mins >= 60
            h = Int(mins / 60)
            mm = mins mod 60
            parts.push(I18n_TP("item.runtimeHours", { hours: h, minutes: mm }))
        else
            parts.push(I18n_TP("item.runtimeMinutes", { minutes: mins }))
        end if
    end if
    if item.rating <> invalid and item.rating > 0
        parts.push(I18n_TP("item.rating", { rating: I18n_Decimal(Str(item.rating)) }))
    end if
    parts.Append(DetailMeta_ExternalRatings(item.external_ratings))
    if item.genres <> invalid and item.genres.Count() > 0
        parts.push(item.genres[0])
    end if
    studios = DetailMeta_Studios(item.studios, 2)
    if studios <> "" then parts.push(studios)
    out = ""
    for i = 0 to parts.Count() - 1
        if i > 0 then out = out + "  ·  "
        out = out + parts[i]
    end for
    return out
end function

' A movie's or show's scores from elsewhere (external_ratings), worded as
' the web app's chips (web/src/lib/externalRatings.ts) and in their order:
' "IMDb 9.3", "RT 91%", "Metacritic 82". Only the ones the title has; none
' at all on a server without them. Brand names aren't translated.
function DetailMeta_ExternalRatings(r as Dynamic) as Object
    out = []
    if r = invalid or type(r) <> "roAssociativeArray" then return out
    if DetailMeta_IsNumber(r.imdb_rating) then out.push("IMDb " + DetailMeta_OneDecimal(r.imdb_rating))
    if DetailMeta_IsNumber(r.rotten_tomatoes) then out.push("RT " + Int(r.rotten_tomatoes + 0.5).ToStr() + "%")
    if DetailMeta_IsNumber(r.metacritic) then out.push("Metacritic " + Int(r.metacritic + 0.5).ToStr())
    return out
end function

' 9 is "9.0" (Str would write "9"), "9,0" in Spanish like the rating beside
' it.
function DetailMeta_OneDecimal(v as Dynamic) as String
    tenths = Int(v * 10 + 0.5)
    whole = Int(tenths / 10)
    return I18n_Decimal(whole.ToStr() + "." + (tenths - whole * 10).ToStr())
end function

function DetailMeta_IsNumber(v as Dynamic) as Boolean
    t = type(v)
    return t = "Integer" or t = "roInt" or t = "LongInteger" or t = "Float" or t = "roFloat" or t = "Double" or t = "roDouble"
end function

' A movie's studios or a show's networks (studios[].name, v2.6), the first
' max of them in the server's order, joined with ", ". "" when the item has
' none (older servers omit the field).
function DetailMeta_Studios(studios as Dynamic, max as Integer) as String
    if studios = invalid or type(studios) <> "roArray" then return ""
    out = ""
    n = 0
    for each s in studios
        if n >= max then exit for
        if s <> invalid and type(s) = "roAssociativeArray" and DetailMeta_IsText(s.name)
            if out <> "" then out = out + ", "
            out = out + s.name
            n = n + 1
        end if
    end for
    return out
end function

' Widths for the action buttons laid out left to right with gap between
' them: the given (XML) widths when the row fits in available, else each
' scaled down by the same factor so the whole row does — a movie with
' versions shows five buttons, more than 1760 px at their full widths.
function DetailMeta_FitWidths(widths as Object, gap as Integer, available as Integer) as Object
    out = []
    total = 0
    for each w in widths
        total = total + w
    end for
    n = widths.Count()
    gaps = 0
    if n > 1 then gaps = gap * (n - 1)
    if total + gaps <= available or total <= 0
        for each w in widths
            out.push(w)
        end for
        return out
    end if
    scale = (available - gaps) / total
    for each w in widths
        out.push(Int(w * scale))
    end for
    return out
end function

function DetailMeta_IsText(v as Dynamic) as Boolean
    if v = invalid then return false
    if type(v) <> "String" and type(v) <> "roString" then return false
    return v <> ""
end function
