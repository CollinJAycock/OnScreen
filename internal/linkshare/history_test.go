package linkshare

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCleanChanges(t *testing.T) {
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	later, before := now.Add(time.Hour), now.Add(-time.Hour)
	who, film, list := uuid.New(), uuid.New(), uuid.New()
	ok := func(c change) []change {
		t.Helper()
		c.Person = who
		if c.At.IsZero() {
			c.At = before
		}
		return cleanChanges([]change{c}, now)
	}
	good := map[string]change{
		"position":        {Kind: kindProgress, Title: film, what: what{Position: 7, Played: &before}},
		"mark":            {Kind: kindProgress, Title: film, what: what{Mark: "watched", Marked: &before}},
		"both":            {Kind: kindProgress, Title: film, what: what{Position: 7, Played: &before, Finished: &before, Mark: "unwatched", Marked: &before}},
		"event":           {Kind: kindEvent, Own: uuid.New(), Title: film, what: what{Event: "stop"}},
		"dismissed":       {Kind: kindDismissed, Title: film},
		"rating of 0":     {Kind: kindRating, Title: film},
		"no rating":       {Kind: kindRating, Title: film, Gone: true},
		"no status":       {Kind: kindStatus, Title: film, Gone: true},
		"playlist":        {Kind: kindList, Own: list, what: what{Name: "Evenings"}},
		"smart playlist":  {Kind: kindList, Own: list, what: what{Name: "Evenings", Smart: true, Rules: json.RawMessage(`{"types":["movie"]}`)}},
		"no playlist":     {Kind: kindList, Own: list, Gone: true},
		"on the playlist": {Kind: kindListed, Own: list, Title: film, what: what{Place: 3}},
	}
	for name, c := range good {
		if len(ok(c)) != 1 {
			t.Errorf("%s is dropped", name)
		}
	}
	bad := map[string]change{
		"no title":                 {Kind: kindFavorite},
		"a playlist's title":       {Kind: kindList, Own: list, Title: film, what: what{Name: "x"}},
		"finished, but not played": {Kind: kindProgress, Title: film, what: what{Finished: &before}},
		"a mark without a time":    {Kind: kindProgress, Title: film, what: what{Mark: "watched", Played: &before}},
		"a time without a mark":    {Kind: kindProgress, Title: film, what: what{Marked: &before}},
		"progress taken away":      {Kind: kindProgress, Title: film, Gone: true, what: what{Played: &before}},
		"rules of an ordinary one": {Kind: kindList, Own: list, what: what{Name: "x", Rules: json.RawMessage(`{}`)}},
	}
	for name, c := range bad {
		if len(ok(c)) != 0 {
			t.Errorf("%s is taken", name)
		}
	}
	c := ok(change{Kind: kindProgress, Title: film, At: later, what: what{Position: -5, Duration: -1, Client: "a\nb", Played: &later, Finished: &later, Mark: "watched", Marked: &later}})[0]
	if !c.At.Equal(now) || !c.Played.Equal(now) || !c.Finished.Equal(now) || !c.Marked.Equal(now) || c.Position != 0 || c.Duration != 0 || c.Client != "a b" {
		t.Errorf("something later than now, or less than nothing: %+v", c)
	}
	if soon := now.Add(clockSlack / 2); !ok(change{Kind: kindFavorite, Title: film, At: soon})[0].At.Equal(soon) {
		t.Error("a clock that is a bit ahead is corrected, so that the two sides have two times")
	}
	twice := cleanChanges([]change{
		{Person: who, Kind: kindRating, Title: film, At: before, what: what{Score: 1}},
		{Person: who, Kind: kindRating, Title: film, At: now, what: what{Score: 2}},
		{Person: who, Kind: kindRating, Title: film, At: before, what: what{Score: 3}},
		{Person: uuid.New(), Kind: kindRating, Title: film, At: before, what: what{Score: 4}},
	}, now)
	if len(twice) != 2 || twice[0].Score != 2 || twice[1].Score != 4 {
		t.Errorf("the latest of three: %+v", twice)
	}
}

// What goes over the wire has only what a change says.
func TestChange_JSON(t *testing.T) {
	who, film := uuid.New(), uuid.New()
	at := time.Date(2026, 12, 30, 20, 0, 0, 123456000, time.UTC)
	b, err := json.Marshal(change{Person: who, Kind: kindRating, Title: film, At: at, what: what{Score: 7.5}, theirs: uuid.New(), unknown: true})
	want := `{"person":"` + who.String() + `","kind":"rating","title":"` + film.String() + `","at":"2026-12-30T20:00:00.123456Z","score":7.5}`
	if err != nil || string(b) != want {
		t.Errorf("%s, %v\nwant %s", b, err, want)
	}
}
