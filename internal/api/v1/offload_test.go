package v1

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/domain/watchlimit"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/staticabr"
	"github.com/onscreen/onscreen/internal/streaming"
)

// presignRecorder is an object-storage-shaped Store: it can presign (so Serve
// would redirect) and also serve the bytes (so a proxied response is
// observable). It records the TTL of the last presigned URL.
type presignRecorder struct {
	body    []byte
	lastTTL time.Duration
}

func (s *presignRecorder) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return staticNopCloser{bytes.NewReader(s.body)}, nil
}
func (s *presignRecorder) Stat(context.Context, string) (mediastore.FileInfo, error) {
	return mediastore.FileInfo{Size: int64(len(s.body))}, nil
}
func (s *presignRecorder) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "https://cdn.example/x", nil
}
func (s *presignRecorder) PresignedURL(_ context.Context, key string, ttl time.Duration) (string, error) {
	s.lastTTL = ttl
	return "https://bucket.example" + key + "?X-Amz-Signature=x", nil
}

func offloadItemHandler(store mediastore.Store, durationMS *int64, rating string) *ItemHandler {
	var cr *string
	if rating != "" {
		cr = &rating
	}
	ms := &mockItemMedia{
		file: &media.File{ID: uuid.New(), Status: "active", FilePath: "/media/Movies/x.mkv", MediaItemID: uuid.New(), DurationMS: durationMS},
		item: &media.Item{ID: uuid.New(), LibraryID: uuid.New(), Type: "movie", Title: "Test", ContentRating: cr},
	}
	return NewItemHandler(ms, &mockItemWatch{}, &mockSessionCleaner{}, nil, nil, nil, nil,
		streaming.NewTracker(), slog.Default()).WithLibraryAccess(allowAllLibraries{}).WithMediaStore(store)
}

func offloadReq(claims *auth.Claims) *http.Request {
	req := withItemParam(httptest.NewRequest(http.MethodGet, "/", nil), "id", uuid.New().String())
	req.Header.Set("Range", "bytes=1-3")
	return req.WithContext(middleware.WithClaims(req.Context(), claims))
}

func ms(d time.Duration) *int64 { v := d.Milliseconds(); return &v }

// A13: a redirect hands the viewer a URL the bucket checks, so every later
// Range read skips the gates StreamFile runs per request (allowed hours, the
// daily budget, the stream count, an admin stop, a revoked session). A viewer
// governed by those gates must get the bytes through the server instead.
func TestStreamFile_RestrictedViewerIsProxiedNotRedirected(t *testing.T) {
	cases := []struct {
		name   string
		claims *auth.Claims
		setup  func(*ItemHandler)
	}{
		{"rating ceiling", &auth.Claims{UserID: uuid.New(), MaxContentRating: "PG-13"}, nil},
		{"watch limit", &auth.Claims{UserID: uuid.New()}, func(h *ItemHandler) {
			h.WithWatchLimit(&mockItemWatchLimit{policy: watchlimit.Policy{DailyLimitMinutes: wlIntPtr(600)}})
		}},
		{"stream limit", &auth.Claims{UserID: uuid.New()}, func(h *ItemHandler) {
			h.WithStreamLimit(NewStreamLimit(fixedCaps{c: StreamCaps{ConcurrentStreams: 2}}, nil, nil))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &presignRecorder{body: []byte("0123456789")}
			h := offloadItemHandler(store, ms(2*time.Hour), "G")
			if c.setup != nil {
				c.setup(h)
			}
			rec := httptest.NewRecorder()
			h.StreamFile(rec, offloadReq(c.claims))

			if rec.Code != http.StatusPartialContent {
				t.Fatalf("status = %d (Location %q), want 206 streamed through the server",
					rec.Code, rec.Header().Get("Location"))
			}
			if got := rec.Body.String(); got != "123" {
				t.Errorf("body = %q, want %q", got, "123")
			}
		})
	}
}

