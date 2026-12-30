//go:build integration

// An admin sets the picture of an album and of its artist in the web app, against a real Postgres,
// through the API's handlers, the production adapters, enricher and scanner. It stays, whatever the
// files get and whatever is looked up, until the admin wants the one from the files back.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_ChosenPictures
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

// A chosen poster of a film, a show or a season stays, too: when they are refreshed, when the show gets another
// order of episodes, when they are matched to another title, and with each scan, also when their folder has got
// another name. All else is looked up.
func TestIntegration_ChosenPictures_FilmsAndShows(t *testing.T) {
	for _, tc := range []struct {
		library, file string
		title, season string
	}{
		{"movie", "Alpha (2020)/Alpha (2020).mkv", "Alpha", ""},
		{"show", "Alpha/Season 01/Alpha - S01E01.mkv", "Alpha", ""},
		{"show", "Alpha/Season 01/Alpha - S01E01.mkv", "Alpha", "Season 1"},
	} {
		t.Run(strings.TrimSpace(tc.library+" "+tc.season), func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			svc, enricher, tmdb := f.withPictures()
			f.write(tc.file)
			f.scan()
			var top, item uuid.UUID
			f.one(&top, `SELECT id FROM media_items WHERE title = $1`, tc.title)
			if item = top; tc.season != "" {
				f.one(&item, `SELECT id FROM media_items WHERE title = $1`, tc.season)
			}
			poster := map[bool]string{true: "Alpha poster", false: "Alpha 1 poster"}[tc.season == ""]
			want := func(when, poster string) {
				t.Helper()
				var fanart string
				f.one(&fanart, `SELECT COALESCE(fanart_path, '') FROM media_items WHERE id = $1`, top)
				if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(fanart))); err != nil || filepath.Base(fanart) != "fanart.jpg" {
					t.Errorf("%s, the backdrop is %q, %v", when, fanart, err)
				}
				if got := f.shown(item); got != poster {
					t.Errorf("%s, the poster is %s, want %s", when, got, poster)
				}
			}
			want("at first", poster)
			if err := enricher.ChooseItemPoster(context.Background(), item, plate(t, "blue", 80)); err != nil {
				t.Fatal(err)
			}
			want("chosen", "blue")

			for range 2 {
				if err := enricher.EnrichItem(context.Background(), top); err != nil {
					t.Fatal(err)
				}
			}
			want("refreshed", "blue")
			if tc.library == "show" {
				if err := svc.SetShowEpisodeOrder(context.Background(), top, ptrTo("dvd")); err != nil {
					t.Fatal(err)
				}
				if err := enricher.EnrichItem(context.Background(), top); err != nil { // as the handler does
					t.Fatal(err)
				}
				want("with another order of episodes", "blue")
			}
			f.scan()
			f.reprobe()
			want("scanned", "blue")

			folder := strings.SplitN(tc.file, "/", 2)[0]
			if err := os.Rename(filepath.Join(f.root, folder), filepath.Join(f.root, folder+" [1080p]")); err != nil {
				t.Fatal(err)
			}
			folder += " [1080p]"
			f.scan()
			want("in a folder with another name", "blue")

			if err := enricher.MatchItem(context.Background(), top, tmdb.id("Zulu")); err != nil {
				t.Fatal(err)
			}
			want("matched to another title", "blue")
			var title string
			if f.one(&title, `SELECT title FROM media_items WHERE id = $1`, top); title != "Zulu" {
				t.Errorf("it is called %q", title)
			}
			if data, err := os.ReadFile(filepath.Join(f.root, folder, "fanart.jpg")); err != nil || string(data) != "Zulu fanart" {
				t.Errorf("the backdrop is %q, %v", data, err)
			}
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestIntegration_ChosenPictures(t *testing.T) {
	for _, byAddress := range []bool{false, true} {
		t.Run(fmt.Sprintf("by address %v", byAddress), func(t *testing.T) {
			f := newMissingFixture(t, "music")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
			enricher := scanner.NewEnricher(func() metadata.Agent { return nil },
				artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: plates{t}}), svc, func() []string { return []string{f.root} }, logger)
			enricher.SetMusicAgentFn(func() metadata.MusicAgent { return knowsNothing{} })
			enricher.SetAlbumCoverByMBIDFn(func() scanner.AlbumCoverByMBIDAgent { return greenArchive{} })
			f.sc = scanner.New(svc, enricher, manyReaders{}, logger)
			items := v1.NewItemHandler(svc, nil, nil, nil, nil, nil, nil, nil, logger).
				WithPosterPicker(enricher).
				WithFilePictures(filePictures{libraries: library.NewService(&libraryAdapter{q: f.q}, &libraryAdapter{q: f.q}, nil, logger), scanner: f.sc})
			api := chi.NewRouter()
			api.Post("/items/{id}/poster", items.ApplyPoster)
			api.Delete("/items/{id}/poster", items.ResetPoster)

			put := func(artist, picture string) (song string) {
				f.besides("Elton/artist.jpg", picture)
				f.besides("Elton/Blue Moves/cover.jpg", picture)
				for _, name := range []string{"01 Tonight", "02 Cage"} {
					song = f.putWith("Elton/Blue Moves/"+name, append(pressing("A1", name, "elton"), "ALBUM=Blue Moves", "ARTIST="+artist, "ALBUMARTIST="+artist)...)
				}
				return song
			}
			song := put("Elton Jon", "red")
			// The scan alone, as on a day with more new albums than can be looked up.
			f.sc = scanner.New(svc, nil, manyReaders{}, logger)
			f.scan()
			above := f.above(f.row(song).MediaItemID)
			album, artist := above[0], above[1]
			want := func(when, ofAlbum, ofArtist string) {
				t.Helper()
				if a, b := f.shown(album), f.shown(artist); a != ofAlbum || b != ofArtist {
					t.Errorf("%s, the album has %s and the artist %s, want %s and %s", when, a, b, ofAlbum, ofArtist)
				}
			}
			want("at first", "red", "red")

			do := func(method string, item uuid.UUID) (status int, code string) {
				t.Helper()
				body, kind := plate(t, "blue", 80), "image/jpeg"
				if byAddress {
					body, kind = []byte(`{"url":"http://pictures/blue"}`), "application/json"
				}
				req := httptest.NewRequest(method, "/items/"+item.String()+"/poster", bytes.NewReader(body))
				req.Header.Set("Content-Type", kind)
				req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: f.user, IsAdmin: true}))
				rec := httptest.NewRecorder()
				api.ServeHTTP(rec, req)
				var answer struct{ Error struct{ Code string } }
				if rec.Code != http.StatusNoContent {
					if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
						t.Fatal(err)
					}
				}
				return rec.Code, answer.Error.Code
			}
			for _, item := range []uuid.UUID{album, artist} {
				var before, after time.Time
				f.one(&before, `SELECT updated_at FROM media_items WHERE id = $1`, item)
				if status, code := do(http.MethodPost, item); status != http.StatusNoContent {
					t.Fatalf("status %d, %s", status, code)
				}
				if f.one(&after, `SELECT updated_at FROM media_items WHERE id = $1`, item); !after.After(before) {
					t.Error("clients don't notice another picture")
				}
			}
			want("set", "blue", "blue")
			if got := filepath.Dir(f.posterFile(artist)); got != filepath.Join(f.root, "Elton") {
				t.Errorf("the artist's lies in %s", got)
			}

			f.sc = scanner.New(svc, enricher, manyReaders{}, logger)
			if _, err := enricher.LookUpMusic(context.Background()); err != nil {
				t.Fatal(err)
			}
			want("looked up", "blue", "blue")
			for _, item := range []uuid.UUID{album, artist} {
				if err := enricher.EnrichItem(context.Background(), item); err != nil {
					t.Fatal(err)
				}
			}
			want("refreshed", "blue", "blue")
			put("Elton Jon", "green")
			f.scan()
			f.reprobe()
			want("with new pictures in the files", "blue", "blue")
			put("Elton John", "red")
			f.scan()
			want("with the artist's name corrected", "blue", "blue")
			var title string
			if f.one(&title, `SELECT title FROM media_items WHERE id = $1`, artist); title != "Elton John" {
				t.Fatalf("the artist is called %q", title)
			}

			for _, item := range []uuid.UUID{album, artist} {
				if status, code := do(http.MethodDelete, item); status != http.StatusNoContent {
					t.Fatalf("status %d, %s", status, code)
				}
			}
			want("back to the files", "red", "red")
			put("Elton John", "blue")
			f.scan()
			want("with new pictures in the files after that", "blue", "blue")

			f.choose(album)
			f.choose(artist)
			f.removeAll([]string{filepath.Join(f.root, "Elton", "artist.jpg"), filepath.Join(f.root, "Elton", "Blue Moves", "cover.jpg")})
			for _, item := range []uuid.UUID{album, artist} {
				if status, code := do(http.MethodDelete, item); status != http.StatusConflict || code != "NO_PICTURE_IN_FILES" {
					t.Errorf("without a picture in the files: status %d, %s", status, code)
				}
			}
			want("without one in the files", "chosen", "chosen")
		})
	}
}
