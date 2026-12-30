// Package v1 implements the OnScreen native API (/api/v1/).
// All responses use the standard envelope: { "data": ... } / { "error": ... }
package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/observability"
)

// LibraryResponse is the JSON shape for a library in the v1 API.
//
// ScanPaths leaks server filesystem layout (`/mnt/storage/movies` etc.)
// and is admin-only — non-admin members of a library see the row but
// not its on-disk roots, since absolute paths are useful only to the
// operator and double as recon for path-traversal/SSRF chaining. The
// `omitempty` here pairs with toLibraryResponse's per-call decision
// to populate the slice or leave it nil.
type LibraryResponse struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Type                string   `json:"type"`
	ScanPaths           []string `json:"scan_paths,omitempty"`
	Agent               string   `json:"agent"`
	Language            string   `json:"language"`
	ScanIntervalMinutes *int     `json:"scan_interval_minutes,omitempty"`
	// IsPrivate gates visibility: false means every authenticated user
	// can see this library; true requires an explicit row in
	// library_access. v2.1 addition; default false preserves the v2.0
	// "everyone with auth sees everything" behaviour on existing rows.
	IsPrivate bool `json:"is_private"`
	// AutoGrantNewUsers: when true, every newly-created user (invite,
	// OIDC/SAML/LDAP JIT, admin Create) is automatically granted
	// access. Only meaningful when IsPrivate=true; the frontend hides
	// the toggle on public libraries since the grant is a no-op.
	AutoGrantNewUsers bool `json:"auto_grant_new_users"`
	// TrickplayEnabled: automatic seek-bar thumbnail generation after scans
	// and in the nightly backfill. Additive (v2.5); on by default for new
	// video libraries.
	TrickplayEnabled bool `json:"trickplay_enabled"`
	// NFOCollections: which movie.nfo groupings scans import as manual
	// collections — "off", "sets" or "sets_and_tags". Additive (v2.6).
	NFOCollections string `json:"nfo_collections"`
	// EpisodeOrder: the order the library's shows are numbered in unless a
	// show sets its own — "aired" (default), "dvd" or "absolute". Additive
	// (v2.6); only meaningful for show / anime / cartoons libraries.
	EpisodeOrder string `json:"episode_order"`
	// SaveNFO: write Kodi-compatible NFO files next to the media after
	// enrichment, a manual edit or Fix Match. Additive (v2.6); default off.
	SaveNFO bool `json:"save_nfo"`
	// Linked is set on a library that a linked server shares. Only its name
	// can be changed. Additive (v3.3).
	Linked    *LinkedInfo `json:"linked,omitempty"`
	CreatedAt string      `json:"created_at"`
	UpdatedAt string      `json:"updated_at"`
}

// toLibraryResponse converts a domain Library into the API response.
// includeScanPaths is true only for admin callers: regular users see
// the library row (name/type/etc.) but not the absolute on-disk paths,
// which would leak server filesystem layout to non-admins.
func toLibraryResponse(lib *library.Library, includeScanPaths bool) LibraryResponse {
	r := LibraryResponse{
		ID:                lib.ID.String(),
		Name:              lib.Name,
		Type:              lib.Type,
		Agent:             lib.Agent,
		Language:          lib.Lang,
		IsPrivate:         lib.IsPrivate,
		AutoGrantNewUsers: lib.AutoGrantNewUsers,
		TrickplayEnabled:  lib.TrickplayEnabled,
		NFOCollections:    lib.NFOCollections,
		EpisodeOrder:      lib.EpisodeOrder,
		SaveNFO:           lib.SaveNFO,
		CreatedAt:         lib.CreatedAt.Format(time.RFC3339),
		UpdatedAt:         lib.UpdatedAt.Format(time.RFC3339),
	}
	if includeScanPaths {
		paths := lib.Paths
		if paths == nil {
			paths = []string{}
		}
		r.ScanPaths = paths
	}
	if lib.ScanInterval != nil {
		mins := int(lib.ScanInterval.Minutes())
		r.ScanIntervalMinutes = &mins
	}
	if r.EpisodeOrder == "" {
		r.EpisodeOrder = "aired"
	}
	return r
}

// MediaItemLister is an optional service for listing items within a library.
type MediaItemLister interface {
	ListItems(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32) ([]media.Item, error)
	ListItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32, f media.FilterParams) ([]media.Item, error)
	CountItems(ctx context.Context, libraryID uuid.UUID, itemType string) (int64, error)
	CountItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, f media.FilterParams) (int64, error)
	ListItemLetters(ctx context.Context, libraryID uuid.UUID, itemType string, f media.FilterParams) ([]media.LetterIndex, error)
	// ItemPosition / ItemPositionFiltered: an item's row in what ListItems /
	// ListItemsFiltered list for the same arguments, and the total.
	// media.ErrNotFound when the item is not in that listing.
	ItemPosition(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID) (media.ListPosition, error)
	ItemPositionFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID, f media.FilterParams) (media.ListPosition, error)
	ListDistinctGenres(ctx context.Context, libraryID uuid.UUID) ([]string, error)
	ListGenresWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]media.GenreCount, error)
	ListYearsWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]media.YearCount, error)
	ListEventCollectionsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]media.EventCollection, error)
}

