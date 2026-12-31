package linkshare

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/http2"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/transcode"
)

func TestGauge(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	// comes reads n bytes that take so long to come, after a rest.
	comes := func(r *reading, rest time.Duration, n int, took time.Duration) {
		at = at.Add(rest)
		r.wait(at)
		at = at.Add(took)
		r.got(at, n, false)
	}
	var l gauge
	one := &reading{g: &l}
	about := func(what string, want int) {
		t.Helper()
		if got := l.kbps(); got < want*9/10 || got > want*11/10 {
			t.Errorf("%s: %d, want about %d", what, got, want)
		}
	}
	if l.kbps() != 0 {
		t.Error("nobody has measured it")
	}
	// A slow line: everything is waited for. 250 KB in 100 ms are 20 Mbit/s.
	for range 40 {
		comes(one, 0, 250_000, 100*time.Millisecond)
	}
	about("a line of 20 Mbit/s", 20_000)
	// A player that has enough takes 8 Mbit/s, which is there at once. That says nothing.
	for range 100 {
		comes(one, 249*time.Millisecond, 250_000, time.Microsecond)
	}
	about("after a film that needs less", 20_000)
	// It rests, and what came meanwhile is there when it goes on. That didn't come in no time.
	for range 20 {
		comes(one, 6*time.Second, 4_000_000, time.Microsecond)
		for range 11 {
			comes(one, 0, 250_000, 100*time.Millisecond)
		}
	}
	about("after rests", 20_000)
	// Somebody else has something piled up while this one waits.
	two := &reading{g: &l}
	for range 20 {
		comes(one, 0, 250_000, 100*time.Millisecond)
		comes(two, 0, 3_000_000, time.Microsecond)
	}
	about("beside somebody with a full buffer", 20_000)
	// Two who wait at the same time share it.
	for range 60 {
		one.wait(at)
		two.wait(at)
		at = at.Add(100 * time.Millisecond)
		one.got(at, 125_000, false)
		two.got(at, 125_000, false)
	}
	about("two at once", 20_000)
	// It breaks: the time until it is back isn't slowness.
	one.wait(at)
	at = at.Add(30 * time.Second)
	one.got(at, 200_000, true)
	about("after an interruption", 20_000)
	// In the evening it gets slower, and stays so.
	for range 80 {
		comes(one, 0, 62_500, 100*time.Millisecond)
	}
	about("a line that is slower now", 5_000)
	// One slow moment isn't enough for that, and neither is one number that is wrong.
	for range 70 {
		comes(one, 0, 250_000, 100*time.Millisecond)
	}
	for range 12 {
		comes(one, 0, 62_500, 100*time.Millisecond)
	}
	about("after a slow moment", 20_000)
	l.note(at, 100_000_000, time.Second)
	about("after a wrong number", 20_000)
	if l.due(at, testAfter) || l.due(at.Add(time.Hour), testIdle) || !l.due(at.Add(time.Hour), testAfter) || l.due(at.Add(time.Hour+time.Minute), testAfter) {
		t.Error("a test is made when the last number is old, and not all the time")
	}
}

// Small pieces can show that a line is faster than it was, and not that it is slower: a
// connection needs a moment, and whoever gets them may be slow.
func TestGauge_SmallPieces(t *testing.T) {
	l := gauge{rates: []int{100_000, 100_000}}
	second := func() time.Time { // one after the other
		l.at = time.Time{}
		return time.Now().Add(-time.Second)
	}
	for range 10 {
		l.piece(second(), 1_000_000, time.Second)
	}
	if l.kbps() != 100_000 {
		t.Errorf("a line of 100 Mbit/s counts as %d", l.kbps())
	}
	for range 3 {
		l.piece(second(), 25_000_000, 100*time.Millisecond) // most of the time went to the viewer
	}
	if l.kbps() != 100_000 {
		t.Errorf("a slow viewer: %d", l.kbps())
	}
	for range 2 {
		l.piece(second(), 25_000_000, time.Second)
	}
	if got := l.kbps(); got < 180_000 {
		t.Errorf("a line that has got faster: %d", got)
	}
}

