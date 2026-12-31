package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
)

// ShelfKeeper is what an outpost keeps on its disk. *linkshare.Keeper satisfies it.
type ShelfKeeper interface {
	Shelf(ctx context.Context, viewer uuid.UUID, sees itemlabel.Filter) (linkshare.Shelf, error)
	Title(ctx context.Context, person, item uuid.UUID, caretaker bool, sees itemlabel.Filter) (linkshare.TitleState, error)
	Caretaker(ctx context.Context, person uuid.UUID) (bool, error)
	SetRules(ctx context.Context, r linkshare.Rules) error
	Picks(ctx context.Context, caretaker uuid.UUID, sees itemlabel.Filter) ([]linkshare.Pick, error)
	Pin(ctx context.Context, caretaker, item uuid.UUID) error
	TakeOff(ctx context.Context, caretaker, item uuid.UUID) error
	TakeOffUnpicked(ctx context.Context, caretaker uuid.UUID) error
	UnpinPlaylist(ctx context.Context, caretaker, playlist uuid.UUID) error
	LabelDevice(ctx context.Context, id uuid.UUID, label string) (bool, error)
	ForgetDevice(ctx context.Context, id uuid.UUID) (bool, error)
	NewDisk(ctx context.Context) error
	Saw(ctx context.Context, platform, name, address, caps string)
	SawAt(ctx context.Context, person uuid.UUID, address string)
	AtHome(ctx context.Context) (linkshare.HomeInfo, error)
	Prove(ctx context.Context, person uuid.UUID, address, nonce string) (string, bool)
}

// ShelfHandler serves an outpost's page about itself: what it keeps, for anybody of the
// household, and its settings and picks, for the one who looks after it.
type ShelfHandler struct {
	keeper  ShelfKeeper
	store   LinkStore
	manager LinkManager
	media   ItemMediaService
	access  LibraryAccessChecker
	logger  *slog.Logger
}

// NewShelfHandler builds it.
func NewShelfHandler(k ShelfKeeper, store LinkStore, m LinkManager, media ItemMediaService, access LibraryAccessChecker, logger *slog.Logger) *ShelfHandler {
	return &ShelfHandler{keeper: k, store: store, manager: m, media: media, access: access, logger: logger}
}

// NoteDevice notes what the devices in the home can play. Every app says so with its
// requests for titles; a question on behalf of another device (a Chromecast) doesn't
// come as one of those.
func (h *ShelfHandler) NoteDevice(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := middleware.ClaimsFromContext(r.Context())
		if caps := r.Header.Get("X-Client-Capabilities"); caps != "" && r.Method == http.MethodGet && claims != nil {
			c := describeSessionClient(r)
			address := ""
			if c.IP != nil {
				address = c.IP.String()
			}
			h.keeper.Saw(r.Context(), c.Platform, c.ClientName, address, caps)
			if r.TLS == nil {
				h.keeper.SawAt(r.Context(), claims.UserID, "http://"+r.Host)
			}
		}
		next.ServeHTTP(w, r)
	})
}

type shelfTitleDTO struct {
	ID      uuid.UUID `json:"id"`
	Title   string    `json:"title"`
	Type    string    `json:"type"`
	Parent  string    `json:"parent,omitempty"`
	Season  *int32    `json:"season,omitempty"`
	Number  *int32    `json:"number,omitempty"`
	Year    *int32    `json:"year,omitempty"`
	Size    int64     `json:"size"`
	Done    int64     `json:"done"`
	Watched bool      `json:"watched,omitempty"`
	// Unpicked: it is here, and neither picked nor taken off.
	Unpicked bool   `json:"unpicked,omitempty"`
	Problem  string `json:"problem,omitempty"`
}

func toShelfTitle(t linkshare.ShelfTitle) shelfTitleDTO {
	return shelfTitleDTO{ID: t.ID, Title: t.Title, Type: t.Type, Parent: t.Parent, Season: t.Season, Number: t.Number, Year: t.Year,
		Size: t.Size, Done: t.Done, Watched: t.Watched, Unpicked: t.Unpicked, Problem: t.Problem}
}

func toShelfTitles(in []linkshare.ShelfTitle) []shelfTitleDTO {
	out := make([]shelfTitleDTO, len(in))
	for i, t := range in {
		out[i] = toShelfTitle(t)
	}
	return out
}

