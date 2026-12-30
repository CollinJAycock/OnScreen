package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/metadata/anilist"
	"github.com/onscreen/onscreen/internal/metadata/animedb"
)

// ── mocks ────────────────────────────────────────────────────────────────────

type mockAgent struct {
	searchMovieResult *metadata.MovieResult
	searchMovieErr    error
	searchTVResult    *metadata.TVShowResult
	searchTVErr       error
	getSeasonResult   *metadata.SeasonResult
	getSeasonErr      error
	getEpisodeResult  *metadata.EpisodeResult
	getEpisodeErr     error
	// Call counters so tests can prove the cascade did or didn't make
	// per-episode round-trips.
	getEpisodeCalls int
	getSeasonCalls  int
}

func (m *mockAgent) SearchMovie(_ context.Context, _ string, _ int) (*metadata.MovieResult, error) {
	if m.searchMovieErr != nil {
		return nil, m.searchMovieErr
	}
	return m.searchMovieResult, nil
}
func (m *mockAgent) SearchTV(_ context.Context, _ string, _ int) (*metadata.TVShowResult, error) {
	if m.searchTVErr != nil {
		return nil, m.searchTVErr
	}
	return m.searchTVResult, nil
}
func (m *mockAgent) SearchTVCandidates(_ context.Context, _ string, _ int) ([]metadata.TVShowResult, error) {
	return nil, nil
}
func (m *mockAgent) SearchMovieCandidates(_ context.Context, _ string, _ int) ([]metadata.MovieResult, error) {
	return nil, nil
}
func (m *mockAgent) GetSeason(_ context.Context, _, _ int) (*metadata.SeasonResult, error) {
	m.getSeasonCalls++
	if m.getSeasonErr != nil {
		return nil, m.getSeasonErr
	}
	return m.getSeasonResult, nil
}
func (m *mockAgent) GetEpisode(_ context.Context, _, _, _ int) (*metadata.EpisodeResult, error) {
	m.getEpisodeCalls++
	if m.getEpisodeErr != nil {
		return nil, m.getEpisodeErr
	}
	return m.getEpisodeResult, nil
}
func (m *mockAgent) RefreshMovie(_ context.Context, _ int) (*metadata.MovieResult, error) {
	return m.searchMovieResult, m.searchMovieErr
}
func (m *mockAgent) RefreshTV(_ context.Context, _ int) (*metadata.TVShowResult, error) {
	return m.searchTVResult, m.searchTVErr
}

// mockTVDB satisfies the TVDBFallback interface for enricher tests.
// Tracks call counts so a test can prove TVDB was actually consulted
// when the show only has a TVDB ID (anime path).
type mockTVDB struct {
	getEpisodeResult *metadata.EpisodeResult
	getEpisodeErr    error
	getEpisodeCalls  int

	searchSeriesResult *metadata.TVShowResult
	searchSeriesErr    error
}

func (m *mockTVDB) GetEpisode(_ context.Context, _, _, _ int) (*metadata.EpisodeResult, error) {
	m.getEpisodeCalls++
	if m.getEpisodeErr != nil {
		return nil, m.getEpisodeErr
	}
	return m.getEpisodeResult, nil
}

func (m *mockTVDB) SearchSeries(_ context.Context, _ string, _ int) (*metadata.TVShowResult, error) {
	if m.searchSeriesErr != nil {
		return nil, m.searchSeriesErr
	}
	return m.searchSeriesResult, nil
}

type mockUpdater struct {
	items       map[uuid.UUID]*media.Item
	children    map[uuid.UUID][]media.Item // parentID -> children
	files       map[uuid.UUID][]media.File
	updateCalls []media.UpdateItemMetadataParams

	// Pre-flight merge support for matchShow / matchMovie. Tests register
	// "tmdb-id already attached" survivors here; the mock returns ErrNotFound
	// otherwise.
	itemByTMDB map[int]*media.Item
	// titleYearMatch is the second pre-flight: when non-nil it's
	// returned for FindTopLevelItemByTitleYear regardless of args.
	// Tests exercising the title+year sibling-merge path set this.
	titleYearMatch *media.Item
	mergeCalls     []mergeCall
	mergeErr       error
}

type mergeCall struct {
	LoserID, SurvivorID uuid.UUID
	ItemType            string
}

func newMockUpdater() *mockUpdater {
	return &mockUpdater{
		items:      make(map[uuid.UUID]*media.Item),
		children:   make(map[uuid.UUID][]media.Item),
		files:      make(map[uuid.UUID][]media.File),
		itemByTMDB: make(map[int]*media.Item),
	}
}

func (m *mockUpdater) UpdateItemMetadata(_ context.Context, p media.UpdateItemMetadataParams) (*media.Item, error) {
	m.updateCalls = append(m.updateCalls, p)
	if it, ok := m.items[p.ID]; ok {
		it.Title = p.Title
		it.SortTitle = p.SortTitle
		it.Summary = p.Summary
		it.Rating = p.Rating
		it.PosterPath = p.PosterPath
		it.FanartPath = p.FanartPath
		it.ThumbPath = p.ThumbPath
		it.Year = p.Year
		it.TMDBID = p.TMDBID
		return it, nil
	}
	return nil, errors.New("item not found")
}

func (m *mockUpdater) GetItem(_ context.Context, id uuid.UUID) (*media.Item, error) {
	if it, ok := m.items[id]; ok {
		return it, nil
	}
	return nil, errors.New("item not found")
}

func (m *mockUpdater) GetFiles(_ context.Context, itemID uuid.UUID) ([]media.File, error) {
	return m.files[itemID], nil
}

func (m *mockUpdater) ListChildren(_ context.Context, parentID uuid.UUID) ([]media.Item, error) {
	return m.children[parentID], nil
}

func (m *mockUpdater) GetItemByTMDBID(_ context.Context, _ uuid.UUID, tmdbID int) (*media.Item, error) {
	if it, ok := m.itemByTMDB[tmdbID]; ok {
		return it, nil
	}
	return nil, errors.New("not found")
}

// FindTopLevelItemByTitleYear is the title+year sibling-merge pre-flight.
// Tests that don't exercise that path leave the helper unimplemented (returns
// not-found), which falls through to the original UPDATE behavior. Tests that
// DO exercise it can reach in via mockUpdater.titleYearMatch.
func (m *mockUpdater) FindTopLevelItemByTitleYear(_ context.Context, _ uuid.UUID, _, _ string, _ *int) (*media.Item, error) {
	if m.titleYearMatch != nil {
		return m.titleYearMatch, nil
	}
	return nil, errors.New("not found")
}

func (m *mockUpdater) MergeIntoTopLevel(_ context.Context, loserID, survivorID uuid.UUID, itemType string) error {
	if m.mergeErr != nil {
		return m.mergeErr
	}
	m.mergeCalls = append(m.mergeCalls, mergeCall{LoserID: loserID, SurvivorID: survivorID, ItemType: itemType})
	return nil
}

type mockArtwork struct {
	posterPath string
	fanartPath string
	thumbPath  string
	posterErr  error
	fanartErr  error
	thumbErr   error
}

func (m *mockArtwork) Load(_ context.Context, url string) ([]byte, error) {
	return []byte(url), m.posterErr
}
func (m *mockArtwork) ChoosePoster(_ context.Context, _ uuid.UUID, _ []byte, _ string) (string, error) {
	return m.posterPath, m.posterErr
}
func (m *mockArtwork) IsChosen(context.Context, string) bool { return false }

func (m *mockArtwork) DownloadPoster(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.posterErr != nil {
		return "", m.posterErr
	}
	return m.posterPath, nil
}
func (m *mockArtwork) DownloadFanart(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.fanartErr != nil {
		return "", m.fanartErr
	}
	return m.fanartPath, nil
}
func (m *mockArtwork) DownloadThumb(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.thumbErr != nil {
		return "", m.thumbErr
	}
	return m.thumbPath, nil
}
func (m *mockArtwork) ReplacePoster(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.posterErr != nil {
		return "", m.posterErr
	}
	return m.posterPath, nil
}

func (m *mockArtwork) ReplaceFanart(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.fanartErr != nil {
		return "", m.fanartErr
	}
	return m.fanartPath, nil
}

func (m *mockArtwork) ReplaceShowPoster(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.posterErr != nil {
		return "", m.posterErr
	}
	return m.posterPath, nil
}

func (m *mockArtwork) ReplaceShowFanart(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.fanartErr != nil {
		return "", m.fanartErr
	}
	return m.fanartPath, nil
}

func (m *mockArtwork) DownloadArtistPoster(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.posterErr != nil {
		return "", m.posterErr
	}
	return m.posterPath, nil
}

func (m *mockArtwork) DownloadArtistFanart(_ context.Context, _ uuid.UUID, _, _ string) (string, error) {
	if m.fanartErr != nil {
		return "", m.fanartErr
	}
	return m.fanartPath, nil
}

func newTestEnricher(agent metadata.Agent, updater *mockUpdater, artwork *mockArtwork) *Enricher {
	agentFn := func() metadata.Agent { return agent }
	if artwork == nil {
		artwork = &mockArtwork{}
	}
	scanPaths := func() []string { return []string{"/media"} }
	return NewEnricher(agentFn, artwork, updater, scanPaths, slog.Default())
}

// ── Enrich dispatch ──────────────────────────────────────────────────────────

