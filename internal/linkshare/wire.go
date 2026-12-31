// Package linkshare shares libraries between linked servers
// (docs/federation-design.md, sections 3 and 4).
//
// The sharing side (Share) answers requests that come in over a link: which
// libraries are shared, which titles they hold, a title's details, its
// pictures. Every answer goes through one query, ListSharedItems, that knows
// what the other server may see.
//
// The receiving side (Syncer) keeps a copy of those details in ordinary
// library, item and file rows, so browsing, search and permissions work as
// they do for this server's own titles. It compares a list of ids and hashes
// with what it has and fetches only what differs, so a missed change, a new
// rating limit or a removed title sorts itself out the next time.
package linkshare

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/link"
)

const (
	pathLibraries = "/link/v1/libraries"
	pathItems     = "/link/v1/items"
	pathChanged   = "/link/v1/changed"

	// format is part of every hash. Changing what is sent for a title means
	// raising it, and every title is then fetched again.
	format = "1"

	pageItems      = 100
	maxLibraries   = 200
	maxEntries     = 1_000_000
	maxTops        = 300_000 // films, shows, artists and albums among them
	maxPage        = 8 << 20 // a page of titles, unpacked
	maxValues      = 300_000 // in a page: 2 bytes there can be hundreds in memory
	maxLibrary     = 2 << 30 // the details of all titles of a library
	maxDaily       = 6 << 30 // what is copied into it in a day
	maxEpisodes    = 100     // in one file
	entrySize      = 1 + 16 + 8
	maxArt         = 8 << 20
	requestTimeout = 60 * time.Second
)

// Offer is a library a linked server shares with this one.
type Offer struct {
	ID    uuid.UUID `json:"id"`
	Name  string    `json:"name"`
	Type  string    `json:"type"`
	Items int       `json:"items"`
	// Viewers, for an outpost, are those of the household who can open it.
	Viewers []uuid.UUID `json:"viewers,omitempty"`
	// Withheld: the admin doesn't let this outpost keep files from it.
	Withheld bool `json:"withheld,omitempty"`
	// Downloads: the admin lets the other server's viewers take files with them.
	Downloads bool `json:"downloads,omitempty"`
}

// libraryTypes are the kinds of library links carry, and the kinds of title
// each may hold.
var libraryTypes = map[string][]string{
	"movie":    {"movie", "show", "season", "episode"},
	"show":     {"movie", "show", "season", "episode"},
	"anime":    {"movie", "show", "season", "episode"},
	"cartoons": {"movie", "show", "season", "episode"},
	"music":    {"artist", "album", "track", "music_video"},
}

// Shareable reports whether libraries of a type can be shared.
func Shareable(libraryType string) bool { return libraryTypes[libraryType] != nil }

// itemTypes lists the kinds of title in the order they are stored: whatever a
// title can belong to comes before it. The position is the code on the wire.
var itemTypes = []string{"movie", "show", "artist", "season", "album", "episode", "track", "music_video"}

// parentTypes is what a title may belong to. "" is nothing.
var parentTypes = map[string][]string{
	"movie": {""}, "show": {""}, "artist": {""},
	"season": {"show"}, "album": {"artist", ""},
	"episode": {"season", "show"}, "track": {"album", "artist", ""}, "music_video": {"artist", ""},
}

// entry is one title in a library's list: 25 bytes on the wire.
type entry struct {
	kind byte // index into itemTypes
	id   uuid.UUID
	hash int64
}

func appendEntry(b []byte, e entry) []byte {
	b = append(b, e.kind)
	b = append(b, e.id[:]...)
	return binary.BigEndian.AppendUint64(b, uint64(e.hash)) //nolint:gosec // G115: the bits, not the number
}

var (
	errBadData = errors.New("linkshare: the other server sent something this one can't read")
	// errTooBig: a reply over the limits. Asking for fewer titles may help.
	errTooBig    = fmt.Errorf("%w: it is too big", errBadData)
	errTooMuch   = fmt.Errorf("linkshare: the library's details take more than %d GB", maxLibrary>>30)
	errTooOften  = errors.New("linkshare: too much of the library changed in a day; the rest is copied tomorrow")
	errTooManyIn = fmt.Errorf("%w: more than %d films, shows, artists and albums", errBadData, maxTops)
)

// values counts what a JSON text holds, without reading it into memory.
func values(b []byte) int {
	n, quoted := 1, false
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ',' || c == '{' || c == '['):
			n++
		}
	}
	return n
}

