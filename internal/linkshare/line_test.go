package linkshare

import (
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/transcode"
)

func TestGauge(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	// comes reads n bytes that take so long to come, after a rest.
	comes := func(l *gauge, rest time.Duration, n int, took time.Duration) {
		at = at.Add(rest)
		l.wait(at)
		at = at.Add(took)
		l.got(at, n, false)
	}
	var l gauge
	if l.kbps() != 0 {
		t.Error("nobody has measured it")
	}
	// A slow line: everything is waited for. 250 KB in 100 ms are 20 Mbit/s.
	for range 30 {
		comes(&l, 0, 250_000, 100*time.Millisecond)
	}
	if got := l.kbps(); got < 19_000 || got > 21_000 {
		t.Errorf("a line of 20 Mbit/s: %d", got)
	}
	// A player that has enough takes 8 Mbit/s, which is there at once. That says nothing.
	for range 100 {
		comes(&l, 249*time.Millisecond, 250_000, time.Millisecond)
	}
	if got := l.kbps(); got < 19_000 || got > 21_000 {
		t.Errorf("after a film that needs less: %d", got)
	}
	// Two who wait at the same time share it.
	for range 60 {
		l.wait(at)
		l.wait(at)
		at = at.Add(100 * time.Millisecond)
		l.got(at, 125_000, false)
		l.got(at, 125_000, false)
	}
	if got := l.kbps(); got < 19_000 || got > 21_000 {
		t.Errorf("two at once: %d", got)
	}
	// It breaks: the time until it is back isn't slowness.
	before := l.kbps()
	l.wait(at)
	at = at.Add(30 * time.Second)
	l.got(at, 200_000, true)
	if l.kbps() != before || len(l.rates) != remember {
		t.Errorf("after an interruption: %d", l.kbps())
	}
	// In the evening it gets slower, and stays so.
	for range 80 {
		comes(&l, 0, 62_500, 100*time.Millisecond)
	}
	if got := l.kbps(); got < 4_500 || got > 5_500 {
		t.Errorf("a line that is slower now: %d", got)
	}
	// One slow moment isn't enough for that.
	for range 60 {
		comes(&l, 0, 250_000, 100*time.Millisecond)
	}
	for range 12 {
		comes(&l, 0, 62_500, 100*time.Millisecond)
	}
	if got := l.kbps(); got < 19_000 {
		t.Errorf("after a slow moment: %d", got)
	}
	if l.due(at, testAfter) || l.due(at.Add(time.Hour), testIdle) || !l.due(at.Add(time.Hour), testAfter) || l.due(at.Add(time.Hour+time.Minute), testAfter) {
		t.Error("a test is made when the last number is old, and not all the time")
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
	if b, err := io.ReadAll(l.reader(strings.NewReader("a film"))); err != nil || string(b) != "a film" || l.waiting != 0 {
		t.Errorf("%q, %v, %d still waiting", b, err, l.waiting)
	}
}
