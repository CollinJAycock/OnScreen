package linkshare

import (
	"encoding/json"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
)

// What people watched, marked, rated and listed, on its way between an outpost and its
// main server (docs/outposts-design.md, section 7).

const pathHistory = "/link/v1/history"

// Kinds of changes. See personal_changes in migration 00080.
const (
	kindProgress  = "progress"
	kindEvent     = "event"
	kindDismissed = "dismissed"
	kindStatus    = "status"
	kindFavorite  = "favorite"
	kindRating    = "rating"
	kindList      = "list"
	kindListed    = "listed"
)

const (
	// maxChanges is how many changes go at once, either way.
	maxChanges = 1000
	// aboutTitles is how many new titles are asked about at once.
	aboutTitles = 2000
	// maxEvents is how much of somebody's history a new outpost gets.
	maxEvents = 2000
	// clockSlack is how much later than now something can have been: two clocks are never
	// quite the same, and a time that one side changes would be another one on each.
	clockSlack = 15 * time.Second
	// maxPlaylistRules is far more than the page for smart playlists makes.
	maxPlaylistRules = 8 << 10
)

// change is something that somebody changed, as it is now. The ids of titles are those
// on the main server; the outpost translates.
type change struct {
	Person uuid.UUID `json:"person"`
	Kind   string    `json:"kind"`
	// Own is the id of a playlist or an event.
	Own   uuid.UUID `json:"own,omitzero"`
	Title uuid.UUID `json:"title,omitzero"`
	// At is when. The later one counts, except for how far somebody is: its parts have
	// times of their own.
	At   time.Time `json:"at"`
	Gone bool      `json:"gone,omitempty"` // taken away
	what

	// Only while reading: the title's id on the other side, unless unknown.
	theirs  uuid.UUID
	unknown bool
	// nr is its place in the request, or its number while reading. extra: it is only
	// there because others need it.
	nr    int64
	extra bool
}

// what is a change's value. Which fields there are depends on its kind.
type what struct {
	// How far somebody is, or was when they stopped.
	Position int64  `json:"position,omitempty"`
	Duration int64  `json:"duration,omitempty"`
	Client   string `json:"client,omitempty"`
	// Played is when they last played it, Finished when they last got to its end.
	Played   *time.Time `json:"played,omitempty"`
	Finished *time.Time `json:"finished,omitempty"`
	Mark     string     `json:"mark,omitempty"` // watched, unwatched
	Marked   *time.Time `json:"marked,omitempty"`
	Event    string     `json:"event,omitempty"` // stop, scrobble
	Decision string     `json:"decision,omitempty"`

	Status string  `json:"status,omitempty"`
	Score  float64 `json:"score,omitempty"`

	Name    string          `json:"name,omitempty"`
	About   string          `json:"about,omitempty"`
	Smart   bool            `json:"smart,omitempty"`
	Rules   json.RawMessage `json:"rules,omitempty"`
	Created *time.Time      `json:"created,omitempty"`
	Place   int32           `json:"place,omitempty"`
}

// usedTime is how long somebody with viewing hours has watched on a day.
type usedTime struct {
	Person  uuid.UUID `json:"person"`
	Day     string    `json:"day"` // 2026-12-30
	Seconds int32     `json:"seconds"`
}

// historyRequest is one step of the exchange. An outpost says what is new there and asks
// for what is new on the main server since After; or it asks for everything about
// somebody, or about some titles.
type historyRequest struct {
	Changes []change   `json:"changes,omitempty"`
	Used    []usedTime `json:"used,omitempty"`
	// Repeat: the main server had these before it was restored, so it tells nobody.
	Repeat bool `json:"repeat,omitempty"`
	// After is the Next of an earlier reply. nil: nothing is asked for.
	After *int64 `json:"after,omitempty"`

	About  *uuid.UUID  `json:"about,omitempty"`
	Titles []uuid.UUID `json:"titles,omitempty"`
	From   *place      `json:"from,omitempty"` // the To of the page before
}

