package main

import (
	"slices"
	"testing"

	"github.com/google/uuid"
)

// A burst of directory triggers for one library starts one runner, and the
// runner takes them as one batch.
func TestDirScanQueue_CoalescesPerLibrary(t *testing.T) {
	var q dirScanQueue
	lib, other := uuid.New(), uuid.New()

	if !q.add(lib, "/music/A/Album 1") {
		t.Fatal("first trigger did not start a runner")
	}
	for _, d := range []string{"/music/A/Album 2", "/music/A/Album 1", "/music/B/Album"} {
		if q.add(lib, d) {
			t.Fatalf("trigger for %s started a second runner", d)
		}
	}
	// Another library runs on its own.
	if !q.add(other, "/tv/Show") {
		t.Fatal("another library's trigger waited on this library's runner")
	}

	batch := q.take(lib)
	want := []string{"/music/A/Album 1", "/music/A/Album 2", "/music/B/Album"}
	if !slices.Equal(batch, want) {
		t.Fatalf("batch = %q, want %q (deduplicated, in order)", batch, want)
	}

	// A trigger while the batch scans joins the next batch, no new runner.
	if q.add(lib, "/music/C/Album") {
		t.Fatal("trigger during a batch started a second runner")
	}
	if got := q.take(lib); !slices.Equal(got, []string{"/music/C/Album"}) {
		t.Fatalf("next batch = %q", got)
	}
	// Drained: the runner stops, and the next trigger starts a new one.
	if got := q.take(lib); got != nil {
		t.Fatalf("drained queue returned %q", got)
	}
	if !q.add(lib, "/music/D") {
		t.Fatal("trigger after the runner stopped did not start a new one")
	}
}