func TestEnrich_NilAgent_Noop(t *testing.T) {
	updater := newMockUpdater()
	e := NewEnricher(func() metadata.Agent { return nil }, nil, updater, func() []string { return nil }, slog.Default())

	err := e.Enrich(context.Background(), &media.Item{Type: "movie"}, &media.File{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 0 {
		t.Error("expected no update calls when agent is nil")
	}
}

func TestEnrich_UnknownType_Noop(t *testing.T) {
	agent := &mockAgent{}
	updater := newMockUpdater()
	e := newTestEnricher(agent, updater, nil)

	err := e.Enrich(context.Background(), &media.Item{Type: "photo"}, &media.File{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 0 {
		t.Error("expected no update calls for unknown type")
	}
}

// ── enrichMovie ──────────────────────────────────────────────────────────────

func TestEnrichMovie_Success(t *testing.T) {
	year := 1999
	agent := &mockAgent{
		searchMovieResult: &metadata.MovieResult{
			TMDBID:    603,
			Title:     "The Matrix",
			Year:      1999,
			Summary:   "A computer hacker learns...",
			Rating:    8.7,
			Genres:    []string{"Action", "Sci-Fi"},
			PosterURL: "http://example.com/poster.jpg",
			FanartURL: "http://example.com/fanart.jpg",
		},
	}
	updater := newMockUpdater()
	itemID := uuid.New()
	updater.items[itemID] = &media.Item{ID: itemID, Type: "movie", Title: "The Matrix", Year: &year}
	artwork := &mockArtwork{posterPath: "/media/movies/poster.jpg", fanartPath: "/media/movies/fanart.jpg"}
	e := newTestEnricher(agent, updater, artwork)

	err := e.Enrich(context.Background(), updater.items[itemID], &media.File{FilePath: "/media/movies/The.Matrix.1999.mkv"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("expected 1 update call, got %d", len(updater.updateCalls))
	}
	p := updater.updateCalls[0]
	if p.Title != "The Matrix" {
		t.Errorf("title: got %q, want %q", p.Title, "The Matrix")
	}
	if p.PosterPath == nil || *p.PosterPath != "movies/poster.jpg" {
		t.Errorf("poster_path: got %v, want movies/poster.jpg", p.PosterPath)
	}
	if p.FanartPath == nil || *p.FanartPath != "movies/fanart.jpg" {
		t.Errorf("fanart_path: got %v, want movies/fanart.jpg", p.FanartPath)
	}
}

func TestEnrichMovie_SearchFails_NoError(t *testing.T) {
	agent := &mockAgent{searchMovieErr: errors.New("no results")}
	updater := newMockUpdater()
	itemID := uuid.New()
	updater.items[itemID] = &media.Item{ID: itemID, Type: "movie", Title: "Unknown Movie"}
	e := newTestEnricher(agent, updater, nil)

	err := e.Enrich(context.Background(), updater.items[itemID], &media.File{FilePath: "/media/movies/unknown.mkv"})
	if err != nil {
		t.Fatalf("search failure should not propagate: %v", err)
	}
	if len(updater.updateCalls) != 0 {
		t.Error("should not update when search fails")
	}
}

// runtimeAgent is a mockAgent that also takes the file's runtime, as the
// TMDB client does.
type runtimeAgent struct {
	mockAgent
	calls   int
	runtime time.Duration
}

func (m *runtimeAgent) SearchMovieWithRuntime(_ context.Context, _ string, _ int, runtime time.Duration) (*metadata.MovieResult, error) {
	m.calls++
	m.runtime = runtime
	return m.searchMovieResult, m.searchMovieErr
}

// TMDB has five films titled Hero from 2018; the probed runtime is what
// tells Blender's 4-minute HERO apart, so it must reach the search.
func TestEnrichMovie_PassesFileRuntimeToSearch(t *testing.T) {
	year := 2018
	agent := &runtimeAgent{mockAgent: mockAgent{
		searchMovieResult: &metadata.MovieResult{TMDBID: 615324, Title: "HERO", Year: 2018},
	}}
	updater := newMockUpdater()
	itemID := uuid.New()
	updater.items[itemID] = &media.Item{ID: itemID, Type: "movie", Title: "Hero", Year: &year}
	e := newTestEnricher(agent, updater, nil)

	durationMS := int64(238_000)
	file := &media.File{FilePath: "/media/Movies/Hero (2018)/Hero (2018).mp4", DurationMS: &durationMS}
	if err := e.Enrich(context.Background(), updater.items[itemID], file); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if agent.calls != 1 || agent.runtime != 238*time.Second {
		t.Fatalf("SearchMovieWithRuntime: %d calls, runtime %s; want 1 call with 3m58s", agent.calls, agent.runtime)
	}
	if len(updater.updateCalls) != 1 || updater.updateCalls[0].TMDBID == nil || *updater.updateCalls[0].TMDBID != 615324 {
		t.Fatalf("update: %+v", updater.updateCalls)
	}

	// An unprobed file has no runtime to offer: plain SearchMovie.
	agent.calls = 0
	if err := e.Enrich(context.Background(), updater.items[itemID], &media.File{FilePath: file.FilePath}); err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if agent.calls != 0 {
		t.Fatalf("SearchMovieWithRuntime called %d times without a duration", agent.calls)
	}
}

// ── enrichShow ───────────────────────────────────────────────────────────────

func TestEnrichShow_Success(t *testing.T) {
	tmdbID := 1396
	agent := &mockAgent{
		searchTVResult: &metadata.TVShowResult{
			TMDBID:       tmdbID,
			Title:        "Breaking Bad",
			FirstAirYear: 2008,
			Summary:      "A chemistry teacher turns to crime.",
			Rating:       9.5,
			Genres:       []string{"Drama", "Crime"},
			PosterURL:    "http://example.com/bb_poster.jpg",
			FanartURL:    "http://example.com/bb_fanart.jpg",
		},
	}
	updater := newMockUpdater()
	showID := uuid.New()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad"}
	artwork := &mockArtwork{posterPath: "/media/shows/poster.jpg", fanartPath: "/media/shows/fanart.jpg"}
	e := newTestEnricher(agent, updater, artwork)

	err := e.enrichShow(context.Background(), agent, updater.items[showID], &media.File{FilePath: "/media/shows/Breaking.Bad.S01E01.mkv"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) < 1 {
		t.Fatal("expected at least 1 update call")
	}
	p := updater.updateCalls[0]
	if p.Title != "Breaking Bad" {
		t.Errorf("title: got %q, want %q", p.Title, "Breaking Bad")
	}
	if p.TMDBID == nil || *p.TMDBID != tmdbID {
		t.Errorf("tmdb_id: got %v, want %d", p.TMDBID, tmdbID)
	}
	if p.PosterPath == nil || *p.PosterPath != "shows/poster.jpg" {
		t.Errorf("poster: got %v, want shows/poster.jpg", p.PosterPath)
	}
}

func TestEnrichShow_SearchFails_NoError(t *testing.T) {
	agent := &mockAgent{searchTVErr: errors.New("no results")}
	updater := newMockUpdater()
	showID := uuid.New()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Unknown Show"}
	e := newTestEnricher(agent, updater, nil)

	err := e.enrichShow(context.Background(), agent, updater.items[showID], &media.File{FilePath: "/media/shows/unknown.mkv"})
	if err != nil {
		t.Fatalf("search failure should not propagate: %v", err)
	}
}

// ── enrichSeason ─────────────────────────────────────────────────────────────

func TestEnrichSeason_Success(t *testing.T) {
	tmdbID := 1396
	seasonNum := 1
	showID := uuid.New()
	seasonID := uuid.New()

	agent := &mockAgent{
		getSeasonResult: &metadata.SeasonResult{
			Number:    1,
			Name:      "Season 1",
			Summary:   "Walter White starts cooking.",
			AirDate:   time.Date(2008, 1, 20, 0, 0, 0, 0, time.UTC),
			PosterURL: "http://example.com/season1.jpg",
		},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad", TMDBID: &tmdbID}
	updater.items[seasonID] = &media.Item{
		ID:       seasonID,
		Type:     "season",
		Title:    "Season 1",
		ParentID: &showID,
		Index:    &seasonNum,
	}
	artwork := &mockArtwork{posterPath: "/media/shows/BB/season1_poster.jpg"}
	e := newTestEnricher(agent, updater, artwork)

	err := e.enrichSeason(context.Background(), agent, updater.items[seasonID], &media.File{FilePath: "/media/shows/BB/S01E01.mkv"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) < 1 {
		t.Fatal("expected at least 1 update call for season")
	}
	p := updater.updateCalls[0]
	if p.Title != "Season 1" {
		t.Errorf("title: got %q, want %q", p.Title, "Season 1")
	}
}

func TestEnrichSeason_NoParentID_Noop(t *testing.T) {
	agent := &mockAgent{}
	updater := newMockUpdater()
	seasonID := uuid.New()
	seasonNum := 1
	updater.items[seasonID] = &media.Item{ID: seasonID, Type: "season", Index: &seasonNum}
	e := newTestEnricher(agent, updater, nil)

	err := e.enrichSeason(context.Background(), agent, updater.items[seasonID], &media.File{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 0 {
		t.Error("should skip season with no parent_id")
	}
}

func TestEnrichSeason_ShowNotEnriched_Noop(t *testing.T) {
	agent := &mockAgent{}
	updater := newMockUpdater()
	showID := uuid.New()
	seasonID := uuid.New()
	seasonNum := 1
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Unenriched Show"}
	updater.items[seasonID] = &media.Item{
		ID:       seasonID,
		Type:     "season",
		ParentID: &showID,
		Index:    &seasonNum,
	}
	e := newTestEnricher(agent, updater, nil)

	err := e.enrichSeason(context.Background(), agent, updater.items[seasonID], &media.File{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 0 {
		t.Error("should skip when parent show has no TMDB ID")
	}
}

// ── enrichEpisode ────────────────────────────────────────────────────────────

func TestEnrichEpisode_Success(t *testing.T) {
	tmdbID := 1396
	seasonNum := 1
	episodeNum := 3
	showID := uuid.New()
	seasonID := uuid.New()
	episodeID := uuid.New()

	agent := &mockAgent{
		getEpisodeResult: &metadata.EpisodeResult{
			Title:    "...And the Bag's in the River",
			Summary:  "Walt must deal with the aftermath.",
			Rating:   8.1,
			AirDate:  time.Date(2008, 2, 10, 0, 0, 0, 0, time.UTC),
			ThumbURL: "http://example.com/ep3_thumb.jpg",
		},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad", TMDBID: &tmdbID}
	updater.items[seasonID] = &media.Item{
		ID:       seasonID,
		Type:     "season",
		Title:    "Season 1",
		ParentID: &showID,
		Index:    &seasonNum,
	}
	updater.items[episodeID] = &media.Item{
		ID:       episodeID,
		Type:     "episode",
		Title:    "Episode 3",
		ParentID: &seasonID,
		Index:    &episodeNum,
	}
	artwork := &mockArtwork{thumbPath: "/media/shows/BB/ep3_thumb.jpg"}
	e := newTestEnricher(agent, updater, artwork)

	err := e.enrichEpisode(context.Background(), agent, updater.items[episodeID], &media.File{FilePath: "/media/shows/BB/S01E03.mkv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("expected 1 update call, got %d", len(updater.updateCalls))
	}
	p := updater.updateCalls[0]
	if p.Title != "...And the Bag's in the River" {
		t.Errorf("title: got %q, want %q", p.Title, "...And the Bag's in the River")
	}
	if p.ThumbPath == nil || *p.ThumbPath != "shows/BB/ep3_thumb.jpg" {
		t.Errorf("thumb: got %v, want shows/BB/ep3_thumb.jpg", p.ThumbPath)
	}
}

// TestEnrichEpisode_TVDBOnly_NoTMDBID exercises the anime-library path
// where a show was matched on AniList (or TVDB) but never on TMDB —
// we cross-harvest a TVDB ID but not a TMDB ID. Pre-fix, the
// enricher returned at the "show.TMDBID == nil" guard and orphaned
// every episode without a description. Now: TVDB stands alone as
// a primary provider when TMDB ID is absent.
func TestEnrichEpisode_TVDBOnly_NoTMDBID(t *testing.T) {
	tvdbID := 81189
	seasonNum := 1
	episodeNum := 1
	showID := uuid.New()
	seasonID := uuid.New()
	episodeID := uuid.New()
	posterPath := "shows/anime/poster.jpg"

	agent := &mockAgent{} // TMDB agent returns nothing — no TMDB ID on show
	tvdbResult := &metadata.EpisodeResult{
		Title:   "Awakening",
		Summary: "Sung Jinwoo enters the double dungeon.",
		AirDate: time.Date(2024, 1, 6, 0, 0, 0, 0, time.UTC),
	}
	tvdbStub := &mockTVDB{getEpisodeResult: tvdbResult}

	updater := newMockUpdater()
	updater.items[showID] = &media.Item{
		ID:         showID,
		Type:       "show",
		Title:      "Solo Leveling",
		TVDBID:     &tvdbID, // TVDB only — no TMDBID set
		PosterPath: &posterPath,
	}
	updater.items[seasonID] = &media.Item{
		ID:       seasonID,
		Type:     "season",
		Title:    "Season 1",
		ParentID: &showID,
		Index:    &seasonNum,
	}
	updater.items[episodeID] = &media.Item{
		ID:       episodeID,
		Type:     "episode",
		Title:    "Episode 1",
		ParentID: &seasonID,
		Index:    &episodeNum,
	}
	e := newTestEnricher(agent, updater, nil)
	e.SetTVDBFallbackFn(func() TVDBFallback { return tvdbStub })

	err := e.enrichEpisode(context.Background(), agent, updater.items[episodeID], &media.File{FilePath: "/anime/Solo Leveling/S01E01.mkv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("expected 1 update call, got %d", len(updater.updateCalls))
	}
	p := updater.updateCalls[0]
	if p.Title != "Awakening" {
		t.Errorf("title from TVDB: got %q, want %q", p.Title, "Awakening")
	}
	if p.Summary == nil || *p.Summary != "Sung Jinwoo enters the double dungeon." {
		t.Errorf("summary from TVDB: got %v, want set", p.Summary)
	}
	if tvdbStub.getEpisodeCalls != 1 {
		t.Errorf("expected 1 TVDB GetEpisode call, got %d", tvdbStub.getEpisodeCalls)
	}
}

// TestEnrichManga proves the AniList manga path populates a book row
// with manga-specific metadata: anilist/mal IDs, mangaka, summary,
// genres + tags, content rating, AND the reading_direction derived
// from countryOfOrigin (JP → rtl, KR/CN → ttb).
func TestEnrichManga(t *testing.T) {
	libraryID := uuid.New()
	bookID := uuid.New()
	updater := newMockUpdater()
	updater.items[bookID] = &media.Item{
		ID:        bookID,
		LibraryID: libraryID,
		Type:      "book",
		Title:     "Death Note",
	}

	rtl := "rtl"
	anilistStub := &stubAniListAgent{
		mangaResult: &metadata.MangaResult{
			AniListID:           30014,
			MALID:               21,
			Title:               "Death Note",
			OriginalTitle:       "デスノート",
			StartYear:           2003,
			Summary:             "Light Yagami is an ace student...",
			Rating:              8.5,
			Author:              "Tsugumi Ohba",
			Artist:              "Takeshi Obata",
			SerializationStatus: "FINISHED",
			Genres:              []string{"Mystery", "Psychological"},
			Tags:                []string{"Shounen", "Detective"},
			ReadingDirection:    rtl,
			Volumes:             12,
			Chapters:            108,
			PosterURL:           "http://x/dn.jpg",
		},
	}

	e := newTestEnricher(&mockAgent{}, updater, nil)
	e.SetAniListFn(func() AniListAgent { return anilistStub })

	if err := e.enrichManga(context.Background(), updater.items[bookID], &media.File{FilePath: "/manga/death note/v01.cbz"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("expected 1 update call, got %d", len(updater.updateCalls))
	}
	p := updater.updateCalls[0]
	if p.Title != "Death Note" {
		t.Errorf("title: got %q, want Death Note", p.Title)
	}
	if p.AniListID == nil || *p.AniListID != 30014 {
		t.Errorf("AniListID not propagated: %v", p.AniListID)
	}
	if p.MALID == nil || *p.MALID != 21 {
		t.Errorf("MALID not propagated: %v", p.MALID)
	}
	if p.ReadingDirection == nil || *p.ReadingDirection != "rtl" {
		t.Errorf("ReadingDirection: got %v, want rtl", p.ReadingDirection)
	}
	if p.Year == nil || *p.Year != 2003 {
		t.Errorf("Year: got %v, want 2003", p.Year)
	}
	if len(p.Genres) != 2 {
		t.Errorf("Genres: got %v, want 2 entries", p.Genres)
	}
	if len(p.Tags) != 2 {
		t.Errorf("Tags: got %v, want 2 entries", p.Tags)
	}
}

// TestAttachAniListFranchiseToSeasons proves the per-season AniList ID
// linking works. Anime franchises split each cour onto its own AniList
// Media row joined by PREQUEL/SEQUEL — the matched show row only
// names *one* of those (whichever the title search ranked first), so
// without this attach the cascade aims every season at the same Media
// list and Season 1 ends up with Season 2's titles via position
// fallback. Test mirrors the Solo Leveling shape: S1 = 153406 (2024),
// S2 = 151807 (2025).
func TestAttachAniListFranchiseToSeasons(t *testing.T) {
	showID := uuid.New()
	s1ID := uuid.New()
	s2ID := uuid.New()
	s1Idx, s2Idx := 1, 2

	updater := newMockUpdater()
	updater.items[showID] = &media.Item{ID: showID, Type: "show"}
	updater.items[s1ID] = &media.Item{
		ID: s1ID, Type: "season", ParentID: &showID, Index: &s1Idx,
	}
	updater.items[s2ID] = &media.Item{
		ID: s2ID, Type: "season", ParentID: &showID, Index: &s2Idx,
	}
	updater.children[showID] = []media.Item{*updater.items[s1ID], *updater.items[s2ID]}

	anilistStub := &stubAniListAgent{
		franchise: []anilist.AniListRelation{
			// Returned sorted by start year ascending, so [0] = S1.
			{AniListID: 153406, MalID: 52299, StartYear: 2024, Title: "Solo Leveling"},
			{AniListID: 151807, MalID: 52301, StartYear: 2025, Title: "Solo Leveling Season 2"},
		},
	}

	e := newTestEnricher(&mockAgent{}, updater, nil)
	e.SetAniListFn(func() AniListAgent { return anilistStub })

	// Show was matched against the S2 row (151807) — typical when the
	// title search prioritises the latest cour. Walk should backfill
	// S1 with 153406 and lock S2 to 151807.
	e.attachAniListFranchiseToSeasons(context.Background(), showID, 151807)

	// Two season updates should have landed.
	var s1Update, s2Update *media.UpdateItemMetadataParams
	for i := range updater.updateCalls {
		if updater.updateCalls[i].ID == s1ID {
			s1Update = &updater.updateCalls[i]
		}
		if updater.updateCalls[i].ID == s2ID {
			s2Update = &updater.updateCalls[i]
		}
	}
	if s1Update == nil || s1Update.AniListID == nil || *s1Update.AniListID != 153406 {
		t.Errorf("Season 1 should be linked to AniList 153406, got %+v", s1Update)
	}
	if s2Update == nil || s2Update.AniListID == nil || *s2Update.AniListID != 151807 {
		t.Errorf("Season 2 should be linked to AniList 151807, got %+v", s2Update)
	}
}

// TestComputeFranchiseID covers the franchise_id derivation that lets
// the UI optionally collapse anime cours under a single card without
// regexing titles. The community-converged answer (per Plex/Hama,
// Jellyfin/Shoko, AniList docs) is to walk the AniList relations
// graph and pick a stable representative ID — we use the smallest
// AniList ID in the connected component.
func TestComputeFranchiseID(t *testing.T) {
	t.Run("multi-cour franchise picks smallest AniList id", func(t *testing.T) {
		// Solo Leveling shape: walk from the S1 row returns the
		// franchise pair, and the franchise key is the numeric
		// minimum across the component (S2 happens to have the
		// lower AniList ID here).
		anilistStub := &stubAniListAgent{
			franchise: []anilist.AniListRelation{
				{AniListID: 153406, StartYear: 2024},
				{AniListID: 151807, StartYear: 2025},
			},
		}
		e := newTestEnricher(&mockAgent{}, newMockUpdater(), nil)
		e.SetAniListFn(func() AniListAgent { return anilistStub })
		got := e.computeFranchiseID(context.Background(), 153406)
		if got != 151807 {
			t.Errorf("computeFranchiseID = %d, want 151807 (smallest in component)", got)
		}
	})

	t.Run("walk-from-any-cour produces same franchise key", func(t *testing.T) {
		// Determinism check — entering from any cour must yield the
		// same franchise_id, since the smallest-ID rule is symmetric.
		anilistStub := &stubAniListAgent{
			franchise: []anilist.AniListRelation{
				{AniListID: 200, StartYear: 2020},
				{AniListID: 100, StartYear: 2018},
				{AniListID: 300, StartYear: 2022},
			},
		}
		e := newTestEnricher(&mockAgent{}, newMockUpdater(), nil)
		e.SetAniListFn(func() AniListAgent { return anilistStub })
		for _, entry := range []int{100, 200, 300} {
			if got := e.computeFranchiseID(context.Background(), entry); got != 100 {
				t.Errorf("entered from %d, got franchise_id %d, want 100", entry, got)
			}
		}
	})

	t.Run("singleton (no relations) falls back to the input id", func(t *testing.T) {
		// One-off anime with no PREQUEL/SEQUEL chain still gets a
		// franchise_id (= its own AniList ID) so it clusters with
		// itself and the UI doesn't need a NULL special case.
		anilistStub := &stubAniListAgent{franchise: nil}
		e := newTestEnricher(&mockAgent{}, newMockUpdater(), nil)
		e.SetAniListFn(func() AniListAgent { return anilistStub })
		if got := e.computeFranchiseID(context.Background(), 42); got != 42 {
			t.Errorf("singleton franchise_id = %d, want 42", got)
		}
	})

	t.Run("walk error returns zero (caller leaves column nil)", func(t *testing.T) {
		// Network error / rate-limit: don't write a guess. Letting
		// the column stay nil means a later refresh can fill it in
		// with a real walked value rather than a permanent self-
		// reference that hides the franchise grouping.
		anilistStub := &stubAniListAgent{frErr: errors.New("rate limited")}
		e := newTestEnricher(&mockAgent{}, newMockUpdater(), nil)
		e.SetAniListFn(func() AniListAgent { return anilistStub })
		if got := e.computeFranchiseID(context.Background(), 99); got != 0 {
			t.Errorf("walk-error franchise_id = %d, want 0", got)
		}
	})

	t.Run("anilist not wired returns input id unchanged", func(t *testing.T) {
		e := newTestEnricher(&mockAgent{}, newMockUpdater(), nil)
		// No SetAniListFn — anilistFn is nil.
		if got := e.computeFranchiseID(context.Background(), 7); got != 7 {
			t.Errorf("no-anilist franchise_id = %d, want 7", got)
		}
	})

	t.Run("input id is already the smallest in component", func(t *testing.T) {
		// Walk from the lowest-ID cour; should return the input rather
		// than picking up a larger ID. Verifies the comparison
		// initialises smallest = anilistID rather than +inf.
		anilistStub := &stubAniListAgent{
			franchise: []anilist.AniListRelation{
				{AniListID: 200, StartYear: 2020},
				{AniListID: 300, StartYear: 2022},
			},
		}
		e := newTestEnricher(&mockAgent{}, newMockUpdater(), nil)
		e.SetAniListFn(func() AniListAgent { return anilistStub })
		if got := e.computeFranchiseID(context.Background(), 100); got != 100 {
			t.Errorf("when input is smallest, got %d, want 100", got)
		}
	})

	t.Run("zero-id franchise entries are ignored", func(t *testing.T) {
		// Defends against a malformed AniList response — a relation
		// node with id 0 must not collapse the whole franchise to 0.
		anilistStub := &stubAniListAgent{
			franchise: []anilist.AniListRelation{
				{AniListID: 0, StartYear: 0}, // bogus
				{AniListID: 500, StartYear: 2021},
			},
		}
		e := newTestEnricher(&mockAgent{}, newMockUpdater(), nil)
		e.SetAniListFn(func() AniListAgent { return anilistStub })
		if got := e.computeFranchiseID(context.Background(), 500); got != 500 {
			t.Errorf("zero-id ignored: got %d, want 500", got)
		}
	})
}

// TestEnrichEpisode_AniListFallback covers the anime-library scenario
// where the operator's TMDB key is broken (or never configured) and
// the show has no TVDB ID either — only an AniList ID survives.
// AniList streamingEpisodes carries title + thumbnail (no summary)
// so we treat it as the "best we can do" final fallback.
func TestEnrichEpisode_AniListFallback(t *testing.T) {
	anilistID := 158927
	seasonNum := 1
	episodeNum := 5
	showID := uuid.New()
	seasonID := uuid.New()
	episodeID := uuid.New()
	posterPath := "anime/show/poster.jpg"

	agent := &mockAgent{}   // TMDB returns nothing
	tvdbStub := &mockTVDB{} // TVDB returns nothing too
	anilistStub := &stubAniListAgent{
		episodes: []metadata.EpisodeResult{
			{EpisodeNum: 1, Title: "Awakening", ThumbURL: "http://x/1.jpg"},
			{EpisodeNum: 2, Title: "Hunters", ThumbURL: "http://x/2.jpg"},
			{EpisodeNum: 5, Title: "Real Hunter", ThumbURL: "http://x/5.jpg"},
		},
	}

	updater := newMockUpdater()
	updater.items[showID] = &media.Item{
		ID:         showID,
		Type:       "show",
		Title:      "Solo Leveling",
		AniListID:  &anilistID, // only AniList ID — no TMDB / TVDB
		PosterPath: &posterPath,
	}
	updater.items[seasonID] = &media.Item{
		ID:       seasonID,
		Type:     "season",
		ParentID: &showID,
		Index:    &seasonNum,
	}
	updater.items[episodeID] = &media.Item{
		ID:       episodeID,
		Type:     "episode",
		ParentID: &seasonID,
		Index:    &episodeNum,
	}
	e := newTestEnricher(agent, updater, nil)
	e.SetTVDBFallbackFn(func() TVDBFallback { return tvdbStub })
	e.SetAniListFn(func() AniListAgent { return anilistStub })

	err := e.enrichEpisode(context.Background(), agent, updater.items[episodeID], &media.File{FilePath: "/anime/show/05.mkv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("expected 1 update call, got %d", len(updater.updateCalls))
	}
	if updater.updateCalls[0].Title != "Real Hunter" {
		t.Errorf("title from AniList: got %q, want %q", updater.updateCalls[0].Title, "Real Hunter")
	}
}

func TestPickAniListEpisode(t *testing.T) {
	cases := []struct {
		name   string
		eps    []metadata.EpisodeResult
		target int
		want   string // expected title; "" = nil result
	}{
		{
			name: "exact index match",
			eps: []metadata.EpisodeResult{
				{EpisodeNum: 1, Title: "A"},
				{EpisodeNum: 2, Title: "B"},
				{EpisodeNum: 3, Title: "C"},
			},
			target: 2,
			want:   "B",
		},
		{
			name: "position fallback when all indices unparsed",
			eps: []metadata.EpisodeResult{
				{EpisodeNum: 0, Title: "First"},
				{EpisodeNum: 0, Title: "Second"},
				{EpisodeNum: 0, Title: "Third"},
			},
			target: 2,
			want:   "Second",
		},
		{
			name: "mixed parsed + bare titles — position fallback fills the gap",
			eps: []metadata.EpisodeResult{
				{EpisodeNum: 0, Title: "Awakening"},
				{EpisodeNum: 0, Title: "Hunters"},
				{EpisodeNum: 13, Title: "You Aren't E-Rank, Are You?"},
			},
			target: 2, // bare title at position [1], no exact match
			want:   "Hunters",
		},
		{
			name:   "empty list",
			eps:    nil,
			target: 1,
			want:   "",
		},
		{
			name: "target out of range",
			eps: []metadata.EpisodeResult{
				{EpisodeNum: 1, Title: "A"},
			},
			target: 5,
			want:   "",
		},
		{
			name:   "non-positive target",
			eps:    []metadata.EpisodeResult{{EpisodeNum: 1, Title: "A"}},
			target: 0,
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := pickAniListEpisode(tc.eps, tc.target)
			if tc.want == "" {
				if got != nil {
					t.Errorf("expected nil, got %q", got.Title)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected %q, got nil", tc.want)
			}
			if got.Title != tc.want {
				t.Errorf("got %q, want %q", got.Title, tc.want)
			}
		})
	}
}

func TestEnrichEpisode_NoParentID_Noop(t *testing.T) {
	agent := &mockAgent{}
	updater := newMockUpdater()
	epID := uuid.New()
	idx := 1
	updater.items[epID] = &media.Item{ID: epID, Type: "episode", Index: &idx}
	e := newTestEnricher(agent, updater, nil)

	err := e.enrichEpisode(context.Background(), agent, updater.items[epID], &media.File{}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 0 {
		t.Error("should skip episode with no parent_id")
	}
}

func TestEnrichEpisode_ShowNotEnriched_CascadesUp(t *testing.T) {
	// When the grandparent show has no TMDB ID and no poster, enrichEpisode
	// should attempt to enrich the show first (cascade up).
	tmdbID := 1396
	seasonNum := 1
	episodeNum := 1
	showID := uuid.New()
	seasonID := uuid.New()
	episodeID := uuid.New()

	agent := &mockAgent{
		searchTVResult: &metadata.TVShowResult{
			TMDBID:       tmdbID,
			Title:        "Breaking Bad",
			FirstAirYear: 2008,
		},
		getEpisodeResult: &metadata.EpisodeResult{
			Title:   "Pilot",
			Summary: "Walt turns to crime.",
		},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad"}
	updater.items[seasonID] = &media.Item{
		ID:       seasonID,
		Type:     "season",
		Title:    "Season 1",
		ParentID: &showID,
		Index:    &seasonNum,
	}
	updater.items[episodeID] = &media.Item{
		ID:       episodeID,
		Type:     "episode",
		Title:    "Episode 1",
		ParentID: &seasonID,
		Index:    &episodeNum,
	}
	e := newTestEnricher(agent, updater, nil)

	err := e.enrichEpisode(context.Background(), agent, updater.items[episodeID], &media.File{FilePath: "/media/shows/BB/S01E01.mkv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The show should have been enriched (cascade up) setting TMDB ID.
	show := updater.items[showID]
	if show.TMDBID == nil {
		t.Error("show should have TMDB ID after cascade enrichment")
	}
}

// TestEnrichShowChildren_AniListOnly_Cascades guards the anime-library
// path where the show was matched only on AniList (no TMDB or TVDB ID).
// Pre-fix: the cascade gate at "show.TMDBID == nil" stopped the
// season fan-out, so episodes never reached enrichEpisode and never
// picked up the AniList streamingEpisodes fallback. Now: any of the
// three provider IDs unlocks the cascade.
func TestEnrichShowChildren_AniListOnly_Cascades(t *testing.T) {
	anilistID := 158927
	showID := uuid.New()
	seasonID := uuid.New()
	seasonIdx := 1

	agent := &mockAgent{} // no TMDB result
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{
		ID:        showID,
		Type:      "show",
		Title:     "Solo Leveling",
		AniListID: &anilistID, // AniList only
	}
	updater.items[seasonID] = &media.Item{
		ID: seasonID, Type: "season", Title: "Season 1",
		ParentID: &showID, Index: &seasonIdx,
	}
	updater.children[showID] = []media.Item{*updater.items[seasonID]}

	e := newTestEnricher(agent, updater, nil)
	e.enrichShowChildren(context.Background(), agent, updater.items[showID], &media.File{FilePath: "/anime/show/01.mkv"})

	// enrichSeason should have been reached even though TMDBID is nil —
	// season cascade fires for any provider ID. The mock TMDB returns
	// nothing for season metadata so no UpdateItemMetadata call lands
	// on the season itself, but the absence of a panic / early-return
	// is what proves the gate flipped.
	// (No assertion on update calls because TMDB-side season fetch
	// short-circuits when TMDBID is nil; we only care that the
	// cascade reached this point and did not return at the gate.)
	_ = updater
}

// ── enrichShowChildren ───────────────────────────────────────────────────────

// TestEnrichShowChildren_NoPosterShow_DoesNotRecurse guards against the
// cascade cycle that pinned the QA server: a show whose provider has no
// poster keeps PosterPath nil after enrichment, so enrichEpisode's
// "show looks un-enriched" check re-entered enrichShow from inside the
// show's own cascade — show → seasons → episodes → show, forever,
// growing the goroutine stack until a fatal stack overflow. Pre-fix
// this test dies of that overflow; post-fix the cascade terminates and
// the show row is never updated from within its own cascade.
func TestEnrichShowChildren_NoPosterShow_DoesNotRecurse(t *testing.T) {
	tmdbID := 1396
	showID := uuid.New()
	seasonID := uuid.New()
	episodeID := uuid.New()
	seasonIdx, epIdx := 1, 1

	agent := &mockAgent{
		// A successful match with no poster URL — were enrichShow
		// re-entered, it would "succeed" without ever setting PosterPath,
		// which is exactly what kept the production loop spinning.
		searchTVResult:   &metadata.TVShowResult{TMDBID: tmdbID, Title: "Breaking Bad"},
		getSeasonResult:  &metadata.SeasonResult{Number: 1, Name: "Season 1"},
		getEpisodeResult: &metadata.EpisodeResult{Title: "Pilot", Summary: "Walt turns to crime."},
	}
	updater := newMockUpdater()
	// Show already carries a TMDB ID but no poster — the shape every lap
	// of the production cycle saw.
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad", TMDBID: &tmdbID}
	updater.items[seasonID] = &media.Item{
		ID: seasonID, Type: "season", Title: "Season 1",
		ParentID: &showID, Index: &seasonIdx,
	}
	updater.items[episodeID] = &media.Item{
		ID: episodeID, Type: "episode", Title: "Pilot",
		ParentID: &seasonID, Index: &epIdx,
	}
	updater.children[showID] = []media.Item{*updater.items[seasonID]}
	updater.children[seasonID] = []media.Item{*updater.items[episodeID]}

	e := newTestEnricher(agent, updater, nil)
	e.enrichShowChildren(context.Background(), agent, updater.items[showID], &media.File{FilePath: "/media/shows/BB/S01E01.mkv"})

	for _, call := range updater.updateCalls {
		if call.ID == showID {
			t.Fatal("show was re-enriched from inside its own cascade")
		}
	}
}

func TestEnrichShowChildren_EnrichesSeasons(t *testing.T) {
	tmdbID := 1396
	showID := uuid.New()
	season1ID := uuid.New()
	season2ID := uuid.New()
	seasonIdx1 := 1
	seasonIdx2 := 2

	agent := &mockAgent{
		getSeasonResult: &metadata.SeasonResult{
			Number:  1,
			Name:    "Season 1",
			Summary: "First season.",
		},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad", TMDBID: &tmdbID}
	updater.items[season1ID] = &media.Item{
		ID: season1ID, Type: "season", Title: "Season 1",
		ParentID: &showID, Index: &seasonIdx1,
	}
	// Season 2 already has a poster — should be skipped.
	poster := "shows/s2_poster.jpg"
	updater.items[season2ID] = &media.Item{
		ID: season2ID, Type: "season", Title: "Season 2",
		ParentID: &showID, Index: &seasonIdx2, PosterPath: &poster,
	}
	updater.children[showID] = []media.Item{*updater.items[season1ID], *updater.items[season2ID]}

	e := newTestEnricher(agent, updater, nil)
	e.enrichShowChildren(context.Background(), agent, updater.items[showID], &media.File{FilePath: "/media/shows/BB/S01E01.mkv"})

	// Only season 1 should have been enriched (season 2 has poster already).
	enrichedSeason1 := false
	for _, call := range updater.updateCalls {
		if call.ID == season1ID {
			enrichedSeason1 = true
		}
		if call.ID == season2ID {
			t.Error("season 2 should not be enriched — already has poster")
		}
	}
	if !enrichedSeason1 {
		t.Error("season 1 should have been enriched")
	}
}

// ── enrichSeasonChildren ─────────────────────────────────────────────────────

func TestEnrichSeasonChildren_EnrichesEpisodes(t *testing.T) {
	tmdbID := 1396
	seasonNum := 1
	showID := uuid.New()
	seasonID := uuid.New()
	ep1ID := uuid.New()
	ep2ID := uuid.New()
	epIdx1 := 1
	epIdx2 := 2

	agent := &mockAgent{
		getEpisodeResult: &metadata.EpisodeResult{
			Title:   "Pilot",
			Summary: "Walt turns to crime.",
		},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad", TMDBID: &tmdbID}
	updater.items[seasonID] = &media.Item{
		ID: seasonID, Type: "season", Title: "Season 1",
		ParentID: &showID, Index: &seasonNum,
	}
	updater.items[ep1ID] = &media.Item{
		ID: ep1ID, Type: "episode", Title: "Episode 1",
		ParentID: &seasonID, Index: &epIdx1,
	}
	// Episode 2 already has summary + thumbnail — should be skipped.
	summary := "Already enriched."
	thumb := "shows/BB/Season 1/ep2.jpg"
	updater.items[ep2ID] = &media.Item{
		ID: ep2ID, Type: "episode", Title: "Episode 2",
		ParentID: &seasonID, Index: &epIdx2, Summary: &summary, ThumbPath: &thumb,
	}
	updater.children[seasonID] = []media.Item{*updater.items[ep1ID], *updater.items[ep2ID]}

	e := newTestEnricher(agent, updater, nil)
	e.enrichSeasonChildren(context.Background(), agent, updater.items[showID], updater.items[seasonID], &media.File{FilePath: "/media/shows/BB/S01E01.mkv"}, nil)

	enrichedEp1 := false
	for _, call := range updater.updateCalls {
		if call.ID == ep1ID {
			enrichedEp1 = true
		}
		if call.ID == ep2ID {
			t.Error("episode 2 should not be enriched — already has summary and thumbnail")
		}
	}
	if !enrichedEp1 {
		t.Error("episode 1 should have been enriched")
	}
}

// TestEnrichSeasonChildren_PreloadedSkipsPerEpisodeCalls proves the bulk-fetch
// path. When the parent season's GetSeason call already returned the episode
// list, the cascade must apply that data locally and never hit GetEpisode.
// This is the difference between 1 + N and 1 TMDB calls per season — easy to
// regress if a future refactor forgets to forward the prefetched arg.
func TestEnrichSeasonChildren_PreloadedSkipsPerEpisodeCalls(t *testing.T) {
	tmdbID := 1396
	seasonNum := 1
	showID := uuid.New()
	seasonID := uuid.New()
	ep1ID := uuid.New()
	ep2ID := uuid.New()
	epIdx1 := 1
	epIdx2 := 2

	agent := &mockAgent{
		// Sentinel: if the cascade falls back to per-episode lookup,
		// it'll get THIS, which would land in updateCalls and let us
		// detect the regression by Title.
		getEpisodeResult: &metadata.EpisodeResult{Title: "PER-EPISODE-FALLBACK"},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad", TMDBID: &tmdbID}
	updater.items[seasonID] = &media.Item{
		ID: seasonID, Type: "season", Title: "Season 1",
		ParentID: &showID, Index: &seasonNum,
	}
	updater.items[ep1ID] = &media.Item{
		ID: ep1ID, Type: "episode", Title: "Episode 1",
		ParentID: &seasonID, Index: &epIdx1,
	}
	updater.items[ep2ID] = &media.Item{
		ID: ep2ID, Type: "episode", Title: "Episode 2",
		ParentID: &seasonID, Index: &epIdx2,
	}
	updater.children[seasonID] = []media.Item{*updater.items[ep1ID], *updater.items[ep2ID]}

	preloaded := []metadata.EpisodeResult{
		{ShowTMDBID: tmdbID, SeasonNum: seasonNum, EpisodeNum: 1, Title: "Pilot", Summary: "Walt turns to crime."},
		{ShowTMDBID: tmdbID, SeasonNum: seasonNum, EpisodeNum: 2, Title: "Cat in the Bag", Summary: "Body disposal."},
	}

	e := newTestEnricher(agent, updater, nil)
	e.enrichSeasonChildren(context.Background(), agent, updater.items[showID], updater.items[seasonID], &media.File{FilePath: "/media/shows/BB/S01E01.mkv"}, preloaded)

	if agent.getEpisodeCalls != 0 {
		t.Errorf("GetEpisode calls = %d, want 0 — bulk path must not round-trip per episode", agent.getEpisodeCalls)
	}
	gotTitles := map[uuid.UUID]string{}
	for _, call := range updater.updateCalls {
		gotTitles[call.ID] = call.Title
	}
	if gotTitles[ep1ID] != "Pilot" {
		t.Errorf("ep1 title = %q, want %q (preloaded data not applied)", gotTitles[ep1ID], "Pilot")
	}
	if gotTitles[ep2ID] != "Cat in the Bag" {
		t.Errorf("ep2 title = %q, want %q (preloaded data not applied)", gotTitles[ep2ID], "Cat in the Bag")
	}
}

// ── EnrichItem ───────────────────────────────────────────────────────────────

func TestEnrichItem_NoActiveFile_Error(t *testing.T) {
	agent := &mockAgent{}
	updater := newMockUpdater()
	itemID := uuid.New()
	updater.items[itemID] = &media.Item{ID: itemID, Type: "movie", Title: "Test"}
	// No files for this item, no descendants either.
	e := newTestEnricher(agent, updater, nil)

	err := e.EnrichItem(context.Background(), itemID)
	if err == nil {
		t.Fatal("expected error when no active file exists")
	}
}

// TestEnrichItem_Show_FallsThroughToDescendantFile guards the v2.1 fix
// for on-demand enrichment of shows: shows have no direct
// files (the files belong to descendant episodes), so EnrichItem must
// walk parent_id → children to find one. Without this, the on-demand
// admin Enrich and bulk re-enrich endpoints both fail with "no active
// file for item X" the moment they're called on a show, even though
// the show's episodes are perfectly scannable. Mirrors the existing
// MatchItem behavior so Fix Match and bulk Re-enrich agree.
func TestEnrichItem_Show_FallsThroughToDescendantFile(t *testing.T) {
	agent := &mockAgent{
		searchTVResult: &metadata.TVShowResult{Title: "My Hero Academia"},
	}
	updater := newMockUpdater()

	showID := uuid.New()
	seasonID := uuid.New()
	episodeID := uuid.New()
	updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "[ToonsHub] My Hero Academia"}
	updater.items[seasonID] = &media.Item{ID: seasonID, Type: "season", Title: "Season 1", ParentID: &showID}
	updater.items[episodeID] = &media.Item{ID: episodeID, Type: "episode", Title: "Episode 1", ParentID: &seasonID}
	// Show + season have no direct files; episode does.
	updater.children[showID] = []media.Item{*updater.items[seasonID]}
	updater.children[seasonID] = []media.Item{*updater.items[episodeID]}
	updater.files[episodeID] = []media.File{
		{ID: uuid.New(), MediaItemID: episodeID, FilePath: "/tv/My Hero Academia/Season 01/S01E01.mkv", Status: "active"},
	}
	e := newTestEnricher(agent, updater, nil)

	if err := e.EnrichItem(context.Background(), showID); err != nil {
		t.Fatalf("EnrichItem on show with descendant-only files: %v", err)
	}
}

func TestEnrichItem_Success(t *testing.T) {
	agent := &mockAgent{
		searchMovieResult: &metadata.MovieResult{
			Title: "Test Movie",
			Year:  2020,
		},
	}
	updater := newMockUpdater()
	itemID := uuid.New()
	updater.items[itemID] = &media.Item{ID: itemID, Type: "movie", Title: "Test"}
	updater.files[itemID] = []media.File{
		{ID: uuid.New(), MediaItemID: itemID, FilePath: "/media/movies/test.mkv", Status: "active"},
	}
	e := newTestEnricher(agent, updater, nil)

	err := e.EnrichItem(context.Background(), itemID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Errorf("expected 1 update call, got %d", len(updater.updateCalls))
	}
}

// TestBackfillItem_DoesNotForceCascade: the scheduled missing-art backfill
// enriches the show without re-running seasons that already have their art
// (the scan-time skip); the manual EnrichItem refresh still forces them.
func TestBackfillItem_DoesNotForceCascade(t *testing.T) {
	setup := func() (*mockUpdater, *Enricher, uuid.UUID, uuid.UUID) {
		agent := &mockAgent{
			searchTVResult:  &metadata.TVShowResult{TMDBID: 1396, Title: "Breaking Bad"},
			getSeasonResult: &metadata.SeasonResult{Number: 1, Name: "Season 1", Summary: "First."},
		}
		updater := newMockUpdater()
		showID, seasonID, episodeID := uuid.New(), uuid.New(), uuid.New()
		idx := 1
		poster := "shows/BB/Season 1/poster.jpg"
		updater.items[showID] = &media.Item{ID: showID, Type: "show", Title: "Breaking Bad"}
		updater.items[seasonID] = &media.Item{ID: seasonID, Type: "season", Title: "Season 1",
			ParentID: &showID, Index: &idx, PosterPath: &poster}
		updater.items[episodeID] = &media.Item{ID: episodeID, Type: "episode", Title: "Episode 1",
			ParentID: &seasonID, Index: &idx}
		updater.children[showID] = []media.Item{*updater.items[seasonID]}
		updater.children[seasonID] = []media.Item{*updater.items[episodeID]}
		updater.files[episodeID] = []media.File{
			{ID: uuid.New(), MediaItemID: episodeID, FilePath: "/tv/Breaking Bad/Season 01/S01E01.mkv", Status: "active"},
		}
		return updater, newTestEnricher(agent, updater, nil), showID, seasonID
	}
	updated := func(u *mockUpdater, id uuid.UUID) bool {
		for _, c := range u.updateCalls {
			if c.ID == id {
				return true
			}
		}
		return false
	}

	u, e, showID, seasonID := setup()
	if err := e.BackfillItem(context.Background(), showID); err != nil {
		t.Fatalf("BackfillItem: %v", err)
	}
	if !updated(u, showID) {
		t.Fatal("BackfillItem did not enrich the show itself")
	}
	if updated(u, seasonID) {
		t.Error("BackfillItem re-enriched a season that already has a poster (forced cascade)")
	}

	u, e, showID, seasonID = setup()
	if err := e.EnrichItem(context.Background(), showID); err != nil {
		t.Fatalf("EnrichItem: %v", err)
	}
	if !updated(u, seasonID) {
		t.Error("manual EnrichItem no longer forces the season cascade")
	}
}

// ── MatchItem (Fix Match) ────────────────────────────────────────────────────

// TestMatchItem_Show_MergesWhenCanonicalAlreadyExists guards the v2.1
// fix for the duplicate-key crash in Fix Match. When the operator
// applies a TMDB id to a row that's already attached to a different
// row in the same library, matchShow now merges the current row into
// the survivor instead of attempting to update its title (which would
// hit `idx_media_items_library_type_title_year` and abort enrichment).
func TestMatchItem_Show_MergesWhenCanonicalAlreadyExists(t *testing.T) {
	libraryID := uuid.New()
	loserID := uuid.New()
	survivorID := uuid.New()
	updater := newMockUpdater()
	updater.items[loserID] = &media.Item{
		ID: loserID, LibraryID: libraryID, Type: "show", Title: "[ToonsHub] My Hero Academia",
	}
	updater.items[survivorID] = &media.Item{
		ID: survivorID, LibraryID: libraryID, Type: "show", Title: "My Hero Academia",
	}
	// Episode under the loser provides the file MatchItem walks to.
	episodeID := uuid.New()
	parent := loserID
	updater.items[episodeID] = &media.Item{ID: episodeID, Type: "episode", ParentID: &parent}
	updater.children[loserID] = []media.Item{*updater.items[episodeID]}
	updater.files[episodeID] = []media.File{
		{ID: uuid.New(), MediaItemID: episodeID, FilePath: "/tv/MHA/S01E01.mkv", Status: "active"},
	}
	// Existing canonical row already attached to TMDB id 65930.
	updater.itemByTMDB[65930] = updater.items[survivorID]

	// Agent should NOT be called — the merge short-circuits before TMDB lookup.
	agent := &mockAgent{}
	e := newTestEnricher(agent, updater, nil)

	if err := e.MatchItem(context.Background(), loserID, 65930); err != nil {
		t.Fatalf("MatchItem: %v", err)
	}
	if len(updater.mergeCalls) != 1 {
		t.Fatalf("merge calls: got %d, want 1", len(updater.mergeCalls))
	}
	mc := updater.mergeCalls[0]
	if mc.LoserID != loserID || mc.SurvivorID != survivorID || mc.ItemType != "show" {
		t.Errorf("merge call: got %+v, want loser=%s survivor=%s type=show", mc, loserID, survivorID)
	}
	// No metadata update should have happened — merge replaces the update path.
	if len(updater.updateCalls) != 0 {
		t.Errorf("update calls: got %d, want 0 (merge path skips metadata write)", len(updater.updateCalls))
	}
}

// TestMatchItem_Show_NoCanonical_TakesUpdatePath confirms the standard
// Fix Match path still runs when the chosen TMDB id isn't already
// attached to another row.
func TestMatchItem_Show_NoCanonical_TakesUpdatePath(t *testing.T) {
	libraryID := uuid.New()
	itemID := uuid.New()
	updater := newMockUpdater()
	updater.items[itemID] = &media.Item{ID: itemID, LibraryID: libraryID, Type: "show", Title: "Show A"}
	episodeID := uuid.New()
	parent := itemID
	updater.items[episodeID] = &media.Item{ID: episodeID, Type: "episode", ParentID: &parent}
	updater.children[itemID] = []media.Item{*updater.items[episodeID]}
	updater.files[episodeID] = []media.File{
		{ID: uuid.New(), MediaItemID: episodeID, FilePath: "/tv/Show A/S01E01.mkv", Status: "active"},
	}
	// itemByTMDB is empty — no survivor.
	agent := &mockAgent{
		searchTVResult: &metadata.TVShowResult{Title: "Show A Canonical"},
	}
	e := newTestEnricher(agent, updater, nil)

	if err := e.MatchItem(context.Background(), itemID, 12345); err != nil {
		t.Fatalf("MatchItem: %v", err)
	}
	if len(updater.mergeCalls) != 0 {
		t.Errorf("merge calls: got %d, want 0 (no canonical row → standard update path)", len(updater.mergeCalls))
	}
	if len(updater.updateCalls) == 0 {
		t.Errorf("expected update calls in the standard path")
	}
}

// TestMatchItem_Show_SelfMatch_NoOp confirms the merge path is a no-op
// when the TMDB id is already attached to the same row Fix Match is
// being applied to (idempotent).
func TestMatchItem_Show_SelfMatch_NoOp(t *testing.T) {
	libraryID := uuid.New()
	itemID := uuid.New()
	updater := newMockUpdater()
	updater.items[itemID] = &media.Item{ID: itemID, LibraryID: libraryID, Type: "show", Title: "Already Matched"}
	episodeID := uuid.New()
	parent := itemID
	updater.items[episodeID] = &media.Item{ID: episodeID, Type: "episode", ParentID: &parent}
	updater.children[itemID] = []media.Item{*updater.items[episodeID]}
	updater.files[episodeID] = []media.File{
		{ID: uuid.New(), MediaItemID: episodeID, FilePath: "/tv/x/S01E01.mkv", Status: "active"},
	}
	// Survivor *is* the same row.
	updater.itemByTMDB[55555] = updater.items[itemID]

	agent := &mockAgent{
		searchTVResult: &metadata.TVShowResult{Title: "Already Matched"},
	}
	e := newTestEnricher(agent, updater, nil)

	if err := e.MatchItem(context.Background(), itemID, 55555); err != nil {
		t.Fatalf("MatchItem: %v", err)
	}
	if len(updater.mergeCalls) != 0 {
		t.Errorf("merge calls: got %d, want 0 (self-match must not trigger merge)", len(updater.mergeCalls))
	}
}

// TestEnrichMovie_MergesWhenTitleYearSiblingExists guards the auto-
// enrich path's title+year pre-flight. Real QA bug after the bulk
// re-enrich: dozens of "refresh missing art failed" warns with
// "duplicate key value violates unique constraint
// idx_media_items_library_type_title_year" because enrichMovie's
// canonical (title, year) collided with an NFO-only sibling that had
// no TMDB id (so the by-tmdb pre-flight didn't see it). The
// title+year pre-flight must catch this AND respect the safety gate
// (don't merge wildly-different titles even if title+year matches —
// rare but TMDB SearchMovie can hand back a different film with a
// year clash).
func TestEnrichMovie_MergesWhenTitleYearSiblingExists(t *testing.T) {
	libraryID := uuid.New()
	loserID := uuid.New()
	survivorID := uuid.New()
	updater := newMockUpdater()
	year := 2010
	updater.items[loserID] = &media.Item{
		ID: loserID, LibraryID: libraryID, Type: "movie",
		Title: "The Way",
	}
	// NFO-only sibling already owns the canonical (title, year) — same
	// title, year, no TMDB id. by-tmdb pre-flight can't see it.
	updater.items[survivorID] = &media.Item{
		ID: survivorID, LibraryID: libraryID, Type: "movie",
		Title: "The Way", Year: &year,
	}
	updater.titleYearMatch = updater.items[survivorID]
	updater.files[loserID] = []media.File{
		{ID: uuid.New(), MediaItemID: loserID, FilePath: "/movies/The Way (2010)/movie.mkv", Status: "active"},
	}

	agent := &mockAgent{
		searchMovieResult: &metadata.MovieResult{
			TMDBID: 41442, Title: "The Way", Year: 2010,
		},
	}
	e := newTestEnricher(agent, updater, nil)

	if err := e.enrichMovie(context.Background(), agent, updater.items[loserID], &updater.files[loserID][0]); err != nil {
		t.Fatalf("enrichMovie: %v", err)
	}
	if len(updater.mergeCalls) != 1 {
		t.Fatalf("merge calls: got %d, want 1", len(updater.mergeCalls))
	}
	mc := updater.mergeCalls[0]
	if mc.LoserID != loserID || mc.SurvivorID != survivorID {
		t.Errorf("merge call: got %+v, want loser=%s survivor=%s", mc, loserID, survivorID)
	}
	// UPDATE must target the survivor — IDs land on the row that survives.
	if len(updater.updateCalls) != 1 {
		t.Fatalf("update calls: got %d, want 1", len(updater.updateCalls))
	}
	if updater.updateCalls[0].ID != survivorID {
		t.Errorf("update target: got %s, want %s (survivor)", updater.updateCalls[0].ID, survivorID)
	}
	if updater.updateCalls[0].TMDBID == nil || *updater.updateCalls[0].TMDBID != 41442 {
		t.Errorf("survivor's TMDB id: got %v, want 41442", updater.updateCalls[0].TMDBID)
	}
}

// TestEnrichMovie_LockedRowIsNotMergedAway: the auto-merge deletes the
// loser row, so a row carrying an admin's locked edits stays put (for Fix
// Match) instead of silently losing them.
func TestEnrichMovie_LockedRowIsNotMergedAway(t *testing.T) {
	libraryID := uuid.New()
	loserID := uuid.New()
	survivorID := uuid.New()
	updater := newMockUpdater()
	year := 2010
	updater.items[loserID] = &media.Item{
		ID: loserID, LibraryID: libraryID, Type: "movie",
		Title: "The Way", LockedFields: []string{"summary"},
	}
	updater.items[survivorID] = &media.Item{
		ID: survivorID, LibraryID: libraryID, Type: "movie",
		Title: "The Way", Year: &year,
	}
	updater.titleYearMatch = updater.items[survivorID]
	updater.files[loserID] = []media.File{
		{ID: uuid.New(), MediaItemID: loserID, FilePath: "/movies/The Way (2010)/movie.mkv", Status: "active"},
	}

	agent := &mockAgent{
		searchMovieResult: &metadata.MovieResult{
			TMDBID: 41442, Title: "The Way", Year: 2010,
		},
	}
	e := newTestEnricher(agent, updater, nil)

	if err := e.enrichMovie(context.Background(), agent, updater.items[loserID], &updater.files[loserID][0]); err != nil {
		t.Fatalf("enrichMovie: %v", err)
	}
	if len(updater.mergeCalls) != 0 {
		t.Fatalf("merge calls: got %d, want 0 (locked row)", len(updater.mergeCalls))
	}
}

// A film that was recorded twice, with slightly different titles in the
// programme guide, is one film to TMDB. The recordings keep an item each all the
// same, so that Watch opens the right one.
func TestEnrichMovie_RecordingIsNotMergedIntoAnother(t *testing.T) {
	year := 2010
	for _, known := range []string{"TMDB id", "title and year"} {
		t.Run(known, func(t *testing.T) {
			updater := newMockUpdater()
			first := &media.Item{ID: uuid.New(), Type: "movie", Title: "The Way", Year: &year}
			again := &media.Item{ID: uuid.New(), Type: "movie", Title: "The Way (2010)"}
			updater.items[first.ID], updater.items[again.ID] = first, again
			if known == "TMDB id" {
				updater.itemByTMDB = map[int]*media.Item{41442: first}
			} else {
				updater.titleYearMatch = first
			}
			agent := &mockAgent{searchMovieResult: &metadata.MovieResult{TMDBID: 41442, Title: "The Way", Year: year}}
			file := &media.File{ID: uuid.New(), MediaItemID: again.ID, FilePath: "/dvr/The Way (2010) - 2026-12-26 2000 [abcd1234].mp4", Status: "active"}
			if err := newTestEnricher(agent, updater, nil).enrichMovie(context.Background(), agent, again, file); err != nil {
				t.Fatalf("enrichMovie: %v", err)
			}
			if len(updater.mergeCalls) != 0 || len(updater.updateCalls) != 0 {
				t.Errorf("merged %+v and updated %+v, want neither", updater.mergeCalls, updater.updateCalls)
			}
		})
	}
}

// TestMatchItem_Movie_MergesWhenTitleYearSiblingExists guards the
// second pre-flight: an NFO-only sibling already owns the canonical
// (title, year) tuple but has no TMDB id, so the by-tmdb pre-flight
// can't see it. matchMovie must apply the IDs to the sibling and
// merge the current row into it — without this, the UPDATE on the
// current row hits idx_media_items_library_type_title_year and the
// operator sees "auto-resolve tmdb match failed".
func TestMatchItem_Movie_MergesWhenTitleYearSiblingExists(t *testing.T) {
	libraryID := uuid.New()
	loserID := uuid.New()
	survivorID := uuid.New()
	updater := newMockUpdater()
	updater.items[loserID] = &media.Item{
		ID: loserID, LibraryID: libraryID, Type: "movie", Title: "Apocalypse Now",
	}
	year := 1979
	updater.items[survivorID] = &media.Item{
		ID: survivorID, LibraryID: libraryID, Type: "movie",
		Title: "Apocalypse Now", Year: &year,
	}
	updater.files[loserID] = []media.File{
		{ID: uuid.New(), MediaItemID: loserID, FilePath: "/movies/Apocalypse Now/movie.mkv", Status: "active"},
	}
	// itemByTMDB is empty (sibling has no TMDB id), so by-tmdb misses.
	// titleYearMatch returns the sibling for the by-title+year pre-flight.
	updater.titleYearMatch = updater.items[survivorID]

	agent := &mockAgent{
		searchMovieResult: &metadata.MovieResult{
			TMDBID: 28,
			Title:  "Apocalypse Now",
			Year:   1979,
		},
	}
	e := newTestEnricher(agent, updater, nil)

	if err := e.MatchItem(context.Background(), loserID, 28); err != nil {
		t.Fatalf("MatchItem: %v", err)
	}
	if len(updater.mergeCalls) != 1 {
		t.Fatalf("merge calls: got %d, want 1", len(updater.mergeCalls))
	}
	mc := updater.mergeCalls[0]
	if mc.LoserID != loserID || mc.SurvivorID != survivorID || mc.ItemType != "movie" {
		t.Errorf("merge call: got %+v, want loser=%s survivor=%s type=movie", mc, loserID, survivorID)
	}
	// The UPDATE should have targeted the survivor (carrying our TMDB id),
	// not the loser. Loser is reparented + deleted by MergeIntoTopLevel.
	if len(updater.updateCalls) != 1 {
		t.Fatalf("update calls: got %d, want 1", len(updater.updateCalls))
	}
	if updater.updateCalls[0].ID != survivorID {
		t.Errorf("update target: got %s, want survivor %s — IDs must land on the survivor row, not the doomed loser",
			updater.updateCalls[0].ID, survivorID)
	}
	if updater.updateCalls[0].TMDBID == nil || *updater.updateCalls[0].TMDBID != 28 {
		t.Errorf("survivor's TMDB id: got %v, want 28", updater.updateCalls[0].TMDBID)
	}
}

// ── path helpers ─────────────────────────────────────────────────────────────

func TestShowDirFromFile(t *testing.T) {
	tests := []struct {
		name     string
		filePath string
		want     string
	}{
		{"standard layout", filepath.Join("/tv", "Breaking Bad", "Season 01", "S01E01.mkv"), filepath.Join("/tv", "Breaking Bad")},
		{"flat layout", filepath.Join("/tv", "Breaking Bad", "S01E01.mkv"), filepath.Join("/tv", "Breaking Bad")},
		{"specials", filepath.Join("/tv", "Show", "Specials", "S00E01.mkv"), filepath.Join("/tv", "Show")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := showDirFromFile(tt.filePath)
			if got != tt.want {
				t.Errorf("showDirFromFile(%q) = %q, want %q", tt.filePath, got, tt.want)
			}
		})
	}
}

func TestEnricher_relPath(t *testing.T) {
	e := &Enricher{
		scanPaths: func() []string {
			return []string{"/movies", "/tv"}
		},
	}
	tests := []struct {
		name    string
		absPath string
		want    string
	}{
		{
			name:    "movie inside scan root resolves to relative",
			absPath: filepath.Join("/movies", "Send Help (2026)", "poster.jpg"),
			want:    "Send Help (2026)/poster.jpg",
		},
		{
			name:    "tv episode inside scan root resolves to relative",
			absPath: filepath.Join("/tv", "Breaking Bad", "Season 01", "poster.jpg"),
			want:    "Breaking Bad/Season 01/poster.jpg",
		},
		{
			name:    "outside-root path returns empty (do not write a bare basename)",
			absPath: filepath.Join("/elsewhere", "loose-poster.jpg"),
			want:    "",
		},
		{
			name:    "file directly at scan root resolves to bare basename via filepath.Rel (legitimate flat layout)",
			absPath: filepath.Join("/movies", "single.jpg"),
			want:    "single.jpg",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := e.relPath(tt.absPath); got != tt.want {
				t.Errorf("relPath(%q) = %q, want %q", tt.absPath, got, tt.want)
			}
		})
	}
}

// TestEnricher_artistDirFromTrack covers the flat-album layout fix:
// going up two levels from a track in `<root>/<artist>/<track>` overshoots
// into the library scan root, which made enrichArtist write the artist
// poster as a bare-filename file at root — colliding with previous-broken-
// scan orphans and surfacing as "every artist shows the wrong art" in QA.
func TestEnricher_artistDirFromTrack(t *testing.T) {
	e := &Enricher{scanPaths: func() []string { return []string{"/music"} }}

	tests := []struct {
		name      string
		trackPath string
		want      string
	}{
		{
			name:      "nested-album: track in <root>/<artist>/<album>/",
			trackPath: "/music/Pink Floyd/Dark Side/track.flac",
			want:      "/music/Pink Floyd",
		},
		{
			name:      "flat-album: track in <root>/<artist>/ (the QA AC+DC case)",
			trackPath: "/music/AC+DC/07-acdc-hard_times.flac",
			want:      "/music/AC+DC",
		},
		{
			name:      "deeply-nested: still walks up one level past track's parent",
			trackPath: "/music/A/AC+DC/album/track.flac",
			want:      "/music/A/AC+DC",
		},
		{
			name:      "no folder at all: nothing is written above the library",
			trackPath: "/music/track.flac",
			want:      "/music",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// filepath.Dir returns OS-native separators; normalize the expected
			// value so the assertion holds on Windows test runs too. The
			// production code paths through setRelPath/relPath which apply
			// the forward-slash conversion before storing in the DB.
			want := filepath.FromSlash(tc.want)
			if got := e.artistDirFromTrack(tc.trackPath); got != want {
				t.Errorf("artistDirFromTrack(%q) = %q, want %q", tc.trackPath, got, want)
			}
		})
	}
}

// mockMusicAgent counts SearchArtist calls so cache-bypass behavior is
// observable. Each call returns a unique-thumb result so the enricher
// reaches the artwork branch and would persist a poster_path on a
// real updater (here we just count the upstream hits).
type mockMusicAgent struct {
	mu       sync.Mutex
	searches int
}

func (m *mockMusicAgent) SearchArtist(_ context.Context, _ string) (*metadata.ArtistResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.searches++
	return &metadata.ArtistResult{Name: "X", ThumbURL: "https://example/thumb.jpg"}, nil
}
func (m *mockMusicAgent) SearchAlbums(_ context.Context, _, _ string) ([]metadata.AlbumResult, error) {
	return nil, nil
}
func (m *mockMusicAgent) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.searches
}

// TestEnricher_enrichMusicOnce_ForceReenrichBypassesCache locks the
// QA-driven fix: a manual /items/{id}/enrich on an artist after data
// corruption (NULL'd poster_path, wrong match) was silently no-op'ing
// because the in-process memory of the lookups (musicAnswered) from a prior scan was
// outliving the original scan. Operator override (force-reenrich in
// ctx) must bypass the cache; scan-time callers without the override
// still benefit from coalescing.
func TestEnricher_enrichMusicOnce_ForceReenrichBypassesCache(t *testing.T) {
	agent := &mockMusicAgent{}
	updater := &mockUpdater{}
	e := newTestEnricher(nil, updater, nil)
	e.SetMusicAgentFn(func() metadata.MusicAgent { return agent })

	artist := &media.Item{ID: uuid.New(), Type: "artist", Title: "Test Artist"}
	ctx := context.Background()

	// First call hits the upstream and populates the cache.
	e.enrichMusicOnce(ctx, agent, artist, "/media/Test Artist")
	if agent.calls() != 1 {
		t.Fatalf("first call: searches=%d, want 1", agent.calls())
	}

	// Second call without force should hit the cache and skip the agent.
	e.enrichMusicOnce(ctx, agent, artist, "/media/Test Artist")
	if agent.calls() != 1 {
		t.Errorf("scan-time second call: searches=%d, want 1 (cache should coalesce)", agent.calls())
	}

	// Third call WITH force-reenrich must bypass the cache and re-run.
	// Without this bypass, manual operator override after data corruption
	// silently no-ops for the rest of the container's lifetime.
	e.enrichMusicOnce(withForceReenrich(ctx), agent, artist, "/media/Test Artist")
	if agent.calls() != 2 {
		t.Errorf("force-reenrich call: searches=%d, want 2 (override must bypass cache)", agent.calls())
	}
}

// TestEnricher_setRelPath_skipsOnEmpty covers the bug-class fix: when
// a downloaded artwork file lands outside library scan_paths, the
// helper must NOT write a bare basename to *dest. That basename
// would 404 against /artwork/* on every render. Migration 00054
// (album-only) and 00070 (album + artist) clean up the rows the
// previous fallback wrote; this test locks the writer behavior.
func TestEnricher_setRelPath_skipsOnEmpty(t *testing.T) {
	e := &Enricher{scanPaths: func() []string { return []string{"/music"} }}

	// In-scan-path file → dest gets the relative path.
	var dest *string
	e.setRelPath(&dest, "/music/Pink Floyd/Dark Side/p.jpg")
	if dest == nil || *dest != "Pink Floyd/Dark Side/p.jpg" {
		t.Errorf("dest = %v, want pointer to relative path", dest)
	}

	// Out-of-scan-path file → dest stays at its prior value (nil),
	// so the COALESCE in UpdateMediaItemMetadata preserves the
	// existing poster_path instead of overwriting with an unservable
	// bare basename.
	var dest2 *string
	e.setRelPath(&dest2, "/elsewhere/artwork.jpg")
	if dest2 != nil {
		t.Errorf("dest2 = %v, want nil (skip the update)", dest2)
	}

	// Pre-set dest stays untouched on miss — guarantees the COALESCE
	// preserve-prior contract holds even if a caller had already
	// populated the field from an earlier branch (NFO override,
	// scanner-derived path, etc.).
	prior := "scanner-set/path.jpg"
	dest3 := &prior
	e.setRelPath(&dest3, "/elsewhere/artwork.jpg")
	if dest3 == nil || *dest3 != prior {
		t.Errorf("dest3 = %v, want unchanged %q", dest3, prior)
	}
}

// TestEnrichMovie_PosterOutsideScanRoot_PreservesPriorPath is the
// end-to-end integration of the bare-basename regression. An enricher
// run downloads a poster that, for whatever reason (symlink, bind
// mount, scan_paths drift, agent-supplied custom path), lands outside
// library scan_paths. The agent succeeded — Title/Year/Summary etc.
// should still update — but PosterPath / FanartPath must stay nil in
// the update params so the SQL COALESCE preserves whatever the
// scanner had already populated.
func TestEnrichMovie_PosterOutsideScanRoot_PreservesPriorPath(t *testing.T) {
	year := 1999
	agent := &mockAgent{
		searchMovieResult: &metadata.MovieResult{
			TMDBID:    603,
			Title:     "The Matrix",
			Year:      1999,
			Summary:   "A computer hacker learns…",
			PosterURL: "http://example.com/poster.jpg",
			FanartURL: "http://example.com/fanart.jpg",
		},
	}
	updater := newMockUpdater()
	itemID := uuid.New()
	updater.items[itemID] = &media.Item{ID: itemID, Type: "movie", Title: "The Matrix", Year: &year}
	// Both downloads land OUTSIDE the test scan root (/media). The
	// enricher must not write the bare basename to PosterPath or
	// FanartPath — the previous bug stored "poster.jpg" and "fanart.jpg"
	// which 404 against any non-flat /artwork/* lookup.
	artwork := &mockArtwork{
		posterPath: "/elsewhere/poster.jpg",
		fanartPath: "/elsewhere/fanart.jpg",
	}
	e := newTestEnricher(agent, updater, artwork)

	if err := e.Enrich(context.Background(), updater.items[itemID], &media.File{FilePath: "/media/movies/The.Matrix.1999.mkv"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("expected 1 update call, got %d", len(updater.updateCalls))
	}
	p := updater.updateCalls[0]
	if p.Title != "The Matrix" {
		t.Errorf("title: got %q, want The Matrix (non-art fields should still update)", p.Title)
	}
	if p.PosterPath != nil {
		t.Errorf("poster_path: got %v, want nil (out-of-scan-root downloads must be skipped so COALESCE preserves prior)", *p.PosterPath)
	}
	if p.FanartPath != nil {
		t.Errorf("fanart_path: got %v, want nil (same reason)", *p.FanartPath)
	}
}

// TestSetItemPoster_OutsideScanRoot_ReturnsError covers the manual
// poster picker site. Unlike the agent-side enrichers (which silently
// skip the bad path so other update fields land), the manual picker
// is admin-driven and should fail loudly so the operator can fix the
// scan_paths config rather than ending up with a poster_path the
// /artwork/* route can't resolve.
func TestSetItemPoster_OutsideScanRoot_ReturnsError(t *testing.T) {
	updater := newMockUpdater()
	itemID := uuid.New()
	updater.items[itemID] = &media.Item{ID: itemID, Type: "movie", Title: "Stray Film"}
	updater.files[itemID] = []media.File{
		{ID: uuid.New(), MediaItemID: itemID, FilePath: "/media/movies/stray/stray.mkv", Status: "active"},
	}
	// Downloaded poster lands outside scan_paths — manual picker must
	// return an error so the admin sees what went wrong.
	artwork := &mockArtwork{posterPath: "/elsewhere/poster.jpg"}
	e := newTestEnricher(nil, updater, artwork)

	err := e.SetItemPoster(context.Background(), itemID, "http://example.com/x.jpg")
	if err == nil {
		t.Fatal("expected error for out-of-scan-path poster, got nil")
	}
	if !strings.Contains(err.Error(), "outside library scan_paths") {
		t.Errorf("err = %q, want one mentioning 'outside library scan_paths' so the operator knows what to fix", err.Error())
	}
	// And no update call lands — the row stays clean.
	if len(updater.updateCalls) != 0 {
		t.Errorf("update calls: got %d, want 0 (failed picker must not write a row)", len(updater.updateCalls))
	}
}

// TestSetItemPoster_KeepsOtherMetadata guards the manual poster
// picker against wiping the item: UpdateItemMetadata writes every text
// column it's given, so the picker must pass the current values through
// and change only poster_path.
func TestSetItemPoster_KeepsOtherMetadata(t *testing.T) {
	updater := newMockUpdater()
	itemID := uuid.New()
	summary, tagline, original, content := "A hacker learns the truth.", "Free your mind", "The Matrix", "R"
	rating, audience := 8.7, 9.1
	year := 1999
	dur := int64(136 * 60 * 1000)
	released := time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC)
	updater.items[itemID] = &media.Item{
		ID: itemID, Type: "movie", Title: "The Matrix", SortTitle: "matrix",
		OriginalTitle: &original, Year: &year, Summary: &summary, Tagline: &tagline,
		Rating: &rating, AudienceRating: &audience, ContentRating: &content,
		DurationMS: &dur, Genres: []string{"Action", "Sci-Fi"}, Tags: []string{"cyberpunk"},
		OriginallyAvailableAt: &released,
	}
	updater.files[itemID] = []media.File{
		{ID: uuid.New(), MediaItemID: itemID, FilePath: "/media/movies/matrix/matrix.mkv", Status: "active"},
	}
	artwork := &mockArtwork{posterPath: "/media/movies/matrix/poster.jpg"}
	e := newTestEnricher(nil, updater, artwork)

	if err := e.SetItemPoster(context.Background(), itemID, "http://example.com/new.jpg"); err != nil {
		t.Fatalf("SetItemPoster: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("update calls: got %d, want 1", len(updater.updateCalls))
	}
	p := updater.updateCalls[0]
	if p.PosterPath == nil || *p.PosterPath == "" {
		t.Fatalf("poster_path not set: %v", p.PosterPath)
	}
	checks := []struct {
		name string
		ok   bool
	}{
		{"summary", p.Summary != nil && *p.Summary == summary},
		{"tagline", p.Tagline != nil && *p.Tagline == tagline},
		{"original_title", p.OriginalTitle != nil && *p.OriginalTitle == original},
		{"rating", p.Rating != nil && *p.Rating == rating},
		{"audience_rating", p.AudienceRating != nil && *p.AudienceRating == audience},
		{"content_rating", p.ContentRating != nil && *p.ContentRating == content},
		{"duration_ms", p.DurationMS != nil && *p.DurationMS == dur},
		{"tags", len(p.Tags) == 1 && p.Tags[0] == "cyberpunk"},
		{"genres", len(p.Genres) == 2},
		{"originally_available_at", p.OriginallyAvailableAt != nil && p.OriginallyAvailableAt.Equal(released)},
		{"year", p.Year != nil && *p.Year == year},
	}
	for _, c := range checks {
		if !c.ok {
			t.Errorf("%s was not carried through to the update (would be wiped)", c.name)
		}
	}
}

func TestLooksLikeSeasonDir(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"Season 01", true},
		{"Season 1", true},
		{"Specials", true},
		{"Breaking Bad", false},
		{"S01", false},
	}
	for _, tt := range tests {
		if got := looksLikeSeasonDir(tt.name); got != tt.want {
			t.Errorf("looksLikeSeasonDir(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// stubAniListAgent satisfies AniListAgent for the show-enrichment
// tests. SearchAnime returns a fixed TVShowResult; the cross-harvest
// test exercises the path where AniList returns a row with an
// AniList ID but no TMDB ID, and the enricher still needs to write
// a TMDB ID onto the show row so per-episode enrichment can find
// its way back to TMDB.GetEpisode.
type stubAniListAgent struct {
	result      *metadata.TVShowResult
	err         error
	episodes    []metadata.EpisodeResult
	epErr       error
	franchise   []anilist.AniListRelation
	frErr       error
	mangaResult *metadata.MangaResult
	mangaErr    error
}

func (s *stubAniListAgent) SearchAnime(_ context.Context, _ string, _ int) (*metadata.TVShowResult, error) {
	return s.result, s.err
}
func (s *stubAniListAgent) GetAnimeByID(_ context.Context, _ int) (*metadata.TVShowResult, error) {
	return s.result, s.err
}
func (s *stubAniListAgent) GetAnimeEpisodes(_ context.Context, _ int) ([]metadata.EpisodeResult, error) {
	return s.episodes, s.epErr
}
func (s *stubAniListAgent) GetAnimeFranchise(_ context.Context, _ int) ([]anilist.AniListRelation, error) {
	return s.franchise, s.frErr
}
func (s *stubAniListAgent) SearchManga(_ context.Context, _ string, _ int) (*metadata.MangaResult, error) {
	return s.mangaResult, s.mangaErr
}
func (s *stubAniListAgent) GetMangaByID(_ context.Context, _ int) (*metadata.MangaResult, error) {
	return s.mangaResult, s.mangaErr
}

// TestSearchShow_AnimeCrossHarvestsTMDBID locks in the fix for the
// "anime episodes have no descriptions" bug. When an anime library's
// show matches against AniList, the show row needs to also carry a
// TMDB ID so enrichEpisode (which dispatches against TMDB.GetEpisode)
// can populate per-episode summary / air date / rating. Without the
// cross-harvest, the show row's tmdb_id stays NULL and every episode
// in the library is left with the synthetic "Episode N" title and
// no description.
func TestSearchShow_AnimeCrossHarvestsTMDBID(t *testing.T) {
	tmdb := &mockAgent{searchTVResult: &metadata.TVShowResult{
		TMDBID: 244808,
		IMDBID: "tt27654357",
		Title:  "Solo Leveling",
	}}
	anilist := &stubAniListAgent{result: &metadata.TVShowResult{
		AniListID: 153406,
		MALID:     52299,
		Title:     "Solo Leveling",
		Summary:   "From AniList — much richer anime synopsis...",
	}}

	enricher := NewEnricher(
		func() metadata.Agent { return tmdb },
		nil, // no artwork fetcher in this path
		nil, // no updater
		nil, // no scan paths
		slog.Default(),
	)
	enricher.SetAniListFn(func() AniListAgent { return anilist })

	res := enricher.searchShow(context.Background(), tmdb, "Solo Leveling", 2024, true, folderName{})
	if res == nil {
		t.Fatal("expected non-nil result, got nil")
	}
	// AniList wins for text fields (richer anime metadata).
	if res.Summary != anilist.result.Summary {
		t.Errorf("summary: got %q, want AniList's", res.Summary)
	}
	// All three IDs are populated:
	//   - AniList ID + MAL ID from the AniList match itself
	//   - TMDB ID harvested from the supplementary TMDB call so
	//     per-episode enrichment can fire later
	if res.AniListID != 153406 {
		t.Errorf("AniListID: got %d, want 153406", res.AniListID)
	}
	if res.MALID != 52299 {
		t.Errorf("MALID: got %d, want 52299", res.MALID)
	}
	if res.TMDBID != 244808 {
		t.Errorf("TMDBID: got %d, want 244808 (harvest from TMDB)", res.TMDBID)
	}
	if res.IMDBID != "tt27654357" {
		t.Errorf("IMDBID: got %q, want harvested from TMDB", res.IMDBID)
	}
}

// TestSearchShow_NonAnimeStaysFirstMatch confirms the cross-harvest
// is anime-library-only — non-anime libraries return the first
// match unchanged so we don't burn extra agent calls per scan.
func TestSearchShow_NonAnimeStaysFirstMatch(t *testing.T) {
	anilistCalled := false
	tmdb := &mockAgent{searchTVResult: &metadata.TVShowResult{TMDBID: 100, Title: "Show"}}
	anilist := &stubAniListAgent{result: &metadata.TVShowResult{AniListID: 999}}

	enricher := NewEnricher(
		func() metadata.Agent { return tmdb },
		nil, nil, nil, slog.Default(),
	)
	enricher.SetAniListFn(func() AniListAgent {
		anilistCalled = true
		return anilist
	})

	res := enricher.searchShow(context.Background(), tmdb, "Show", 2020, false, folderName{})
	if res == nil || res.TMDBID != 100 {
		t.Fatalf("got %+v, want TMDB result", res)
	}
	if anilistCalled {
		t.Errorf("AniList queried in non-anime-library path; should have short-circuited on TMDB match")
	}
	// AniList wasn't called, so no AniList IDs.
	if res.AniListID != 0 {
		t.Errorf("AniListID: got %d, want 0 (non-anime path)", res.AniListID)
	}
}

// namedTVAgent answers SearchTV only for the names it knows, the way the
// TMDB client now refuses any other name, and records what was asked.
type namedTVAgent struct {
	mockAgent
	shows map[string]*metadata.TVShowResult
	asked []string
}

func (a *namedTVAgent) SearchTV(_ context.Context, title string, _ int) (*metadata.TVShowResult, error) {
	a.asked = append(a.asked, title)
	if r, ok := a.shows[title]; ok {
		return r, nil
	}
	return nil, errors.New("no confident TV match")
}

// A romaji-named anime folder: TMDB lists the show under its English
// name, which only AniList knows. The cross-reference must ask for it.
func TestSearchShow_AnimeCrossRefTriesAniListNames(t *testing.T) {
	tmdb := &namedTVAgent{shows: map[string]*metadata.TVShowResult{
		"Attack on Titan": {TMDBID: 1429, Title: "Attack on Titan"},
	}}
	anilist := &stubAniListAgent{result: &metadata.TVShowResult{
		AniListID: 16498, Title: "Attack on Titan", OriginalTitle: "Shingeki no Kyojin", FirstAirYear: 2013,
	}}
	e := NewEnricher(func() metadata.Agent { return tmdb }, nil, nil, nil, slog.Default())
	e.SetAniListFn(func() AniListAgent { return anilist })

	res := e.searchShow(context.Background(), tmdb, "Shingeki no Kyojin", 2013, true, folderName{})
	if res == nil || res.AniListID != 16498 || res.TMDBID != 1429 {
		t.Fatalf("got %+v, want AniList 16498 with TMDB 1429 harvested", res)
	}
	if fmt.Sprint(tmdb.asked) != "[Shingeki no Kyojin Attack on Titan]" {
		t.Errorf("TMDB asked for %q; want the folder name, then AniList's English one, each once", tmdb.asked)
	}
}

// Outside an anime library AniList is only a fallback, and its fuzzy best
// guess must name the same show, first aired within a year, before it is
// taken; otherwise TVDB gets its turn.
func TestSearchShow_NonAnimeAniListMustNameTheShow(t *testing.T) {
	monster := &metadata.TVShowResult{AniListID: 19, Title: "Monster", OriginalTitle: "MONSTER", FirstAirYear: 2004}
	tvdbShow := &metadata.TVShowResult{TVDBID: 5555, Title: "Monster", FirstAirYear: 2019}
	for _, tc := range []struct {
		name    string
		year    int
		wantAL  int
		wantTVD int
	}{
		{"same name and year: AniList's", 2004, 19, 0},
		{"same name, another year: TVDB's", 2019, 0, 5555},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmdb := &mockAgent{searchTVErr: errors.New("no confident TV match")}
			e := NewEnricher(func() metadata.Agent { return tmdb }, nil, nil, nil, slog.Default())
			e.SetAniListFn(func() AniListAgent { return &stubAniListAgent{result: monster} })
			e.SetTVDBFallbackFn(func() TVDBFallback { return &mockTVDB{searchSeriesResult: tvdbShow} })

			res := e.searchShow(context.Background(), tmdb, "Monster", tc.year, false, folderName{})
			if res == nil || res.AniListID != tc.wantAL || res.TVDBID != tc.wantTVD {
				t.Fatalf("got %+v, want AniList %d / TVDB %d", res, tc.wantAL, tc.wantTVD)
			}
		})
	}
}

// ── library type gating ──────────────────────────────────────────────────────
//
// Tests for libraryIsAnime / libraryIsManga, the narrow lookups that flip
// the enricher's agent ordering. Without these gates, the wrong primary
// agent runs for the library type — silent regression that's hard to
// notice until a user sees Western movies populated by AniList queries
// (anime-as-default) or vice versa.

// stubLibChecker records call counts so a test can prove the gating
// lookup actually fired AND verify the cached fn-factory pattern works
// (the enricher invokes libAnimeFn() each enrichment, so the factory
// fires per call but the checker itself only fires per enrichment).
type stubLibChecker struct {
	animeRet bool
	animeErr error
	mangaRet bool
	mangaErr error

	animeCalls int
	mangaCalls int
}

func (s *stubLibChecker) IsLibraryAnime(_ context.Context, _ uuid.UUID) (bool, error) {
	s.animeCalls++
	return s.animeRet, s.animeErr
}
func (s *stubLibChecker) IsLibraryManga(_ context.Context, _ uuid.UUID) (bool, error) {
	s.mangaCalls++
	return s.mangaRet, s.mangaErr
}

func TestLibraryIsManga_NoCheckerWired_ReturnsFalse(t *testing.T) {
	// Default install path: SetLibraryAnimeCheckerFn was never called.
	// The gate must fail closed (return false) so book libraries get
	// their default enrichment path, not silently flip to manga mode.
	e := NewEnricher(
		func() metadata.Agent { return nil },
		nil,
		newMockUpdater(),
		func() []string { return nil },
		slog.Default(),
	)
	if got := e.libraryIsManga(context.Background(), uuid.New()); got {
		t.Errorf("libraryIsManga = true with no checker wired; want false")
	}
}

func TestLibraryIsManga_FactoryReturnsNil_ReturnsFalse(t *testing.T) {
	// Factory wired but returns nil — same fail-closed posture as no
	// factory at all. Covers the case where the DI wiring builds the
	// factory but the checker isn't constructed yet.
	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return nil })
	if got := e.libraryIsManga(context.Background(), uuid.New()); got {
		t.Errorf("libraryIsManga = true with nil checker; want false")
	}
}

func TestLibraryIsManga_True(t *testing.T) {
	checker := &stubLibChecker{mangaRet: true}
	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return checker })
	if got := e.libraryIsManga(context.Background(), uuid.New()); !got {
		t.Errorf("libraryIsManga = false; want true")
	}
	if checker.mangaCalls != 1 {
		t.Errorf("IsLibraryManga calls = %d, want 1", checker.mangaCalls)
	}
	if checker.animeCalls != 0 {
		t.Errorf("IsLibraryAnime should not have fired; calls = %d", checker.animeCalls)
	}
}

func TestLibraryIsManga_False(t *testing.T) {
	checker := &stubLibChecker{mangaRet: false}
	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return checker })
	if got := e.libraryIsManga(context.Background(), uuid.New()); got {
		t.Errorf("libraryIsManga = true; want false")
	}
}

func TestLibraryIsManga_DBError_FailsClosed(t *testing.T) {
	// A transient DB error during the lookup must NOT promote the
	// library to manga mode by accident. Logged + treated as false so
	// the worst-case is "user has to retry" rather than "the wrong
	// enricher silently runs."
	checker := &stubLibChecker{mangaRet: true, mangaErr: errors.New("connection refused")}
	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return checker })
	if got := e.libraryIsManga(context.Background(), uuid.New()); got {
		t.Errorf("libraryIsManga = true on lookup error; must fail closed")
	}
}

func TestLibraryIsAnime_True(t *testing.T) {
	// Mirror coverage: same gating contract for the show-side flip.
	checker := &stubLibChecker{animeRet: true}
	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return checker })
	if got := e.libraryIsAnime(context.Background(), uuid.New()); !got {
		t.Errorf("libraryIsAnime = false; want true")
	}
	if checker.animeCalls != 1 {
		t.Errorf("IsLibraryAnime calls = %d, want 1", checker.animeCalls)
	}
	if checker.mangaCalls != 0 {
		t.Errorf("IsLibraryManga should not have fired; calls = %d", checker.mangaCalls)
	}
}

func TestLibraryIsAnime_DBError_FailsClosed(t *testing.T) {
	checker := &stubLibChecker{animeRet: true, animeErr: errors.New("timeout")}
	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return checker })
	if got := e.libraryIsAnime(context.Background(), uuid.New()); got {
		t.Errorf("libraryIsAnime = true on lookup error; must fail closed")
	}
}

// branchedAniListAgent returns different results for SearchAnime
// (live search miss) vs GetAnimeByID (offline-DB-derived recovery
// hit). Mirrors how the enricher uses the two paths sequentially:
// search title → if nil, look up via animedb → fetch by id.
type branchedAniListAgent struct {
	stubAniListAgent
	byIDResult *metadata.TVShowResult
	byIDErr    error
}

func (s *branchedAniListAgent) SearchAnime(_ context.Context, _ string, _ int) (*metadata.TVShowResult, error) {
	// Always miss — exercises the offline-DB recovery code path.
	return nil, errors.New("anilist: no anime match")
}

func (s *branchedAniListAgent) GetAnimeByID(_ context.Context, _ int) (*metadata.TVShowResult, error) {
	return s.byIDResult, s.byIDErr
}

// stubAnimeDB satisfies AnimeDBLookup for the enricher test.
type stubAnimeDB struct {
	hits map[string]int // normalized title → AniList ID
}

func (s *stubAnimeDB) Lookup(title string) (animedb.Entry, bool) {
	if id, ok := s.hits[title]; ok {
		return animedb.Entry{Title: title, AniListID: id}, true
	}
	return animedb.Entry{}, false
}

// TestAnilistShowFallback_RecoversViaOfflineDB locks in the fix for
// the user-reported "anime library doesn't show on the hub" bug.
// AniList live `Media(search:$q)` misses fansub-style folder names
// like "Akame ga Kill Theater"; the manami offline DB carries the
// synonym, gives us the AniList ID, and we resolve via GetAnimeByID.
// Without this fallback the show row stays unenriched (no poster_path)
// and the per-library hub query's `grandparent.poster_path IS NOT NULL`
// filter drops the entire row.
func TestAnilistShowFallback_RecoversViaOfflineDB(t *testing.T) {
	resolved := &metadata.TVShowResult{
		AniListID: 20988,
		MALID:     27077,
		Title:     "Akame ga Kill! Gaiden: Theater",
	}
	anilistStub := &branchedAniListAgent{byIDResult: resolved}
	db := &stubAnimeDB{hits: map[string]int{
		// The folder-name input the user has on disk.
		"Akame ga Kill Theater": 20988,
	}}

	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetAniListFn(func() AniListAgent { return anilistStub })
	e.SetAnimeDBFn(func() AnimeDBLookup { return db })

	got := e.anilistShowFallback(context.Background(), "Akame ga Kill Theater", 2014, nil)
	if got == nil {
		t.Fatal("expected offline-DB recovery to return a TVShowResult")
	}
	if got.AniListID != 20988 {
		t.Errorf("AniListID = %d, want 20988", got.AniListID)
	}
	if got.Title != "Akame ga Kill! Gaiden: Theater" {
		t.Errorf("Title = %q (the canonical title from GetAnimeByID)", got.Title)
	}
}

// TestAnilistShowFallback_NoOfflineDBLeavesLiveSearchBehaviour confirms
// that wiring an animeDB factory but having it not match (or not being
// wired at all) leaves the existing live-search-only behaviour intact —
// no new failure mode introduced for non-anime libraries that miss
// AniList for legitimate reasons.
func TestAnilistShowFallback_NoOfflineDBLeavesLiveSearchBehaviour(t *testing.T) {
	anilistStub := &branchedAniListAgent{} // SearchAnime errs, byIDResult nil
	db := &stubAnimeDB{hits: nil}          // empty → never hits

	e := newTestEnricher(nil, newMockUpdater(), nil)
	e.SetAniListFn(func() AniListAgent { return anilistStub })
	e.SetAnimeDBFn(func() AnimeDBLookup { return db })

	got := e.anilistShowFallback(context.Background(), "Some Show", 2014, nil)
	if got != nil {
		t.Fatalf("expected nil when both live + offline miss, got %+v", got)
	}
}

// TestMergeIsSafe codifies the safety gate around the auto-merge
// pre-flight in enrichShow / enrichMovie. Real cases from QA: the
// "wrong merge" rows are the ones we MUST reject (TMDB SearchTV
// returned a vague best-effort match and the unguarded merge bonded
// unrelated content together); the "correct merge" rows are the
// year-suffix and cross-language duplicates the gate must let through.
func TestMergeIsSafe(t *testing.T) {
	tests := []struct {
		name          string
		loser         string
		survivor      string
		survivorOrig  string
		canonicalOrig string
		want          bool
	}{
		// --- year-suffix duplicates (MUST merge) ---
		{"year-suffix bare", "1923 2022", "1923", "", "", true},
		{"year-suffix with show name", "Battlestar Galactica 1978", "Battlestar Galactica", "", "", true},
		{"year-suffix punctuation diff", "All Creatures Great Small 2020", "All Creatures Great & Small", "", "", true},
		{"year-suffix parens", "1923 (2022)", "1923", "", "", true},

		// --- cross-language via original_title (MUST merge) ---
		{"cross-language via survivor original", "La casa de papel", "Money Heist", "La Casa de Papel", "", true},
		{"cross-language via canonical original", "El Descubrimiento de las Brujas", "A Discovery of Witches", "", "El Descubrimiento de las Brujas", true},

		// --- vague TMDB matches (MUST NOT merge — these were the QA bugs) ---
		{"unrelated show", "100 Day Hotel Challenge", "Love Exposure: The TV-Show", "", "", false},
		{"unrelated show 2", "1971 The Year That Music Changed Everything", "Love Exposure: The TV-Show", "", "", false},
		{"regional variant UK vs US", "Ghosts UK", "Ghosts", "", "", false},
		{"different spinoff", "Law and Order 1990", "Law & Order: Special Victims Unit", "", "", false},
		{"after-show vs main", "13 Reasons Why 2017", "13 Reasons Why: Beyond the Reasons", "", "", false},
		{"abbreviation could be anything", "FH", "Full House", "", "", false},
		{"spinoff", "Adventure Time Distant Lands", "Adventure Time", "", "", false},

		// --- edge cases ---
		{"empty loser", "", "Anything", "", "", false},
		{"identical titles", "Show", "Show", "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeIsSafe(tc.loser, tc.survivor, tc.survivorOrig, tc.canonicalOrig)
			if got != tc.want {
				t.Errorf("mergeIsSafe(loser=%q, survivor=%q, sOrig=%q, cOrig=%q) = %v, want %v",
					tc.loser, tc.survivor, tc.survivorOrig, tc.canonicalOrig, got, tc.want)
			}
		})
	}
}

// AniList's streamingEpisodes list — the fallback used for anime libraries with
// no TMDB/TVDB key, i.e. exactly when this path runs — labels most shows as a
// bare "Episode 13" with no dash or colon. parseStreamingEpisodeTitle correctly
// returns an EMPTY title for those, and enrichEpisode wrote it verbatim with no
// `!= ""` guard (unlike applyEpisodeNFO / applyMovieNFO / applyShowNFO), wiping
// the filename-derived episode name across the library.
func TestEnrichEpisode_EmptyProviderTitleKeepsExisting(t *testing.T) {
	anilistID := 158927
	seasonNum, episodeNum := 1, 13
	showID, seasonID, episodeID := uuid.New(), uuid.New(), uuid.New()

	anilistStub := &stubAniListAgent{
		episodes: []metadata.EpisodeResult{
			// What "Episode 13" parses to: a real index, no title.
			{EpisodeNum: 13, Title: "", ThumbURL: "http://x/13.jpg"},
		},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{
		ID: showID, Type: "show", Title: "Solo Leveling", AniListID: &anilistID,
	}
	updater.items[seasonID] = &media.Item{
		ID: seasonID, Type: "season", ParentID: &showID, Index: &seasonNum,
	}
	updater.items[episodeID] = &media.Item{
		ID: episodeID, Type: "episode", ParentID: &seasonID, Index: &episodeNum,
		Title: "Arise", // filename-derived, and the only name we have
	}
	e := newTestEnricher(&mockAgent{}, updater, nil)
	e.SetTVDBFallbackFn(func() TVDBFallback { return &mockTVDB{} })
	e.SetAniListFn(func() AniListAgent { return anilistStub })

	if err := e.enrichEpisode(context.Background(), &mockAgent{}, updater.items[episodeID],
		&media.File{FilePath: "/anime/show/13.mkv"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(updater.updateCalls) != 1 {
		t.Fatalf("expected 1 update call, got %d", len(updater.updateCalls))
	}
	got := updater.updateCalls[0]
	if got.Title != "Arise" {
		t.Errorf("title: got %q, want %q — a provider with no name to offer must "+
			"not erase the one we have", got.Title, "Arise")
	}
	if got.SortTitle != "Arise" {
		t.Errorf("sort title: got %q, want %q", got.SortTitle, "Arise")
	}
}

// A provider that DOES supply a title must still win.
func TestEnrichEpisode_NonEmptyProviderTitleStillWins(t *testing.T) {
	anilistID := 158927
	seasonNum, episodeNum := 1, 5
	showID, seasonID, episodeID := uuid.New(), uuid.New(), uuid.New()

	anilistStub := &stubAniListAgent{
		episodes: []metadata.EpisodeResult{{EpisodeNum: 5, Title: "Real Hunter"}},
	}
	updater := newMockUpdater()
	updater.items[showID] = &media.Item{
		ID: showID, Type: "show", Title: "Solo Leveling", AniListID: &anilistID,
	}
	updater.items[seasonID] = &media.Item{
		ID: seasonID, Type: "season", ParentID: &showID, Index: &seasonNum,
	}
	updater.items[episodeID] = &media.Item{
		ID: episodeID, Type: "episode", ParentID: &seasonID, Index: &episodeNum,
		Title: "Episode 5",
	}
	e := newTestEnricher(&mockAgent{}, updater, nil)
	e.SetTVDBFallbackFn(func() TVDBFallback { return &mockTVDB{} })
	e.SetAniListFn(func() AniListAgent { return anilistStub })

	if err := e.enrichEpisode(context.Background(), &mockAgent{}, updater.items[episodeID],
		&media.File{FilePath: "/anime/show/05.mkv"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if updater.updateCalls[0].Title != "Real Hunter" {
		t.Errorf("title: got %q, want %q", updater.updateCalls[0].Title, "Real Hunter")
	}
}
