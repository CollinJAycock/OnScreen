//go:build integration

// Which picture films, shows and seasons have, against a real Postgres, through the
// production adapters, media service, scanner and artwork manager:
//
//   - each has its own, whatever else lies in its folder;
//   - titles that an older version gave one picture get their own by the scheduled job
//     for missing artwork, and nothing else about them changes.
//
// The metadata provider and its pictures are made up: nothing goes over the network.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_OwnPictures
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
	"github.com/onscreen/onscreen/internal/scheduler"
)

// ownPictures is a provider whose pictures say whose they are.
type ownPictures struct{ provider }

func (p ownPictures) SearchMovie(ctx context.Context, title string, _ int) (*metadata.MovieResult, error) {
	return p.RefreshMovie(ctx, p.id(title))
}
func (p ownPictures) RefreshMovie(ctx context.Context, id int) (*metadata.MovieResult, error) {
	r, err := p.provider.RefreshMovie(ctx, id)
	if err == nil {
		r.PosterURL, r.FanartURL = "http://pictures/"+r.Title+" poster", "http://pictures/"+r.Title+" fanart"
	}
	return r, err
}
func (p ownPictures) SearchTV(ctx context.Context, title string, _ int) (*metadata.TVShowResult, error) {
	return p.RefreshTV(ctx, p.id(title))
}
func (p ownPictures) RefreshTV(ctx context.Context, id int) (*metadata.TVShowResult, error) {
	r, err := p.provider.RefreshTV(ctx, id)
	if err == nil {
		r.PosterURL, r.FanartURL = "http://pictures/"+r.Title+" poster", "http://pictures/"+r.Title+" fanart"
	}
	return r, err
}
func (p ownPictures) GetSeason(_ context.Context, show, season int) (*metadata.SeasonResult, error) {
	return &metadata.SeasonResult{Number: season, Name: fmt.Sprintf("Season %d", season), PosterURL: fmt.Sprintf("http://pictures/%s %d poster", p.title(show), season)}, nil
}

// named answers each download with the picture's name.
type named struct{}

func (named) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(strings.TrimPrefix(r.URL.Path, "/"))), Request: r}, nil
}

func (f *missingFixture) withPictures() (*media.Service, *scanner.Enricher, ownPictures) {
	f.t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
	tmdb := ownPictures{provider{titles: &[]string{"no id"}}}
	enricher := scanner.NewEnricher(func() metadata.Agent { return tmdb },
		artwork.New(f.t.TempDir()).WithHTTPClient(&http.Client{Transport: named{}}), svc, func() []string { return []string{f.root} }, logger)
	f.sc = scanner.New(svc, enricher, manyReaders{}, logger)
	return svc, enricher, tmdb
}

