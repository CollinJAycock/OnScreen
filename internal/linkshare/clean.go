package linkshare

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// Everything in an item came from someone else's server. clean puts it within
// the limits this server's own scanner keeps to, or drops it: text is valid
// UTF-8 without control or text-direction characters, names that end up in
// ffmpeg arguments or comparisons are plain tokens, numbers are in range,
// enumerations are known. It reports false when what's left isn't a title.
func (it *item) clean(kind byte, libraryType string, now time.Time) bool {
	want := itemTypes[kind]
	if it.Type != want || !slices.Contains(libraryTypes[libraryType], want) || it.ID == uuid.Nil {
		return false
	}
	if it.Parent == nil {
		it.ParentType = ""
	} else if it.ParentType == "" {
		return false
	}
	if !slices.Contains(parentTypes[it.Type], it.ParentType) {
		return false
	}
	if it.Title = line(it.Title, 500); it.Title == "" {
		return false
	}
	if it.SortTitle = line(it.SortTitle, 500); it.SortTitle == "" {
		it.SortTitle = it.Title
	}
	it.OriginalTitle, it.Tagline = line(it.OriginalTitle, 500), line(it.Tagline, 1000)
	it.Summary = text(it.Summary, 20_000)
	it.Lyrics, it.SyncedLyric = text(it.Lyrics, 100_000), text(it.SyncedLyric, 200_000)
	it.ContentRating = line(it.ContentRating, 16)
	it.Genres, it.Tags = list(it.Genres, 50, 100), list(it.Tags, 100, 100)
	it.Kind, it.ReleaseType = token(it.Kind), token(it.ReleaseType)
	if !imdbID.MatchString(it.IMDB) {
		it.IMDB = ""
	}
	if _, err := time.Parse(time.DateOnly, it.Released); err != nil || it.Released < "1000" {
		it.Released = ""
	}
	it.Rating, it.Audience = within(it.Rating, 0, 10), within(it.Audience, 0, 10)
	for _, n := range []*int32{&it.Year, &it.FirstYear} {
		if *n < 1000 || *n > 9999 {
			*n = 0
		}
	}
	for _, n := range []*int32{&it.TMDB, &it.TVDB, &it.AniList, &it.MAL, &it.Franchise, &it.IndexEnd, &it.Disc, &it.DiscTotal, &it.TrackTotal} {
		*n = max(*n, 0)
	}
	if it.Index != nil && (*it.Index < 0 || *it.Index > 100_000_000) { // some are dates: 20260131
		it.Index = nil
	}
	if it.Index == nil || it.IndexEnd < *it.Index || it.IndexEnd > *it.Index+maxEpisodes {
		it.IndexEnd = 0
	}
	it.DurationMS = duration(it.DurationMS)
	it.Added, it.Updated = when(it.Added, now), when(it.Updated, now)
	for k, tag := range it.Art {
		if _, ok := artKindOf(k); !ok || !artTag.MatchString(tag) {
			delete(it.Art, k)
		}
	}

	it.Files = first(it.Files, 100)
	it.Files = slices.DeleteFunc(it.Files, func(f file) bool { return f.ID == uuid.Nil || f.Size <= 0 || f.Size > maxFile })
	for i := range it.Files {
		it.Files[i].clean(now)
	}
	it.Markers = slices.DeleteFunc(first(it.Markers, 10), func(m marker) bool {
		return (m.Kind != "intro" && m.Kind != "credits") || m.StartMS < 0 || m.EndMS <= m.StartMS || m.EndMS > maxDuration
	})
	for i := range it.Markers {
		if s := it.Markers[i].Source; s != "auto" && s != "manual" && s != "chapter" {
			it.Markers[i].Source = "auto"
		}
	}
	it.Credits = first(it.Credits, 200)
	for i := range it.Credits {
		c := &it.Credits[i]
		c.Name, c.Character, c.Job, c.Role = line(c.Name, 200), line(c.Character, 300), line(c.Job, 100), token(c.Role)
		if !tmdbImage.MatchString(c.Photo) {
			c.Photo = ""
		}
	}
	it.Credits = slices.DeleteFunc(it.Credits, func(c credit) bool {
		return c.TMDB <= 0 || c.Name == "" || !slices.Contains(creditRoles, c.Role)
	})
	it.Studios = first(it.Studios, 20)
	for i := range it.Studios {
		it.Studios[i].Name = line(it.Studios[i].Name, 200)
	}
	it.Studios = slices.DeleteFunc(it.Studios, func(s studio) bool {
		return s.Name == "" || (s.Kind != "studio" && s.Kind != "network")
	})
	it.Artists = slices.DeleteFunc(first(it.Artists, 20), func(a trackArtist) bool { return a.Role != "featured" && a.Role != "artist" })
	if it.External != nil {
		it.External.IMDBRating = within(it.External.IMDBRating, 0, 10)
		it.External.RottenTomatoes = percent(it.External.RottenTomatoes)
		it.External.Metacritic = percent(it.External.Metacritic)
		if v := it.External.IMDBVotes; v != nil && *v < 0 {
			it.External.IMDBVotes = nil
		}
	}
	return true
}

