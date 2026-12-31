package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/link"
)

type memLinkSettings struct {
	cfg  settings.LinksConfig
	kbps int
}

func (m *memLinkSettings) OutpostKbps(context.Context) int { return m.kbps }
func (m *memLinkSettings) SetOutpostKbps(_ context.Context, kbps int) error {
	m.kbps = kbps
	return nil
}

func (m *memLinkSettings) Links(context.Context) settings.LinksConfig { return m.cfg }
func (m *memLinkSettings) SetLinks(_ context.Context, c settings.LinksConfig) error {
	if c.ExternalPort < 0 || c.ExternalPort > 65535 {
		return settings.ErrInvalidLinksConfig
	}
	m.cfg = c
	return nil
}

type fakeLinkStore struct {
	peers   map[uuid.UUID]link.Peer
	invites map[uuid.UUID]link.Invite
}

func newFakeLinkStore(peers ...link.Peer) *fakeLinkStore {
	s := &fakeLinkStore{peers: map[uuid.UUID]link.Peer{}, invites: map[uuid.UUID]link.Invite{}}
	for _, p := range peers {
		s.peers[p.ID] = p
	}
	return s
}

func (s *fakeLinkStore) Peers(context.Context) ([]link.Peer, error) {
	var out []link.Peer
	for _, p := range s.peers {
		out = append(out, p)
	}
	return out, nil
}
func (s *fakeLinkStore) Peer(_ context.Context, id uuid.UUID) (link.Peer, error) {
	p, ok := s.peers[id]
	if !ok {
		return p, link.ErrNotFound
	}
	return p, nil
}
func (s *fakeLinkStore) Approve(_ context.Context, id uuid.UUID) error {
	p, ok := s.peers[id]
	if !ok || p.Status != link.StatusAwaitingApproval {
		return link.ErrNotFound
	}
	p.Status = link.StatusActive
	s.peers[id] = p
	return nil
}
func (s *fakeLinkStore) Update(_ context.Context, id uuid.UUID, label string, addrs []string) (link.Peer, error) {
	p := s.peers[id]
	p.Label, p.Addresses = label, addrs
	s.peers[id] = p
	return p, nil
}
func (s *fakeLinkStore) Remove(_ context.Context, id uuid.UUID) (link.Peer, error) {
	p, ok := s.peers[id]
	if !ok {
		return p, link.ErrNotFound
	}
	delete(s.peers, id)
	return p, nil
}
func (s *fakeLinkStore) CreateInvite(_ context.Context, _ link.Secret, _ uuid.UUID, exp time.Time) (link.Invite, error) {
	i := link.Invite{ID: uuid.New(), CreatedAt: time.Now(), ExpiresAt: exp}
	s.invites[i.ID] = i
	return i, nil
}
func (s *fakeLinkStore) OpenInvites(context.Context) ([]link.Invite, error) {
	var out []link.Invite
	for _, i := range s.invites {
		out = append(out, i)
	}
	return out, nil
}
func (s *fakeLinkStore) DeleteInvite(_ context.Context, id uuid.UUID) error {
	if _, ok := s.invites[id]; !ok {
		return link.ErrNotFound
	}
	delete(s.invites, id)
	return nil
}

type fakeLinkManager struct {
	kicks  int
	status link.Status
	accept func(link.Code, string) (link.Accepted, error)
}

func (m *fakeLinkManager) Fingerprint() link.Fingerprint      { return link.Fingerprint{0xab} }
func (m *fakeLinkManager) Status(context.Context) link.Status { return m.status }
func (m *fakeLinkManager) Kick()                              { m.kicks++ }
func (m *fakeLinkManager) Invite(_ context.Context, id uuid.UUID, s link.Secret, exp time.Time) string {
	return link.Code{InviteID: id, Secret: s, Expires: exp}.Encode()
}
func (m *fakeLinkManager) Accept(_ context.Context, c link.Code, typed string) (link.Accepted, error) {
	return m.accept(c, typed)
}

