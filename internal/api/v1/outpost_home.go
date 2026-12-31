package v1

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/netip"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
)

// OutpostHomes knows where outposts are in their homes. *linkshare.Share satisfies it.
type OutpostHomes interface {
	Homes(ctx context.Context, person uuid.UUID) ([]linkshare.Home, error)
	Tried(ctx context.Context, person, outpost uuid.UUID, d linkshare.HomeDevice, address string) (bool, error)
}

// OutpostHomeHandler tells the apps of a household, on the main server, where its outpost is in
// the home.
type OutpostHomeHandler struct {
	homes OutpostHomes
	// from is the public address that each outpost is connected from right now.
	from   func(ctx context.Context) map[uuid.UUID]netip.Addr
	logger *slog.Logger
}

// NewOutpostHomeHandler builds it.
func NewOutpostHomeHandler(h OutpostHomes, from func(ctx context.Context) map[uuid.UUID]netip.Addr, logger *slog.Logger) *OutpostHomeHandler {
	return &OutpostHomeHandler{homes: h, from: from, logger: logger}
}

// ConnectedFrom reads from a manager where the outposts are connected from.
func ConnectedFrom(m LinkManager) func(ctx context.Context) map[uuid.UUID]netip.Addr {
	return func(ctx context.Context) map[uuid.UUID]netip.Addr {
		out := map[uuid.UUID]netip.Addr{}
		for _, p := range m.Status(ctx).Peers {
			if a, err := netip.ParseAddr(p.Address); err == nil && p.Connected && !p.Outbound {
				out[p.ID] = a.Unmap()
			}
		}
		return out
	}
}

// sameHome reports whether two devices reach this server from the same home, by the address
// that the internet knows it by. nil: that can't be told. A home has one IPv4 address, or a
// part of an IPv6 one.
func sameHome(a, b netip.Addr) *bool {
	a, b = a.Unmap(), b.Unmap()
	if !link.IsPublicIP(a) || !link.IsPublicIP(b) || a.Is4() != b.Is4() {
		return nil
	}
	same := a == b
	if a.Is6() {
		p, _ := a.Prefix(56)
		same = p.Contains(b)
	}
	return &same
}

func (h *OutpostHomeHandler) near(r *http.Request, from map[uuid.UUID]netip.Addr, outpost uuid.UUID) *bool {
	me, err := netip.ParseAddr(audit.ClientIP(r))
	box, ok := from[outpost]
	if err != nil || !ok {
		return nil
	}
	return sameHome(me, box)
}

type outpostHomeDTO struct {
	ID        uuid.UUID `json:"id"`
	Name      string    `json:"name"`
	Addresses []string  `json:"addresses"`
	// Key is what the outpost proves with that it is this one, to this person; see Hello.
	Key string `json:"key"`
	// Near: the caller is in the same home. nil: that can't be told.
	Near *bool `json:"near"`
}

// Get handles GET /api/v1/outposts/home: the outposts of the caller's household, and where
// they are in the home.
func (h *OutpostHomeHandler) Get(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	homes, err := h.homes.Homes(r.Context(), claims.UserID)
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "list the outposts of a household")
		return
	}
	out := []outpostHomeDTO{}
	if len(homes) > 0 {
		from := h.from(r.Context())
		for _, o := range homes {
			out = append(out, outpostHomeDTO{ID: o.ID, Name: o.Name, Addresses: o.Addresses, Key: o.Key, Near: h.near(r, from, o.ID)})
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	respond.Success(w, r, out)
}

// Tried handles POST /api/v1/outposts/{id}/tried: the caller looked for the outpost in the home.
// If it couldn't reach it there, whoever looks after the box sees that. Away from home it means
// nothing, and isn't noted: where that can't be told, only for a device that never leaves.
func (h *OutpostHomeHandler) Tried(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid outpost id")
		return
	}
	var body struct {
		DeviceID string `json:"device_id"`
		Device   string `json:"device"`
		Address  string `json:"address"`
		Reached  bool   `json:"reached"`
		Stays    bool   `json:"stays"` // a TV
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if near := h.near(r, h.from(r.Context()), id); !body.Reached && (near == nil && !body.Stays || near != nil && !*near) {
		respond.NoContent(w)
		return
	}
	if body.Device == "" {
		body.Device = describeSessionClient(r).ClientName
	}
	ok, err := h.homes.Tried(r.Context(), claims.UserID, id, linkshare.HomeDevice{ID: body.DeviceID, Name: body.Device, Reached: body.Reached}, body.Address)
	switch {
	case err != nil:
		respond.ServerError(w, r, h.logger, err, "note whether an outpost was reached")
	case !ok:
		respond.NotFound(w, r)
	default:
		respond.NoContent(w)
	}
}
