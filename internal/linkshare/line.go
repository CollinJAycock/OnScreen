package linkshare

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
)

// How fast things come over a link. A film that needs more than that would stop again and
// again, so it has to be converted where it is (Converter).

const (
	// lookFor is how long a line is watched at a time, at least.
	lookFor = time.Second
	// enough is how much has to come in that time to say anything.
	enough = 128 << 10
	// remember is how many of these count.
	remember = 5
	// testTime is how long a step of a test lasts at most, and testStep how long one has to
	// take to say how fast the line is.
	testTime = 5 * time.Second
	testStep = 700 * time.Millisecond
	// A test is made when the latest number is older than testAfter and somebody starts to
	// watch something, or else than testIdle. It takes up to 16 MB of the other home's
	// upload. testEvery is how long there is between two of them at least.
	testAfter = 15 * time.Minute
	testIdle  = 24 * time.Hour
	testEvery = 3 * time.Minute
)

// gauge measures one link while something is read over it.
//
// It takes one look after another. A look begins with a read that has to wait: then nothing
// has piled up here, and all that comes from there on came in that time. Without that, what
// was sent while a player rested would count as having come in no time. And a look says
// something only if somebody was waiting nearly all of it: a player that has enough takes
// less than the line could give.
type gauge struct {
	mu      sync.Mutex
	waiting int       // reads that are waiting now
	since   time.Time // since when somebody has been
	on      bool      // a look is under way
	look    int       // which one
	from    time.Time // when it began
	waited  time.Duration
	bytes   int64

	rates  []int // kilobits a second, the latest last
	at     time.Time
	tested time.Time
}

// reading is one film, or a piece of one, that is read over a link.
type reading struct {
	g     *gauge
	began time.Time // of the read that is waiting
	look  int       // the look that what it reads counts in
}

// blocks is how long a read takes that had to wait.
const blocks = 2 * time.Millisecond

func (r *reading) wait(now time.Time) {
	g := r.g
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.waiting == 0 {
		g.since = now
	}
	g.waiting++
	r.began = now
}

func (r *reading) got(now time.Time, n int, broken bool) {
	g := r.g
	g.mu.Lock()
	defer g.mu.Unlock()
	g.waited += now.Sub(g.since)
	g.since = now
	g.waiting--
	if broken {
		g.on = false
		return
	}
	blocked := now.Sub(r.began) >= blocks
	switch {
	case !g.on && !blocked:
		return
	case !g.on:
		g.on, g.look, g.from, g.waited, g.bytes = true, g.look+1, r.began, now.Sub(r.began), 0
	}
	if blocked {
		r.look = g.look
	}
	if r.look != g.look {
		return // it may have been here before
	}
	g.bytes += int64(n)
	took := now.Sub(g.from)
	if took < lookFor {
		return
	}
	if g.bytes >= enough && g.waited >= took*9/10 {
		g.note(now, g.bytes, took)
	}
	g.on = false
}

func (g *gauge) note(now time.Time, bytes int64, took time.Duration) {
	g.rates = append(g.rates, rateOf(bytes, took))
	if len(g.rates) > remember {
		g.rates = g.rates[1:]
	}
	g.at = now
}

func rateOf(bytes int64, took time.Duration) int {
	return int(float64(bytes) * 8 / 1000 / max(took, time.Millisecond).Seconds())
}

// test notes what a test found.
func (g *gauge) test(bytes int64, took time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// What was known is old, or there was nothing: this counts by itself.
	g.rates = nil
	g.note(time.Now(), bytes, took)
}

// piece notes that something small came faster than the line is known to be. That it came
// slower says nothing: a connection takes a moment to get up to speed, and whoever gets it
// may be slow.
func (g *gauge) piece(began time.Time, bytes int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if took := now.Sub(began); g.at.Before(began) && bytes >= enough && rateOf(bytes, took) > g.best() {
		g.note(now, bytes, took)
	}
}

// kbps is how fast the line is, 0 when that isn't known.
func (g *gauge) kbps() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.best()
}

