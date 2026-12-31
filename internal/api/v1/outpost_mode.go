package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/link"
)

// ErrOutpostOffline is returned when signing in on an outpost needs the main server this time, and it
// can't be reached. The password was never entered here before, or was changed, or the
// account has two-factor sign-in.
var ErrOutpostOffline = errors.New("outpost: the main server is needed for this sign-in and can't be reached")

// Outpost states, for the first page.
const (
	outpostNew        = "new"        // no main server yet
	outpostConnecting = "connecting" // it can't be reached right now, or never was
	outpostCopying    = "copying"    // connected, and nobody can sign in yet
	outpostReady      = "ready"
)

// OutpostHandler is what an outpost has in place of the first-run setup: a page
// that asks for the code of its main server. Only on a server with OUTPOST=true.
type OutpostHandler struct {
	settings    LinkSettings
	store       LinkStore
	manager     LinkManager // nil when this server's key can't be read
	users       func(ctx context.Context) (int64, error)
	allowPublic bool
	logger      *slog.Logger
}

// NewOutpostHandler builds it. users counts the accounts here.
func NewOutpostHandler(s LinkSettings, store LinkStore, m LinkManager, users func(ctx context.Context) (int64, error), allowPublic bool, logger *slog.Logger) *OutpostHandler {
	return &OutpostHandler{settings: s, store: store, manager: m, users: users, allowPublic: allowPublic, logger: logger}
}

type outpostStatusDTO struct {
	State string `json:"state"`
	// Main is the name of the main server.
	Main string `json:"main,omitempty"`
	// Problem says why it can't be reached.
	Problem string `json:"problem,omitempty"`
	// Ended is the name of the main server that this was an outpost of before.
	Ended string `json:"ended,omitempty"`
}

func (h *OutpostHandler) status(ctx context.Context) (outpostStatusDTO, error) {
	peers, err := h.store.Peers(ctx)
	if err != nil {
		return outpostStatusDTO{}, err
	}
	ended := ""
	for _, p := range peers {
		if p.Kind != link.KindMain {
			continue
		}
		if p.Status == link.StatusEnded {
			ended = p.Name
			continue
		}
		out := outpostStatusDTO{State: outpostConnecting, Main: p.Name}
		n, err := h.users(ctx)
		if err != nil {
			return outpostStatusDTO{}, err
		}
		if n > 0 {
			out.State = outpostReady
			return out, nil
		}
		if h.manager != nil {
			for _, live := range h.manager.Status(ctx).Peers {
				if live.ID == p.ID && live.Connected {
					out.State = outpostCopying
				} else if live.ID == p.ID {
					out.Problem = live.Problem
				}
			}
		}
		return out, nil
	}
	return outpostStatusDTO{State: outpostNew, Ended: ended}, nil
}

// Status handles GET /api/v1/outpost/status. It is open to anyone who can open the
// sign-in page, and says no more than that page has to.
func (h *OutpostHandler) Status(w http.ResponseWriter, r *http.Request) {
	st, err := h.status(r.Context())
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "read outpost status")
		return
	}
	respond.Success(w, r, st)
}

// Connect handles POST /api/v1/outpost/connect: the setup code from the admin of the
// main server. As with the first-run setup of an ordinary server, only somebody on
// the local network can do it, and only while there is no main server.
func (h *OutpostHandler) Connect(w http.ResponseWriter, r *http.Request) {
	switch {
	case !firstRunOriginAllowed(r):
		respond.Fail(w, r, http.StatusForbidden, "SETUP_CROSS_ORIGIN", "error.setup.crossOrigin", nil)
		return
	case !h.allowPublic && !isLocalPeer(r):
		respond.Fail(w, r, http.StatusForbidden, "SETUP_LOCAL_ONLY", "error.setup.localOnly", nil)
		return
	case !h.allowPublic && !setupHostAllowed(r):
		respond.Fail(w, r, http.StatusForbidden, "SETUP_LOCAL_HOST_ONLY", "error.setup.localHostOnly", nil)
		return
	}
	var body struct {
		Code    string `json:"code"`
		Address string `json:"address"`
		// Name is what the admin of the main server sees.
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	st, err := h.status(r.Context())
	if err != nil {
		respond.ServerError(w, r, h.logger, err, "read outpost status")
		return
	}
	if st.State != outpostNew {
		respond.Fail(w, r, http.StatusConflict, "OUTPOST_HAS_MAIN", "outposts.hasMain", nil)
		return
	}
	if h.manager == nil {
		respond.Fail(w, r, http.StatusConflict, "LINK_KEY_UNREADABLE", "links.keyUnreadable", nil)
		return
	}
	code, err := link.ParseCode(body.Code)
	if err != nil {
		failLink(w, r, h.logger, err)
		return
	}
	if name := link.CleanName(body.Name); name != "" {
		if err := h.settings.SetLinks(r.Context(), settings.LinksConfig{Enabled: true, Name: name}); err != nil {
			respond.ServerError(w, r, h.logger, err, "keep the outpost's name")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), linkAcceptTime)
	defer cancel()
	res, err := h.manager.Accept(ctx, code, strings.TrimSpace(body.Address))
	if err != nil {
		failLink(w, r, h.logger, err)
		return
	}
	h.logger.InfoContext(r.Context(), "outpost: connected to its main server", "main", res.Peer.Name)
	h.manager.Kick()
	respond.Success(w, r, outpostStatusDTO{State: outpostConnecting, Main: res.Peer.Name})
}
