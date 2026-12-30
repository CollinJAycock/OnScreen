// Package scanner - enricher wires the TMDB metadata agent and artwork manager
// into the MetadataAgent interface consumed by the scanner.
package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/metadata/anilist"
	"github.com/onscreen/onscreen/internal/metadata/animedb"
	"github.com/onscreen/onscreen/internal/metadata/nfo"
)

// ItemUpdater saves enriched metadata back to the database.
type ItemUpdater interface {
	UpdateItemMetadata(ctx context.Context, p media.UpdateItemMetadataParams) (*media.Item, error)
	GetItem(ctx context.Context, id uuid.UUID) (*media.Item, error)
	GetFiles(ctx context.Context, itemID uuid.UUID) ([]media.File, error)
	ListChildren(ctx context.Context, parentID uuid.UUID) ([]media.Item, error)
	// GetItemByTMDBID + MergeIntoTopLevel power the merge-aware Fix Match
	// path: when the chosen TMDB id is already attached to a different row
	// in the same library, matchShow / matchMovie merges the current row
	// into that survivor instead of trying to update its title (which
	// would clash on the library_id+type+title+year unique constraint).
	// Both methods return nil error when the lookup misses; merge is a
	// no-op when loser == survivor.
	GetItemByTMDBID(ctx context.Context, libraryID uuid.UUID, tmdbID int) (*media.Item, error)
	// FindTopLevelItemByTitleYear catches the second flavor of the
	// constraint collision: an NFO-only sibling sits at the canonical
	// title+year with no TMDB id, so the GetItemByTMDBID pre-flight
	// can't see it but the UPDATE still loses on the
	// idx_media_items_library_type_title_year unique key.
	FindTopLevelItemByTitleYear(ctx context.Context, libraryID uuid.UUID, itemType, title string, year *int) (*media.Item, error)
	MergeIntoTopLevel(ctx context.Context, loserID, survivorID uuid.UUID, itemType string) error
}

