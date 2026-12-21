//go:build integration

// The DVR capture claim against a real Postgres: the capture caps are
// enforced inside the claiming transaction, under an advisory lock shared by
// every server, so replicas claiming at the same moment can't overshoot them.
//
// Run with: go test -tags=integration ./cmd/server/...
package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/livetv"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestDVRCaptureClaim_Integration_CapsAcrossReplicas(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	tuner, err := q.CreateTunerDevice(ctx, gen.CreateTunerDeviceParams{
		Type: "m3u", Name: "claim-tuner", Config: []byte(`{}`), TuneCount: 2,
	})
	if err != nil {
		t.Fatalf("CreateTunerDevice: %v", err)
	}
	ch, err := q.UpsertChannel(ctx, gen.UpsertChannelParams{TunerID: tuner.ID, Number: "1", Name: "Ch"})
	if err != nil {
		t.Fatalf("UpsertChannel: %v", err)
	}
	newUser := func(name string) uuid.UUID {
		t.Helper()
		hash := "placeholder-bcrypt-hash"
		u, err := q.CreateUser(ctx, gen.CreateUserParams{Username: name, PasswordHash: &hash})
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		return u.ID
	}
	due := func(user uuid.UUID, title string) uuid.UUID {
		t.Helper()
		r, err := q.UpsertRecording(ctx, gen.UpsertRecordingParams{
			UserID: user, ChannelID: ch.ID, Title: title,
			StartsAt: pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true},
			EndsAt:   pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
		})
		if err != nil {
			t.Fatalf("UpsertRecording: %v", err)
		}
		return r.ID
	}
	claim := func(a *dvrAdapter, id, user uuid.UUID, node string, maxTotal, maxPerUser int) livetv.CaptureClaim {
		t.Helper()
		got, err := a.ClaimRecordingCapture(ctx, livetv.ClaimCaptureParams{
			ID: id, UserID: user, FilePath: "/cache/dvr/" + id.String() + ".mp4", Node: node,
			MaxTotal: maxTotal, MaxPerUser: maxPerUser,
		})
		if err != nil {
			t.Fatalf("ClaimRecordingCapture: %v", err)
		}
		return got
	}
	recording := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM recordings WHERE status = 'recording'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Replica A is mid-claim (its transaction holds the claim lock and has
	// claimed a row, not yet committed) when replica B claims with a total
	// cap of one. B must wait for A and then count A's capture; with a
	// separate count-then-claim, B saw no capture and claimed too.
	userA, userB := newUser("claim-a"), newUser("claim-b")
	recA, recB := due(userA, "A"), due(userB, "B")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// On a failure below, release the connection (pool.Close at cleanup
	// waits for it); after the commit this is a no-op.
	defer func() { _ = tx.Rollback(ctx) }()
	qa := q.WithTx(tx)
	if err := qa.LockDVRCaptureClaims(ctx); err != nil {
		t.Fatal(err)
	}
	pathA, nodeA := "/cache/dvr/a.mp4", "node-a"
	if n, err := qa.SetRecordingStartedFile(ctx, gen.SetRecordingStartedFileParams{ID: recA, FilePath: &pathA, CaptureNode: &nodeA}); err != nil || n != 1 {
		t.Fatalf("replica A claim: n=%d err=%v", n, err)
	}
	bResult := make(chan livetv.CaptureClaim, 1)
	go func() {
		got, err := newDVRAdapter(pool, nil).ClaimRecordingCapture(ctx, livetv.ClaimCaptureParams{
			ID: recB, UserID: userB, FilePath: "/cache/dvr/b.mp4", Node: "node-b", MaxTotal: 1, MaxPerUser: 1,
		})
		if err != nil {
			t.Errorf("replica B claim: %v", err)
		}
		bResult <- got
	}()
	select {
	case got := <-bResult:
		t.Fatalf("replica B's claim returned %v while replica A held the claim lock", got)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := <-bResult; got != livetv.CaptureOverLimit {
		t.Fatalf("replica B's claim = %v after A's commit, want over limit", got)
	}
	if n := recording(); n != 1 {
		t.Fatalf("%d recordings capturing, want 1 (the total cap)", n)
	}
	if _, err := pool.Exec(ctx, `UPDATE recordings SET status = 'completed' WHERE id = $1`, recA); err != nil {
		t.Fatal(err)
	}

	// Eight replicas claim eight different users' recordings at once with a
	// total cap of three: exactly three win.
	const replicas, maxTotal = 8, 3
	type due1 struct{ id, user uuid.UUID }
	dues := make([]due1, replicas)
	for i := range dues {
		u := newUser(fmt.Sprintf("claim-user-%d", i))
		dues[i] = due1{id: due(u, fmt.Sprintf("Show %d", i)), user: u}
	}
	results := make([]livetv.CaptureClaim, replicas)
	errs := make([]error, replicas)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range dues {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := newDVRAdapter(pool, nil) // each replica has its own adapter
			<-start
			results[i], errs[i] = a.ClaimRecordingCapture(ctx, livetv.ClaimCaptureParams{
				ID: dues[i].id, UserID: dues[i].user, FilePath: fmt.Sprintf("/cache/dvr/%d.mp4", i),
				Node: fmt.Sprintf("node-%d", i), MaxTotal: maxTotal, MaxPerUser: 3,
			})
		}()
	}
	close(start)
	wg.Wait()
	claimed, over := 0, 0
	for i, r := range results {
		if errs[i] != nil {
			t.Fatalf("replica %d claim: %v", i, errs[i])
		}
		switch r {
		case livetv.CaptureClaimed:
			claimed++
		case livetv.CaptureOverLimit:
			over++
		case livetv.CaptureNotScheduled:
			// Each replica claims its own scheduled row, so none of them
			// can find it already taken.
			t.Errorf("replica %d claim = not scheduled, want claimed or over limit", i)
		}
	}
	if claimed != maxTotal || over != replicas-maxTotal {
		t.Fatalf("claimed %d, over limit %d; want %d and %d", claimed, over, maxTotal, replicas-maxTotal)
	}
	if n := recording(); n != maxTotal {
		t.Fatalf("%d recordings capturing, want the total cap %d", n, maxTotal)
	}
	// A refused claim left its row untouched.
	for i, r := range results {
		if r != livetv.CaptureOverLimit {
			continue
		}
		got, err := q.GetRecording(ctx, dues[i].id)
		if err != nil || got.Status != "scheduled" || got.FilePath != nil || got.CaptureNode != nil {
			t.Errorf("refused claim changed its row: %+v, %v", got, err)
		}
	}

	// The per-user cap counts the user's captures on every server.
	a := newDVRAdapter(pool, nil)
	heavy := newUser("claim-heavy")
	first, second := due(heavy, "Heavy 1"), due(heavy, "Heavy 2")
	if got := claim(a, first, heavy, "node-a", 100, 1); got != livetv.CaptureClaimed {
		t.Fatalf("first claim for the user = %v, want claimed", got)
	}
	if got := claim(a, second, heavy, "node-b", 100, 1); got != livetv.CaptureOverLimit {
		t.Errorf("second claim over the per-user cap = %v, want over limit", got)
	}

	// A row another server already claimed (or the user cancelled) reports
	// not-scheduled, whatever the caps.
	if got := claim(a, first, heavy, "node-b", 100, 100); got != livetv.CaptureNotScheduled {
		t.Errorf("claim of a row already recording = %v, want not scheduled", got)
	}
}