// pickDTO is something that was picked: a title, with how much of it is here, or a playlist.
type pickDTO struct {
	ID     uuid.UUID `json:"id"`
	Title  string    `json:"title"`
	Type   string    `json:"type"` // "playlist" too; "" when it isn't known here right now
	Parent string    `json:"parent,omitempty"`
	Season *int32    `json:"season,omitempty"`
	Number *int32    `json:"number,omitempty"`
	Year   *int32    `json:"year,omitempty"`
	Total  int       `json:"total"`
	Kept   int       `json:"kept"`
}

func toPicks(in []linkshare.Pick) []pickDTO {
	out := make([]pickDTO, len(in))
	for i, p := range in {
		out[i] = pickDTO{ID: p.ID, Title: p.Title, Type: p.Type, Parent: p.Parent, Season: p.Season, Number: p.Number, Year: p.Year, Total: p.Total, Kept: p.Here}
		if p.Playlist {
			out[i].Type = "playlist"
		}
	}
	return out
}

type shelfDeviceDTO struct {
	ID       uuid.UUID       `json:"id"`
	Name     string          `json:"name"`
	Label    string          `json:"label"`
	Platform string          `json:"platform"`
	Address  string          `json:"address"`
	SeenAt   time.Time       `json:"seen_at"`
	Fails    []shelfTitleDTO `json:"fails"`
}

