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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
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
	mu     sync.Mutex
	asked  map[uuid.UUID]time.Time
}

// NewExtras needs the writable database.
func NewExtras(pool *pgxpool.Pool, links Links, p *Player, thumbs func(item uuid.UUID) string, log *slog.Logger) *Extras {
	return &Extras{pool: pool, q: gen.New(pool), links: links, p: p, thumbs: thumbs, log: log, asked: map[uuid.UUID]time.Time{}}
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
	return nil
}

// ok reports whether these can be the pictures of a title.
func (t *keepThumbs) ok() bool {
	return t != nil && t.Sprites >= 1 && t.Sprites <= 999 && t.Chapters >= 0 && t.Chapters <= 999 && min(t.Interval, t.Width, t.Height, t.Cols, t.Rows) >= 1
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
	if name == "" {
		st, err := e.q.GetTrickplayStatus(ctx, item)
		if err != nil {
			return err
		}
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
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			return nil, writeFile(path, b)
		}); err != nil {
			return err
		}
	}
	return nil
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