func linkReq(t *testing.T, fn http.HandlerFunc, method, id string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := withClaims(httptest.NewRequest(method, "/", bytes.NewReader(b)))
	rc := chi.NewRouteContext()
	rc.URLParams.Add("id", id)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rc))
	rec := httptest.NewRecorder()
	fn(rec, req)
	var env map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode: %v (%s)", err, rec.Body.String())
		}
	}
	return rec, env
}

func linkErrCode(env map[string]any) string {
	e, _ := env["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestLinks_GetMergesLiveState(t *testing.T) {
	up, waiting := uuid.New(), uuid.New()
	store := newFakeLinkStore(
		link.Peer{ID: up, Name: "Kim's server", Label: "Kim", Status: link.StatusActive},
		link.Peer{ID: waiting, Name: "Someone", Status: link.StatusAwaitingApproval})
	mgr := &fakeLinkManager{status: link.Status{Running: true, Addresses: []string{"home.example.net:7369"},
		Peers: []link.PeerStatus{{ID: up, Connected: true, RTTMillis: 21}}}}
	h := NewLinksHandler(&memLinkSettings{cfg: settings.LinksConfig{Enabled: true}}, store, mgr, "OnScreen", ":7400", slog.Default())
	rec := httptest.NewRecorder()
	h.Get(rec, withClaims(httptest.NewRequest(http.MethodGet, "/", nil)))
	var env struct{ Data linksDTO }
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	d := env.Data
	if d.ListenPort != 7400 || !d.Running || len(d.Reachable) != 1 || d.SuggestedName != "" || len(d.Links) != 2 {
		t.Fatalf("got %+v", d)
	}
	for _, l := range d.Links {
		if l.ID == up && (!l.Connected || l.Name != "Kim" || l.PeerName != "Kim's server" || l.RTTMillis != 21) {
			t.Errorf("connected link = %+v", l)
		}
		if l.ID == waiting && l.Connected {
			t.Errorf("a server waiting for approval shows as connected")
		}
	}
}

func TestLinks_SettingsAreChecked(t *testing.T) {
	cases := map[string]struct {
		body map[string]any
		code string
	}{
		"no name":          {map[string]any{"enabled": true}, "LINK_NAME_REQUIRED"},
		"private address":  {map[string]any{"enabled": true, "name": "x", "addresses": []string{"192.168.1.5"}}, "LINK_ADDRESS_LOCAL"},
		"provider address": {map[string]any{"enabled": true, "name": "x", "addresses": []string{"100.70.1.2"}}, "LINK_ADDRESS_LOCAL"},
		"local name":       {map[string]any{"enabled": true, "name": "x", "addresses": []string{"nas.local"}}, "LINK_ADDRESS_LOCAL"},
		"a page":           {map[string]any{"enabled": true, "name": "x", "addresses": []string{"https://home.example.net/films"}}, "LINK_ADDRESS_INVALID"},
		"not encrypted":    {map[string]any{"enabled": true, "name": "x", "addresses": []string{"http://home.example.net"}}, "LINK_ADDRESS_INVALID"},
		"at home":          {map[string]any{"enabled": true, "name": "x", "addresses": []string{"https://10.0.0.5"}}, "LINK_ADDRESS_LOCAL"},
		"too many":         {map[string]any{"name": "x", "addresses": []string{"a.example", "b.example", "c.example", "d.example", "e.example"}}, "VALIDATION"},
		"port":             {map[string]any{"name": "x", "external_port": 70000}, "VALIDATION"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			set, mgr := &memLinkSettings{}, &fakeLinkManager{}
			h := NewLinksHandler(set, newFakeLinkStore(), mgr, "", ":7369", slog.Default())
			rec, env := linkReq(t, h.UpdateSettings, http.MethodPut, "", c.body)
			if rec.Code != http.StatusUnprocessableEntity || linkErrCode(env) != c.code {
				t.Errorf("%d %q, want 422 %q", rec.Code, linkErrCode(env), c.code)
			}
			if set.cfg.Enabled || mgr.kicks != 0 {
				t.Error("saved anyway")
			}
		})
	}
	set, mgr := &memLinkSettings{}, &fakeLinkManager{}
	h := NewLinksHandler(set, newFakeLinkStore(), mgr, "", ":7369", slog.Default())
	rec, _ := linkReq(t, h.UpdateSettings, http.MethodPut, "", map[string]any{"enabled": true, "name": " Sam's\u202e server ", "accept": true, "addresses": []string{" Home.Example.net ", "", "https://Films.Example.net:443/"}})
	if rec.Code != http.StatusOK || set.cfg.Name != "Sam's server" || strings.Join(set.cfg.Addresses, " ") != "home.example.net https://films.example.net" || mgr.kicks != 1 {
		t.Errorf("%d %+v kicks=%d", rec.Code, set.cfg, mgr.kicks)
	}
}

