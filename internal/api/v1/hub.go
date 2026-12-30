package v1

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/sync/errgroup"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/itemlabel"
)

// trendingCacheTTL controls how long a /api/v1/hub trending result
// stays warm. 5 minutes amortizes the ~1s underlying query across
// the dozens of hub fetches a client makes per session while
// keeping freshly-watched items visible within minutes. A stale
// entry is still served while it refreshes in the background (see
// trendingCache), so the query rarely runs on a request. Tunable
// via WithTrendingCacheTTL for tests.
const trendingCacheTTL = 5 * time.Minute

// HubDB defines the database queries the hub handler needs.
type HubDB interface {
	ListContinueWatching(ctx context.Context, arg gen.ListContinueWatchingParams) ([]gen.ListContinueWatchingRow, error)
	ListRecentlyAdded(ctx context.Context, arg gen.ListRecentlyAddedParams) ([]gen.ListRecentlyAddedRow, error)
	ListTrending(ctx context.Context, arg gen.ListTrendingParams) ([]gen.ListTrendingRow, error)
}

// HubTrendingDB runs the trending query (WithTrendingDB). *gen.Queries
// satisfies it.
type HubTrendingDB interface {
	ListTrending(ctx context.Context, arg gen.ListTrendingParams) ([]gen.ListTrendingRow, error)
}

// HubWatchDB serves the per-user watch rows (Next Up, Plan to Watch). Kept
// separate from HubDB so it stays optional: without it those rows come back
// empty. *gen.Queries satisfies it.
type HubWatchDB interface {
	ListNextUp(ctx context.Context, arg gen.ListNextUpParams) ([]gen.ListNextUpRow, error)
	ListPlanToWatchHub(ctx context.Context, arg gen.ListPlanToWatchHubParams) ([]gen.ListPlanToWatchHubRow, error)
}

// hubWatchRowLimit caps the Next Up and Plan to Watch rows; the SQL
// over-fetches by hubWatchRowFetch so rows dropped by the library ACL (which
// the queries don't know) still leave a full row.
const (
	hubWatchRowLimit = 20
	hubWatchRowFetch = 40
)

// HubLibraryLister returns the libraries the home page should surface
// per-library recently-added rows for. Kept as its own interface so
// the hub handler doesn't need to know how the library list is fetched
// (tests supply a stub, production wires library.Service).
type HubLibraryLister interface {
	List(ctx context.Context) ([]library.Library, error)
}

// HubHandler serves the home page hub data.
type HubHandler struct {
	db      HubDB
	access  LibraryAccessChecker
	libs    HubLibraryLister
	epDB    EpisodePosterDB // optional — when set, substitutes show posters for episode rows
	watchDB HubWatchDB      // optional — Next Up / Plan to Watch rows (WithWatchRows)
	// optional — promoted manual collection rows (WithCollections)
	collections HubCollectionsDB
	logger      *slog.Logger
	perLib      int32 // items per library row; defaults to 12 if zero
	trending    *trendingCache
	// trendingDB runs the trending fetches; db unless WithTrendingDB.
	trendingDB HubTrendingDB
}

// NewHubHandler creates a HubHandler.
func NewHubHandler(db HubDB, logger *slog.Logger) *HubHandler {
	return &HubHandler{
		db:         db,
		logger:     logger,
		trending:   newTrendingCache(trendingCacheTTL),
		trendingDB: db,
	}
}

// WithTrendingDB runs the trending query on db instead of the handler's
// HubDB. The cache fetches trending detached from any request, with
// trendingRefreshTimeout to finish, so production hands it a surface without
// the read pool's 30 s statement_timeout (db.LongReads): once the query
// outgrew that, every fetch failed. A nil db keeps the HubDB.
func (h *HubHandler) WithTrendingDB(db HubTrendingDB) *HubHandler {
	if db != nil {
		h.trendingDB = db
	}
	return h
}

// WithTrendingCacheTTL overrides the trending-cache TTL. Intended
// for tests that want a 0-duration TTL to disable caching, or a
// sub-second TTL to validate eviction.
func (h *HubHandler) WithTrendingCacheTTL(d time.Duration) *HubHandler {
	h.trending = newTrendingCache(d)
	return h
}