type historyReply struct {
	// Now is the main server's clock. The outpost's can be wrong.
	Now time.Time `json:"now"`
	// Refused are the places of those of the request's changes that can't be stored now,
	// but perhaps later.
	Refused []int64    `json:"refused,omitempty"`
	Changes []change   `json:"changes,omitempty"`
	Used    []usedTime `json:"used,omitempty"`
	Next    int64      `json:"next,omitempty"`
	More    bool       `json:"more,omitempty"`
	// Again: the main server doesn't know After. It was restored from a backup, so the
	// two have to compare everything.
	Again bool   `json:"again,omitempty"`
	To    *place `json:"to,omitempty"`
}

// place is where a page of a long answer ends.
type place struct {
	Kind   string    `json:"kind"`
	Own    uuid.UUID `json:"own,omitzero"`
	Title  uuid.UUID `json:"title,omitzero"`
	Person uuid.UUID `json:"person,omitzero"`
}

type changeKey struct {
	person     uuid.UUID
	kind       string
	own, title uuid.UUID
}

func (c change) key() changeKey { return changeKey{c.Person, c.Kind, c.Own, c.Title} }

var (
	watchStatuses = []string{"plan_to_watch", "watching", "completed", "on_hold", "dropped"}
	playDecisions = []string{"directPlay", "directStream", "remux", "transcode"}
)

// cleanChanges drops what can't be, and keeps the latest of what is there twice. What is
// later than now, by more than clockSlack, was now.
func cleanChanges(in []change, now time.Time) []change {
	at := map[changeKey]int{}
	out := make([]change, 0, min(len(in), maxChanges))
	for i, c := range first(in, 2*maxChanges) {
		c.nr = int64(i)
		if !c.clean(now) {
			continue
		}
		if i, twice := at[c.key()]; twice {
			if c.At.After(out[i].At) {
				out[i] = c
			}
			continue
		}
		at[c.key()] = len(out)
		out = append(out, c)
	}
	return out
}

func (c *change) clean(now time.Time) bool {
	ok := func(t *time.Time) bool {
		if t.After(now.Add(clockSlack)) {
			*t = now
		}
		// What a database can hold, and what these times can mean.
		return t.Year() >= 1970
	}
	when := func(t **time.Time) bool { return *t == nil || ok(*t) }
	if c.Person == uuid.Nil || !ok(&c.At) || !when(&c.Played) || !when(&c.Finished) || !when(&c.Marked) || !when(&c.Created) {
		return false
	}
	c.Position, c.Duration, c.Place = max(c.Position, 0), max(c.Duration, 0), max(c.Place, 0)
	c.Client = line(c.Client, 64)
	own, title := c.Own != uuid.Nil, c.Title != uuid.Nil
	switch c.Kind {
	case kindProgress:
		if (c.Mark == "") != (c.Marked == nil) || c.Mark != "" && c.Mark != "watched" && c.Mark != "unwatched" || c.Finished != nil && c.Played == nil {
			return false
		}
		return !own && title && !c.Gone && (c.Played != nil || c.Marked != nil)
	case kindEvent:
		if !slices.Contains(playDecisions, c.Decision) {
			c.Decision = ""
		}
		return own && title && !c.Gone && (c.Event == "stop" || c.Event == "scrobble")
	case kindDismissed:
		return !own && title && !c.Gone
	case kindStatus:
		return !own && title && (c.Gone || slices.Contains(watchStatuses, c.Status))
	case kindFavorite:
		return !own && title
	case kindRating:
		return !own && title && (c.Gone || c.Score >= 0 && c.Score <= 10 && !math.IsNaN(c.Score))
	case kindList:
		c.Name, c.About = line(c.Name, 200), text(c.About, 2000)
		if len(c.Rules) > maxPlaylistRules || len(c.Rules) > 0 && (!c.Smart || c.Rules[0] != '{') {
			return false
		}
		return own && !title && (c.Gone || c.Name != "")
	case kindListed:
		return own && title
	}
	return false
}
