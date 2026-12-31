package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/portmap"
)

// ── Linked servers ───────────────────────────────────────────────────────────
//
// /admin/links: the setting, the invites and the servers this one is linked
// to (internal/link, docs/federation-design.md). Admin only, refused to API
// keys and audited: a link lets another household's server in.

const (
	maxLinkAddresses = 4
	maxOpenInvites   = 10
	linkAcceptTime   = 25 * time.Second
)

// LinkSettings reads and writes the setting. *settings.Service satisfies it.
type LinkSettings interface {
	Links(ctx context.Context) settings.LinksConfig
	SetLinks(ctx context.Context, cfg settings.LinksConfig) error
	OutpostKbps(ctx context.Context) int
	SetOutpostKbps(ctx context.Context, kbps int) error
}

// LinkStore keeps peers and invites. *link.PGStore satisfies it.
type LinkStore interface {
	Peers(ctx context.Context) ([]link.Peer, error)
	Approve(ctx context.Context, id uuid.UUID) error
	Update(ctx context.Context, id uuid.UUID, label string, addresses []string) (link.Peer, error)
	Peer(ctx context.Context, id uuid.UUID) (link.Peer, error)
	Remove(ctx context.Context, id uuid.UUID) (link.Peer, error)
	CreateInvite(ctx context.Context, secret link.Secret, by uuid.UUID, expires time.Time) (link.Invite, error)
	OpenInvites(ctx context.Context) ([]link.Invite, error)
	DeleteInvite(ctx context.Context, id uuid.UUID) error
}

// LinkManager runs the connections. *link.Manager satisfies it.
type LinkManager interface {
	Fingerprint() link.Fingerprint
	Status(ctx context.Context) link.Status
	Invite(ctx context.Context, id uuid.UUID, secret link.Secret, expires time.Time) string
	Accept(ctx context.Context, code link.Code, typed string) (link.Accepted, error)
	Kick()
}

// LinksHandler serves /admin/links.
type LinksHandler struct {
	settings    LinkSettings
	store       LinkStore
	manager     LinkManager
	defaultName string
	listenPort  int
	router      func(ctx context.Context) portmap.Status
	kickRouter  func()
	sharing     LinkSharing // nil: links carry nothing yet
	audit       *audit.Logger
	logger      *slog.Logger
	outposts    OutpostStore // WithOutposts
	setup       SetupCoder
}

// NewLinksHandler builds the handler. A nil manager means this server's own
// key couldn't be read; every request then says so.
func NewLinksHandler(cfg LinkSettings, store LinkStore, manager LinkManager, defaultName, listenAddr string, logger *slog.Logger) *LinksHandler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &LinksHandler{settings: cfg, store: store, manager: manager, defaultName: defaultName, logger: logger, listenPort: link.DefaultPort}
	if _, port, err := portmap.ParseListenAddr(listenAddr); err == nil {
		h.listenPort = port
	}
	return h
}

// WithRouter shows the router's port mapping; kick re-reads its setting.
func (h *LinksHandler) WithRouter(status func(ctx context.Context) portmap.Status, kick func()) *LinksHandler {
	h.router, h.kickRouter = status, kick
	return h
}

// WithAudit records what admins do here.
func (h *LinksHandler) WithAudit(a *audit.Logger) *LinksHandler {
	h.audit = a
	return h
}

func (h *LinksHandler) record(r *http.Request, action, target string, detail map[string]any) {
	if h.audit == nil {
		return
	}
	if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
		h.audit.Log(r.Context(), &claims.UserID, action, target, detail, audit.ClientIP(r))
	}
}

// ready answers for a server that can't run links at all.
func (h *LinksHandler) ready(w http.ResponseWriter, r *http.Request) bool {
	if h.manager == nil {
		respond.Fail(w, r, http.StatusServiceUnavailable, "LINK_KEY_UNREADABLE", "links.keyUnreadable", nil)
		return false
	}
	return true
}

type linkSettingsDTO struct {
	Enabled      bool     `json:"enabled"`
	Name         string   `json:"name"`
	Accept       bool     `json:"accept"`
	Addresses    []string `json:"addresses"`
	MapPort      bool     `json:"map_port"`
	ExternalPort int      `json:"external_port"`
}

