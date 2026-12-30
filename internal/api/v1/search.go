package v1

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
)

// SearchDB defines the database queries the search handler needs.
type SearchDB interface {
	SearchMediaItems(ctx context.Context, arg gen.SearchMediaItemsParams) ([]gen.SearchMediaItemsRow, error)
	SearchMediaItemsGlobal(ctx context.Context, arg gen.SearchMediaItemsGlobalParams) ([]gen.SearchMediaItemsGlobalRow, error)
}

// SearchHandler serves media search results.
type SearchHandler struct {
	db     SearchDB
	access LibraryAccessChecker
	epDB   EpisodePosterDB
	logger *slog.Logger
}

// NewSearchHandler creates a SearchHandler.
func NewSearchHandler(db SearchDB, logger *slog.Logger) *SearchHandler {
	return &SearchHandler{db: db, logger: logger}
}

// WithLibraryAccess enables per-user library filtering on search results.
func (h *SearchHandler) WithLibraryAccess(a LibraryAccessChecker) *SearchHandler {
	h.access = a
	return h
}

// LibraryAccessWired reports whether the library-ACL checker is wired (a nil
// checker fails open; see api.Handlers.ValidateLibraryAccess).
func (h *SearchHandler) LibraryAccessWired() bool { return h.access != nil }

// WithEpisodePoster wires the episode → show poster substitution.
// Honours the per-user episode_use_show_poster preference.
func (h *SearchHandler) WithEpisodePoster(db EpisodePosterDB) *SearchHandler {
	h.epDB = db
	return h
}

// SearchResult is a compact result for search display.
type SearchResult struct {
	ID         string  `json:"id"`
	LibraryID  string  `json:"library_id"`
	Title      string  `json:"title"`
	Type       string  `json:"type"`
	Year       *int    `json:"year,omitempty"`
	PosterPath *string `json:"poster_path,omitempty"`
	ThumbPath  *string `json:"thumb_path,omitempty"`
	UpdatedAt  int64   `json:"updated_at"` // the pictures' version (see HubItem)
}

// allowedLibraryList turns an AllowedLibraryIDs set into the slice form a
// `library_ids` query argument takes: nil stays nil (admin — no filter), a
// non-nil set becomes a non-nil slice, empty when the caller has no grants.
func allowedLibraryList(allowed map[uuid.UUID]struct{}) []uuid.UUID {
	if allowed == nil {
		return nil
	}
	out := make([]uuid.UUID, 0, len(allowed))
	for id := range allowed {
		out = append(out, id)
	}
	return out
}

// maxSearchQueryLen caps the `q` parameter at the typical UI length.
// Postgres `websearch_to_tsquery` is robust against syntax abuse, but a
// 50 KB query string still has to be parsed and tokenized per request,
// and there's no realistic UI that types more than a movie/show title.
// 256 covers the longest titles + a reasonable margin for hand-typed
// searches; longer payloads are rejected as 400 with a clear message
// rather than silently truncated.
const maxSearchQueryLen = 256