// Hello handles GET /api/v1/outpost/hello?person=&at=&nonce=: an app that is signed in on the
// main server asks whether this is the outpost of its household. at is the address it has.
func (h *ShelfHandler) Hello(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	person, err := uuid.Parse(q.Get("person"))
	if err != nil {
		respond.BadRequest(w, r, "invalid person")
		return
	}
	proof, ok := h.keeper.Prove(r.Context(), person, q.Get("at"), q.Get("nonce"))
	if !ok {
		respond.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond.Success(w, r, map[string]string{"proof": proof})
}

type shelfHomeDTO struct {
	// Addresses are where devices in the home reach it.
	Addresses []string `json:"addresses"`
	// Secure: it speaks HTTPS, and the apps don't find it by themselves.
	Secure bool `json:"secure,omitempty"`
	// Misses are the ones that couldn't.
	Misses []linkshare.Miss `json:"misses"`
}

type shelfRulesDTO struct {
	Bytes *int64 `json:"bytes"`
	From  *int16 `json:"from"`
	Until *int16 `json:"until"`
	Kbps  *int32 `json:"kbps"`
}

type shelfDTO struct {
	Kept         []shelfTitleDTO  `json:"kept"`
	Waiting      []shelfTitleDTO  `json:"waiting"`
	Left         []shelfTitleDTO  `json:"left"`
	Hidden       int              `json:"hidden"`
	HiddenBytes  int64            `json:"hidden_bytes"`
	Titles       int              `json:"titles"`
	Bytes        int64            `json:"bytes"`
	Room         int64            `json:"room"`
	WaitingCount int              `json:"waiting_count"`
	WaitingBytes int64            `json:"waiting_bytes"`
	LeftCount    int              `json:"left_count"`
	Unpicked     int              `json:"unpicked"`
	UnpickedSize int64            `json:"unpicked_bytes"`
	Copying      *shelfTitleDTO   `json:"copying,omitempty"`
	Active       bool             `json:"active"` // something is being copied
	Speed        int64            `json:"speed"`  // bytes a second
	Paused       bool             `json:"paused"` // not at this hour
	Rules        shelfRulesDTO    `json:"rules"`
	Offline      bool             `json:"offline"`
	Since        *time.Time       `json:"since,omitempty"`
	Locked       bool             `json:"locked"`
	LockDays     int              `json:"lock_days"`
	Problem      string           `json:"problem,omitempty"`
	Converts     *linkshare.Speed `json:"converts,omitempty"`
	Devices      []shelfDeviceDTO `json:"devices"`
	// Caretaker: the viewer looks after the box, and may change its settings.
	Caretaker bool `json:"caretaker"`
	// Main and Addresses are the main server. Addresses only for the caretaker.
	Main      string   `json:"main"`
	Addresses []string `json:"addresses,omitempty"`
	// Picks is what was picked, for the caretaker. nil: that can't be asked right now.
	Picks []pickDTO `json:"picks"`
	// Home is for the caretaker.
	Home *shelfHomeDTO `json:"home,omitempty"`
}

func (h *ShelfHandler) main(ctx context.Context) (link.Peer, error) {
	peers, err := h.store.Peers(ctx)
	if err != nil {
		return link.Peer{}, err
	}
	for _, p := range peers {
		if p.Kind == link.KindMain && p.Status != link.StatusEnded {
			return p, nil
		}
	}
	return link.Peer{}, link.ErrNotFound
}

// Get handles GET /api/v1/outpost/shelf.
func (h *ShelfHandler) Get(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	sees := itemlabel.Filter{Blocked: claims.BlockedLabels, Allowed: claims.AllowedLabels}
	// Also while it is offline: what is missing then is what this page is about.
	s, err := h.keeper.Shelf(r.Context(), claims.UserID, sees)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "describe the outpost")
		return
	}
	caretaker, err := h.keeper.Caretaker(r.Context(), claims.UserID)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "look up the caretaker")
		return
	}
	out := shelfDTO{Kept: toShelfTitles(s.Kept), Waiting: toShelfTitles(s.Waiting), Left: toShelfTitles(s.Left), Hidden: s.Hidden, HiddenBytes: s.HiddenBytes,
		Titles: s.Titles, Bytes: s.Bytes, Room: s.Room, WaitingCount: s.WaitingCount, WaitingBytes: s.WaitingBytes, LeftCount: s.LeftCount, Unpicked: s.Unpicked, UnpickedSize: s.UnpickedBytes,
		Active: s.Work.Item != uuid.Nil, Speed: s.Work.Speed, Paused: !s.Copying, Rules: rulesOf(s.Rules),
		Offline: s.Offline, Locked: s.Locked, LockDays: s.LockDays, Problem: s.Problem, Caretaker: caretaker, Devices: []shelfDeviceDTO{}}
	if s.Working != nil {
		out.Copying = &toShelfTitles([]linkshare.ShelfTitle{*s.Working})[0]
	}
	if s.Offline && !s.Since.IsZero() {
		out.Since = &s.Since
	}
	if !s.Converts.At.IsZero() {
		out.Converts = &s.Converts
	}
	for _, d := range s.Devices {
		dto := shelfDeviceDTO{ID: d.ID, Name: d.Name, Label: d.Label, Platform: d.Platform, SeenAt: d.SeenAt, Fails: toShelfTitles(d.Fails)}
		if caretaker {
			dto.Address = d.Address
		}
		out.Devices = append(out.Devices, dto)
	}
	if p, err := h.main(r.Context()); err == nil {
		out.Main = p.DisplayName()
		if caretaker {
			out.Addresses = orEmpty(p.Addresses)
		}
	}
	if caretaker {
		if picks, err := h.keeper.Picks(r.Context(), claims.UserID, sees); err == nil {
			out.Picks = toPicks(picks)
		}
		home, err := h.keeper.AtHome(r.Context())
		if err != nil {
			respond.ServerError(w, r, h.logger, err, "say where the outpost is")
			return
		}
		out.Home = &shelfHomeDTO{Addresses: orEmpty(home.Addresses), Secure: home.Secure, Misses: home.Misses}
		if out.Home.Misses == nil {
			out.Home.Misses = []linkshare.Miss{}
		}
	}
	respond.Success(w, r, out)
}

func rulesOf(r linkshare.Rules) shelfRulesDTO {
	return shelfRulesDTO{Bytes: r.Bytes, From: r.From, Until: r.Until, Kbps: r.Kbps}
}

// caretaker answers 403 for anybody but the one who looks after the box.
func (h *ShelfHandler) caretaker(w http.ResponseWriter, r *http.Request) bool {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return false
	}
	ok, err := h.keeper.Caretaker(r.Context(), claims.UserID)
	switch {
	case err != nil:
		respond.ServerError(w, r, h.logger, err, "look up the caretaker")
		return false
	case !ok:
		respond.Fail(w, r, http.StatusForbidden, "NOT_CARETAKER", "outposts.notCaretaker", nil)
		return false
	}
	return true
}