type linkDTO struct {
	ID uuid.UUID `json:"id"`
	// Name is the label, or the name the other server gives itself.
	Name             string     `json:"name"`
	Label            string     `json:"label"`
	PeerName         string     `json:"peer_name"`
	Fingerprint      string     `json:"fingerprint"`
	Status           string     `json:"status"`
	Version          string     `json:"version,omitempty"`
	Addresses        []string   `json:"addresses"`
	LearnedAddresses []string   `json:"learned_addresses"`
	LastSeenAt       *time.Time `json:"last_seen_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`

	Connected bool       `json:"connected"`
	Outbound  bool       `json:"outbound"`
	Address   string     `json:"address,omitempty"`
	Since     *time.Time `json:"since,omitempty"`
	RTTMillis int        `json:"rtt_ms,omitempty"`
	Problem   string     `json:"problem,omitempty"`
	ProblemAt *time.Time `json:"problem_at,omitempty"`
}

func toLinkDTO(p link.Peer, live map[uuid.UUID]link.PeerStatus) linkDTO {
	d := linkDTO{ID: p.ID, Name: p.DisplayName(), Label: p.Label, PeerName: p.Name, Fingerprint: p.Fingerprint.Display(),
		Status: p.Status, Version: p.Version, Addresses: orEmpty(p.Addresses), LearnedAddresses: orEmpty(p.Learned), CreatedAt: p.CreatedAt}
	if !p.LastSeen.IsZero() {
		d.LastSeenAt = &p.LastSeen
	}
	if s, ok := live[p.ID]; ok {
		d.Connected, d.Outbound, d.Address, d.Since, d.RTTMillis = s.Connected, s.Outbound, s.Address, s.Since, s.RTTMillis
		d.Problem, d.ProblemAt = s.Problem, s.ProblemAt
	}
	return d
}

// server reads a link to another admin's server. An outpost isn't one: it has
// endpoints of its own.
func (h *LinksHandler) server(ctx context.Context, id uuid.UUID) (link.Peer, error) {
	p, err := h.store.Peer(ctx, id)
	if err == nil && p.Kind == link.KindOutpost {
		return link.Peer{}, link.ErrNotFound
	}
	return p, err
}

