package linkshare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/trickplay"
)

const (
	// extrasFor is how long what belongs to a title isn't asked for again.
	extrasFor = 10 * time.Minute
	// extrasTime is how long the page of a title waits for it.
	extrasTime = 2 * time.Second
	// textTime is how long reading a subtitle out of a big film can take.
	textTime = 5 * time.Minute
)

// Extras are what belongs to a title on a linked server besides its films: subtitles beside
// them, their timing, and the pictures shown while seeking. They are asked for when somebody
// opens the title, and the pictures and texts when they are needed.
type Extras struct {
	pool  *pgxpool.Pool
	q     *gen.Queries
	links Links
	p     *Player
	// thumbs is the folder of a title's seek pictures here.
	thumbs func(item uuid.UUID) string
	log    *slog.Logger

	flight singleflight.Group
	// decoding: pictures take memory to look at.
	decoding chan struct{}

	mu    sync.Mutex
	asked map[uuid.UUID]time.Time
}

// NewExtras needs the writable database.
func NewExtras(pool *pgxpool.Pool, links Links, p *Player, thumbs func(item uuid.UUID) string, log *slog.Logger) *Extras {
	return &Extras{pool: pool, q: gen.New(pool), links: links, p: p, thumbs: thumbs, log: log, decoding: make(chan struct{}, 2), asked: map[uuid.UUID]time.Time{}}
}

// remoteTitle is a title whose files are all on a linked server.
type remoteTitle struct {
	link   link.Peer
	remote uuid.UUID               // the title there
	files  map[uuid.UUID]uuid.UUID // its files there, and what they are called here
}

// find looks up a title. nil when it isn't on a linked server, or is kept here.
func (e *Extras) find(ctx context.Context, item uuid.UUID) (*remoteTitle, error) {
	files, err := e.q.ListFilesOfTitles(ctx, []uuid.UUID{item})
	if err != nil {
		return nil, err
	}
	out := remoteTitle{files: map[uuid.UUID]uuid.UUID{}}
	for _, f := range files {
		l, remote, ok := parseRemote(f.FilePath)
		if !ok {
			return nil, nil
		}
		out.link.ID, out.files[remote] = l, f.ID
	}
	if len(out.files) == 0 {
		return nil, nil
	}
	r, err := e.q.GetRemoteID(ctx, item)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.remote = r.RemoteID
	peers, err := e.links.Peers(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range peers {
		if p.ID == out.link.ID && p.Status == link.StatusActive {
			out.link = p
			return &out, nil
		}
	}
	return nil, nil
}

// Prepare has what belongs to a title in the database before its page is shown. It waits a
// moment at most: without it the title is shown as it was before.
func (e *Extras) Prepare(ctx context.Context, item uuid.UUID) {
	e.mu.Lock()
	fresh := time.Since(e.asked[item]) < extrasFor
	e.mu.Unlock()
	if fresh {
		return
	}
	viewer := e.p.viewerOf(ctx)
	done := e.flight.DoChan(item.String()+viewer.String(), func() (any, error) {
		ctx, cancel := context.WithTimeout(WithViewer(context.WithoutCancel(ctx), viewer), signInTime)
		defer cancel()
		return nil, e.prepare(ctx, item)
	})
	select {
	case res := <-done:
		if res.Err != nil && !errors.Is(res.Err, link.ErrNotConnected) {
			e.log.WarnContext(ctx, "linked servers: ask what belongs to a title", "title", item, "err", res.Err)
		}
	case <-time.After(extrasTime):
	case <-ctx.Done():
	}
}

func (e *Extras) prepare(ctx context.Context, item uuid.UUID) error {
	t, err := e.find(ctx, item)
	if err != nil {
		return err
	}
	if t != nil {
		var in playReply
		b, err := e.get(ctx, t.link.ID, pathExtras+"/"+t.remote.String(), 1<<20)
		if err != nil {
			return err
		}
		if values(b) > maxValues {
			return errTooBig
		}
		if err := json.Unmarshal(b, &in); err != nil {
			return fmt.Errorf("%w: %w", errBadData, err)
		}
		if err := e.store(ctx, item, t, in); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.asked) > 10_000 {
		clear(e.asked)
	}
	e.asked[item] = time.Now()
	return nil
}

func (e *Extras) store(ctx context.Context, item uuid.UUID, t *remoteTitle, in playReply) error {
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.q.WithTx(tx)
		if err := q.DropKeptSubtitles(ctx, item); err != nil {
			return err
		}
		for _, f := range first(in.Files, 100) {
			file, ok := t.files[f.ID]
			if !ok {
				continue // a new version, which the catalog doesn't have yet
			}
			for _, s := range first(f.Subtitles, 200) {
				if !token2(s.Language) || !token2(s.Source) {
					continue
				}
				if err := q.AddKeptSubtitle(ctx, gen.AddKeptSubtitleParams{ID: localID(t.link.Fingerprint, "subtitle", s.ID), FileID: file, Language: s.Language,
					Title: opt(line(s.Title, 200)), Forced: s.Forced, Sdh: s.SDH, Source: s.Source, SourceID: opt(line(s.SourceID, 200)),
					StoragePath: remoteSubtitle(t.link.ID, f.ID, s.ID), OffsetMs: s.OffsetMS}); err != nil {
					return err
				}
			}
			for _, o := range first(f.Offsets, 200) {
				if err := q.UpsertSubtitleStreamOffset(ctx, gen.UpsertSubtitleStreamOffsetParams{FileID: file, StreamIndex: o.Stream, OffsetMs: o.MS}); err != nil {
					return err
				}
			}
		}
		s := in.Seek
		if !s.ok() {
			return q.DeleteTrickplayStatus(ctx, item)
		}
		file, ok := t.files[s.File]
		return q.PutKeptThumbs(ctx, gen.PutKeptThumbsParams{ItemID: item, FileID: pgtype.UUID{Bytes: file, Valid: ok}, SpriteCount: s.Sprites, IntervalSec: s.Interval,
			ThumbWidth: s.Width, ThumbHeight: s.Height, GridCols: s.Cols, GridRows: s.Rows, ChapterThumbCount: s.Chapters})
	})
	if err != nil {
		return fmt.Errorf("store what belongs to a title: %w", err)
	}
	return e.freshen(item, in.Seek)
}