// pictures lists the films, shows and seasons with the pictures that they show:
// "Show / Season 1: Show 1 poster". A picture that a title has no file for is "missing".
func (f *missingFixture) pictures() (out []string) {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT concat_ws(' / ', parent.title, mi.title), COALESCE(mi.poster_path, ''), COALESCE(mi.fanart_path, '')
		FROM media_items mi LEFT JOIN media_items parent ON parent.id = mi.parent_id
		WHERE mi.library_id = $1 AND mi.deleted_at IS NULL AND mi.type IN ('movie', 'show', 'season')`, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	content := func(rel string) string {
		if rel == "" {
			return ""
		}
		b, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(rel)))
		if err != nil {
			return "missing"
		}
		return string(b)
	}
	for rows.Next() {
		var title, poster, fanart string
		if err := rows.Scan(&title, &poster, &fanart); err != nil {
			f.t.Fatal(err)
		}
		line := title + ": " + content(poster)
		if fanart != "" {
			line += ", " + content(fanart)
		}
		out = append(out, line)
	}
	slices.Sort(out)
	return out
}

// thumbOf is the file with an episode's thumbnail.
func (f *missingFixture) thumbOf(episode uuid.UUID) string {
	f.t.Helper()
	var thumb string
	f.one(&thumb, `SELECT COALESCE(thumb_path, '') FROM media_items WHERE id = $1`, episode)
	return filepath.Join(f.root, filepath.FromSlash(thumb))
}

func (f *missingFixture) wantPictures(when string, want ...string) {
	f.t.Helper()
	slices.Sort(want)
	if got := f.pictures(); !slices.Equal(got, want) {
		f.t.Errorf("%s: the pictures are\n  %q, want\n  %q", when, got, want)
	}
}

var ownPictureCases = []struct {
	name, library string
	files         []string
	want          []string
	folders       map[string]string // the pictures of titles that have a folder to themselves
	shared        string            // what an older version made of it
	of            string            // the title whose picture they all had
}{
	{"films in the library's folder", "movie", []string{"Alpha (2020).mkv", "Bravo (2020).mkv"},
		[]string{"Alpha: Alpha poster, Alpha fanart", "Bravo: Bravo poster, Bravo fanart"}, nil,
		`UPDATE media_items SET poster_path = 'poster.jpg', fanart_path = 'fanart.jpg'`, "Bravo"},
	{"films in one folder", "movie", []string{"Box/Alpha (2020).mkv", "Box/Bravo (2020).mkv"},
		[]string{"Alpha: Alpha poster, Alpha fanart", "Bravo: Bravo poster, Bravo fanart"}, nil,
		`UPDATE media_items SET poster_path = 'Box/poster.jpg', fanart_path = 'Box/fanart.jpg'`, "Bravo"},
	{"a film and its extra", "movie", []string{"Alpha (2020)/Alpha (2020).mkv", "Alpha (2020)/Making of.mkv"},
		[]string{"Alpha: Alpha poster, Alpha fanart", "Making of: Making of poster, Making of fanart"}, map[string]string{"Alpha": "Alpha (2020)/poster.jpg"},
		`UPDATE media_items SET poster_path = 'Alpha (2020)/poster.jpg', fanart_path = 'Alpha (2020)/fanart.jpg'`, "Making of"},
	{"shows in one folder", "show", []string{"in/Alpha - S01E01.mkv", "in/Bravo - S01E01.mkv"},
		[]string{"Alpha: Alpha poster, Alpha fanart", "Alpha / Season 1: Alpha 1 poster", "Bravo: Bravo poster, Bravo fanart", "Bravo / Season 1: Bravo 1 poster"}, nil,
		`UPDATE media_items SET poster_path = 'in/poster.jpg', fanart_path = CASE WHEN type = 'show' THEN 'in/fanart.jpg' END WHERE type <> 'episode'`, "Bravo"},
	{"seasons", "show", []string{"Alpha/Season 01/Alpha - S01E01.mkv", "Alpha/Season 01/Alpha - S01E02.mkv", "Alpha/Season 02/Alpha - S02E01.mkv", "Alpha/Specials/Alpha - S00E01.mkv"},
		[]string{"Alpha: Alpha poster, Alpha fanart", "Alpha / Season 0: Alpha 0 poster", "Alpha / Season 1: Alpha 1 poster", "Alpha / Season 2: Alpha 2 poster"},
		map[string]string{"Alpha": "Alpha/poster.jpg", "Season 0": "Alpha/Specials/poster.jpg", "Season 1": "Alpha/Season 01/poster.jpg", "Season 2": "Alpha/Season 02/poster.jpg"},
		`UPDATE media_items SET poster_path = 'Alpha/Season 01/poster.jpg' WHERE type = 'season'`, "Alpha 0"},
	{"seasons without folders", "show", []string{"Alpha/Alpha - S01E01.mkv", "Alpha/Alpha - S02E01.mkv"},
		[]string{"Alpha: Alpha poster, Alpha fanart", "Alpha / Season 1: Alpha 1 poster", "Alpha / Season 2: Alpha 2 poster"}, map[string]string{"Alpha": "Alpha/poster.jpg"},
		`UPDATE media_items SET poster_path = 'Alpha/poster.jpg' WHERE type = 'season'`, "Alpha"},
}

func (f *missingFixture) wantFolders(when string, folders map[string]string) {
	f.t.Helper()
	for title, want := range folders {
		var got string
		f.one(&got, `SELECT COALESCE(poster_path, '') FROM media_items WHERE title = $1`, title)
		if got != want {
			f.t.Errorf("%s: the picture of %s is in %s, want %s", when, title, got, want)
		}
	}
}

func TestIntegration_OwnPictures_NewTitles(t *testing.T) {
	for _, tc := range ownPictureCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			_, enricher, tmdb := f.withPictures()
			for _, name := range tc.files {
				f.write(name)
			}
			f.scan()
			f.wantPictures("after the scan", tc.want...)
			f.wantFolders("after the scan", tc.folders)

			// Refreshed by hand, and matched to another title.
			var id uuid.UUID
			f.one(&id, `SELECT id FROM media_items WHERE title = 'Alpha'`)
			if err := enricher.EnrichItem(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			f.wantPictures("after a refresh", tc.want...)

			// Their folder gets another name. The pictures are in there, and nothing has to be looked up.
			if folder, rest, ok := strings.Cut(tc.files[0], "/"); ok {
				f.sc = f.newScanner(nil, oneByOne{})
				if err := os.Rename(filepath.Join(f.root, folder), filepath.Join(f.root, folder+" [1080p]")); err != nil {
					t.Fatal(err)
				}
				f.scan()
				f.wantPictures("in a folder with another name", tc.want...)
				thumb := f.thumbOf(f.row(filepath.Join(f.root, folder+" [1080p]", filepath.FromSlash(rest))).MediaItemID)
				if _, err := os.Stat(thumb); tc.library == "show" && err != nil {
					t.Errorf("the thumbnail of the first episode: %v", err)
				}
			}
			if err := enricher.MatchItem(context.Background(), id, tmdb.id("Zulu")); err != nil {
				t.Fatal(err)
			}
			for _, line := range f.pictures() {
				title, picture, _ := strings.Cut(line, ": ")
				if top, _, _ := strings.Cut(title, " / "); !strings.HasPrefix(picture, top) && !strings.Contains(title, " / ") {
					t.Errorf("after Fix Match, %s shows %q", title, picture)
				}
			}
		})
	}
}

func TestIntegration_OwnPictures_SharedOnes(t *testing.T) {
	for _, tc := range ownPictureCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			svc, enricher, _ := f.withPictures()
			for _, name := range tc.files {
				f.write(name)
			}
			f.scan()
			// As an older version left it: all have what was loaded for one of them.
			f.exec(tc.shared)
			f.exec(`UPDATE media_items SET last_enrich_attempted_at = NOW() - INTERVAL '2 days', summary = 'edited by hand' WHERE type <> 'episode'`)
			f.exec(`UPDATE media_items SET title = 'Our favourite' WHERE title = 'Bravo'`)
			for _, path := range f.jpgs() {
				if filepath.Base(filepath.Dir(path)) != "Alpha" { // the folder of a show, which had its own
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			var pictures []string
			f.one(&pictures, `SELECT array_agg(DISTINCT p) FROM media_items mi CROSS JOIN LATERAL (VALUES (mi.poster_path), (mi.fanart_path)) AS v(p) WHERE p IS NOT NULL`)
			for _, p := range pictures {
				path := filepath.Join(f.root, filepath.FromSlash(p))
				if _, err := os.Stat(path); err == nil {
					continue
				}
				if err := os.WriteFile(path, []byte(tc.of+" "+fileStem(p)), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			job := scheduler.NewRefreshMissingArtHandler(svc, enricher, slog.New(slog.NewTextHandler(io.Discard, nil))).WithSharedArt(enricher)
			for range 2 {
				if out, err := job.Run(context.Background(), nil); err != nil {
					t.Fatal(out, err)
				}
			}
			want := slices.Clone(tc.want)
			for i := range want {
				if title, picture, _ := strings.Cut(want[i], ": "); strings.HasPrefix(title, "Bravo") {
					want[i] = "Our favourite" + strings.TrimPrefix(title, "Bravo") + ": " + picture
				}
			}
			f.wantPictures("after the job", want...)
			f.wantFolders("after the job", tc.folders)
			var changed int
			f.one(&changed, `SELECT count(*) FROM media_items WHERE type <> 'episode' AND summary <> 'edited by hand'`)
			if changed > 0 {
				t.Errorf("%d titles have another summary", changed)
			}
			out, err := job.Run(context.Background(), []byte(`{"retry_after_hours": 0}`))
			if err != nil || out != "no items missing art" {
				t.Errorf("the job isn't done: %q, %v", out, err)
			}
			f.scan()
			f.wantPictures("after another scan", want...)
		})
	}
}

func fileStem(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

func (f *missingFixture) jpgs() (paths []string) {
	f.t.Helper()
	if err := filepath.WalkDir(f.root, func(path string, d os.DirEntry, err error) error {
		if err == nil && filepath.Ext(path) == ".jpg" {
			paths = append(paths, path)
		}
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	return paths
}