// ArtworkFetcher downloads artwork files and returns their relative paths.
// mediaDir is a directory path relative to the artwork manager's mediaPath root.
type ArtworkFetcher interface {
	DownloadPoster(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	DownloadFanart(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	DownloadThumb(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	// ReplacePoster writes url to mediaDir/{itemID}-poster.jpg even if
	// the file already exists. Used by the music enricher to override
	// embedded album art with AudioDB's authoritative cover. The
	// ID-qualified filename prevents cross-album collisions in flat
	// layouts (see DownloadArtistPoster).
	ReplacePoster(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	// Load downloads a picture, and ChoosePoster stores one that somebody has
	// chosen for an item, under the same name as ReplacePoster. IsChosen tells
	// such a one from the others.
	Load(ctx context.Context, url string) ([]byte, error)
	ChoosePoster(ctx context.Context, itemID uuid.UUID, picture []byte, mediaDir string) (string, error)
	IsChosen(ctx context.Context, absPath string) bool
	// ReplaceFanart is ReplacePoster for mediaDir/{itemID}-fanart.jpg.
	ReplaceFanart(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	// ReplaceShowPoster / ReplaceShowFanart force-overwrite the bare
	// poster.jpg / fanart.jpg used by show + movie folders. Called by
	// the manual Fix Match flow so picking a different TMDB id swaps
	// the on-disk image too — the standard Download* path skips when
	// the file already exists.
	ReplaceShowPoster(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	ReplaceShowFanart(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	// DownloadArtistPoster/Fanart write to ID-qualified filenames to avoid
	// collisions in flat music layouts where multiple artists share a parent
	// directory (e.g., /Music/Artist/track.flac yields the library root as
	// the artist dir for every artist, clobbering poster.jpg). So do films and
	// shows that share a folder (artPlace).
	DownloadArtistPoster(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
	DownloadArtistFanart(ctx context.Context, itemID uuid.UUID, url, mediaDir string) (string, error)
}

// TVDBFallback provides episode + show metadata from TheTVDB as a fallback when
// TMDB lookups fail or return no art (anime, niche shows absent from TMDB, or
// TMDB matches that have no poster).
type TVDBFallback interface {
	GetEpisode(ctx context.Context, tvdbSeriesID, seasonNum, episodeNum int) (*metadata.EpisodeResult, error)
	SearchSeries(ctx context.Context, title string, year int) (*metadata.TVShowResult, error)
}

// LibraryAnimeChecker reports whether a given library is flagged as
// anime — used by the show-enricher to decide whether AniList runs
// primary (true) or as a fallback when TMDB returns nothing (false).
//
// Narrow single-method interface so the enricher doesn't drag in the
// full library-service surface; only the is-anime bool matters here.
type LibraryAnimeChecker interface {
	IsLibraryAnime(ctx context.Context, libraryID uuid.UUID) (bool, error)
	// IsLibraryManga reports whether the library is flagged as
	// manga — flips the book enricher to AniList primary instead of
	// the (eventual) OpenLibrary / Hardcover book agents. Mirrors
	// the IsLibraryAnime narrow interface for the same reason: the
	// enricher only needs this one bit, not the full library row.
	IsLibraryManga(ctx context.Context, libraryID uuid.UUID) (bool, error)
}

// AniListAgent is the anime-native metadata source. Slotted into the
// show-enrichment fallback chain between TMDB and TVDB: TMDB still
// catches mainstream + Western shows; AniList catches anime that TMDB
// either lacks entirely or has thin metadata for; TVDB is the
// universal last-ditch fallback that handles anime-numbering quirks
// at the episode level.
//
// Narrower interface than metadata.Agent because AniList doesn't
// natively model TMDB-shaped seasons/episodes (anime treats sequels
// as separate Media entries, not seasons). Only the show-level
// search lookups belong here.
type AniListAgent interface {
	SearchAnime(ctx context.Context, title string, year int) (*metadata.TVShowResult, error)
	GetAnimeByID(ctx context.Context, anilistID int) (*metadata.TVShowResult, error)
	// GetAnimeEpisodes returns the streamingEpisodes list for a Media
	// row. Used as a final fallback when neither TMDB nor TVDB has the
	// show — anime episodes still get a title + thumbnail. Result rows
	// have Title / ThumbURL populated and Summary / AirDate empty;
	// AniList isn't an episode-data store. EpisodeNum carries the
	// 1-based index parsed from the AniList title format.
	GetAnimeEpisodes(ctx context.Context, anilistID int) ([]metadata.EpisodeResult, error)
	// GetAnimeFranchise returns the matched Media plus its PREQUEL /
	// SEQUEL chain, sorted by start year. Used to map our seasons
	// (Season 1, Season 2, …) onto distinct AniList Media rows so
	// each season carries the right anilist_id and per-episode
	// metadata resolves to the correct cour. Returns AniListRelation
	// records bare-bones enough to drive that mapping.
	GetAnimeFranchise(ctx context.Context, anilistID int) ([]anilist.AniListRelation, error)
	// SearchManga returns the top manga match for a title — Mangaka
	// (author/artist), serialization status, demographic / magazine
	// tags, reading direction (rtl for JP, ttb for KR/CN webtoons,
	// ltr otherwise). Used by the book scanner's enricher path when
	// the library is a manga library.
	SearchManga(ctx context.Context, title string, year int) (*metadata.MangaResult, error)
	GetMangaByID(ctx context.Context, anilistID int) (*metadata.MangaResult, error)
}

// AnimeDBLookup is the offline title→AniList-ID resolver, backed by
// the manami-project anime-offline-database. The enricher consults
// this on AniList live-search misses — manami's curated synonyms
// list catches fansub-style folder names ("Akame ga Kill Theater")
// that the live `Media(search:$q)` GraphQL field can't recover from.
//
// Narrow single-method interface so the enricher doesn't drag the
// download / cache machinery into its tests; only the resolution
// step matters here.
type AnimeDBLookup interface {
	Lookup(title string) (animedb.Entry, bool)
}

// ScanPathsProvider returns all active library scan paths so the enricher
// can convert absolute artwork paths to paths relative to the library root.
type ScanPathsProvider func() []string

// AlbumCoverByMBIDAgent looks up an album's front cover by its
// MusicBrainz release / release-group ID. Used as a fallback after
// a name-based music agent (TheAudioDB) fails to find a cover —
// MusicBrainz + Cover Art Archive catalog many indie / classical /
// compilation releases that TheAudioDB doesn't track.
//
// Returns ("", nil) when no cover is available for either ID so the
// enricher can fall through cleanly without an error path.
type AlbumCoverByMBIDAgent interface {
	FrontCoverURL(ctx context.Context, releaseID, releaseGroupID uuid.UUID) (string, error)
}

// Enricher implements MetadataAgent using the TMDB metadata provider and
// the artwork manager. Returning nil from agentFn disables enrichment —
// this lets the TMDB key be set at runtime via server settings without restart.
type Enricher struct {
	agentFn      func() metadata.Agent        // returns nil when no key is configured
	tvdbFn       func() TVDBFallback          // returns nil when no key is configured
	anilistFn    func() AniListAgent          // returns nil when AniList is disabled
	animeDBFn    func() AnimeDBLookup         // returns nil when offline-DB lookup is disabled
	libAnimeFn   func() LibraryAnimeChecker   // returns nil when not wired
	musicAgentFn func() metadata.MusicAgent   // returns nil when not configured
	caaFn        func() AlbumCoverByMBIDAgent // returns nil when disabled
	artwork      ArtworkFetcher
	updater      ItemUpdater
	scanPaths    ScanPathsProvider
	logger       *slog.Logger

	// musicSF collapses concurrent enrichment calls for the same music item:
	// a 10-track album produces 10 tracks' worth of enrichMusicItem calls that
	// each walk up to the same album. Without singleflight they all fire
	// SearchAlbum in parallel and blow the AudioDB rate limit.
	musicSF singleflight.Group
	// musicAnswered has when an album or artist was last looked up, by its ID, as far
	// as this process has done it or asked the database (lastAnswer). It keeps the
	// thousands of tracks that walk up to them from asking again.
	musicAnswered sync.Map
	// musicTried has the ones without an answer: a musicAttempt.
	musicTried sync.Map
	// musicPlugged has the ones that the metadata plugins have seen in this process.
	musicPlugged sync.Map
	// keyRefused says that the log has it that TheAudioDB refuses the key.
	keyRefused atomic.Bool
	// archiveAway is until when Cover Art Archive isn't asked, as it didn't answer
	// (Unix time).
	archiveAway atomic.Int64

	// aniListEpsSF + aniListEpsCache collapse and memoize AniList
	// streamingEpisodes lookups. Without these, a 13-episode anime
	// season cascade fires 13 separate `GetAnimeEpisodes` calls in
	// rapid succession — AniList's 90 req/min ceiling on the public
	// endpoint flips to HTTP 429 after the first 5-6, so all but the
	// first episode in the cascade silently lose their metadata.
	// singleflight.Do collapses concurrent fetches; the cache short-
	// circuits subsequent cascades for the same show inside the TTL
	// window so a per-show refresh stays at one upstream call.
	aniListEpsSF    singleflight.Group
	aniListEpsCache sync.Map // map[int]aniListEpsCacheEntry — key = anilist_id

	// libOrderFn reads a library's default episode order; nil = every
	// show follows aired order unless it has its own (see
	// enricher_episodes.go). orderingSF + orderingCache collapse and
	// memoize a show's DVD / absolute ordering the same way the AniList
	// episode list is, so a season cascade fetches it once.
	libOrderFn    func() LibraryEpisodeOrderer
	orderingSF    singleflight.Group
	orderingCache sync.Map // map[string]episodeOrderingEntry — key = show id + order

	// franchise, when set, is told which TMDB collection each enriched
	// movie belongs to (see enricher_franchise.go). nil = not wired.
	franchise FranchiseRecorder
	// nfoCollections, when set, imports movie.nfo groupings as manual
	// collections (see enricher_nfo_collections.go). nil = not wired.
	nfoCollections NFOCollectionImporter

	// extras stores clear logos / banners / disc art and studios, and
	// reads the library's NFO options (see enricher_extras.go and
	// enricher_nfo_write.go). nil = none of that runs. extraArtFn returns
	// the fanart.tv client, nil without a key; localMediaFn reports
	// whether media is on local disk (NFO writes need it).
	extras       ItemExtrasStore
	extraArtFn   func() metadata.ExtraArtAgent
	localMediaFn func() bool

	// metaPlugins, when set, runs the metadata-role MCP plugins after the
	// built-in agents (see enricher_plugins.go). nil = no plugin pass.
	metaPlugins MetadataPlugins
}

// aniListEpsCacheEntry is the cached return of a streamingEpisodes
// fetch. fetchedAt + an explicit nil distinction (no entries vs. not
// fetched yet) lets the lookup short-circuit cleanly.
type aniListEpsCacheEntry struct {
	eps       []metadata.EpisodeResult
	fetchedAt time.Time
}

// aniListEpsTTL is how long a streamingEpisodes lookup stays cached
// in-process. Anime episode titles essentially never change; the TTL
// exists to bound staleness on a long-running server (so a freshly-
// added episode on AniList still surfaces eventually) rather than to
// expire wrong data. A long TTL keeps refresh-button mash-presses at
// zero upstream cost.
const aniListEpsTTL = 1 * time.Hour

// NewEnricher creates an Enricher.
// agentFn is called on each new file — return nil to skip enrichment.
// scanPaths returns all library scan_paths for relative-path computation.
func NewEnricher(
	agentFn func() metadata.Agent,
	art ArtworkFetcher,
	updater ItemUpdater,
	scanPaths ScanPathsProvider,
	logger *slog.Logger,
) *Enricher {
	return &Enricher{
		agentFn:   agentFn,
		artwork:   art,
		updater:   updater,
		scanPaths: scanPaths,
		logger:    logger,
	}
}

// SetAlbumCoverByMBIDFn sets the lazy factory for the Cover Art Archive
// fallback client. Called per album-enrichment attempt after TheAudioDB —
// returning nil disables the fallback (used by tests + when the
// operator explicitly opts out).
func (e *Enricher) SetAlbumCoverByMBIDFn(fn func() AlbumCoverByMBIDAgent) {
	e.caaFn = fn
}

// SetTVDBFallbackFn sets the lazy factory for the optional TVDB fallback client.
// The function is called per enrichment — return nil to skip TVDB.
func (e *Enricher) SetTVDBFallbackFn(fn func() TVDBFallback) {
	e.tvdbFn = fn
}

// SetAniListFn sets the lazy factory for the AniList anime metadata
// client. The function is called per show-enrichment attempt — return
// nil to skip AniList. AniList has no API key requirement so the
// factory typically just returns a singleton client built at server
// bootstrap; the lazy factory shape exists for parity with TVDB and
// to leave room for future per-library opt-out.
func (e *Enricher) SetAniListFn(fn func() AniListAgent) {
	e.anilistFn = fn
}

// SetAnimeDBFn sets the lazy factory for the offline AniList-ID
// resolver (manami-project anime-offline-database). Called by
// anilistShowFallback as a recovery path when AniList live search
// misses — the dataset's curated synonyms list catches fansub-style
// folder names AniList's fuzzy search rejects. Returning nil from
// the factory disables the fallback.
func (e *Enricher) SetAnimeDBFn(fn func() AnimeDBLookup) {
	e.animeDBFn = fn
}

// SetLibraryAnimeCheckerFn sets the lazy factory for the per-library
// anime-flag lookup. When the lookup returns true for a show's
// library, the enrichShow agent order flips: AniList runs primary
// instead of fallback, with TMDB and TVDB as the secondary chain.
// Returning nil from the factory (or this never being called) leaves
// the enricher in default TMDB-first behaviour.
func (e *Enricher) SetLibraryAnimeCheckerFn(fn func() LibraryAnimeChecker) {
	e.libAnimeFn = fn
}

// libraryIsAnime returns true when the given library has its
// is_anime flag set. Returns false on any error or when the checker
// isn't wired — failing closed keeps the existing TMDB-first path
// for installs where the lookup hasn't been bootstrapped.
func (e *Enricher) libraryIsAnime(ctx context.Context, libraryID uuid.UUID) bool {
	if e.libAnimeFn == nil {
		return false
	}
	checker := e.libAnimeFn()
	if checker == nil {
		return false
	}
	is, err := checker.IsLibraryAnime(ctx, libraryID)
	if err != nil {
		e.logger.WarnContext(ctx, "library is_anime lookup failed; defaulting to false",
			"library_id", libraryID, "err", err)
		return false
	}
	return is
}

// libraryIsManga returns true when the library's type is `manga`.
// Flips the book enricher to AniList-primary metadata.
func (e *Enricher) libraryIsManga(ctx context.Context, libraryID uuid.UUID) bool {
	if e.libAnimeFn == nil {
		return false
	}
	checker := e.libAnimeFn()
	if checker == nil {
		return false
	}
	is, err := checker.IsLibraryManga(ctx, libraryID)
	if err != nil {
		e.logger.WarnContext(ctx, "library is_manga lookup failed; defaulting to false",
			"library_id", libraryID, "err", err)
		return false
	}
	return is
}

// SetMusicAgentFn sets the lazy factory for the music metadata client.
// The function is called per enrichment — return nil to skip music enrichment.
func (e *Enricher) SetMusicAgentFn(fn func() metadata.MusicAgent) {
	e.musicAgentFn = fn
}

// forceReenrichKey is a context key that signals the cascade should
// bypass the "already-has-summary-and-thumb" skip on episode rows.
// Set by EnrichItem (manual refresh from the detail-page button) and
// read by enrichSeasonChildren. The default zero value (skip enabled)
// is what scan-time enrichment wants — refreshing every episode on
// every scan would burn TMDB / AniList rate limits to no real gain.
type forceReenrichKey struct{}

// withForceReenrich returns a child context that signals the cascade
// to overwrite existing episode metadata. Used by manual refresh and
// by the franchise-walk path where prior anilist_ids may have been
// pointed at the wrong cour.
func withForceReenrich(ctx context.Context) context.Context {
	return context.WithValue(ctx, forceReenrichKey{}, true)
}

// shouldForceReenrich reads the force flag from the context. False
// in any path that didn't explicitly set it, including all scan-time
// flows.
func shouldForceReenrich(ctx context.Context) bool {
	v, _ := ctx.Value(forceReenrichKey{}).(bool)
	return v
}

// showCascadeKey is a context key marking that we're inside a show's
// child-enrichment cascade (enrichShowChildren → enrichSeason →
// enrichEpisode). enrichEpisode normally enriches the grandparent show
// when it looks un-enriched; inside the cascade the show was JUST
// enriched, so re-entering enrichShow would cycle show → seasons →
// episodes → show. For a show whose provider has no poster, PosterPath
// stays nil on every lap, the cycle never terminates, and the goroutine
// stack grows until the process dies with a fatal (unrecoverable)
// stack overflow.
type showCascadeKey struct{}

// withShowCascade marks the context as inside a show-children cascade.
func withShowCascade(ctx context.Context) context.Context {
	return context.WithValue(ctx, showCascadeKey{}, true)
}

// inShowCascade reads the cascade marker. False in any path that didn't
// pass through enrichShowChildren.
func inShowCascade(ctx context.Context) bool {
	v, _ := ctx.Value(showCascadeKey{}).(bool)
	return v
}

// ErrLinked refuses a title of a linked server (internal/linkshare): its
// details and artwork come from there.
var ErrLinked = errors.New("title belongs to a linked server")

func ownTitle(file *media.File) error {
	if file != nil && mediastore.IsRemote(file.FilePath) {
		return ErrLinked
	}
	return nil
}

// Enrich implements MetadataAgent. It's called for newly discovered files.
// Errors are logged but never propagated — a metadata failure must not abort a scan.
//
// The built-in agents run first; the metadata plugins, if any, then see the
// result and may fill or override unlocked fields (enricher_plugins.go). The
// plugin pass runs even when the built-in pass failed or had no agent: a
// plugin may be the only source an item has.
func (e *Enricher) Enrich(ctx context.Context, item *media.Item, file *media.File) error {
	if err := ownTitle(file); err != nil {
		return err
	}
	ctx = e.withLibraryLanguage(ctx, item.LibraryID)
	err := e.enrichBuiltIn(ctx, item, file)
	fileName := ""
	if file != nil {
		fileName = file.FilePath
	}
	e.runMetadataPlugins(ctx, item.ID, e.pluginArtDir(item, file), fileName)
	return err
}

// enrichBuiltIn is the built-in agents' pass for one item (see Enrich).
func (e *Enricher) enrichBuiltIn(ctx context.Context, item *media.Item, file *media.File) error {
	if isMusic(item) { // has nothing to do with TMDB, or its key
		if agent := e.musicAgent(); agent != nil {
			return e.enrichMusicItem(ctx, agent, item, file)
		}
		return nil
	}
	agent := e.agentFn()
	if agent == nil {
		// No metadata agent, but a movie's NFO collections are still
		// imported: they come from the files, not from TMDB.
		if item.Type == "movie" && e.nfoCollections != nil {
			e.importNFOCollections(ctx, item.LibraryID, item.ID, e.readMovieNFO(ctx, file))
		}
		// Kodi-named logo / banner / disc files are local too.
		e.localExtraArt(ctx, item, file)
		return nil
	}
	switch item.Type {
	case "movie":
		return e.enrichMovie(ctx, agent, item, file)
	case "show":
		return e.enrichShow(ctx, agent, item, file)
	case "season":
		return e.enrichSeason(ctx, agent, item, file)
	case "episode":
		// Standalone case (Enrich called for a single episode item, e.g.
		// admin "re-enrich item"). No prefetched season data — pay the
		// per-episode TMDB round-trip; this is rare and one-off.
		return e.enrichEpisode(ctx, agent, item, file, nil)
	case "book":
		// Books only get enriched when their library is a manga
		// library — the AniList agent is the only book-side
		// metadata source we ship today. Generic-book agents
		// (OpenLibrary / Hardcover) are a future track; until they
		// land, non-manga books stay at their scanner-derived state.
		if e.libraryIsManga(ctx, item.LibraryID) {
			return e.enrichManga(ctx, item, file)
		}
		return nil
	default:
		return nil
	}
}

// applyMovieNFO layers NFO values over the in-flight
// UpdateItemMetadataParams. NFO wins where it's populated — it's
// operator-curated data, not a scraper guess. Empty NFO fields fall
// through to whatever TMDB already set on p.
//
// Provider IDs (TMDB / IMDB) come through too: a Kodi/Jellyfin
// `<uniqueid type="tmdb">…</uniqueid>` is the operator declaring "this
// IS the canonical ID". Without propagating it, an NFO-enriched library
// would have metadata + posters but tmdb_id=NULL — every refresh-
// missing-art / scheduled-task pass would re-treat it as unmatched, and
// the admin Fix Match tray would surface it indefinitely as "needs a
// manual match" even though the NFO already declared the answer.
func applyMovieNFO(p *media.UpdateItemMetadataParams, m *nfo.Movie) {
	if m == nil {
		return
	}
	if m.Title != "" {
		p.Title = m.Title
		sortTitle := m.SortTitle
		if sortTitle == "" {
			sortTitle = m.Title
		}
		p.SortTitle = sortTitle
	}
	if m.OriginalTitle != "" {
		v := m.OriginalTitle
		p.OriginalTitle = &v
	}
	if m.Year != 0 {
		v := m.Year
		p.Year = &v
	}
	if m.Plot != "" {
		v := m.Plot
		p.Summary = &v
	}
	if m.Tagline != "" {
		v := m.Tagline
		p.Tagline = &v
	}
	if m.Rating > 0 {
		v := m.Rating
		p.Rating = &v
	}
	if m.MPAA != "" {
		v := m.MPAA
		p.ContentRating = &v
	}
	if m.RuntimeMin > 0 {
		ms := int64(m.RuntimeMin) * 60 * 1000
		p.DurationMS = &ms
	}
	if len(m.Genres) > 0 {
		p.Genres = m.Genres
	}
	if m.Premiered != nil {
		v := *m.Premiered
		p.OriginallyAvailableAt = &v
	}
	// Only set IDs when not already populated — when TMDB succeeded,
	// the result-based IDs are authoritative; NFO is the fallback.
	// (IMDB ID isn't on UpdateItemMetadataParams yet — the DB column
	// exists but the Update path doesn't expose it. Tracked as a
	// follow-up; the more impactful TMDB ID is what unblocks the
	// "Fix Match shows already-matched items" symptom.)
	if m.TMDBID != 0 && p.TMDBID == nil {
		v := m.TMDBID
		p.TMDBID = &v
	}
}

// writeNFOOnly persists NFO metadata when the TMDB lookup failed or
// wasn't configured. Missing posters aren't populated here — if the
// user cares they can drop a folder.jpg / poster.jpg next to the
// movie and the scanner's art discovery will pick it up on the
// next pass.
func (e *Enricher) writeNFOOnly(ctx context.Context, itemID uuid.UUID, file *media.File, m *nfo.Movie) error {
	p := media.UpdateItemMetadataParams{ID: itemID}
	applyMovieNFO(&p, m)
	if p.Title == "" {
		return nil // nothing useful in the NFO
	}
	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update item metadata (nfo-only): %w", err)
	}
	e.finishMovie(ctx, itemID, file, nil, m, false)
	e.logger.InfoContext(ctx, "item enriched from NFO (no TMDB match)",
		"item_id", itemID, "title", m.Title)
	return nil
}

// enrichManga runs AniList against a `book` row in a manga library.
// One file = one row at the scanner layer (no volume / chapter
// hierarchy yet — that's a v2.x track of its own), so this enrich
// shapes the manga as a top-level series row with mangaka + status
// + reading-direction metadata. The reader UI reads
// reading_direction at open time to flip page-flip orientation.
//
// Cover art comes from AniList's coverImage. Filename-derived title
// is the search input; AniList's English title (or romaji fallback)
// becomes the canonical title once matched. Operator's NFO / manual
// edits beat AniList — applied after the agent result lands.
func (e *Enricher) enrichManga(ctx context.Context, item *media.Item, file *media.File) error {
	if e.anilistFn == nil {
		return nil
	}
	al := e.anilistFn()
	if al == nil {
		return nil
	}

	// Title-derived search. parseBookTitle stripped volume / issue
	// prefixes at scan time, so item.Title is already a clean
	// series name in the common case ("Death Note Vol. 03" →
	// "Death Note"). Year hint comes from the optional year field
	// on the row when the operator's folder structure carried it.
	year := 0
	if item.Year != nil {
		year = *item.Year
	}

	result, err := al.SearchManga(ctx, item.Title, year)
	if err != nil || result == nil {
		e.logger.InfoContext(ctx, "anilist manga search found no result",
			"title", item.Title, "err", err)
		return nil
	}

	p := media.UpdateItemMetadataParams{
		ID:        item.ID,
		Title:     result.Title,
		SortTitle: result.Title,
	}
	if result.OriginalTitle != "" {
		v := result.OriginalTitle
		p.OriginalTitle = &v
	}
	if result.StartYear != 0 {
		v := result.StartYear
		p.Year = &v
	}
	if result.Summary != "" {
		v := result.Summary
		p.Summary = &v
	}
	if result.Rating != 0 {
		v := result.Rating
		p.Rating = &v
	}
	if result.ContentRating != "" {
		v := result.ContentRating
		p.ContentRating = &v
	}
	if len(result.Genres) > 0 {
		p.Genres = result.Genres
	}
	if len(result.Tags) > 0 {
		p.Tags = result.Tags
	}
	if result.AniListID != 0 {
		v := result.AniListID
		p.AniListID = &v
	}
	if result.MALID != 0 {
		v := result.MALID
		p.MALID = &v
	}
	if result.ReadingDirection != "" {
		v := result.ReadingDirection
		p.ReadingDirection = &v
	}

	// Cover art — drop alongside the manga file (volume / chapter
	// directory). Same shape as movie posters.
	place := e.mangaPlace(ctx, item, file)
	if place.own {
		e.takePictures(ctx, &p, place, result.PosterURL, "", false)
	}
	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update manga metadata: %w", err)
	}
	// In a folder with others, it takes the place of the cover that the scan has
	// made of the first page. Not before the title is stored: a series has it
	// once, and its other volumes keep their own covers.
	if !place.own && result.PosterURL != "" {
		if e.takePictures(ctx, &p, place, result.PosterURL, "", true); p.PosterPath != nil && *p.PosterPath != derefStr(item.PosterPath) {
			if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
				return fmt.Errorf("update manga cover: %w", err)
			}
		}
	}
	e.logger.InfoContext(ctx, "manga enriched",
		"item_id", item.ID,
		"title", p.Title,
		"anilist_id", result.AniListID,
		"author", result.Author,
		"status", result.SerializationStatus,
		"reading_direction", result.ReadingDirection)
	return nil
}

func (e *Enricher) enrichMovie(ctx context.Context, agent metadata.Agent, item *media.Item, file *media.File) error {
	// NFO sidecar (movie.nfo / <basename>.nfo) is an operator-curated
	// metadata source — if it exists we trust it over TMDB guesses.
	// Use its title for the TMDB search too (gets us better poster
	// matches when the filename is junk like "Movie_2009_WEB-DL").
	nfoMovie := e.readMovieNFO(ctx, file)
	// Last, after the TMDB match has recorded the movie's film series, so
	// an NFO set that is that series is recognised and skipped.
	defer e.importNFOCollections(ctx, item.LibraryID, item.ID, nfoMovie)

	// Clean the stored title before searching: items scanned before this fix
	// may have filenames like "Movie_Title_2009_1080p_WEB-DL" stored verbatim.
	searchTitle, extractedYear := cleanTitle(item.Title)
	year := 0
	if item.Year != nil {
		year = *item.Year
	}
	if year == 0 && extractedYear != nil {
		year = *extractedYear
	}
	// NFO overrides for the TMDB search terms — its title + year are
	// user-curated, so they beat whatever we derived from the filename.
	if nfoMovie != nil {
		if nfoMovie.Title != "" {
			searchTitle = nfoMovie.Title
		}
		if nfoMovie.Year != 0 {
			year = nfoMovie.Year
		}
	}

	// When the NFO declares a TMDB ID, fetch by ID directly — exact
	// lookup beats fuzzy search and avoids the "Dr. Strangelove or:
	// How I Learned to Stop Worrying and Love the Bomb" class of
	// long-title misses. Falls through to SearchMovie if RefreshMovie
	// fails for any reason (transient TMDB error, ID renumbered, etc.)
	// so a flaky exact lookup doesn't strand an otherwise-resolvable item.
	var (
		result *metadata.MovieResult
		err    error
	)
	if nfoMovie != nil && nfoMovie.TMDBID != 0 {
		result, err = agent.RefreshMovie(ctx, nfoMovie.TMDBID)
		if err != nil {
			e.logger.InfoContext(ctx, "tmdb refresh by NFO id failed; falling back to title search",
				"tmdb_id", nfoMovie.TMDBID, "err", err)
			result = nil
		}
	}
	if id := knownTMDBID(ctx, item); result == nil && id != 0 {
		result, err = agent.RefreshMovie(ctx, id)
		if err != nil {
			e.logger.InfoContext(ctx, "tmdb refresh by the item's id failed; falling back to title search",
				"item_id", item.ID, "tmdb_id", id, "err", err)
			result = nil
		}
	}
	if folder := inFolderName(ctx, filepath.Dir(file.FilePath), searchTitle, year); result == nil && folder.TMDBID != 0 {
		result, err = agent.RefreshMovie(ctx, folder.TMDBID)
		if err != nil || result == nil || !folder.fits(result.Year, result.Title, result.OriginalTitle) {
			e.logger.InfoContext(ctx, "the id in the folder's name leads to no film, or another one; falling back to title search",
				"item_id", item.ID, "title", searchTitle, "tmdb_id", folder.TMDBID, "err", err)
			result = nil
		}
	}
	if result == nil {
		// The probed runtime tells apart films sharing a title and year
		// ("Hero" 2018 is five films on TMDB) when the agent can use it.
		if rs, ok := agent.(metadata.RuntimeMovieSearcher); ok && file.DurationMS != nil && *file.DurationMS > 0 {
			runtime := time.Duration(*file.DurationMS) * time.Millisecond
			result, err = rs.SearchMovieWithRuntime(ctx, searchTitle, year, runtime)
		} else {
			result, err = agent.SearchMovie(ctx, searchTitle, year)
		}
	}
	if err != nil || result == nil {
		// No result or API error — not a scan-blocking error.
		e.logger.InfoContext(ctx, "tmdb search found no result",
			"title", item.Title, "year", year, "err", err)
		// Even without TMDB, NFO alone is enough to populate metadata
		// for a Kodi-migrated library. Write what we have.
		if nfoMovie != nil {
			return e.writeNFOOnly(ctx, item.ID, file, nfoMovie)
		}
		e.localExtraArt(ctx, item, file)
		return nil
	}

	p := media.UpdateItemMetadataParams{
		ID:        item.ID,
		Title:     result.Title,
		SortTitle: result.Title,
	}

	// Long-standing miss: enrichMovie was reading result.TMDBID for
	// the by-tmdb pre-flight but never assigning it to the params, so
	// every successful SearchMovie still left tmdb_id NULL on the row.
	// enrichShow / matchMovie / matchShow all set this; movie auto-
	// enrich was the only path leaking the id. Without it, even
	// well-matched movies stayed in the "unmatched" tray and the
	// scheduled refresh-missing-art task kept retrying them on every
	// pass with the same null result.
	if result.TMDBID != 0 {
		tmdbID := result.TMDBID
		p.TMDBID = &tmdbID
	}
	if result.OriginalTitle != "" {
		p.OriginalTitle = &result.OriginalTitle
	}
	if result.Year != 0 {
		p.Year = &result.Year
	}
	if result.Summary != "" {
		p.Summary = &result.Summary
	}
	if result.Tagline != "" {
		p.Tagline = &result.Tagline
	}
	if result.Rating != 0 {
		p.Rating = &result.Rating
	}
	if result.ContentRating != "" {
		p.ContentRating = &result.ContentRating
	}
	if result.DurationMS != 0 {
		p.DurationMS = &result.DurationMS
	}
	if len(result.Genres) > 0 {
		p.Genres = result.Genres
	}
	if !result.ReleaseDate.IsZero() {
		p.OriginallyAvailableAt = &result.ReleaseDate
	}

	// Download artwork next to the media file.
	e.takePictures(ctx, &p, e.filmPlace(ctx, item, file, result.Title, result.OriginalTitle), result.PosterURL, result.FanartURL, false)

	// NFO overrides happen LAST so user-curated data beats TMDB's
	// scrape. Artwork URLs (poster/fanart paths we just filled from
	// TMDB) stay — the NFO doesn't override those.
	applyMovieNFO(&p, nfoMovie)

	// Pre-flight merge with the same safety gate as enrichShow.
	// See mergeIsSafe for the accepted shapes (year-suffix variant or
	// TMDB-known original-title alias). Vague TMDB matches stay
	// unmatched and surface for manual Fix Match.
	//
	// Not for a DVR recording: each has an item of its own (media.Recording),
	// also one of a film that was recorded before under a slightly different
	// title. It keeps that title, unmatched.
	_, recording := media.RecordingFromFileName(file.FilePath)
	if result.TMDBID != 0 {
		if survivor, sErr := e.updater.GetItemByTMDBID(ctx, item.LibraryID, result.TMDBID); sErr == nil && survivor != nil && survivor.ID != item.ID {
			if recording {
				e.logger.InfoContext(ctx, "enrich: another item is this film already; leaving the recording unmatched",
					"item_id", item.ID, "title", item.Title, "other_id", survivor.ID, "tmdb_id", result.TMDBID)
				return nil
			}
			survivorOrig := ""
			if survivor.OriginalTitle != nil {
				survivorOrig = *survivor.OriginalTitle
			}
			canonOrig := result.OriginalTitle
			// A merge keeps the survivor's row and deletes this one, so an
			// admin's locked edits here would be lost. Leave it for Fix Match.
			if len(item.LockedFields) > 0 {
				e.logger.WarnContext(ctx, "enrich: skipping auto-merge — this row has admin-locked fields a merge would drop; resolve via Fix Match if appropriate",
					"loser_id", item.ID, "survivor_id", survivor.ID, "locked_fields", item.LockedFields)
				return nil
			}
			if mergeIsSafe(item.Title, survivor.Title, survivorOrig, canonOrig) {
				e.logger.InfoContext(ctx, "enrich: merging movie into existing canonical row",
					"loser_id", item.ID, "survivor_id", survivor.ID,
					"loser_title", item.Title, "survivor_title", survivor.Title,
					"tmdb_id", result.TMDBID)
				if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
					return fmt.Errorf("merge into canonical row: %w", err)
				}
				return nil
			}
			e.logger.WarnContext(ctx, "enrich: skipping risky auto-merge — sibling has same TMDB id but loser title isn't a year-suffix or alias variant; resolve via Fix Match if appropriate",
				"loser_id", item.ID, "loser_title", item.Title,
				"survivor_id", survivor.ID, "survivor_title", survivor.Title,
				"tmdb_id", result.TMDBID)
			return nil
		}
	}

	// Pre-flight #2 — by-title+year. The canonical (title, year) might
	// already live on an NFO-only sibling that has no provider IDs (so
	// the by-tmdb pre-flight above missed it). Without this fallback
	// the UPDATE collides on idx_media_items_library_type_title_year.
	// Same safety gate as the by-tmdb path: only merge when the loser's
	// title is plausibly the same content as the canonical.
	if p.Title != "" {
		var canonYear *int
		if p.Year != nil {
			y := *p.Year
			canonYear = &y
		}
		if survivor, sErr := e.updater.FindTopLevelItemByTitleYear(ctx, item.LibraryID, item.Type, p.Title, canonYear); sErr == nil && survivor != nil && survivor.ID != item.ID {
			if recording {
				e.logger.InfoContext(ctx, "enrich: another item has this film's title and year; leaving the recording unmatched",
					"item_id", item.ID, "title", item.Title, "other_id", survivor.ID, "tmdb_id", result.TMDBID)
				return nil
			}
			survivorOrig := ""
			if survivor.OriginalTitle != nil {
				survivorOrig = *survivor.OriginalTitle
			}
			// A merge keeps the survivor's row and deletes this one, so an
			// admin's locked edits here would be lost. Leave it for Fix Match.
			if len(item.LockedFields) > 0 {
				e.logger.WarnContext(ctx, "enrich: skipping auto-merge — this row has admin-locked fields a merge would drop; resolve via Fix Match if appropriate",
					"loser_id", item.ID, "survivor_id", survivor.ID, "locked_fields", item.LockedFields)
				return nil
			}
			if mergeIsSafe(item.Title, survivor.Title, survivorOrig, result.OriginalTitle) {
				e.logger.InfoContext(ctx, "enrich: merging into NFO-canonical sibling (movie)",
					"loser_id", item.ID, "survivor_id", survivor.ID,
					"title", p.Title, "tmdb_id", result.TMDBID)
				p.ID = survivor.ID
				if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
					return fmt.Errorf("update canonical sibling metadata: %w", err)
				}
				if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
					return fmt.Errorf("merge into canonical sibling: %w", err)
				}
				e.recordFranchise(ctx, survivor.ID, p.TMDBID, result)
				e.finishMovie(ctx, survivor.ID, file, result, nfoMovie, false)
				return nil
			}
			e.logger.WarnContext(ctx, "enrich: skipping risky title+year merge — sibling shares (title,year) but isn't a safe merge target",
				"loser_id", item.ID, "loser_title", item.Title,
				"survivor_id", survivor.ID, "survivor_title", survivor.Title)
			return nil
		}
	}

	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update item metadata: %w", err)
	}
	e.recordFranchise(ctx, item.ID, p.TMDBID, result)
	e.finishMovie(ctx, item.ID, file, result, nfoMovie, false)

	e.logger.InfoContext(ctx, "item enriched",
		"item_id", item.ID,
		"title", p.Title,
		"tmdb_id", result.TMDBID,
		"has_poster", p.PosterPath != nil,
		"from_nfo", nfoMovie != nil,
	)
	return nil
}

// mergeIsSafe gates the auto-merge in enrichShow / enrichMovie. A pre-
// flight merge fires when TMDB returns a canonical id that another
// row in the library is already attached to — but TMDB SearchTV
// happily returns its best-effort guess for queries it has no real
// match for, so a positive id collision alone is not enough to
// commit a destructive reparent + delete.
//
// Accepts two safe shapes:
//  1. The loser title equals the survivor's canonical title after
//     year-suffix-strip + alphanumeric normalization. Catches the
//     year-suffix duplicates the scanner produces today
//     ("1923 2022" → "1923", "Battlestar Galactica 1978" →
//     "Battlestar Galactica", "All Creatures Great Small 2020"
//     → "All Creatures Great & Small").
//  2. The loser title equals the survivor's original_title (or the
//     TMDB result's original_title) under the same normalization.
//     Catches cross-language aliases ("La casa de papel" →
//     "Money Heist", "El Descubrimiento de las Brujas" →
//     "A Discovery of Witches") which the title comparison would
//     reject but which TMDB knows are the same show.
//
// Anything else (vague TMDB matches, spinoffs, regional variants
// like "Ghosts UK") returns false. The caller should log + leave the
// loser unmatched so the operator can use Fix Match to resolve.
func mergeIsSafe(loserTitle, survivorTitle, survivorOriginalTitle, canonicalOriginalTitle string) bool {
	loserNorm := normalizeForMerge(loserTitle)
	if loserNorm == "" {
		return false
	}
	if loserNorm == normalizeForMerge(survivorTitle) {
		return true
	}
	if survivorOriginalTitle != "" && loserNorm == normalizeForMerge(survivorOriginalTitle) {
		return true
	}
	if canonicalOriginalTitle != "" && loserNorm == normalizeForMerge(canonicalOriginalTitle) {
		return true
	}
	return false
}

// normalizeForMerge mirrors the dedupe ladder closely enough to
// catch the year-suffix and punctuation-variant cases. Strips a
// trailing 4-digit year, lowercases, drops non-alphanumeric
// characters. Intentionally simpler than normalize_dedupe_title()
// in 00001_init.sql — we only need it to recognise sameness of two
// titles that the scanner / TMDB both think identify the same show.
var trailingYearRE = regexp.MustCompile(`[\s\-]+[\(\[]?(19|20)\d{2}[\)\]]?\s*$`)

func normalizeForMerge(s string) string {
	s = trailingYearRE.ReplaceAllString(s, "")
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// applyShowNFO layers NFO values over TMDB-derived UpdateItemMetadataParams
// for tvshow.nfo. Same philosophy as applyMovieNFO — operator-curated
// data wins.
func applyShowNFO(p *media.UpdateItemMetadataParams, s *nfo.Show) {
	if s == nil {
		return
	}
	if s.Title != "" {
		p.Title = s.Title
		sortTitle := s.SortTitle
		if sortTitle == "" {
			sortTitle = s.Title
		}
		p.SortTitle = sortTitle
	}
	if s.OriginalTitle != "" {
		v := s.OriginalTitle
		p.OriginalTitle = &v
	}
	if s.Year != 0 {
		v := s.Year
		p.Year = &v
	}
	if s.Plot != "" {
		v := s.Plot
		p.Summary = &v
	}
	if s.Rating > 0 {
		v := s.Rating
		p.Rating = &v
	}
	if s.ContentRating != "" {
		v := s.ContentRating
		p.ContentRating = &v
	}
	if len(s.Genres) > 0 {
		p.Genres = s.Genres
	}
	if s.Premiered != nil {
		v := *s.Premiered
		p.OriginallyAvailableAt = &v
	}
	// Provider IDs from <uniqueid> tags. Same rationale as
	// applyMovieNFO: an NFO that declares the canonical TMDB / TVDB
	// ID is operator authority, and persisting it keeps the row out
	// of the Fix Match tray and lets scheduled refresh tasks reach
	// the right rows.
	if s.TMDBID != 0 && p.TMDBID == nil {
		v := s.TMDBID
		p.TMDBID = &v
	}
	if s.TVDBID != 0 && p.TVDBID == nil {
		v := s.TVDBID
		p.TVDBID = &v
	}
}

// enrichShow searches TMDB for the show and updates metadata, poster, and fanart.
func (e *Enricher) enrichShow(ctx context.Context, agent metadata.Agent, item *media.Item, file *media.File) error {
	// tvshow.nfo lives in the show directory (two levels up from the
	// episode file: episode → season → show). Reads happen before the
	// TMDB search so the NFO's title can feed a more accurate search.
	var nfoShow *nfo.Show
	showDir := showDirFromFile(file.FilePath)
	if showDir != "" {
		if nfoPath, err := nfo.FindShowNFO(showDir); err == nil {
			if f, err := e.openNFO(ctx, nfoPath, file.FilePath); err == nil {
				parsed, perr := nfo.ParseShow(f)
				_ = f.Close()
				if perr == nil {
					nfoShow = parsed
					if nfo.IsOurs(nfoPath) {
						nfoShow = ownShowNFO(parsed) // see ownShowNFO
					}
				} else {
					e.logger.WarnContext(ctx, "tvshow.nfo parse failed; falling through to TMDB",
						"path", nfoPath, "err", perr)
				}
			}
		}
	}

	searchTitle, extractedYear := cleanTitle(item.Title)
	year := 0
	if item.Year != nil {
		year = *item.Year
	}
	if year == 0 && extractedYear != nil {
		year = *extractedYear
	}
	if nfoShow != nil {
		if nfoShow.Title != "" {
			searchTitle = nfoShow.Title
		}
		if nfoShow.Year != 0 {
			year = nfoShow.Year
		}
	}

	// Per-library is_anime flag flips agent priority. Anime libraries
	// get AniList first (richer anime metadata even when TMDB has
	// the show); non-anime libraries keep TMDB-first (avoids spurious
	// AniList matches for Western shows that share a title with an
	// anime).
	// Same pattern as enrichMovie: when the tvshow.nfo declares a
	// TMDB ID, prefer RefreshTV(id) over the fuzzy searchShow. The
	// fuzzy path stays as the fallback if the exact lookup fails.
	var result *metadata.TVShowResult
	if nfoShow != nil && nfoShow.TMDBID != 0 {
		if r, refreshErr := agent.RefreshTV(ctx, nfoShow.TMDBID); refreshErr == nil && r != nil {
			result = r
		} else {
			e.logger.InfoContext(ctx, "tmdb refresh by NFO id failed; falling back to title search",
				"tmdb_id", nfoShow.TMDBID, "err", refreshErr)
		}
	}
	if result == nil {
		isAnime := e.libraryIsAnime(ctx, item.LibraryID)
		if result = e.knownShow(ctx, agent, item, isAnime); result == nil {
			result = e.searchShow(ctx, agent, searchTitle, year, isAnime, inFolderName(ctx, showDir, searchTitle, year))
		}
	}
	if result == nil {
		e.logger.InfoContext(ctx, "no metadata source matched show",
			"title", item.Title)
		// Fall back to NFO-only when none of TMDB / AniList / TVDB
		// matched.
		if nfoShow != nil {
			p := media.UpdateItemMetadataParams{ID: item.ID}
			applyShowNFO(&p, nfoShow)
			if p.Title != "" {
				if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
					return fmt.Errorf("update show metadata (nfo-only): %w", err)
				}
				e.finishShow(ctx, item.ID, file, nil, nfoShow, false)
				e.logger.InfoContext(ctx, "show enriched from NFO (no TMDB/TVDB match)",
					"item_id", item.ID, "title", nfoShow.Title)
				return nil
			}
		}
		e.localExtraArt(ctx, item, file)
		return nil
	}
	if result.PosterURL == "" {
		// TMDB matched but has no poster — ask TVDB for art while keeping
		// TMDB's other fields. TVDB takes only a series of the name asked
		// for, and TMDB may have matched the folder by an alternative
		// title, so its own name gets a turn too.
		if merged := firstShow([]string{searchTitle, result.Title}, func(name string) *metadata.TVShowResult {
			return e.tvdbShowFallback(ctx, name, year, result)
		}); merged != nil {
			result = merged
		}
	}

	p := media.UpdateItemMetadataParams{
		ID:        item.ID,
		Title:     result.Title,
		SortTitle: result.Title,
	}
	if result.TMDBID != 0 {
		tmdbID := result.TMDBID
		p.TMDBID = &tmdbID
	}
	if result.AniListID != 0 {
		anilistID := result.AniListID
		p.AniListID = &anilistID
		// Walk the AniList relations graph to compute a stable
		// franchise_id (smallest AniList ID in the PREQUEL/SEQUEL/PARENT
		// connected subgraph, filtered to TV / TV_SHORT). This is what
		// lets the UI optionally collapse "Dr. STONE" / "Dr. STONE
		// SCIENCE FRONTIERS" / "Dr. STONE: STONE WARS" into a single
		// franchise card without us regexing titles. Failures (offline,
		// rate-limited) are non-fatal — leave franchise_id nil and a
		// later refresh-missing-art / re-scan will fill it in.
		if fid := e.computeFranchiseID(ctx, anilistID); fid != 0 {
			f := fid
			p.FranchiseID = &f
		}
	}
	if result.MALID != 0 {
		malID := result.MALID
		p.MALID = &malID
	}
	if result.TVDBID != 0 {
		tvdbID := result.TVDBID
		p.TVDBID = &tvdbID
	}

	if result.OriginalTitle != "" {
		p.OriginalTitle = &result.OriginalTitle
	}
	if result.FirstAirYear != 0 {
		p.Year = &result.FirstAirYear
	}
	if result.Summary != "" {
		p.Summary = &result.Summary
	}
	if result.Rating != 0 {
		p.Rating = &result.Rating
	}
	if result.ContentRating != "" {
		p.ContentRating = &result.ContentRating
	}
	if len(result.Genres) > 0 {
		p.Genres = result.Genres
	}

	// Download artwork next to the media files. For a show, go up to the
	// show root directory (parent of the season dir containing the episode file).
	e.takePictures(ctx, &p, e.showPlace(ctx, item, file, result.Title, result.OriginalTitle), result.PosterURL, result.FanartURL, false)

	// NFO wins where it has values — applied after TMDB so a Kodi-curated
	// tvshow.nfo beats a TMDB guess on title/plot/genres.
	applyShowNFO(&p, nfoShow)

	// Pre-flight merge: if another row in this library is already
	// attached to the canonical TMDB id, the UpdateItemMetadata below
	// would crash with the idx_media_items_library_type_title_year
	// unique-constraint violation. Reparent this row's children onto
	// the survivor and stop — but ONLY when we can prove the loser is
	// the same show under year-suffix-strip rules.
	//
	// SAFETY GATE: TMDB SearchTV returns a best-effort guess for any
	// query, including queries it has no real match for ("100 Day
	// Hotel Challenge" hands back tmdb 83649 = Lupin). Without the
	// gate, the merge bonded unrelated content together — a
	// destructive operation that's hard to undo. The gate accepts only
	// the cases the dedupe ladder is designed for:
	//   * loser title equals survivor title after year-suffix strip
	//     and normalization ("1923 2022" → "1923",
	//     "Battlestar Galactica 1978" → "Battlestar Galactica",
	//     "All Creatures Great Small 2020" → "All Creatures Great & Small"),
	//   * OR loser title equals the survivor's original_title
	//     (cross-language: "La casa de papel" → "Money Heist",
	//     "El Descubrimiento de las Brujas" → "A Discovery of Witches").
	// Bad TMDB matches now stay unmatched and surface in the unmatched
	// list for manual Fix Match. Operator can also see WHY they were
	// rejected via the warn-level log below.
	if result.TMDBID != 0 {
		if survivor, sErr := e.updater.GetItemByTMDBID(ctx, item.LibraryID, result.TMDBID); sErr == nil && survivor != nil && survivor.ID != item.ID {
			survivorOrig := ""
			if survivor.OriginalTitle != nil {
				survivorOrig = *survivor.OriginalTitle
			}
			canonOrig := result.OriginalTitle
			// A merge keeps the survivor's row and deletes this one, so an
			// admin's locked edits here would be lost. Leave it for Fix Match.
			if len(item.LockedFields) > 0 {
				e.logger.WarnContext(ctx, "enrich: skipping auto-merge — this row has admin-locked fields a merge would drop; resolve via Fix Match if appropriate",
					"loser_id", item.ID, "survivor_id", survivor.ID, "locked_fields", item.LockedFields)
				return nil
			}
			if mergeIsSafe(item.Title, survivor.Title, survivorOrig, canonOrig) {
				e.logger.InfoContext(ctx, "enrich: merging into existing canonical row",
					"loser_id", item.ID, "survivor_id", survivor.ID,
					"loser_title", item.Title, "survivor_title", survivor.Title,
					"tmdb_id", result.TMDBID)
				if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
					return fmt.Errorf("merge into canonical row: %w", err)
				}
				return nil
			}
			e.logger.WarnContext(ctx, "enrich: skipping risky auto-merge — sibling has same TMDB id but loser title isn't a year-suffix or alias variant; resolve via Fix Match if appropriate",
				"loser_id", item.ID, "loser_title", item.Title,
				"survivor_id", survivor.ID, "survivor_title", survivor.Title,
				"tmdb_id", result.TMDBID)
			return nil
		}
	}

	// Pre-flight #2 — by-title+year. Same shape as enrichMovie's
	// title+year fallback: catches NFO-only siblings whose canonical
	// (title, year) collides with what we're about to write.
	if p.Title != "" {
		var canonYear *int
		if p.Year != nil {
			y := *p.Year
			canonYear = &y
		}
		if survivor, sErr := e.updater.FindTopLevelItemByTitleYear(ctx, item.LibraryID, item.Type, p.Title, canonYear); sErr == nil && survivor != nil && survivor.ID != item.ID {
			survivorOrig := ""
			if survivor.OriginalTitle != nil {
				survivorOrig = *survivor.OriginalTitle
			}
			// A merge keeps the survivor's row and deletes this one, so an
			// admin's locked edits here would be lost. Leave it for Fix Match.
			if len(item.LockedFields) > 0 {
				e.logger.WarnContext(ctx, "enrich: skipping auto-merge — this row has admin-locked fields a merge would drop; resolve via Fix Match if appropriate",
					"loser_id", item.ID, "survivor_id", survivor.ID, "locked_fields", item.LockedFields)
				return nil
			}
			if mergeIsSafe(item.Title, survivor.Title, survivorOrig, result.OriginalTitle) {
				e.logger.InfoContext(ctx, "enrich: merging into NFO-canonical sibling (show)",
					"loser_id", item.ID, "survivor_id", survivor.ID,
					"title", p.Title, "tmdb_id", result.TMDBID)
				p.ID = survivor.ID
				if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
					return fmt.Errorf("update canonical sibling metadata: %w", err)
				}
				if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
					return fmt.Errorf("merge into canonical sibling: %w", err)
				}
				e.finishShow(ctx, survivor.ID, file, result, nfoShow, false)
				// Reload survivor and cascade onto IT — children that
				// were just reparented need enrichment against the
				// freshly-applied IDs.
				if reloaded, gErr := e.updater.GetItem(ctx, survivor.ID); gErr == nil {
					e.enrichShowChildren(ctx, agent, reloaded, file)
				}
				return nil
			}
			e.logger.WarnContext(ctx, "enrich: skipping risky title+year merge (show) — sibling shares (title,year) but isn't a safe merge target",
				"loser_id", item.ID, "loser_title", item.Title,
				"survivor_id", survivor.ID, "survivor_title", survivor.Title)
			return nil
		}
	}

	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update show metadata: %w", err)
	}
	e.finishShow(ctx, item.ID, file, result, nfoShow, false)

	e.logger.InfoContext(ctx, "show enriched",
		"item_id", item.ID,
		"title", p.Title,
		"tmdb_id", result.TMDBID,
		"has_poster", p.PosterPath != nil,
		"from_nfo", nfoShow != nil,
	)

	// Per-season AniList linking for anime franchises. Anime cours are
	// distinct Media rows on AniList — Solo Leveling S1 (153406) and
	// S2 (151807) have different streamingEpisodes lists. We walk the
	// PREQUEL/SEQUEL chain from whatever Media row matched and map
	// each row to a Season under our show by start-year ordering.
	// Without this, every season cascades against the same anilist_id
	// and Season 1 silently picks up Season 2's episode titles via
	// position fallback.
	if result.AniListID != 0 {
		e.attachAniListFranchiseToSeasons(ctx, item.ID, result.AniListID)
	}

	// After enriching the show, trigger enrichment for its seasons.
	e.enrichShowChildren(ctx, agent, item, file)

	return nil
}

