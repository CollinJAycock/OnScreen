//go:build integration

// The TMDB id in the name of a film's or show's folder, against a real Postgres,
// through the production adapters, media service, scanner and enricher: a new film
// or show gets the metadata of that id, and not of what its title finds.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_FolderID
package main

import (
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

func TestIntegration_FolderID(t *testing.T) {
	for _, tc := range []struct{ name, library, folder, first, second, want string }{
		{"film", "movie", "Hero (2020) {tmdb-2}", "/Hero (2020).mkv", "/Hero (2020) 1080p.mkv", "Hero, the right one 2"},
		{"film without an id", "movie", "Hero (2020)", "/Hero (2020).mkv", "/Hero (2020) 1080p.mkv", "Hero 1"},
		{"film with an id that TMDB doesn't know", "movie", "Hero (2020) {tmdb-99}", "/Hero (2020).mkv", "/Hero (2020) 1080p.mkv", "Hero 1"},
		{"show", "show", "Hero {tmdb-2}", "/Season 01/Hero - S01E01.mkv", "/Season 02/Hero - S02E01.mkv", "Hero, the right one 2"},
		{"show without folders for its seasons", "show", "Hero {tmdb-2}", "/Hero - S01E01.mkv", "/Hero - S01E02.mkv", "Hero, the right one 2"},
		{"anime", "anime", "Hero {tmdb-2}", "/[A] Hero - 01.mkv", "/[A] Hero - 02.mkv", "Hero, the right one 2"},
		{"show with an id that TMDB doesn't know", "show", "Hero {tmdb-99}", "/Season 01/Hero - S01E01.mkv", "/Season 01/Hero - S01E02.mkv", "Hero 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
			tmdb := provider{titles: &[]string{"no id", "Hero", "Hero, the right one"}} // a search finds the first one
			enricher := scanner.NewEnricher(func() metadata.Agent { return tmdb },
				artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: pictures{}}), svc, func() []string { return []string{f.root} }, logger)
			f.sc = scanner.New(svc, enricher, trackTestConc{}, logger)

			top := func(path string) uuid.UUID {
				item := f.row(path).MediaItemID
				return append([]uuid.UUID{item}, f.above(item)...)[len(f.above(item))]
			}
			about := func(when string, item uuid.UUID) {
				t.Helper()
				var got string
				f.one(&got, `SELECT concat_ws(' ', title, tmdb_id) FROM media_items WHERE id = $1`, item)
				if got != tc.want {
					t.Errorf("%s: it is %q, want %q", when, got, tc.want)
				}
			}
			first := f.write(tc.folder + tc.first)
			f.scan()
			item := top(first)
			about("when it is new", item)
			second := f.write(tc.folder + tc.second)
			f.scan()
			if got := top(second); got != item {
				t.Error("the second file has another entry")
			}
			about("with a second file", item)
		})
	}
}
