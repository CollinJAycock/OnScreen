package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
)

// CollectionDB defines the DB operations the collections handler needs.
type CollectionDB interface {
	ListCollections(ctx context.Context, userID pgtype.UUID) ([]gen.Collection, error)
	GetCollection(ctx context.Context, id uuid.UUID) (gen.Collection, error)
	CreateCollection(ctx context.Context, arg gen.CreateCollectionParams) (gen.Collection, error)
	UpdateCollection(ctx context.Context, arg gen.UpdateCollectionParams) (gen.Collection, error)
	DeleteCollection(ctx context.Context, id uuid.UUID) error
	ListCollectionItems(ctx context.Context, arg gen.ListCollectionItemsParams) ([]gen.ListCollectionItemsRow, error)
	CountCollectionItems(ctx context.Context, arg gen.CountCollectionItemsParams) (int64, error)
	AddCollectionItem(ctx context.Context, arg gen.AddCollectionItemParams) (gen.CollectionItem, error)
	GetMediaItem(ctx context.Context, id uuid.UUID) (gen.GetMediaItemRow, error)
	RemoveCollectionItem(ctx context.Context, arg gen.RemoveCollectionItemParams) error
	ListAutoGenreCollections(ctx context.Context) ([]gen.Collection, error)
	ListItemsByGenre(ctx context.Context, arg gen.ListItemsByGenreParams) ([]gen.ListItemsByGenreRow, error)
	CountItemsByGenre(ctx context.Context, arg gen.CountItemsByGenreParams) (int64, error)
	ListDistinctGenres(ctx context.Context, libraryID uuid.UUID) ([]string, error)
	EventFolderVisibilityDB
}

// collectionTypeEventFolder is the home_video scanner's per-folder collection
// (named verbatim after the folder; server-owned, library-scoped).
const collectionTypeEventFolder = "event_folder"

// EventFolderVisibilityDB answers which event-folder collections a rating- or
// label-restricted viewer may see. Satisfied by *gen.Queries.
type EventFolderVisibilityDB interface {
	ListVisibleEventCollectionIDs(ctx context.Context, arg gen.ListVisibleEventCollectionIDsParams) ([]uuid.UUID, error)
}

// visibleEventFolders returns the event folders (in libraryID, or every
// library when nil) with a clip claims may see under their rating ceiling and
// label restriction. nil means the caller is unrestricted and sees every
// folder of a library they're granted. A folder's name can describe footage
// the viewer is shown none of, so it is hidden from them like a manual
// collection with no visible member. A nil db fails closed (empty set).
func visibleEventFolders(ctx context.Context, db EventFolderVisibilityDB, claims *auth.Claims, libraryID *uuid.UUID) (map[uuid.UUID]struct{}, error) {
	if !viewerRestricted(claims) {
		return nil, nil
	}
	out := map[uuid.UUID]struct{}{}
	if db == nil {
		return out, nil
	}
	labels := claims.LabelFilter()
	arg := gen.ListVisibleEventCollectionIDsParams{
		MaxRatingRank: maxRatingRankFromClaims(claims.MaxContentRating),
		BlockedLabels: labels.BlockedArg(),
		AllowedLabels: labels.AllowedArg(),
	}
	if libraryID != nil {
		arg.LibraryID = pgtype.UUID{Bytes: *libraryID, Valid: true}
	}
	ids, err := db.ListVisibleEventCollectionIDs(ctx, arg)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out, nil
}

// CollectionHandler handles /api/v1/collections.
type CollectionHandler struct {
	db     CollectionDB
	access LibraryAccessChecker
	logger *slog.Logger
	// franchise / franchiseReqs power the TMDB franchise additions
	// (collections_franchise.go). Optional; wired via WithFranchise.
	franchise     CollectionFranchiseDB
	franchiseReqs FranchiseRequestLookup
	// manual powers admin-curated collections (collections_manual.go).
	// Optional; wired via WithManual, with smart (may be nil).
	manual CollectionManualDB
	smart  SmartRefresher
}

// NewCollectionHandler creates a CollectionHandler.
func NewCollectionHandler(db CollectionDB, logger *slog.Logger) *CollectionHandler {
	return &CollectionHandler{db: db, logger: logger}
}

