package scanner

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// signingRemoteStore is a fakeRemoteStore whose SignedURL points at url, the
// object-storage case where the scanner hands ffprobe a signed URL.
type signingRemoteStore struct {
	fakeRemoteStore
	url string
}

func (s *signingRemoteStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return s.url, nil
}

const dashObject = `<?xml version="1.0"?><MPD><Period><AdaptationSet><Representation><BaseURL>http://169.254.169.254/latest/meta-data/</BaseURL></Representation></AdaptationSet></Period></MPD>`

// A22: a manifest stored under a media name in an S3 library made ffprobe GET
// every URL it lists (the signed URL runs with the http stack enabled), and the
// post-probe format check only refused to index it afterwards, on every scan.
// The object is now read through the store first and never reaches ffprobe.
func TestScanLibrary_ManifestObjectNeverReachesFFprobe(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(dashObject))
	}))
	defer srv.Close()

	svc := newMockMediaService()
	store := &signingRemoteStore{
		fakeRemoteStore: fakeRemoteStore{files: map[string][]byte{
			"/srv/media/Movies/Evil (2024)/Evil (2024).mkv": []byte(dashObject),
		}},
		url: srv.URL + "/media/Movies/Evil.mkv?X-Amz-Signature=x",
	}
	s := New(svc, nil, stubConc{}, slog.Default()).WithMediaStore(store)
	if _, err := s.ScanLibrary(context.Background(), uuid.New(), "movie", []string{"/srv/media/Movies"}); err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("ffprobe fetched the manifest's signed URL %d times, want 0", n)
	}
	if len(svc.files) != 0 {
		t.Errorf("indexed %d file rows, want 0 (a manifest is never indexed)", len(svc.files))
	}
}

// The dynamic-range heal re-probes through a signed URL too.
func TestHealDynamicRange_ManifestObjectNotProbed(t *testing.T) {
	const key = "/srv/media/Movies/Film (2001)/Film (2001).mkv"
	store := &signingRemoteStore{
		fakeRemoteStore: fakeRemoteStore{files: map[string][]byte{key: []byte(dashObject)}},
		url:             "https://bucket.example/x?X-Amz-Signature=x",
	}
	s := newTestScanner(newMockMediaService()).WithMediaStore(store)
	probes := 0
	s.probeFile = func(context.Context, string) (*ProbeResult, error) {
		probes++
		return &ProbeResult{}, nil
	}
	dv := "dolby_vision"
	s.healDynamicRange(context.Background(), &media.File{ID: uuid.New(), FilePath: key, HDRType: &dv}, key)
	if probes != 0 {
		t.Errorf("probed a manifest object %d times, want 0", probes)
	}
}
