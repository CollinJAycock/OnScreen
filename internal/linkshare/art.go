package linkshare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/db/gen"
)

// ArtCache holds linked titles' pictures on this server's disk. A picture is
// fetched the first time someone looks at it, and dropped after a month, so
// this doesn't grow into a copy of the other home's artwork.
type ArtCache struct {
	dir  string // holds linked/<library>/<title>/<kind>-<tag>.<ext>
	q    *gen.Queries
	conn Conn
	log  *slog.Logger

	flight  singleflight.Group
	storing chan struct{} // pictures decoded at the same time

	// spare, on an outpost, are the titles whose pictures aren't dropped.
	spare func(ctx context.Context) (map[uuid.UUID]bool, error)

	mu       sync.Mutex
	fetching map[uuid.UUID]chan struct{} // by link: one that is slow only delays its own
	failed   map[string]time.Time
	swept    time.Time
}

const (
	artFolder   = "linked"
	artLifetime = 30 * 24 * time.Hour
	artRetry    = time.Minute
)

// NewArtCache keeps pictures under dir.
func NewArtCache(dir string, dbtx gen.DBTX, conn Conn, log *slog.Logger) *ArtCache {
	return &ArtCache{dir: dir, q: gen.New(dbtx), conn: conn, log: log, storing: make(chan struct{}, 4),
		fetching: map[uuid.UUID]chan struct{}{}, failed: map[string]time.Time{}}
}

// Dir is the folder that art paths of linked titles are relative to.
func (c *ArtCache) Dir() string { return c.dir }

func artRel(library, item uuid.UUID, kind, tag string) string {
	k, _ := artKindOf(kind)
	return artFolder + "/" + library.String() + "/" + item.String() + "/" + kind + "-" + tag + k.ext()
}

var artRelRE = regexp.MustCompile(`^` + artFolder + `/([0-9a-f-]{36})/([0-9a-f-]{36})/([a-z]+)-([0-9a-f]{8,32})\.(jpg|png)$`)

func parseArt(rel string) (library, item uuid.UUID, kind artKind, ok bool) {
	m := artRelRE.FindStringSubmatch(rel)
	if m == nil {
		return
	}
	var err1, err2 error
	library, err1 = uuid.Parse(m[1])
	item, err2 = uuid.Parse(m[2])
	kind, ok = artKindOf(m[3])
	ok = ok && err1 == nil && err2 == nil && kind.ext() == "."+m[5]
	return
}

var errNoPicture = errors.New("linkshare: no such picture")

// Ensure makes sure a picture is on disk, fetching it if need be. The caller
// has checked that the viewer may see the library; a title that isn't shared
// any more has no pictures, not even those already fetched.
func (c *ArtCache) Ensure(ctx context.Context, rel string) error {
	library, item, kind, ok := parseArt(rel)
	if !ok {
		return errNoPicture
	}
	src, err := c.q.GetLinkedArtSource(ctx, gen.GetLinkedArtSourceParams{ItemID: item, LibraryID: library, Path: rel})
	if err != nil {
		return errNoPicture
	}
	path := filepath.Join(c.dir, filepath.FromSlash(rel))
	if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
		return nil
	}
	c.mu.Lock()
	recent := time.Since(c.failed[rel]) < artRetry
	c.mu.Unlock()
	if recent {
		return errNoPicture
	}
	// One fetch for everybody who asks, and it goes on if the first one
	// leaves the page.
	_, err, _ = c.flight.Do(rel, func() (any, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		return nil, c.fetch(ctx, src, library, item, kind, rel)
	})
	if err != nil {
		c.mu.Lock()
		if len(c.failed) > 10_000 {
			clear(c.failed)
		}
		c.failed[rel] = time.Now()
		c.mu.Unlock()
	}
	return err
}

