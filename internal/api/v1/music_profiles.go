package v1

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// artistProfileTTL is how long a library's artist profiles are reused.
// Building them reads every album and track of the library, and every
// artist page (similar artists) and every instant mix asks for them; they
// only change when a scan or a metadata refresh changes an artist's albums,
// genres or tracks, and a few minutes' lag in a similarity ranking is
// harmless. A scan finishing on this instance drops its library's entry
// straight away (MusicHandler.LibraryScanned).
const artistProfileTTL = 5 * time.Minute

// artistProfileCacheCap bounds the libraries held at once (one entry per
// music library; past it, the stalest entries go).
const artistProfileCacheCap = 64

// artistStats is what similarity is judged on (ListArtistProfileStats).
// The same for every caller: who may see which artist is decided per call
// by ListVisibleArtists, never by this cache.
type artistStats struct {
	genres     []string
	medianYear int
	trackCount int64
}

type artistProfileEntry struct {
	stats   map[uuid.UUID]artistStats
	expires time.Time
}

// artistProfileCache holds each music library's artist statistics for
// artistProfileTTL. Concurrent misses for one library share a single
// query, run detached from the first caller's context so that caller
// hanging up can't fail the others.
type artistProfileCache struct {
	now  func() time.Time
	mu   sync.Mutex
	libs map[uuid.UUID]artistProfileEntry
	// epoch counts drops. A read stores its result only if no drop came
	// while it ran, and a miss after a drop starts its own read instead of
	// joining one begun before it (the epoch is part of the flight key):
	// otherwise a read that started before a scan finished would put the
	// pre-scan statistics back for another artistProfileTTL.
	epoch  uint64
	flight singleflight.Group
}

func newArtistProfileCache() *artistProfileCache {
	return &artistProfileCache{now: time.Now, libs: map[uuid.UUID]artistProfileEntry{}}
}

// cached returns lib's entry if it is fresh, and the current epoch.
func (c *artistProfileCache) cached(lib uuid.UUID) (map[uuid.UUID]artistStats, uint64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.libs[lib]
	if !ok || !c.now().Before(e.expires) {
		return nil, c.epoch, false
	}
	return e.stats, c.epoch, true
}

// put stores stats read under epoch, unless a drop has happened since.
func (c *artistProfileCache) put(lib uuid.UUID, epoch uint64, stats map[uuid.UUID]artistStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.epoch != epoch {
		return
	}
	now := c.now()
	if _, ok := c.libs[lib]; !ok && len(c.libs) >= artistProfileCacheCap {
		var oldest uuid.UUID
		var oldestAt time.Time
		for id, e := range c.libs {
			if !now.Before(e.expires) {
				delete(c.libs, id)
				continue
			}
			if oldest == uuid.Nil || e.expires.Before(oldestAt) {
				oldest, oldestAt = id, e.expires
			}
		}
		if len(c.libs) >= artistProfileCacheCap {
			delete(c.libs, oldest)
		}
	}
	c.libs[lib] = artistProfileEntry{stats: stats, expires: now.Add(artistProfileTTL)}
}

// drop forgets lib's statistics, so the next call reads them again.
func (c *artistProfileCache) drop(lib uuid.UUID) {
	c.mu.Lock()
	delete(c.libs, lib)
	c.epoch++
	c.mu.Unlock()
}

// get returns lib's artist statistics, loading them with db on a miss. A
// caller whose context ends stops waiting; the shared read carries on for
// the others.
func (c *artistProfileCache) get(ctx context.Context, db MusicDB, lib uuid.UUID) (map[uuid.UUID]artistStats, error) {
	s, epoch, ok := c.cached(lib)
	if ok {
		return s, nil
	}
	key := lib.String() + "|" + strconv.FormatUint(epoch, 10)
	ch := c.flight.DoChan(key, func() (any, error) {
		if s, _, ok := c.cached(lib); ok {
			return s, nil
		}
		rows, err := db.ListArtistProfileStats(context.WithoutCancel(ctx), lib)
		if err != nil {
			return nil, err
		}
		s := make(map[uuid.UUID]artistStats, len(rows))
		for _, r := range rows {
			s[r.ID] = artistStats{genres: r.Genres, medianYear: int(r.MedianYear), trackCount: r.TrackCount}
		}
		c.put(lib, epoch, s)
		return s, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(map[uuid.UUID]artistStats), nil
	}
}

// normalizeGenres is ListArtistProfileStats's genre normalisation for an
// artist row's own genres: trimmed of spaces (btrim), lower-cased, blanks
// dropped, de-duplicated and sorted (array_agg(DISTINCT ...)).
func normalizeGenres(genres []string) []string {
	out := make([]string, 0, len(genres))
	for _, g := range genres {
		g = strings.Trim(g, " ")
		if g == "" {
			continue
		}
		out = append(out, strings.ToLower(g))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// artistProfile is a visible artist as similar-artist ranking saw it.
type artistProfile struct {
	gen.ListVisibleArtistsRow
	Genres []string
}
