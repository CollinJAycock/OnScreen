package linkshare

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/transcode"
)

func ptr[T any](v T) *T { return &v }

// shop has titles by a letter, with one version each.
type shop struct {
	ids    map[string]uuid.UUID
	titles map[uuid.UUID]candidate
}

func newShop(sizes map[string]int64) shop {
	s := shop{map[string]uuid.UUID{}, map[uuid.UUID]candidate{}}
	for name, size := range sizes {
		id := uuid.New()
		s.ids[name] = id
		s.titles[id] = candidate{id, []version{{files: []media.File{{ID: uuid.New(), MediaItemID: id, FileSize: size}}, size: size}}}
	}
	return s
}

// list reads "a b* c": titles, with a star for what is pinned.
func (s shop) list(names string) []want {
	var out []want
	for _, n := range strings.Fields(names) {
		w := want{s.ids[strings.TrimSuffix(n, "*")], WhyWatchlist}
		if strings.HasSuffix(n, "*") {
			w.why = WhyPinned
		}
		out = append(out, w)
	}
	return out
}

func (s shop) names(p planned) (keep, left string) {
	name := func(id uuid.UUID) string {
		for n, i := range s.ids {
			if i == id {
				return n
			}
		}
		return "?"
	}
	var a, b []string
	for _, c := range p.keep {
		a = append(a, name(c.item))
	}
	for _, l := range p.left {
		b = append(b, name(l.item)+":"+l.reason)
	}
	return strings.Join(a, " "), strings.Join(b, " ")
}

func TestDecide_TakesTurns(t *testing.T) {
	s := newShop(map[string]int64{"a": 10, "b": 10, "c": 10, "d": 10, "e": 10, "x": 10, "y": 10, "big": 60, "huge": 200})
	for _, c := range []struct {
		what       string
		lists      []string
		room       int64
		keep, left string
	}{
		{"everybody's first, then everybody's second", []string{"a b c", "x y"}, 100, "a x b y c", ""},
		{"a long list doesn't crowd out a short one", []string{"a b c d e", "x"}, 40, "a x b c", "d:no_room e:no_room"},
		{"one title on two lists is kept once", []string{"a b", "a x"}, 100, "a b x", ""},
		{"what is pinned comes first", []string{"a b", "x y*"}, 40, "y a x b", ""},
		{"more than a quarter only if it is pinned", []string{"big a", "x"}, 100, "x a", "big:too_big"},
		{"pinned, it may be big", []string{"big* a", "x"}, 100, "big a x", ""},
		{"a pin that doesn't fit leaves the room to others", []string{"huge* a", "x"}, 100, "a x", "huge:no_room"},
		{"no room at all", []string{"a", "x"}, 0, "", "a:too_big x:too_big"},
		{"nobody wants anything", nil, 100, "", ""},
	} {
		var lists [][]want
		for _, l := range c.lists {
			lists = append(lists, s.list(l))
		}
		keep, left := s.names(decide(lists, s.titles, nil, func(media.File) bool { return true }, nil, c.room))
		if keep != c.keep || left != c.left {
			t.Errorf("%s:\n got  %q left %q\n want %q left %q", c.what, keep, left, c.keep, c.left)
		}
	}
}

func film(codec, hdr string, w, h int, size int64) media.File {
	f := media.File{ID: uuid.New(), VideoCodec: &codec, AudioCodec: ptr("aac"), Container: ptr("mkv"), ResolutionW: &w, ResolutionH: &h, FileSize: size}
	if hdr != "" {
		f.HDRType, f.VideoBitDepth = &hdr, ptr(10)
	}
	return f
}

// Of several versions, the best one that the TVs of this home can play is kept.
func TestPick_VersionForTheTVs(t *testing.T) {
	uhd, hd, old := film("hevc", "hdr10", 3840, 2160, 60), film("h264", "", 1920, 1080, 12), film("mpeg2video", "", 720, 576, 4)
	c := candidate{uuid.New(), versionsOf([]media.File{uhd, hd, old})}
	bedroom := transcode.ParseCapabilities("videoDecoder=h264,audioDecoder=aac,protocols=mkv,maxWidth=1920,maxHeight=1080")
	living := transcode.ParseCapabilities("videoDecoder=h264:h265,audioDecoder=aac,protocols=mkv,maxWidth=3840,maxHeight=2160,maxbitdepth=10,hdr=1")
	slow := Speed{HD: 2, UHD: 0.3, At: time.Now()}.Converts
	fast := Speed{HD: 20, UHD: 8, At: time.Now()}.Converts
	for _, tc := range []struct {
		what     string
		devices  []transcode.ClientCapabilities
		converts func(media.File) bool
		has      *media.File
		most     int64
		want     media.File
	}{
		{"no TV known yet: the best", nil, slow, nil, 0, uhd},
		{"a TV that takes 4K", []transcode.ClientCapabilities{living}, slow, nil, 0, uhd},
		{"and one that doesn't: the one that both can play", []transcode.ClientCapabilities{living, bedroom}, slow, nil, 0, hd},
		{"a box that converts fast enough keeps the best", []transcode.ClientCapabilities{living, bedroom}, fast, nil, 0, uhd},
		{"what is there stays when it's as good", []transcode.ClientCapabilities{living, bedroom}, fast, &hd, 0, hd},
		{"but not when a TV can't play it", []transcode.ClientCapabilities{bedroom}, slow, &uhd, 0, hd},
		{"the best that isn't too big", []transcode.ClientCapabilities{living}, slow, nil, 20, hd},
	} {
		has := map[uuid.UUID]bool{}
		if tc.has != nil {
			has[tc.has.ID] = true
		}
		v, ok := c.pick(tc.devices, tc.converts, has, tc.most)
		if !ok || v.files[0].ID != tc.want.ID {
			t.Errorf("%s: %v of %d", tc.what, ok, v.size)
		}
	}
	if _, ok := c.pick(nil, slow, nil, 1); ok {
		t.Error("a version was picked that is too big")
	}
}

