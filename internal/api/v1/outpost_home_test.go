package v1

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
)

type fakeHomes struct {
	homes  []linkshare.Home
	missed []string
}

func (f *fakeHomes) Homes(context.Context, uuid.UUID) ([]linkshare.Home, error) { return f.homes, nil }
func (f *fakeHomes) Missed(_ context.Context, _, outpost uuid.UUID, device, address string) (bool, error) {
	if outpost != f.homes[0].ID {
		return false, nil
	}
	f.missed = append(f.missed, device+"|"+address)
	return true, nil
}

func TestSameHome(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		a, b string
		want *bool
	}{
		{"203.0.113.7", "203.0.113.7", &yes}, {"203.0.113.7", "::ffff:203.0.113.7", &yes}, {"203.0.113.7", "203.0.113.8", &no},
		{"2001:db8:1:100::7", "2001:db8:1:1ff::9", &yes}, {"2001:db8:1:100::7", "2001:db8:1:200::7", &no},
		{"203.0.113.7", "2001:db8::7", nil}, {"192.168.1.2", "192.168.1.3", nil}, {"203.0.113.7", "10.0.0.1", nil}, {"203.0.113.7", "", nil},
	} {
		a, _ := netip.ParseAddr(c.a)
		b, _ := netip.ParseAddr(c.b)
		got := sameHome(a, b)
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%s and %s: %v", c.a, c.b, got)
		}
	}
}

func TestOutpostHome(t *testing.T) {
	box := uuid.New()
	homes := &fakeHomes{homes: []linkshare.Home{{ID: box, Name: "Cabin", Key: "ab", Addresses: []string{"http://192.168.1.20:7070"}}}}
	mgr := &fakeLinkManager{status: link.Status{Peers: []link.PeerStatus{{ID: box, Connected: true, Address: "203.0.113.7"}}}}
	h := NewOutpostHomeHandler(homes, ConnectedFrom(mgr), slog.Default())
	r := chi.NewRouter()
	r.Get("/home", h.Get)
	r.Post("/{id}/missed", h.Missed)
	call := func(from, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = from + ":5000"
		req.Header.Set("User-Agent", "Roku/DVP-14.5")
		if from != "198.51.100.1" {
			req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uuid.New()}))
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	if code, _ := call("198.51.100.1", "GET", "/home", ""); code != http.StatusUnauthorized {
		t.Errorf("signed out: %d", code)
	}
	for from, want := range map[string]string{"203.0.113.7": "true", "203.0.113.99": "false", "192.168.1.2": "null"} {
		code, got := call(from, "GET", "/home", "")
		var v struct{ Data []outpostHomeDTO }
		if err := json.Unmarshal([]byte(got), &v); err != nil || code != http.StatusOK || len(v.Data) != 1 || v.Data[0].Name != "Cabin" || !strings.Contains(got, `"near":`+want) {
			t.Errorf("from %s: %d %s, want near %s", from, code, got, want)
		}
	}
	missed := "/" + box.String() + "/missed"
	body := `{"address":"http://192.168.1.20:7070"}`
	for _, from := range []string{"203.0.113.99", "192.168.1.2"} { // away, or nobody knows
		if code, _ := call(from, "POST", missed, body); code != http.StatusNoContent || homes.missed != nil {
			t.Errorf("from %s: %d, and noted %v", from, code, homes.missed)
		}
	}
	if code, _ := call("203.0.113.7", "POST", missed, body); code != http.StatusNoContent || len(homes.missed) != 1 || homes.missed[0] != "Roku|http://192.168.1.20:7070" {
		t.Errorf("at home: %d %v", code, homes.missed)
	}
	if code, _ := call("203.0.113.7", "POST", missed, "x"); code != http.StatusBadRequest {
		t.Errorf("not a request: %d", code)
	}
	mgr.status.Peers[0].Connected = false
	if _, got := call("203.0.113.7", "GET", "/home", ""); !strings.Contains(got, `"near":null`) {
		t.Errorf("while it is offline: %s", got)
	}
}
