package main

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// dirScanSettle is how long a library's directory-scan runner waits before
// taking a batch, so a burst of triggers (an arr discography import posts one
// folder per album, and the watcher fires for each) lands in one scan. A var
// so tests can shorten it.
var dirScanSettle = 2 * time.Second

// dirScanQueue coalesces watcher, arr and podcast directory-scan triggers per
// library. Each trigger used to start its own ScanDirectory goroutine
// (deduplicated only per directory), and every one of those ran its own
// cleanup and dedupe pass: twenty album folders meant twenty passes at once,
// all on the scan pool. Now one runner per library drains the queued
// directories in batches, each batch one scan (Scanner.ScanDirectories).
type dirScanQueue struct {
	mu      sync.Mutex
	pending map[uuid.UUID][]string
	running map[uuid.UUID]bool
}

// add queues dir for the library and reports whether the caller must start
// the library's runner (none is running). A directory already queued is not
// queued twice.
func (q *dirScanQueue) add(libraryID uuid.UUID, dir string) (start bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending == nil {
		q.pending = make(map[uuid.UUID][]string)
		q.running = make(map[uuid.UUID]bool)
	}
	queued := q.pending[libraryID]
	dup := false
	for _, d := range queued {
		if d == dir {
			dup = true
			break
		}
	}
	if !dup {
		q.pending[libraryID] = append(queued, dir)
	}
	if q.running[libraryID] {
		return false
	}
	q.running[libraryID] = true
	return true
}

// take removes and returns the library's queued directories. With none
// queued it marks the runner stopped and returns nil — under the same lock as
// add, so a directory added concurrently either joins a batch of this runner
// or starts a new one.
func (q *dirScanQueue) take(libraryID uuid.UUID) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	dirs := q.pending[libraryID]
	delete(q.pending, libraryID)
	if len(dirs) == 0 {
		delete(q.running, libraryID)
		return nil
	}
	return dirs
}
