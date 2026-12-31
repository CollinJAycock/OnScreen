package linkshare

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/link"
)

// The main server's side of the exchange.

// History is where outposts' changes go. The hooks are told what was new about them, once
// it is stored; they mustn't wait. Each is optional.
type History struct {
	Pool *pgxpool.Pool // the writable one
	// Played: somebody stopped playing something there.
	Played func(person uuid.UUID, plays []Play)
	// Marked: somebody marked these as watched there.
	Marked func(person uuid.UUID, titles []uuid.UUID, at time.Time)
}

// Play is something that somebody stopped playing on an outpost, perhaps days ago.
type Play struct {
	Title    uuid.UUID
	Position time.Duration
	Duration time.Duration // 0: not known
	At       time.Time
}

// WithHistory lets outposts exchange what their people watched.
func (s *Share) WithHistory(h History) *Share {
	s.diary = h
	return s
}

// history takes over what is new on an outpost, and says what is new here.
func (s *Share) history(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req historyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil ||
		len(req.Changes) > maxChanges || len(req.Titles) > aboutTitles || count(req.After != nil, req.About != nil, req.Titles != nil) > 1 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	home, err := s.q.ListHousehold(ctx, p.ID)
	if err != nil {
		s.fail(w, r, p, "read a household", err)
		return
	}
	people := make([]uuid.UUID, len(home))
	for i, h := range home {
		people[i] = h.ID
	}
	out := historyReply{Now: time.Now().UTC()}
	if len(req.Changes) > 0 || len(req.Used) > 0 {
		var got taken
		if err := pgx.BeginFunc(ctx, s.diary.Pool, func(tx pgx.Tx) error {
			if err := onlyOne(ctx, tx, p.ID); err != nil {
				return err
			}
			cs, err := theirs(ctx, tx, p.ID, people, cleanChanges(req.Changes, out.Now))
			if err != nil {
				return err
			}
			if got, err = takeOver(ctx, tx, cs, true); err != nil {
				return err
			}
			return takeUsed(ctx, tx, p.ID, people, req.Used)
		}); err != nil {
			s.fail(w, r, p, "take over what somebody watched on an outpost", err)
			return
		}
		s.diary.tell(got)
	}
	if err := pgx.BeginFunc(ctx, s.diary.Pool, func(tx pgx.Tx) error { return answer(ctx, tx, p.ID, people, req, &out) }); err != nil {
		s.fail(w, r, p, "tell an outpost what somebody watched", err)
		return
	}
	out.Now = time.Now().UTC()
	reply(w, r, out)
}

// theirs are the changes by people of the household, about titles of libraries that they
// can open. Not more: their file can be missing right now, and what somebody has watched
// stays true when they may not see it any more.
func theirs(ctx context.Context, tx pgx.Tx, link uuid.UUID, people []uuid.UUID, cs []change) ([]change, error) {
	var titles []uuid.UUID
	for _, c := range cs {
		if c.Title != uuid.Nil {
			titles = append(titles, c.Title)
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT m.id, v.user_id FROM media_items m JOIN link_viewers v ON v.library_id = m.library_id
		WHERE v.link_id = $1 AND v.user_id IS NOT NULL AND m.id = ANY ($2) AND m.deleted_at IS NULL`, link, titles)
	if err != nil {
		return nil, err
	}
	type pair struct{ title, person uuid.UUID }
	may := map[pair]bool{}
	var one pair
	if _, err := pgx.ForEachRow(rows, []any{&one.title, &one.person}, func() error { may[one] = true; return nil }); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(cs, func(c change) bool {
		return !slices.Contains(people, c.Person) || c.Title != uuid.Nil && !may[pair{c.Title, c.Person}]
	}), nil
}

// opened is a title that somebody of the household can open the library of; NULL for the
// others. Which libraries are offered is nothing an outpost has to guess at.
const (
	opens  = `sees AS MATERIALIZED (SELECT v.user_id, v.library_id FROM link_viewers v WHERE v.link_id = $1 AND v.user_id IS NOT NULL), `
	opened = `(SELECT m.id FROM media_items m JOIN sees ON sees.library_id = m.library_id AND sees.user_id = k.user_id WHERE m.id = k.title_id)`
)

func answer(ctx context.Context, tx pgx.Tx, link uuid.UUID, people []uuid.UUID, req historyRequest, out *historyReply) error {
	last, err := numberChanges(ctx, tx)
	if err != nil {
		return err
	}
	var seqs []int64
	switch {
	case req.About != nil || req.Titles != nil:
		if req.About != nil {
			if !slices.Contains(people, *req.About) {
				return nil
			}
			people = []uuid.UUID{*req.About}
			// An outpost that was away for more than a week asks for everything, so
			// nobody needs these notes any more.
			if _, err := tx.Exec(ctx, `DELETE FROM personal_changes WHERE kind = 'event' AND changed_at < now() - interval '30 days' AND user_id = ANY ($1)`, people); err != nil {
				return err
			}
		}
		from := deref(req.From)
		out.Changes, _, err = readChanges(ctx, tx, opens, allChanges, opened, link, people, req.Titles, maxChanges, from.Kind, from.Own, from.Title, from.Person)
		if n := len(out.Changes); err == nil && n == maxChanges {
			out.More, out.To = true, out.Changes[n-1].place()
		}
	case req.After == nil:
		return nil
	case *req.After < 0: // only wants to know where it is
		out.Next = last
	case *req.After > last:
		out.Again, out.Next = true, last
	default:
		out.Changes, seqs, err = readChanges(ctx, tx, opens, changesSince, opened, link, people, *req.After, maxChanges)
		out.Next = last
		if n := len(seqs); err == nil && n == maxChanges {
			out.More, out.Next = true, seqs[n-1]
		}
	}
	if err != nil {
		return err
	}
	out.Changes = slices.DeleteFunc(out.Changes, change.nothing)
	if req.After != nil {
		out.Used, err = usedHere(ctx, tx, people, &link)
	}
	return err
}

// tell passes on what is new, by person.
func (h History) tell(got taken) {
	if h.Played != nil {
		plays := map[uuid.UUID][]Play{}
		for _, p := range got.plays {
			plays[p.person] = append(plays[p.person], Play{p.title, time.Duration(p.position) * time.Millisecond, time.Duration(p.duration) * time.Millisecond, p.at})
		}
		for person, ps := range plays {
			slices.SortFunc(ps, func(a, b Play) int { return a.At.Compare(b.At) })
			h.Played(person, ps)
		}
	}
	if h.Marked != nil {
		type mark struct {
			person uuid.UUID
			at     int64
		}
		marks := map[mark][]uuid.UUID{}
		for _, m := range got.marks {
			k := mark{m.person, m.at.UnixMicro()}
			marks[k] = append(marks[k], m.title)
		}
		for k, titles := range marks {
			h.Marked(k.person, titles, time.UnixMicro(k.at).UTC())
		}
	}
}