// SetRules handles PUT /api/v1/outpost/rules: the space, the hours and the speed.
func (h *ShelfHandler) SetRules(w http.ResponseWriter, r *http.Request) {
	if !h.caretaker(w, r) {
		return
	}
	var body shelfRulesDTO
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	err := h.keeper.SetRules(r.Context(), linkshare.Rules{Bytes: body.Bytes, From: body.From, Until: body.Until, Kbps: body.Kbps})
	switch {
	case errors.Is(err, linkshare.ErrRules):
		respond.Fail(w, r, http.StatusUnprocessableEntity, "VALIDATION", "outposts.rules", nil)
	case err != nil:
		respond.ServerError(w, r, h.logger, err, "save the outpost's settings")
	default:
		respond.NoContent(w)
	}
}

type titleStateDTO struct {
	Total   int   `json:"total"`
	Kept    int   `json:"kept"`
	Waiting bool  `json:"waiting"`
	Pinned  bool  `json:"pinned"`
	CanPin  bool  `json:"can_pin"`
	Size    int64 `json:"size,omitempty"`
}

// Title handles GET /api/v1/outpost/titles/{id}: whether a title is kept.
func (h *ShelfHandler) Title(w http.ResponseWriter, r *http.Request) {
	claims, id, ok := h.title(w, r)
	if !ok {
		return
	}
	h.respondTitle(w, r, claims, id)
}

func (h *ShelfHandler) title(w http.ResponseWriter, r *http.Request) (*auth.Claims, uuid.UUID, bool) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return nil, id, false
	}
	if _, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, id); !ok {
		return nil, id, false
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return nil, id, false
	}
	return claims, id, true
}

func (h *ShelfHandler) respondTitle(w http.ResponseWriter, r *http.Request, claims *auth.Claims, id uuid.UUID) {
	caretaker, err := h.keeper.Caretaker(r.Context(), claims.UserID)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "look up the caretaker")
		return
	}
	t, err := h.keeper.Title(r.Context(), claims.UserID, id, caretaker, itemlabel.Filter{Blocked: claims.BlockedLabels, Allowed: claims.AllowedLabels})
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "look up whether a title is kept")
		return
	}
	respond.Success(w, r, titleStateDTO(t))
}

func (h *ShelfHandler) pinErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, linkshare.ErrOffline):
		respond.Fail(w, r, http.StatusConflict, "OUTPOST_OFFLINE", "outposts.needsMain", nil)
	case errors.Is(err, linkshare.ErrTooManyPins):
		respond.Fail(w, r, http.StatusConflict, "TOO_MANY_PINS", "outposts.tooManyPins", nil)
	case errors.Is(err, linkshare.ErrNotPinnable), errors.Is(err, pgx.ErrNoRows):
		respond.NotFound(w, r)
	default:
		respond.ServerError(w, r, h.logger, err, "change what was picked")
	}
}

// Pin handles PUT /api/v1/outpost/pins/{id}: keep a title.
func (h *ShelfHandler) Pin(w http.ResponseWriter, r *http.Request) {
	if !h.caretaker(w, r) {
		return
	}
	claims, id, ok := h.title(w, r)
	if !ok {
		return
	}
	if err := h.keeper.Pin(r.Context(), claims.UserID, id); err != nil {
		h.pinErr(w, r, err)
		return
	}
	h.respondTitle(w, r, claims, id)
}

// takeOff has the caretaker take something off.
func (h *ShelfHandler) takeOff(w http.ResponseWriter, r *http.Request, do func(caretaker uuid.UUID) error) {
	if !h.caretaker(w, r) {
		return
	}
	if err := do(middleware.ClaimsFromContext(r.Context()).UserID); err != nil {
		h.pinErr(w, r, err)
		return
	}
	respond.NoContent(w)
}

// Unpin handles DELETE /api/v1/outpost/pins/{id}: it is deleted here. It can also be a title
// that is gone from the main server for now, or that they may not see any more.
func (h *ShelfHandler) Unpin(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	h.takeOff(w, r, func(caretaker uuid.UUID) error { return h.keeper.TakeOff(r.Context(), caretaker, id) })
}

// UnpinRest handles DELETE /api/v1/outpost/unpicked: what is here and isn't picked any more.
func (h *ShelfHandler) UnpinRest(w http.ResponseWriter, r *http.Request) {
	h.takeOff(w, r, func(caretaker uuid.UUID) error { return h.keeper.TakeOffUnpicked(r.Context(), caretaker) })
}

