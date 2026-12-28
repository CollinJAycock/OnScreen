package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

// found is what a provider has under an id.
type found struct {
	title, original string
	year            int
}

// catalog answers a search with the title 7, and an id with what is under it.
type catalog struct {
	mockAgent
	byID     map[int]found
	noSearch bool // a search finds nothing
	nothing  bool // an id finds nothing, without an error
}

func (c *catalog) look(id int) (found, error) {
	f, ok := c.byID[id]
	if !ok && !c.nothing {
		return f, fmt.Errorf("%d: 404", id)
	}
	return f, nil
}

func (c *catalog) SearchMovie(context.Context, string, int) (*metadata.MovieResult, error) {
	if c.noSearch {
		return nil, errors.New("no confident match")
	}
	return &metadata.MovieResult{TMDBID: 7, Title: "Found by title", Summary: "found"}, nil
}

func (c *catalog) SearchTV(context.Context, string, int) (*metadata.TVShowResult, error) {
	if c.noSearch {
		return nil, errors.New("no confident match")
	}
	return &metadata.TVShowResult{TMDBID: 7, Title: "Found by title", Summary: "found", TVDBID: 70}, nil
}

func (c *catalog) RefreshMovie(_ context.Context, id int) (*metadata.MovieResult, error) {
	f, err := c.look(id)
	if err != nil || f == (found{}) {
		return nil, err
	}
	return &metadata.MovieResult{TMDBID: id, Title: f.title, OriginalTitle: f.original, Year: f.year, Summary: "found"}, nil
}

func (c *catalog) RefreshTV(_ context.Context, id int) (*metadata.TVShowResult, error) {
	f, err := c.look(id)
	if err != nil || f == (found{}) {
		return nil, err
	}
	return &metadata.TVShowResult{TMDBID: id, Title: f.title, OriginalTitle: f.original, FirstAirYear: f.year, Summary: "found", TVDBID: id * 10}, nil
}