// InvalidateItemCaches drops the cached trending row (ItemCacheInvalidator),
// so an item's metadata edit shows on the next hub fetch.
func (h *HubHandler) InvalidateItemCaches() {
	h.trending.invalidate()
}

// WithLibraryAccess enables per-user library filtering on hub rows.
func (h *HubHandler) WithLibraryAccess(a LibraryAccessChecker) *HubHandler {
	h.access = a
	return h
}

// LibraryAccessWired reports whether the library-ACL checker is wired (a nil
// checker fails open; see api.Handlers.ValidateLibraryAccess).
func (h *HubHandler) LibraryAccessWired() bool { return h.access != nil }

// WithEpisodePoster wires the lookup used to substitute the show
// poster for episode rows in Continue Watching, Recently Added, and
// Trending. Honours the per-user `episode_use_show_poster` flag —
// when off, this is a no-op. When unset (tests), no substitution
// happens at all.
func (h *HubHandler) WithEpisodePoster(db EpisodePosterDB) *HubHandler {
	h.epDB = db
	return h
}

// WithWatchRows wires the Next Up and Plan to Watch rows. Without it both
// come back as empty arrays.
func (h *HubHandler) WithWatchRows(db HubWatchDB) *HubHandler {
	h.watchDB = db
	return h
}

// WithLibraries wires the library lister that drives the per-library
// "Recently added to <library>" home-screen rows. Without this the
// response's ByLibrary field stays empty and the home page just shows
// the global recently-added section.
func (h *HubHandler) WithLibraries(l HubLibraryLister) *HubHandler {
	h.libs = l
	return h
}

// HubResponse is the combined home page data.
//
// continue_watching keeps the legacy combined feed every client has
// rendered since v1; continue_watching_tv / _movies / _other are the
// pre-split rows (TV first, then movies, then everything else) that
// every client should migrate to. We populate both for one release
// cycle so older client builds keep working.
type HubResponse struct {
	ContinueWatching       []HubItem       `json:"continue_watching"`
	ContinueWatchingTV     []HubItem       `json:"continue_watching_tv"`
	ContinueWatchingMovies []HubItem       `json:"continue_watching_movies"`
	ContinueWatchingOther  []HubItem       `json:"continue_watching_other"`
	RecentlyAdded          []HubItem       `json:"recently_added"`
	ByLibrary              []HubLibraryRow `json:"recently_added_by_library"`
	Trending               []HubItem       `json:"trending"`
	// NextUp: per show the caller is part-way through (finished at least one
	// episode, nothing resumable — those are on Continue Watching TV), the
	// next unwatched episode. Tiles are episodes carrying show_id /
	// show_title / season_number / episode_number. See ListNextUp.
	NextUp []HubItem `json:"next_up"`
	// PlanToWatch: items the caller set to Plan to Watch, newest first,
	// minus anything now fully watched.
	PlanToWatch []HubItem `json:"plan_to_watch"`
	// CollectionRows: the manual collections an admin put on the home
	// screen, each with the members the caller can see (in the
	// collection's order); a collection with none visible is left out.
	// Clients key them collection:<collection_id> in the hub layout.
	CollectionRows []HubCollectionRow `json:"collection_rows"`
}

// HubCollectionRow is a promoted collection on the home page.
type HubCollectionRow struct {
	CollectionID string    `json:"collection_id"`
	Name         string    `json:"name"`
	Items        []HubItem `json:"items"`
}

// HubCollectionsDB serves the promoted-collection rows. Optional (see
// WithCollections); *gen.Queries satisfies it.
type HubCollectionsDB interface {
	ListPromotedCollections(ctx context.Context) ([]gen.ListPromotedCollectionsRow, error)
	ListCollectionItems(ctx context.Context, arg gen.ListCollectionItemsParams) ([]gen.ListCollectionItemsRow, error)
}

// hubCollectionRowLimit caps a promoted collection's row; the query
// over-fetches so members dropped by the library ACL still leave a full row.
const (
	hubCollectionRowLimit = 20
	hubCollectionRowFetch = 60
)