// MediaItemResponse is the JSON shape for a media item in the v1 API.
type MediaItemResponse struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Type       string   `json:"type"`
	Year       *int     `json:"year,omitempty"`
	Summary    *string  `json:"summary,omitempty"`
	Rating     *float64 `json:"rating,omitempty"`
	DurationMS *int64   `json:"duration_ms,omitempty"`
	Genres     []string `json:"genres,omitempty"`
	PosterPath *string  `json:"poster_path,omitempty"`
	// OriginalTitle: foreign-language title for movies, author for
	// audiobooks (the scanner stashes the parsed author here in v2.0
	// to avoid a migration just for one column — see audiobookscan.go).
	// v2.1 surfaces it so the library grid can show "by Author" under
	// the audiobook title without a second API round-trip.
	OriginalTitle *string `json:"original_title,omitempty"`
	// TakenAt mirrors media_items.originally_available_at — for photos
	// it's EXIF DateTimeOriginal, for home videos it's file mtime, for
	// movies/episodes it's the TMDB release date. Lets the library
	// page render date-grouped headers without a second round-trip.
	TakenAt   *time.Time `json:"taken_at,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt int64      `json:"updated_at"`
	// ParentID / ParentTitle are set on child rows listed via `?type=` — an
	// album carries its artist, so an albums index can say whose record it
	// is without a request per card. Omitted on top-level rows, which is
	// every row of a default listing. ParentTitle needs WithParentTitles
	// (see attachParentTitles). Additive in v2.5.
	ParentID    *string `json:"parent_id,omitempty"`
	ParentTitle *string `json:"parent_title,omitempty"`
	// The caller's watch state (see attachWatchState). WatchState and
	// ViewOffsetMS are set on playable video leaves (movie, episode, music
	// video, home video); ViewOffsetMS only when there is a resume point.
	// LeafCount / UnwatchedCount are set on shows and seasons: episodes
	// within the caller's rating ceiling, and how many of those are not
	// watched. All omitted when the watch store is not wired.
	WatchState     *string `json:"watch_state,omitempty"`
	ViewOffsetMS   *int64  `json:"view_offset_ms,omitempty"`
	LeafCount      *int64  `json:"leaf_count,omitempty"`
	UnwatchedCount *int64  `json:"unwatched_count,omitempty"`
}

// LibraryServiceIface defines the domain operations the handler needs.
type LibraryServiceIface interface {
	Get(ctx context.Context, id uuid.UUID) (*library.Library, error)
	List(ctx context.Context) ([]library.Library, error)
	ListForUser(ctx context.Context, userID uuid.UUID, isAdmin bool) ([]library.Library, error)
	CanAccessLibrary(ctx context.Context, userID, libraryID uuid.UUID, isAdmin bool) (bool, error)
	Create(ctx context.Context, p library.CreateLibraryParams) (*library.Library, error)
	Update(ctx context.Context, p library.UpdateLibraryParams) (*library.Library, error)
	Delete(ctx context.Context, id uuid.UUID) error
	EnqueueScan(ctx context.Context, id uuid.UUID) error
}

// IntroDetectorRunner runs intro/credits detection for a show library. Called
// from the admin "Detect intros now" endpoint, which re-runs every season with
// an unmarked episode whatever earlier automatic passes already tried (the
// automatic pass after a scan skips seasons whose files haven't changed).
type IntroDetectorRunner interface {
	RedetectLibrary(ctx context.Context, libraryID uuid.UUID) error
}

// LibraryHandler handles /api/v1/libraries.
type LibraryHandler struct {
	svc      LibraryServiceIface
	media    MediaItemLister // optional; enables GET /libraries/:id/items
	detector IntroDetectorRunner
	logger   *slog.Logger
	audit    *audit.Logger        // optional; nil disables admin-action audit logging
	watchDB  LibraryWatchDB       // optional; per-item watch fields + GET /libraries/:id/random (WithWatchState)
	parentDB LibraryParentDB      // optional; parent_title on child rows of the listing (WithParentTitles)
	nfoSweep NFOCollectionSweeper // optional; catch-up import when NFO collections are turned on (WithNFOSweeper)
	// optional; re-enrich of the shows that follow the library's episode
	// order when it changes (WithEpisodeOrderReenrich)
	orderShows    LibraryOrderShowLister
	orderEnricher ItemEnricher
	// events answers which event folders a restricted viewer may see
	// (WithEventFolderVisibility); nil hides them all from such viewers.
	events EventFolderVisibilityDB
	// linked describes the server behind a linked library (WithLinked).
	linked func(ctx context.Context, libraryID uuid.UUID) *LinkedInfo
}

// WithEventFolderVisibility wires the check that hides, from a rating- or
// label-restricted viewer, the event folders on a home_video library's Events
// shelf that hold no clip they may watch (see visibleEventFolders).
func (h *LibraryHandler) WithEventFolderVisibility(db EventFolderVisibilityDB) *LibraryHandler {
	h.events = db
	return h
}

// LibraryOrderShowLister lists the shows of a library that follow its
// default episode order. Satisfied by *media.Service.
type LibraryOrderShowLister interface {
	ListShowsFollowingLibraryEpisodeOrder(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
}

// WithEpisodeOrderReenrich makes a change to a library's episode_order
// re-enrich, in the background, every show that follows it, so their
// episodes pick up titles and summaries in the new order.
func (h *LibraryHandler) WithEpisodeOrderReenrich(shows LibraryOrderShowLister, enricher ItemEnricher) *LibraryHandler {
	h.orderShows = shows
	h.orderEnricher = enricher
	return h
}

// reenrichForEpisodeOrder re-enriches the shows following a library's
// episode order, one at a time, detached from the request (it calls the
// metadata providers for every episode). Logs the outcome.
func (h *LibraryHandler) reenrichForEpisodeOrder(libraryID uuid.UUID) {
	if h.orderShows == nil || h.orderEnricher == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
		defer cancel()
		ids, err := h.orderShows.ListShowsFollowingLibraryEpisodeOrder(ctx, libraryID)
		if err != nil {
			h.logger.Warn("episode order: list library shows failed", "library_id", libraryID, "err", err)
			return
		}
		failed := 0
		for _, id := range ids {
			if ctx.Err() != nil {
				break
			}
			if err := h.orderEnricher.EnrichItem(ctx, id); err != nil {
				failed++
				h.logger.Warn("episode order: show re-enrich failed", "library_id", libraryID, "show_id", id, "err", err)
			}
		}
		h.logger.Info("episode order: library shows re-enriched", "library_id", libraryID,
			"shows", len(ids), "failed", failed)
	}()
}

// NFOCollectionSweeper imports a library's movie.nfo groupings as manual
// collections. Satisfied by *collections.NFOImporter.
type NFOCollectionSweeper interface {
	SweepLibrary(ctx context.Context, libraryID uuid.UUID) (string, error)
}

// WithNFOSweeper makes turning a library's nfo_collections setting on import
// its existing movies' NFO groupings straight away, in the background.
func (h *LibraryHandler) WithNFOSweeper(s NFOCollectionSweeper) *LibraryHandler {
	h.nfoSweep = s
	return h
}

// sweepNFOCollections runs the catch-up import detached from the request
// (it reads every movie.nfo in the library). Logs the outcome.
func (h *LibraryHandler) sweepNFOCollections(libraryID uuid.UUID) {
	if h.nfoSweep == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		defer cancel()
		summary, err := h.nfoSweep.SweepLibrary(ctx, libraryID)
		if err != nil {
			h.logger.Warn("nfo collections: library import failed", "library_id", libraryID, "err", err)
			return
		}
		h.logger.Info("nfo collections: library imported", "library_id", libraryID, "summary", summary)
	}()
}

// NewLibraryHandler creates a LibraryHandler.
func NewLibraryHandler(svc LibraryServiceIface, logger *slog.Logger) *LibraryHandler {
	return &LibraryHandler{svc: svc, logger: logger}
}

// WithMedia wires the optional media item lister.
func (h *LibraryHandler) WithMedia(m MediaItemLister) *LibraryHandler {
	h.media = m
	return h
}

// WithDetector wires the optional intro detector for the admin detect-now
// endpoint. When nil, the endpoint returns 501.
func (h *LibraryHandler) WithDetector(d IntroDetectorRunner) *LibraryHandler {
	h.detector = d
	return h
}

// WithAudit attaches an audit logger so admin actions on libraries
// (Create, Delete, Scan, DetectIntros) leave a forensic trail.
// Returns the handler for chaining.
func (h *LibraryHandler) WithAudit(a *audit.Logger) *LibraryHandler {
	h.audit = a
	return h
}

// WithLinked names the server a linked library comes from.
func (h *LibraryHandler) WithLinked(info func(ctx context.Context, libraryID uuid.UUID) *LinkedInfo) *LibraryHandler {
	h.linked = info
	return h
}

func (h *LibraryHandler) response(ctx context.Context, lib *library.Library, admin bool) LibraryResponse {
	out := toLibraryResponse(lib, admin)
	if lib.Linked() && h.linked != nil {
		out.Linked = h.linked(ctx, lib.ID)
	}
	return out
}

// List handles GET /api/v1/libraries.
func (h *LibraryHandler) List(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	libs, err := h.svc.ListForUser(r.Context(), claims.UserID, claims.IsAdmin)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list libraries", "err", err)
		respond.InternalError(w, r)
		return
	}
	out := make([]LibraryResponse, len(libs))
	for i := range libs {
		out[i] = h.response(r.Context(), &libs[i], claims.IsAdmin)
	}
	respond.List(w, r, out, int64(len(out)), "")
}

// Get handles GET /api/v1/libraries/:id.
func (h *LibraryHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	ok, err := h.svc.CanAccessLibrary(r.Context(), claims.UserID, id, claims.IsAdmin)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "check library access", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if !ok {
		respond.NotFound(w, r)
		return
	}

	lib, err := h.svc.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get library", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, h.response(r.Context(), lib, claims.IsAdmin))
}

// Create handles POST /api/v1/libraries.
func (h *LibraryHandler) Create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name              string   `json:"name"`
		Type              string   `json:"type"`
		ScanPaths         []string `json:"scan_paths"`
		Agent             string   `json:"agent"`
		Language          string   `json:"language"`
		IsPrivate         bool     `json:"is_private"`
		AutoGrantNewUsers bool     `json:"auto_grant_new_users"`
		// Omitted = per-type default (on for video libraries).
		TrickplayEnabled *bool `json:"trickplay_enabled"`
		// Omitted = "off".
		NFOCollections string `json:"nfo_collections"`
		// Omitted = "aired".
		EpisodeOrder string `json:"episode_order"`
		// Omitted = off.
		SaveNFO bool `json:"save_nfo"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if body.NFOCollections != "" && !library.ValidNFOCollections(body.NFOCollections) {
		respond.BadRequest(w, r, "nfo_collections must be off, sets or sets_and_tags")
		return
	}
	if body.EpisodeOrder != "" && !library.ValidEpisodeOrder(body.EpisodeOrder) {
		respond.BadRequest(w, r, "episode_order must be aired, dvd or absolute")
		return
	}

	if err := validateScanPaths(body.ScanPaths); err != nil {
		badRequestErr(w, r, err)
		return
	}

	if body.Agent == "" {
		body.Agent = "tmdb"
	}
	if body.Language == "" {
		body.Language = "en"
	}
	// New libraries scan daily and refresh metadata weekly; the scan
	// interval can be changed afterwards (PATCH scan_interval_minutes).
	const (
		defaultScanInterval            = 24 * time.Hour
		defaultMetadataRefreshInterval = 7 * 24 * time.Hour
	)

	// auto_grant_new_users only matters on private libraries — it's a
	// no-op on public ones (every user already sees them). Silently
	// drop the flag on public libraries so admin tooling can send the
	// pair without us writing meaningless rows.
	autoGrant := body.AutoGrantNewUsers && body.IsPrivate

	lib, err := h.svc.Create(r.Context(), library.CreateLibraryParams{
		Name:                    body.Name,
		Type:                    body.Type,
		Paths:                   body.ScanPaths,
		Agent:                   body.Agent,
		Lang:                    body.Language,
		ScanInterval:            defaultScanInterval,
		MetadataRefreshInterval: defaultMetadataRefreshInterval,
		IsPrivate:               body.IsPrivate,
		AutoGrantNewUsers:       autoGrant,
		TrickplayEnabled:        body.TrickplayEnabled,
		NFOCollections:          body.NFOCollections,
		EpisodeOrder:            body.EpisodeOrder,
		SaveNFO:                 body.SaveNFO,
	})
	if err != nil {
		var ve *library.ValidationError
		if errors.As(err, &ve) {
			respond.ValidationError(w, r, ve.Error())
			return
		}
		h.logger.ErrorContext(r.Context(), "create library", "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		var actor *uuid.UUID
		if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
			a := claims.UserID
			actor = &a
		}
		h.audit.Log(r.Context(), actor, audit.ActionLibraryCreate, lib.ID.String(),
			map[string]any{"name": lib.Name, "type": lib.Type}, audit.ClientIP(r))
	}
	// Create is admin-only at the router; admins always see scan_paths.
	respond.Created(w, r, toLibraryResponse(lib, true))
}