// A film in two parts is one version.
func TestVersionsOf_Parts(t *testing.T) {
	item := uuid.New()
	part := func(n int) media.File {
		f := film("h264", "", 1280, 720, 5)
		f.MediaItemID, f.PartIndex, f.FilePath = item, &n, fmt.Sprintf("link://x/%d", n)
		return f
	}
	other := film("h264", "", 640, 480, 3)
	got := versionsOf([]media.File{part(2), part(1), other})
	if len(got) != 2 || len(got[0].files) != 2 || *got[0].files[0].PartIndex != 1 || got[0].size != 10 || got[1].size != 3 {
		t.Errorf("%+v", got)
	}
}

func TestSpeed_Converts(t *testing.T) {
	box := Speed{HD: 2, UHD: 0.4, At: time.Now()}
	fifty := film("h264", "", 1920, 1080, 1)
	fifty.FrameRate = ptr(50.0)
	for _, c := range []struct {
		what string
		s    Speed
		f    media.File
		want bool
	}{
		{"1080p", box, film("hevc", "", 1920, 1080, 1), true},
		{"1080p with twice the pictures", box, fifty, false},
		{"1080p with HDR", box, film("hevc", "hdr10", 1920, 1080, 1), false},
		{"4K", box, film("hevc", "", 3840, 2160, 1), false},
		{"not measured yet", Speed{}, film("hevc", "hdr10", 3840, 2160, 1), true},
		{"it can't at all", Speed{At: time.Now()}, film("hevc", "", 1280, 720, 1), false},
	} {
		if got := c.s.Converts(c.f); got != c.want {
			t.Errorf("%s: %v", c.what, got)
		}
	}
}

func TestWithin24(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 12, 30, h, m, 0, 0, time.Local) }
	night := []*int16{ptr(int16(23 * 60)), ptr(int16(6 * 60))}
	day := []*int16{ptr(int16(9 * 60)), ptr(int16(17 * 60))}
	for _, c := range []struct {
		hours []*int16
		now   time.Time
		want  bool
	}{
		{night, at(23, 0), true}, {night, at(3, 0), true}, {night, at(6, 0), false}, {night, at(12, 0), false},
		{day, at(9, 0), true}, {day, at(16, 59), true}, {day, at(17, 0), false}, {day, at(3, 0), false},
		{[]*int16{nil, nil}, at(3, 0), true}, {[]*int16{day[0], day[0]}, at(3, 0), true},
	} {
		if got := within24(c.hours[0], c.hours[1], c.now); got != c.want {
			t.Errorf("%v at %s: %v", c.hours, c.now.Format("15:04"), got)
		}
	}
}

// After 60 days without its main server an outpost stops playing, also when its clock
// is wrong.
func TestKeeper_Locks(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	for _, c := range []struct {
		what    string
		days    int32
		contact time.Duration // ago
		away    time.Duration
		online  bool
		want    bool
	}{
		{"a week", 60, 7 * day, 7 * day, false, false},
		{"61 days", 60, 61 * day, 0, false, true},
		{"61 days, and it's back", 60, 61 * day, 0, true, false},
		{"the clock starts in the past, but it has been running for that long", 60, -900 * day, 61 * day, false, true},
		{"the clock starts in the past", 60, -900 * day, 7 * day, false, false},
		{"the admin turned it off", 0, 900 * day, 900 * day, false, false},
		{"the admin allows a week", 7, 8 * day, 8 * day, false, true},
	} {
		k := &Keeper{cfg: KeeperConfig{now: func() time.Time { return now }}, away: c.away, online: c.online}
		k.box.LockDays, k.box.ContactAt = c.days, pgtype.Timestamptz{Time: now.Add(-c.contact), Valid: true}
		if got := k.Locked(); got != c.want {
			t.Errorf("%s: %v", c.what, got)
		}
	}
	if (&Keeper{cfg: KeeperConfig{now: time.Now}, box: (&Keeper{}).box}).Locked() {
		t.Error("one that never had a main server is locked")
	}
}

func TestExtOf(t *testing.T) {
	for path, want := range map[string]string{"/films/Heat (1995).MKV": "mkv", "/films/a.b/c": "bin", "x.m2ts": "m2ts", "x.ünï": "bin", `x."; rm`: "bin", "": "bin"} {
		if got := extOf(path); got != want {
			t.Errorf("%q: %q", path, got)
		}
	}
	for name, ok := range map[string]bool{"index.vtt": true, "sprite_001.jpg": true, "chapter_000.jpg": true, "../index.vtt": false, "sprite_1.jpg": false, "index.vtt\n": false} {
		if thumbName.MatchString(name) != ok {
			t.Errorf("%q", name)
		}
	}
}

func TestLocalIDs_OfSubtitles(t *testing.T) {
	var a, b link.Fingerprint
	b[0] = 1
	id := uuid.New()
	if localID(a, "subtitle", id) == localID(b, "subtitle", id) || localID(a, "subtitle", id) == localID(a, "file", id) {
		t.Error("two different things have one id")
	}
	if !slices.Equal([]string{"x"}, first([]string{"x", "y"}, 1)) {
		t.Error("first")
	}
}