func parseEntries(b []byte) ([]entry, error) {
	if len(b)%entrySize != 0 {
		return nil, errBadData
	}
	out := make([]entry, 0, len(b)/entrySize)
	tops := 0
	for ; len(b) > 0; b = b[entrySize:] {
		e := entry{kind: b[0], hash: int64(binary.BigEndian.Uint64(b[17:]))} //nolint:gosec // G115: as above
		copy(e.id[:], b[1:17])
		if int(e.kind) >= len(itemTypes) {
			continue // a kind a newer version has
		}
		switch itemTypes[e.kind] {
		case "movie", "show", "artist", "album":
			if tops++; tops > maxTops {
				return nil, errTooManyIn
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// itemID and fileID turn a linked server's id into this server's. The same
// title always gets the same id, so nothing has to be looked up, and history
// is still there when a library comes back. They depend on the other server's
// key, so it can't aim at another server's titles or this one's own.
func itemID(peer link.Fingerprint, itemType string, remote uuid.UUID) uuid.UUID {
	return localID(peer, "item/"+itemType, remote)
}

func fileID(peer link.Fingerprint, remote uuid.UUID) uuid.UUID { return localID(peer, "file", remote) }

func localID(peer link.Fingerprint, kind string, remote uuid.UUID) uuid.UUID {
	h := sha256.New()
	h.Write([]byte("onscreen linked " + kind + "\x00"))
	h.Write(peer[:])
	h.Write(remote[:])
	var id uuid.UUID
	copy(id[:], h.Sum(nil))
	id[6] = id[6]&0x0f | 0x80 // version 8, "custom"
	id[8] = id[8]&0x3f | 0x80
	return id
}

type itemsRequest struct {
	IDs []uuid.UUID `json:"ids"`
}

type itemsReply struct {
	Items []item `json:"items"`
}

// itemsReceived is an itemsReply, whose titles are read one at a time.
type itemsReceived struct {
	Items []json.RawMessage `json:"items"`
}

// item is a title's details. Paths, labels, accounts and history are never in
// it.
type item struct {
	ID uuid.UUID `json:"id"`
	// Hash is the one that the list has for it, from the same look at who may
	// see it.
	Hash       int64      `json:"hash"`
	Type       string     `json:"type"`
	Parent     *uuid.UUID `json:"parent,omitempty"`
	ParentType string     `json:"parent_type,omitempty"`

	Title         string   `json:"title"`
	SortTitle     string   `json:"sort_title,omitempty"`
	OriginalTitle string   `json:"original_title,omitempty"`
	Year          int32    `json:"year,omitempty"`
	Summary       string   `json:"summary,omitempty"`
	Tagline       string   `json:"tagline,omitempty"`
	Rating        *float64 `json:"rating,omitempty"`
	Audience      *float64 `json:"audience_rating,omitempty"`
	ContentRating string   `json:"content_rating,omitempty"`
	DurationMS    int64    `json:"duration_ms,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	Released      string   `json:"released,omitempty"` // 2006-01-02
	Kind          string   `json:"kind,omitempty"`

	TMDB        int32      `json:"tmdb,omitempty"`
	TVDB        int32      `json:"tvdb,omitempty"`
	IMDB        string     `json:"imdb,omitempty"`
	AniList     int32      `json:"anilist,omitempty"`
	MAL         int32      `json:"mal,omitempty"`
	Franchise   int32      `json:"franchise,omitempty"`
	MBID        *uuid.UUID `json:"mbid,omitempty"`
	MBRelease   *uuid.UUID `json:"mb_release,omitempty"`
	MBGroup     *uuid.UUID `json:"mb_group,omitempty"`
	MBArtist    *uuid.UUID `json:"mb_artist,omitempty"`
	MBAlbumArt  *uuid.UUID `json:"mb_album_artist,omitempty"`
	Index       *int32     `json:"index,omitempty"`
	IndexEnd    int32      `json:"index_end,omitempty"`
	Disc        int32      `json:"disc,omitempty"`
	DiscTotal   int32      `json:"disc_total,omitempty"`
	TrackTotal  int32      `json:"track_total,omitempty"`
	FirstYear   int32      `json:"original_year,omitempty"`
	Compilation bool       `json:"compilation,omitempty"`
	ReleaseType string     `json:"release_type,omitempty"`
	Lyrics      string     `json:"lyrics,omitempty"`
	SyncedLyric string     `json:"synced_lyrics,omitempty"`

	Added   time.Time `json:"added"`
	Updated time.Time `json:"updated"`

	// Viewers, for an outpost, are those of the household who may see it.
	Viewers []uuid.UUID `json:"viewers,omitempty"`

	// Art has a short tag for each picture there is. A new tag is a new
	// picture.
	Art map[string]string `json:"art,omitempty"`

	Files    []file        `json:"files,omitempty"`
	Markers  []marker      `json:"markers,omitempty"`
	Credits  []credit      `json:"credits,omitempty"`
	Studios  []studio      `json:"studios,omitempty"`
	Artists  []trackArtist `json:"artists,omitempty"`
	External *external     `json:"external,omitempty"`
}

type file struct {
	ID            uuid.UUID     `json:"id"`
	Size          int64         `json:"size"`
	Container     string        `json:"container,omitempty"`
	VideoCodec    string        `json:"video_codec,omitempty"`
	AudioCodec    string        `json:"audio_codec,omitempty"`
	Width         int32         `json:"width,omitempty"`
	Height        int32         `json:"height,omitempty"`
	Bitrate       int64         `json:"bitrate,omitempty"`
	HDR           string        `json:"hdr,omitempty"`
	FrameRate     *float64      `json:"frame_rate,omitempty"`
	Audio         []audioStream `json:"audio,omitempty"`
	Subtitles     []subtitle    `json:"subtitles,omitempty"`
	Chapters      []chapter     `json:"chapters,omitempty"`
	DurationMS    int64         `json:"duration_ms,omitempty"`
	BitDepth      int32         `json:"bit_depth,omitempty"`
	SampleRate    int32         `json:"sample_rate,omitempty"`
	ChannelLayout string        `json:"channel_layout,omitempty"`
	Lossless      *bool         `json:"lossless,omitempty"`
	TrackGain     *float64      `json:"track_gain,omitempty"`
	TrackPeak     *float64      `json:"track_peak,omitempty"`
	AlbumGain     *float64      `json:"album_gain,omitempty"`
	AlbumPeak     *float64      `json:"album_peak,omitempty"`
	GainSource    string        `json:"gain_source,omitempty"`
	VideoBitDepth int32         `json:"video_bit_depth,omitempty"`
	DVProfile     *int16        `json:"dv_profile,omitempty"`
	Edition       string        `json:"edition,omitempty"`
	Part          *int16        `json:"part,omitempty"`
	VideoProfile  string        `json:"video_profile,omitempty"`
	VideoLevel    int32         `json:"video_level,omitempty"`
	Added         time.Time     `json:"added"`
}

// The stream and chapter fields are the ones the scanner stores, so they are
// written to the same columns again after checking.
type audioStream struct {
	Index         int    `json:"index"`
	Codec         string `json:"codec"`
	Channels      int    `json:"channels"`
	ChannelLayout string `json:"channel_layout"`
	SampleRate    int    `json:"sample_rate"`
	BitDepth      int    `json:"bit_depth"`
	Language      string `json:"language"`
	Title         string `json:"title"`
	Profile       string `json:"profile,omitempty"`
}

type subtitle struct {
	Index    int    `json:"index"`
	Codec    string `json:"codec"`
	Language string `json:"language"`
	Title    string `json:"title"`
	Forced   bool   `json:"forced"`
	SDH      bool   `json:"sdh"`
	Default  bool   `json:"default"`
}

type chapter struct {
	Title   string `json:"title"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
}

type marker struct {
	Kind    string `json:"kind"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Source  string `json:"source"`
}

type credit struct {
	TMDB      int32  `json:"tmdb"`
	Name      string `json:"name"`
	Photo     string `json:"photo,omitempty"`
	Role      string `json:"role"`
	Job       string `json:"job,omitempty"`
	Character string `json:"character,omitempty"`
	Order     int32  `json:"order,omitempty"`
}

type studio struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	TMDB int32  `json:"tmdb,omitempty"`
}

type trackArtist struct {
	Artist uuid.UUID `json:"artist"`
	Role   string    `json:"role"`
}

type external struct {
	IMDBRating     *float64 `json:"imdb,omitempty"`
	IMDBVotes      *int32   `json:"imdb_votes,omitempty"`
	RottenTomatoes *int16   `json:"rotten_tomatoes,omitempty"`
	Metacritic     *int16   `json:"metacritic,omitempty"`
}

// artKinds are a title's pictures. Logos and disc art keep their transparency.
type artKind struct {
	name          string
	png           bool
	width, height int
}

var artKinds = []artKind{
	{"poster", false, 1000, 1500}, {"fanart", false, 1920, 1920}, {"thumb", false, 1280, 1280},
	{"logo", true, 800, 800}, {"banner", false, 1000, 1000}, {"disc", true, 800, 800},
}

func artKindOf(name string) (artKind, bool) {
	for _, k := range artKinds {
		if k.name == name {
			return k, true
		}
	}
	return artKind{}, false
}

func (k artKind) ext() string {
	if k.png {
		return ".png"
	}
	return ".jpg"
}