func toInviteDTO(i link.Invite) linkInviteDTO {
	return linkInviteDTO{ID: i.ID, CreatedAt: i.CreatedAt, ExpiresAt: i.ExpiresAt}
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

type linkInviteDTO struct {
	ID        uuid.UUID `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type linksDTO struct {
	Settings linkSettingsDTO `json:"settings"`
	// SuggestedName is SERVER_NAME, when it was set to something.
	SuggestedName string `json:"suggested_name,omitempty"`
	Fingerprint   string `json:"fingerprint"`
	ListenPort    int    `json:"listen_port"`
	// Running: some node is running the links.
	Running     bool   `json:"running"`
	Listening   bool   `json:"listening"`
	ListenError string `json:"listen_error,omitempty"`
	// Reachable is where others are told to find this server.
	Reachable []string        `json:"reachable"`
	Port      link.PortCheck  `json:"port"`
	Router    *portmap.Status `json:"router,omitempty"`
	Links     []linkDTO       `json:"links"`
	Invites   []linkInviteDTO `json:"invites"`
}

func (h *LinksHandler) view(ctx context.Context) (linksDTO, error) {
	peers, err := h.store.Peers(ctx)
	if err != nil {
		return linksDTO{}, err
	}
	invites, err := h.store.OpenInvites(ctx)
	if err != nil {
		return linksDTO{}, err
	}
	cfg := h.settings.Links(ctx)
	out := linksDTO{
		Settings: linkSettingsDTO{Enabled: cfg.Enabled, Name: cfg.Name, Accept: cfg.Accept, Addresses: orEmpty(cfg.Addresses),
			MapPort: cfg.MapPort, ExternalPort: cfg.ExternalPort},
		Fingerprint: h.manager.Fingerprint().Display(), ListenPort: h.listenPort,
		Reachable: []string{}, Links: make([]linkDTO, 0, len(peers)), Invites: make([]linkInviteDTO, 0, len(invites)),
	}
	if h.defaultName != "OnScreen" {
		out.SuggestedName = h.defaultName
	}
	live := map[uuid.UUID]link.PeerStatus{}
	if cfg.Enabled {
		st := h.manager.Status(ctx)
		out.Running, out.Listening, out.ListenError = st.Running, st.Listening, st.ListenError
		out.Reachable, out.Port = orEmpty(st.Addresses), st.Port
		for _, p := range st.Peers {
			live[p.ID] = p
		}
	}
	if h.router != nil && cfg.Enabled && cfg.Accept && cfg.MapPort {
		rs := h.router(ctx)
		out.Router = &rs
	}
	for _, p := range peers {
		if p.Kind != link.KindOutpost {
			out.Links = append(out.Links, toLinkDTO(p, live))
		}
	}
	for _, i := range invites {
		if i.Kind != link.KindOutpost {
			out.Invites = append(out.Invites, toInviteDTO(i))
		}
	}
	return out, nil
}

// Get handles GET /api/v1/admin/links.
func (h *LinksHandler) Get(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	v, err := h.view(r.Context())
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "linked servers")
		return
	}
	respond.Success(w, r, v)
}

// ownAddress checks an address typed as this server's own. It is what other
// homes will use, so one that only works inside this home is an error worth
// catching here.
func ownAddress(s string) (string, error) {
	n, err := link.NormalizeAddress(s)
	if err != nil {
		return "", err
	}
	if strings.Contains(n, "://") && !link.IsWebAddress(n) {
		return "", errLinkAddressPlain
	}
	host := link.AddressHost(n)
	if ip, err := netip.ParseAddr(host); err == nil {
		if !link.IsPublicIP(ip) {
			return "", errLinkAddressLocal
		}
	} else if !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") {
		return "", errLinkAddressLocal
	}
	if link.IsWebAddress(n) {
		return n, nil
	}
	return strings.ToLower(strings.TrimSpace(s)), nil // without the port, which can change
}

var (
	errLinkAddressLocal = errors.New("address only works inside this home")
	errLinkAddressPlain = errors.New("a web address has to begin with https://")
)

// UpdateSettings handles PUT /api/v1/admin/links/settings.
func (h *LinksHandler) UpdateSettings(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	var body linkSettingsDTO
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	ctx := r.Context()
	cfg := settings.LinksConfig{Enabled: body.Enabled, Name: link.CleanName(body.Name), Accept: body.Accept,
		Addresses: []string{}, MapPort: body.MapPort, ExternalPort: body.ExternalPort}
	if cfg.Enabled && cfg.Name == "" {
		respond.Fail(w, r, http.StatusUnprocessableEntity, "LINK_NAME_REQUIRED", "links.nameRequired", nil)
		return
	}
	for _, a := range body.Addresses {
		if strings.TrimSpace(a) == "" {
			continue
		}
		clean, err := ownAddress(a)
		switch {
		case errors.Is(err, errLinkAddressPlain):
			respond.Fail(w, r, http.StatusUnprocessableEntity, "LINK_ADDRESS_INVALID", "links.addressPlain", map[string]any{"address": a})
			return
		case errors.Is(err, errLinkAddressLocal):
			respond.Fail(w, r, http.StatusUnprocessableEntity, "LINK_ADDRESS_LOCAL", "links.addressLocal", map[string]any{"address": a})
			return
		case err != nil:
			respond.Fail(w, r, http.StatusUnprocessableEntity, "LINK_ADDRESS_INVALID", "links.addressInvalid", map[string]any{"address": a})
			return
		}
		cfg.Addresses = append(cfg.Addresses, clean)
	}
	if len(cfg.Addresses) > maxLinkAddresses {
		respond.Fail(w, r, http.StatusUnprocessableEntity, "VALIDATION", "links.tooManyAddresses", map[string]any{"max": maxLinkAddresses})
		return
	}
	if err := h.settings.SetLinks(ctx, cfg); err != nil {
		if errors.Is(err, settings.ErrInvalidLinksConfig) {
			respond.ValidationError(w, r, err.Error())
			return
		}
		respond.ServerError(w, r, h.logger, err, "save linked servers setting")
		return
	}
	h.record(r, audit.ActionSettingsUpdate, "linked_servers", map[string]any{
		"enabled": cfg.Enabled, "name": cfg.Name, "accept": cfg.Accept, "addresses": cfg.Addresses,
		"map_port": cfg.MapPort, "external_port": cfg.ExternalPort,
	})
	h.manager.Kick()
	if h.kickRouter != nil {
		h.kickRouter()
	}
	h.Get(w, r)
}

// CreateInvite handles POST /api/v1/admin/links/invites. The code is in this
// reply only: the server keeps a hash of its secret.
func (h *LinksHandler) CreateInvite(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	ctx := r.Context()
	if !h.settings.Links(ctx).Enabled {
		h.fail(w, r, link.ErrDisabled)
		return
	}
	open, err := h.store.OpenInvites(ctx)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "list link invites")
		return
	}
	if len(open) >= maxOpenInvites {
		respond.Fail(w, r, http.StatusConflict, "LINK_TOO_MANY_INVITES", "links.tooManyInvites", map[string]any{"max": maxOpenInvites})
		return
	}
	secret, err := link.NewSecret()
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "create link invite")
		return
	}
	var by uuid.UUID
	if claims := middleware.ClaimsFromContext(ctx); claims != nil {
		by = claims.UserID
	}
	inv, err := h.store.CreateInvite(ctx, secret, by, time.Now().Add(link.InviteTTL))
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "create link invite")
		return
	}
	h.record(r, audit.ActionLinkInvite, inv.ID.String(), map[string]any{"expires_at": inv.ExpiresAt})
	respond.Created(w, r, struct {
		linkInviteDTO
		Code string `json:"code"`
	}{toInviteDTO(inv), h.manager.Invite(ctx, inv.ID, secret, inv.ExpiresAt)})
}

// DeleteInvite handles DELETE /api/v1/admin/links/invites/{id}.
func (h *LinksHandler) DeleteInvite(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid invite id")
		return
	}
	if err := h.store.DeleteInvite(r.Context(), id); err != nil {
		h.storeErr(w, r, err, "withdraw link invite")
		return
	}
	h.record(r, audit.ActionLinkInviteWithdraw, id.String(), nil)
	if h.manager != nil {
		h.manager.Kick()
	}
	respond.NoContent(w)
}

// Accept handles POST /api/v1/admin/links/accept {code, address}: use an
// invite, or the reply to one of ours.
func (h *LinksHandler) Accept(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	var body struct {
		Code    string `json:"code"`
		Address string `json:"address"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	code, err := link.ParseCode(body.Code)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), linkAcceptTime)
	defer cancel()
	res, err := h.manager.Accept(ctx, code, strings.TrimSpace(body.Address))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.record(r, audit.ActionLinkAccept, res.Peer.ID.String(), map[string]any{
		"name": res.Peer.Name, "fingerprint": res.Peer.Fingerprint.String(), "reply": code.Reply,
	})
	respond.Success(w, r, struct {
		Link linkDTO `json:"link"`
		// ReplyCode: their server couldn't be reached, so the admin sends
		// this back and that server connects here.
		ReplyCode string `json:"reply_code,omitempty"`
		Problem   string `json:"problem,omitempty"`
	}{toLinkDTO(res.Peer, nil), res.ReplyCode, res.Problem})
}