// WithCollections wires the promoted-collection rows. Without it
// collection_rows comes back empty.
func (h *HubHandler) WithCollections(db HubCollectionsDB) *HubHandler {
	h.collections = db
	return h
}

// collectionRows builds the promoted-collection rows for the caller. Errors
// drop the affected row rather than the hub.
func (h *HubHandler) collectionRows(ctx context.Context, maxRank *int32, labels itemlabel.Filter, libAllowed func(uuid.UUID) bool) []HubCollectionRow {
	out := []HubCollectionRow{}
	promoted, err := h.collections.ListPromotedCollections(ctx)
	if err != nil {
		h.logger.ErrorContext(ctx, "hub: promoted collections", "err", err)
		return out
	}
	for _, c := range promoted {
		rows, err := h.collections.ListCollectionItems(ctx, gen.ListCollectionItemsParams{
			CollectionID:  c.ID,
			MaxRatingRank: maxRank,
			BlockedLabels: labels.BlockedArg(),
			AllowedLabels: labels.AllowedArg(),
			ItemOrder:     c.ItemOrder,
			Lim:           hubCollectionRowFetch,
		})
		if err != nil {
			h.logger.ErrorContext(ctx, "hub: collection row", "collection_id", c.ID, "err", err)
			continue
		}
		row := HubCollectionRow{CollectionID: c.ID.String(), Name: c.Name, Items: []HubItem{}}
		for _, it := range rows {
			if !libAllowed(it.LibraryID) {
				continue
			}
			row.Items = append(row.Items, HubItem{
				ID:         it.ID.String(),
				Title:      it.Title,
				Type:       it.Type,
				Year:       intPtrFrom32(it.Year),
				PosterPath: it.PosterPath,
				DurationMS: it.DurationMs,
				UpdatedAt:  timestamptzToMilli(it.UpdatedAt),
			})
			if len(row.Items) >= hubCollectionRowLimit {
				break
			}
		}
		if len(row.Items) > 0 {
			out = append(out, row)
		}
	}
	return out
}

// HubLibraryRow is one "Recently added to <library>" strip on the home
// page. Library info is denormalized so the frontend can label each row
// without an extra lookup.
type HubLibraryRow struct {
	LibraryID   string    `json:"library_id"`
	LibraryName string    `json:"library_name"`
	LibraryType string    `json:"library_type"`
	Items       []HubItem `json:"items"`
}

// HubItem is a compact item for hub display.
type HubItem struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// ShowTitle is the parent show's name, set only for episode rows in the
	// recently-added strips so the tile can render the show on top and the
	// episode below. Empty/omitted for everything else.
	ShowTitle    *string `json:"show_title,omitempty"`
	Type         string  `json:"type"`
	Year         *int    `json:"year,omitempty"`
	PosterPath   *string `json:"poster_path,omitempty"`
	FanartPath   *string `json:"fanart_path,omitempty"`
	ThumbPath    *string `json:"thumb_path,omitempty"`
	ViewOffsetMS *int64  `json:"view_offset_ms,omitempty"`
	DurationMS   *int64  `json:"duration_ms,omitempty"`
	// UpdatedAt is the version of the pictures: clients put it into their
	// addresses (?v=), so that a replaced one has another address. It is when
	// the item last changed or, if that is later, the show or season whose
	// picture stands in for its own.
	UpdatedAt int64 `json:"updated_at"`
	// Episode tiles in Next Up: the show the episode belongs to and its
	// position within it (0 when the scanner recorded no number).
	ShowID        *string `json:"show_id,omitempty"`
	SeasonNumber  *int    `json:"season_number,omitempty"`
	EpisodeNumber *int    `json:"episode_number,omitempty"`
	// EpisodeNumberEnd is the last episode a multi-episode file covers
	// ("S01E01-E02" → 2); omitted for a single episode (additive, v2.6).
	EpisodeNumberEnd *int `json:"episode_number_end,omitempty"`
}

