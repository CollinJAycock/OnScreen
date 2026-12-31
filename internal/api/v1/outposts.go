package v1

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/link"
)

// OutpostStore keeps the households of outposts. *link.PGStore satisfies it.
type OutpostStore interface {
	CreateOutpostInvite(ctx context.Context, secret link.Secret, by uuid.UUID, expires time.Time, h link.Household) (link.Invite, error)
	SetHousehold(ctx context.Context, id uuid.UUID, h link.Household) error
	Households(ctx context.Context) (map[uuid.UUID][]link.OutpostAccount, error)
	Candidates(ctx context.Context) ([]link.OutpostAccount, error)
	Terms(ctx context.Context) (map[uuid.UUID]link.OutpostTerms, error)
	SetLockDays(ctx context.Context, id uuid.UUID, days int) error
	SetWithheld(ctx context.Context, id uuid.UUID, libraries []uuid.UUID) error
	KeepableLibraries(ctx context.Context) ([]link.OutpostLibrary, error)
}

// SetupCoder makes the code for an outpost. *link.Manager satisfies it.
type SetupCoder interface {
	SetupCode(ctx context.Context, id uuid.UUID, secret link.Secret, expires time.Time) (string, error)
}

// WithOutposts adds the endpoints for outposts: small servers in the homes of
// people with accounts here (docs/outposts-design.md). They are links as well, but
// not to another admin's server, so neither list shows the other's.
func (h *LinksHandler) WithOutposts(s OutpostStore, c SetupCoder) *LinksHandler {
	h.outposts, h.setup = s, c
	return h
}

type outpostAccountDTO struct {
	ID       uuid.UUID `json:"id"`
	Username string    `json:"username"`
	// Profiles is how many come with the account.
	Profiles  int  `json:"profiles"`
	Caretaker bool `json:"caretaker"`
	// Admin is said in the list of who can be picked.
	Admin bool `json:"admin,omitempty"`
}

func toAccountDTOs(in []link.OutpostAccount) []outpostAccountDTO {
	out := make([]outpostAccountDTO, len(in))
	for i, a := range in {
		out[i] = outpostAccountDTO(a)
	}
	return out
}

type outpostDTO struct {
	linkDTO
	Accounts []outpostAccountDTO `json:"accounts"`
	// LockDays: it stops playing what it keeps after so many days without contact. 0:
	// never.
	LockDays int `json:"lock_days"`
	// Withheld are the libraries that it may not keep files from.
	Withheld []uuid.UUID `json:"withheld"`
	// Report is what it last said about itself (linkshare.Report), {} before that.
	Report     json.RawMessage `json:"report"`
	ReportedAt *time.Time      `json:"reported_at,omitempty"`
}

type outpostLibraryDTO struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Type string    `json:"type"`
}

type setupCodeDTO struct {
	linkInviteDTO
	Accounts []outpostAccountDTO `json:"accounts"`
}

type outpostsDTO struct {
	// Ready: outposts can reach this server, so a setup code can be made.
	Ready    bool           `json:"ready"`
	Outposts []outpostDTO   `json:"outposts"`
	Codes    []setupCodeDTO `json:"codes"`
	// People are the accounts that can be on an outpost.
	People []outpostAccountDTO `json:"people"`
	// Libraries are those that an outpost can keep files from.
	Libraries []outpostLibraryDTO `json:"libraries"`
	// Kbps is how fast files are copied to all outposts together, 0 for no limit.
	Kbps int `json:"kbps"`
}

// householdBody is who an outpost is for, as the admin sends it.
type householdBody struct {
	Accounts  []uuid.UUID `json:"accounts"`
	Caretaker *uuid.UUID  `json:"caretaker"`
}

func (b householdBody) household() link.Household {
	h := link.Household{Accounts: b.Accounts}
	if b.Caretaker != nil {
		h.Caretaker = *b.Caretaker
	}
	return h
}