// WithLibraryAccess enables per-user library filtering on collection items.
func (h *CollectionHandler) WithLibraryAccess(a LibraryAccessChecker) *CollectionHandler {
	h.access = a
	return h
}

// LibraryAccessWired reports whether the library-ACL checker is wired (a nil
// checker fails open; see api.Handlers.ValidateLibraryAccess).
func (h *CollectionHandler) LibraryAccessWired() bool { return h.access != nil }

type collectionResponse struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description *string `json:"description,omitempty"`
	Type        string  `json:"type"`
	Genre       *string `json:"genre,omitempty"`
	PosterPath  *string `json:"poster_path,omitempty"`
	CreatedAt   string  `json:"created_at"`

	// Franchise collections only (type "franchise"; all additive).
	// PosterURL/BackdropURL are TMDB collection art; Parts is set on the
	// detail endpoint (GET /collections/{id}) — every film of the TMDB
	// collection the caller may see, owned or not.
	TMDBCollectionID *int32                  `json:"tmdb_collection_id,omitempty"`
	PosterURL        *string                 `json:"poster_url,omitempty"`
	BackdropURL      *string                 `json:"backdrop_url,omitempty"`
	Parts            []franchisePartResponse `json:"parts,omitempty"`

	// Manual collections only (type "manual"; all additive). ItemOrder is
	// how the items listing orders members (custom | release | title);
	// PosterItemID the member whose poster is the cover (absent = the first
	// member's); ItemCount how many members the caller can see. PosterPath
	// carries the cover, chosen from members the caller can see.
	ItemOrder    string  `json:"item_order,omitempty"`
	PosterItemID *string `json:"poster_item_id,omitempty"`
	ItemCount    *int64  `json:"item_count,omitempty"`
	// Phase 2 (all additive, manual collections only). Promoted: an admin
	// put it on the home screen. Rules: a smart collection's definition
	// (its members follow them). PosterVersion: set when an admin uploaded
	// a cover, served at /collections/{id}/poster?v=<PosterVersion>; it
	// wins over PosterPath. Source: "nfo" for a collection imported from
	// movie.nfo files.
	Promoted      bool            `json:"promoted,omitempty"`
	Rules         json.RawMessage `json:"rules,omitempty"`
	PosterVersion *int64          `json:"poster_version,omitempty"`
	Source        *string         `json:"source,omitempty"`
}

func toCollectionResponse(c gen.Collection) collectionResponse {
	out := collectionResponse{
		ID:               c.ID.String(),
		Name:             c.Name,
		Description:      c.Description,
		Type:             c.Type,
		Genre:            c.Genre,
		PosterPath:       c.PosterPath,
		CreatedAt:        c.CreatedAt.Time.Format(time.RFC3339),
		TMDBCollectionID: c.TmdbCollectionID,
	}
	if c.Type == collectionTypeManual {
		out.ItemOrder = c.ItemOrder
		if c.PosterItemID.Valid {
			s := uuid.UUID(c.PosterItemID.Bytes).String()
			out.PosterItemID = &s
		}
		out.Promoted = c.Promoted
		if isSmart(c) {
			out.Rules = json.RawMessage(c.Rules)
		}
		out.Source = c.Source
	}
	return out
}

type collectionItemResponse struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Type       string   `json:"type"`
	Year       *int32   `json:"year,omitempty"`
	Rating     *float64 `json:"rating,omitempty"`
	PosterPath *string  `json:"poster_path,omitempty"`
	DurationMS *int64   `json:"duration_ms,omitempty"`
	Position   int32    `json:"position"`
	UpdatedAt  int64    `json:"updated_at"` // the poster's version (see HubItem)
}