// UnpinPlaylist handles DELETE /api/v1/outpost/pins/playlists/{id}: a playlist that was picked
// on the main server, by its id there.
func (h *ShelfHandler) UnpinPlaylist(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid playlist id")
		return
	}
	h.takeOff(w, r, func(caretaker uuid.UUID) error { return h.keeper.UnpinPlaylist(r.Context(), caretaker, id) })
}

var errBadBody = errors.New("invalid request body")

func (h *ShelfHandler) device(w http.ResponseWriter, r *http.Request, change func(id uuid.UUID) (bool, error)) {
	if !h.caretaker(w, r) {
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid device id")
		return
	}
	switch ok, err := change(id); {
	case errors.Is(err, errBadBody):
		respond.BadRequest(w, r, "invalid request body")
	case err != nil:
		respond.ServerError(w, r, h.logger, err, "change a device")
	case !ok:
		respond.NotFound(w, r)
	default:
		respond.NoContent(w)
	}
}

// LabelDevice handles PATCH /api/v1/outpost/devices/{id} {label}.
func (h *ShelfHandler) LabelDevice(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Label string `json:"label"`
	}
	bad := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
	h.device(w, r, func(id uuid.UUID) (bool, error) {
		if bad != nil {
			return false, errBadBody
		}
		return h.keeper.LabelDevice(r.Context(), id, body.Label)
	})
}

// ForgetDevice handles DELETE /api/v1/outpost/devices/{id}: it no longer counts, until it
// is used again.
func (h *ShelfHandler) ForgetDevice(w http.ResponseWriter, r *http.Request) {
	h.device(w, r, func(id uuid.UUID) (bool, error) { return h.keeper.ForgetDevice(r.Context(), id) })
}

// SetMain handles PUT /api/v1/outpost/main {address}: where the main server is now. It
// has to be the same server: the outpost goes by its key.
func (h *ShelfHandler) SetMain(w http.ResponseWriter, r *http.Request) {
	if !h.caretaker(w, r) {
		return
	}
	var body struct {
		Address string `json:"address"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	p, err := h.main(r.Context())
	if err != nil {
		h.storeErr(w, r, err)
		return
	}
	addresses := []string{}
	if a := strings.TrimSpace(body.Address); a != "" {
		n, err := link.NormalizeAddress(a)
		if err != nil {
			respond.Fail(w, r, http.StatusUnprocessableEntity, "LINK_ADDRESS_INVALID", "links.addressInvalid", map[string]any{"address": a})
			return
		}
		addresses = append(addresses, n)
	}
	if _, err := h.store.Update(r.Context(), p.ID, p.Label, addresses); err != nil {
		h.storeErr(w, r, err)
		return
	}
	h.logger.InfoContext(r.Context(), "outpost: the main server's address was changed", "address", addresses)
	h.manager.Kick()
	respond.NoContent(w)
}

func (h *ShelfHandler) storeErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, link.ErrNotFound) {
		respond.NotFound(w, r)
		return
	}
	respond.ServerError(w, r, h.logger, err, "change the main server")
}

// Disconnect handles DELETE /api/v1/outpost/main: leave the main server. Everything here
// goes with it.
func (h *ShelfHandler) Disconnect(w http.ResponseWriter, r *http.Request) {
	if !h.caretaker(w, r) {
		return
	}
	p, err := h.main(r.Context())
	if err == nil {
		_, err = h.store.Remove(r.Context(), p.ID)
	}
	if err != nil {
		h.storeErr(w, r, err)
		return
	}
	h.logger.InfoContext(r.Context(), "outpost: disconnected by its caretaker", "main", p.DisplayName())
	h.manager.Kick()
	respond.NoContent(w)
}

// NewDisk handles POST /api/v1/outpost/disk: go on with an empty disk.
func (h *ShelfHandler) NewDisk(w http.ResponseWriter, r *http.Request) {
	if !h.caretaker(w, r) {
		return
	}
	if err := h.keeper.NewDisk(r.Context()); err != nil {
		respond.ServerError(w, r, h.logger, err, "start over with a disk")
		return
	}
	respond.NoContent(w)
}