// enrichShowChildren enriches all seasons (and their episodes) under a show
// after the show itself has been enriched. This ensures that when a show is
// first scanned, all its seasons and episodes also get TMDB metadata.
func (e *Enricher) enrichShowChildren(ctx context.Context, agent metadata.Agent, show *media.Item, file *media.File) {
	// Every caller has just enriched/matched this show — mark the cascade
	// so enrichEpisode below doesn't re-enter enrichShow on it (see
	// showCascadeKey).
	ctx = withShowCascade(ctx)

	// Re-load the show to pick up the IDs we just saved (any of TMDB,
	// TVDB, or AniList unlocks the cascade — enrichSeason / enrichEpisode
	// know how to fall back across providers).
	show, err := e.updater.GetItem(ctx, show.ID)
	if err != nil {
		return
	}
	if show.TMDBID == nil && show.TVDBID == nil && show.AniListID == nil {
		return
	}

	seasons, err := e.updater.ListChildren(ctx, show.ID)
	if err != nil {
		return
	}
	for i := range seasons {
		s := &seasons[i]
		if s.Type != "season" {
			continue
		}
		// Scan-time path skips already-postered seasons (their TMDB
		// season metadata is rarely worth re-fetching); manual
		// refresh (forceReenrich) re-runs every season so the
		// episode cascade underneath also re-runs.
		if !shouldForceReenrich(ctx) && s.PosterPath != nil {
			continue
		}
		if err := e.enrichSeason(ctx, agent, s, e.ownFile(ctx, s.ID, file)); err != nil {
			e.logger.WarnContext(ctx, "season enrich in cascade failed",
				"season_id", s.ID, "err", err)
		}
	}
}

