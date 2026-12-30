package api

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// pictureOf returns a JPEG of that size.
func pictureOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// readsOf is the local store, and counts how often a picture is opened.
type readsOf struct {
	mediastore.Local
	n     atomic.Int32
	fails atomic.Bool
}

func (s *readsOf) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	s.n.Add(1)
	if s.fails.Load() {
		return nil, os.ErrPermission
	}
	return s.Local.Open(ctx, key)
}

// artworkAsk is artworkGet by a client that has a picture already, with that ETag.
func artworkAsk(t *testing.T, router http.Handler, tok, path, etag string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// A poster is replaced under its name. Only an address that has the item's version (?v=) can be
// kept: it is another one then. Clients kept all of them for a week, so an app or a page that
// asked without a version showed the old poster for as long.
func TestRouter_ArtworkCaching(t *testing.T) {
	const week, ask = "max-age=604800, immutable", "no-cache"
	for name, c := range map[string]struct {
		query   string
		public  bool // PublicAssetCache
		private bool // the library
		want    string
	}{
		"resized with a version":             {query: "?v=1767000000000&w=300", want: "private, " + week},
		"the version behind the width":       {query: "?w=300&v=1767000000000", want: "private, " + week},
		"the version as a date":              {query: "?v=2026-12-29T10:00:00.123%2B01:00&w=300", want: "private, " + week},
		"resized without a version":          {query: "?w=300", want: "private, " + ask},
		"with an empty version":              {query: "?v=&w=300", want: "private, " + ask},
		"with a version that isn't known":    {query: "?v=undefined&w=300", want: "private, " + ask},
		"with a version of nothing":          {query: "?v=0&w=300", want: "private, " + ask},
		"the original with a version":        {query: "?v=1767000000000", want: "private, max-age=86400, must-revalidate"},
		"the original without a version":     {want: "private, " + ask},
		"for a CDN, with a version":          {query: "?v=1767000000000&w=300", public: true, want: "public, " + week},
		"for a CDN, without a version":       {query: "?w=300", public: true, want: "public, " + ask},
		"for a CDN, the original":            {public: true, want: "public, " + ask},
		"for a CDN, from a private library":  {query: "?v=1767000000000&w=300", public: true, private: true, want: "private, " + week},
		"a private library, without version": {query: "?w=300", public: true, private: true, want: "private, " + ask},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "poster.jpg"), pictureOf(t, 600, 900), 0o644); err != nil {
				t.Fatal(err)
			}
			router, _, tok := newTestRouterWith(t, dir, func(h *Handlers) {
				h.PublicAssetCache = func() bool { return c.public }
				h.ArtworkRoots = func() []ArtworkRoot {
					return []ArtworkRoot{{LibraryID: uuid.New(), Paths: []string{dir}, IsPrivate: c.private}}
				}
			})
			first := artworkGet(t, router, tok, "/artwork/poster.jpg"+c.query)
			etag := first.Header().Get("ETag")
			again := artworkAsk(t, router, tok, "/artwork/poster.jpg"+c.query, etag)
			if first.Code != http.StatusOK || first.Body.Len() == 0 || etag == "" {
				t.Fatalf("status %d, %d bytes, ETag %q", first.Code, first.Body.Len(), etag)
			}
			if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
				t.Errorf("asked again: status %d, %d bytes, want a 304", again.Code, again.Body.Len())
			}
			for what, rec := range map[string]*httptest.ResponseRecorder{"200": first, "304": again} {
				vary := strings.Join(rec.Header().Values("Vary"), " ")
				if got := rec.Header().Get("Cache-Control"); got != c.want {
					t.Errorf("%s: Cache-Control %q, want %q", what, got, c.want)
				}
				if got := rec.Header().Get("ETag"); got != etag {
					t.Errorf("%s: ETag %q, before %q", what, got, etag)
				}
				for _, credential := range []string{"Authorization", "Cookie"} {
					if shared := strings.HasPrefix(c.want, "public"); strings.Contains(vary, credential) != shared {
						t.Errorf("%s: Vary %q, but the answer is shared: %v", what, vary, shared)
					}
				}
			}
		})
	}
}