// fail answers for a code that can't be used.
func (h *LinksHandler) fail(w http.ResponseWriter, r *http.Request, err error) {
	failLink(w, r, h.logger, err)
}

func failLink(w http.ResponseWriter, r *http.Request, logger *slog.Logger, err error) {
	for _, e := range []struct {
		err       error
		status    int
		code, key string
	}{
		{link.ErrCodeInvalid, http.StatusUnprocessableEntity, "LINK_CODE_INVALID", "links.codeInvalid"},
		{link.ErrCodeExpired, http.StatusUnprocessableEntity, "LINK_CODE_EXPIRED", "links.codeExpired"},
		{link.ErrCodeOutpost, http.StatusUnprocessableEntity, "LINK_CODE_OUTPOST", "links.codeOutpost"},
		{link.ErrCodeServer, http.StatusUnprocessableEntity, "LINK_CODE_SERVER", "links.codeServer"},
		{link.ErrMainUnreachable, http.StatusConflict, "OUTPOST_MAIN_UNREACHABLE", "outposts.mainUnreachable"},
		{link.ErrOtherKind, http.StatusConflict, "LINK_OTHER_KIND", "links.otherKind"},
		{link.ErrHasMain, http.StatusConflict, "OUTPOST_HAS_MAIN", "outposts.hasMain"},
		{link.ErrCodeSelf, http.StatusUnprocessableEntity, "LINK_CODE_SELF", "links.codeSelf"},
		{link.ErrAddressInvalid, http.StatusUnprocessableEntity, "LINK_ADDRESS_INVALID", "links.theirAddressInvalid"},
		{link.ErrInviteInvalid, http.StatusConflict, "LINK_INVITE_USED", "links.inviteUsed"},
		{link.ErrNoWayIn, http.StatusConflict, "LINK_NO_WAY_IN", "links.noWayIn"},
		{link.ErrDisabled, http.StatusConflict, "LINK_DISABLED", "links.disabled"},
	} {
		if errors.Is(err, e.err) {
			respond.Fail(w, r, e.status, e.code, e.key, nil)
			return
		}
	}
	logger.WarnContext(r.Context(), "use link invite", "err", err)
	respond.Fail(w, r, http.StatusServiceUnavailable, "LINK_PEER_FAILED", "links.peerFailed", nil)
}

