package v1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/scanner"
)

// ItemFilePictures gives an album or an artist the picture from their files
// again. It is a scanner.ErrNoPictureInFiles if they have none. Optional —
// when nil, DELETE /items/{id}/poster returns BadRequest.
type ItemFilePictures interface {
	PosterFromFiles(ctx context.Context, item *media.Item) error
}

// WithFilePictures wires the way back from a chosen picture to the one in the
// files.
func (h *ItemHandler) WithFilePictures(p ItemFilePictures) *ItemHandler {
	h.fromFiles = p
	return h
}

// ApplyPoster handles POST /api/v1/items/{id}/poster: another picture for an
// item. The body is {"url": "<image url>"}, which the server downloads, or the
// picture itself, as the body or as the multipart field "poster" (see
// uploadedPicture). It is written next to the item's media files, and stays,
// whatever the files or the metadata providers have. Admin-only.
func (h *ItemHandler) ApplyPoster(w http.ResponseWriter, r *http.Request) {
	item, claims, ok := h.itemForPicture(w, r)
	if !ok {
		return
	}
	if h.posters == nil {
		respond.BadRequestT(w, r, "error.metadata.posterPickerUnavailable", nil)
		return
	}
	var err error
	if kind := r.Header.Get("Content-Type"); strings.HasPrefix(kind, "image/") || strings.HasPrefix(kind, "multipart/") {
		picture, ok := uploadedPicture(w, r)
		if !ok {
			return
		}
		h.auditPicture(r, claims, item.ID, map[string]any{"poster": "upload"})
		err = h.posters.ChooseItemPoster(r.Context(), item.ID, picture)
	} else {
		var body struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.URL == "" {
			respond.BadRequest(w, r, "url is required")
			return
		}
		h.auditPicture(r, claims, item.ID, map[string]any{"poster_url": body.URL})
		err = h.posters.SetItemPoster(r.Context(), item.ID, body.URL)
	}

	var (
		status  *artwork.DownloadHTTPError
		loading *url.Error
	)
	switch {
	case err == nil:
		h.pictureChanged(w)
		return
	case errors.As(err, &status):
		respond.BadRequestT(w, r, "error.metadata.posterURLStatus", i18n.Params{"status": status.StatusCode})
	case errors.Is(err, artwork.ErrNotAPicture):
		respond.BadRequestT(w, r, "error.metadata.posterURLUnreadable", nil)
	case errors.As(err, &loading):
		respond.BadRequestT(w, r, "error.metadata.posterURLUnreachable", nil)
	default:
		h.logger.ErrorContext(r.Context(), "apply poster", "id", item.ID, "err", err)
		respond.InternalError(w, r)
		return
	}
	h.logger.WarnContext(r.Context(), "apply poster: nothing to use at that address", "id", item.ID, "err", err)
}

// ResetPoster handles DELETE /api/v1/items/{id}/poster: an album or an artist
// has the picture from their files again, instead of one that was chosen or
// looked up. If the files have none, that is a 409, and the old one stays.
// Admin-only.
func (h *ItemHandler) ResetPoster(w http.ResponseWriter, r *http.Request) {
	item, claims, ok := h.itemForPicture(w, r)
	if !ok {
		return
	}
	if h.fromFiles == nil || item.Type != "album" && item.Type != "artist" {
		respond.BadRequestT(w, r, "error.item.pictureFromFilesUnavailable", nil)
		return
	}
	h.auditPicture(r, claims, item.ID, map[string]any{"poster": "from the files"})
	err := h.fromFiles.PosterFromFiles(r.Context(), item)
	switch {
	case err == nil:
		h.pictureChanged(w)
	case errors.Is(err, scanner.ErrNoPictureInFiles) && item.Type == "artist":
		respond.Fail(w, r, http.StatusConflict, "NO_PICTURE_IN_FILES", "error.item.noPictureOfArtist", nil)
	case errors.Is(err, scanner.ErrNoPictureInFiles):
		respond.Fail(w, r, http.StatusConflict, "NO_PICTURE_IN_FILES", "error.item.noPictureInSongs", nil)
	default:
		h.logger.ErrorContext(r.Context(), "picture from the files", "id", item.ID, "err", err)
		respond.InternalError(w, r)
	}
}

// itemForPicture loads the {id} item for an admin who changes its picture.
// ok=false means a response was already written.
func (h *ItemHandler) itemForPicture(w http.ResponseWriter, r *http.Request) (item *media.Item, claims *auth.Claims, ok bool) {
	claims = middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return nil, nil, false
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return nil, nil, false
	}
	item, err = h.media.GetItem(r.Context(), id)
	if errors.Is(err, media.ErrNotFound) {
		respond.NotFound(w, r)
		return nil, nil, false
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "get item to change its picture", "id", id, "err", err)
		respond.InternalError(w, r)
		return nil, nil, false
	}
	return item, claims, true
}

func (h *ItemHandler) auditPicture(r *http.Request, claims *auth.Claims, item uuid.UUID, details map[string]any) {
	if h.audit != nil {
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionItemMatchApply, item.String(), details, audit.ClientIP(r))
	}
}

// pictureChanged answers for an item that has another picture now. A cached
// hub row would show the old one for a while.
func (h *ItemHandler) pictureChanged(w http.ResponseWriter) {
	if h.caches != nil {
		h.caches.InvalidateItemCaches()
	}
	respond.NoContent(w)
}