// best is the second highest of the latest numbers. A line doesn't get faster by chance, but
// one of them can be wrong.
func (g *gauge) best() int {
	switch n := len(g.rates); n {
	case 0:
		return 0
	case 1:
		return g.rates[0]
	default:
		return slices.Sorted(slices.Values(g.rates))[n-2]
	}
}

// reader has everything measured that is read from r.
func (r *reading) reader(from io.Reader) io.Reader {
	return readerFunc(func(b []byte) (int, error) {
		r.wait(time.Now())
		n, err := from.Read(b)
		r.got(time.Now(), n, err != nil && err != io.EOF) //nolint:errorlint // what a Reader returns
		return n, err
	})
}

// due reports whether it is time for a test, and notes that there is one.
func (g *gauge) due(now time.Time, after time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if now.Sub(g.at) < after || now.Sub(g.tested) < testEvery {
		return false
	}
	g.tested = now
	return true
}

// line returns what is known about a link.
func (p *Player) line(link uuid.UUID) *gauge {
	p.mu.Lock()
	defer p.mu.Unlock()
	l := p.lines[link]
	if l == nil {
		l = &gauge{}
		p.lines[link] = l
	}
	return l
}

// Reached measures a link that has just answered, once a day.
func (p *Player) Reached(ctx context.Context, link uuid.UUID) { p.measure(ctx, link, testIdle) }

// measure finds out how fast a link is, unless that was known so long ago. It takes a few
// seconds, and nothing is done while somebody is watching.
func (p *Player) measure(ctx context.Context, link uuid.UUID, after time.Duration) {
	l := p.line(link)
	if p.Busy() || !l.due(time.Now(), after) {
		return
	}
	p.read() // an outpost that is copying waits
	select {
	case <-time.After(p.pause):
	case <-ctx.Done():
		return
	}
	if p.watched() {
		return // that says how fast it is
	}
	ctx, cancel := context.WithTimeout(ctx, 2*testTime)
	defer cancel()
	// In steps, so that there is never much on its way: somebody may begin to watch. Each
	// is as large as the one before says takes a moment, and one that does is enough.
	var n int64
	var took time.Duration
	for size, spent := int64(firstPiece), int64(0); took < testStep && spent < speedBytes; {
		began := time.Now()
		res, err := p.conn.Do(ctx, link, http.MethodGet, pathSpeed+"?bytes="+strconv.FormatInt(size, 10), nil, nil)
		if err != nil {
			return // it isn't connected
		}
		n, err = io.Copy(io.Discard, io.LimitReader(res.Body, size))
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK || err != nil || n < size {
			return
		}
		took = time.Since(began)
		spent += n
		size = min(max(int64(float64(n)/took.Seconds()*pieceTime.Seconds()), firstPiece), n*8, max(speedBytes-spent, firstPiece))
		if p.watched() {
			return
		}
	}
	l.test(n, took)
	p.log.DebugContext(ctx, "linked servers: measured a link", "link", link, "kbps", l.kbps())
}

// watched reports whether somebody is getting a film over a link.
func (p *Player) watched() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, u := range p.uses {
		if time.Since(u.last) < playingFor {
			return true
		}
	}
	return false
}

// use is what somebody is getting right now.
type use struct {
	link   uuid.UUID
	viewer uuid.UUID
	kbps   int
	last   time.Time
}

// using notes that a film is being read, or what is made of it.
func (p *Player) using(what string, u use) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = time.Now()
	u.last = p.last
	p.uses[what] = u
	for k, u := range p.uses {
		if time.Since(u.last) > playingFor {
			delete(p.uses, k)
		}
	}
}

// Room is how many kilobits a second a film may take for this viewer: what the line gives,
// without what others are watching over it. known is false when nobody has measured it yet.
func (p *Player) Room(link, viewer uuid.UUID) (kbps int, known bool) {
	all := p.line(link).kbps()
	if all == 0 {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	left := all
	for _, u := range p.uses {
		if u.link == link && u.viewer != viewer && time.Since(u.last) < playingFor {
			left -= u.kbps
		}
	}
	return max(left, all/4), true // a second one has to be possible
}
