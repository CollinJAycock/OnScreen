package v1

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/linkshare"
)

// OutpostPinner pins titles and playlists on outposts. *linkshare.Share satisfies it.
type OutpostPinner interface {
	MyOutposts(ctx context.Context, person uuid.UUID, what linkshare.Pin) ([]linkshare.MyOutpost, error)
	PinFor(ctx context.Context, person, outpost uuid.UUID, what linkshare.Pin, on bool) error
}

// OutpostPinsHandler lets whoever looks after an outpost pick on the main server what it
// keeps.
type OutpostPinsHandler struct {
	pins     OutpostPinner
	playlist func(ctx context.Context, id uuid.UUID) (gen.Collection, error)
	logger   *slog.Logger
}

// NewOutpostPinsHandler builds it. playlist reads one.
func NewOutpostPinsHandler(p OutpostPinner, playlist func(ctx context.Context, id uuid.UUID) (gen.Collection, error), logger *slog.Logger) *OutpostPinsHandler {
	return &OutpostPinsHandler{pins: p, playlist: playlist, logger: logger}
}

// Mine handles GET /api/v1/outposts: the outposts the caller looks after. With ?item= or
// ?playlist= it says for each whether that is picked for it.
func (h *OutpostPinsHandler) Mine(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	var what linkshare.Pin
	for name, id := range map[string]*uuid.UUID{"item": &what.Item, "playlist": &what.Playlist} {
		if v := r.URL.Query().Get(name); v != "" {
			var err error
			if *id, err = uuid.Parse(v); err != nil {
				respond.BadRequest(w, r, "invalid "+name)
				return
			}
		}
	}
	mine, err := h.pins.MyOutposts(r.Context(), claims.UserID, what)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "list somebody's outposts")
		return
	}
	type dto struct {
		ID     uuid.UUID `json:"id"`
		Name   string    `json:"name"`
		Pinned bool      `json:"pinned"`
	}
	out := make([]dto, len(mine))
	for i, m := range mine {
		out[i] = dto(m)
	}
	respond.Success(w, r, out)
}

// Pin handles PUT /api/v1/outposts/{id}/pins/{kind}/{what}; kind is items or playlists.
func (h *OutpostPinsHandler) Pin(w http.ResponseWriter, r *http.Request) { h.change(w, r, true) }

// Unpin handles DELETE on the same path.
func (h *OutpostPinsHandler) Unpin(w http.ResponseWriter, r *http.Request) { h.change(w, r, false) }

func (h *OutpostPinsHandler) change(w http.ResponseWriter, r *http.Request, on bool) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	outpost, err1 := parseUUID(r, "id")
	id, err2 := parseUUID(r, "what")
	if err1 != nil || err2 != nil {
		respond.BadRequest(w, r, "invalid id")
		return
	}
	var what linkshare.Pin
	switch chi.URLParam(r, "kind") {
	case "items":
		what.Item = id
	case "playlists":
		what.Playlist = id
		if on {
			p, err := h.playlist(r.Context(), id)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				respond.ServerError(w, r, h.logger, err, "read a playlist")
				return
			}
			if err != nil || p.Type != "playlist" || p.UserID.Valid && uuid.UUID(p.UserID.Bytes) != claims.UserID {
				respond.NotFound(w, r)
				return
			}
		}
	default:
		respond.NotFound(w, r)
		return
	}
	switch err := h.pins.PinFor(r.Context(), claims.UserID, outpost, what, on); {
	case errors.Is(err, linkshare.ErrTooManyPins):
		respond.Fail(w, r, http.StatusConflict, "TOO_MANY_PINS", "outposts.tooManyPins", nil)
	case errors.Is(err, linkshare.ErrNotPinnable):
		respond.NotFound(w, r)
	case err != nil:
		respond.ServerError(w, r, h.logger, err, "pin something on an outpost")
	default:
		respond.NoContent(w)
	}
}
