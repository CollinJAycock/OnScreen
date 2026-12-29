package scanner

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// missArtTransport answers every external-art lookup with "nothing found"
// (OpenLibrary: no docs; Wikipedia: no such article) and counts requests by
// host.
type missArtTransport struct {
	mu   sync.Mutex
	hits map[string]int
}

func (m *missArtTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	m.mu.Lock()
	m.hits[r.URL.Host]++
	m.mu.Unlock()
	status, body := http.StatusNotFound, ""
	if strings.Contains(r.URL.Host, "openlibrary") {
		status, body = http.StatusOK, `{"docs":[]}`
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{}, Request: r}, nil
}

func (m *missArtTransport) count(hostPart string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for h, c := range m.hits {
		if strings.Contains(h, hostPart) {
			n += c
		}
	}
	return n
}

// stableAudiobookMedia hands back the same author and book rows (fresh
// copies, as the database would) for every chapter of one book.
type stableAudiobookMedia struct {
	*mockMediaService
	author, book media.Item
}

func (m *stableAudiobookMedia) FindOrCreateItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	if p.Type == "book_author" {
		cp := m.author
		return &cp, nil
	}
	return m.mockMediaService.FindOrCreateItem(ctx, p)
}

func (m *stableAudiobookMedia) FindOrCreateHierarchyItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	if p.Type == "audiobook" {
		cp := m.book
		return &cp, nil
	}
	return m.mockMediaService.FindOrCreateHierarchyItem(ctx, p)
}

// A multi-file book with no cover, by an author with no portrait, asks
// OpenLibrary and Wikipedia once per scan, not once per chapter file, and
// the next scan asks again.
func TestProcessAudiobook_ExternalArtLookedUpOncePerScan(t *testing.T) {
	tr := &missArtTransport{hits: map[string]int{}}
	prev := externalArtHTTPClient
	externalArtHTTPClient = &http.Client{Transport: tr}
	t.Cleanup(func() { externalArtHTTPClient = prev })

	root := t.TempDir()
	const chapters = 6
	var paths []string
	for i := 1; i <= chapters; i++ {
		p := filepath.Join(root, "Some Author", "Some Book", string(rune('0'+i))+" Chapter.flac")
		writeTaggedFLAC(t, p, "TITLE=Chapter "+string(rune('0'+i)))
		paths = append(paths, p)
	}
	authorID := uuid.New()
	svc := &stableAudiobookMedia{
		mockMediaService: newMockMediaService(),
		author:           media.Item{ID: authorID, Type: "book_author", Title: "Some Author"},
		book:             media.Item{ID: uuid.New(), Type: "audiobook", Title: "Some Book", ParentID: &authorID},
	}
	s := New(svc, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Sequential: the media mock isn't safe for concurrent use. Concurrent
	// chapter workers agree through claimExternalArtLookup's LoadOrStore
	// (see TestClaimExternalArtLookup_OneWinnerAcrossGoroutines).
	scanOnce := func() {
		ctx := withScanState(context.Background(), &scanState{})
		for _, p := range paths {
			if _, err := s.processAudiobook(ctx, uuid.New(), p, []string{root}, nil, nil); err != nil {
				t.Fatalf("processAudiobook(%s): %v", p, err)
			}
		}
	}

	scanOnce()
	if got := tr.count("openlibrary"); got != 1 {
		t.Errorf("OpenLibrary requests in one scan of %d chapters = %d, want 1", chapters, got)
	}
	if got := tr.count("wikipedia"); got != 1 {
		t.Errorf("Wikipedia requests in one scan of %d chapters = %d, want 1", chapters, got)
	}

	// The miss is remembered for that scan only.
	scanOnce()
	if got := tr.count("openlibrary"); got != 2 {
		t.Errorf("OpenLibrary requests after a second scan = %d, want 2", got)
	}
}

// Parallel chapter workers of one scan agree on a single lookup per item;
// outside a scan every call may look up, as before.
func TestClaimExternalArtLookup_OneWinnerAcrossGoroutines(t *testing.T) {
	ctx := withScanState(context.Background(), &scanState{})
	id := uuid.New()
	var wins sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 32; i++ {
		wins.Add(1)
		go func() {
			defer wins.Done()
			if claimExternalArtLookup(ctx, id) {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	wins.Wait()
	if won != 1 {
		t.Errorf("claims won = %d, want 1", won)
	}
	if !claimExternalArtLookup(ctx, uuid.New()) {
		t.Error("a different item was refused its lookup")
	}
	if !claimExternalArtLookup(context.Background(), id) || !claimExternalArtLookup(context.Background(), id) {
		t.Error("outside a scan the lookup must not be suppressed")
	}
}

// flakyArtTransport fails the first failures lookups to each service with
// 503 (an outage, a rate limit), then answers like missArtTransport.
type flakyArtTransport struct {
	missArtTransport
	failures int
}

func (f *flakyArtTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	kind := "wikipedia"
	if strings.Contains(r.URL.Host, "openlibrary") {
		kind = "openlibrary"
	}
	if f.count(kind) < f.failures {
		f.mu.Lock()
		f.hits[r.URL.Host]++
		f.mu.Unlock()
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("")),
			Header: http.Header{}, Request: r}, nil
	}
	return f.missArtTransport.RoundTrip(r)
}

// A lookup that fails (timeout, 5xx, rate limit) gives its claim back, so
// the next chapter file of the same scan tries again: keeping it left the
// book or author without art until a new file landed, because later scans
// skip unchanged chapter files. A clean miss still holds the claim.
func TestProcessAudiobook_FailedExternalArtLookupRetriedNextChapter(t *testing.T) {
	tr := &flakyArtTransport{missArtTransport: missArtTransport{hits: map[string]int{}}, failures: 1}
	prev := externalArtHTTPClient
	externalArtHTTPClient = &http.Client{Transport: tr}
	t.Cleanup(func() { externalArtHTTPClient = prev })

	root := t.TempDir()
	const chapters = 4
	var paths []string
	for i := 1; i <= chapters; i++ {
		p := filepath.Join(root, "Some Author", "Some Book", string(rune('0'+i))+" Chapter.flac")
		writeTaggedFLAC(t, p, "TITLE=Chapter "+string(rune('0'+i)))
		paths = append(paths, p)
	}
	authorID := uuid.New()
	svc := &stableAudiobookMedia{
		mockMediaService: newMockMediaService(),
		author:           media.Item{ID: authorID, Type: "book_author", Title: "Some Author"},
		book:             media.Item{ID: uuid.New(), Type: "audiobook", Title: "Some Book", ParentID: &authorID},
	}
	s := New(svc, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ctx := withScanState(context.Background(), &scanState{})
	for _, p := range paths {
		if _, err := s.processAudiobook(ctx, uuid.New(), p, []string{root}, nil, nil); err != nil {
			t.Fatalf("processAudiobook(%s): %v", p, err)
		}
	}
	// Chapter 1's lookups fail, chapter 2 asks again and gets a clean miss,
	// chapters 3 and 4 ask nothing.
	if got := tr.count("openlibrary"); got != 2 {
		t.Errorf("OpenLibrary requests = %d, want 2 (the failed one retried once)", got)
	}
	if got := tr.count("wikipedia"); got != 2 {
		t.Errorf("Wikipedia requests = %d, want 2 (the failed one retried once)", got)
	}
}