// List handles GET /api/v1/collections.
func (h *CollectionHandler) List(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	userPG := pgtype.UUID{Bytes: [16]byte(claims.UserID), Valid: true}

	cols, err := h.db.ListCollections(r.Context(), userPG)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list collections", "err", err)
		respond.InternalError(w, r)
		return
	}

	// Library ACL. The query returns `user_id IS NULL OR user_id = $1`, and the
	// NULL branch was written for auto_genre rows, which are server-wide and
	// harmless. But event_folder rows are ALSO NULL-owned and they are
	// library-scoped: the scanner creates one per top-level directory in a
	// home_video library, named with the verbatim on-disk folder name. Serving
	// them unfiltered handed every authenticated user the folder taxonomy of
	// every private home-video library on the server — names people choose for
	// footage, which frequently describe it directly. The items endpoint for
	// the same rows has always gated on this; the list did not.
	var allowed map[uuid.UUID]struct{}
	if h.access != nil {
		if claims == nil {
			respond.Unauthorized(w, r)
			return
		}
		var aerr error
		allowed, aerr = h.access.AllowedLibraryIDs(r.Context(), claims.UserID, claims.IsAdmin)
		if aerr != nil {
			h.logger.ErrorContext(r.Context(), "collections: allowed libraries", "err", aerr)
			respond.InternalError(w, r)
			return
		}
	}

	// Franchise collections are opt-in: the Android TV / phone home screens
	// build a row from EVERY collection this returns, so the (potentially
	// hundreds of) TMDB franchises would flood them with placeholder-art
	// tiles. Callers that render franchises ask for them with
	// ?include=franchise; GET /libraries/{id}/collections is unaffected.
	includeFranchise := queryIncludes(r, collectionTypeFranchise)

	// Event folders a rating- or label-restricted caller sees no clip of
	// (nil = unrestricted): queried only when the list holds one.
	var events map[uuid.UUID]struct{}
	for _, c := range cols {
		if c.Type == collectionTypeEventFolder {
			var everr error
			if events, everr = visibleEventFolders(r.Context(), h.db, claims, nil); everr != nil {
				h.logger.ErrorContext(r.Context(), "collections: visible event folders", "err", everr)
				respond.InternalError(w, r)
				return
			}
			break
		}
	}

	out := make([]collectionResponse, 0, len(cols))
	for _, c := range cols {
		if c.Type == collectionTypeFranchise && !includeFranchise {
			continue
		}
		// allowed == nil means admin (or no ACL wired) → no filtering.
		// A collection with no library_id is server-wide (auto_genre).
		if allowed != nil && c.LibraryID.Valid {
			if _, ok := allowed[uuid.UUID(c.LibraryID.Bytes)]; !ok {
				continue
			}
		}
		if c.Type == collectionTypeEventFolder && events != nil {
			if _, ok := events[c.ID]; !ok {
				continue
			}
		}
		out = append(out, toCollectionResponse(c))
	}
	out, ok := h.decorateFranchiseList(w, r, out)
	if !ok {
		return
	}
	out, ok = h.decorateManualList(w, r, out)
	if !ok {
		return
	}
	respond.Success(w, r, out)
}

// queryIncludes reports whether the ?include= list (comma-separated, and/or
// repeated) names want.
func queryIncludes(r *http.Request, want string) bool {
	for _, v := range r.URL.Query()["include"] {
		for _, part := range strings.Split(v, ",") {
			if strings.TrimSpace(part) == want {
				return true
			}
		}
	}
	return false
}

// Get handles GET /api/v1/collections/{id}.
func (h *CollectionHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid collection id")
		return
	}
	col, err := h.db.GetCollection(r.Context(), id)
	if err != nil {
		respond.NotFoundOrServerError(w, r, h.logger, err, "collections: get collection")
		return
	}
	if !h.requireOwnerOrAdmin(w, r, col) {
		return
	}
	resp := toCollectionResponse(col)
	if col.Type == collectionTypeFranchise && !h.franchiseDetail(w, r, col, &resp) {
		return
	}
	if col.Type == collectionTypeManual && !h.manualDetail(w, r, col, &resp) {
		return
	}
	respond.Success(w, r, resp)
}

