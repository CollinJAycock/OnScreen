//go:build integration

// The scheduled refresh_missing_art backfill's pool. It used to be "the 200
// newest poster-less items" every 2 h: the same titles re-enriched 12 times
// a day while older ones never got a turn. Now it skips items attempted
// inside the retry interval and serves the least recently attempted first.
//
// Run with: go test -tags "dev integration" -run Integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestMissingArtDue_Integration_CooldownAndOrder(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	lib := seedLibrary(ctx, t, q, "art-due-"+uuid.New().String()[:8])
	never := seedMediaItem(ctx, t, q, lib, "Never attempted")
	old := seedMediaItem(ctx, t, q, lib, "Attempted 3 days ago")
	older := seedMediaItem(ctx, t, q, lib, "Attempted 5 days ago")
	recent := seedMediaItem(ctx, t, q, lib, "Attempted 1 hour ago")
	hasPoster := seedMediaItem(ctx, t, q, lib, "Has poster")

	set := func(id uuid.UUID, ago time.Duration) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE media_items SET last_enrich_attempted_at = NOW() - make_interval(hours => $2::int) WHERE id = $1`,
			id, int(ago.Hours())); err != nil {
			t.Fatalf("set attempted: %v", err)
		}
	}
	set(old, 72*time.Hour)
	set(older, 120*time.Hour)
	set(recent, time.Hour)
	if _, err := pool.Exec(ctx, `UPDATE media_items SET poster_path = 'x/poster.jpg' WHERE id = $1`, hasPoster); err != nil {
		t.Fatal(err)
	}

	rows, err := q.ListMediaItemsMissingArtDue(ctx, gen.ListMediaItemsMissingArtDueParams{RetryAfterHours: 24, BatchLimit: 10})
	if err != nil {
		t.Fatalf("ListMediaItemsMissingArtDue: %v", err)
	}
	var got []uuid.UUID
	for _, r := range rows {
		if r.ID == never || r.ID == old || r.ID == older || r.ID == recent || r.ID == hasPoster {
			got = append(got, r.ID)
		}
	}
	want := []uuid.UUID{never, older, old} // never first, then oldest attempt
	if len(got) != len(want) {
		t.Fatalf("pool = %v, want %v (recent attempt and poster-bearing item excluded)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pool order = %v, want %v", got, want)
		}
	}

	// A zero retry interval (operator's one-off catch-up) takes everything
	// still missing art, the just-attempted item last.
	rows, err = q.ListMediaItemsMissingArtDue(ctx, gen.ListMediaItemsMissingArtDueParams{RetryAfterHours: 0, BatchLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 || rows[3].ID != recent {
		t.Errorf("zero interval pool = %+v, want 4 items ending with the recent one", rows)
	}

	// Touching an item (what the backfill now does per attempt) moves it out
	// of the pool for the interval.
	if err := q.TouchMediaItemEnrichAttempt(ctx, never); err != nil {
		t.Fatal(err)
	}
	rows, err = q.ListMediaItemsMissingArtDue(ctx, gen.ListMediaItemsMissingArtDueParams{RetryAfterHours: 24, BatchLimit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ID == never {
			t.Error("item attempted just now is still in the pool")
		}
	}

	// library_id comes back with the art-verification walk.
	if _, err := pool.Exec(ctx, `UPDATE media_items SET poster_path = 'y/poster.jpg' WHERE id = $1`, never); err != nil {
		t.Fatal(err)
	}
	withArt, err := q.ListTopLevelItemsWithArt(ctx, gen.ListTopLevelItemsWithArtParams{AfterID: uuid.Nil, BatchLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range withArt {
		if (r.ID == never || r.ID == hasPoster) && r.LibraryID != lib {
			t.Errorf("ListTopLevelItemsWithArt library_id = %s, want %s", r.LibraryID, lib)
		}
	}
}