// slot waits for one of a limited number of places.
func slot(ctx context.Context, slots chan struct{}) (done func(), err error) {
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *ArtCache) get(ctx context.Context, src gen.GetLinkedArtSourceRow, kind artKind) ([]byte, error) {
	c.mu.Lock()
	slots := c.fetching[src.LinkID]
	if slots == nil {
		slots = make(chan struct{}, 4)
		c.fetching[src.LinkID] = slots
	}
	c.mu.Unlock()
	done, err := slot(ctx, slots)
	if err != nil {
		return nil, err
	}
	defer done()
	res, err := c.conn.Do(ctx, src.LinkID, http.MethodGet, pathItems+"/"+src.RemoteID.String()+"/art/"+kind.name, nil, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, statusError(res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxArt+1))
	if err == nil && len(data) > maxArt {
		err = fmt.Errorf("%w: a picture over %d bytes", errBadData, maxArt)
	}
	return data, err
}

func (c *ArtCache) fetch(ctx context.Context, src gen.GetLinkedArtSourceRow, library, item uuid.UUID, kind artKind, rel string) error {
	path := filepath.Join(c.dir, filepath.FromSlash(rel))
	data, err := c.get(ctx, src, kind)
	if err != nil {
		return err
	}
	done, err := slot(ctx, c.storing)
	if err != nil {
		return err
	}
	defer done()
	data, err = artwork.Received(data, kind.png, kind.width, kind.height)
	if err != nil {
		return fmt.Errorf("%w: %w", errBadData, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Older versions of this picture.
	if old, err := filepath.Glob(filepath.Join(dir, kind.name+"-*")); err == nil {
		for _, f := range old {
			_ = os.Remove(f)
		}
	}
	tmp, err := os.CreateTemp(dir, "new-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	// The title may have gone while its picture was on the way, and drop with it.
	if _, err := c.q.GetLinkedArtSource(ctx, gen.GetLinkedArtSourceParams{ItemID: item, LibraryID: library, Path: rel}); err != nil {
		_ = os.Remove(path)
		return errNoPicture
	}
	return nil
}

// drop removes the pictures of titles that are gone.
func (c *ArtCache) drop(library uuid.UUID, items []uuid.UUID) {
	root := filepath.Join(c.dir, artFolder, library.String())
	if _, err := os.Stat(root); err != nil {
		return // none were ever looked at
	}
	for _, id := range items {
		_ = os.RemoveAll(filepath.Join(root, id.String()))
	}
}

// sweep drops the pictures of libraries that are gone and, once a day, those
// that are a month old.
func (c *ArtCache) sweep(ctx context.Context, libs []gen.ListLinkedLibrariesRow) {
	c.mu.Lock()
	daily := time.Since(c.swept) > 24*time.Hour
	if daily {
		c.swept = time.Now()
	}
	c.mu.Unlock()
	root := filepath.Join(c.dir, artFolder)
	folders, err := os.ReadDir(root)
	if err != nil {
		return // nothing cached yet
	}
	keep := map[string]bool{}
	for _, l := range libs {
		keep[l.ID.String()] = l.Linked
	}
	var spare map[uuid.UUID]bool
	if daily && c.spare != nil {
		if spare, err = c.spare(ctx); err != nil {
			daily = false
		}
	}
	for _, f := range folders {
		if ctx.Err() != nil {
			return
		}
		path := filepath.Join(root, f.Name())
		if _, err := uuid.Parse(f.Name()); err != nil {
			continue // not ours
		}
		if !keep[f.Name()] {
			_ = os.RemoveAll(path)
		} else if daily {
			c.dropOld(ctx, path, spare)
		}
	}
}

func (c *ArtCache) dropOld(ctx context.Context, library string, spare map[uuid.UUID]bool) {
	titles, err := os.ReadDir(library)
	if err != nil {
		return
	}
	for _, t := range titles {
		if ctx.Err() != nil {
			return
		}
		if id, err := uuid.Parse(t.Name()); err == nil && spare[id] {
			continue
		}
		dir := filepath.Join(library, t.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if fi, err := f.Info(); err == nil && time.Since(fi.ModTime()) > artLifetime {
				_ = os.Remove(filepath.Join(dir, f.Name()))
			}
		}
		_ = os.Remove(dir) // only when it's empty
	}
}