// enrichSeason fetches season metadata from TMDB using the parent show's TMDB ID. file
// is one of the season's own: the poster goes beside it.
func (e *Enricher) enrichSeason(ctx context.Context, agent metadata.Agent, item *media.Item, file *media.File) error {
	if item.ParentID == nil || item.Index == nil {
		return nil
	}

	// Load parent show to get TMDB ID.
	show, err := e.updater.GetItem(ctx, *item.ParentID)
	if err != nil {
		return fmt.Errorf("get parent show for season: %w", err)
	}
	if show.TMDBID == nil && show.TVDBID == nil && show.AniListID == nil {
		// Show hasn't been enriched yet; season enrichment will happen when
		// the show is enriched (via enrichShowChildren).
		return nil
	}

	// TMDB-side season metadata only fires when we have a TMDB ID.
	// Anime shows matched on AniList alone skip the season fetch (AniList
	// doesn't model anime by season anyway — sequels are separate Media
	// rows) but still cascade to episode-level enrichment below.
	//
	// preloadedEpisodes carries the season's full episode list out to
	// the cascade so each episode can skip its own TMDB round-trip.
	// Empty when TMDB wasn't called or returned nothing — the cascade
	// falls back to TVDB / AniList per episode in that case.
	var preloadedEpisodes []metadata.EpisodeResult
	if show.TMDBID != nil {
		result, err := agent.GetSeason(ctx, *show.TMDBID, *item.Index)
		if err != nil {
			e.logger.InfoContext(ctx, "tmdb get season found no result",
				"show_tmdb_id", *show.TMDBID, "season", *item.Index, "err", err)
		} else {
			preloadedEpisodes = result.Episodes
			p := media.UpdateItemMetadataParams{
				ID:        item.ID,
				Title:     result.Name,
				SortTitle: result.Name,
			}
			if result.Summary != "" {
				p.Summary = &result.Summary
			}
			if !result.AirDate.IsZero() {
				p.OriginallyAvailableAt = &result.AirDate
			}

			// Download season poster next to the episode files (season directory).
			e.takePictures(ctx, &p, e.seasonPlace(ctx, show, item, file), result.PosterURL, "", false)

			if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
				return fmt.Errorf("update season metadata: %w", err)
			}

			e.logger.InfoContext(ctx, "season enriched",
				"item_id", item.ID,
				"title", result.Name,
				"season_num", result.Number,
			)
		}
	}

	// Cascade: enrich episodes under this season. Runs even when TMDB
	// season metadata was skipped above so anime libraries with only an
	// AniList ID still get per-episode titles + thumbnails from the
	// streamingEpisodes fallback in enrichEpisode. preloadedEpisodes
	// is the batch from the season fetch above; per-episode TMDB calls
	// only fire when this slice doesn't cover an episode.
	e.enrichSeasonChildren(ctx, agent, show, item, file, preloadedEpisodes)

	return nil
}

// enrichSeasonChildren enriches all episodes under a season after the season
// has been enriched. Runs whenever the show has *any* provider ID
// (TMDB, TVDB, or AniList) — enrichEpisode itself handles the
// fallback chain across providers, so the cascade no longer needs
// to gate on TMDB.
func (e *Enricher) enrichSeasonChildren(ctx context.Context, agent metadata.Agent, show *media.Item, season *media.Item, file *media.File, preloaded []metadata.EpisodeResult) {
	if season.Index == nil {
		return
	}
	if show.TMDBID == nil && show.TVDBID == nil && show.AniListID == nil {
		return
	}

	// Index the preloaded TMDB season episodes by episode number so
	// each child can grab its own row in O(1) without another network
	// call. preloaded is empty when TMDB wasn't queried (no show TMDB
	// ID) or returned no data — the cascade falls through to per-
	// episode TVDB / AniList lookups in that case.
	preloadedByNum := make(map[int]*metadata.EpisodeResult, len(preloaded))
	for i := range preloaded {
		ep := &preloaded[i]
		preloadedByNum[ep.EpisodeNum] = ep
	}

	episodes, err := e.updater.ListChildren(ctx, season.ID)
	if err != nil {
		return
	}
	for i := range episodes {
		ep := &episodes[i]
		if ep.Type != "episode" {
			continue
		}
		// Skip episodes that already have both metadata and artwork —
		// the scan-time cascade hits every episode every time, and
		// re-fetching identical data on every rescan would burn
		// rate limits with no behavioural gain. Manual refresh
		// (forceReenrich set in ctx) bypasses the skip so prior
		// wrong data — e.g. Season 1 episodes that picked up Season
		// 2 titles before the per-season anilist_id wiring landed —
		// gets replaced.
		// A multi-episode item a rescan just gave its range still carries
		// the range default title and must be re-enriched for its joined
		// title (see applyEpisodeRange / itemNeedsEnrich).
		if !shouldForceReenrich(ctx) && ep.Summary != nil && ep.ThumbPath != nil && !hasRangeDefaultTitle(ep) {
			continue
		}
		// The season's bulk fetch covers every episode of a multi-episode
		// item, not just its first.
		prefetch := func(n int) *metadata.EpisodeResult { return preloadedByNum[n] }
		if err := e.enrichEpisodeWith(ctx, agent, ep, e.ownFile(ctx, ep.ID, file), prefetch); err != nil {
			e.logger.WarnContext(ctx, "episode enrich in cascade failed",
				"episode_id", ep.ID, "err", err)
		}
	}
}

// enrichEpisode fetches episode metadata from TMDB using the grandparent
// show's TMDB ID and the season/episode indices.
// applyEpisodeNFO overrides TMDB/TVDB fields with values from the
// episode-specific NFO (<basename>.nfo with <episodedetails>). NFO
// is the operator's hand-edit so its title/plot win.
func applyEpisodeNFO(p *media.UpdateItemMetadataParams, e *nfo.Episode) {
	if e == nil {
		return
	}
	if e.Title != "" {
		p.Title = e.Title
		p.SortTitle = e.Title
	}
	if e.Plot != "" {
		v := e.Plot
		p.Summary = &v
	}
	if e.Rating > 0 {
		v := e.Rating
		p.Rating = &v
	}
	if e.Aired != nil {
		v := *e.Aired
		p.OriginallyAvailableAt = &v
	}
	if e.RuntimeMin > 0 {
		ms := int64(e.RuntimeMin) * 60 * 1000
		p.DurationMS = &ms
	}
}

// enrichEpisode applies metadata to a single episode item. When prefetched
// is non-nil (the common path — set by enrichSeasonChildren from the
// season's bulk fetch), no TMDB GetEpisode call is made: the data was
// already pulled in the parent season's response. The TVDB and AniList
// fallback paths still fire when prefetched is nil and the show carries
// the corresponding ID, so anime-only and TVDB-only libraries still get
// per-episode data. Standalone re-enrichment (admin "re-enrich item")
// passes prefetched=nil and pays the round-trip — fine because it's a
// one-off, not the bulk scan path.
func (e *Enricher) enrichEpisode(ctx context.Context, agent metadata.Agent, item *media.Item, file *media.File, prefetched *metadata.EpisodeResult) error {
	return e.enrichEpisodeWith(ctx, agent, item, file, func(n int) *metadata.EpisodeResult {
		if item.Index != nil && n == *item.Index {
			return prefetched
		}
		return nil
	})
}