func TestPlayer_Room(t *testing.T) {
	p := NewPlayer(nil, nil, nil, nil)
	link, other, anna, ben := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if _, known := p.Room(link, anna); known {
		t.Error("nothing is known about it")
	}
	p.line(link).rates = []int{20_000}
	p.using("a film", use{link: link, viewer: anna, kbps: 8000})
	p.using("elsewhere", use{link: other, viewer: ben, kbps: 5000})
	if got, _ := p.Room(link, anna); got != 20_000 {
		t.Errorf("for the one who is watching: %d", got)
	}
	if got, _ := p.Room(link, ben); got != 12_000 {
		t.Errorf("for a second one: %d", got)
	}
	p.using("another", use{link: link, viewer: uuid.New(), kbps: 11_000})
	if got, _ := p.Room(link, ben); got != 5_000 {
		t.Errorf("for a third one, when it is full: %d", got)
	}
}

// What another server says is in its playlist goes to people's players. An address in it
// would have them ask somebody else.
func TestCleanPlaylist(t *testing.T) {
	good := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4.004000,\nseg00000.m4s\n#EXTINF:4,\nseg00001.m4s\n#EXT-X-ENDLIST\n"
	if got, err := cleanPlaylist([]byte(good)); err != nil || string(got) != good {
		t.Errorf("one of ffmpeg's: %v\n%s", err, got)
	}
	bad := []string{
		"http://10.0.0.1/admin.ts", "//evil.example/seg00000.ts", "../../../../etc/passwd.ts", "seg00000.ts?x=1", "SEG00000.TS",
		`#EXT-X-KEY:METHOD=AES-128,URI="http://evil.example/key"`, `#EXT-X-MAP:URI="http://evil.example/init.mp4"`, `#EXT-X-MEDIA:TYPE=AUDIO,URI="x"`,
		"#EXT-X-STREAM-INF:BANDWIDTH=1", "#EXTINF:4,<script>", "<script>alert(1)</script>",
	}
	got, err := cleanPlaylist([]byte("#EXTM3U\r\n" + strings.Join(bad, "\r\n") + "\r\nseg00000.ts\r\n"))
	if err != nil || string(got) != "#EXTM3U\nseg00000.ts\n" {
		t.Errorf("a hostile one: %v\n%s", err, got)
	}
	if _, err := cleanPlaylist([]byte("<html>")); !errors.Is(err, errBadData) {
		t.Errorf("a web page: %v", err)
	}
}

func TestConvertAsk(t *testing.T) {
	ok := func() convertAsk {
		return convertAsk{Name: "0f9c-r720p-i2", Films: []uuid.UUID{uuid.New()}, Start: 60, Width: 1280, Height: 720, Kbps: 4000, Audio: "aac", Channels: 2, AudioStream: -1,
			Limits: &transcode.OutputLimits{H264Profile: "main", H264Level: 41}, Burn: &transcode.SubtitleBurn{StreamIndex: 3, OffsetMS: -500}}
	}
	if a := ok(); a.check() != nil {
		t.Error("a job as it should be")
	}
	for what, change := range map[string]func(a *convertAsk){
		"a path as its name":     func(a *convertAsk) { a.Name = "../../x" },
		"no name":                func(a *convertAsk) { a.Name = "" },
		"no film":                func(a *convertAsk) { a.Films = nil },
		"very many films":        func(a *convertAsk) { a.Films = make([]uuid.UUID, 21) },
		"before the beginning":   func(a *convertAsk) { a.Start = -1 },
		"no time at all":         func(a *convertAsk) { a.Start = math.NaN() },
		"a shift without end":    func(a *convertAsk) { a.Shift = math.Inf(1) },
		"an enormous picture":    func(a *convertAsk) { a.Width = 100_000 },
		"no picture":             func(a *convertAsk) { a.Height = 0 },
		"no bitrate":             func(a *convertAsk) { a.Kbps = 0 },
		"another program":        func(a *convertAsk) { a.Audio = "aac -i /etc/passwd" },
		"a stream below none":    func(a *convertAsk) { a.AudioStream = -2 },
		"faster than the server": func(a *convertAsk) { a.Rate = 100 },
		"a profile to inject":    func(a *convertAsk) { a.Limits.H264Profile = "main,scale=1:1" },
		"a level out of range":   func(a *convertAsk) { a.Limits.AV1Level = -5 },
		"a canvas out of range":  func(a *convertAsk) { a.Burn.CanvasWidth = 1 << 30 },
		"subtitles years later":  func(a *convertAsk) { a.Burn.OffsetMS = 1 << 60 },
	} {
		a := ok()
		if change(&a); a.check() == nil {
			t.Errorf("%s goes through", what)
		}
	}
}