func (h *LinksHandler) outpostsView(ctx context.Context) (outpostsDTO, error) {
	out := outpostsDTO{Outposts: []outpostDTO{}, Codes: []setupCodeDTO{}, Libraries: []outpostLibraryDTO{}}
	peers, err := h.store.Peers(ctx)
	if err != nil {
		return out, err
	}
	invites, err := h.store.OpenInvites(ctx)
	if err != nil {
		return out, err
	}
	homes, err := h.outposts.Households(ctx)
	if err != nil {
		return out, err
	}
	people, err := h.outposts.Candidates(ctx)
	if err != nil {
		return out, err
	}
	out.People = toAccountDTOs(people)
	terms, err := h.outposts.Terms(ctx)
	if err != nil {
		return out, err
	}
	libs, err := h.outposts.KeepableLibraries(ctx)
	if err != nil {
		return out, err
	}
	for _, l := range libs {
		out.Libraries = append(out.Libraries, outpostLibraryDTO(l))
	}
	out.Kbps = h.settings.Links(ctx).OutpostKbps
	live := map[uuid.UUID]link.PeerStatus{}
	if h.settings.Links(ctx).Enabled {
		st := h.manager.Status(ctx)
		out.Ready = len(st.Addresses) > 0
		for _, p := range st.Peers {
			live[p.ID] = p
		}
	}
	for _, p := range peers {
		if p.Kind == link.KindOutpost {
			t := terms[p.ID]
			out.Outposts = append(out.Outposts, outpostDTO{linkDTO: toLinkDTO(p, live), Accounts: toAccountDTOs(homes[p.ID]),
				LockDays: t.LockDays, Withheld: orNone(t.Withheld), Report: t.Report, ReportedAt: t.ReportedAt})
		}
	}
	for _, i := range invites {
		if i.Kind == link.KindOutpost {
			out.Codes = append(out.Codes, setupCodeDTO{toInviteDTO(i), toAccountDTOs(homes[i.ID])})
		}
	}
	return out, nil
}

// Outposts handles GET /api/v1/admin/outposts.
func (h *LinksHandler) Outposts(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	v, err := h.outpostsView(r.Context())
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "list outposts")
		return
	}
	respond.Success(w, r, v)
}

// CreateSetupCode handles POST /api/v1/admin/outposts/codes: a code for one
// outpost, with the accounts it is for. The code is shown once.
func (h *LinksHandler) CreateSetupCode(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	ctx := r.Context()
	var body householdBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if !h.settings.Links(ctx).Enabled {
		h.fail(w, r, link.ErrDisabled)
		return
	}
	open, err := h.store.OpenInvites(ctx)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "list setup codes")
		return
	}
	if len(open) >= maxOpenInvites {
		respond.Fail(w, r, http.StatusConflict, "LINK_TOO_MANY_INVITES", "links.tooManyInvites", map[string]any{"max": maxOpenInvites})
		return
	}
	secret, err := link.NewSecret()
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "create setup code")
		return
	}
	var by uuid.UUID
	if claims := middleware.ClaimsFromContext(ctx); claims != nil {
		by = claims.UserID
	}
	inv, err := h.outposts.CreateOutpostInvite(ctx, secret, by, time.Now().Add(link.InviteTTL), body.household())
	if err != nil {
		h.householdErr(w, r, err, "create setup code")
		return
	}
	code, err := h.setup.SetupCode(ctx, inv.ID, secret, inv.ExpiresAt)
	if err != nil {
		_ = h.store.DeleteInvite(context.WithoutCancel(ctx), inv.ID)
		if errors.Is(err, link.ErrNoWayIn) {
			respond.Fail(w, r, http.StatusConflict, "OUTPOST_NOT_REACHABLE", "outposts.notReachable", nil)
			return
		}
		respond.ServerError(w, r, h.logger, err, "create setup code")
		return
	}
	h.record(r, audit.ActionOutpostInvite, inv.ID.String(), map[string]any{"expires_at": inv.ExpiresAt, "accounts": body.Accounts})
	respond.Created(w, r, struct {
		linkInviteDTO
		Code string `json:"code"`
	}{toInviteDTO(inv), code})
}

func (h *LinksHandler) householdErr(w http.ResponseWriter, r *http.Request, err error, msg string) {
	switch {
	case errors.Is(err, link.ErrNoAccounts):
		respond.Fail(w, r, http.StatusUnprocessableEntity, "OUTPOST_NO_ACCOUNTS", "outposts.noAccounts", nil)
	case errors.Is(err, link.ErrAccount):
		respond.Fail(w, r, http.StatusUnprocessableEntity, "OUTPOST_ACCOUNT_INVALID", "outposts.accountInvalid", nil)
	default:
		h.storeErr(w, r, err, msg)
	}
}

