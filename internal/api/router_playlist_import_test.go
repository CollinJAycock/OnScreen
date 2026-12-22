package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/valkey"
)

// An M3U import can look up 10,000 file names and titles and always creates
// a playlist, so it has its own small per-user bucket instead of only the
// generic 1000/min session limit. Export and the rest of the playlist routes
// stay outside it.
func TestRouter_PlaylistImportHasOwnLimiter(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm, err := auth.NewTokenMaker(auth.DeriveKey32("test-secret-key-that-is-32-bytes!"))
	if err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	vc, err := valkey.New(context.Background(), "redis://"+mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vc.Close() })

	// No WithM3U: the import handler answers 404 once the limiter lets the
	// request through, which is all this test needs to tell the two apart.
	router := NewRouter(&Handlers{
		Auth:        v1.NewAuthHandler(nil, logger),
		Logger:      logger,
		Auth_mw:     middleware.NewAuthenticator(tm),
		RateLimiter: valkey.NewRateLimiter(vc, logger, nil),
		Playlists:   v1.NewPlaylistHandler(nil, logger),
	})
	token := func() string {
		tok, err := tm.IssueAccessToken(auth.Claims{UserID: uuid.New(), Username: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	alice, bob := token(), token()

	if playlistImportLimit.Limit >= middleware.SessionLimit.Limit {
		t.Fatalf("playlistImportLimit (%d) must be tighter than SessionLimit (%d)",
			playlistImportLimit.Limit, middleware.SessionLimit.Limit)
	}
	do := func(tok, method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(""))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < playlistImportLimit.Limit; i++ {
		rec := do(alice, http.MethodPost, "/api/v1/playlists/import")
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("import %d limited early", i)
		}
		if got := rec.Header().Get("X-RateLimit-Limit"); got != strconv.Itoa(playlistImportLimit.Limit) {
			t.Fatalf("X-RateLimit-Limit = %q, want the import limit %d", got, playlistImportLimit.Limit)
		}
	}
	if code := do(alice, http.MethodPost, "/api/v1/playlists/import").Code; code != http.StatusTooManyRequests {
		t.Errorf("import with a spent bucket = %d, want 429", code)
	}
	// Per user: another account still imports.
	if code := do(bob, http.MethodPost, "/api/v1/playlists/import").Code; code == http.StatusTooManyRequests {
		t.Errorf("another user's import = 429; the bucket must be per user")
	}
	// Export is not in the import bucket.
	rec := do(alice, http.MethodGet, "/api/v1/playlists/"+uuid.New().String()+"/export.m3u8")
	if rec.Code == http.StatusTooManyRequests ||
		rec.Header().Get("X-RateLimit-Limit") == strconv.Itoa(playlistImportLimit.Limit) {
		t.Errorf("export = %d (limit %q); it must stay on the session limit",
			rec.Code, rec.Header().Get("X-RateLimit-Limit"))
	}
}
