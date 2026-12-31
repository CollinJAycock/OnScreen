package linkshare

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

const (
	// diaryEvery is how often it looks for something new to send.
	diaryEvery = 5 * time.Second
	// askEvery is how often it asks for what is new on the main server.
	askEvery = 10 * time.Second
	// askTime is how long it waits for an answer. After a cut there is none, and nobody
	// knows yet.
	askTime = 30 * time.Second
	// maxWait is how long it waits at most after something went wrong.
	maxWait = 5 * time.Minute
	// notedEvery is how often it stores what time it is.
	notedEvery = time.Minute
	// wantEvery is how often something that was watched gets a new list of what to keep.
	wantEvery = 2 * time.Minute
	// clockJump is a change of the clock that nobody's clock is off by just so. The clock
	// of the database, which times come from as well, can be off this one's by less.
	clockJump = 2 * time.Second
	// clockNear is how near its time is to the main server's, if the connection is fast
	// enough to tell.
	clockNear = 250 * time.Millisecond
	// retryEvery is how often it sends again what the main server didn't take.
	retryEvery = time.Hour
)

// DiaryConfig is what a Diary needs from the rest of the server.
type DiaryConfig struct {
	// Online reports whether the main server can be reached right now.
	Online func(ctx context.Context) bool

	now     func() time.Time
	running func() time.Duration
}

// Diary keeps what people watched, marked, rated and listed on an outpost the same as on
// its main server (docs/outposts-design.md, section 7).
//
// It also knows what time it is. The clock of a small box can be wrong until it is on the
// internet, and then somebody's evening would seem to have been years ago, before
// everything else they did. So what is noted has the time of clock_now(), which goes on
// evenly and never goes back; and when the main server can be reached again, the two
// clocks are compared, and the times since then are put right before they are sent.
type Diary struct {
	s   *Syncer
	cfg DiaryConfig
	log *slog.Logger

	mu    sync.Mutex
	fix   time.Duration // what to add to this server's clock
	wall  time.Time     // the clock, and how long the box had been running, at the last look
	ran   time.Duration
	since time.Time // times after this one were never compared with the main server's

	// Only Run uses these.
	noted    time.Time
	compared bool
	asked    time.Time
	retried  time.Time
	wait     time.Time // after something went wrong
	failed   int       // so many times in a row
	want     bool      // a new list of what to keep would be another one
	wanted   time.Time
}

// NewDiary builds the outpost's side of the exchange. Call Load before anything is
// recorded.
func NewDiary(s *Syncer, cfg DiaryConfig, log *slog.Logger) *Diary {
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if cfg.running == nil {
		cfg.running = uptime
	}
	return &Diary{s: s, cfg: cfg, log: log}
}

// Load reads how wrong the clock was. After a power cut it can be behind the time it
// showed before, and then it goes on from there.
func (d *Diary) Load(ctx context.Context) error {
	box, err := d.s.q.GetOutpostBox(ctx)
	if err != nil {
		return fmt.Errorf("read what this outpost remembers: %w", err)
	}
	d.mu.Lock()
	d.wall, d.ran = d.cfg.now(), d.cfg.running()
	d.fix = box.ClockFix
	// It was noted once a minute, so it can have been that much later when it stopped.
	if at := d.wall.Add(d.fix); box.ClockAt.Valid && at.Before(box.ClockAt.Time) {
		d.fix += box.ClockAt.Time.Add(notedEvery).Sub(at)
		d.log.WarnContext(ctx, "outpost: the clock is behind, so it goes on from the last known time", "clock", d.wall, "last", box.ClockAt.Time)
	}
	d.since = d.wall.Add(d.fix)
	d.mu.Unlock()
	return d.note(ctx)
}

// Now is what time it is, as far as this outpost knows.
func (d *Diary) Now() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.now().Add(d.fix)
}

func (d *Diary) note(ctx context.Context) error {
	d.mu.Lock()
	fix, at := d.fix, d.wall.Add(d.fix)
	d.mu.Unlock()
	d.noted = at
	return d.s.q.SaveOutpostClock(ctx, gen.SaveOutpostClockParams{Fix: fix, At: pgtype.Timestamptz{Time: at, Valid: true}})
}