// What a client has is compared with the file as it is, before that is read or scaled.
func TestRouter_ArtworkReplaced(t *testing.T) {
	day := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for name, date := range map[string]time.Time{"by a newer file": day.Add(time.Hour), "by an older file": day.Add(-time.Hour)} {
		for _, query := range []string{"?w=300", "?v=1767000000000&w=300", ""} {
			t.Run(name+" "+query, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "poster.jpg")
				put := func(picture []byte, date time.Time) {
					t.Helper()
					if err := os.WriteFile(path, picture, 0o644); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(path, date, date); err != nil {
						t.Fatal(err)
					}
				}
				store := &readsOf{}
				router, _, tok := newTestRouterWith(t, filepath.Dir(path), func(h *Handlers) {
					h.Artwork = artwork.New(t.TempDir()).WithMediaStore(store)
				})
				put(pictureOf(t, 600, 900), day)
				old := artworkGet(t, router, tok, "/artwork/poster.jpg"+query)
				reads := store.n.Load()
				if rec := artworkAsk(t, router, tok, "/artwork/poster.jpg"+query, old.Header().Get("ETag")); rec.Code != http.StatusNotModified {
					t.Errorf("not replaced yet: status %d, want 304", rec.Code)
				}
				if query != "" && store.n.Load() != reads {
					t.Error("the picture was read to say that it hasn't changed")
				}

				put(pictureOf(t, 600, 600), date)
				for range 2 {
					rec := artworkAsk(t, router, tok, "/artwork/poster.jpg"+query, old.Header().Get("ETag"))
					size, err := jpeg.DecodeConfig(rec.Body)
					if rec.Code != http.StatusOK || err != nil || size.Width != size.Height {
						t.Errorf("replaced: status %d, %dx%d (%v), want the new, square one", rec.Code, size.Width, size.Height, err)
					}
					if etag := rec.Header().Get("ETag"); etag == "" || etag == old.Header().Get("ETag") {
						t.Errorf("replaced: ETag %q, before %q", etag, old.Header().Get("ETag"))
					}
				}
			})
		}
	}
}

// Each width is a picture of its own.
func TestRouter_ArtworkETagOfAnotherWidth(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "poster.jpg"), pictureOf(t, 600, 900), 0o644); err != nil {
		t.Fatal(err)
	}
	router, _, tok := newTestRouter(t, dir)
	queries := []string{"", "?w=300", "?w=450", "?h=300"}
	for _, has := range queries {
		etag := artworkGet(t, router, tok, "/artwork/poster.jpg"+has).Header().Get("ETag")
		for _, wants := range queries {
			want := http.StatusOK
			if wants == has {
				want = http.StatusNotModified
			}
			if rec := artworkAsk(t, router, tok, "/artwork/poster.jpg"+wants, etag); rec.Code != want {
				t.Errorf("has %q, wants %q: status %d, want %d", has, wants, rec.Code, want)
			}
		}
	}
	// A client can name several. An intermediary makes them weak when it compresses.
	etag := artworkGet(t, router, tok, "/artwork/poster.jpg?w=300").Header().Get("ETag")
	for _, header := range []string{`"abc", ` + etag, `"abc",W/` + etag, "W/" + etag} {
		if rec := artworkAsk(t, router, tok, "/artwork/poster.jpg?w=300", header); rec.Code != http.StatusNotModified {
			t.Errorf("If-None-Match %s: status %d, want 304", header, rec.Code)
		}
	}
	for _, header := range []string{`"abc"`, strings.Trim(etag, `"`), "*"} {
		if rec := artworkAsk(t, router, tok, "/artwork/poster.jpg?w=300", header); rec.Code != http.StatusOK {
			t.Errorf("If-None-Match %s: status %d, want 200", header, rec.Code)
		}
	}
	// What a link outside the library leads to is sent re-encoded, also at its own size.
	if file := (mediastore.FileInfo{Size: 1}); artworkETag("poster.jpg", file, 0, 0, true) == artworkETag("poster.jpg", file, 0, 0, false) {
		t.Error("a re-encoded picture has the ETag of the original")
	}
}