// linkedMark is a file in the folder of the seek pictures of a title on a linked server. It
// says which ones they are, and that they are nobody else's.
const linkedMark = "linked"

// freshen empties the folder of a title's seek pictures when there are others now.
func (e *Extras) freshen(item uuid.UUID, t *keepThumbs) error {
	dir := e.thumbs(item)
	want := ""
	if t.ok() {
		want = "of " + text(t.Tag, 32)
	}
	have, err := os.ReadFile(filepath.Join(dir, linkedMark))
	if want != "" && err == nil && string(have) == want {
		return nil
	}
	if err := os.RemoveAll(dir); err != nil || want == "" {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, linkedMark), []byte(want), 0o600)
}

// Run removes the seek pictures of titles that aren't here any more, now and then.
func (e *Extras) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := e.sweep(ctx); err != nil && ctx.Err() == nil {
			e.log.WarnContext(ctx, "linked servers: remove old seek pictures", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (e *Extras) sweep(ctx context.Context) error {
	root := filepath.Dir(e.thumbs(uuid.Nil))
	dirs, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var ids []uuid.UUID
	for _, d := range dirs {
		id, err := uuid.Parse(d.Name())
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, d.Name(), linkedMark)); err == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	here, err := e.q.ListStillLinked(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !slices.Contains(here, id) {
			if err := os.RemoveAll(e.thumbs(id)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Limits on seek pictures: well above what the generator makes (ten sheets of 3200×1800 for a
// film), and low enough for this server to decode them.
const (
	maxSheets     = 300
	maxSheetSide  = 8000
	maxSheetArea  = 10_000_000
	maxSeekFrames = 30_000
	maxSeekBytes  = 300 << 20 // for one title
)

// ok reports whether these can be the pictures of a title.
func (t *keepThumbs) ok() bool {
	if t == nil || t.Sprites < 1 || t.Sprites > maxSheets || t.Chapters < 0 || t.Chapters > 999 || t.Interval < 1 || t.Interval > 3600 ||
		min(t.Width, t.Height, t.Cols, t.Rows) < 1 || max(t.Width, t.Height, t.Cols, t.Rows) > maxSheetSide {
		return false
	}
	w, h, frames := int64(t.Width)*int64(t.Cols), int64(t.Height)*int64(t.Rows), int64(t.Sprites)*int64(t.Cols)*int64(t.Rows)
	return w <= maxSheetSide && h <= maxSheetSide && w*h <= maxSheetArea && frames <= maxSeekFrames
}

// remoteSubtitle is where a subtitle on a linked server is, as its path in the database.
func remoteSubtitle(link, file, sub uuid.UUID) string {
	return "link://" + link.String() + "/" + file.String() + "/subtitles/" + sub.String()
}

// Subtitle reads a subtitle that is beside a film on a linked server.
func (e *Extras) Subtitle(ctx context.Context, path string) ([]byte, error) {
	key, sub, ok := strings.Cut(path, "/subtitles/")
	l, file, ok2 := parseRemote(key)
	id, err := uuid.Parse(sub)
	if !ok || !ok2 || err != nil {
		return nil, mediastore.ErrNotFound
	}
	return e.get(ctx, l, pathPlay+"/"+file.String()+"/subtitles/"+id.String(), maxExtra)
}

// Text reads a subtitle stream out of a film. The other server does that: here it would take
// all of the film.
func (e *Extras) Text(ctx context.Context, path string, stream int) ([]byte, error) {
	l, file, ok := parseRemote(path)
	if !ok {
		return nil, mediastore.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, textTime)
	defer cancel()
	return e.get(ctx, l, pathPlay+"/"+file.String()+"/text/"+strconv.Itoa(stream), maxExtra)
}

// Thumb fetches one of the pictures shown while seeking, if it isn't here yet. With "" it
// fetches all of them.
func (e *Extras) Thumb(ctx context.Context, item uuid.UUID, name string) error {
	names := []string{name}
	if _, err := os.Stat(filepath.Join(e.thumbs(item), linkedMark)); err != nil {
		if t, err := e.find(ctx, item); err != nil || t == nil {
			return err
		}
		e.Prepare(ctx, item)
	}
	st, err := e.q.GetTrickplayStatus(ctx, item)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if name == "" {
		names = []string{"index.vtt"}
		for i := range min(st.SpriteCount, 999) {
			names = append(names, fmt.Sprintf("sprite_%03d.jpg", i+1))
		}
	}
	dir := e.thumbs(item)
	var t *remoteTitle
	for _, n := range names {
		path := filepath.Join(dir, n)
		if _, err := os.Stat(path); err == nil || !thumbName.MatchString(n) {
			continue
		}
		if t == nil {
			var err error
			if t, err = e.find(ctx, item); err != nil || t == nil {
				return err
			}
		}
		if _, err, _ := e.flight.Do(path, func() (any, error) {
			b, err := e.get(ctx, t.link.ID, pathExtras+"/"+t.remote.String()+"/seek/"+n, maxExtra)
			if err != nil {
				return nil, err
			}
			if b, err = e.picture(ctx, n, b, st); err != nil {
				return nil, fmt.Errorf("%w: %s: %w", errBadData, n, err)
			}
			if sizeOf(dir)+int64(len(b)) > maxSeekBytes {
				return nil, errTooBig
			}
			return nil, writeFile(path, b)
		}); err != nil {
			return err
		}
	}
	return nil
}

// picture makes of what the other server sent what is kept here: a picture decoded and
// encoded again, and an index written anew. What reads them later takes them for this
// server's own.
func (e *Extras) picture(ctx context.Context, name string, b []byte, st gen.TrickplayStatus) ([]byte, error) {
	spec := trickplay.Spec{IntervalSec: int(st.IntervalSec), ThumbWidth: int(st.ThumbWidth), ThumbHeight: int(st.ThumbHeight), GridCols: int(st.GridCols), GridRows: int(st.GridRows)}
	if name == "index.vtt" {
		cues, err := trickplay.ParseVTT(b)
		if err != nil {
			return nil, err
		}
		if len(cues) == 0 || len(cues) > maxSeekFrames {
			return nil, fmt.Errorf("%d pictures", len(cues))
		}
		sheets := make([]string, st.SpriteCount)
		for i := range sheets {
			sheets[i] = fmt.Sprintf("sprite_%03d.jpg", i+1)
		}
		// Only how long it goes on is theirs.
		vtt, err := spec.WriteVTT(int(cues[len(cues)-1].End/time.Second), sheets)
		return []byte(vtt), err
	}
	w, h := spec.ThumbWidth*spec.GridCols, spec.ThumbHeight*spec.GridRows
	if strings.HasPrefix(name, "chapter_") {
		w, h = 1920, 1080
	}
	done, err := slot(ctx, e.decoding)
	if err != nil {
		return nil, err
	}
	defer done()
	return artwork.Received(b, false, w, h)
}

// sizeOf is how much is in a folder.
func sizeOf(dir string) (n int64) {
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if fi, err := f.Info(); err == nil {
			n += fi.Size()
		}
	}
	return n
}

// get fetches something small.
func (e *Extras) get(ctx context.Context, l uuid.UUID, path string, most int64) ([]byte, error) {
	res, err := e.p.conn.Do(ctx, l, http.MethodGet, path, http.Header{headerViewer: {e.p.called(l, e.p.viewerOf(ctx))}}, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, playError(res)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, most+1))
	if err == nil && int64(len(b)) > most {
		err = errTooBig
	}
	return b, err
}