// outpost reads {id} and answers 404 for a link that isn't an outpost.
func (h *LinksHandler) outpost(w http.ResponseWriter, r *http.Request) (link.Peer, bool) {
	if !h.ready(w, r) {
		return link.Peer{}, false
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid outpost id")
		return link.Peer{}, false
	}
	p, err := h.store.Peer(r.Context(), id)
	if err == nil && p.Kind != link.KindOutpost {
		err = link.ErrNotFound
	}
	if err != nil {
		h.storeErr(w, r, err, "read outpost")
		return p, false
	}
	return p, true
}

func orNone(ids []uuid.UUID) []uuid.UUID {
	if ids == nil {
		return []uuid.UUID{}
	}
	return ids
}

// maxLockDays is ten years. 0 is never.
const maxLockDays = 3650

// SetOutpostSpeed handles PUT /api/v1/admin/outposts/speed {kbps}: how fast files are
// copied to all outposts together. 0: no limit.
func (h *LinksHandler) SetOutpostSpeed(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	var body struct {
		Kbps int `json:"kbps"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if body.Kbps != 0 && (body.Kbps < 100 || body.Kbps > 100_000_000) {
		respond.ValidationError(w, r, "kbps must be 0, or at least 100")
		return
	}
	cfg := h.settings.Links(r.Context())
	cfg.OutpostKbps = body.Kbps
	if err := h.settings.SetLinks(r.Context(), cfg); err != nil {
		respond.ServerError(w, r, h.logger, err, "save the speed for outposts")
		return
	}
	h.record(r, audit.ActionSettingsUpdate, "outposts", map[string]any{"kbps": body.Kbps})
	respond.NoContent(w)
}

// UpdateOutpost handles PATCH /api/v1/admin/outposts/{id}: its name here, who it is for,
// when it locks, and what it may not keep. Taking an account off applies to the next
// request the outpost makes.
func (h *LinksHandler) UpdateOutpost(w http.ResponseWriter, r *http.Request) {
	p, ok := h.outpost(w, r)
	if !ok {
		return
	}
	var body struct {
		Label    *string      `json:"label"`
		LockDays *int         `json:"lock_days"`
		Withheld *[]uuid.UUID `json:"withheld"`
		householdBody
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if body.Accounts != nil {
		if err := h.outposts.SetHousehold(r.Context(), p.ID, body.household()); err != nil {
			h.householdErr(w, r, err, "change household")
			return
		}
	}
	if body.LockDays != nil {
		if *body.LockDays < 0 || *body.LockDays > maxLockDays {
			respond.ValidationError(w, r, "lock_days must be between 0 and 3650")
			return
		}
		if err := h.outposts.SetLockDays(r.Context(), p.ID, *body.LockDays); err != nil {
			respond.ServerError(w, r, h.logger, err, "set when an outpost locks")
			return
		}
	}
	if body.Withheld != nil {
		if err := h.outposts.SetWithheld(r.Context(), p.ID, orNone(*body.Withheld)); err != nil {
			respond.ServerError(w, r, h.logger, err, "set what an outpost may keep")
			return
		}
	}
	if body.Label != nil {
		var err error
		if p, err = h.store.Update(r.Context(), p.ID, link.CleanName(*body.Label), orEmpty(p.Addresses)); err != nil {
			h.storeErr(w, r, err, "rename outpost")
			return
		}
	}
	h.record(r, audit.ActionOutpostUpdate, p.ID.String(), map[string]any{"name": p.DisplayName(), "accounts": body.Accounts,
		"lock_days": body.LockDays, "withheld": body.Withheld})
	v, err := h.outpostsView(r.Context())
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "list outposts")
		return
	}
	i := slices.IndexFunc(v.Outposts, func(o outpostDTO) bool { return o.ID == p.ID })
	if i < 0 {
		respond.NotFound(w, r)
		return
	}
	respond.Success(w, r, v.Outposts[i])
}

// DeleteOutpost handles DELETE /api/v1/admin/outposts/{id}. Its key stops working
// at once.
func (h *LinksHandler) DeleteOutpost(w http.ResponseWriter, r *http.Request) {
	p, ok := h.outpost(w, r)
	if !ok {
		return
	}
	if _, err := h.store.Remove(r.Context(), p.ID); err != nil {
		h.storeErr(w, r, err, "remove outpost")
		return
	}
	h.record(r, audit.ActionOutpostRemove, p.ID.String(), map[string]any{"name": p.DisplayName(), "fingerprint": p.Fingerprint.String(), "was": p.Status})
	h.manager.Kick()
	respond.NoContent(w)
}
