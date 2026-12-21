package v1

import (
	"context"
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
// harmless.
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
	now    func() time.Time
	mu     sync.Mutex
	libs   map[uuid.UUID]artistProfileEntry
	flight singleflight.Group
}

func newArtistProfileCache() *artistProfileCache {
	return &artistProfileCache{now: time.Now, libs: map[uuid.UUID]artistProfileEntry{}}
}

func (c *artistProfileCache) cached(lib uuid.UUID) (map[uuid.UUID]artistStats, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.libs[lib]
	if !ok || !c.now().Before(e.expires) {
		return nil, false
	}
	return e.stats, true
}

func (c *artistProfileCache) put(lib uuid.UUID, stats map[uuid.UUID]artistStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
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

// get returns lib's artist statistics, loading them with db on a miss.
func (c *artistProfileCache) get(ctx context.Context, db MusicDB, lib uuid.UUID) (map[uuid.UUID]artistStats, error) {
	if s, ok := c.cached(lib); ok {
		return s, nil
	}
	v, err, _ := c.flight.Do(lib.String(), func() (any, error) {
		if s, ok := c.cached(lib); ok {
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
		c.put(lib, s)
		return s, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(map[uuid.UUID]artistStats), nil
}

// artistProfile is a visible artist as similar-artist ranking saw it.
type artistProfile struct {
	gen.ListVisibleArtistsRow
	Genres []string
}