// enrichEpisodeWith is enrichEpisode with the season's bulk data handed in
// per episode number (prefetch returns nil for a number it doesn't hold),
// so a multi-episode item can take every episode it covers from it.
//
// A multi-episode item (IndexEnd set: "S01E01-E02") is looked up episode by
// episode and named by joinEpisodeTitles; summary, air date, rating and
// thumbnail come from its first episode (mergeEpisodeResults). Its runtime
// is the file's, never a provider's single-episode runtime: an NFO runtime
// is not applied to it.
//
// A show numbered in DVD or absolute order (episodeOrderFor) is looked up
// in that order first (episodeOrdering); the season's bulk data is aired
// data and only used when the order isn't available, together with the
// rest of the aired chain.
func (e *Enricher) enrichEpisodeWith(ctx context.Context, agent metadata.Agent, item *media.Item, file *media.File, prefetch func(n int) *metadata.EpisodeResult) error {
	if item.ParentID == nil || item.Index == nil {
		return nil
	}

	// Episode NFO lives next to the media file, same basename. Read
	// before TMDB so we can fall back to the NFO when the online
	// lookup can't find the episode.
	var nfoEpisode *nfo.Episode
	if nfoPath, err := nfo.FindEpisodeNFO(file.FilePath); err == nil {
		if f, ferr := e.openNFO(ctx, nfoPath, file.FilePath); ferr == nil {
			parsed, perr := nfo.ParseEpisode(f)
			_ = f.Close()
			// An episode NFO OnScreen wrote is the database's own record
			// (see ownMovieNFO); the episode is found by its numbers.
			if perr == nil && !nfo.IsOurs(nfoPath) {
				nfoEpisode = parsed
			} else if perr != nil {
				e.logger.WarnContext(ctx, "episode NFO parse failed",
					"path", nfoPath, "err", perr)
			}
		}
	}

	// Load parent season.
	season, err := e.updater.GetItem(ctx, *item.ParentID)
	if err != nil {
		return fmt.Errorf("get parent season for episode: %w", err)
	}
	if season.ParentID == nil || season.Index == nil {
		return nil
	}

	// Load grandparent show.
	show, err := e.updater.GetItem(ctx, *season.ParentID)
	if err != nil {
		return fmt.Errorf("get grandparent show for episode: %w", err)
	}
	if (show.TMDBID == nil && show.TVDBID == nil && show.AniListID == nil) || show.PosterPath == nil {
		if inShowCascade(ctx) {
			// The show was enriched at the top of this very cascade. If
			// PosterPath is still nil the provider has no poster (or its
			// download keeps failing) — a fact re-running enrichShow can't
			// change. Re-entering it here recursed show → seasons →
			// episodes → show without bound (see showCascadeKey). Proceed
			// with whatever provider IDs the show has; with none there's
			// nothing to look the episode up against.
			if show.TMDBID == nil && show.TVDBID == nil && show.AniListID == nil {
				return nil
			}
		} else {
			// Show hasn't been enriched yet, or is missing artwork — enrich it.
			// enrichShow will cascade down to seasons and episodes.
			if err := e.enrichShow(ctx, agent, show, file); err != nil {
				e.logger.WarnContext(ctx, "cascade show enrich from episode failed",
					"show_id", show.ID, "err", err)
			}
			// The scan enriches episodes, not shows, so this is where a
			// show meets the metadata plugins outside a manual refresh.
			e.runMetadataPlugins(ctx, show.ID, showDirFromFile(file.FilePath), "")
			// Re-load show to pick up TMDB / TVDB / AniList IDs.
			show, err = e.updater.GetItem(ctx, show.ID)
			if err != nil || (show.TMDBID == nil && show.TVDBID == nil && show.AniListID == nil) {
				return nil // show enrichment failed; no provider IDs to look up against
			}
		}
	}

	// The episodes this item covers: one, or first..last of a
	// multi-episode file. Each is looked up through lookupEpisode's
	// provider chain.
	last := *item.Index
	if item.IndexEnd != nil && *item.IndexEnd > last {
		last = *item.IndexEnd
	}
	var ordering *metadata.EpisodeOrdering
	if order := e.episodeOrderFor(ctx, show); order != metadata.EpisodeOrderAired {
		ordering = e.episodeOrdering(ctx, agent, show, order)
	}
	results := make([]*metadata.EpisodeResult, 0, last-*item.Index+1)
	for n := *item.Index; n <= last; n++ {
		results = append(results, e.lookupEpisode(ctx, agent, show, season, n, ordering, prefetch(n)))
	}
	result := mergeEpisodeResults(results)
	if result == nil {
		// All providers returned nothing usable; episode stays at its
		// filename-derived title.
		return nil
	}

	p := media.UpdateItemMetadataParams{
		ID:        item.ID,
		Title:     item.Title,
		SortTitle: item.Title,
	}
	// Only overwrite the title when the provider actually gave us one. Every
	// sibling applier already guards this (applyEpisodeNFO, applyMovieNFO,
	// applyShowNFO); this path did not, and wrote result.Title unconditionally.
	//
	// AniList's streamingEpisodes list — the fallback used for anime libraries
	// with no TMDB/TVDB key, which is exactly when this path runs — labels most
	// shows as a bare "Episode 13" with no dash or colon. The parser's optional
	// title group then doesn't participate and it returns ("", 13), so
	// enrichment REPLACED the filename-derived episode name with an empty
	// string across the library. Falling back to the existing title means a
	// provider with no name to offer leaves the current one alone.
	if result.Title != "" {
		p.Title = result.Title
		p.SortTitle = result.Title
	}
	if result.Summary != "" {
		p.Summary = &result.Summary
	}
	if result.Rating != 0 {
		p.Rating = &result.Rating
	}
	if !result.AirDate.IsZero() {
		p.OriginallyAvailableAt = &result.AirDate
	}

	// Download episode thumb next to the episode file.
	artDir := filepath.Dir(file.FilePath)
	if e.artwork != nil && result.ThumbURL != "" && artDir != "" && artDir != "." {
		absPath, err := e.artwork.DownloadThumb(ctx, item.ID, result.ThumbURL, artDir)
		if err != nil {
			e.logger.WarnContext(ctx, "episode thumb download failed",
				"item_id", item.ID, "err", err)
		} else {
			e.setRelPath(&p.ThumbPath, absPath)
		}
	}

	// Apply NFO last so user-curated fields beat TMDB/TVDB. A
	// multi-episode file's NFO runtime is one episode's; its runtime is
	// the file's.
	if nfoEpisode != nil && last > *item.Index {
		nfoEpisode.RuntimeMin = 0
	}
	applyEpisodeNFO(&p, nfoEpisode)

	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update episode metadata: %w", err)
	}
	e.WriteItemNFO(ctx, item.ID)

	e.logger.InfoContext(ctx, "episode enriched",
		"item_id", item.ID,
		"title", p.Title,
		"season", *season.Index,
		"episode", *item.Index,
		"episode_end", last,
		"from_nfo", nfoEpisode != nil,
	)
	return nil
}

// lookupEpisode finds the metadata for episode n of season (the file's
// numbering) of show. With ordering (a DVD or absolute order the show is
// numbered in) the episode is looked up there first; when the ordering
// doesn't have it, or there is none, the aired chain runs. nil when no
// provider has it.
//
// Aired chain, in order:
//  1. prefetched — the season's bulk TMDB fetch; no network round-trip.
//  2. TMDB by `show.TMDBID`         (best for mainstream shows + cross-anime)
//  3. TVDB by `show.TVDBID`         (anime episode data; mainstream-show fallback)
//  4. AniList streamingEpisodes     (title + thumbnail only; last resort)
//
// AniList catches the show match (so the scanner records `anilist_id` and
// the cross-harvested TMDB / TVDB ID); per-episode enrichment runs against
// whichever of TMDB / TVDB is set, and AniList's list only when neither
// has the episode.
//
// The pre-fix logic returned early when `show.TMDBID == nil` — orphaning
// episodes on anime libraries that AniList matched (and for which we
// cross-harvested only TVDB). Now: TVDB stands alone as a primary source
// when TMDB ID is absent, instead of being gated behind a failed TMDB
// call.
func (e *Enricher) lookupEpisode(ctx context.Context, agent metadata.Agent, show, season *media.Item, n int, ordering *metadata.EpisodeOrdering, prefetched *metadata.EpisodeResult) *metadata.EpisodeResult {
	if ordering != nil {
		if r := ordering.Lookup(*season.Index, n); r != nil {
			return r
		}
		e.logger.InfoContext(ctx, "episode not in the show's episode order; using aired order",
			"show_id", show.ID, "episode_order", ordering.Order,
			"season", *season.Index, "episode", n)
	}

	var (
		result *metadata.EpisodeResult
		err    error
	)

	var tvdbClient TVDBFallback
	if e.tvdbFn != nil {
		tvdbClient = e.tvdbFn()
	}

	switch {
	case prefetched != nil:
		// Bulk path: data came from the parent season's GetSeason call.
		// No network round-trip.
		result = prefetched
	case show.TMDBID != nil:
		// Standalone path (no preloaded season data). Pay the per-
		// episode round-trip.
		result, err = agent.GetEpisode(ctx, *show.TMDBID, *season.Index, n)
		if err != nil {
			e.logger.InfoContext(ctx, "tmdb get episode found no result",
				"show_tmdb_id", *show.TMDBID,
				"season", *season.Index,
				"episode", n,
				"err", err)
			result = nil // fall through to TVDB
		}
	}
	if result == nil && tvdbClient != nil && show.TVDBID != nil {
		result, err = tvdbClient.GetEpisode(ctx, *show.TVDBID, *season.Index, n)
		if err != nil {
			e.logger.InfoContext(ctx, "tvdb get episode found no result",
				"show_tvdb_id", *show.TVDBID,
				"season", *season.Index,
				"episode", n,
				"err", err)
			result = nil // fall through to AniList
		}
		if result != nil {
			e.logger.InfoContext(ctx, "tvdb episode lookup",
				"show_tvdb_id", *show.TVDBID,
				"season", *season.Index,
				"episode", n,
				"title", result.Title)
		}
	}
	// AniList streamingEpisodes — last-resort fallback when neither TMDB
	// nor TVDB returned data, but the show has an anilist_id (anime
	// libraries where the operator has not configured a TMDB / TVDB
	// key, which is the common case post-AniList primary). Gives users
	// at least a title + thumbnail per episode; AniList doesn't carry
	// per-episode summaries.
	// Prefer the season's anilist_id when set: anime franchises split
	// each cour into its own AniList Media row (Solo Leveling S1 =
	// 153406, S2 = 151807), and the show row holds whichever cour
	// matched the title search — usually the wrong one for at least
	// one season. attachAniListFranchiseToSeasons populates per-
	// season IDs at show-match time so this lookup hits the right
	// streamingEpisodes list per season.
	anilistLookupID := show.AniListID
	if season.AniListID != nil {
		anilistLookupID = season.AniListID
	}
	if result == nil && anilistLookupID != nil && e.anilistFn != nil {
		if al := e.anilistFn(); al != nil {
			eps, alErr := e.fetchAniListEpisodes(ctx, al, *anilistLookupID)
			if alErr != nil {
				e.logger.InfoContext(ctx, "anilist get episodes failed",
					"anilist_id", *anilistLookupID,
					"err", alErr)
			} else if matched := pickAniListEpisode(eps, n); matched != nil {
				result = matched
				e.logger.InfoContext(ctx, "anilist episode fallback",
					"anilist_id", *anilistLookupID,
					"episode", n,
					"title", result.Title,
					"has_thumb", result.ThumbURL != "")
			}
		}
	}
	return result
}

// attachAniListFranchiseToSeasons maps AniList franchise rows onto
// our Season items. Anime franchises on AniList are split: each cour
// is its own Media (Solo Leveling = 153406, Solo Leveling S2 = 151807)
// joined by PREQUEL/SEQUEL edges. This walk fetches the chain from
// the matched row, sorts by startYear ascending, and assigns:
//
//	franchise[0].AniListID  →  Season 1.AniListID
//	franchise[1].AniListID  →  Season 2.AniListID
//	…
//
// Mapping by index means a multi-season anime where seasons are
// numbered 1..N matches cleanly. Anime with non-sequential seasons
// (e.g. an OVA breaking the chain) gets a best-effort attach — the
// season cascade still works, just possibly aimed at the wrong
// AniList row for that one season. Better than the alternative of
// every season pointing at the matched-show row.
//
// Failures are non-fatal: a network error or rate limit just leaves
// the seasons un-attached, in which case the per-episode lookup
// falls back to the show-level anilist_id (today's behavior). Logged
// so an operator can spot persistent walk failures.
// computeFranchiseID walks the AniList relations graph from
// [anilistID] and returns the smallest AniList ID in the connected
// PREQUEL/SEQUEL/PARENT subgraph (filtered to TV / TV_SHORT formats
// by the AniList client). That smallest ID is a stable, deterministic
// franchise key — every cour of the same franchise yields the same
// number regardless of which one we walked from, so the UI can
// "Group by franchise" with a simple equality test.
//
// Returns 0 (treated as nil franchise_id by the caller) when:
//   - the AniList client isn't wired
//   - the walk errors (offline, rate-limited)
//   - the walk returns nothing — fall back to the input ID itself
//     so a one-off (no relations) anime still gets a franchise_id
//     equal to its own AniList ID and clusters cleanly with itself.
func (e *Enricher) computeFranchiseID(ctx context.Context, anilistID int) int {
	if e.anilistFn == nil {
		return anilistID
	}
	al := e.anilistFn()
	if al == nil {
		return anilistID
	}
	franchise, err := al.GetAnimeFranchise(ctx, anilistID)
	if err != nil {
		e.logger.InfoContext(ctx, "anilist franchise walk failed for franchise_id",
			"anilist_id", anilistID, "err", err)
		// Conservative on failure: leave the column nil so a later
		// refresh can fill it in with a real walked value rather
		// than a possibly-wrong self-reference.
		return 0
	}
	if len(franchise) == 0 {
		// No relations — anime is a singleton. Use its own ID so it
		// still has a franchise_id, just one with cardinality 1.
		return anilistID
	}
	smallest := anilistID
	for _, m := range franchise {
		if m.AniListID > 0 && m.AniListID < smallest {
			smallest = m.AniListID
		}
	}
	return smallest
}

func (e *Enricher) attachAniListFranchiseToSeasons(ctx context.Context, showID uuid.UUID, anilistID int) {
	if e.anilistFn == nil {
		return
	}
	al := e.anilistFn()
	if al == nil {
		return
	}
	franchise, err := al.GetAnimeFranchise(ctx, anilistID)
	if err != nil {
		e.logger.InfoContext(ctx, "anilist franchise walk failed",
			"show_id", showID, "anilist_id", anilistID, "err", err)
		return
	}
	if len(franchise) == 0 {
		return
	}

	// Show title is used to suppress redundant season titles. AniList
	// returns the original-cour Media row with the franchise's base
	// title (e.g. "Solo Leveling" for S1) — writing that into the
	// season would just duplicate the show's name in the tab. Reserve
	// the franchise title for cours whose AniList Media has a
	// distinct subtitle ("Solo Leveling Season 2: Arise from the
	// Shadow"), and fall back to the scanner-derived "Season N" for
	// the base cour.
	show, err := e.updater.GetItem(ctx, showID)
	if err != nil || show == nil {
		return
	}
	showTitle := strings.TrimSpace(show.Title)

	seasons, err := e.updater.ListChildren(ctx, showID)
	if err != nil {
		return
	}
	// Iterate seasons in scanner-order (Season 1, Season 2, …) and
	// attach by index. ListChildren returns in `index` order today —
	// re-sort defensively in case the ordering changes.
	type seasonRef struct {
		id  uuid.UUID
		idx int
	}
	ordered := make([]seasonRef, 0, len(seasons))
	for i := range seasons {
		s := &seasons[i]
		if s.Type != "season" || s.Index == nil {
			continue
		}
		ordered = append(ordered, seasonRef{id: s.ID, idx: *s.Index})
	}
	// Sort by season index ascending so seasons[0] is S1 regardless
	// of underlying query order.
	for i := 0; i < len(ordered); i++ {
		for j := i + 1; j < len(ordered); j++ {
			if ordered[j].idx < ordered[i].idx {
				ordered[i], ordered[j] = ordered[j], ordered[i]
			}
		}
	}

	for i, sref := range ordered {
		if i >= len(franchise) {
			break
		}
		// UpdateItemMetadata's SQL rewrites title / sort_title without
		// COALESCE, so we must pass the current values through to avoid
		// blanking them. Re-load to get the live title (the cached row
		// in `seasons` is fine, but a separate GetItem is cheap and
		// keeps this helper independent of caller staleness).
		current, err := e.updater.GetItem(ctx, sref.id)
		if err != nil || current == nil {
			continue
		}
		anilistID := franchise[i].AniListID
		malID := franchise[i].MalID

		// Pick a season title that distinguishes cours visually.
		// franchise[i].Title is the AniList Media row's title — for
		// the base cour it equals the show title (Solo Leveling S1's
		// AniList row IS "Solo Leveling"); for sequel cours it carries
		// the subtitle ("Solo Leveling Season 2: Arise from the Shadow").
		// Use the franchise title only when it adds information beyond
		// the show name; otherwise keep the existing title (which the
		// UI fallback renders as "Season N" when blank).
		title := current.Title
		sortTitle := current.SortTitle
		franchiseTitle := strings.TrimSpace(franchise[i].Title)
		if franchiseTitle != "" && !strings.EqualFold(franchiseTitle, showTitle) {
			title = franchiseTitle
			sortTitle = franchiseTitle
		}
		p := media.UpdateItemMetadataParams{
			ID:        sref.id,
			Title:     title,
			SortTitle: sortTitle,
			AniListID: &anilistID,
		}
		if malID != 0 {
			p.MALID = &malID
		}
		if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
			e.logger.WarnContext(ctx, "season anilist link failed",
				"season_id", sref.id, "anilist_id", anilistID, "err", err)
			continue
		}
		e.logger.InfoContext(ctx, "season anilist linked",
			"season_id", sref.id, "season_num", sref.idx,
			"anilist_id", anilistID, "anilist_title", franchise[i].Title)
	}
}