// requireOwnerOrAdmin returns true when the caller may mutate or read the
// given collection. Auto-generated collections (e.g. type=auto_genre) have
// no UserID and are treated as server-owned: any authenticated user may
// read them, but only admins may mutate. Per-user collections are gated to
// their owner, with admins permitted as a service-level override. On a
// denial, this writes the response (404 to avoid existence leaks) and
// returns false.
func (h *CollectionHandler) requireOwnerOrAdmin(w http.ResponseWriter, r *http.Request, col gen.Collection) bool {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return false
	}
	if claims.IsAdmin {
		return true
	}
	if !col.UserID.Valid {
		// Server-owned (auto-genre etc.) — non-admins may read but not mutate.
		// The mutating handlers wrap this helper so getting here from one of
		// them already implies admin via the IsAdmin branch above; for Get/
		// Items the read is allowed — but only when the caller can see the
		// library a library-scoped collection (e.g. an event folder) belongs
		// to. List already filters these; fetching one by id skipped the ACL
		// and exposed private libraries' collection names.
		if col.LibraryID.Valid && h.access != nil {
			ok, err := h.access.CanAccessLibrary(r.Context(), claims.UserID, uuid.UUID(col.LibraryID.Bytes), claims.IsAdmin)
			if err != nil {
				respond.ServerError(w, r, h.logger, err, "collections: library access")
				return false
			}
			if !ok {
				respond.NotFound(w, r)
				return false
			}
		}
		// An event folder's name can describe footage a restricted viewer
		// is shown none of: 404 unless they can see a clip in it.
		if col.Type == collectionTypeEventFolder && col.LibraryID.Valid && viewerRestricted(claims) {
			lib := uuid.UUID(col.LibraryID.Bytes)
			events, err := visibleEventFolders(r.Context(), h.db, claims, &lib)
			if err != nil {
				respond.ServerError(w, r, h.logger, err, "collections: event folder visibility")
				return false
			}
			if _, ok := events[col.ID]; !ok {
				respond.NotFound(w, r)
				return false
			}
		}
		return true
	}
	if uuid.UUID(col.UserID.Bytes) != claims.UserID {
		respond.NotFound(w, r)
		return false
	}
	return true
}

// requireOwnerOrAdminMutate is the mutate-only variant: it additionally
// rejects auto-generated (server-owned) collections for non-admin callers.
func (h *CollectionHandler) requireOwnerOrAdminMutate(w http.ResponseWriter, r *http.Request, col gen.Collection) bool {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return false
	}
	if claims.IsAdmin {
		return true
	}
	if !col.UserID.Valid || uuid.UUID(col.UserID.Bytes) != claims.UserID {
		respond.NotFound(w, r)
		return false
	}
	return true
}

