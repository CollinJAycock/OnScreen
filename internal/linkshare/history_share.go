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

// History is where outposts' changes go.
type History struct {
	Pool *pgxpool.Pool // the writable one
	// Told hears, once it is stored, what somebody stopped playing on an outpost and what
	// they marked as watched there. It mustn't wait. Optional.
	Told func(person uuid.UUID, plays []Play, marks []Mark)
}

// Play is something that somebody stopped playing on an outpost, perhaps days ago.
type Play struct {
	Title    uuid.UUID
	Position time.Duration
	Duration time.Duration // 0: not known
	At       time.Time
	// Again: they had got to its end less than half an hour before, so it's the same play.
	Again bool
}

// Mark is something that somebody marked as watched on an outpost.
type Mark struct {
	Title uuid.UUID
	At    time.Time
}

// What an outpost can have stored: far more than people can do, or than there is to say
// again after a restore, but no end of it.
const (
	changesAtOnce    = 200_000
	changesPerSecond = 0.5
	oldestEvent      = 400 * 24 * time.Hour
)

// WithHistory lets outposts exchange what their people watched.
func (s *Share) WithHistory(h History) *Share {
	s.diary = h
	return s
}

// history takes over what is new on an outpost, and says what is new here.
func (s *Share) history(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req historyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil ||
		len(req.Changes) > 2*maxChanges || len(req.Titles) > aboutTitles || count(req.After != nil, req.About != nil, req.Titles != nil) > 1 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !s.allowance(p.ID).changes.AllowN(time.Now(), len(req.Changes)) {
		http.Error(w, "too many changes", http.StatusTooManyRequests)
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
		if err := swapTx(ctx, s.diary.Pool, func(tx pgx.Tx) error {
			if err := onlyOne(ctx, tx, p.ID); err != nil {
				return err
			}
			cs, refused, err := theirs(ctx, tx, p.ID, people, cleanChanges(req.Changes, out.Now))
			if err != nil {
				return err
			}
			out.Refused = refused
			if got, err = takeOver(ctx, tx, cs, true); err != nil {
				return err
			}
			return takeUsed(ctx, tx, p.ID, people, req.Used)
		}); err != nil {
			s.fail(w, r, p, "take over what somebody watched on an outpost", err)
			return
		}
		if !req.Repeat {
			s.diary.tell(got)
		}
	}
	last := int64(0)
	if req.After != nil {
		if last, err = numberChanges(ctx, s.diary.Pool); err != nil {
			s.fail(w, r, p, "number what somebody watched", err)
			return
		}
	}
	if err := swapTx(ctx, s.diary.Pool, func(tx pgx.Tx) error { return answer(ctx, tx, p.ID, people, req, last, &out) }); err != nil {
		s.fail(w, r, p, "tell an outpost what somebody watched", err)
		return
	}
	out.Now = time.Now().UTC()
	reply(w, r, out)
}

// theirs are the changes by people of the household, about titles of libraries that they
// can open. Not more: the title can be away right now, and what somebody has watched stays
// true when they may not see it any more. The outpost keeps the others, and tries again
// some day; why isn't said.
func theirs(ctx context.Context, tx pgx.Tx, link uuid.UUID, people []uuid.UUID, cs []change) (ok []change, refused []int64, err error) {
	var titles []uuid.UUID
	for _, c := range cs {
		if c.Title != uuid.Nil {
			titles = append(titles, c.Title)
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT m.id, v.user_id FROM media_items m JOIN link_viewers v ON v.library_id = m.library_id
		WHERE v.link_id = $1 AND v.user_id IS NOT NULL AND m.id = ANY ($2)`, link, titles)
	if err != nil {
		return nil, nil, err
	}
	type pair struct{ title, person uuid.UUID }
	may := map[pair]bool{}
	var one pair
	if _, err := pgx.ForEachRow(rows, []any{&one.title, &one.person}, func() error { may[one] = true; return nil }); err != nil {
		return nil, nil, err
	}
	oldest := time.Now().Add(-oldestEvent)
	for _, c := range cs {
		switch {
		case !slices.Contains(people, c.Person) || c.Title != uuid.Nil && !may[pair{c.Title, c.Person}]:
			refused = append(refused, c.nr)
		case c.Kind == kindEvent && c.At.Before(oldest):
		default:
			ok = append(ok, c)
		}
	}
	return ok, refused, nil
}

// opened is a title that somebody of the household can open the library of; NULL for the
// others. Which libraries are offered is nothing an outpost has to guess at.
const (
	opens  = `sees AS MATERIALIZED (SELECT v.user_id, v.library_id FROM link_viewers v WHERE v.link_id = $1 AND v.user_id IS NOT NULL), `
	opened = `(SELECT m.id FROM media_items m JOIN sees ON sees.library_id = m.library_id AND sees.user_id = k.user_id WHERE m.id = k.title_id)`
)

// answer says what an outpost asked for. last is the highest number there is.
func answer(ctx context.Context, tx pgx.Tx, link uuid.UUID, people []uuid.UUID, req historyRequest, last int64, out *historyReply) (err error) {
	told := int64(0)
	if req.After != nil {
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT history_told FROM outposts WHERE link_id = $1), 0)`, link).Scan(&told); err != nil {
			return err
		}
	}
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
		out.Changes, err = readChanges(ctx, tx, opens, allChanges, opened, link, people, req.Titles, maxChanges, from.Kind, from.Own, from.Title, from.Person)
		if n, end := wasAsked(out.Changes); err == nil && n == maxChanges {
			out.More, out.To = true, end.place()
		}
	case req.After == nil:
		return nil
	case *req.After < 0: // only wants to know where it is
		out.Next = last
	case *req.After > told: // not by this server as it is now
		out.Again, out.Next = true, last
	default:
		out.Changes, err = readChanges(ctx, tx, opens, changesSince, opened, link, people, *req.After, maxChanges, last)
		out.Next = last
		if n, end := wasAsked(out.Changes); err == nil && n == maxChanges {
			out.More, out.Next = true, end.nr
		}
	}
	if err != nil {
		return err
	}
	if out.Next > told {
		if _, err := tx.Exec(ctx, `INSERT INTO outposts (link_id, history_told) VALUES ($1, $2)
			ON CONFLICT (link_id) DO UPDATE SET history_told = GREATEST(outposts.history_told, EXCLUDED.history_told)`, link, out.Next); err != nil {
			return err
		}
	}
	out.Changes = slices.DeleteFunc(out.Changes, change.nothing)
	if req.After != nil {
		out.Used, err = usedHere(ctx, tx, people, &link)
	}
	return err
}

// tell passes on what is new, by person.
func (h History) tell(got taken) {
	if h.Told == nil {
		return
	}
	plays, marks := map[uuid.UUID][]Play{}, map[uuid.UUID][]Mark{}
	people := map[uuid.UUID]bool{}
	for _, p := range got.plays {
		people[p.person] = true
		plays[p.person] = append(plays[p.person], Play{p.title, time.Duration(p.position) * time.Millisecond, time.Duration(p.duration) * time.Millisecond, p.at, p.again})
	}
	for _, m := range got.marks {
		people[m.person] = true
		marks[m.person] = append(marks[m.person], Mark{m.title, m.at})
	}
	for person := range people {
		slices.SortFunc(plays[person], func(a, b Play) int { return a.At.Compare(b.At) })
		slices.SortFunc(marks[person], func(a, b Mark) int { return a.At.Compare(b.At) })
		h.Told(person, plays[person], marks[person])
	}
}
