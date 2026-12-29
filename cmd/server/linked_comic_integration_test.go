//go:build integration

// A link that somebody has planted beside a comic, against a real Postgres, through the
// production adapters, media service and scanner, and the routes that serve files.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_LinkedComic
package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/domain/media"
)

func TestIntegration_LinkedComic(t *testing.T) {
	const secret = "SECRET_KEY=not for you\n"
	for _, tc := range []struct {
		name    string
		real    string // the comic in the library; "" without one
		link    string
		planted bool // the link leads to the server's .env, else to another copy of the comic
	}{
		{"planted beside a comic", "Batman 01.cbz", "Batman 01.cbr", true},
		{"planted beside a comic, with a name that comes first", "Batman 01.cbz", "Batman 01.CBZ.cbr", true},
		{"planted alone", "", "Batman 01.cbz", true},
		{"a linked copy beside a comic", "Batman 01.cbz", "Batman 01.cbr", false},
		{"a linked comic", "", "Batman 01.cbz", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "book")
			outside := filepath.Join(f.away, "target")
			if tc.planted {
				writeOld(t, outside, []byte(secret))
			} else {
				writeOld(t, outside, comic(t, 3))
			}
			link := filepath.Join(f.root, tc.link)
			if err := os.Symlink(outside, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if tc.real != "" {
				writeOld(t, filepath.Join(f.root, tc.real), comic(t, 5))
			}
			f.scan()

			status, served := f.play(link)
			if want := map[bool]int{true: http.StatusNotFound, false: http.StatusOK}[tc.planted]; status != want {
				t.Errorf("the link is answered with %d and %d bytes, want %d", status, served, want)
			}
			if tc.real == "" && tc.planted {
				return
			}
			path := link
			if tc.real != "" {
				path = filepath.Join(f.root, tc.real)
				if status, _ := f.play(path); status != http.StatusOK {
					t.Errorf("the comic is answered with %d", status)
				}
			}
			// And the reader shows its pages.
			logger := slog.New(slog.DiscardHandler)
			pages := chi.NewRouter()
			pages.Get("/{id}/{n}", v1.NewBookHandler(media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger), logger).Page)
			for page := 1; page <= 3; page++ {
				req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/%s/%d", f.row(path).MediaItemID, page), nil)
				req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uuid.New(), IsAdmin: true}))
				rec := httptest.NewRecorder()
				pages.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || rec.Body.String() != "page" {
					t.Errorf("page %d is answered with %d and %q", page, rec.Code, rec.Body.String())
				}
			}
		})
	}
}
