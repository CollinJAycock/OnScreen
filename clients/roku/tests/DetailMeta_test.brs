' Unit tests for source/util/DetailMeta.brs. Fixtures are parsed JSON so
' missing keys are missing exactly as the server omits them.

sub Main()
    testLine()
    testExternalRatings()
    testStudios()
    testFitWidths()

    print "DONE: DetailMeta_test"
end sub

sub testLine()
    movie = ParseJson("{""year"":2019,""content_rating"":""R"",""duration_ms"":7920000,""genres"":[""Drama""],""studios"":[{""id"":""s1"",""name"":""A24"",""kind"":""studio""},{""id"":""s2"",""name"":""Plan B"",""kind"":""studio""}]}")
    runStr("line: studios after the genre", DetailMeta_Line(movie), "2019  ·  R  ·  2h 12m  ·  Drama  ·  A24, Plan B")
    old = ParseJson("{""year"":2019,""duration_ms"":1800000,""genres"":[]}")
    runStr("line: no studios (older server)", DetailMeta_Line(old), "2019  ·  30m")
    runStr("line: empty item", DetailMeta_Line({}), "")
end sub

sub testExternalRatings()
    all = ParseJson("{""imdb_id"":""tt0111161"",""imdb_rating"":9.3,""imdb_votes"":2900000,""rotten_tomatoes"":91,""metacritic"":82}")
    runStr("external: all three, in order", DetailMeta_ExternalRatings(all).Join("|"), "IMDb 9.3|RT 91%|Metacritic 82")
    runStr("external: only those present", DetailMeta_ExternalRatings(ParseJson("{""imdb_id"":""tt1"",""metacritic"":7}")).Join("|"), "Metacritic 7")
    runStr("external: a whole IMDb score keeps its decimal", DetailMeta_ExternalRatings(ParseJson("{""imdb_rating"":9}")).Join("|"), "IMDb 9.0")
    runStr("external: 10 out of 10", DetailMeta_ExternalRatings(ParseJson("{""imdb_rating"":10.0,""rotten_tomatoes"":100}")).Join("|"), "IMDb 10.0|RT 100%")
    runStr("external: 0% is a score", DetailMeta_ExternalRatings(ParseJson("{""rotten_tomatoes"":0}")).Join("|"), "RT 0%")
    runStr("external: every tenth reads back", tenthsReadBack(), "ok")
    runStr("external: an id alone shows nothing", DetailMeta_ExternalRatings(ParseJson("{""imdb_id"":""tt1""}")).Join("|"), "")
    runStr("external: null scores", DetailMeta_ExternalRatings(ParseJson("{""imdb_rating"":null,""rotten_tomatoes"":""91""}")).Join("|"), "")
    runStr("external: missing", DetailMeta_ExternalRatings(invalid).Join("|"), "")
    runStr("external: not an object", DetailMeta_ExternalRatings([]).Join("|"), "")

    item = ParseJson("{""year"":1994,""rating"":8.7,""genres"":[""Drama""],""external_ratings"":{""imdb_rating"":9.3,""rotten_tomatoes"":91,""metacritic"":82}}")
    runStr("line: beside the title's own rating", DetailMeta_Line(item), "1994  ·  ★  8.7  ·  IMDb 9.3  ·  RT 91%  ·  Metacritic 82  ·  Drama")
    item.Delete("rating")
    runStr("line: without its own rating", DetailMeta_Line(item), "1994  ·  IMDb 9.3  ·  RT 91%  ·  Metacritic 82  ·  Drama")
    item.external_ratings = {}
    runStr("line: no empty part", DetailMeta_Line(item), "1994  ·  Drama")
end sub

' Each of 0.1 .. 9.9 as a JSON float comes back as written.
function tenthsReadBack() as String
    for n = 1 to 99
        want = Int(n / 10).ToStr() + "." + (n mod 10).ToStr()
        got = DetailMeta_OneDecimal(ParseJson("{""v"":" + want + "}").v)
        if got <> want then return want + " became " + got
    end for
    return "ok"
end function

sub testStudios()
    three = ParseJson("[{""name"":""HBO"",""kind"":""network""},{""name"":""Sky""},{""name"":""Canal+""}]")
    runStr("studios: capped", DetailMeta_Studios(three, 2), "HBO, Sky")
    runStr("studios: one", DetailMeta_Studios(three, 1), "HBO")
    runStr("studios: malformed rows skipped", DetailMeta_Studios([invalid, { name: "" }, { name: 5 }, { name: "AMC" }], 2), "AMC")
    runStr("studios: missing", DetailMeta_Studios(invalid, 2), "")
    runStr("studios: not a list", DetailMeta_Studios("A24", 2), "")
end sub

sub testFitWidths()
    ' Play + Mark + Status + Report: 1560 + 72 fits 1760 as is.
    runStr("fit: row that fits is unchanged", joinInts(DetailMeta_FitWidths([400, 360, 440, 360], 24, 1760)), "400,360,440,360")
    ' + Version (480): 2040 + 96 > 1760 → every width × 1664 / 2040.
    fitted = DetailMeta_FitWidths([400, 480, 360, 440, 360], 24, 1760)
    runStr("fit: overflowing row scaled down", joinInts(fitted), "326,391,293,358,293")
    total = 0
    for each w in fitted
        total = total + w
    end for
    runBool("fit: scaled row fits", total + 96 <= 1760, true)
    runStr("fit: exactly full is unchanged", joinInts(DetailMeta_FitWidths([868, 868], 24, 1760)), "868,868")
    runStr("fit: one button", joinInts(DetailMeta_FitWidths([400], 24, 1760)), "400")
    runStr("fit: none", joinInts(DetailMeta_FitWidths([], 24, 1760)), "")
end sub

function joinInts(list as Object) as String
    out = ""
    for i = 0 to list.Count() - 1
        if i > 0 then out = out + ","
        out = out + list[i].ToStr()
    end for
    return out
end function

sub runStr(name as String, actual as Dynamic, expected as String)
    got = "<invalid>"
    if actual <> invalid then got = actual
    if got = expected
        print "PASS: " + name
    else
        print "FAIL: " + name + " — expected=[" + expected + "] actual=[" + got + "]"
    end if
end sub

sub runBool(name as String, actual as Boolean, expected as Boolean)
    if actual = expected
        print "PASS: " + name
    else
        print "FAIL: " + name
    end if
end sub