// fetchAniListEpisodes returns the streamingEpisodes list for the
// given AniList ID, collapsing concurrent calls with singleflight and
// caching the result for aniListEpsTTL. AniList's public endpoint is
// rate-limited at 90 req/min — a single per-show cascade can fire
// 25+ episode lookups in <2 seconds, which trips the limit and
// silently drops metadata for every episode after the first few.
//
// On success the cache holds the slice (which may be nil if AniList
// returned no streamingEpisodes data — distinct from "not fetched
// yet"). On error the cache is NOT populated, so a transient HTTP
// failure / 429 doesn't pin a poisoned-empty result for an hour.
func (e *Enricher) fetchAniListEpisodes(ctx context.Context, al AniListAgent, anilistID int) ([]metadata.EpisodeResult, error) {
	if v, ok := e.aniListEpsCache.Load(anilistID); ok {
		entry := v.(aniListEpsCacheEntry)
		if time.Since(entry.fetchedAt) < aniListEpsTTL {
			return entry.eps, nil
		}
	}

	key := fmt.Sprintf("anilist-eps-%d", anilistID)
	v, err, _ := e.aniListEpsSF.Do(key, func() (interface{}, error) {
		// Re-check the cache inside singleflight: a concurrent
		// caller may have already populated it while we were waiting.
		if v, ok := e.aniListEpsCache.Load(anilistID); ok {
			entry := v.(aniListEpsCacheEntry)
			if time.Since(entry.fetchedAt) < aniListEpsTTL {
				return entry.eps, nil
			}
		}
		eps, err := al.GetAnimeEpisodes(ctx, anilistID)
		if err != nil {
			return nil, err
		}
		e.aniListEpsCache.Store(anilistID, aniListEpsCacheEntry{
			eps:       eps,
			fetchedAt: time.Now(),
		})
		return eps, nil
	})
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, nil
	}
	return v.([]metadata.EpisodeResult), nil
}

// pickAniListEpisode finds the streamingEpisodes entry that maps to
// `target` (an absolute episode index in our anime model — fansub-
// flat folders synthesize Season 1, so item.Index already carries
// the absolute number).
//
// Match strategy, in order:
//
//  1. Exact: an entry whose parsed EpisodeNum == target. AniList
//     titles like "Episode 13 - You Aren't E-Rank" parse cleanly.
//  2. Position fallback: when target is 1..len(eps), use eps[target-1].
//     Real-world AniList lists mix "Episode N - Title" entries with
//     bare-title entries on the same show — position-1 indexing is
//     the canonical layout AniList exports them in. The position
//     match is the only way to attach metadata to bare-title rows.
//
// Returns nil only when target is out of range or the list is empty.
// Risk note: if AniList's list happens to be out-of-order (rare —
// specials are split into a separate Media row, not interleaved),
// position-match attaches the wrong title. We accept that since the
// alternative is "no episode metadata at all" for every bare-title
// entry, which is the common case and a worse user experience.
func pickAniListEpisode(eps []metadata.EpisodeResult, target int) *metadata.EpisodeResult {
	if target <= 0 || len(eps) == 0 {
		return nil
	}
	for i := range eps {
		if eps[i].EpisodeNum == target {
			return &eps[i]
		}
	}
	if target-1 < len(eps) {
		return &eps[target-1]
	}
	return nil
}

// enrichMusicItem enriches an artist or album item using a MusicAgent.
// For artists it fetches an artist photo and biography.
// For albums it fetches cover art, description, year, and genre.
// The file path is used to determine the directory for artwork storage.
func (e *Enricher) enrichMusicItem(ctx context.Context, agent metadata.MusicAgent, item *media.Item, file *media.File) error {
	// Determine the directory where artwork should be stored.
	// For albums the file sits in the album dir; for artists it's one level up.
	artDir := ""
	if file != nil {
		dir := filepath.Dir(file.FilePath)
		if item.Type == "artist" {
			dir = e.artistDirFromTrack(file.FilePath)
		}
		artDir = dir
	}

	switch item.Type {
	case "track":
		// Tracks themselves are not enriched; walk up and enrich album then artist.
		if item.ParentID == nil {
			return nil
		}
		album, err := e.updater.GetItem(ctx, *item.ParentID)
		if err != nil || album == nil {
			return nil
		}
		albumDir := ""
		if file != nil {
			albumDir = filepath.Dir(file.FilePath)
		}
		// Run album enrichment whenever AudioDB hasn't successfully returned
		// metadata yet (Summary is set only by enrichAlbum). This lets
		// AudioDB override wrong embedded album art, which the scanner wrote
		// as poster.jpg before enrichment could provide a better cover. And
		// for an album whose cover is gone (replaceLostArt).
		if album.Summary == nil || album.PosterPath == nil {
			e.enrichMusicOnce(ctx, agent, album, albumDir)
		}
		if album.ParentID == nil {
			return nil
		}
		artist, err := e.updater.GetItem(ctx, *album.ParentID)
		if err != nil || artist == nil {
			return nil
		}
		artistDir := ""
		if file != nil {
			artistDir = e.artistDirFromTrack(file.FilePath)
		}
		if artist.PosterPath == nil {
			e.enrichMusicOnce(ctx, agent, artist, artistDir)
		}
		return nil

	case "artist", "album":
		return e.lookUp(ctx, agent, item, artDir)
	}
	return nil
}

// enrichMusicOnce looks an album or artist up that a track belongs to, if that wasn't
// done lately. Concurrent callers are coalesced via singleflight. Errors are logged but
// not propagated — a per-track enrichment pass must never fail the scan. What can't be
// asked right now is left to LookUpMusic.
//
// Manual refresh (forceReenrich set in ctx, e.g. EnrichItem on an artist
// row) looks it up in any case. Without this, a manual re-enrich after data
// corruption (NULL'd poster_path, wrong artist match, etc.) would silently
// no-op.
func (e *Enricher) enrichMusicOnce(ctx context.Context, agent metadata.MusicAgent, item *media.Item, artDir string) {
	force := shouldForceReenrich(ctx)
	due := func() bool { return force || !e.musicAsked(ctx, item) && !e.triedJustNow(item) }
	if _, plugged := e.musicPlugged.Load(item.ID); plugged && !due() {
		return
	}
	_, _, _ = e.musicSF.Do(item.ID.String(), func() (any, error) {
		if due() {
			err := e.lookUp(ctx, agent, item, artDir)
			e.logMusicError(ctx, item.Type+" enrich failed", err, item.Type+"_id", item.ID)
		}
		// Tracks walk up to their album and artist here, so this is
		// where those meet the metadata plugins during a scan.
		if _, plugged := e.musicPlugged.LoadOrStore(item.ID, struct{}{}); force || !plugged {
			e.runMetadataPlugins(ctx, item.ID, artDir, "")
		}
		return nil, nil
	})
}

func (e *Enricher) enrichArtist(ctx context.Context, agent metadata.MusicAgent, item *media.Item, artDir string) error {
	result, err := agent.SearchArtist(ctx, item.Title)
	if err != nil {
		return fmt.Errorf("audiodb search artist %q: %w", item.Title, err)
	}
	if result == nil {
		return nil
	}
	item = e.reread(ctx, item)
	p := currentMetadata(item)
	if result.Biography != "" {
		p.Summary = &result.Biography
	}
	var pictureErr error
	if result.ThumbURL != "" && artDir != "" && e.artwork != nil && !e.hasChosenPoster(ctx, item) {
		abs, err := e.artwork.DownloadArtistPoster(ctx, item.ID, result.ThumbURL, artDir)
		if err == nil {
			e.setRelPath(&p.PosterPath, abs)
		}
		pictureErr = laterPicture(err)
	}
	if result.FanartURL != "" && artDir != "" && e.artwork != nil {
		if abs, err := e.artwork.DownloadArtistFanart(ctx, item.ID, result.FanartURL, artDir); err == nil {
			e.setRelPath(&p.FanartPath, abs)
		}
	}
	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update artist metadata: %w", err)
	}
	if pictureErr != nil {
		return fmt.Errorf("picture of artist %q: %w", item.Title, pictureErr)
	}
	e.finishMusic(ctx, item, artDir)
	e.logger.InfoContext(ctx, "artist enriched", "item_id", item.ID, "name", item.Title)
	return nil
}

func (e *Enricher) enrichAlbum(ctx context.Context, agent metadata.MusicAgent, item *media.Item, artDir string) error {
	artistName := ""
	if item.ParentID != nil {
		if parent, err := e.updater.GetItem(ctx, *item.ParentID); err == nil {
			artistName = parent.Title
		}
	}
	// No result is "TheAudioDB didn't find this album", an error that it couldn't be
	// asked. Neither is a hard stop. We still want to try Cover Art Archive when the
	// album has MusicBrainz IDs, so use an empty result shell and fall through.
	results, lookupErr := agent.SearchAlbums(ctx, artistName, item.Title)
	if lookupErr != nil {
		lookupErr = fmt.Errorf("audiodb search album %q/%q: %w", artistName, item.Title, lookupErr)
	}
	item = e.reread(ctx, item)
	result := e.albumResult(ctx, item, results)
	answered := result != nil
	if result == nil {
		result = &metadata.AlbumResult{}
	}
	p := currentMetadata(item)
	if result.Description != "" {
		p.Summary = &result.Description
	}
	if result.Year > 0 {
		p.Year = &result.Year
	}
	if len(result.Genres) > 0 {
		p.Genres = result.Genres
	}
	// Resolve cover URL: TheAudioDB first (authoritative for the popular
	// catalog), then Cover Art Archive via MusicBrainz release IDs
	// (catches indie / classical / compilations TheAudioDB doesn't have).
	var coverErr error
	if artDir != "" && e.artwork != nil && e.mayReplaceCover(ctx, item) {
		coverURL := result.ThumbURL
		if coverURL == "" && (lookupErr == nil || item.PosterPath == nil) {
			coverURL, coverErr = e.archivedCover(ctx, item)
		}
		if coverURL != "" {
			// Overwrite {id}-poster.jpg — if a scan wrote embedded art for
			// this album, the enricher's cover should take precedence.
			abs, err := e.artwork.ReplacePoster(ctx, item.ID, coverURL, artDir)
			if err == nil {
				e.setRelPath(&p.PosterPath, abs)
				answered = true
			}
			coverErr = laterPicture(err)
		}
	}
	if lookupErr != nil && p.PosterPath == nil {
		return lookupErr // there is nothing to store
	}
	// Who asks for it waits for the album to have changed. And another cover has the old name.
	if !reflect.DeepEqual(p, currentMetadata(item)) || answered && shouldForceReenrich(ctx) {
		if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
			return fmt.Errorf("update album metadata: %w", err)
		}
	}
	if lookupErr != nil {
		return lookupErr
	}
	if coverErr != nil {
		return fmt.Errorf("cover of album %q: %w", item.Title, coverErr)
	}
	e.finishMusic(ctx, item, artDir)
	e.logger.InfoContext(ctx, "album enriched", "item_id", item.ID, "title", item.Title)
	return nil
}

// EnrichItem re-runs metadata enrichment for a single item by ID.
// Implements the v1.ItemEnricher interface for on-demand metadata refresh.
func (e *Enricher) EnrichItem(ctx context.Context, itemID uuid.UUID) error {
	return e.enrichItemByID(ctx, itemID, true)
}

// BackfillItem is EnrichItem without the forced child cascade, for the
// scheduled missing-art backfill: the item is looked up and its art fetched
// as on a scan, and seasons/episodes that already have their metadata are
// left alone (the scan-time skip). Forcing that cascade on every automatic
// retry re-wrote every episode of a poster-less show each run.
func (e *Enricher) BackfillItem(ctx context.Context, itemID uuid.UUID) error {
	return e.enrichItemByID(ctx, itemID, false)
}

func (e *Enricher) enrichItemByID(ctx context.Context, itemID uuid.UUID, force bool) error {
	item, err := e.updater.GetItem(ctx, itemID)
	if err != nil {
		return fmt.Errorf("get item %s: %w", itemID, err)
	}
	files, err := e.updater.GetFiles(ctx, itemID)
	if err != nil {
		return fmt.Errorf("get files %s: %w", itemID, err)
	}
	// Pick the first active file for the artwork directory hint.
	var file *media.File
	for i := range files {
		if files[i].Status == "active" {
			file = &files[i]
			break
		}
	}
	// Top-level show / season items don't have direct files — the files
	// belong to descendant episodes. Walk the parent_id chain to find one.
	// Mirrors MatchItem's behavior so the on-demand Enrich path works for
	// shows the same way "Fix Match" does.
	if file == nil {
		file = e.findDescendantFile(ctx, item.ID)
	}
	if file == nil {
		return fmt.Errorf("no active file for item %s or its descendants", itemID)
	}
	// Manual refresh = force re-enrichment of children. The cascade
	// normally skips episodes that already have summary+thumb (a
	// scan-time efficiency) but a manual refresh is exactly the case
	// where the operator wants the existing data REPLACED — TMDB key
	// just got fixed, the show was re-matched, the franchise walk
	// just landed correct per-season anilist_ids, etc. Mark the ctx
	// and let the cascade-level skip honour it.
	if force {
		ctx = metadata.WithPatience(withForceReenrich(ctx))
	}
	return e.Enrich(ctx, item, file)
}

// MatchItem applies a specific TMDB ID to a show or movie, re-enriches it with
// RefreshTV/RefreshMovie, and cascades to children. This is used by the manual
// "Fix Match" feature when the automatic search picked the wrong result.
func (e *Enricher) MatchItem(ctx context.Context, itemID uuid.UUID, tmdbID int) error {
	agent := e.agentFn()
	if agent == nil {
		return fmt.Errorf("metadata agent not configured")
	}

	item, err := e.updater.GetItem(ctx, itemID)
	if err != nil {
		return fmt.Errorf("get item %s: %w", itemID, err)
	}
	ctx = e.withLibraryLanguage(ctx, item.LibraryID)

	files, err := e.updater.GetFiles(ctx, itemID)
	if err != nil {
		return fmt.Errorf("get files %s: %w", itemID, err)
	}
	var file *media.File
	for i := range files {
		if files[i].Status == "active" {
			file = &files[i]
			break
		}
	}
	// Shows/seasons may not have direct files — find one from a descendant.
	if file == nil {
		file = e.findDescendantFile(ctx, item.ID)
	}
	if file == nil {
		return fmt.Errorf("no active file for item %s or its descendants", itemID)
	}

	if err := ownTitle(file); err != nil {
		return err
	}

	switch item.Type {
	case "show":
		return e.matchShow(ctx, agent, item, file, tmdbID)
	case "movie":
		return e.matchMovie(ctx, agent, item, file, tmdbID)
	default:
		return fmt.Errorf("match not supported for item type %q", item.Type)
	}
}

// matchShow re-enriches a show using RefreshTV with a specific TMDB ID, then
// cascades enrichment to all seasons and episodes.
func (e *Enricher) matchShow(ctx context.Context, agent metadata.Agent, item *media.Item, file *media.File, tmdbID int) error {
	// Pre-flight: is another top-level row in the same library already
	// attached to this TMDB id? If yes, this Fix Match call is really a
	// merge — reparent the current row's children onto the survivor and
	// soft-delete the current row, instead of trying to update the title
	// to the canonical TMDB title (which would crash with the
	// idx_media_items_library_type_title_year unique-constraint
	// violation that the operator hit on QA).
	if survivor, err := e.updater.GetItemByTMDBID(ctx, item.LibraryID, tmdbID); err == nil && survivor != nil && survivor.ID != item.ID {
		e.logger.InfoContext(ctx, "fix match: merging into existing canonical row",
			"loser_id", item.ID, "survivor_id", survivor.ID,
			"loser_title", item.Title, "survivor_title", survivor.Title,
			"tmdb_id", tmdbID)
		if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
			return fmt.Errorf("merge into canonical row: %w", err)
		}
		return nil
	}

	result, err := agent.RefreshTV(ctx, tmdbID)
	if err != nil {
		return fmt.Errorf("refresh tv %d: %w", tmdbID, err)
	}

	// Pre-flight #2 — by-title+year. The canonical TMDB title+year
	// might collide with an NFO-only sibling that has the same
	// (title, year) but no provider IDs. Without this fallback the
	// UPDATE on our row hits the
	// idx_media_items_library_type_title_year unique constraint and
	// the user sees "auto-resolve tmdb match failed". Redirect the
	// UPDATE at the sibling (so it gets our IDs) and merge our row
	// into it.
	if result.Title != "" {
		var canonYear *int
		if result.FirstAirYear != 0 {
			y := result.FirstAirYear
			canonYear = &y
		}
		if survivor, sErr := e.updater.FindTopLevelItemByTitleYear(ctx, item.LibraryID, item.Type, result.Title, canonYear); sErr == nil && survivor != nil && survivor.ID != item.ID {
			e.logger.InfoContext(ctx, "fix match: merging into NFO-canonical sibling",
				"loser_id", item.ID, "survivor_id", survivor.ID,
				"title", result.Title, "tmdb_id", tmdbID)
			if err := e.applyMatchedShowToTarget(ctx, item.LibraryID, survivor.ID, file, result, tmdbID); err != nil {
				return fmt.Errorf("apply match to canonical sibling: %w", err)
			}
			if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
				return fmt.Errorf("merge into canonical sibling: %w", err)
			}
			// Cascade onto the survivor — its seasons/episodes (now
			// including the loser's reparented children) need a refresh
			// against the freshly-applied TMDB id.
			e.enrichShowChildren(ctx, agent, survivor, file)
			return nil
		}
	}

	if err := e.applyMatchedShowToTarget(ctx, item.LibraryID, item.ID, file, result, tmdbID); err != nil {
		return err
	}
	e.logger.InfoContext(ctx, "show matched",
		"item_id", item.ID, "title", result.Title, "tmdb_id", tmdbID)

	// Cascade to seasons and episodes.
	e.enrichShowChildren(ctx, agent, item, file)
	return nil
}

