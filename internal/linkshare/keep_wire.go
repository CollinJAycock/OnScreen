package linkshare

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

// What an outpost and its main server say to each other about the files that the
// outpost keeps (docs/outposts-design.md, section 5).
const (
	pathWanted = "/link/v1/wanted"
	pathPins   = "/link/v1/pins"
	pathReport = "/link/v1/report"
	pathFiles  = "/link/v1/files"

	// maxWanted is how many titles are copied to one outpost at most. Nobody can pick more.
	maxWanted = 50_000
	// maxPins is how many things can be picked for one.
	maxPins = 500
	// maxSubtitle is the biggest subtitle or seek picture that is sent.
	maxExtra = 16 << 20
)

type wantedRequest struct {
	// Have are the titles that the outpost keeps, or copies right now.
	Have []uuid.UUID `json:"have,omitempty"`
}

type wantedReply struct {
	// LockDays: it stops playing after so many days without contact. 0: never.
	LockDays int `json:"lock_days"`
	// Wanted is what was picked for this outpost, the titles that play. Never null.
	Wanted []uuid.UUID `json:"wanted"`
	// Off are titles that the outpost has and that were taken off. Only these are deleted
	// there: one that is neither picked nor taken off stays.
	Off []uuid.UUID `json:"off,omitempty"`
	// Titles are those that are picked, and those the outpost has, that it may keep.
	Titles map[uuid.UUID]wantedTitle `json:"titles"`
	// Away are titles that the outpost has and that aren't here right now, but may be
	// again. It keeps its copies.
	Away []uuid.UUID `json:"away,omitempty"`
}

type wantedTitle struct {
	Type string `json:"type"`
	// Tag is another one when its files, subtitles or seek pictures change.
	Tag string `json:"tag"`
}

// pinsRequest asks what was picked for an outpost, on behalf of whoever looks after it.
// With Item, Playlist or Off it is changed first.
type pinsRequest struct {
	Person uuid.UUID `json:"person"`
	// Item is to be picked.
	Item *uuid.UUID `json:"item,omitempty"`
	// Off are titles to be taken off, picked or just there, and Playlist is a playlist.
	Off      []uuid.UUID `json:"off,omitempty"`
	Playlist *uuid.UUID  `json:"playlist,omitempty"`
}

// pinsReply has the newest first.
type pinsReply struct {
	Items     []pinnedItem     `json:"items"`
	Playlists []PinnedPlaylist `json:"playlists,omitempty"`
	// Refused: too many, or not a title that this person may pick.
	Refused string `json:"refused,omitempty"`
}

// PinnedPlaylist is a playlist that was picked on the main server.
type PinnedPlaylist struct {
	ID   uuid.UUID `json:"id"` // there
	Name string    `json:"name"`
}

type pinnedItem struct {
	ID   uuid.UUID `json:"id"`
	Type string    `json:"type"`
}

const (
	refusedTooMany = "too_many"
	refusedUnknown = "unknown"
)

// Report is what an outpost says about itself, for the admin.
type Report struct {
	Titles      int   `json:"titles"`        // kept
	Bytes       int64 `json:"bytes"`         // on its disk
	Room        int64 `json:"room"`          // for what it keeps altogether
	Waiting     int   `json:"waiting"`       // still to be copied
	WaitingSize int64 `json:"waiting_bytes"` // of these
	// Problem: it couldn't take over something, and since when.
	Problem   string     `json:"problem,omitempty"`
	ProblemAt *time.Time `json:"problem_at,omitempty"`
	// Followed is when it last took over everything.
	Followed *time.Time `json:"followed,omitempty"`
}

// keepReply is what an outpost needs to keep a title.
type keepReply struct {
	Tag   string      `json:"tag"`
	Files []keepFile  `json:"files"`
	Seek  *keepThumbs `json:"seek,omitempty"`
}

type keepFile struct {
	ID        uuid.UUID      `json:"id"`
	Size      int64          `json:"size"`
	Ext       string         `json:"ext"` // of its name, without the dot
	Tag       string         `json:"tag"` // another one when it is another file
	Hash      string         `json:"hash"`
	Subtitles []keepSubtitle `json:"subtitles,omitempty"`
	Offsets   []keepOffset   `json:"offsets,omitempty"`
}

type keepSubtitle struct {
	ID       uuid.UUID `json:"id"`
	Language string    `json:"language"`
	Title    string    `json:"title,omitempty"`
	Forced   bool      `json:"forced,omitempty"`
	SDH      bool      `json:"sdh,omitempty"`
	Source   string    `json:"source"`
	SourceID string    `json:"source_id,omitempty"`
	OffsetMS int32     `json:"offset_ms,omitempty"`
}

type keepOffset struct {
	Stream int32 `json:"stream"`
	MS     int32 `json:"ms"`
}

// keepThumbs describes the pictures shown while seeking.
type keepThumbs struct {
	File     uuid.UUID `json:"file"`
	Sprites  int32     `json:"sprites"`
	Interval int32     `json:"interval"`
	Width    int32     `json:"width"`
	Height   int32     `json:"height"`
	Cols     int32     `json:"cols"`
	Rows     int32     `json:"rows"`
	Chapters int32     `json:"chapters"`
	// Tag is another one when they were made again.
	Tag string `json:"tag,omitempty"`
}

var (
	thumbName = regexp.MustCompile(`^(index\.vtt|(sprite|chapter)_\d{3}\.jpg)$`)
	fileExt   = regexp.MustCompile(`^[a-z0-9]{1,8}$`)
)

// extOf is the ending of a file's name, without the dot; "bin" when it says nothing.
func extOf(path string) string {
	if e := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), ".")); fileExt.MatchString(e) {
		return e
	}
	return "bin"
}

// pacer holds copying to a speed that can change at any time.
type pacer struct {
	// kbps is the limit in kilobits a second, 0 for none.
	kbps func(ctx context.Context) int

	mu    sync.Mutex
	at    time.Time
	limit *rate.Limiter // nil: none
}

// paceStep is how much is sent or read between two looks at the limit.
const paceStep = 64 << 10

func (p *pacer) wait(ctx context.Context, n int) error {
	p.mu.Lock()
	if p.kbps != nil && time.Since(p.at) > 5*time.Second {
		p.at = time.Now()
		// Also for the others who wait: not with a request that may just have ended.
		switch l := rate.Limit(p.kbps(context.WithoutCancel(ctx))) * 125; {
		case l <= 0:
			p.limit = nil
		case p.limit == nil:
			p.limit = rate.NewLimiter(l, 2*paceStep)
		default:
			p.limit.SetLimit(l)
		}
	}
	l := p.limit
	p.mu.Unlock()
	if l == nil {
		return ctx.Err()
	}
	return l.WaitN(ctx, n)
}

// pacedWriter sends no faster than its pacer allows.
type pacedWriter struct {
	http.ResponseWriter
	ctx  context.Context //nolint:containedctx // one response
	pace *pacer
}

func (w pacedWriter) Write(b []byte) (int, error) {
	n := 0
	for len(b) > 0 {
		part := b[:min(len(b), paceStep)]
		if err := w.pace.wait(w.ctx, len(part)); err != nil {
			return n, err
		}
		m, err := w.ResponseWriter.Write(part)
		n += m
		if err != nil {
			return n, err
		}
		b = b[len(part):]
	}
	return n, nil
}

// ReadFrom keeps io.Copy from going around Write.
func (w pacedWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{w}, r)
}