// An unrestricted viewer keeps the offload, with a URL that lives about as
// long as the title rather than a flat 24 h.
func TestStreamFile_UnrestrictedViewerRedirectLivesNearRuntime(t *testing.T) {
	store := &presignRecorder{body: []byte("0123456789")}
	h := offloadItemHandler(store, ms(2*time.Hour), "")
	h.WithWatchLimit(&mockItemWatchLimit{}) // zero policy = unrestricted
	rec := httptest.NewRecorder()
	h.StreamFile(rec, offloadReq(&auth.Claims{UserID: uuid.New()}))

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 to the bucket", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "https://bucket.example/") {
		t.Errorf("Location = %q, want the presigned bucket URL", loc)
	}
	if want := 2*time.Hour + offloadSlack; store.lastTTL != want {
		t.Errorf("presign TTL = %v, want runtime + slack = %v", store.lastTTL, want)
	}
}

func TestDownloadFile_RestrictedViewerIsProxied(t *testing.T) {
	store := &presignRecorder{body: []byte("0123456789")}
	h := offloadItemHandler(store, ms(time.Hour), "G")
	rec := httptest.NewRecorder()
	h.DownloadFile(rec, offloadReq(&auth.Claims{UserID: uuid.New(), MaxContentRating: "PG"}))

	if rec.Code != http.StatusPartialContent || rec.Body.String() != "123" {
		t.Fatalf("status = %d body %q (Location %q), want 206 \"123\" through the server",
			rec.Code, rec.Body.String(), rec.Header().Get("Location"))
	}
}

func TestOffloadTTL_RestrictionsProxy(t *testing.T) {
	ctx := context.Background()
	two := ms(2 * time.Hour)
	if got := offloadTTL(ctx, &presignRecorder{}, &auth.Claims{UserID: uuid.New()}, nil, nil, two); got != 2*time.Hour+offloadSlack {
		t.Errorf("unrestricted: %v, want runtime + slack", got)
	}
	for name, claims := range map[string]*auth.Claims{
		"no claims":      nil,
		"rating ceiling": {UserID: uuid.New(), MaxContentRating: "PG"},
		"blocked labels": {UserID: uuid.New(), BlockedLabels: []string{"horror"}},
		"allowed labels": {UserID: uuid.New(), AllowedLabels: []string{"kids"}},
	} {
		if got := offloadTTL(ctx, &presignRecorder{}, claims, nil, nil, two); got != 0 {
			t.Errorf("%s: %v, want 0 (proxy)", name, got)
		}
	}
	u := &auth.Claims{UserID: uuid.New()}
	if got := offloadTTL(ctx, &presignRecorder{}, u, &mockItemWatchLimit{policyErr: context.DeadlineExceeded}, nil, two); got != 0 {
		t.Errorf("watch-limit read error: %v, want 0 (proxy)", got)
	}
	if got := offloadTTL(ctx, &presignRecorder{}, u, nil, NewStreamLimit(fixedCaps{}, nil, nil), two); got == 0 {
		t.Errorf("no stream limit set: proxied, want offload")
	}
}

// policyReadCounter and capsReadCounter count the policy reads offloadTTL makes.
type policyReadCounter struct {
	mockItemWatchLimit
	reads int
}

func (c *policyReadCounter) GetPolicy(ctx context.Context, u uuid.UUID) (watchlimit.Policy, error) {
	c.reads++
	return c.mockItemWatchLimit.GetPolicy(ctx, u)
}

type capsReadCounter struct {
	fixedCaps
	reads int
}

func (c *capsReadCounter) GetStreamCaps(ctx context.Context, u uuid.UUID) (StreamCaps, error) {
	c.reads++
	return c.fixedCaps.GetStreamCaps(ctx, u)
}

