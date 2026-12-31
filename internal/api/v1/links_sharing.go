package v1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
)

// LinkSharing keeps what linked servers share with each other.
// *linkshare.Syncer satisfies it.
type LinkSharing interface {
	Sharing(ctx context.Context, linkID uuid.UUID) (linkshare.Sharing, error)
	SetShares(ctx context.Context, linkID uuid.UUID, shares []linkshare.ShareSetting) error
	SetPlayLimits(ctx context.Context, linkID uuid.UUID, l linkshare.PlayLimits) error
	Add(ctx context.Context, linkID, library uuid.UUID, name string) (uuid.UUID, error)
}

// WithSharing adds the libraries: which are shared, and which are used here.
func (h *LinksHandler) WithSharing(s LinkSharing) *LinksHandler {
	h.sharing = s
	return h
}

// activeLink reads {id} and answers for one that isn't an active link: nothing
// is shared before both sides agreed.
func (h *LinksHandler) activeLink(w http.ResponseWriter, r *http.Request) (link.Peer, bool) {
	if !h.ready(w, r) {
		return link.Peer{}, false
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid link id")
		return link.Peer{}, false
	}
	p, err := h.server(r.Context(), id)
	if err != nil {
		h.storeErr(w, r, err, "read link")
		return p, false
	}
	if p.Status != link.StatusActive || h.sharing == nil {
		respond.NotFound(w, r)
		return p, false
	}
	return p, true
}

func (h *LinksHandler) writeSharing(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	s, err := h.sharing.Sharing(r.Context(), id)
	if err != nil {
		h.storeErr(w, r, err, "read sharing")
		return
	}
	respond.Success(w, r, s)
}

// Sharing handles GET /api/v1/admin/links/{id}/sharing: this server's
// libraries, with what the other server sees of them, and what it shares.
func (h *LinksHandler) Sharing(w http.ResponseWriter, r *http.Request) {
	if p, ok := h.activeLink(w, r); ok {
		h.writeSharing(w, r, p.ID)
	}
}

const maxSharedLibraries = 200

// or is what a request says, or else what there was.
func or[T any](said *T, was T) T {
	if said != nil {
		return *said
	}
	return was
}

// UpdateShares handles PUT /api/v1/admin/links/{id}/shares: share exactly these
// libraries.
func (h *LinksHandler) UpdateShares(w http.ResponseWriter, r *http.Request) {
	p, ok := h.activeLink(w, r)
	if !ok {
		return
	}
	// What is left out of play stays as it is, and so does direct_only and downloads of a
	// library: a page from before an update doesn't know all of them.
	var in struct {
		Libraries []struct {
			LibraryID     uuid.UUID `json:"library_id"`
			MaxRating     string    `json:"max_rating"`
			BlockedLabels []string  `json:"blocked_labels"`
			DirectOnly    *bool     `json:"direct_only"`
			Downloads     *bool     `json:"downloads"`
		} `json:"libraries"`
		Play *struct {
			Streams     *int32 `json:"max_streams"`
			Kbps        *int32 `json:"max_kbps"`
			Conversions *int32 `json:"max_conversions"`
		} `json:"play"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || in.Libraries == nil || len(in.Libraries) > maxSharedLibraries {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	now, err := h.sharing.Sharing(r.Context(), p.ID)
	if err != nil {
		h.storeErr(w, r, err, "read sharing")
		return
	}
	var body struct {
		Libraries []linkshare.ShareSetting
		Play      *linkshare.PlayLimits
	}
	body.Libraries = []linkshare.ShareSetting{}
	for _, l := range in.Libraries {
		had := linkshare.OwnLibrary{}
		if i := slices.IndexFunc(now.Own, func(o linkshare.OwnLibrary) bool { return o.ID == l.LibraryID }); i >= 0 {
			had = now.Own[i]
		}
		body.Libraries = append(body.Libraries, linkshare.ShareSetting{LibraryID: l.LibraryID, Limits: linkshare.Limits{MaxRating: l.MaxRating, BlockedLabels: l.BlockedLabels,
			DirectOnly: or(l.DirectOnly, had.DirectOnly), Downloads: or(l.Downloads, had.Downloads)}})
	}
	if in.Play != nil {
		body.Play = &linkshare.PlayLimits{Streams: or(in.Play.Streams, now.Play.Streams), Kbps: or(in.Play.Kbps, now.Play.Kbps), Conversions: or(in.Play.Conversions, now.Play.Conversions)}
	}
	seen := map[uuid.UUID]bool{}
	for i := range body.Libraries {
		l := &body.Libraries[i]
		if seen[l.LibraryID] {
			respond.BadRequest(w, r, "a library is listed twice")
			return
		}
		seen[l.LibraryID] = true
		// An unknown rating would rank as the most permissive ceiling.
		if l.MaxRating != "" && !contentrating.IsKnownCeiling(l.MaxRating) {
			respond.ValidationError(w, r, "unknown content rating")
			return
		}
		var err error
		if l.BlockedLabels, err = itemlabel.NormalizeList(l.BlockedLabels, itemlabel.MaxPerItem); err != nil {
			badRequestErr(w, r, err)
			return
		}
	}
	if body.Play != nil && !body.Play.OK() {
		respond.ValidationError(w, r, "max_streams and max_conversions must be 0 to 100, and max_kbps 0 or at least 500")
		return
	}
	if err := h.sharing.SetShares(r.Context(), p.ID, body.Libraries); err != nil {
		respond.ServerError(w, r, h.logger, err, "linked servers: save shares")
		return
	}
	detail := map[string]any{"name": p.DisplayName(), "libraries": body.Libraries}
	if body.Play != nil {
		if err := h.sharing.SetPlayLimits(r.Context(), p.ID, *body.Play); err != nil {
			respond.ServerError(w, r, h.logger, err, "linked servers: save limits")
			return
		}
		detail["play"] = *body.Play
	}
	h.record(r, audit.ActionLinkShare, p.ID.String(), detail)
	h.writeSharing(w, r, p.ID)
}

// AddLibrary handles POST /api/v1/admin/links/{id}/libraries: use a library
// the other server shares. Only admins see it until they give someone access.
func (h *LinksHandler) AddLibrary(w http.ResponseWriter, r *http.Request) {
	p, ok := h.activeLink(w, r)
	if !ok {
		return
	}
	var body struct {
		ID   uuid.UUID `json:"id"`
		Name string    `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	id, err := h.sharing.Add(r.Context(), p.ID, body.ID, link.CleanName(body.Name))
	switch {
	case errors.Is(err, linkshare.ErrNotOffered):
		respond.Fail(w, r, http.StatusConflict, "LINK_NOT_SHARED", "links.notShared", nil)
		return
	case errors.Is(err, linkshare.ErrAlreadyAdded):
		respond.Fail(w, r, http.StatusConflict, "LINK_ALREADY_ADDED", "links.alreadyAdded", nil)
		return
	case err != nil:
		h.storeErr(w, r, err, "add a linked library")
		return
	}
	h.record(r, audit.ActionLinkLibraryAdd, id.String(), map[string]any{"name": p.DisplayName(), "their_library": body.ID})
	respond.Created(w, r, map[string]any{"library_id": id})
}

// LinkedInfo marks a library or title that a linked server shares.
type LinkedInfo struct {
	// Server is what this server's admin calls it.
	Server string `json:"server"`
	Online bool   `json:"online"`
	// Downloads: its admin lets people here take files with them.
	Downloads bool `json:"downloads,omitempty"`
	// State is "withdrawn" when the other server stopped sharing the library.
	State string `json:"state,omitempty"`
}