func TestLinks_Invites(t *testing.T) {
	set, store, mgr := &memLinkSettings{}, newFakeLinkStore(), &fakeLinkManager{}
	h := NewLinksHandler(set, store, mgr, "", ":7369", slog.Default())
	if rec, env := linkReq(t, h.CreateInvite, http.MethodPost, "", nil); rec.Code != http.StatusConflict || linkErrCode(env) != "LINK_DISABLED" {
		t.Fatalf("while off: %d %v", rec.Code, env)
	}
	set.cfg.Enabled = true
	rec, env := linkReq(t, h.CreateInvite, http.MethodPost, "", nil)
	data, _ := env["data"].(map[string]any)
	text, _ := data["code"].(string)
	code, err := link.ParseCode(text)
	if rec.Code != http.StatusCreated || err != nil || code.InviteID.String() != data["id"] {
		t.Fatalf("%d %v %v", rec.Code, err, data)
	}
	if d := time.Until(code.Expires); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("expires in %s", d)
	}
	// The code can't be read again.
	get := httptest.NewRecorder()
	h.Get(get, withClaims(httptest.NewRequest(http.MethodGet, "/", nil)))
	if strings.Contains(get.Body.String(), "osl1-") {
		t.Error("the list shows an invite's code")
	}
	for range maxOpenInvites - 1 {
		linkReq(t, h.CreateInvite, http.MethodPost, "", nil)
	}
	if rec, env := linkReq(t, h.CreateInvite, http.MethodPost, "", nil); linkErrCode(env) != "LINK_TOO_MANY_INVITES" {
		t.Errorf("no limit: %d", rec.Code)
	}
	if rec, _ := linkReq(t, h.DeleteInvite, http.MethodDelete, code.InviteID.String(), nil); rec.Code != http.StatusNoContent {
		t.Errorf("withdraw: %d", rec.Code)
	}
	if rec, _ := linkReq(t, h.DeleteInvite, http.MethodDelete, code.InviteID.String(), nil); rec.Code != http.StatusNotFound {
		t.Errorf("withdraw again: %d", rec.Code)
	}
}

