//go:build integration

package downloads

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/testdb"
)

// TestDownloads_ActiveCapUnderParallelRequests_Integration: the per-user cap
// on jobs waiting on an encode holds when requests for different files
// arrive at once. The count used to run before, and outside, the insert's
// transaction, so every parallel request saw a count of 0 and queued.
func TestDownloads_ActiveCapUnderParallelRequests_Integration(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	var lib, item, alice, bob uuid.UUID
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(pool.QueryRow(ctx, `INSERT INTO libraries (name, type, scan_paths) VALUES ('m', 'movie', '{/m}') RETURNING id`).Scan(&lib))
	must(pool.QueryRow(ctx, `INSERT INTO media_items (library_id, type, title, sort_title) VALUES ($1, 'movie', 'M', 'm') RETURNING id`, lib).Scan(&item))
	must(pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ('alice') RETURNING id`).Scan(&alice))
	must(pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ('bob') RETURNING id`).Scan(&bob))
	const n = 12
	files := make([]uuid.UUID, n)
	for i := range files {
		must(pool.QueryRow(ctx, `INSERT INTO media_files (media_item_id, file_path, file_size, video_codec, duration_ms)
			VALUES ($1, $2, 1, 'h264', 3000) RETURNING id`, item, fmt.Sprintf("/m/%d.mkv", i)).Scan(&files[i]))
	}
	svc := NewService(pool, t.TempDir(), time.Hour) // no runner: jobs stay queued

	const maxActive = 3
	var (
		wg              sync.WaitGroup
		mu              sync.Mutex
		created, capped int
	)
	start := make(chan struct{})
	for _, file := range files {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, ok, err := svc.Request(ctx, alice, item, file, "480p_1mbps", maxActive)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, ErrTooManyActive):
				capped++
			case err != nil:
				t.Errorf("request: %v", err)
			case ok:
				created++
			}
		}()
	}
	close(start)
	wg.Wait()
	if created != maxActive || capped != n-maxActive {
		t.Fatalf("parallel requests: %d created, %d refused; want %d and %d", created, capped, maxActive, n-maxActive)
	}
	if active, err := svc.q.CountActiveDownloadJobsForUser(ctx, alice); err != nil || active != maxActive {
		t.Fatalf("alice's active jobs = %d (%v), want %d", active, err, maxActive)
	}

	// The cap is per user: Bob still gets his.
	if _, ok, err := svc.Request(ctx, bob, item, files[0], "480p_1mbps", maxActive); err != nil || !ok {
		t.Fatalf("bob's request: created %v, err %v", ok, err)
	}
	// Asking again for a job Alice already has returns it, even at the cap:
	// it queues no new encode.
	var queuedFile uuid.UUID
	must(pool.QueryRow(ctx, `SELECT media_file_id FROM download_jobs WHERE user_id = $1 LIMIT 1`, alice).Scan(&queuedFile))
	if _, ok, err := svc.Request(ctx, alice, item, queuedFile, "480p_1mbps", maxActive); err != nil || ok {
		t.Fatalf("re-request of an existing job: created %v, err %v; want it returned", ok, err)
	}
}