// applyMatchedShowToTarget mirrors applyMatchedMovieToTarget for shows.
// Shared between matchShow's primary path and the title+year sibling-
// merge path.
func (e *Enricher) applyMatchedShowToTarget(ctx context.Context, libraryID, targetID uuid.UUID, file *media.File, result *metadata.TVShowResult, tmdbID int) error {
	p := media.UpdateItemMetadataParams{
		ID:        targetID,
		Title:     result.Title,
		SortTitle: result.Title,
		TMDBID:    &tmdbID,
	}
	if result.TVDBID != 0 {
		tvdbID := result.TVDBID
		p.TVDBID = &tvdbID
	}
	if result.OriginalTitle != "" {
		p.OriginalTitle = &result.OriginalTitle
	}
	if result.FirstAirYear != 0 {
		p.Year = &result.FirstAirYear
	}
	if result.Summary != "" {
		p.Summary = &result.Summary
	}
	if result.Rating != 0 {
		p.Rating = &result.Rating
	}
	if result.ContentRating != "" {
		p.ContentRating = &result.ContentRating
	}
	if len(result.Genres) > 0 {
		p.Genres = result.Genres
	}

	target := &media.Item{ID: targetID, LibraryID: libraryID, Title: result.Title, OriginalTitle: p.OriginalTitle, Year: p.Year}
	e.takePictures(ctx, &p, e.showPlace(ctx, target, file), result.PosterURL, result.FanartURL, true)

	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update show metadata: %w", err)
	}
	e.finishShow(ctx, targetID, file, result, nil, true)
	return nil
}

// matchMovie re-enriches a movie using RefreshMovie with a specific TMDB ID.
func (e *Enricher) matchMovie(ctx context.Context, agent metadata.Agent, item *media.Item, file *media.File, tmdbID int) error {
	// Pre-flight #1 — by-tmdb. Catches the case where a different row
	// in the library already owns this TMDB id (e.g. duplicate folder
	// rows that the operator wants to collapse).
	if survivor, err := e.updater.GetItemByTMDBID(ctx, item.LibraryID, tmdbID); err == nil && survivor != nil && survivor.ID != item.ID {
		e.logger.InfoContext(ctx, "fix match: merging into existing canonical row",
			"loser_id", item.ID, "survivor_id", survivor.ID,
			"loser_title", item.Title, "survivor_title", survivor.Title,
			"tmdb_id", tmdbID)
		if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
			return fmt.Errorf("merge into canonical row: %w", err)
		}
		return nil
	}

	result, err := agent.RefreshMovie(ctx, tmdbID)
	if err != nil {
		return fmt.Errorf("refresh movie %d: %w", tmdbID, err)
	}

	// Pre-flight #2 — by-title+year. The canonical metadata from TMDB
	// might collide with an NFO-only sibling that has the same
	// (title, year) but no TMDB id (so by-tmdb above missed it).
	// Without this, the UPDATE on our row hits the
	// idx_media_items_library_type_title_year unique constraint and
	// the user sees "auto-resolve tmdb match failed" with no
	// resolution. Redirect the UPDATE at the sibling (so it gets our
	// TMDB id) and merge our row into it.
	if result.Title != "" {
		var canonYear *int
		if result.Year != 0 {
			y := result.Year
			canonYear = &y
		}
		if survivor, sErr := e.updater.FindTopLevelItemByTitleYear(ctx, item.LibraryID, item.Type, result.Title, canonYear); sErr == nil && survivor != nil && survivor.ID != item.ID {
			e.logger.InfoContext(ctx, "fix match: merging into NFO-canonical sibling",
				"loser_id", item.ID, "survivor_id", survivor.ID,
				"title", result.Title, "tmdb_id", tmdbID)
			// Apply our IDs (the survivor was id-less) so the merge
			// preserves them on the survivor row.
			if err := e.applyMatchedMovieToTarget(ctx, item.LibraryID, survivor.ID, file, result, tmdbID); err != nil {
				return fmt.Errorf("apply match to canonical sibling: %w", err)
			}
			if err := e.updater.MergeIntoTopLevel(ctx, item.ID, survivor.ID, item.Type); err != nil {
				return fmt.Errorf("merge into canonical sibling: %w", err)
			}
			return nil
		}
	}

	if err := e.applyMatchedMovieToTarget(ctx, item.LibraryID, item.ID, file, result, tmdbID); err != nil {
		return err
	}
	e.logger.InfoContext(ctx, "movie matched",
		"item_id", item.ID, "title", result.Title, "tmdb_id", tmdbID)
	return nil
}

// applyMatchedMovieToTarget builds the canonical-metadata
// UpdateItemMetadataParams from a TMDB MovieResult and writes it to
// targetID. Shared between matchMovie's primary path (target = the
// row the user clicked Fix Match on) and the title+year sibling-merge
// path (target = the NFO-only sibling that already owns the canonical
// title+year, so writing canonical fields onto OUR row would collide).
// file's directory is used as the artwork download root.
func (e *Enricher) applyMatchedMovieToTarget(ctx context.Context, libraryID, targetID uuid.UUID, file *media.File, result *metadata.MovieResult, tmdbID int) error {
	p := media.UpdateItemMetadataParams{
		ID:        targetID,
		Title:     result.Title,
		SortTitle: result.Title,
		TMDBID:    &tmdbID,
	}
	if result.OriginalTitle != "" {
		p.OriginalTitle = &result.OriginalTitle
	}
	if result.Year != 0 {
		p.Year = &result.Year
	}
	if result.Summary != "" {
		p.Summary = &result.Summary
	}
	if result.Tagline != "" {
		p.Tagline = &result.Tagline
	}
	if result.Rating != 0 {
		p.Rating = &result.Rating
	}
	if result.ContentRating != "" {
		p.ContentRating = &result.ContentRating
	}
	if result.DurationMS != 0 {
		p.DurationMS = &result.DurationMS
	}
	if len(result.Genres) > 0 {
		p.Genres = result.Genres
	}
	if !result.ReleaseDate.IsZero() {
		p.OriginallyAvailableAt = &result.ReleaseDate
	}

	// What is there is the old, wrong match's picture, so it is replaced.
	target := &media.Item{ID: targetID, LibraryID: libraryID, Title: result.Title, OriginalTitle: p.OriginalTitle, Year: p.Year}
	e.takePictures(ctx, &p, e.filmPlace(ctx, target, file), result.PosterURL, result.FanartURL, true)

	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update movie metadata: %w", err)
	}
	e.recordFranchise(ctx, targetID, p.TMDBID, result)
	e.finishMovie(ctx, targetID, file, result, nil, true)
	return nil
}

// findDescendantFile walks children to find an active file for artwork directory hints.
func (e *Enricher) findDescendantFile(ctx context.Context, parentID uuid.UUID) *media.File {
	children, err := e.updater.ListChildren(ctx, parentID)
	if err != nil {
		return nil
	}
	for i := range children {
		files, err := e.updater.GetFiles(ctx, children[i].ID)
		if err == nil {
			for j := range files {
				if files[j].Status == "active" {
					return &files[j]
				}
			}
		}
		// Recurse into grandchildren (season → episode).
		if f := e.findDescendantFile(ctx, children[i].ID); f != nil {
			return f
		}
	}
	return nil
}

// SearchTVCandidates returns TMDB TV search results for manual match selection.
// year > 0 narrows to shows that first aired that year.
func (e *Enricher) SearchTVCandidates(ctx context.Context, query string, year int) ([]TVMatchCandidate, error) {
	agent := e.agentFn()
	if agent == nil {
		return nil, fmt.Errorf("metadata agent not configured")
	}
	results, err := agent.SearchTVCandidates(ctx, query, year)
	if err != nil {
		return nil, err
	}
	out := make([]TVMatchCandidate, len(results))
	for i, r := range results {
		out[i] = TVMatchCandidate{
			TMDBID:    r.TMDBID,
			Title:     r.Title,
			Year:      r.FirstAirYear,
			Summary:   r.Summary,
			PosterURL: r.PosterURL,
			Rating:    r.Rating,
		}
	}
	return out, nil
}

// SearchMovieCandidates returns TMDB movie search results for manual match selection.
// Now backed by the proper /search/movie multi-result endpoint via
// agent.SearchMovieCandidates — the prior single-result wrapper around
// SearchMovie meant Fix Match could only ever surface TMDB's top guess,
// so a query like "Blair Witch" hid the 2016 remake behind the 1999
// original.
func (e *Enricher) SearchMovieCandidates(ctx context.Context, query string, year int) ([]TVMatchCandidate, error) {
	agent := e.agentFn()
	if agent == nil {
		return nil, fmt.Errorf("metadata agent not configured")
	}
	results, err := agent.SearchMovieCandidates(ctx, query, year)
	if err != nil {
		return nil, err
	}
	out := make([]TVMatchCandidate, len(results))
	for i, r := range results {
		out[i] = TVMatchCandidate{
			TMDBID:    r.TMDBID,
			Title:     r.Title,
			Year:      r.Year,
			Summary:   r.Summary,
			PosterURL: r.PosterURL,
			Rating:    r.Rating,
		}
	}
	return out, nil
}

// TVMatchCandidate is returned by the search methods for manual match selection.
type TVMatchCandidate struct {
	TMDBID    int
	Title     string
	Year      int
	Summary   string
	PosterURL string
	Rating    float64
}

// ListPosters fetches every poster variant TMDB has for the given show or
// movie tmdbID. The user picks one of these URLs and SetItemPoster applies
// it. Returns a non-nil empty slice if the agent isn't a PosterLister
// (e.g. tests with a mock agent), so callers can keep the response shape
// consistent.
func (e *Enricher) ListPosters(ctx context.Context, itemType string, tmdbID int) ([]metadata.PosterCandidate, error) {
	agent := e.agentFn()
	if agent == nil {
		return nil, fmt.Errorf("metadata agent not configured")
	}
	pl, ok := agent.(metadata.PosterLister)
	if !ok {
		return []metadata.PosterCandidate{}, nil
	}
	switch itemType {
	case "show":
		return pl.ListTVPostersForID(ctx, tmdbID)
	case "movie":
		return pl.ListMoviePostersForID(ctx, tmdbID)
	default:
		return nil, fmt.Errorf("poster listing only supports show and movie items, got %q", itemType)
	}
}

// SetItemPoster downloads the chosen poster URL and gives it to the item
// (ChooseItemPoster). Used by the manual poster-picker after the user
// picks one of the variants from ListPosters.
//
// posterURL can be any HTTP(S) URL (TMDB image, TVDB image, or a
// user-pasted URL).
func (e *Enricher) SetItemPoster(ctx context.Context, itemID uuid.UUID, posterURL string) error {
	if e.artwork == nil {
		return fmt.Errorf("artwork manager not configured")
	}
	if posterURL == "" {
		return fmt.Errorf("posterURL is required")
	}
	picture, err := e.artwork.Load(ctx, posterURL)
	if err != nil {
		return fmt.Errorf("download poster: %w", err)
	}
	return e.ChooseItemPoster(ctx, itemID, picture)
}

// ChooseItemPoster writes a picture that somebody has chosen for an item
// atomically over {item.id}-poster.jpg in the item's art directory, and
// updates poster_path. Works for any item that has on-disk files
// reachable via parent traversal — see posterDir.
//
// It stays from then on, whatever its files or the providers have.
func (e *Enricher) ChooseItemPoster(ctx context.Context, itemID uuid.UUID, picture []byte) error {
	if e.artwork == nil {
		return fmt.Errorf("artwork manager not configured")
	}
	item, err := e.updater.GetItem(ctx, itemID)
	if err != nil {
		return fmt.Errorf("get item %s: %w", itemID, err)
	}

	// Locate any active file in the subtree so we can resolve the
	// art directory. Shows have no direct file; an episode's path
	// gives us showDirFromFile after walking up two levels.
	files, err := e.updater.GetFiles(ctx, itemID)
	if err != nil {
		return fmt.Errorf("get files %s: %w", itemID, err)
	}
	var file *media.File
	for i := range files {
		if files[i].Status == "active" {
			file = &files[i]
			break
		}
	}
	if file == nil {
		file = e.findDescendantFile(ctx, item.ID)
	}
	if file == nil {
		return fmt.Errorf("no active file under item %s — can't resolve art directory", itemID)
	}
	if err := ownTitle(file); err != nil {
		return err
	}

	artDir := e.posterDir(ctx, item, file)
	if artDir == "" || artDir == "." {
		return fmt.Errorf("could not resolve art directory for item %s", itemID)
	}

	absPath, err := e.artwork.ChoosePoster(ctx, item.ID, picture, artDir)
	if err != nil {
		return fmt.Errorf("store poster: %w", err)
	}

	rel := e.relPath(absPath)
	if rel == "" {
		// The file landed somewhere /artwork/* can't serve from.
		// Surface the misconfiguration to the caller (manual poster
		// picker UI) instead of silently writing an unservable
		// poster_path that 404s on every render.
		return fmt.Errorf("poster %s falls outside library scan_paths", absPath)
	}
	// UpdateItemMetadata writes every text column it's given (a nil
	// summary clears the summary), so carry the item's current values
	// through and change only the poster. Passing just title / year /
	// genres here used to wipe the summary, tagline, ratings, content
	// rating, runtime, tags and release date of whatever was unlocked.
	p := currentMetadata(item)
	p.PosterPath = &rel
	if _, err := e.updater.UpdateItemMetadata(ctx, p); err != nil {
		return fmt.Errorf("update poster_path: %w", err)
	}
	e.logger.InfoContext(ctx, "poster chosen by hand", "item_id", item.ID, "rel_path", rel)
	return nil
}

// posterDir is where a picture goes that somebody has chosen for an item. file is one of its own, or of
// what is below it.
func (e *Enricher) posterDir(ctx context.Context, item *media.Item, file *media.File) string {
	switch item.Type {
	case "show":
		return showDirFromFile(file.FilePath)
	case "artist":
		// As one that is looked up. An album's folder can get another name.
		return e.artistDirFromTrack(file.FilePath)
	case "album", "audiobook":
		// They can have several folders. The old picture is in one of them.
		if old := e.posterFile(ctx, item); strings.HasPrefix(filepath.Base(old), item.ID.String()) {
			return filepath.Dir(old)
		}
	}
	return filepath.Dir(file.FilePath)
}

// posterFile is the file with an item's picture, or "".
func (e *Enricher) posterFile(ctx context.Context, item *media.Item) string {
	files, ok := e.artwork.(ExtraArtDownloader)
	if !ok || item.PosterPath == nil || *item.PosterPath == "" || e.scanPaths == nil {
		return ""
	}
	for _, root := range e.scanPaths() {
		if path := filepath.Join(root, filepath.FromSlash(*item.PosterPath)); files.ArtFileExists(ctx, path) {
			return path
		}
	}
	return ""
}

// hasChosenPoster reports whether somebody has chosen an item's picture (ChooseItemPoster). What is
// looked up doesn't take its place then.
func (e *Enricher) hasChosenPoster(ctx context.Context, item *media.Item) bool {
	path := e.posterFile(ctx, item)
	return path != "" && e.artwork.IsChosen(ctx, path)
}

// currentMetadata is a write that changes nothing. UpdateItemMetadata stores every value it is
// given, also an empty one.
func currentMetadata(item *media.Item) media.UpdateItemMetadataParams {
	return media.UpdateItemMetadataParams{
		ID:                    item.ID,
		Title:                 item.Title,
		SortTitle:             item.SortTitle,
		OriginalTitle:         item.OriginalTitle,
		Year:                  item.Year,
		Summary:               item.Summary,
		Tagline:               item.Tagline,
		Rating:                item.Rating,
		AudienceRating:        item.AudienceRating,
		ContentRating:         item.ContentRating,
		DurationMS:            item.DurationMS,
		Genres:                item.Genres,
		Tags:                  item.Tags,
		OriginallyAvailableAt: item.OriginallyAvailableAt,
	}
}