func TestLinks_AcceptSaysWhatWentWrong(t *testing.T) {
	good := link.Code{InviteID: uuid.New(), Expires: time.Now().Add(time.Hour)}.Encode()
	mgr := &fakeLinkManager{}
	h := NewLinksHandler(&memLinkSettings{cfg: settings.LinksConfig{Enabled: true}}, newFakeLinkStore(), mgr, "", ":7369", slog.Default())
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{link.ErrCodeExpired, 422, "LINK_CODE_EXPIRED"}, {link.ErrCodeSelf, 422, "LINK_CODE_SELF"}, {link.ErrInviteInvalid, 409, "LINK_INVITE_USED"},
		{link.ErrNoWayIn, 409, "LINK_NO_WAY_IN"}, {link.ErrAddressInvalid, 422, "LINK_ADDRESS_INVALID"}, {errors.New("boom"), 503, "LINK_PEER_FAILED"},
	} {
		mgr.accept = func(link.Code, string) (link.Accepted, error) { return link.Accepted{}, c.err }
		rec, env := linkReq(t, h.Accept, http.MethodPost, "", map[string]string{"code": good})
		if rec.Code != c.status || linkErrCode(env) != c.code {
			t.Errorf("%v: %d %q", c.err, rec.Code, linkErrCode(env))
		}
		if e, _ := env["error"].(map[string]any); strings.HasPrefix(e["message"].(string), "links.") {
			t.Errorf("%s has no text", c.code)
		}
	}
	if rec, env := linkReq(t, h.Accept, http.MethodPost, "", map[string]string{"code": "hello"}); rec.Code != 422 || linkErrCode(env) != "LINK_CODE_INVALID" {
		t.Errorf("garbage: %d %v", rec.Code, env)
	}
	mgr.accept = func(_ link.Code, typed string) (link.Accepted, error) {
		return link.Accepted{Peer: link.Peer{ID: uuid.New(), Name: "Kim " + typed, Status: link.StatusAwaitingPeer}, ReplyCode: "osl1-x", Problem: link.ReasonUnreachable}, nil
	}
	rec, env := linkReq(t, h.Accept, http.MethodPost, "", map[string]string{"code": good, "address": " 10.0.0.5 "})
	data, _ := env["data"].(map[string]any)
	if rec.Code != 200 || data["reply_code"] != "osl1-x" || data["link"].(map[string]any)["name"] != "Kim 10.0.0.5" {
		t.Errorf("%d %v", rec.Code, env)
	}
}

func TestLinks_ApproveUpdateRemove(t *testing.T) {
	id := uuid.New()
	store, mgr := newFakeLinkStore(link.Peer{ID: id, Name: "Kim", Status: link.StatusAwaitingApproval}), &fakeLinkManager{}
	h := NewLinksHandler(&memLinkSettings{}, store, mgr, "", ":7369", slog.Default())
	if rec, _ := linkReq(t, h.Approve, http.MethodPost, id.String(), nil); rec.Code != 200 || store.peers[id].Status != link.StatusActive {
		t.Fatalf("approve: %d", rec.Code)
	}
	if rec, _ := linkReq(t, h.Approve, http.MethodPost, id.String(), nil); rec.Code != 404 {
		t.Errorf("approve twice: %d", rec.Code)
	}
	if rec, _ := linkReq(t, h.Update, http.MethodPatch, id.String(), map[string]any{"addresses": []string{"10.0.0.5"}}); rec.Code != 200 || store.peers[id].Addresses[0] != "10.0.0.5:7369" {
		t.Errorf("address: %d %+v", rec.Code, store.peers[id])
	}
	if rec, _ := linkReq(t, h.Update, http.MethodPatch, id.String(), map[string]any{"label": "Kim upstairs"}); rec.Code != 200 || store.peers[id].Label != "Kim upstairs" || len(store.peers[id].Addresses) != 1 {
		t.Errorf("label: %d %+v", rec.Code, store.peers[id])
	}
	if rec, _ := linkReq(t, h.Delete, http.MethodDelete, id.String(), nil); rec.Code != 204 || len(store.peers) != 0 {
		t.Errorf("remove: %d", rec.Code)
	}
	if mgr.kicks != 4 {
		t.Errorf("kicks = %d, want 4", mgr.kicks)
	}
}

func TestLinks_UnreadableKeySaysSo(t *testing.T) {
	h := NewLinksHandler(&memLinkSettings{}, newFakeLinkStore(), nil, "", ":7369", slog.Default())
	for name, fn := range map[string]http.HandlerFunc{"get": h.Get, "settings": h.UpdateSettings, "invite": h.CreateInvite, "accept": h.Accept, "approve": h.Approve, "update": h.Update, "delete": h.Delete} {
		if rec, env := linkReq(t, fn, http.MethodPost, uuid.NewString(), nil); rec.Code != 503 || linkErrCode(env) != "LINK_KEY_UNREADABLE" {
			t.Errorf("%s: %d %v", name, rec.Code, env)
		}
	}
}