// Get handles GET /api/v1/hub.
func (h *HubHandler) Get(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}

	out := HubResponse{
		ContinueWatching:       []HubItem{},
		ContinueWatchingTV:     []HubItem{},
		ContinueWatchingMovies: []HubItem{},
		ContinueWatchingOther:  []HubItem{},
		RecentlyAdded:          []HubItem{},
		ByLibrary:              []HubLibraryRow{},
		Trending:               []HubItem{},
		NextUp:                 []HubItem{},
		PlanToWatch:            []HubItem{},
		CollectionRows:         []HubCollectionRow{},
	}

	// Convert max content rating from claims to a rank for SQL filtering; the
	// label restriction rides next to it into every row's query.
	maxRank := maxRatingRankFromClaims(claims.MaxContentRating)
	labels := claims.LabelFilter()

	// Pre-compute allowed library set. Nil means admin → no filtering.
	var allowed map[uuid.UUID]struct{}
	if h.access != nil {
		var err error
		allowed, err = h.access.AllowedLibraryIDs(r.Context(), claims.UserID, claims.IsAdmin)
		if err != nil {
			h.logger.ErrorContext(r.Context(), "hub: allowed libraries", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	libAllowed := func(id uuid.UUID) bool {
		if allowed == nil {
			return true
		}
		_, ok := allowed[id]
		return ok
	}

	// Continue watching — items the user has in progress.
	cwRows, err := h.db.ListContinueWatching(r.Context(), gen.ListContinueWatchingParams{
		UserID:        claims.UserID,
		Limit:         20,
		MaxRatingRank: maxRank,
		BlockedLabels: labels.BlockedArg(),
		AllowedLabels: labels.AllowedArg(),
	})
	if err != nil {
		h.logger.ErrorContext(r.Context(), "hub: continue watching", "err", err)
	} else {
		for _, row := range cwRows {
			if !libAllowed(row.LibraryID) {
				continue
			}
			year := intPtrFrom32(row.Year)
			offset := row.ViewOffset
			title := row.Title
			displayType := row.Type
			displayID := row.ID.String()
			poster := row.FallbackPoster
			fanart := row.FanartPath
			thumb := row.ThumbPath
			// Roll an episode row up to its show ancestor: the tile
			// renders the show (matches Plex Continue Watching TV)
			// and the click target navigates to the show detail page
			// instead of jumping into a specific episode the user may
			// not have started. view_offset_ms / duration_ms stay the
			// episode's so the tile's progress bar still reflects
			// "where I am in the next episode".
			if row.ShowID.Valid {
				displayID = uuid.UUID(row.ShowID.Bytes).String()
				displayType = "show"
				if row.ShowTitle != nil {
					title = *row.ShowTitle
				}
				if row.ShowYear != nil {
					y := int(*row.ShowYear)
					year = &y
				}
				if row.ShowPosterPath != nil {
					poster = row.ShowPosterPath
				}
				if row.ShowFanartPath != nil {
					fanart = row.ShowFanartPath
				}
				if row.ShowThumbPath != nil {
					thumb = row.ShowThumbPath
				}
			}
			item := HubItem{
				ID:           displayID,
				Title:        title,
				Type:         displayType,
				Year:         year,
				PosterPath:   poster,
				FanartPath:   fanart,
				ThumbPath:    thumb,
				ViewOffsetMS: &offset,
				DurationMS:   row.DurationMs,
				UpdatedAt:    timestamptzToMilli(row.UpdatedAt),
			}
			out.ContinueWatching = append(out.ContinueWatching, item)
			// Dispatch on the original row.Type (not displayType) so
			// orphan episodes whose show-ancestor lookup failed still
			// land in the TV bucket rather than Other.
			switch row.Type {
			case "episode":
				out.ContinueWatchingTV = append(out.ContinueWatchingTV, item)
			case "movie":
				out.ContinueWatchingMovies = append(out.ContinueWatchingMovies, item)
			default:
				out.ContinueWatchingOther = append(out.ContinueWatchingOther, item)
			}
		}
	}

	// Recently added — newest items across all libraries (the mixed
	// top-of-home strip). Kept for discovery across the whole catalog;
	// the per-library strips below narrow the same idea per section.
	// Fetch extra rows so we still have ≥20 after deduplication. The
	// caller's grant set is part of the query: filtered after the LIMIT,
	// newer items in libraries they can't see crowded theirs out and a
	// restricted user got an empty strip. No grants = nothing to fetch.
	var (
		raRows []gen.ListRecentlyAddedRow
		raErr  error
	)
	if libIDs := allowedLibraryList(allowed); libIDs == nil || len(libIDs) > 0 {
		raRows, raErr = h.db.ListRecentlyAdded(r.Context(), gen.ListRecentlyAddedParams{
			LibraryIds:    libIDs,
			Limit:         40,
			MaxRatingRank: maxRank,
			BlockedLabels: labels.BlockedArg(),
			AllowedLabels: labels.AllowedArg(),
		})
	}
	if raErr != nil {
		h.logger.ErrorContext(r.Context(), "hub: recently added", "err", raErr)
	} else {
		seen := make(map[uuid.UUID]bool)
		for _, row := range raRows {
			if !libAllowed(row.LibraryID) { // defence in depth; the SQL already scoped
				continue
			}
			// SQL already dedupes (one row per show via window function on
			// grandparent.id, one row per movie/album/photo). The seen-set
			// here is only a defensive guard against the same row appearing
			// twice in the result set (shouldn't happen, but cheap to check).
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			year := intPtrFrom32(row.Year)
			// Episodes inherit the show's poster via fallback_poster — the
			// episode's own poster_path is almost always NULL because TMDB
			// gives us per-show artwork, not per-episode stills.
			poster := row.PosterPath
			if poster == nil && row.FallbackPoster != nil {
				poster = row.FallbackPoster
			}
			item := HubItem{
				ID:         row.ID.String(),
				Title:      row.Title,
				Type:       row.Type,
				Year:       year,
				PosterPath: poster,
				FanartPath: row.FanartPath,
				DurationMS: row.DurationMs,
				UpdatedAt:  timestamptzToMilli(row.UpdatedAt),
			}
			if row.ShowTitle != "" {
				st := row.ShowTitle
				item.ShowTitle = &st
			}
			out.RecentlyAdded = append(out.RecentlyAdded, item)
			if len(out.RecentlyAdded) >= 20 {
				break
			}
		}
	}

	// Per-library recently added — one row per library the user can see.
	// Queries run in parallel because they're independent PK-indexed reads.
	if h.libs != nil {
		out.ByLibrary = h.perLibraryRecentlyAdded(r.Context(), libAllowed, maxRank, labels)
	}

	// Trending — global "what others are watching" row over the last 7
	// days. Same content for every user (no personalisation), filtered
	// down by the caller's library access + parental ceiling. 30 raw
	// rows so the post-access-filter result still has 12+ candidates
	// even for a heavily-restricted user.
	//
	// Routed through trendingCache because the underlying query is
	// ~1s on a populated catalog (joins watch_events partitions,
	// double-walks media_items for grandparent rollup + title
	// lookup). Per-user library filtering, and a re-check of the
	// label restriction, still happen below on the cached rows, so a
	// stale cache entry can't leak access.
	trRows, err := h.trending.get(r.Context(), maxRank, labels, func(ctx context.Context) ([]gen.ListTrendingRow, error) {
		return h.trendingDB.ListTrending(ctx, gen.ListTrendingParams{
			WindowDays:    7,
			MaxRatingRank: maxRank,
			BlockedLabels: labels.BlockedArg(),
			AllowedLabels: labels.AllowedArg(),
			ResultLimit:   30,
		})
	})
	if err != nil {
		// A failure is logged once, when the query fails; the misses the
		// cache then answers from it (errTrendingBackoff) would repeat it on
		// every home page for the backoff.
		if !errors.Is(err, errTrendingBackoff) {
			h.logger.ErrorContext(r.Context(), "hub: trending", "err", err)
		}
	} else {
		// The rows were label-filtered when they were cached, up to an hour
		// ago and possibly on another node, whose invalidation on a label
		// edit never reaches this one. Re-check them against the items'
		// labels as they stand now (one query, restricted viewers only;
		// nil set = no restriction), with the rule the item page applies,
		// so a newly blocked title leaves the row at once.
		var labelOK map[uuid.UUID]struct{}
		if labels.Active() {
			ids := make([]uuid.UUID, 0, len(trRows))
			for _, row := range trRows {
				if libAllowed(row.LibraryID) {
					ids = append(ids, row.ID)
				}
			}
			labelOK = labelPermittedSet(r.Context(), claims, ids)
		}
		for _, row := range trRows {
			if !libAllowed(row.LibraryID) || !inLabelSet(labelOK, row.ID) {
				continue
			}
			out.Trending = append(out.Trending, HubItem{
				ID:         row.ID.String(),
				Title:      row.Title,
				Type:       row.Type,
				Year:       intPtrFrom32(row.Year),
				PosterPath: row.PosterPath,
				FanartPath: row.FanartPath,
				ThumbPath:  row.ThumbPath,
				DurationMS: row.DurationMs,
				UpdatedAt:  row.UpdatedAt.Time.UnixMilli(),
			})
			if len(out.Trending) >= 12 {
				break
			}
		}
	}

	// Next Up + Plan to Watch — per-user watch rows. Next Up tiles keep
	// their own art (show poster/fanart + the episode still) and are left
	// out of the episode-poster substitution below, which would overwrite
	// the still with a poster.
	if h.watchDB != nil {
		out.NextUp = h.nextUpRow(r.Context(), claims.UserID, maxRank, labels, libAllowed)
		out.PlanToWatch = h.planToWatchRow(r.Context(), claims.UserID, maxRank, labels, libAllowed)
	}

	if h.collections != nil {
		out.CollectionRows = h.collectionRows(r.Context(), maxRank, labels, libAllowed)
	}

	// Episode-poster substitution. Collect every episode ID across
	// the four sections, hit the lookup once, then patch posters in
	// place. Episodes whose show ancestor chain breaks (orphan
	// season, missing show) are left with their original art —
	// callers always get *some* poster, never an empty cell.
	if h.epDB != nil {
		var epIDs []uuid.UUID
		collect := func(items []HubItem) {
			for _, it := range items {
				if it.Type != "episode" {
					continue
				}
				if id, err := uuid.Parse(it.ID); err == nil {
					epIDs = append(epIDs, id)
				}
			}
		}
		collect(out.ContinueWatching)
		collect(out.RecentlyAdded)
		collect(out.Trending)
		for _, row := range out.ByLibrary {
			collect(row.Items)
		}
		if posters := resolveEpisodeShowPosters(r.Context(), h.epDB, claims.UserID, epIDs); len(posters) > 0 {
			apply := func(items []HubItem) {
				for i := range items {
					if items[i].Type != "episode" {
						continue
					}
					id, err := uuid.Parse(items[i].ID)
					if err != nil {
						continue
					}
					if p, ok := posters[id]; ok {
						items[i].PosterPath = &p.path
						items[i].ThumbPath = &p.path
						items[i].UpdatedAt = max(items[i].UpdatedAt, p.updatedAt)
					}
				}
			}
			apply(out.ContinueWatching)
			apply(out.RecentlyAdded)
			apply(out.Trending)
			for i := range out.ByLibrary {
				apply(out.ByLibrary[i].Items)
			}
		}
	}

	respond.Success(w, r, out)
}

// perLibraryRecentlyAdded fires one ListRecentlyAdded per library the
// user can see, in parallel, and returns them in the library's own
// creation order so the home page has a stable layout across reloads.
// Libraries with no items in the result are omitted — the section
// wouldn't render anything useful and an empty row is just noise.
func (h *HubHandler) perLibraryRecentlyAdded(ctx context.Context, libAllowed func(uuid.UUID) bool, maxRank *int32, labels itemlabel.Filter) []HubLibraryRow {
	libs, err := h.libs.List(ctx)
	if err != nil {
		h.logger.ErrorContext(ctx, "hub: list libraries", "err", err)
		return nil
	}

	perLib := h.perLib
	if perLib <= 0 {
		perLib = 12
	}

	// Filter to libraries the user may access and that have a visible
	// item type. Non-music/movie/show/photo libraries (e.g. DVR) have
	// no items matching the recently-added WHERE clause and would
	// always come back empty — skip the round trip entirely.
	type slot struct {
		lib  library.Library
		rows []gen.ListRecentlyAddedRow
	}
	slots := make([]*slot, 0, len(libs))
	for _, lib := range libs {
		if lib.DeletedAt != nil {
			continue
		}
		if !libAllowed(lib.ID) {
			continue
		}
		switch lib.Type {
		case "movie", "show", "anime", "cartoons", "music", "photo", "audiobook",
			"podcast", "home_video", "book", "dvr":
		default:
			continue
		}
		slots = append(slots, &slot{lib: lib})
	}

	// Stable order: library creation time ascending, so newly added
	// libraries always land at the bottom of the home page rather than
	// shuffling older ones around on the user every time.
	sort.SliceStable(slots, func(i, j int) bool {
		return slots[i].lib.CreatedAt.Before(slots[j].lib.CreatedAt)
	})

	g, gctx := errgroup.WithContext(ctx)
	for _, s := range slots {
		g.Go(func() error {
			id := s.lib.ID
			rows, err := h.db.ListRecentlyAdded(gctx, gen.ListRecentlyAddedParams{
				LibraryID:     pgtype.UUID{Bytes: id, Valid: true},
				Limit:         perLib * 2, // dedupe budget
				MaxRatingRank: maxRank,
				BlockedLabels: labels.BlockedArg(),
				AllowedLabels: labels.AllowedArg(),
			})
			if err != nil {
				// Logged; don't fail the whole hub response because one
				// library's strip couldn't be built.
				h.logger.WarnContext(gctx, "hub: per-library recently added",
					"library_id", id, "err", err)
				return nil
			}
			s.rows = rows
			return nil
		})
	}
	_ = g.Wait()

	out := make([]HubLibraryRow, 0, len(slots))
	for _, s := range slots {
		items := make([]HubItem, 0, perLib)
		seen := make(map[uuid.UUID]bool, perLib)
		for _, row := range s.rows {
			// See note on the global Recently Added path: SQL already
			// dedupes (per-show for episodes, per-item for movies/albums/
			// photos); this seen-set is just a defensive duplicate-row
			// guard. Keyed on row.ID so two different shows with the
			// same most-recent-episode title don't collide.
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			year := intPtrFrom32(row.Year)
			poster := row.PosterPath
			if poster == nil && row.FallbackPoster != nil {
				poster = row.FallbackPoster
			}
			item := HubItem{
				ID:         row.ID.String(),
				Title:      row.Title,
				Type:       row.Type,
				Year:       year,
				PosterPath: poster,
				FanartPath: row.FanartPath,
				DurationMS: row.DurationMs,
				UpdatedAt:  timestamptzToMilli(row.UpdatedAt),
			}
			if row.ShowTitle != "" {
				st := row.ShowTitle
				item.ShowTitle = &st
			}
			items = append(items, item)
			if int32(len(items)) >= perLib {
				break
			}
		}
		if len(items) == 0 {
			continue
		}
		out = append(out, HubLibraryRow{
			LibraryID:   s.lib.ID.String(),
			LibraryName: s.lib.Name,
			LibraryType: s.lib.Type,
			Items:       items,
		})
	}
	return out
}

func intPtrFrom32(v *int32) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

func timestamptzToMilli(ts pgtype.Timestamptz) int64 {
	if !ts.Valid {
		return 0
	}
	return ts.Time.UnixMilli()
}

// maxRatingRankFromClaims converts a Claims.MaxContentRating string to the
// *int32 expected by sqlc narg parameters. Returns nil when unrestricted.
func maxRatingRankFromClaims(maxContentRating string) *int32 {
	rk := contentrating.MaxRatingRank(maxContentRating)
	if rk == nil {
		return nil
	}
	v := int32(*rk)
	return &v
}