// An id in the name of a film's or show's folder says which one it is. A search by
// title can find another one of that name.
func TestEnrich_ByTheIDInTheFoldersName(t *testing.T) {
	str := func(s string) *string { return &s }
	right := map[int]found{42: {"The Name", "", 2020}, 5: {"Matched", "", 1990}, 9: {"From the NFO", "", 1980}}
	for _, tc := range []struct {
		name     string
		folder   string
		byID     map[int]found
		item     media.Item // its title is "The Name"
		nfo      string
		byHand   bool
		nothing  bool
		noSearch bool
		want     int // the TMDB id; 0: nothing was found
	}{
		{name: "the id", folder: "The Name (2020) {tmdb-42}", byID: right, want: 42},
		{name: "written another way", folder: "The Name (2020) [tmdbid-42]", byID: right, want: 42},
		{name: "no id", folder: "The Name (2020)", byID: right, want: 7},
		{name: "another kind of id", folder: "The Name (2020) {imdb-tt42}", byID: right, want: 7},
		{name: "an id that TMDB doesn't know", folder: "The Name (2020) {tmdb-43}", byID: right, want: 7},
		{name: "an id without an answer", folder: "The Name (2020) {tmdb-43}", byID: right, nothing: true, want: 7},

		{name: "a title in another language", folder: "El Nombre (2020) {tmdb-42}", byID: map[int]found{42: {"Der Name", "Il Nome", 2020}}, want: 42},
		{name: "the original title", folder: "Il Nome (2010) {tmdb-42}", byID: map[int]found{42: {"Der Name", "Il Nome", 2020}}, want: 42},
		{name: "the original title, and only the file has a year", folder: "Il Nome {tmdb-42}", byID: map[int]found{42: {"Der Name", "Il Nome", 2020}}, item: media.Item{Year: ip(2010)}, want: 42},
		{name: "another title, and the file has another year", folder: "El Nombre {tmdb-42}", byID: map[int]found{42: {"Der Name", "", 2020}}, item: media.Item{Year: ip(2010)}, want: 7},
		{name: "the file's title", folder: "tn (2010) {tmdb-42}", byID: right, want: 42},
		{name: "another year", folder: "The Name (2010) {tmdb-42}", byID: right, want: 42},
		{name: "another title, and one year off", folder: "El Nombre (2021) {tmdb-42}", byID: map[int]found{42: {"Der Name", "", 2020}}, want: 42},
		{name: "another title, without a year", folder: "El Nombre {tmdb-42}", byID: map[int]found{42: {"Der Name", "", 2020}}, want: 42},
		{name: "another title, and a year that TMDB doesn't have", folder: "El Nombre (2020) {tmdb-42}", byID: map[int]found{42: {"Der Name", "", 0}}, want: 42},
		{name: "another title and another year", folder: "El Nombre (2010) {tmdb-42}", byID: map[int]found{42: {"Something Else", "", 2020}}, want: 7},
		{name: "another title and another year, and no other result", folder: "El Nombre (2010) {tmdb-42}", byID: map[int]found{42: {"Something Else", "", 2020}}, noSearch: true, want: 0},

		{name: "matched before with another id", folder: "The Name (2020) {tmdb-42}", byID: right, item: media.Item{TMDBID: ip(5), Summary: str("S")}, want: 5},
		{name: "matched before with an id that is gone", folder: "The Name (2020) {tmdb-42}", byID: right, item: media.Item{TMDBID: ip(6), Summary: str("S")}, want: 42},
		{name: "refreshed by hand", folder: "The Name (2020) {tmdb-42}", byID: right, byHand: true, want: 7},
		{name: "another id in the NFO", folder: "The Name (2020) {tmdb-42}", byID: right, nfo: `<uniqueid type="tmdb">9</uniqueid>`, want: 9},
	} {
		for _, itemType := range []string{"movie", "show", "show without seasons"} {
			t.Run(tc.name+", "+itemType, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), tc.folder)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				item, file, nfoName, nfoRoot := tc.item, filepath.Join(dir, "x.mkv"), "movie.nfo", "movie"
				item.ID, item.LibraryID, item.Type, item.Title = uuid.New(), uuid.New(), "movie", "The Name"
				if itemType != "movie" {
					item.Type, nfoName, nfoRoot = "show", "tvshow.nfo", "tvshow"
				}
				if itemType == "show" {
					file = filepath.Join(dir, "Season 01", "x.mkv")
				}
				if tc.nfo != "" {
					if err := os.WriteFile(filepath.Join(dir, nfoName), []byte("<"+nfoRoot+">"+tc.nfo+"</"+nfoRoot+">"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				updater := newMockUpdater()
				updater.items[item.ID] = &item
				ctx := context.Background()
				if tc.byHand {
					ctx = withForceReenrich(ctx)
				}
				looked := item
				e := newTestEnricher(&catalog{byID: tc.byID, nothing: tc.nothing, noSearch: tc.noSearch}, updater, nil)
				if err := e.Enrich(ctx, &looked, &media.File{FilePath: file}); err != nil {
					t.Fatal(err)
				}
				got := 0
				if len(updater.updateCalls) > 0 && updater.updateCalls[0].TMDBID != nil {
					got = *updater.updateCalls[0].TMDBID
				}
				if got != tc.want {
					t.Errorf("stored %+v, want the TMDB id %d", updater.updateCalls, tc.want)
				}
			})
		}
	}
}

// animeCatalog is AniList: it answers a search with the anime 8, and an id with
// what is under it.
type animeCatalog struct {
	stubAniListAgent
	byTitle  *metadata.TVShowResult
	byID     map[int]*metadata.TVShowResult
	searches int
}

func (c *animeCatalog) SearchAnime(context.Context, string, int) (*metadata.TVShowResult, error) {
	c.searches++
	if c.byTitle == nil {
		return nil, errors.New("not found")
	}
	r := *c.byTitle
	return &r, nil
}

func (c *animeCatalog) GetAnimeByID(_ context.Context, id int) (*metadata.TVShowResult, error) {
	r, ok := c.byID[id]
	if !ok {
		return nil, errors.New("404")
	}
	copied := *r
	return &copied, nil
}

