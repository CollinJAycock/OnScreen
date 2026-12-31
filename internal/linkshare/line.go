package linkshare

import (
	"context"
	"io"
	"net/http"
	"slices"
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
	// remember is how many of these count. The best of them does: a line doesn't get
	// faster by chance.
	remember = 5
	// testTime is how long a test lasts at most.
	testTime = 5 * time.Second
	// A test is made when the latest number is older than testAfter and somebody starts to
	// watch something, or else than testIdle. It takes up to 16 MB of the other home's
	// upload. testEvery is how long there is between two of them at least.
	testAfter = 15 * time.Minute
	testIdle  = 24 * time.Hour
	testEvery = 3 * time.Minute
)

// gauge measures one link while something is read over it.
//
// Only what is waited for says how fast it is. A player that has enough takes less than the
// line could give, and what was sent in the meantime is then there at once.
type gauge struct {
	mu      sync.Mutex
	waiting int       // reads that are waiting now
	since   time.Time // since when somebody has been
	waited  time.Duration
	from    time.Time // when this look began
	last    time.Time
	bytes   int64

	rates  []int // kilobits a second, the latest last
	at     time.Time
	tested time.Time
}

func (l *gauge) wait(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.waiting == 0 {
		if now.Sub(l.last) > lookFor/2 { // nobody wanted anything
			l.from, l.bytes, l.waited = now, 0, 0
		}
		l.since = now
	}
	l.waiting++
}

func (l *gauge) got(now time.Time, n int, broken bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.last = now
	l.bytes += int64(n)
	l.waited += now.Sub(l.since)
	l.since = now
	l.waiting--
	took := now.Sub(l.from)
	if !broken && took < lookFor {
		return
	}
	if !broken && l.bytes >= enough && l.waited >= took*9/10 {
		l.note(now, l.bytes, took)
	}
	l.from, l.bytes, l.waited = now, 0, 0
}

func (l *gauge) note(now time.Time, bytes int64, took time.Duration) {
	l.rates = append(l.rates, int(float64(bytes)*8/1000/max(took, time.Millisecond).Seconds()))
	if len(l.rates) > remember {
		l.rates = l.rates[1:]
	}
	l.at = now
}

// finish notes what something of a known size took that was asked for anew, if nothing was
// noted while it came: a fast line is done before there is anything to see.
func (l *gauge) finish(began time.Time, bytes int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now := time.Now(); l.at.Before(began) && bytes >= enough {
		l.note(now, bytes, now.Sub(began))
	}
}

// kbps is how fast the line is, 0 when that isn't known.
func (l *gauge) kbps() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.rates) == 0 {
		return 0
	}
	return slices.Max(l.rates)
}

// reader has everything measured that is read from r.
func (l *gauge) reader(r io.Reader) io.Reader {
	return readerFunc(func(b []byte) (int, error) {
		l.wait(time.Now())
		n, err := r.Read(b)
		l.got(time.Now(), n, err != nil && err != io.EOF) //nolint:errorlint // what a Reader returns
		return n, err
	})
}

// due reports whether it is time for a test, and notes that there is one.
func (l *gauge) due(now time.Time, after time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.at) < after || now.Sub(l.tested) < testEvery {
		return false
	}
	l.tested = now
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
	began := time.Now()
	res, err := p.conn.Do(ctx, link, http.MethodGet, pathSpeed, nil, nil)
	if err != nil {
		return // it isn't connected
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return
	}
	n, _ := io.Copy(io.Discard, io.LimitReader(l.reader(res.Body), speedBytes))
	l.finish(began, n)
	p.log.DebugContext(ctx, "linked servers: measured a link", "link", link, "bytes", n, "kbps", l.kbps())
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