// relPath converts an absolute artwork path to a path relative to the first
// matching library scan_path. This relative path is what gets stored in the DB
// and used in /artwork/* URLs.
//
// The fallback returns the bare basename because for flat-layout music
// libraries the artist poster legitimately sits at the scan root
// (/<Music>/<artist_id>-poster.jpg), and a "<parent-dir>/<basename>"
// guess produces a double-path (Music/<artist_id>-poster.jpg) that
// 404s against <scan_root>/Music/.... Album art, which sits one level
// deep inside <Artist>/, is populated by the scanner (not the
// enricher), and the scanner's own fallback includes the parent dir
// — so the split fallback policies together cover both cases.
// Returns "" when the file is outside every scan_path. Callers MUST
// guard on empty before storing — a bare basename would 404 against
// any non-flat layout (an album poster at <Artist>/<Album>/<id>.jpg
// stored as just "<id>.jpg" can't be resolved by /artwork/*, since
// the route walks scan roots and the file lives two dirs deeper).
// The previous fallback returned filepath.Base() and silently wrote
// unservable rows whenever scanPaths() didn't match — that's the
// failure mode migration 00054 nulled out, and migration 00070 cleans
// up the regression that re-broke them.
//
// Flat-layout music libraries where the artist poster sits at the
// scan root still resolve correctly: filepath.Rel(root, root+"/x.jpg")
// returns "x.jpg" through the loop, never reaching the empty fallback.
// setRelPath stores relPath(abs) in *dest unless the resolution
// failed. The skip-on-empty path leaves *dest nil, which combines
// with the COALESCE in UpdateMediaItemMetadata to preserve whatever
// the caller had already (the scanner-derived path or a previous
// successful enricher result) rather than overwriting it with an
// unservable bare basename.
func (e *Enricher) setRelPath(dest **string, abs string) {
	if rel := e.relPath(abs); rel != "" {
		*dest = &rel
	}
}

// artistDirFromTrack returns the artist directory for a track file path.
//
// Default assumption is nested-album layout (`<root>/<artist>/<album>/<track>`),
// where the artist is two levels up from the track. But flat-album layouts
// (`<root>/<artist>/<track>` with no album subdirectory — verified live in
// QA on AC/DC tracks like "/media/Media/Music/AC+DC/07-acdc-hard_times.flac")
// are equally valid; going up two levels there overshoots into the library
// scan root and writes the artist poster as a bare-filename file at root,
// where every artist's "<id>-poster.jpg" stomps on previous-broken-scan
// orphans and surfaces as "every artist shows the wrong art".
//
// The fix: if going up one level lands on a library scan root, the layout
// is flat-album — the track's own dir IS the artist dir. Only walk up the
// extra level when the parent isn't a scan root. And a track can lie in the
// scan root itself: above that, nothing belongs to the library.
func (e *Enricher) artistDirFromTrack(trackPath string) string {
	dir := filepath.Dir(trackPath)
	upOne := filepath.Dir(dir)
	if e.isScanRoot(upOne) || e.isScanRoot(dir) {
		return dir
	}
	return upOne
}

func (e *Enricher) relPath(absPath string) string {
	clean := filepath.Clean(absPath)
	if e.scanPaths != nil {
		for _, root := range e.scanPaths() {
			root = filepath.Clean(root)
			if rel, err := filepath.Rel(root, clean); err == nil && !strings.HasPrefix(rel, "..") {
				return strings.ReplaceAll(rel, `\`, "/")
			}
		}
	}
	return ""
}

// knownTMDBID is the TMDB id of an item that was matched before, to look it up
// by, or 0 to search for it by its title. The match may be one made by hand, or
// the title an edited one, and a search would find another film. (With an id but
// nothing else from a provider, the item is new, and the id its folder's. That is
// looked up as well, but checked: see folderName.) Refreshing by hand does search
// again.
func knownTMDBID(ctx context.Context, item *media.Item) int {
	if item.TMDBID == nil || item.OriginalTitle == nil && item.Summary == nil || shouldForceReenrich(ctx) {
		return 0
	}
	return *item.TMDBID
}

// knownShow looks a show up by the id it has (see knownTMDBID). nil: search for
// it. In an anime library that is better, as searchShow asks AniList first,
// unless the title is an edited one.
func (e *Enricher) knownShow(ctx context.Context, agent metadata.Agent, item *media.Item, isAnimeLibrary bool) *metadata.TVShowResult {
	id := knownTMDBID(ctx, item)
	if id == 0 || isAnimeLibrary && !slices.Contains(item.LockedFields, "title") {
		return nil
	}
	result, err := agent.RefreshTV(ctx, id)
	if err != nil {
		e.logger.InfoContext(ctx, "tmdb refresh by the item's id failed; falling back to title search",
			"item_id", item.ID, "tmdb_id", id, "err", err)
		return nil
	}
	return result
}

// folderName is what the name of a film's or show's folder says about it:
// "Film (2020) {tmdb-123}".
type folderName struct {
	FolderIDs
	titles []string // the folder's title, and the file's
	years  []int    // and their years; 0: it has none
}

// inFolderName reads the name of a film's or show's folder. title and year are
// what its file says. An id there is as good as one in an NFO: somebody, or
// Radarr, has looked it up. But refreshing by hand searches by title.
func inFolderName(ctx context.Context, dir, title string, year int) folderName {
	if shouldForceReenrich(ctx) {
		return folderName{}
	}
	name := filepath.Base(dir)
	folder := folderName{FolderIDs: ParseFolderIDs(name), titles: []string{title}, years: []int{year}}
	if t, y := cleanTitle(StripFolderIDMarkers(name)); y != nil {
		folder.titles, folder.years = append(folder.titles, t), append(folder.years, *y)
	} else {
		folder.titles = append(folder.titles, t)
	}
	return folder
}

// fits reports whether what a provider has under an id in the folder's name can be
// what lies in the folder. The id can be wrong, or of the wrong kind, such as a
// film's on the folder of a show. A title says little: it may be in another
// language. So the year has to be another one as well.
func (f folderName) fits(year int, titles ...string) bool {
	if slices.ContainsFunc(f.titles, func(title string) bool { return metadata.HasTitle(titles, title) }) {
		return true
	}
	known := false
	for _, y := range f.years {
		if y != 0 && year != 0 {
			known = true
			if metadata.YearDistance(year, y) <= 1 {
				return true
			}
		}
	}
	return !known
}

// showWithID asks a provider for the show with an id from the folder's name. nil:
// there is none, or it leads to no show, or to another one.
func (e *Enricher) showWithID(ctx context.Context, folder folderName, provider string, id int, look func(context.Context, int) (*metadata.TVShowResult, error)) *metadata.TVShowResult {
	if id == 0 {
		return nil
	}
	r, err := look(ctx, id)
	if err != nil || r == nil || !folder.fits(r.FirstAirYear, r.Title, r.OriginalTitle) {
		e.logger.InfoContext(ctx, "the id in the folder's name leads to no show, or another one; falling back to title search",
			"titles", folder.titles, "provider", provider, "id", id, "err", err)
		return nil
	}
	return r
}

// searchShow runs the show-metadata agent chain in the order
// dictated by the library's is_anime flag and returns the first
// non-nil result, or nil when every agent missed.
//
//   - is_anime=true (anime library):  AniList → TMDB → TVDB
//   - is_anime=false (default):       TMDB    → AniList → TVDB
//
// AniList runs primary on anime libraries because its anime metadata
// is usually richer than TMDB's even when both have the show; on
// non-anime libraries it stays as a fallback to avoid spurious
// matches against Western shows that share a title with an anime.
// TVDB stays the universal last-ditch fallback in both orders.
//
// Where the show's folder has TMDB's or AniList's id in its name, TMDB or AniList
// isn't searched, but asked for that. In an anime library with TMDB's id, AniList
// still comes first, as long as its best guess can be the show with that id.
func (e *Enricher) searchShow(ctx context.Context, agent metadata.Agent, title string, year int, isAnimeLibrary bool, folder folderName) *metadata.TVShowResult {
	byID := e.showWithID(ctx, folder, "tmdb", folder.TMDBID, agent.RefreshTV)
	tryTMDB := func(name string) *metadata.TVShowResult {
		if byID != nil {
			return byID
		}
		r, err := agent.SearchTV(ctx, name, year)
		if err != nil || r == nil {
			e.logger.InfoContext(ctx, "tmdb tv search found no result",
				"title", name, "err", err)
			return nil
		}
		return r
	}
	tryAniList := func() (r *metadata.TVShowResult, certain bool) {
		if folder.AniListID != 0 && e.anilistFn != nil {
			if client := e.anilistFn(); client != nil {
				if r := e.showWithID(ctx, folder, "anilist", folder.AniListID, client.GetAnimeByID); r != nil {
					return r, true
				}
			}
		}
		r = e.anilistShowFallback(ctx, title, year, nil)
		if r != nil && byID != nil {
			onTMDB := folderName{titles: []string{byID.Title, byID.OriginalTitle}, years: []int{byID.FirstAirYear}}
			if !onTMDB.fits(r.FirstAirYear, r.Title, r.OriginalTitle) {
				e.logger.InfoContext(ctx, "anilist match refused: not the show with the id in the folder's name",
					"title", title, "tmdb_id", byID.TMDBID, "tmdb_title", byID.Title, "anilist_title", r.Title, "anilist_year", r.FirstAirYear)
				return nil, false
			}
		}
		return r, false
	}
	tryTVDB := func(name string) *metadata.TVShowResult {
		return e.tvdbShowFallback(ctx, name, year, nil)
	}

	if isAnimeLibrary {
		// Anime libraries need AniList primary for text fields AND
		// TMDB / TVDB IDs harvested for per-episode enrichment —
		// AniList doesn't have rich per-episode metadata, so we still
		// rely on TMDB.GetEpisode (and TVDB as fallback) at episode
		// time. Without harvesting these IDs at show-match time, the
		// episode rows have no description / air date / rating
		// because there's no agent ID to dispatch GetEpisode against.
		if primary, _ := tryAniList(); primary != nil {
			// Best-effort cross-references. Each agent miss leaves the
			// corresponding ID at 0; the show row still gets the
			// AniList text fields and IDs we already have. TMDB and
			// TVDB take only a show of the name asked for, and a folder
			// named in romaji may be listed there only under AniList's
			// English title (or the reverse), so each of AniList's
			// names gets a turn.
			names := []string{title, primary.Title, primary.OriginalTitle}
			if tmdb := firstShow(names, tryTMDB); tmdb != nil {
				if primary.TMDBID == 0 {
					primary.TMDBID = tmdb.TMDBID
				}
				if primary.IMDBID == "" {
					primary.IMDBID = tmdb.IMDBID
				}
				// AniList has no networks; TMDB's details do.
				if !primary.StudiosChecked && tmdb.StudiosChecked && tmdb.TMDBID == primary.TMDBID {
					primary.Studios, primary.StudiosChecked = tmdb.Studios, true
				}
			}
			if byID != nil && primary.TVDBID == 0 {
				primary.TVDBID = byID.TVDBID // surer than a search
			}
			if primary.TVDBID == 0 {
				if tvdb := firstShow(names, tryTVDB); tvdb != nil {
					primary.TVDBID = tvdb.TVDBID
				}
			}
			return primary
		}
		// AniList missed — fall through to TMDB then TVDB. No
		// cross-harvest needed because TMDB has TVDB-equivalent
		// per-episode coverage on its own (and the AniList agent
		// we already tried is the one we'd be harvesting anyway).
		if r := tryTMDB(title); r != nil {
			return r
		}
		return tryTVDB(title)
	}

	// Non-anime: TMDB primary, AniList for catches TMDB doesn't
	// cover (rare anime in non-anime libraries), TVDB as last-ditch.
	if r := tryTMDB(title); r != nil {
		return r
	}
	if r, certain := tryAniList(); r != nil {
		// AniList answers with its single best guess, fuzzy by design:
		// right where it is the primary source, but here it is only a
		// fallback and must name the same show, as TMDB and TVDB must.
		name, _, _ := metadata.SplitShowQualifier(title)
		cand := metadata.Candidate{Titles: []string{r.Title, r.OriginalTitle}, Year: r.FirstAirYear}
		if certain || len(metadata.MatchTitle(name, year, []metadata.Candidate{cand})) > 0 {
			return r
		}
		e.logger.InfoContext(ctx, "anilist match refused outside an anime library: different show",
			"title", title, "year", year, "anilist_title", r.Title, "anilist_year", r.FirstAirYear)
	}
	return tryTVDB(title)
}

// firstShow returns the first show search finds under any of names, trying
// each distinct name once, in order.
func firstShow(names []string, search func(name string) *metadata.TVShowResult) *metadata.TVShowResult {
	tried := map[string]bool{}
	for _, name := range names {
		key := metadata.FoldTitle(name)
		if key == "" || tried[key] {
			continue
		}
		tried[key] = true
		if r := search(name); r != nil {
			return r
		}
	}
	return nil
}

// anilistShowFallback asks AniList for a show. Used as the first
// fallback when TMDB returns no result (most common cause: anime not
// in TMDB's catalogue, or thin TMDB metadata that AniList covers
// better). Returns nil when AniList isn't configured or has no
// match. base is reserved for the same merge-on-top-of-TMDB-result
// pattern that tvdbShowFallback uses; it's accepted but unused
// today — future work merges AniList-side ratings / genres / banner
// over a TMDB base when both match.
func (e *Enricher) anilistShowFallback(ctx context.Context, title string, year int, _ *metadata.TVShowResult) *metadata.TVShowResult {
	if e.anilistFn == nil {
		return nil
	}
	client := e.anilistFn()
	if client == nil {
		return nil
	}
	tv, err := client.SearchAnime(ctx, title, year)
	if err == nil && tv != nil {
		e.logger.InfoContext(ctx, "anilist anime search matched",
			"title", title, "anilist_id", tv.AniListID, "mal_id", tv.MALID)
		return tv
	}

	// Live search missed. Manami's offline-DB synonyms list
	// resolves fansub-style folder names ("Akame ga Kill Theater" →
	// AniList ID 20988 for "Akame ga Kill! Gaiden: Theater") that
	// the live fuzzy `Media(search:$q)` field rejects. Skip the
	// recovery path when no offline DB is wired.
	if e.animeDBFn != nil {
		if db := e.animeDBFn(); db != nil {
			if entry, ok := db.Lookup(title); ok && entry.AniListID > 0 {
				resolved, byIDErr := client.GetAnimeByID(ctx, entry.AniListID)
				if byIDErr == nil && resolved != nil {
					e.logger.InfoContext(ctx, "anilist match recovered via offline db",
						"title", title, "anilist_id", entry.AniListID,
						"matched_title", entry.Title)
					return resolved
				}
				e.logger.InfoContext(ctx, "offline-db hit but anilist by-id lookup failed",
					"title", title, "anilist_id", entry.AniListID, "err", byIDErr)
			}
		}
	}

	e.logger.InfoContext(ctx, "anilist anime search found no match",
		"title", title, "year", year, "err", err)
	return nil
}

// tvdbShowFallback asks TVDB for a show when TMDB couldn't help. When base is
// non-nil the TMDB fields (title/id/rating/etc.) are preserved and only the
// missing artwork + tvdb id are merged from TVDB. Returns nil when TVDB isn't
// configured or has no match, so callers can decide how to proceed.
func (e *Enricher) tvdbShowFallback(ctx context.Context, title string, year int, base *metadata.TVShowResult) *metadata.TVShowResult {
	if e.tvdbFn == nil {
		return nil
	}
	client := e.tvdbFn()
	if client == nil {
		return nil
	}
	tv, err := client.SearchSeries(ctx, title, year)
	if err != nil || tv == nil {
		e.logger.InfoContext(ctx, "tvdb show fallback found no match",
			"title", title, "year", year, "err", err)
		return nil
	}
	if base == nil {
		return tv
	}
	// Merge: keep TMDB-sourced fields; fill in poster/fanart/tvdb id from TVDB.
	merged := *base
	if merged.TVDBID == 0 {
		merged.TVDBID = tv.TVDBID
	}
	if merged.PosterURL == "" {
		merged.PosterURL = tv.PosterURL
	}
	if merged.FanartURL == "" {
		merged.FanartURL = tv.FanartURL
	}
	if merged.Summary == "" {
		merged.Summary = tv.Summary
	}
	return &merged
}

// showDirFromFile returns the show root directory given an episode file path.
// For standard layout (Show/Season NN/episode.mkv) it goes up 2 levels.
// For flat layout (Show/episode.mkv) it goes up 1 level.
func showDirFromFile(filePath string) string {
	seasonDir := filepath.Dir(filePath)
	if looksLikeSeasonDir(filepath.Base(seasonDir)) {
		return filepath.Dir(seasonDir)
	}
	return seasonDir
}

// looksLikeSeasonDir returns true if the directory name looks like a season
// folder (e.g. "Season 01", "Specials", "Season 1").
func looksLikeSeasonDir(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasPrefix(lower, "season") || lower == "specials"
}