// lookAtClock notices when the clock was set. The time goes on as before, until the main
// server says what it really is.
func (d *Diary) lookAtClock(ctx context.Context) {
	d.mu.Lock()
	wall, ran := d.cfg.now(), d.cfg.running()
	jump := wall.Round(0).Sub(d.wall.Round(0)) - (ran - d.ran)
	d.wall, d.ran = wall, ran
	set := jump.Abs() >= clockJump
	if set {
		d.fix -= jump
	}
	at := wall.Add(d.fix)
	d.mu.Unlock()
	if set {
		d.log.InfoContext(ctx, "outpost: the clock was set", "by", jump.Round(time.Second))
		d.compared = false
	}
	if set || at.Sub(d.noted) >= notedEvery {
		if err := d.note(ctx); err != nil {
			d.warn(ctx, "note the time", err)
		}
	}
}

// compare puts this outpost's time right by the main server's, and with it the times of
// what was noted since they were last compared. took is how long the answer took.
func (d *Diary) compare(ctx context.Context, theirs time.Time, took time.Duration) error {
	d.mu.Lock()
	wall, before, since := d.cfg.now(), d.fix, d.since
	off := theirs.Add(took / 2).Sub(wall.Add(d.fix))
	if off.Abs() < max(clockNear, took) {
		off = 0
	}
	// From here on, so that what is noted meanwhile is right already.
	d.fix += off
	fix, at := d.fix, wall.Add(d.fix)
	d.since = at
	if off != 0 {
		d.wall, d.ran = wall, d.cfg.running()
	}
	d.mu.Unlock()
	moved := off.Abs() >= clockJump
	if off == 0 && d.compared {
		return nil
	}
	err := swapTx(ctx, d.s.pool, func(tx pgx.Tx) error {
		if err := d.s.q.WithTx(tx).SaveOutpostClock(ctx, gen.SaveOutpostClockParams{Fix: fix, At: pgtype.Timestamptz{Time: at, Valid: true}}); err != nil {
			return err
		}
		if moved {
			if err := moveTimes(ctx, tx, since.Add(-clockJump), off); err != nil {
				return err
			}
		}
		return notLater(ctx, tx, at)
	})
	if err != nil {
		d.mu.Lock()
		d.fix, d.since = before, since
		d.mu.Unlock()
		return fmt.Errorf("put the times right: %w", err)
	}
	d.compared, d.noted = true, at
	if moved {
		d.log.InfoContext(ctx, "outpost: the clock was off, and what was watched meanwhile has the right time now", "by", off.Round(time.Second))
	}
	return nil
}

// notLater sets the time of everything that seems to happen in the future to now. It comes
// from a clock that was ahead before the last restart, or from the moment before it is
// noticed that the clock was set, and nothing newer would count until then.
func notLater(ctx context.Context, tx pgx.Tx, now time.Time) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('onscreen.taking_over', 'on', true)`); err != nil {
		return err
	}
	for _, sql := range []string{
		`UPDATE watch_progress SET last_event_at = CASE WHEN last_event_at > $2 THEN $1 ELSE last_event_at END,
		        last_completed_at = CASE WHEN last_completed_at > $2 THEN $1 ELSE last_completed_at END,
		        marked_at = CASE WHEN marked_at > $2 THEN $1 ELSE marked_at END
		 WHERE last_event_at > $2 OR last_completed_at > $2 OR marked_at > $2`,
		`UPDATE watch_events SET occurred_at = $1 WHERE occurred_at > $2`,
		`UPDATE continue_watching_dismissals SET dismissed_at = $1 WHERE dismissed_at > $2`,
		`UPDATE personal_changes SET changed_at = $1 WHERE changed_at > $2`,
	} {
		if _, err := tx.Exec(ctx, sql, now, now.Add(clockSlack)); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `SELECT set_config('onscreen.taking_over', '', true)`)
	return err
}

// moveTimes moves what was noted here since a time, and not sent yet.
func moveTimes(ctx context.Context, tx pgx.Tx, since time.Time, by time.Duration) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('onscreen.taking_over', 'on', true)`); err != nil {
		return err
	}
	for _, sql := range []string{
		`UPDATE watch_progress SET last_event_at = last_event_at + CASE WHEN last_event_at >= $1 THEN $2::interval ELSE '0' END,
		        last_completed_at = last_completed_at + CASE WHEN last_completed_at >= $1 THEN $2::interval ELSE '0' END,
		        marked_at = marked_at + CASE WHEN marked_at >= $1 THEN $2::interval ELSE '0' END
		 WHERE last_event_at >= $1 OR last_completed_at >= $1 OR marked_at >= $1`,
		// After it: the trigger there puts how far somebody is at the time of their events.
		`UPDATE watch_events SET occurred_at = occurred_at + $2::interval WHERE occurred_at >= $1`,
		`UPDATE continue_watching_dismissals SET dismissed_at = dismissed_at + $2::interval WHERE dismissed_at >= $1`,
		`UPDATE personal_changes SET changed_at = changed_at + $2::interval WHERE changed_at >= $1 AND (seq IS NULL OR seq > (SELECT history_sent FROM outpost_box))`,
	} {
		if _, err := tx.Exec(ctx, sql, since, by); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `SELECT set_config('onscreen.taking_over', '', true)`)
	return err
}