// offloadTTL runs on every Range request of every direct play and download.
// Its policy reads (the watch limit, the stream caps) only decide how long a
// presigned URL may live, so a store that won't presign for clients — local
// disk on most installs, or object storage behind a CDN base without
// S3_CLIENT_PRESIGN — must not pay for them.
func TestOffloadTTL_SkipsPolicyReadsWhenStoreCannotPresign(t *testing.T) {
	ctx := context.Background()
	for name, store := range map[string]mediastore.Store{
		"local":          mediastore.Local{},
		"provider/local": mediastore.NewProvider(mediastore.Local{}),
		"signs only":     staticNopSigner{},
	} {
		wl := &policyReadCounter{}
		caps := &capsReadCounter{}
		got := offloadTTL(ctx, store, &auth.Claims{UserID: uuid.New()}, wl, NewStreamLimit(caps, nil, nil), ms(time.Hour))
		if got != 0 {
			t.Errorf("%s: offloadTTL = %v, want 0 (nothing to presign)", name, got)
		}
		if wl.reads != 0 || caps.reads != 0 {
			t.Errorf("%s: %d watch-limit and %d stream-caps reads, want none", name, wl.reads, caps.reads)
		}
	}
	// A store that presigns still reads both.
	wl := &policyReadCounter{}
	caps := &capsReadCounter{}
	if got := offloadTTL(ctx, &presignRecorder{}, &auth.Claims{UserID: uuid.New()}, wl, NewStreamLimit(caps, nil, nil), ms(time.Hour)); got == 0 || wl.reads != 1 || caps.reads != 1 {
		t.Errorf("presigning store: ttl %v, %d / %d reads, want an offload after one read each", got, wl.reads, caps.reads)
	}
}

// staticNopSigner can SignedURL (server-side reads) but not presign for clients.
type staticNopSigner struct{ mediastore.Local }

func (staticNopSigner) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "https://cdn.example/x", nil
}

func TestRuntimeTTL(t *testing.T) {
	for _, c := range []struct {
		in   *int64
		want time.Duration
	}{
		{nil, maxOffloadTTL},
		{ms(0), maxOffloadTTL},
		{ms(3 * time.Minute), 3*time.Minute + offloadSlack},
		{ms(30 * time.Hour), maxOffloadTTL},
	} {
		if got := runtimeTTL(c.in); got != c.want {
			t.Errorf("runtimeTTL(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

// Static ABR: a restricted viewer's rung playlist points segments at this
// server (where staticFileAccess re-runs the gates per segment), and the
// segment route streams rather than redirects.
func TestStaticABR_RestrictedViewerSegmentsStayOnServer(t *testing.T) {
	fileID, itemID := uuid.New(), uuid.New()
	segKey := staticabr.SegmentKey(fileID, "720p", "seg00000.ts")
	store := memStaticStore{
		files: map[string][]byte{
			staticabr.RungPlaylistKey(fileID, "720p"): []byte("#EXTM3U\n#EXTINF:6.0,\nseg00000.ts\n#EXT-X-ENDLIST\n"),
			segKey: []byte("TSDATA"),
		},
		presignBase: "https://bucket.example",
	}
	h := staticTestHandler(store, fileID, itemID)
	h.WithWatchLimit(&mockItemWatchLimit{policy: watchlimit.Policy{DailyLimitMinutes: wlIntPtr(600)}})

	rec := httptest.NewRecorder()
	h.StaticRung(rec, staticReq(http.MethodGet, "/r?token=T", "fileID", fileID.String(), "rung", "720p"))
	if strings.Contains(rec.Body.String(), "bucket.example") {
		t.Errorf("restricted viewer's rung playlist offloads segments:\n%s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.StaticSegment(rec, staticReq(http.MethodGet, "/s", "fileID", fileID.String(), "rung", "720p", "name", "seg00000.ts"))
	if rec.Code != http.StatusOK || rec.Body.String() != "TSDATA" {
		t.Errorf("segment: status %d body %q (Location %q), want 200 TSDATA through the server",
			rec.Code, rec.Body.String(), rec.Header().Get("Location"))
	}
}
