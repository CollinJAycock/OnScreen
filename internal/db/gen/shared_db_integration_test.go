//go:build integration

// One PostgreSQL container for the listing, watch-filter, position and
// query-plan tests of this package, instead of one each: each container
// start plus the migration run costs seconds, many more on a loaded Windows
// host running with -p 1, and these tests were adding minutes to the
// package's integration run.
//
// newClusterDB gives a test its own database, a copy of the migrated
// template (as isolated as testdb.New). sharedPlanDB is one database seeded
// once for the listing plan tests, which only read it: every row they plan
// over is in place and ANALYZEd before the first of them runs, so a plan
// doesn't depend on which tests ran before it or on -run.
package gen

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/testdb"
)

var (
	clusterOnce sync.Once
	cluster     *testdb.Cluster
	clusterErr  error
)

// TestMain terminates the shared container, if a test started one, after
// the package's tests.
func TestMain(m *testing.M) {
	code := m.Run()
	cluster.Close()
	os.Exit(code)
}

func sharedCluster(t *testing.T) *testdb.Cluster {
	t.Helper()
	clusterOnce.Do(func() {
		cluster, clusterErr = testdb.StartCluster(context.Background())
	})
	if clusterErr != nil {
		t.Fatalf("testdb cluster: %v", clusterErr)
	}
	return cluster
}

// newClusterDB is a fresh, migrated database for one test, on the shared
// container.
func newClusterDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return sharedCluster(t).NewTestDB(t)
}

// planLibrarySize is the photo and home-video libraries' item count in the
// shared plan database: big enough that reading the page at offset 500 or
// counting a range off an index beats sorting or scanning the library,
// which the plan tests assert. (At 5,000 the planner sorts the library for
// offset 500, as it should; 20,000 made the tests no truer, only slower.)
const planLibrarySize = 10000

// planFixture is the shared plan database and what was seeded into it.
type planFixture struct {
	pool *pgxpool.Pool
	// watch: every watch-state shape (seedWatchFixture); its user has
	// started shows, for the watch-filtered plan.
	watch watchFixture
	// bulkShows is a show library of 400 shows of 5 episodes each, none
	// started, so the watch-filtered show listing has a real number of rows.
	bulkShows uuid.UUID
	// photos and homeVideos hold planLibrarySize items each (one in seven
	// undated, a few deleted), beside a movie library of the same size.
	photos, homeVideos uuid.UUID
}

var (
	planOnce   sync.Once
	sharedPlan *planFixture
)

// sharedPlanDB returns the plan database, seeding it on first use. Tests
// must not write to it.
func sharedPlanDB(t *testing.T) *planFixture {
	t.Helper()
	c := sharedCluster(t)
	planOnce.Do(func() {
		ctx := context.Background()
		pool, _, err := c.NewDB(ctx)
		if err != nil {
			t.Fatalf("plan database: %v", err)
		}
		f := &planFixture{pool: pool}
		f.watch = seedWatchFixture(ctx, t, pool)
		f.photos = seedPlanLibrary(ctx, t, pool, "photo", "photo", planLibrarySize)
		f.homeVideos = seedPlanLibrary(ctx, t, pool, "home_video", "home_video", planLibrarySize)
		if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, type, scan_paths) VALUES ($1, 'show', '{/tmp/plan-bulk}') RETURNING id`,
			"plan-bulk-"+uuid.NewString()[:8]).Scan(&f.bulkShows); err != nil {
			t.Fatalf("bulk show library: %v", err)
		}
		if _, err := pool.Exec(ctx, `
			WITH sh AS (
				INSERT INTO media_items (library_id, type, title, sort_title)
				SELECT $1, 'show', 'Bulk ' || g, 'bulk ' || lpad(g::text, 4, '0') FROM generate_series(1, 400) g
				RETURNING id)
			INSERT INTO media_items (library_id, parent_id, type, title, sort_title, index)
			SELECT $1, sh.id, 'episode', 'E' || e, 'e' || e, e FROM sh, generate_series(1, 5) e`, f.bulkShows); err != nil {
			t.Fatalf("bulk shows: %v", err)
		}
		// As autovacuum would have: real row counts for the planner and a
		// visibility map that makes index-only scans index-only.
		if _, err := pool.Exec(ctx, `VACUUM ANALYZE media_items`); err != nil {
			t.Fatalf("vacuum analyze: %v", err)
		}
		if _, err := pool.Exec(ctx, `ANALYZE watch_progress`); err != nil {
			t.Fatalf("analyze: %v", err)
		}
		sharedPlan = f
	})
	if sharedPlan == nil {
		t.Fatal("the shared plan database failed to seed (see the first test that used it)")
	}
	return sharedPlan
}