// Whoever may not see a picture any more isn't told that it is still the same.
func TestRouter_ArtworkETagIsNoWayIn(t *testing.T) {
	dir, library := t.TempDir(), uuid.New()
	if err := os.WriteFile(filepath.Join(dir, "poster.jpg"), pictureOf(t, 600, 900), 0o644); err != nil {
		t.Fatal(err)
	}
	may := true
	tm, err := auth.NewTokenMaker(auth.DeriveKey32("test-secret-key-that-is-32-bytes!"))
	if err != nil {
		t.Fatal(err)
	}
	router, _, _ := newTestRouterWith(t, dir, func(h *Handlers) {
		h.PublicAssetCache = func() bool { return true }
		h.ArtworkRoots = func() []ArtworkRoot { return []ArtworkRoot{{LibraryID: library, Paths: []string{dir}}} }
		h.ArtworkContentRating = func(context.Context, uuid.UUID, string) (string, bool) {
			if may {
				return "PG", true
			}
			return "R", true
		}
		h.ArtworkLabelsPermitted = func(context.Context, uuid.UUID, string, itemlabel.Filter) bool { return may }
	})
	for who, claims := range map[string]auth.Claims{
		"a child with a rating limit": {MaxContentRating: "PG-13"},
		"one with blocked labels":     {BlockedLabels: []string{"horror"}},
	} {
		for _, path := range []string{"/artwork/poster.jpg", "/artwork/poster.jpg?w=300", "/artwork/poster.jpg?v=1767000000000&w=300"} {
			// The answer about a rating is kept for a while, per path: another user, another case.
			claims.UserID, claims.Username, library, may = uuid.New(), "bob", uuid.New(), true
			tok, err := tm.IssueAccessToken(claims)
			if err != nil {
				t.Fatal(err)
			}
			first := artworkGet(t, router, tok, path)
			etag := first.Header().Get("ETag")
			if first.Code != http.StatusOK || etag == "" || !strings.HasPrefix(first.Header().Get("Cache-Control"), "private, ") {
				t.Fatalf("%s, %s: status %d, ETag %q, Cache-Control %q", who, path, first.Code, etag, first.Header().Get("Cache-Control"))
			}
			if rec := artworkAsk(t, router, tok, path, etag); rec.Code != http.StatusNotModified || !strings.HasPrefix(rec.Header().Get("Cache-Control"), "private, ") {
				t.Errorf("%s, %s: status %d, Cache-Control %q, want a private 304", who, path, rec.Code, rec.Header().Get("Cache-Control"))
			}
			library, may = uuid.New(), false
			if rec := artworkAsk(t, router, tok, path, etag); rec.Code != http.StatusNotFound || rec.Header().Get("ETag") != "" {
				t.Errorf("%s, %s, not any more: status %d, ETag %q, want a plain 404", who, path, rec.Code, rec.Header().Get("ETag"))
			}
		}
	}
}

// A picture that can't be read is no empty one that a client then keeps, because its ETag is
// still that of the file.
func TestRouter_ArtworkThatCantBeRead(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "poster.jpg"), pictureOf(t, 600, 900), 0o644); err != nil {
		t.Fatal(err)
	}
	store := &readsOf{}
	router, _, tok := newTestRouterWith(t, dir, func(h *Handlers) {
		h.Artwork = artwork.New(t.TempDir()).WithMediaStore(store)
		h.PublicAssetCache = func() bool { return true }
	})
	for _, query := range []string{"", "?w=300", "?v=1767000000000", "?v=1767000000000&w=450"} {
		store.fails.Store(true)
		rec := artworkGet(t, router, tok, "/artwork/poster.jpg"+query)
		if rec.Code != http.StatusNotFound || rec.Header().Get("ETag") != "" || rec.Header().Get("Cache-Control") != "no-store" ||
			strings.HasPrefix(rec.Header().Get("Content-Type"), "image/") {
			t.Errorf("%q: status %d, headers %v, want a 404 that nobody keeps", query, rec.Code, rec.Header())
		}
		store.fails.Store(false)
		if rec := artworkGet(t, router, tok, "/artwork/poster.jpg"+query); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("%q: status %d, %d bytes once it can be read", query, rec.Code, rec.Body.Len())
		}
	}
}

// A picture that can't be decoded has no version to keep.
func TestRouter_ArtworkFailureHasNoETag(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "poster.jpg"), []byte("not a picture"), 0o644); err != nil {
		t.Fatal(err)
	}
	router, _, tok := newTestRouter(t, dir)
	for _, query := range []string{"?w=300", "?v=1767000000000&w=300"} {
		for _, etag := range []string{"", "*"} {
			rec := artworkAsk(t, router, tok, "/artwork/poster.jpg"+query, etag)
			if rec.Code != http.StatusNotFound || rec.Header().Get("ETag") != "" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s: status %d, ETag %q, Cache-Control %q", query, rec.Code, rec.Header().Get("ETag"), rec.Header().Get("Cache-Control"))
			}
		}
	}
}