func (h *LinksHandler) storeErr(w http.ResponseWriter, r *http.Request, err error, msg string) {
	if errors.Is(err, link.ErrNotFound) {
		respond.NotFound(w, r)
		return
	}
	respond.ServerError(w, r, h.logger, err, msg)
}

// Approve handles POST /api/v1/admin/links/{id}/approve: let in a server that
// used one of our invites.
func (h *LinksHandler) Approve(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid link id")
		return
	}
	if err := h.store.Approve(r.Context(), id); err != nil {
		h.storeErr(w, r, err, "approve link")
		return
	}
	p, err := h.store.Peer(r.Context(), id)
	if err != nil {
		h.storeErr(w, r, err, "approve link")
		return
	}
	h.record(r, audit.ActionLinkApprove, id.String(), map[string]any{"name": p.Name, "fingerprint": p.Fingerprint.String()})
	h.manager.Kick()
	respond.Success(w, r, toLinkDTO(p, nil))
}

// Update handles PATCH /api/v1/admin/links/{id} {label, addresses}.
func (h *LinksHandler) Update(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid link id")
		return
	}
	var body struct {
		Label     *string   `json:"label"`
		Addresses *[]string `json:"addresses"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	cur, err := h.server(r.Context(), id)
	if err != nil {
		h.storeErr(w, r, err, "update link")
		return
	}
	label, addrs := cur.Label, orEmpty(cur.Addresses)
	if body.Label != nil {
		label = link.CleanName(*body.Label)
	}
	if body.Addresses != nil {
		addrs = []string{}
		for _, a := range *body.Addresses {
			if strings.TrimSpace(a) == "" {
				continue
			}
			n, err := link.NormalizeAddress(a)
			if err != nil {
				respond.Fail(w, r, http.StatusUnprocessableEntity, "LINK_ADDRESS_INVALID", "links.addressInvalid", map[string]any{"address": a})
				return
			}
			addrs = append(addrs, n)
		}
		if len(addrs) > maxLinkAddresses {
			respond.Fail(w, r, http.StatusUnprocessableEntity, "VALIDATION", "links.tooManyAddresses", map[string]any{"max": maxLinkAddresses})
			return
		}
	}
	p, err := h.store.Update(r.Context(), id, label, addrs)
	if err != nil {
		h.storeErr(w, r, err, "update link")
		return
	}
	h.record(r, audit.ActionLinkUpdate, id.String(), map[string]any{"name": p.DisplayName(), "addresses": p.Addresses})
	h.manager.Kick()
	respond.Success(w, r, toLinkDTO(p, nil))
}

// Delete handles DELETE /api/v1/admin/links/{id}: turn a request down, or end
// a link. Their server is refused from then on.
func (h *LinksHandler) Delete(w http.ResponseWriter, r *http.Request) {
	if !h.ready(w, r) {
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid link id")
		return
	}
	p, err := h.server(r.Context(), id)
	if err == nil {
		p, err = h.store.Remove(r.Context(), id)
	}
	if err != nil {
		h.storeErr(w, r, err, "remove link")
		return
	}
	h.record(r, audit.ActionLinkRemove, id.String(), map[string]any{"name": p.DisplayName(), "fingerprint": p.Fingerprint.String(), "was": p.Status})
	h.manager.Kick()
	respond.NoContent(w)
}