func TestGauge_Reader(t *testing.T) {
	var l gauge
	if b, err := io.ReadAll((&reading{g: &l}).reader(strings.NewReader("a film"))); err != nil || string(b) != "a film" || l.waiting != 0 {
		t.Errorf("%q, %v, %d still waiting", b, err, l.waiting)
	}
}

// slowConn lets so many bytes a second out.
type slowConn struct {
	net.Conn
	perSecond int
	mu        sync.Mutex
	free      time.Time
}

func (c *slowConn) Write(b []byte) (n int, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(b) > 0 {
		k := min(len(b), 16<<10)
		now := time.Now()
		if c.free.Before(now) {
			c.free = now
		}
		time.Sleep(time.Until(c.free))
		c.free = c.free.Add(time.Duration(float64(k) / float64(c.perSecond) * float64(time.Second)))
		m, err := c.Conn.Write(b[:k])
		n += m
		if err != nil {
			return n, err
		}
		b = b[k:]
	}
	return n, nil
}

type h2 struct {
	cc    *http2.ClientConn
	delay time.Duration // a round trip
}

func (h h2) Do(ctx context.Context, _ uuid.UUID, method, path string, header http.Header, body io.Reader) (*http.Response, error) {
	time.Sleep(h.delay)
	req, err := http.NewRequestWithContext(ctx, method, "https://link"+path, body)
	if err != nil {
		return nil, err
	}
	if header != nil {
		req.Header = header
	}
	return h.cc.RoundTrip(req)
}

// overALine is a player whose films come over a real HTTP/2 connection of so many Mbit/s.
func overALine(t *testing.T, mbit int, delay time.Duration) (*Player, uuid.UUID, string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	film := bytes.Repeat([]byte("\x1aE\xdf\xa3 film "), 60<<20/9)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		(&http2.Server{}).ServeConn(&slowConn{Conn: c, perSecond: mbit * 1_000_000 / 8}, &http2.ServeConnOpts{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"x"`)
			http.ServeContent(w, r, "", time.Unix(1, 0), bytes.NewReader(film))
		})})
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cc, err := (&http2.Transport{DisableCompression: true, AllowHTTP: true}).NewClientConn(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = ln.Close() })
	p := NewPlayer(h2{cc, delay}, nil, nil, slog.New(slog.DiscardHandler))
	link := uuid.New()
	return p, link, "link://" + link.String() + "/" + uuid.NewString()
}

// A browser fills its buffer, takes nothing for some seconds, and goes on. What piled up
// meanwhile didn't come in no time.
func TestLine_NotTooHigh(t *testing.T) {
	t.Parallel()
	p, link, key := overALine(t, 20, 0)
	f, err := p.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for i := range 4 {
		if i > 0 {
			time.Sleep(1500 * time.Millisecond)
		}
		if _, err := io.CopyN(io.Discard, f, 5<<20); err != nil {
			t.Fatal(err)
		}
	}
	if got := p.line(link).kbps(); got < 14_000 || got > 23_000 {
		t.Errorf("20 Mbit/s count as %d: %v", got, p.line(link).rates)
	}
}

// The line was slow for some seconds and is as before again, with a round trip of 60 ms.
func TestLine_NotStuckLow(t *testing.T) {
	t.Parallel()
	p, link, key := overALine(t, 50, 60*time.Millisecond)
	l := p.line(link)
	l.rates, l.at = []int{1500, 1500, 1500, 1500, 1500}, time.Now()
	f, err := p.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := io.CopyN(io.Discard, f, 40<<20); err != nil {
		t.Fatal(err)
	}
	if l.kbps() < 30_000 {
		t.Errorf("50 Mbit/s count as %d: %v", l.kbps(), l.rates)
	}
}

// An ordinary film costs nothing more than before.
func TestConverter_OwnFilms(t *testing.T) {
	c := NewConverter(nil, NewPlayer(nil, nil, []byte("a secret"), nil), nil, nil)
	if key, ok := c.Original(t.Context(), media.File{ID: uuid.New(), FilePath: "/media/own.mkv"}); ok { // and no database is asked
		t.Errorf("it is on a linked server: %s", key)
	}
}
