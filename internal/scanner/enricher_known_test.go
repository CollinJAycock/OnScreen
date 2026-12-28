package scanner

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

// askedAgent answers a search with one film or show and an id with another.
type askedAgent struct {
	mockAgent
	byIDErr error
}

func (a *askedAgent) RefreshMovie(_ context.Context, id int) (*metadata.MovieResult, error) {
	return &metadata.MovieResult{TMDBID: id, Title: "By id", Summary: "by id"}, a.byIDErr
}
func (a *askedAgent) RefreshTV(_ context.Context, id int) (*metadata.TVShowResult, error) {
	return &metadata.TVShowResult{TMDBID: id, Title: "By id", Summary: "by id"}, a.byIDErr
}

// An item that has been matched is looked up by its id when it gets another
// file: it may have been matched by hand, or its title edited.
func TestEnrich_ByTheIDItHas(t *testing.T) {
	str := func(s string) *string { return &s }
	id := 42
	for _, tc := range []struct {
		name    string
		item    media.Item
		anime   bool
		byHand  bool
		byIDErr error
		want    string
	}{
		{name: "matched before", item: media.Item{TMDBID: &id, OriginalTitle: str("O")}, want: "by id"},
		{name: "matched before, no original title", item: media.Item{TMDBID: &id, Summary: str("S")}, want: "by id"},
		{name: "not matched", item: media.Item{Summary: str("S")}, want: "by title"},
		{name: "new, with an id that its folder hasn't got any more", item: media.Item{TMDBID: &id}, want: "by title"},
		{name: "the id is gone", item: media.Item{TMDBID: &id, OriginalTitle: str("O")}, byIDErr: errors.New("404"), want: "by title"},
		{name: "refreshed by hand", item: media.Item{TMDBID: &id, OriginalTitle: str("O")}, byHand: true, want: "by title"},
		{name: "anime", item: media.Item{TMDBID: &id, OriginalTitle: str("O")}, anime: true, want: "by title"},
		{name: "anime with an edited title", item: media.Item{TMDBID: &id, OriginalTitle: str("O"), LockedFields: []string{"title"}}, anime: true, want: "by id"},
	} {
		for _, itemType := range []string{"movie", "show"} {
			if itemType == "movie" && tc.anime {
				continue
			}
			t.Run(tc.name+", "+itemType, func(t *testing.T) {
				agent := &askedAgent{byIDErr: tc.byIDErr, mockAgent: mockAgent{
					searchMovieResult: &metadata.MovieResult{TMDBID: 7, Title: "By title", Summary: "by title"},
					searchTVResult:    &metadata.TVShowResult{TMDBID: 7, Title: "By title", Summary: "by title"},
				}}
				updater := newMockUpdater()
				item := tc.item
				item.ID, item.LibraryID, item.Type, item.Title = uuid.New(), uuid.New(), itemType, "Edited"
				updater.items[item.ID] = &item
				e := newTestEnricher(agent, updater, nil)
				if tc.anime {
					e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return animeLibrary{} })
				}
				ctx := context.Background()
				if tc.byHand {
					ctx = withForceReenrich(ctx)
				}
				looked := item
				if err := e.Enrich(ctx, &looked, &media.File{FilePath: filepath.Join(t.TempDir(), "Season 01", "x.mkv")}); err != nil {
					t.Fatal(err)
				}
				if len(updater.updateCalls) == 0 || updater.updateCalls[0].Summary == nil || *updater.updateCalls[0].Summary != tc.want {
					t.Fatalf("stored %+v, want what was found %s", updater.updateCalls, tc.want)
				}
			})
		}
	}
}

type animeLibrary struct{}

func (animeLibrary) IsLibraryAnime(context.Context, uuid.UUID) (bool, error) { return true, nil }
func (animeLibrary) IsLibraryManga(context.Context, uuid.UUID) (bool, error) { return false, nil }