// An anime library asks AniList first. What the folder's name says about either
// provider takes the place of a search there, and AniList's best guess has to be
// the show that TMDB has under the id.
func TestSearchShow_ByTheIDsInTheFoldersName(t *testing.T) {
	tmdb := map[int]found{42: {"The Name", "その名", 2020}}
	guess := &metadata.TVShowResult{AniListID: 8, Title: "The Name", OriginalTitle: "Sono Na", FirstAirYear: 2020, Summary: "AniList's"}
	anilist := map[int]*metadata.TVShowResult{80: {AniListID: 80, Title: "Sono Na", FirstAirYear: 2020, Summary: "AniList's, by id"}}
	for _, tc := range []struct {
		name     string
		folder   string
		anime    bool
		guess    *metadata.TVShowResult // what a search on AniList finds
		noSearch bool                   // a search on TMDB finds nothing
		tmdb     int
		anilist  int
		tvdb     int
		searches int // on AniList
	}{
		{"anime, without an id", "The Name (2020)", true, guess, false, 7, 8, 0, 1},
		{"anime, TMDB's id", "The Name (2020) {tmdb-42}", true, guess, false, 42, 8, 420, 1},
		{"anime, TMDB's id, and AniList has nothing", "The Name (2020) {tmdb-42}", true, nil, false, 42, 0, 420, 1},
		{"anime, TMDB's id, and AniList has another one", "The Name (2020) {tmdb-42}", true, &metadata.TVShowResult{AniListID: 9, Title: "The Other", FirstAirYear: 1999}, false, 42, 0, 420, 1},
		{"anime, TMDB's id, and AniList has it under another title", "The Name (2020) {tmdb-42}", true, &metadata.TVShowResult{AniListID: 9, Title: "Sono Na", FirstAirYear: 2020}, false, 42, 9, 420, 1},
		{"anime, an id that TMDB doesn't know", "The Name (2020) {tmdb-43}", true, guess, false, 7, 8, 0, 1},
		{"anime, AniList's id", "The Name (2020) [anilist-80]", true, guess, false, 7, 80, 0, 0},
		{"anime, both", "The Name (2020) {tmdb-42} {anilist-80}", true, guess, false, 42, 80, 420, 0},
		{"anime, an id that AniList doesn't know", "The Name (2020) {anilist-81}", true, guess, false, 7, 8, 0, 1},
		{"anime, AniList's id of another one", "The Other (1999) {anilist-80}", true, guess, false, 7, 8, 0, 1},

		{"TMDB's id", "The Name (2020) {tmdb-42}", false, guess, false, 42, 0, 420, 0},
		{"AniList's id, and TMDB finds it", "The Name (2020) {anilist-80}", false, guess, false, 7, 0, 70, 0},
		{"AniList's id, and TMDB doesn't", "El Nombre (2020) {anilist-80}", false, guess, true, 0, 80, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := &catalog{byID: tmdb, noSearch: tc.noSearch}
			al := &animeCatalog{byTitle: tc.guess, byID: anilist}
			e := NewEnricher(func() metadata.Agent { return agent }, nil, nil, nil, slog.Default())
			e.SetAniListFn(func() AniListAgent { return al })
			title, year := "The Name", 2020
			got := e.searchShow(context.Background(), agent, title, year, tc.anime, inFolderName(context.Background(), filepath.Join("tv", tc.folder), title, 0))
			if got == nil || got.TMDBID != tc.tmdb || got.AniListID != tc.anilist || got.TVDBID != tc.tvdb {
				t.Fatalf("got %+v, want TMDB %d, AniList %d, TVDB %d", got, tc.tmdb, tc.anilist, tc.tvdb)
			}
			if al.searches != tc.searches {
				t.Errorf("searched AniList %d times, want %d", al.searches, tc.searches)
			}
		})
	}
	t.Run("without AniList", func(t *testing.T) {
		agent := &catalog{byID: tmdb}
		e := NewEnricher(func() metadata.Agent { return agent }, nil, nil, nil, slog.Default())
		for _, fn := range []func() AniListAgent{nil, func() AniListAgent { return nil }} {
			e.SetAniListFn(fn)
			if got := e.searchShow(context.Background(), agent, "The Name", 2020, true, inFolderName(context.Background(), "The Name {anilist-80}", "The Name", 0)); got == nil || got.TMDBID != 7 {
				t.Errorf("got %+v, want what a search finds", got)
			}
		}
	})
}