// Update handles PATCH /api/v1/libraries/:id.
//
// Real partial-update semantics: each field omitted from the body keeps
// its current value. Previously the handler treated empty-string Name /
// nil ScanPaths as "set to empty," which (a) didn't match the documented
// PATCH contract and (b) caused the underlying UpdateLibrary SQL to fail
// validation with an unhelpful 500 when callers sent only the field they
// wanted to change. The fix fetches the existing row first and falls back
// to its values for any field the client didn't send. Unknown fields are
// rejected (DisallowUnknownFields) so a typo like `is-private` returns a
// clear 400 instead of silently being ignored.
func (h *LibraryHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return
	}

	// Fetch existing first so we can merge partial updates into it.
	existing, err := h.svc.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get library for update", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	// All fields are pointers so we can distinguish "not sent" from
	// "sent as empty" — the latter is a meaningful clear for some
	// fields (e.g. clearing the agent), the former must preserve.
	var body struct {
		Name                *string   `json:"name,omitempty"`
		ScanPaths           *[]string `json:"scan_paths,omitempty"`
		Agent               *string   `json:"agent,omitempty"`
		Language            *string   `json:"language,omitempty"`
		ScanIntervalMinutes *int      `json:"scan_interval_minutes,omitempty"`
		IsPrivate           *bool     `json:"is_private,omitempty"`
		AutoGrantNewUsers   *bool     `json:"auto_grant_new_users,omitempty"`
		TrickplayEnabled    *bool     `json:"trickplay_enabled,omitempty"`
		NFOCollections      *string   `json:"nfo_collections,omitempty"`
		EpisodeOrder        *string   `json:"episode_order,omitempty"`
		SaveNFO             *bool     `json:"save_nfo,omitempty"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body: "+err.Error())
		return
	}
	if body.NFOCollections != nil && !library.ValidNFOCollections(*body.NFOCollections) {
		respond.BadRequest(w, r, "nfo_collections must be off, sets or sets_and_tags")
		return
	}
	if body.EpisodeOrder != nil && !library.ValidEpisodeOrder(*body.EpisodeOrder) {
		respond.BadRequest(w, r, "episode_order must be aired, dvd or absolute")
		return
	}

	// Resolve scan interval: minutes if provided, else keep the existing
	// one (Library.ScanInterval is a
	// nullable pointer; UpdateLibraryParams.ScanInterval is a plain
	// duration with zero meaning "no override," so deref carefully).
	var scanInterval time.Duration
	if existing.ScanInterval != nil {
		scanInterval = *existing.ScanInterval
	}
	if body.ScanIntervalMinutes != nil {
		scanInterval = time.Duration(*body.ScanIntervalMinutes) * time.Minute
	}

	var metadataInterval time.Duration
	if existing.MetadataRefreshInterval != nil {
		metadataInterval = *existing.MetadataRefreshInterval
	}

	name := existing.Name
	if body.Name != nil {
		// Empty name still rejected by the service layer downstream;
		// only short-circuit non-nil values onto the patch.
		name = *body.Name
	}
	paths := existing.Paths
	if body.ScanPaths != nil {
		// Same rules as Create — PATCH used to skip them entirely, so an
		// update could point a library at "/" or a path with "..". Only
		// validated when the paths actually change: the settings page always
		// resends them, and a library created before these rules must stay
		// editable (rename, schedule, privacy) without being forced to move.
		if !slices.Equal(*body.ScanPaths, existing.Paths) {
			if err := validateScanPaths(*body.ScanPaths); err != nil {
				badRequestErr(w, r, err)
				return
			}
		}
		paths = *body.ScanPaths
	}
	agent := existing.Agent
	if body.Agent != nil {
		agent = *body.Agent
	}
	lang := existing.Lang
	if body.Language != nil {
		lang = *body.Language
	}

	lib, err := h.svc.Update(r.Context(), library.UpdateLibraryParams{
		ID:                      id,
		Name:                    name,
		Paths:                   paths,
		Agent:                   agent,
		Lang:                    lang,
		ScanInterval:            scanInterval,
		MetadataRefreshInterval: metadataInterval,
		IsPrivate:               body.IsPrivate,
		AutoGrantNewUsers:       body.AutoGrantNewUsers,
		TrickplayEnabled:        body.TrickplayEnabled,
		NFOCollections:          body.NFOCollections,
		EpisodeOrder:            body.EpisodeOrder,
		SaveNFO:                 body.SaveNFO,
	})
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "update library", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if body.NFOCollections != nil && *body.NFOCollections != "off" {
		h.sweepNFOCollections(lib.ID)
	}
	// A new default episode order re-numbers every show that follows it.
	// Not in a linked library: its numbers are the other server's.
	if body.EpisodeOrder != nil && *body.EpisodeOrder != existing.EpisodeOrder && library.HasEpisodes(lib.Type) && !lib.Linked() {
		h.reenrichForEpisodeOrder(lib.ID)
	}
	// Update is admin-only at the router; admins always see scan_paths.
	respond.Success(w, r, h.response(r.Context(), lib, true))
}

// Delete handles DELETE /api/v1/libraries/:id.
func (h *LibraryHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return
	}

	if err := h.svc.Delete(r.Context(), id); err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "delete library", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		var actor *uuid.UUID
		if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
			a := claims.UserID
			actor = &a
		}
		h.audit.Log(r.Context(), actor, audit.ActionLibraryDelete, id.String(), nil, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// Refresh handles POST /api/v1/libraries/:id/scan — triggers an on-demand scan.
func (h *LibraryHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return
	}

	if err := h.svc.EnqueueScan(r.Context(), id); err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "enqueue scan", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		var actor *uuid.UUID
		if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
			a := claims.UserID
			actor = &a
		}
		h.audit.Log(r.Context(), actor, audit.ActionLibraryScan, id.String(), nil, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// DetectIntros handles POST /api/v1/libraries/:id/detect-intros. Admin only.
// Fires the detector over every season in the library on a background
// goroutine and returns 202 Accepted — detection can take many minutes.
func (h *LibraryHandler) DetectIntros(w http.ResponseWriter, r *http.Request) {
	if h.detector == nil {
		respond.Fail(w, r, http.StatusNotImplemented, "NOT_IMPLEMENTED", "error.library.introDetectorUnavailable", nil)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return
	}
	lib, err := h.svc.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get library for detect-intros", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if lib.Type != "show" && lib.Type != "anime" && lib.Type != "cartoons" {
		respond.BadRequestT(w, r, "error.library.introDetectionType", nil)
		return
	}
	detectCtx := context.WithoutCancel(r.Context())
	observability.SafeGo(h.logger, "libraries:detect-intros", func() {
		if err := h.detector.RedetectLibrary(detectCtx, id); err != nil {
			h.logger.Warn("admin detect-intros",
				"library_id", id, "err", err)
		}
	})
	respond.JSON(w, r, http.StatusAccepted, map[string]any{
		"data": map[string]string{"status": "detection_started"},
	})
}

// Items handles GET /api/v1/libraries/:id/items.
func (h *LibraryHandler) Items(w http.ResponseWriter, r *http.Request) {
	lq, ok := h.parseItemListQuery(w, r)
	if !ok {
		return
	}
	id, rootType, fp := lq.libraryID, lq.itemType, lq.fp

	page := respond.ParsePagination(r, 50, 200)
	limit, offset := page.Limit, page.Offset

	var items []media.Item
	var total int64
	var err error
	if lq.filtered() {
		items, err = h.media.ListItemsFiltered(r.Context(), id, rootType, limit, offset, fp)
		if err != nil {
			h.logger.ErrorContext(r.Context(), "list media items filtered", "library_id", id, "err", err)
			respond.InternalError(w, r)
			return
		}
		total, _ = h.media.CountItemsFiltered(r.Context(), id, rootType, fp)
	} else {
		items, err = h.media.ListItems(r.Context(), id, rootType, limit, offset)
		if err != nil {
			h.logger.ErrorContext(r.Context(), "list media items", "library_id", id, "err", err)
			respond.InternalError(w, r)
			return
		}
		total, _ = h.media.CountItems(r.Context(), id, rootType)
	}

	out := make([]MediaItemResponse, len(items))
	for i, item := range items {
		out[i] = MediaItemResponse{
			ID:            item.ID.String(),
			Title:         item.Title,
			Type:          item.Type,
			Year:          item.Year,
			Summary:       item.Summary,
			Rating:        item.Rating,
			DurationMS:    item.DurationMS,
			Genres:        item.Genres,
			PosterPath:    item.PosterPath,
			OriginalTitle: item.OriginalTitle,
			TakenAt:       item.OriginallyAvailableAt,
			CreatedAt:     item.CreatedAt,
			UpdatedAt:     item.UpdatedAt.UnixMilli(),
		}
		if item.ParentID != nil {
			s := item.ParentID.String()
			out[i].ParentID = &s
		}
	}
	h.attachWatchState(r.Context(), lq.userID, fp.MaxRatingRank, fp.Labels, items, out)
	h.attachParentTitles(r.Context(), fp.MaxRatingRank, fp.Labels, items, out)
	respond.List(w, r, out, total, "")
}

// itemListQuery is what a library listing request asks for: the library,
// the item type listed, and the filters and sort, with the caller's rating
// ceiling and label restriction applied. Items and ItemLetters share it so
// the jump index always describes the listing it sits beside.
type itemListQuery struct {
	libraryID uuid.UUID
	itemType  string
	fp        media.FilterParams
	userID    uuid.UUID
}

// filtered reports whether the listing goes through the filtered queries
// (ListItemsFiltered) rather than the plain title listing (ListItems).
// Items and ItemPosition both branch on it, so a position is always taken
// in the listing Items would page through.
func (lq itemListQuery) filtered() bool {
	fp := lq.fp
	return fp.Genre != nil || fp.YearMin != nil || fp.YearMax != nil || fp.RatingMin != nil || fp.MaxRatingRank != nil || fp.Labels.Active() || fp.Sort != "title" || !fp.SortAsc || fp.Watch != ""
}

// parseItemListQuery checks the caller may see the library and parses the
// listing's parameters. On false it has written the error response.
func (h *LibraryHandler) parseItemListQuery(w http.ResponseWriter, r *http.Request) (itemListQuery, bool) {
	if h.media == nil {
		respond.Fail(w, r, http.StatusNotImplemented, "NOT_IMPLEMENTED", "error.library.listingUnavailable", nil)
		return itemListQuery{}, false
	}

	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return itemListQuery{}, false
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return itemListQuery{}, false
	}
	ok, err := h.svc.CanAccessLibrary(r.Context(), claims.UserID, id, claims.IsAdmin)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "check library access", "id", id, "err", err)
		respond.InternalError(w, r)
		return itemListQuery{}, false
	}
	if !ok {
		respond.NotFound(w, r)
		return itemListQuery{}, false
	}

	lib, err := h.svc.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return itemListQuery{}, false
		}
		respond.ServerError(w, r, h.logger, err, "libraries: get library")
		return itemListQuery{}, false
	}

	// Parse filter/sort params.
	q := r.URL.Query()
	fp := parseItemFilterParams(q)
	if s := q.Get("sort"); s != "" {
		fp.Sort = s
	}
	if q.Get("sort_dir") == "desc" {
		fp.SortAsc = false
	} else if q.Get("sort_dir") == "asc" {
		fp.SortAsc = true
	} else if fp.Sort == "rating" || fp.Sort == "created_at" || fp.Sort == "year" || fp.Sort == "taken_at" {
		fp.SortAsc = false // default desc for rating/date/year/taken
	}
	// sort=artist orders by the parent item's title (the artist, for
	// albums and music videos listed via ?type=), ascending by default.
	// On a top-level listing every parent is NULL and it degrades to
	// year then title.

	// Inject content rating ceiling and label restriction from auth claims.
	if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
		if rk := contentrating.MaxRatingRank(claims.MaxContentRating); rk != nil {
			fp.MaxRatingRank = rk
		}
		fp.Labels = claims.LabelFilter()
	}

	// ?watch= narrows to the caller's watch state, in SQL, so the page, sort,
	// other filters and total stay consistent. Semantics: parseWatchFilter.
	watch, ok := parseWatchFilter(q.Get("watch"))
	if !ok {
		respond.BadRequest(w, r, watchFilterError)
		return itemListQuery{}, false
	}
	fp.Watch, fp.WatchUserID = watch, claims.UserID

	// `?type=` lets callers list a non-root item type within the library —
	// e.g. ?type=music_video on a music library returns the videos that
	// hang off artists, not the artists themselves. Each library type
	// defines its own allow-list to avoid leaking unrelated types via a
	// crafted query (e.g. asking for ?type=movie on a music library).
	rootType := rootItemType(lib.Type)
	if t := q.Get("type"); t != "" {
		if !validItemTypeForLibrary(lib.Type, t) {
			respond.BadRequest(w, r, "type "+t+" is not valid for "+lib.Type+" library")
			return itemListQuery{}, false
		}
		rootType = t
	}
	return itemListQuery{libraryID: id, itemType: rootType, fp: fp, userID: claims.UserID}, true
}

// ItemLetters handles GET /api/v1/libraries/:id/items/letters: the A-Z jump
// index of the listing GET /libraries/:id/items returns for the same
// parameters. Each entry is a letter ("#" for titles not starting with
// A-Z), how many items start with it, and the offset of the first one in
// the listing, for a client to load that page. Letters come in listing
// order. Only a title sort has one; any other sort returns an empty list.
func (h *LibraryHandler) ItemLetters(w http.ResponseWriter, r *http.Request) {
	lq, ok := h.parseItemListQuery(w, r)
	if !ok {
		return
	}
	out := []ItemLetterResponse{}
	if lq.fp.Sort != "title" {
		respond.Success(w, r, out)
		return
	}
	rows, err := h.media.ListItemLetters(r.Context(), lq.libraryID, lq.itemType, lq.fp)
	if err != nil {
		if respond.IsClientGone(err) {
			return
		}
		h.logger.ErrorContext(r.Context(), "list item letters", "library_id", lq.libraryID, "err", err)
		respond.InternalError(w, r)
		return
	}
	var total int64
	for _, row := range rows {
		total += row.Count
	}
	for _, row := range rows {
		off := row.FirstRow
		if !lq.fp.SortAsc {
			// Descending, the letter's last row in title order comes first.
			off = total - 1 - row.LastRow
		}
		out = append(out, ItemLetterResponse{Letter: row.Letter, Count: row.Count, Offset: off})
	}
	if !lq.fp.SortAsc {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	respond.Success(w, r, out)
}

// ItemLetterResponse is one entry of /libraries/{id}/items/letters.
type ItemLetterResponse struct {
	Letter string `json:"letter"`
	Count  int64  `json:"count"`
	Offset int64  `json:"offset"`
}

// ItemPosition handles GET /api/v1/libraries/:id/items/position?item_id=:
// where the item sits in the listing GET /libraries/:id/items returns for
// the same parameters — its 0-based row (offset) and the listing's total —
// for a client that opened an item from elsewhere (a hub row, search, a
// link) to load the page around it. 404 when the item is not in that
// listing: another library, filtered out, over the caller's rating ceiling
// or label restriction, deleted, or not the listed type.
func (h *LibraryHandler) ItemPosition(w http.ResponseWriter, r *http.Request) {
	lq, ok := h.parseItemListQuery(w, r)
	if !ok {
		return
	}
	itemID, err := uuid.Parse(r.URL.Query().Get("item_id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid item_id")
		return
	}
	var pos media.ListPosition
	if lq.filtered() {
		pos, err = h.media.ItemPositionFiltered(r.Context(), lq.libraryID, lq.itemType, itemID, lq.fp)
	} else {
		pos, err = h.media.ItemPosition(r.Context(), lq.libraryID, lq.itemType, itemID)
	}
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		if respond.IsClientGone(err) {
			return
		}
		h.logger.ErrorContext(r.Context(), "item list position", "library_id", lq.libraryID, "item_id", itemID, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, ItemPositionResponse{Offset: pos.Offset, Total: pos.Total})
}

// ItemPositionResponse is the body of /libraries/{id}/items/position.
type ItemPositionResponse struct {
	Offset int64 `json:"offset"`
	Total  int64 `json:"total"`
}

// facetTarget resolves the library and item type a facet listing (Genres,
// Years) counts over: the listing must be available, the caller must see the
// library, and `?type=` must name a level of it (see facetItemType). It
// writes the refusal itself.
func (h *LibraryHandler) facetTarget(w http.ResponseWriter, r *http.Request) (uuid.UUID, string, bool) {
	if h.media == nil {
		respond.Fail(w, r, http.StatusNotImplemented, "NOT_IMPLEMENTED", "error.library.listingUnavailable", nil)
		return uuid.Nil, "", false
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return uuid.Nil, "", false
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return uuid.Nil, "", false
	}
	ok, err := h.svc.CanAccessLibrary(r.Context(), claims.UserID, id, claims.IsAdmin)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "check library access", "id", id)
		return uuid.Nil, "", false
	}
	if !ok {
		respond.NotFound(w, r)
		return uuid.Nil, "", false
	}
	lib, err := h.svc.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, library.ErrNotFound) {
			respond.NotFound(w, r)
			return uuid.Nil, "", false
		}
		respond.ServerError(w, r, h.logger, err, "libraries: get library")
		return uuid.Nil, "", false
	}
	itemType, ok := facetItemType(lib.Type, r.URL.Query().Get("type"))
	if !ok {
		respond.BadRequest(w, r, "type "+r.URL.Query().Get("type")+" is not valid for "+lib.Type+" library")
		return uuid.Nil, "", false
	}
	return id, itemType, true
}

// Genres handles GET /api/v1/libraries/:id/genres. Counts the root item type
// unless `?type=` names another level (see facetItemType).
func (h *LibraryHandler) Genres(w http.ResponseWriter, r *http.Request) {
	id, itemType, ok := h.facetTarget(w, r)
	if !ok {
		return
	}
	// Apply the caller's ceiling to the facet counts — see the query comment.
	rows, err := h.media.ListGenresWithCounts(r.Context(), id, itemType,
		callerRatingRank(r), callerLabels(r))
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list genres", "library_id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	out := make([]GenreCountResponse, len(rows))
	for i, g := range rows {
		out[i] = GenreCountResponse{Name: g.Genre, Count: g.Count}
	}
	respond.Success(w, r, out)
}

// GenreCountResponse is one row of /libraries/{id}/genres.
type GenreCountResponse struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// EventCollectionResponse is one row of /libraries/{id}/event-collections.
type EventCollectionResponse struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	PosterPath *string `json:"poster_path,omitempty"`
}

// EventCollections handles GET /api/v1/libraries/{id}/event-collections.
// Returns the auto-created event_folder collections for a home_video
// library (the home-video scanner upserts one per non-root subfolder).
// Surface for the library page's "Events" shelf.
func (h *LibraryHandler) EventCollections(w http.ResponseWriter, r *http.Request) {
	if h.media == nil {
		respond.Fail(w, r, http.StatusNotImplemented, "NOT_IMPLEMENTED", "error.library.listingUnavailable", nil)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid library id")
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	ok, err := h.svc.CanAccessLibrary(r.Context(), claims.UserID, id, claims.IsAdmin)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "check library access", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if !ok {
		respond.NotFound(w, r)
		return
	}
	rows, err := h.media.ListEventCollectionsForLibrary(r.Context(), id)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list event collections", "library_id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	// A folder name can describe footage a restricted viewer is shown none
	// of (nil = unrestricted: every folder).
	visible, err := visibleEventFolders(r.Context(), h.events, claims, &id)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "visible event collections", "library_id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	out := make([]EventCollectionResponse, 0, len(rows))
	for _, c := range rows {
		if visible != nil {
			if _, ok := visible[c.ID]; !ok {
				continue
			}
		}
		out = append(out, EventCollectionResponse{
			ID:         c.ID.String(),
			Name:       c.Name,
			PosterPath: c.PosterPath,
		})
	}
	respond.Success(w, r, out)
}

// YearCountResponse is one row of /libraries/{id}/years.
type YearCountResponse struct {
	Year  int32 `json:"year"`
	Count int64 `json:"count"`
}

// Years handles GET /api/v1/libraries/:id/years. `?type=` as on Genres.
func (h *LibraryHandler) Years(w http.ResponseWriter, r *http.Request) {
	id, itemType, ok := h.facetTarget(w, r)
	if !ok {
		return
	}
	rows, err := h.media.ListYearsWithCounts(r.Context(), id, itemType,
		callerRatingRank(r), callerLabels(r))
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list years", "library_id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	out := make([]YearCountResponse, len(rows))
	for i, y := range rows {
		out[i] = YearCountResponse{Year: y.Year, Count: y.Count}
	}
	respond.Success(w, r, out)
}

func parseUUID(r *http.Request, param string) (uuid.UUID, error) {
	return uuid.Parse(chi.URLParam(r, param))
}

// rootItemType maps a library type to the DB item type used for top-level items.
// Music libraries store artists as top-level items; show libraries store shows.
func rootItemType(libraryType string) string {
	switch libraryType {
	case "music":
		return "artist"
	case "show", "anime", "cartoons":
		// Anime and cartoons libraries share the show → season → episode
		// shape with `show` libraries. The library type only flips which
		// metadata agent the enricher prefers (anime → AniList; show and
		// cartoons → TMDB), not the hierarchy.
		return "show"
	case "photo":
		return "photo"
	case "audiobook":
		// Audiobook libraries surface authors at the top level —
		// drilling in goes book_author → (book_series →) audiobook
		// → audiobook_chapter, mirroring the music artist → album
		// → track shape. Migration 00069 backfills authors from the
		// previous flat-grid rows.
		return "book_author"
	case "dvr":
		// Recordings are films and episodes without a show. For this
		// type media.Service lists both.
		return media.RecordingType
	default:
		return libraryType // "movie" → "movie"
	}
}

// validItemTypeForLibrary returns true when itemType is a known child of
// libraryType's hierarchy. Backs the `?type=` override on the items
// endpoint — admin/UI clients can ask for a specific child level (music
// videos within a music library, podcast episodes within a podcast
// library, etc.) without enumerating an unrelated type via a crafted
// query.
func validItemTypeForLibrary(libraryType, itemType string) bool {
	switch libraryType {
	case "music":
		switch itemType {
		case "artist", "album", "track", "music_video":
			return true
		}
	case "show", "anime", "cartoons":
		switch itemType {
		case "show", "season", "episode":
			return true
		}
	case "movie":
		return itemType == "movie"
	case "photo":
		return itemType == "photo"
	case "audiobook":
		// book_author / book_series are the hierarchy parents above
		// an audiobook — the library grid lists book_author at the
		// top level (rootItemType), drilling renders the children of
		// each. audiobook_chapter is the leaf under a multi-file book.
		// All four types must accept through this check so detail /
		// children fetches don't 404 on any node of the hierarchy.
		switch itemType {
		case "book_author", "book_series", "audiobook", "audiobook_chapter":
			return true
		}
	case "podcast":
		switch itemType {
		case "podcast", "podcast_episode":
			return true
		}
	case "home_video":
		return itemType == "home_video"
	case "book":
		return itemType == "book"
	case "dvr":
		return itemType == media.RecordingType
	}
	return false
}

// facetItemType resolves which item type a genre / year facet counts: the
// library's root type by default, or a `?type=` from the same per-library
// allow-list as the listing. Music needs it — genres and years live on album
// rows (read from the files' tags), while the root artist rows carry neither.
// ok is false for a type outside the allow-list.
func facetItemType(libraryType, requested string) (itemType string, ok bool) {
	if requested == "" {
		return rootItemType(libraryType), true
	}
	if !validItemTypeForLibrary(libraryType, requested) {
		return "", false
	}
	return requested, true
}

// callerRatingRank returns the caller's content-rating ceiling as a rank, or
// nil when unrestricted. Shared by the facet endpoints so their counts respect
// the same ceiling the item listings do.
func callerRatingRank(r *http.Request) *int {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || claims.MaxContentRating == "" {
		return nil
	}
	return contentrating.MaxRatingRank(claims.MaxContentRating)
}

// validateScanPaths enforces the rules every library scan path must meet, for
// both create and update: at least one path; each non-empty, absolute, free of
// ".." components, and not a filesystem root. A library rooted at "/" (or a
// drive root) would let the scanner index — and the file routes serve — the
// server's whole filesystem.
func validateScanPaths(paths []string) error {
	if len(paths) == 0 {
		return newUserError("error.library.scanPathRequired", nil)
	}
	for _, p := range paths {
		t := strings.TrimSpace(p)
		if t == "" {
			return newUserError("error.library.scanPathEmpty", nil)
		}
		for _, seg := range strings.FieldsFunc(t, isPathSeparator) {
			if seg == ".." {
				return newUserError("error.library.scanPathDotDot", nil)
			}
		}
		if !filepath.IsAbs(t) && !strings.HasPrefix(t, "/") {
			return newUserError("error.library.scanPathRelative", i18n.Params{"path": strconv.Quote(t)})
		}
		if isSystemRoot(filepath.Clean(t)) {
			return newUserError("error.library.scanPathRoot", i18n.Params{"path": strconv.Quote(t)})
		}
	}
	return nil
}

func isPathSeparator(r rune) bool { return r == '/' || r == '\\' }

// isSystemRoot reports whether clean is the root of the server's own system
// filesystem: "/" on POSIX, or the system drive's root (C:\) on Windows. A
// library there would let the scanner index — and the file routes serve — the
// whole OS. Other roots are legitimate libraries: a dedicated media drive
// (E:\) or a UNC share root (\\nas\Movies, with or without a trailing slash).
func isSystemRoot(clean string) bool {
	if clean == "/" || clean == `\` {
		return true
	}
	vol := filepath.VolumeName(clean)
	if vol == "" || strings.HasPrefix(vol, `\\`) || strings.HasPrefix(vol, "//") {
		return false
	}
	if clean != vol && clean != vol+string(filepath.Separator) {
		return false
	}
	sys := os.Getenv("SystemDrive")
	if sys == "" {
		sys = "C:"
	}
	return strings.EqualFold(vol, sys)
}