func (d *Diary) warn(ctx context.Context, what string, err error) {
	if ctx.Err() == nil {
		d.log.WarnContext(ctx, "outpost: "+what, "err", err)
	}
}

// Run exchanges what is new for as long as the server runs.
func (d *Diary) Run(ctx context.Context) {
	t := time.NewTicker(diaryEvery)
	defer t.Stop()
	for {
		d.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *Diary) tick(ctx context.Context) {
	d.lookAtClock(ctx)
	if !d.cfg.Online(ctx) {
		d.compared, d.wait, d.failed = false, time.Time{}, 0
		return
	}
	if d.want && time.Since(d.wanted) >= wantEvery {
		d.want, d.wanted = false, time.Now()
		d.s.look(everyLink)
	}
	if time.Now().Before(d.wait) {
		return
	}
	if d.compared && time.Since(d.asked) < askEvery {
		fresh, err := d.s.q.AnyNewChanges(ctx)
		if err != nil {
			d.warn(ctx, "look for something new to send", err)
			return
		}
		if !fresh {
			return
		}
	}
	d.asked = time.Now()
	err := d.exchange(ctx)
	switch {
	case err == nil:
		d.failed = 0
	case errors.Is(err, link.ErrNotConnected):
		// Right after a start or a cut, it can seem to be there for a while. Asking
		// costs nothing, and it may be back in a moment.
		d.compared = false
	default:
		d.failed++
		d.wait = time.Now().Add(min(diaryEvery<<min(d.failed, 8), maxWait))
		d.warn(ctx, "exchange with the main server what was watched", err)
	}
}

// ask makes one request, and has a look at the main server's clock.
func (d *Diary) ask(ctx context.Context, p link.Peer, req historyRequest) (historyReply, error) {
	var out historyReply
	start := d.cfg.running()
	ctx, cancel := context.WithTimeout(ctx, askTime)
	defer cancel()
	if _, err := d.s.ask(ctx, p.ID, http.MethodPost, pathHistory, req, &out, 8<<20); err != nil {
		return out, err
	}
	if out.Now.Year() < 2020 {
		return out, errBadData
	}
	return out, d.compare(ctx, out.Now, d.cfg.running()-start)
}

// exchange sends what is new here, and takes over what is new on the main server.
func (d *Diary) exchange(ctx context.Context) error {
	peers, err := d.s.links.Peers(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(peers, func(p link.Peer) bool { return p.Kind == link.KindMain && p.Status == link.StatusActive })
	if i < 0 {
		return nil
	}
	p := peers[i]
	again := time.Since(d.retried) >= retryEvery
	if !d.compared { // before anything is sent
		if _, err := d.ask(ctx, p, historyRequest{}); err != nil {
			return err
		}
		again = true
	}
	if again {
		if err := d.s.q.RetryParkedChanges(ctx); err != nil {
			return err
		}
		d.retried = time.Now()
	}
	home, err := d.s.q.ListOutpostPeople(ctx)
	if err != nil {
		return err
	}
	if len(home) == 0 { // it was connected a moment ago
		return nil
	}
	people := make([]uuid.UUID, len(home))
	for i, h := range home {
		people[i] = h.UserID
	}
	known, err := d.s.q.CountAskedAbout(ctx)
	if err != nil {
		return err
	}
	if known == 0 {
		from := int64(-1)
		in, err := d.ask(ctx, p, historyRequest{After: &from})
		if err != nil {
			return err
		}
		if err := d.s.q.BeginHistory(ctx, gen.BeginHistoryParams{Heard: in.Next, LinkID: p.ID}); err != nil {
			return err
		}
	}
	for more := true; more; {
		if more, err = d.swap(ctx, p, people); err != nil {
			return err
		}
	}
	who, err := d.s.q.ListPeopleToAskAbout(ctx)
	if err != nil {
		return err
	}
	for _, person := range who {
		if err := d.about(ctx, p, people, historyRequest{About: &person}); err != nil {
			return err
		}
		if err := d.s.q.AskedAbout(ctx, person); err != nil {
			return err
		}
	}
	for {
		titles, err := d.s.q.ListTitlesToAskAbout(ctx, gen.ListTitlesToAskAboutParams{LinkID: p.ID, Most: aboutTitles})
		if err != nil || len(titles) == 0 {
			return err
		}
		req := historyRequest{Titles: make([]uuid.UUID, len(titles))}
		here := make([]uuid.UUID, len(titles))
		for i, t := range titles {
			req.Titles[i], here[i] = t.RemoteID, t.ItemID
		}
		if err := d.about(ctx, p, people, req); err != nil {
			return err
		}
		if err := d.s.q.AskedAboutTitles(ctx, here); err != nil {
			return err
		}
	}
}

// thereCalled is what the main server calls a title. One that isn't in the catalog any
// more can still be on the disk.
const thereCalled = `COALESCE((SELECT x.remote_id FROM link_items x JOIN libraries l ON l.id = x.library_id AND l.link_id = $1 WHERE x.item_id = k.title_id),
	(SELECT x.remote_id FROM outpost_titles x WHERE x.item_id = k.title_id))`

// swap sends some of what is new here for some of what is new there, and reports whether
// there is more.
func (d *Diary) swap(ctx context.Context, p link.Peer, people []uuid.UUID) (bool, error) {
	box, err := d.s.q.GetOutpostBox(ctx)
	if err != nil {
		return false, err
	}
	last, err := numberChanges(ctx, d.s.pool)
	if err != nil {
		return false, fmt.Errorf("number what is new: %w", err)
	}
	req := historyRequest{After: &box.HistoryHeard, Repeat: box.HistorySent < box.HistoryRepeat}
	sent := last
	if req.Repeat {
		sent = min(last, box.HistoryRepeat)
	}
	var park []int64 // the numbers of what can't be sent, or isn't taken, for now
	if err := swapTx(ctx, d.s.pool, func(tx pgx.Tx) error {
		cs, err := readChanges(ctx, tx, "", changesSince, thereCalled, p.ID, people, box.HistorySent, maxChanges, sent)
		if err != nil {
			return err
		}
		if n, end := wasAsked(cs); n == maxChanges {
			sent = end.nr
		}
		for _, c := range cs {
			switch {
			case c.unknown:
				park = append(park, c.nr)
			case !c.nothing():
				c.Title = c.theirs
				req.Changes = append(req.Changes, c)
			}
		}
		req.Used, err = usedHere(ctx, tx, people, nil)
		return err
	}); err != nil {
		return false, fmt.Errorf("read what is new: %w", err)
	}
	in, err := d.ask(ctx, p, req)
	if err != nil {
		return false, err
	}
	if in.Again {
		d.log.InfoContext(ctx, "outpost: the main server was restored from a backup, so all that was watched is compared again")
		return true, d.repeat(ctx, p, people, box, in.Next)
	}
	for _, i := range in.Refused {
		if i >= 0 && i < int64(len(req.Changes)) && !req.Changes[i].extra {
			park = append(park, req.Changes[i].nr)
		}
	}
	if slices.ContainsFunc(req.Changes, change.matters) {
		d.want = true
	}
	return sent < last || in.More, d.take(ctx, p, people, in, func(ctx context.Context, tx pgx.Tx) error {
		if err := takeUsed(ctx, tx, p.ID, people, in.Used); err != nil {
			return err
		}
		if err := d.s.q.WithTx(tx).ParkChanges(ctx, park); err != nil {
			return err
		}
		return d.s.q.WithTx(tx).SaveHistoryPlace(ctx, gen.SaveHistoryPlaceParams{Sent: sent, Heard: max(in.Next, box.HistoryHeard)})
	})
}

// repeat has everything sent again that there is, also what isn't noted any more or came
// from the main server: it can have forgotten that too. What was never sent comes after
// it, because of that Trakt and the others haven't heard yet.
func (d *Diary) repeat(ctx context.Context, p link.Peer, people []uuid.UUID, box gen.OutpostBox, heard int64) error {
	return swapTx(ctx, d.s.pool, func(tx pgx.Tx) error {
		if err := onlyNumberer(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE personal_changes SET seq = NULL WHERE seq > $1 OR seq = -1`, box.HistorySent); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			WITH k AS MATERIALIZED (`+allChanges+`)
			INSERT INTO personal_changes AS p (user_id, kind, own_id, title_id, changed_at, seq)
			SELECT k.user_id, k.kind, k.own_id, k.title_id, COALESCE(c.changed_at, v.at), nextval('personal_changes_seq')
			`+changeValues+`
			WHERE COALESCE(c.changed_at, v.at) IS NOT NULL AND $1::uuid IS NOT NULL
			ON CONFLICT (user_id, kind, own_id, title_id) DO UPDATE SET seq = EXCLUDED.seq WHERE p.seq IS NOT NULL`,
			p.ID, people, nil, math.MaxInt32, "", uuid.Nil, uuid.Nil, uuid.Nil); err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRow(ctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM personal_changes_seq`).Scan(&last); err != nil {
			return err
		}
		return d.s.q.WithTx(tx).BeginRepeat(ctx, gen.BeginRepeatParams{Heard: heard, UpTo: last})
	})
}

// matters reports whether something else is to be kept because of it.
func (c change) matters() bool {
	switch c.Kind {
	case kindFavorite, kindRating:
		return false
	case kindProgress: // a mark. When somebody stops playing, there is an event too.
		return c.Marked != nil && c.At.Sub(*c.Marked) < time.Minute
	}
	return true
}

// about asks for all there is about somebody, or about some titles.
func (d *Diary) about(ctx context.Context, p link.Peer, people []uuid.UUID, req historyRequest) error {
	for {
		in, err := d.ask(ctx, p, req)
		if err != nil {
			return err
		}
		if err := d.take(ctx, p, people, in, nil); err != nil {
			return err
		}
		if !in.More || in.To == nil || req.From != nil && *in.To == *req.From {
			return nil
		}
		req.From = in.To
	}
}

// take stores what the main server says. Titles that aren't here are asked about when
// they come.
func (d *Diary) take(ctx context.Context, p link.Peer, people []uuid.UUID, in historyReply, also func(ctx context.Context, tx pgx.Tx) error) error {
	cs := cleanChanges(in.Changes, d.Now())
	var titles []uuid.UUID
	for _, c := range cs {
		if c.Title != uuid.Nil {
			titles = append(titles, c.Title)
		}
	}
	rows, err := d.s.q.ListTitlesHere(ctx, gen.ListTitlesHereParams{LinkID: p.ID, Ids: titles})
	if err != nil {
		return err
	}
	here := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, r := range rows {
		here[r.RemoteID] = r.ItemID
	}
	cs = slices.DeleteFunc(cs, func(c change) bool {
		_, ok := here[c.Title]
		return !slices.Contains(people, c.Person) || c.Title != uuid.Nil && !ok
	})
	for i := range cs {
		if cs[i].Title != uuid.Nil {
			cs[i].Title = here[cs[i].Title]
		}
	}
	var got taken
	if err := swapTx(ctx, d.s.pool, func(tx pgx.Tx) error {
		var err error
		if got, err = takeOver(ctx, tx, cs, false); err != nil || also == nil {
			return err
		}
		return also(ctx, tx)
	}); err != nil {
		return fmt.Errorf("take over what the main server says: %w", err)
	}
	d.want = d.want || got.matters && also != nil // not when all is new anyway
	return nil
}

var started = time.Now()
