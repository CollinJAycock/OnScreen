package v1

import (
	"context"
	"encoding/json"
	"fmt"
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
	homes []linkshare.Home
	tried []string
}

func (f *fakeHomes) Homes(context.Context, uuid.UUID) ([]linkshare.Home, error) { return f.homes, nil }
func (f *fakeHomes) Tried(_ context.Context, _, outpost uuid.UUID, d linkshare.HomeDevice, address string) (bool, error) {
	if outpost != f.homes[0].ID {
		return false, nil
	}
	f.tried = append(f.tried, fmt.Sprintf("%s|%s|%s|%v", d.ID, d.Name, address, d.Reached))
	return true, nil
}

func TestSameHome(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		a, b string
		want *bool
	}{
		{"8.8.4.7", "8.8.4.7", &yes}, {"8.8.4.7", "::ffff:8.8.4.7", &yes}, {"8.8.4.7", "8.8.4.8", &no},
		{"2a00:1450:1:100::7", "2a00:1450:1:1ff::9", &yes}, {"2a00:1450:1:100::7", "2a00:1450:1:200::7", &no},
		{"8.8.4.7", "2a00:1450::7", nil}, {"192.168.1.2", "192.168.1.3", nil}, {"8.8.4.7", "10.0.0.1", nil}, {"8.8.4.7", "", nil}, {"100.74.1.1", "100.80.2.2", nil},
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
	mgr := &fakeLinkManager{status: link.Status{Peers: []link.PeerStatus{{ID: box, Connected: true, Address: "8.8.4.7"}}}}
	h := NewOutpostHomeHandler(homes, ConnectedFrom(mgr), slog.Default())
	r := chi.NewRouter()
	r.Get("/home", h.Get)
	r.Post("/{id}/tried", h.Tried)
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
	for from, want := range map[string]string{"8.8.4.7": "true", "8.8.4.99": "false", "192.168.1.2": "null"} {
		code, got := call(from, "GET", "/home", "")
		var v struct{ Data []outpostHomeDTO }
		if err := json.Unmarshal([]byte(got), &v); err != nil || code != http.StatusOK || len(v.Data) != 1 || v.Data[0].Name != "Cabin" || !strings.Contains(got, `"near":`+want) {
			t.Errorf("from %s: %d %s, want near %s", from, code, got, want)
		}
	}
	tried := "/" + box.String() + "/tried"
	try := func(from, more string) string {
		t.Helper()
		homes.tried = nil
		code, got := call(from, "POST", tried, `{"device_id":"abcdefgh","address":"http://192.168.1.20:7070"`+more+`}`)
		if code != http.StatusNoContent {
			t.Errorf("from %s with %s: %d %s", from, more, code, got)
		}
		return strings.Join(homes.tried, " ")
	}
	const noted = "abcdefgh|Roku|http://192.168.1.20:7070|false"
	for _, c := range []struct{ what, from, more, want string }{
		{"at home", "8.8.4.7", "", noted}, {"away", "8.8.4.99", "", ""}, {"a TV, away", "8.8.4.99", `,"stays":true`, ""},
		{"nobody knows", "192.168.1.2", "", ""}, {"nobody knows, and it is a TV", "192.168.1.2", `,"stays":true`, noted},
		{"it has a name", "8.8.4.7", `,"device":"LG TV"`, "abcdefgh|LG TV|http://192.168.1.20:7070|false"},
		{"it has reached it", "192.168.1.2", `,"reached":true`, "abcdefgh|Roku|http://192.168.1.20:7070|true"},
	} {
		if got := try(c.from, c.more); got != c.want {
			t.Errorf("%s: noted %q, want %q", c.what, got, c.want)
		}
	}
	if code, _ := call("8.8.4.7", "POST", tried, "x"); code != http.StatusBadRequest {
		t.Errorf("not a request: %d", code)
	}
	mgr.status.Peers[0].Connected = false
	if _, got := call("8.8.4.7", "GET", "/home", ""); !strings.Contains(got, `"near":null`) {
		t.Errorf("while it is offline: %s", got)
	}
}
