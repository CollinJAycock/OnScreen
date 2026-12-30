//go:build integration

// Somebody puts their own poster.jpg in the place of the one beside a film, a show, a season or a podcast, against
// a real Postgres, through the production adapters, media service, enricher and scanner. The item has another
// updated_at with the next scan, and clients load the picture again for that (?v= in its address).
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_ReplacedPictures
package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// swap puts a picture there that is as old as that.
func (f *missingFixture) swap(name, content string, age time.Duration) {
	f.t.Helper()
	path, at := filepath.Join(f.root, filepath.FromSlash(name)), time.Now().Add(-age)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		f.t.Fatal(err)
	}
}

// changes lists the items that change while do runs.
func (f *missingFixture) changes(do func()) (titles []string) {
	f.t.Helper()
	read := func() map[string]time.Time {
		rows, err := f.pool.Query(context.Background(), `SELECT title, updated_at FROM media_items WHERE library_id = $1 AND deleted_at IS NULL`, f.lib.ID)
		if err != nil {
			f.t.Fatal(err)
		}
		defer rows.Close()
		items := map[string]time.Time{}
		for rows.Next() {
			var title string
			var at time.Time
			if err := rows.Scan(&title, &at); err != nil {
				f.t.Fatal(err)
			}
			items[title] = at
		}
		return items
	}
	before := read()
	do()
	for title, at := range read() {
		if !at.Equal(before[title]) {
			titles = append(titles, title)
		}
	}
	slices.Sort(titles)
	return titles
}

func TestIntegration_ReplacedPictures(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name, library string
		files         []string
		picture, item string
	}{
		{"a film's poster", "movie", []string{"Alpha (2020)/Alpha (2020).mkv", "Bravo (2021)/Bravo (2021).mkv"}, "Alpha (2020)/poster.jpg", "Alpha"},
		{"a film's backdrop", "movie", []string{"Alpha (2020)/Alpha (2020).mkv", "Bravo (2021)/Bravo (2021).mkv"}, "Alpha (2020)/fanart.jpg", "Alpha"},
		{"a show's backdrop", "show", []string{"Alpha/Season 01/Alpha - S01E01.mkv", "Alpha/Season 02/Alpha - S02E01.mkv"}, "Alpha/fanart.jpg", "Alpha"},
		{"a season's poster", "show", []string{"Alpha/Season 01/Alpha - S01E01.mkv", "Alpha/Season 02/Alpha - S02E01.mkv"}, "Alpha/Season 01/poster.jpg", "Season 1"},
		{"a podcast's poster", "podcast", []string{"Alpha/2024-05-01 One.mp3", "Bravo/2024-05-01 Two.mp3"}, "Alpha/poster.jpg", "Alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			f.withPictures()
			for _, name := range tc.files {
				f.write(name)
			}
			f.scan()
			if tc.library == "podcast" { // as if they were subscribed to: that loads the picture of the feed
				f.swap("Alpha/poster.jpg", "at first", time.Minute)
				f.swap("Bravo/poster.jpg", "at first", time.Minute)
				f.exec(`UPDATE media_items SET poster_path = title || '/poster.jpg', updated_at = NOW() WHERE title IN ('Alpha', 'Bravo')`)
			}
			if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(tc.picture))); err != nil {
				t.Fatal(err)
			}
			restart := func() { f.withPictures() }
			want := func(when string, do func(), want ...string) {
				t.Helper()
				if got := f.changes(do); !slices.Equal(got, want) {
					t.Errorf("%s, these have changed: %q, want %q", when, got, want)
				}
			}
			// The pictures are the ones that the scan itself has loaded, and stored after that.
			want("scanned again", f.scan)
			restart()
			want("scanned after a restart", f.scan)
			want("scanned once more", f.scan)

			f.swap(tc.picture, "by hand", 0)
			want("with another picture", f.scan, tc.item)
			want("and after that", f.scan)
			f.swap(tc.picture, "by hand, with its old date", 400*day)
			want("with a picture that has an old date", f.scan, tc.item)
			want("and after that", f.scan)

			f.swap(tc.picture, "by hand, once more", 0)
			folder := strings.SplitN(tc.picture, "/", 2)[0]
			want("in a scan of the folder", func() { f.scanFolder(filepath.Join(f.root, folder, "x")) }, tc.item)
			want("in a full scan after that", f.scan)

			restart()
			f.swap(tc.picture, "while the server was off", 0)
			want("after a restart", f.scan, tc.item)
			restart()
			want("after another one", f.scan)
		})
	}
}