// Search handles GET /api/v1/search?q=...&library_id=...&limit=20.
func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	if query == "" {
		respond.BadRequest(w, r, "search query required")
		return
	}
	if len(query) > maxSearchQueryLen {
		respond.BadRequestT(w, r, "error.search.queryTooLong", nil)
		return
	}

	limit := respond.ParseLimit(r, 20, 100)

	var results []SearchResult
	var err error

	// Extract content rating filter from auth claims.
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	maxRank := maxRatingRankFromClaims(claims.MaxContentRating)

	// Pre-compute allowed library set. Nil means admin → no filtering.
	var allowed map[uuid.UUID]struct{}
	if h.access != nil {
		allowed, err = h.access.AllowedLibraryIDs(r.Context(), claims.UserID, claims.IsAdmin)
		if err != nil {
			h.logger.ErrorContext(r.Context(), "search: allowed libraries", "err", err)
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

	if libID := r.URL.Query().Get("library_id"); libID != "" {
		uid, parseErr := uuid.Parse(libID)
		if parseErr != nil {
			respond.BadRequest(w, r, "invalid library_id")
			return
		}
		if !libAllowed(uid) {
			respond.Success(w, r, []SearchResult{})
			return
		}
		rows, qErr := h.db.SearchMediaItems(r.Context(), gen.SearchMediaItemsParams{
			LibraryID:     uid,
			Query:         query,
			PrefixQuery:   media.PrefixTSQuery(query),
			MaxResults:    limit,
			MaxRatingRank: maxRank,
			BlockedLabels: ctxLabels(r.Context()).BlockedArg(),
			AllowedLabels: ctxLabels(r.Context()).AllowedArg(),
		})
		err = qErr
		results = make([]SearchResult, 0, len(rows))
		for _, row := range rows {
			results = append(results, SearchResult{
				ID: row.ID.String(), LibraryID: row.LibraryID.String(),
				Title: row.Title, Type: row.Type,
				Year: intPtrFrom32(row.Year), PosterPath: row.PosterPath, ThumbPath: row.ThumbPath,
				UpdatedAt: timestamptzToMilli(row.UpdatedAt),
			})
		}
	} else {
		// The caller's grant set goes into the SQL so the LIMIT counts only
		// rows they can see: filtered afterwards, the top `limit` matches
		// across every library could all be hidden ones and a restricted
		// user's own matches never came back.
		libIDs := allowedLibraryList(allowed)
		if libIDs != nil && len(libIDs) == 0 {
			respond.Success(w, r, []SearchResult{}) // no library to search
			return
		}
		rows, qErr := h.db.SearchMediaItemsGlobal(r.Context(), gen.SearchMediaItemsGlobalParams{
			Query:         query,
			PrefixQuery:   media.PrefixTSQuery(query),
			MaxResults:    limit,
			LibraryIds:    libIDs,
			MaxRatingRank: maxRank,
			BlockedLabels: ctxLabels(r.Context()).BlockedArg(),
			AllowedLabels: ctxLabels(r.Context()).AllowedArg(),
		})
		err = qErr
		results = make([]SearchResult, 0, len(rows))
		for _, row := range rows {
			if !libAllowed(row.LibraryID) { // defence in depth; the SQL already scoped
				continue
			}
			results = append(results, SearchResult{
				ID: row.ID.String(), LibraryID: row.LibraryID.String(),
				Title: row.Title, Type: row.Type,
				Year: intPtrFrom32(row.Year), PosterPath: row.PosterPath, ThumbPath: row.ThumbPath,
				UpdatedAt: timestamptzToMilli(row.UpdatedAt),
			})
		}
	}

	if err != nil {
		// User typing fast in the search box cancels the prior
		// in-flight query (ctx is request-scoped); log that at debug
		// instead of error and skip InternalError — the response
		// connection is already gone, nothing to write.
		if respond.IsClientGone(err) {
			h.logger.DebugContext(r.Context(), "search query cancelled by client", "err", err)
			return
		}
		h.logger.ErrorContext(r.Context(), "search query failed", "err", err)
		respond.InternalError(w, r)
		return
	}

	if h.epDB != nil && claims != nil {
		var epIDs []uuid.UUID
		for _, res := range results {
			if res.Type == "episode" {
				if id, err := uuid.Parse(res.ID); err == nil {
					epIDs = append(epIDs, id)
				}
			}
		}
		if posters := resolveEpisodeShowPosters(r.Context(), h.epDB, claims.UserID, epIDs); len(posters) > 0 {
			for i := range results {
				if results[i].Type != "episode" {
					continue
				}
				if id, err := uuid.Parse(results[i].ID); err == nil {
					if p, ok := posters[id]; ok {
						results[i].PosterPath = &p.path
						results[i].ThumbPath = &p.path
						results[i].UpdatedAt = max(results[i].UpdatedAt, p.updatedAt)
					}
				}
			}
		}
	}

	respond.Success(w, r, results)
}