// Create handles POST /api/v1/collections. Without a type it creates the
// caller's own private playlist, as it always has. type "manual" creates a
// shared, admin-curated collection (admins only).
func (h *CollectionHandler) Create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name        string  `json:"name"`
		Description *string `json:"description"`
		Type        string  `json:"type"`
		// Manual collections only.
		ItemOrder string          `json:"item_order"`
		Promoted  *bool           `json:"promoted"`
		Rules     json.RawMessage `json:"rules"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		respond.BadRequestT(w, r, "error.common.nameRequired", nil)
		return
	}
	switch body.Type {
	case collectionTypeManual:
		h.createManual(w, r, strings.TrimSpace(body.Name), body.Description, manualSettings{
			ItemOrder: &body.ItemOrder,
			Promoted:  body.Promoted,
			Rules:     body.Rules,
		})
		return
	case "", "playlist":
	default:
		respond.BadRequest(w, r, "type must be manual or playlist")
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	userPG := pgtype.UUID{Bytes: [16]byte(claims.UserID), Valid: true}

	col, err := h.db.CreateCollection(r.Context(), gen.CreateCollectionParams{
		UserID:      userPG,
		Name:        body.Name,
		Description: body.Description,
		Type:        "playlist",
	})
	if err != nil {
		h.logger.ErrorContext(r.Context(), "create collection", "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.Created(w, r, toCollectionResponse(col))
}

// Update handles PATCH /api/v1/collections/{id}.
func (h *CollectionHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid collection id")
		return
	}
	existing, err := h.db.GetCollection(r.Context(), id)
	if err != nil {
		respond.NotFoundOrServerError(w, r, h.logger, err, "collections: get collection")
		return
	}
	if !h.requireOwnerOrAdminMutate(w, r, existing) || rejectManagedMutation(w, r, existing) {
		return
	}
	// Absent (or, for name, empty) fields keep their value: a PATCH that only
	// changes a manual collection's order mustn't blank its name.
	var body struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		manualSettings
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid body")
		return
	}
	if !h.updateManualSettings(w, r, existing, body.manualSettings) {
		return
	}
	name := existing.Name
	if body.Name != nil && strings.TrimSpace(*body.Name) != "" {
		name = strings.TrimSpace(*body.Name)
	}
	description := existing.Description
	if body.Description != nil {
		description = body.Description
	}
	col, err := h.db.UpdateCollection(r.Context(), gen.UpdateCollectionParams{
		ID:          id,
		Name:        name,
		Description: description,
	})
	if err != nil {
		respond.NotFoundOrServerError(w, r, h.logger, err, "collections: update collection")
		return
	}
	resp := toCollectionResponse(col)
	if col.Type == collectionTypeManual && !h.manualDetail(w, r, col, &resp) {
		return
	}
	respond.Success(w, r, resp)
}

// Delete handles DELETE /api/v1/collections/{id}.
func (h *CollectionHandler) Delete(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid collection id")
		return
	}
	existing, err := h.db.GetCollection(r.Context(), id)
	if err != nil {
		respond.NotFoundOrServerError(w, r, h.logger, err, "collections: get collection")
		return
	}
	if !h.requireOwnerOrAdminMutate(w, r, existing) || rejectManagedMutation(w, r, existing) {
		return
	}
	if err := h.db.DeleteCollection(r.Context(), id); err != nil {
		respond.NotFound(w, r)
		return
	}
	respond.NoContent(w)
}

// collectionItemsPageDefault caps how many items one static playlist/collection
// listing returns. Generous enough to return any realistically hand-curated list
// whole (one INSERT per item, human-paced), while bounding the unbounded read the
// complexity audit flagged. Clients can page with ?limit/?offset. Shared by the
// collection and playlist Items handlers.
const collectionItemsPageDefault = 5000

// Items handles GET /api/v1/collections/{id}/items.
func (h *CollectionHandler) Items(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid collection id")
		return
	}

	col, err := h.db.GetCollection(r.Context(), id)
	if err != nil {
		respond.NotFoundOrServerError(w, r, h.logger, err, "collections: get collection")
		return
	}
	if !h.requireOwnerOrAdmin(w, r, col) {
		return
	}

	// Pre-compute allowed library set. Nil means admin → no filtering.
	var allowed map[uuid.UUID]struct{}
	claims := middleware.ClaimsFromContext(r.Context())
	if h.access != nil {
		if claims == nil {
			respond.Unauthorized(w, r)
			return
		}
		var aerr error
		allowed, aerr = h.access.AllowedLibraryIDs(r.Context(), claims.UserID, claims.IsAdmin)
		if aerr != nil {
			h.logger.ErrorContext(r.Context(), "collections: allowed libraries", "err", aerr)
			respond.InternalError(w, r)
			return
		}
	}
	libAllowed := func(lid uuid.UUID) bool {
		if allowed == nil {
			return true
		}
		_, ok := allowed[lid]
		return ok
	}
	// Explicit slice form for SQL ACL filtering. nil = admin (no filter); a
	// non-nil (possibly empty) slice restricts to the granted set so the SQL
	// count and the paged rows agree for a restricted user.
	var allowedLibIDs []uuid.UUID
	if allowed != nil {
		allowedLibIDs = make([]uuid.UUID, 0, len(allowed))
		for id := range allowed {
			allowedLibIDs = append(allowedLibIDs, id)
		}
	}

	// Auto-genre collections query media_items directly.
	if col.Type == "auto_genre" && col.Genre != nil {
		page := respond.ParsePagination(r, 50, 200)
		// Inject the caller's content-rating ceiling so kid profiles
		// don't see R-rated thrillers in the "Action" auto-row.
		var maxRank *int32
		if claims != nil {
			maxRank = maxRatingRankFromClaims(claims.MaxContentRating)
		}
		rows, err := h.db.ListItemsByGenre(r.Context(), gen.ListItemsByGenreParams{
			Genre:         *col.Genre,
			Lim:           page.Limit,
			Off:           page.Offset,
			MaxRatingRank: maxRank,
			BlockedLabels: ctxLabels(r.Context()).BlockedArg(),
			AllowedLabels: ctxLabels(r.Context()).AllowedArg(),
			LibraryIds:    allowedLibIDs,
		})
		if err != nil {
			h.logger.ErrorContext(r.Context(), "list items by genre", "genre", *col.Genre, "err", err)
			respond.InternalError(w, r)
			return
		}
		// Library-filtered count so meta.total matches the paged rows for a
		// restricted user (the SQL now applies the same ACL the rows do).
		total, _ := h.db.CountItemsByGenre(r.Context(), gen.CountItemsByGenreParams{
			Genre:         *col.Genre,
			MaxRatingRank: maxRank,
			BlockedLabels: ctxLabels(r.Context()).BlockedArg(),
			AllowedLabels: ctxLabels(r.Context()).AllowedArg(),
			LibraryIds:    allowedLibIDs,
		})
		out := make([]collectionItemResponse, 0, len(rows))
		for _, row := range rows {
			if !libAllowed(row.LibraryID) {
				continue
			}
			var rating *float64
			if f8, err := row.Rating.Float64Value(); err == nil && f8.Valid {
				rating = &f8.Float64
			}
			out = append(out, collectionItemResponse{
				ID:         row.ID.String(),
				Title:      row.Title,
				Type:       row.Type,
				Year:       row.Year,
				Rating:     rating,
				PosterPath: row.PosterPath,
				DurationMS: row.DurationMs,
				UpdatedAt:  timestamptzToMilli(row.UpdatedAt),
			})
		}
		respond.List(w, r, out, total, "")
		return
	}

	// Playlist — read from collection_items join. Inject the caller's
	// content-rating ceiling so kid profiles don't see R-rated items
	// in a playlist their parent built.
	var collMaxRank *int32
	if claims != nil {
		collMaxRank = maxRatingRankFromClaims(claims.MaxContentRating)
	}
	// A manual collection lists in its chosen order; everything else by the
	// stored positions.
	var itemOrder string
	if col.Type == collectionTypeManual {
		itemOrder = col.ItemOrder
	}
	rows, err := h.db.ListCollectionItems(r.Context(), gen.ListCollectionItemsParams{
		CollectionID:  id,
		MaxRatingRank: collMaxRank,
		BlockedLabels: ctxLabels(r.Context()).BlockedArg(),
		AllowedLabels: ctxLabels(r.Context()).AllowedArg(),
		Lim:           respond.ParseLimit(r, collectionItemsPageDefault, collectionItemsPageDefault),
		Off:           parseInt32(r.URL.Query().Get("offset"), 0),
		ItemOrder:     itemOrder,
	})
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list collection items", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	out := make([]collectionItemResponse, 0, len(rows))
	for _, row := range rows {
		if !libAllowed(row.LibraryID) {
			continue
		}
		var rating *float64
		if f8, err := row.Rating.Float64Value(); err == nil && f8.Valid {
			rating = &f8.Float64
		}
		out = append(out, collectionItemResponse{
			ID:         row.ID.String(),
			Title:      row.Title,
			Type:       row.Type,
			Year:       row.Year,
			Rating:     rating,
			PosterPath: row.PosterPath,
			DurationMS: row.DurationMs,
			UpdatedAt:  timestamptzToMilli(row.UpdatedAt),
			Position:   row.Position,
		})
	}
	// Same ACL the rows above are filtered by, or meta.total reports the size
	// of a collection the caller cannot see into — which for an event_folder
	// collection is the clip count of a private library's folder.
	total, _ := h.db.CountCollectionItems(r.Context(), gen.CountCollectionItemsParams{
		CollectionID:  id,
		MaxRatingRank: collMaxRank,
		BlockedLabels: ctxLabels(r.Context()).BlockedArg(),
		AllowedLabels: ctxLabels(r.Context()).AllowedArg(),
		LibraryIds:    allowedLibIDs,
	})
	respond.List(w, r, out, total, "")
}

// AddItem handles POST /api/v1/collections/{id}/items.
func (h *CollectionHandler) AddItem(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid collection id")
		return
	}
	col, err := h.db.GetCollection(r.Context(), id)
	if err != nil {
		respond.NotFoundOrServerError(w, r, h.logger, err, "collections: get collection")
		return
	}
	if !h.requireOwnerOrAdminMutate(w, r, col) || rejectManagedMutation(w, r, col) {
		return
	}
	var body struct {
		MediaItemID string `json:"media_item_id"`
		// Manual collections also take a batch.
		MediaItemIDs []string `json:"media_item_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid body")
		return
	}
	if col.Type == collectionTypeManual {
		if rejectSmartMembership(w, r, col) {
			return
		}
		raw := body.MediaItemIDs
		if body.MediaItemID != "" {
			raw = append([]string{body.MediaItemID}, raw...)
		}
		ids, ok := parseUniqueIDs(w, r, raw, "media_item_ids")
		if !ok {
			return
		}
		h.addManualItems(w, r, id, ids)
		return
	}
	itemID, err := uuid.Parse(body.MediaItemID)
	if err != nil {
		respond.BadRequest(w, r, "invalid media_item_id")
		return
	}
	mi, err := h.db.GetMediaItem(r.Context(), itemID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "collection add: get media item", "err", err)
		respond.InternalError(w, r)
		return
	}
	if !itemAddAllowed(w, r, h.access, h.logger, mi) {
		return
	}
	// ON CONFLICT DO NOTHING ... RETURNING: an item already in the
	// collection comes back as no row, and adding it again is a no-op.
	_, err = h.db.AddCollectionItem(r.Context(), gen.AddCollectionItemParams{
		CollectionID: id,
		MediaItemID:  itemID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		h.logger.ErrorContext(r.Context(), "add collection item", "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.NoContent(w)
}

// RemoveItem handles DELETE /api/v1/collections/{id}/items/{itemId}.
func (h *CollectionHandler) RemoveItem(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid collection id")
		return
	}
	col, err := h.db.GetCollection(r.Context(), id)
	if err != nil {
		respond.NotFoundOrServerError(w, r, h.logger, err, "collections: get collection")
		return
	}
	if !h.requireOwnerOrAdminMutate(w, r, col) || rejectManagedMutation(w, r, col) || rejectSmartMembership(w, r, col) {
		return
	}
	itemID, err := uuid.Parse(chi.URLParam(r, "itemId"))
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	if err := h.db.RemoveCollectionItem(r.Context(), gen.RemoveCollectionItemParams{
		CollectionID: id,
		MediaItemID:  itemID,
	}); err != nil {
		respond.NotFound(w, r)
		return
	}
	respond.NoContent(w)
}

// itemAddAllowed enforces the per-library ACL and the caller's content-rating
// ceiling on the item being written into a user-owned list.
//
// The read paths already filter these lists, but the WRITE paths did not check
// the target item at all — so a restricted profile could add an item from a
// library it cannot see (or one above its ceiling) to its own collection,
// playlist or photo album and then read the title, poster and metadata back out
// of its own list. Favorites gained this check; its three siblings did not, and
// that divergence is the defect.
//
// Fails closed with 404 (never 403) so this cannot be used as an existence
// oracle for restricted content — matching the Favorites posture.
func itemAddAllowed(
	w http.ResponseWriter, r *http.Request,
	access LibraryAccessChecker, logger *slog.Logger,
	item gen.GetMediaItemRow,
) bool {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return false
	}
	if !libraryVisible(w, r, claims, access, logger, item.LibraryID) {
		return false
	}
	// itemPermitted (contentrating.IsAllowed plus the label restriction), not
	// an open-coded rank comparison: it ranks an absent rating as 4 rather
	// than treating it as unrestricted, so an unrated item is gated the same
	// way here as on the streaming path. Enforcing it differently in one place
	// is how a title becomes addable-but-unplayable.
	cr := ""
	if item.ContentRating != nil {
		cr = *item.ContentRating
	}
	if !itemPermitted(r.Context(), claims, item.ID, cr) {
		respond.NotFound(w, r)
		return false
	}
	return true
}