func (f *file) clean(now time.Time) {
	f.Container, f.VideoCodec, f.AudioCodec = container(f.Container), token(f.VideoCodec), token(f.AudioCodec)
	f.HDR, f.VideoProfile, f.ChannelLayout = label(f.HDR), label(f.VideoProfile), label(f.ChannelLayout)
	f.Edition = line(f.Edition, 100)
	for _, n := range []*int32{&f.Width, &f.Height, &f.SampleRate, &f.BitDepth, &f.VideoBitDepth, &f.VideoLevel} {
		if *n < 0 || *n > 10_000_000 {
			*n = 0
		}
	}
	if f.Bitrate < 0 || f.Bitrate > maxBitrate {
		f.Bitrate = 0
	}
	f.DurationMS = duration(f.DurationMS)
	f.FrameRate = within(f.FrameRate, 0.1, 999)
	f.TrackGain, f.AlbumGain = within(f.TrackGain, -200, 200), within(f.AlbumGain, -200, 200)
	f.TrackPeak, f.AlbumPeak = within(f.TrackPeak, 0, 99), within(f.AlbumPeak, 0, 99)
	if f.GainSource != "tags" && f.GainSource != "analyzed" {
		f.GainSource = ""
	}
	if p := f.DVProfile; p != nil && (*p < 0 || *p > 20) {
		f.DVProfile = nil
	}
	if p := f.Part; p != nil && (*p < 1 || *p > 100) {
		f.Part = nil
	}
	f.Added = when(f.Added, now)
	f.Audio, f.Subtitles, f.Chapters = first(f.Audio, 100), first(f.Subtitles, 200), first(f.Chapters, 500)
	for i := range f.Audio {
		s := &f.Audio[i]
		s.Index, s.Channels = inRange(s.Index, 1000), inRange(s.Channels, 64)
		s.SampleRate, s.BitDepth = inRange(s.SampleRate, 10_000_000), inRange(s.BitDepth, 64)
		s.Codec, s.Language, s.Title = token(s.Codec), token(s.Language), line(s.Title, 300)
		s.ChannelLayout, s.Profile = label(s.ChannelLayout), label(s.Profile)
	}
	for i := range f.Subtitles {
		s := &f.Subtitles[i]
		s.Index = inRange(s.Index, 1000)
		s.Codec, s.Language, s.Title = token(s.Codec), token(s.Language), line(s.Title, 300)
	}
	for i := range f.Chapters {
		f.Chapters[i].Title = line(f.Chapters[i].Title, 300)
	}
	f.Chapters = slices.DeleteFunc(f.Chapters, func(c chapter) bool {
		return c.StartMS < 0 || c.EndMS < c.StartMS || c.EndMS > maxDuration
	})
}

const (
	maxDuration = int64(1000 * time.Hour / time.Millisecond)
	maxFile     = 16 << 40
	maxBitrate  = 1_000_000_000 // times maxDuration, it still fits a bigint
)

var (
	creditRoles = []string{"cast", "director", "writer", "producer", "creator"}

	imdbID    = regexp.MustCompile(`^tt[0-9]{5,12}$`)
	tmdbImage = regexp.MustCompile(`^/[A-Za-z0-9_-]{1,64}\.(jpg|jpeg|png)$`)
	artTag    = regexp.MustCompile(`^[0-9a-f]{8,32}$`)
	tokenRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,31}$`)
	// ffprobe names some containers by a list: "mov,mp4,m4a,3gp,3g2,mj2".
	containerRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_,.-]{0,63}$`)
	// "DTS-HD MA", "Dolby TrueHD + Dolby Atmos", "5.1(side)", "HDR10+".
	labelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.,:+()/-]{0,63}$`)
)

func matching(re *regexp.Regexp, s string) string {
	if re.MatchString(s) {
		return s
	}
	return ""
}

func token(s string) string     { return matching(tokenRE, s) }
func container(s string) string { return matching(containerRE, s) }
func label(s string) string     { return matching(labelRE, s) }

// text keeps line breaks; line doesn't. Both cut to n characters.
func text(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n', r == '\t':
			return r
		case r == '\u200c', r == '\u200d':
			return r // joiners: Persian, Indic scripts and emoji need them
		case unicode.In(r, unicode.C):
			return -1 // control, text direction, private use
		}
		return r
	}, strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\r\n", "\n"))
	if len(s) > n { // characters are at least a byte
		if rs := []rune(s); len(rs) > n {
			s = string(rs[:n])
		}
	}
	return strings.TrimSpace(s)
}

func line(s string, n int) string {
	s = strings.Join(strings.Fields(text(s, 2*n)), " ")
	if rs := []rune(s); len(rs) > n {
		s = strings.TrimSpace(string(rs[:n]))
	}
	return s
}

func list(in []string, n, each int) []string {
	out := []string{}
	for _, s := range first(in, n) {
		if s = line(s, each); s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func first[T any](s []T, n int) []T {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func within(v *float64, lo, hi float64) *float64 {
	if v == nil || math.IsNaN(*v) || *v < lo || *v > hi {
		return nil
	}
	return v
}

func percent(v *int16) *int16 {
	if v == nil || *v < 0 || *v > 100 {
		return nil
	}
	return v
}

func inRange(v, hi int) int {
	if v < 0 || v > hi {
		return 0
	}
	return v
}

func duration(ms int64) int64 {
	if ms < 0 || ms > maxDuration {
		return 0
	}
	return ms
}

// when keeps a time from the future from putting a title on top of Recently
// added for good.
func when(t, now time.Time) time.Time {
	if t.IsZero() || t.Year() < 1970 || t.After(now) {
		return now
	}
	return t
}
