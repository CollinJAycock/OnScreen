package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
)

type fakeKeeper struct {
	caretaker uuid.UUID
	shelf     linkshare.Shelf
	sees      itemlabel.Filter
	rules     *linkshare.Rules
	pinErr    error
	picks     []linkshare.Pick
	lists     []uuid.UUID
	rest      int
	at        []string
	pins      map[uuid.UUID]bool
	saw       []string
	labels    []string
	newDisks  int
}

func (k *fakeKeeper) Shelf(_ context.Context, _ uuid.UUID, sees itemlabel.Filter) (linkshare.Shelf, error) {
	k.sees = sees
	return k.shelf, nil
}
func (k *fakeKeeper) Title(_ context.Context, _, item uuid.UUID, caretaker bool, _ itemlabel.Filter) (linkshare.TitleState, error) {
	return linkshare.TitleState{Total: 1, Pinned: k.pins[item], CanPin: caretaker}, nil
}
func (k *fakeKeeper) Caretaker(_ context.Context, person uuid.UUID) (bool, error) {
	return person == k.caretaker, nil
}
func (k *fakeKeeper) SetRules(_ context.Context, r linkshare.Rules) error {
	if r.Bytes != nil && *r.Bytes < 1<<30 {
		return linkshare.ErrRules
	}
	k.rules = &r
	return nil
}
func (k *fakeKeeper) Picks(context.Context, uuid.UUID, itemlabel.Filter) ([]linkshare.Pick, error) {
	if k.picks == nil {
		return nil, linkshare.ErrOffline
	}
	return k.picks, nil
}
func (k *fakeKeeper) Pin(_ context.Context, _, item uuid.UUID) error {
	if k.pinErr == nil {
		k.pins[item] = true
	}
	return k.pinErr
}
func (k *fakeKeeper) TakeOff(_ context.Context, _, item uuid.UUID) error {
	k.pins[item] = false
	return k.pinErr
}
func (k *fakeKeeper) TakeOffUnpicked(context.Context, uuid.UUID) error {
	k.rest++
	return nil
}
func (k *fakeKeeper) UnpinPlaylist(_ context.Context, _, list uuid.UUID) error {
	k.lists = append(k.lists, list)
	return k.pinErr
}
func (k *fakeKeeper) LabelDevice(_ context.Context, _ uuid.UUID, label string) (bool, error) {
	k.labels = append(k.labels, label)
	return true, nil
}
func (k *fakeKeeper) ForgetDevice(context.Context, uuid.UUID) (bool, error) { return false, nil }
func (k *fakeKeeper) NewDisk(context.Context) error                         { k.newDisks++; return nil }
func (k *fakeKeeper) SawAt(_ context.Context, person uuid.UUID, address string) {
	k.at = append(k.at, address)
}
func (k *fakeKeeper) AtHome(context.Context) (linkshare.HomeInfo, error) {
	return linkshare.HomeInfo{Addresses: []string{"http://192.168.1.20:7070"}, Misses: []linkshare.Miss{{Device: "TV"}}}, nil
}
func (k *fakeKeeper) Prove(_ context.Context, person uuid.UUID, address, nonce string) (string, bool) {
	return "proof of " + nonce, person == k.caretaker && address == "http://192.168.1.20:7070"
}
func (k *fakeKeeper) Saw(_ context.Context, platform, name, address, _ string) {
	k.saw = append(k.saw, platform+"|"+name+"|"+address)
}

type everyLibrary struct{}

func (everyLibrary) CanAccessLibrary(context.Context, uuid.UUID, uuid.UUID, bool) (bool, error) {
	return true, nil
}
func (everyLibrary) AllowedLibraryIDs(context.Context, uuid.UUID, bool) (map[uuid.UUID]struct{}, error) {
	return nil, nil
}

func TestShelf(t *testing.T) {
	anna, ben, film := uuid.New(), uuid.New(), uuid.New()
	main := link.Peer{ID: uuid.New(), Name: "Main", Kind: link.KindMain, Status: link.StatusActive, Addresses: []string{"tv.example.com:7369"}}
	store := newFakeLinkStore(main)
	k := &fakeKeeper{caretaker: anna, pins: map[uuid.UUID]bool{}, shelf: linkshare.Shelf{
		Devices: []linkshare.ShelfDevice{{ID: uuid.New(), Name: "LG TV", Address: "192.168.1.7"}}}}
	manager := &fakeLinkManager{}
	h := NewShelfHandler(k, store, manager, &mockItemMedia{item: &media.Item{ID: film, Type: "movie"}}, everyLibrary{}, slog.Default())
	r := chi.NewRouter()
	r.Use(h.NoteDevice)
	r.Get("/shelf", h.Get)
	r.Get("/hello", h.Hello)
	r.Put("/rules", h.SetRules)
	r.Put("/pins/{id}", h.Pin)
	r.Delete("/pins/{id}", h.Unpin)
	r.Delete("/pins/playlists/{id}", h.UnpinPlaylist)
	r.Delete("/unpicked", h.UnpinRest)
	r.Patch("/devices/{id}", h.LabelDevice)
	r.Delete("/devices/{id}", h.ForgetDevice)
	r.Put("/main", h.SetMain)
	r.Delete("/main", h.Disconnect)
	r.Post("/disk", h.NewDisk)
	call := func(who uuid.UUID, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "192.168.1.9:5000"
		req.Header.Set("X-Client-Capabilities", "videoDecoder=h264")
		req.Header.Set("User-Agent", "Roku/DVP-14.5")
		if who != uuid.Nil {
			claims := &auth.Claims{UserID: who}
			if path == "/shelf" {
				claims.BlockedLabels, claims.Hidden = []string{"not:x"}, []string{linkshare.LabelAway}
			}
			req = req.WithContext(middleware.WithClaims(req.Context(), claims))
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	if code, _ := call(uuid.Nil, "GET", "/shelf", ""); code != http.StatusUnauthorized {
		t.Errorf("signed out: %d", code)
	}
	if len(k.saw) != 0 {
		t.Errorf("a device of nobody was noted: %v", k.saw)
	}
	for who, caretaker := range map[uuid.UUID]bool{anna: true, ben: false} {
		code, got := call(who, "GET", "/shelf", "")
		var v struct{ Data shelfDTO }
		if err := json.Unmarshal([]byte(got), &v); err != nil || code != http.StatusOK {
			t.Fatalf("%d %s", code, got)
		}
		// Addresses in the home, and the main server's, are for the one who looks after it.
		if v.Data.Caretaker != caretaker || (v.Data.Addresses != nil) != caretaker || (v.Data.Devices[0].Address != "") != caretaker || v.Data.Main != "Main" {
			t.Errorf("caretaker %v: %s", caretaker, got)
		}
		if (v.Data.Home != nil) != caretaker || caretaker && (len(v.Data.Home.Addresses) != 1 || v.Data.Home.Misses[0].Device != "TV") {
			t.Errorf("caretaker %v, where it is: %+v", caretaker, v.Data.Home)
		}
		if v.Data.Picks != nil {
			t.Error("there are picks, and nobody could be asked about them")
		}
		if len(k.sees.Blocked) != 1 {
			t.Errorf("the page leaves out %v: it is about what isn't kept, too", k.sees.Blocked)
		}
	}
	if len(k.saw) != 2 || k.saw[0] != "roku|Roku|192.168.1.9" || len(k.at) != 2 || k.at[0] != "http://example.com" {
		t.Errorf("devices: %v at %v", k.saw, k.at)
	}
	if code, got := call(uuid.Nil, "GET", "/hello?nonce=12&at=http://192.168.1.20:7070&person="+anna.String(), ""); code != http.StatusOK || !strings.Contains(got, `"proof":"proof of 12"`) {
		t.Errorf("an app asks who it is: %d %s", code, got)
	}
	if code, _ := call(uuid.Nil, "GET", "/hello?nonce=12", ""); code != http.StatusBadRequest {
		t.Errorf("for nobody: %d", code)
	}
	if code, _ := call(uuid.Nil, "GET", "/hello?nonce=12&at=http://192.168.1.66:7070&person="+anna.String(), ""); code != http.StatusNotFound {
		t.Errorf("for another address: %d", code)
	}

	k.picks = []linkshare.Pick{{ShelfTitle: linkshare.ShelfTitle{ID: film, Title: "Lost", Type: "show"}, Total: 9, Here: 3}, {ShelfTitle: linkshare.ShelfTitle{Title: "Trip"}, Playlist: true}}
	if _, got := call(anna, "GET", "/shelf", ""); !strings.Contains(got, `"title":"Lost","type":"show","total":9,"kept":3`) || !strings.Contains(got, `"title":"Trip","type":"playlist"`) {
		t.Errorf("the picks: %s", got)
	}
	if _, got := call(ben, "GET", "/shelf", ""); !strings.Contains(got, `"picks":null`) {
		t.Errorf("somebody else sees the picks: %s", got)
	}

	dev, pin, list := "/devices/"+uuid.NewString(), "/pins/"+film.String(), uuid.New()
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/rules", `{"bytes":2147483648}`}, {"PATCH", dev, `{"label":"Bedroom"}`}, {"DELETE", dev, ""},
		{"PUT", "/main", `{"address":"new.example.com"}`}, {"POST", "/disk", ""}, {"DELETE", "/main", ""},
		{"PUT", pin, ""}, {"DELETE", pin, ""}, {"DELETE", "/pins/playlists/" + list.String(), ""}, {"DELETE", "/unpicked", ""},
	} {
		if code, got := call(ben, c.method, c.path, c.body); code != http.StatusForbidden || !strings.Contains(got, "NOT_CARETAKER") {
			t.Errorf("%s %s by somebody else: %d %s", c.method, c.path, code, got)
		}
	}
	if k.rules != nil || k.labels != nil || len(k.pins) != 0 || k.lists != nil || k.rest != 0 || k.newDisks != 0 || len(store.peers) != 1 || store.peers[main.ID].Addresses[0] != "tv.example.com:7369" {
		t.Fatal("somebody else changed something")
	}
	if code, _ := call(anna, "PUT", "/rules", `{"bytes":2147483648,"kbps":5000}`); code != http.StatusNoContent || *k.rules.Bytes != 2<<30 || *k.rules.Kbps != 5000 || k.rules.From != nil {
		t.Errorf("rules: %d %+v", code, k.rules)
	}
	if code, _ := call(anna, "PUT", "/rules", `{"bytes":5}`); code != http.StatusUnprocessableEntity {
		t.Errorf("a limit that makes no sense: %d", code)
	}
	if code, _ := call(anna, "PATCH", dev, `{"label":"Bedroom"}`); code != http.StatusNoContent || len(k.labels) != 1 {
		t.Errorf("a name: %d %v", code, k.labels)
	}
	if code, _ := call(anna, "PATCH", dev, `not json`); code != http.StatusBadRequest {
		t.Errorf("no name: %d", code)
	}
	if code, _ := call(anna, "DELETE", dev, ""); code != http.StatusNotFound {
		t.Errorf("no such device: %d", code)
	}
	if code, got := call(anna, "PUT", "/main", `{"address":"new.example.com"}`); code != http.StatusNoContent || store.peers[main.ID].Addresses[0] != "new.example.com:7369" {
		t.Errorf("another address: %d %s %v", code, got, store.peers[main.ID].Addresses)
	}
	if code, _ := call(anna, "PUT", "/main", `{"address":"http://x/y"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("an address that isn't one: %d", code)
	}
	if code, _ := call(anna, "PUT", "/main", `{"address":""}`); code != http.StatusNoContent || len(store.peers[main.ID].Addresses) != 0 {
		t.Errorf("back to its own addresses: %d", code)
	}

	if code, got := call(anna, "PUT", pin, ""); code != http.StatusOK || !strings.Contains(got, `"pinned":true`) {
		t.Errorf("pin: %d %s", code, got)
	}
	if code, _ := call(anna, "DELETE", "/pins/playlists/"+list.String(), ""); code != http.StatusNoContent || len(k.lists) != 1 || k.lists[0] != list {
		t.Errorf("a playlist: %d %v", code, k.lists)
	}
	if code, got := call(anna, "DELETE", pin, ""); code != http.StatusNoContent || k.pins[film] {
		t.Errorf("take off: %d %s", code, got)
	}
	if code, _ := call(anna, "DELETE", "/unpicked", ""); code != http.StatusNoContent || k.rest != 1 {
		t.Errorf("take the rest off: %d", code)
	}
	for err, want := range map[error]string{linkshare.ErrOffline: "409 OUTPOST_OFFLINE", linkshare.ErrTooManyPins: "409 TOO_MANY_PINS", linkshare.ErrNotPinnable: "404 NOT_FOUND", errors.New("x"): "500 "} {
		k.pinErr = err
		code, got := call(anna, "PUT", pin, "")
		if status, name, _ := strings.Cut(want, " "); !strings.Contains(got, name) || status != strconv.Itoa(code) {
			t.Errorf("%v: %d %s, want %s", err, code, got, want)
		}
	}

	if code, _ := call(anna, "DELETE", "/main", ""); code != http.StatusNoContent || len(store.peers) != 0 {
		t.Errorf("disconnect: %d, %d left", code, len(store.peers))
	}
}

type fakePinner struct {
	pinned map[string]bool
	err    error
}

func (f *fakePinner) MyOutposts(_ context.Context, _ uuid.UUID, what linkshare.Pin) ([]linkshare.MyOutpost, error) {
	return []linkshare.MyOutpost{{Name: "Cabin", Pinned: f.pinned[what.Item.String()+what.Playlist.String()]}}, nil
}
func (f *fakePinner) PinFor(_ context.Context, _, _ uuid.UUID, what linkshare.Pin, on bool) error {
	if f.err == nil {
		f.pinned[what.Item.String()+what.Playlist.String()] = on
	}
	return f.err
}

func TestOutpostPins(t *testing.T) {
	anna, ben := uuid.New(), uuid.New()
	mine, everybodys, smart, theirs := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	own := func(u uuid.UUID) (p gen.Collection) {
		p.UserID.Bytes, p.UserID.Valid, p.Type = u, true, "playlist"
		return p
	}
	lists := map[uuid.UUID]gen.Collection{mine: own(anna), theirs: own(ben), everybodys: {Type: "playlist"}, smart: {Type: "smart_playlist"}}
	f := &fakePinner{pinned: map[string]bool{}}
	h := NewOutpostPinsHandler(f, func(_ context.Context, id uuid.UUID) (gen.Collection, error) { return lists[id], nil }, slog.Default())
	r := chi.NewRouter()
	r.Get("/outposts", h.Mine)
	r.Put("/outposts/{id}/pins/{kind}/{what}", h.Pin)
	r.Delete("/outposts/{id}/pins/{kind}/{what}", h.Unpin)
	call := func(method, path string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: anna}))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	at := "/outposts/" + uuid.NewString() + "/pins/"
	for path, want := range map[string]int{
		"items/" + uuid.NewString(): 204, "playlists/" + mine.String(): 204, "playlists/" + everybodys.String(): 204,
		"playlists/" + theirs.String(): 404, "playlists/" + smart.String(): 404, "playlists/" + uuid.NewString(): 404,
		"users/" + anna.String(): 404, "items/x": 400,
	} {
		if code, got := call("PUT", at+path); code != want {
			t.Errorf("%s: %d %s, want %d", path, code, got, want)
		}
	}
	if _, got := call("GET", "/outposts?playlist="+mine.String()); !strings.Contains(got, `"pinned":true`) {
		t.Errorf("%s", got)
	}
	if code, _ := call("DELETE", at+"playlists/"+mine.String()); code != http.StatusNoContent {
		t.Errorf("unpin: %d", code)
	}
	if _, got := call("GET", "/outposts?playlist="+mine.String()); !strings.Contains(got, `"pinned":false`) {
		t.Errorf("%s", got)
	}
	if code, _ := call("GET", "/outposts?item=x"); code != http.StatusBadRequest {
		t.Errorf("no such id: %d", code)
	}
	for err, want := range map[error]int{linkshare.ErrNotPinnable: 404, linkshare.ErrTooManyPins: 409, errors.New("x"): 500} {
		f.err = err
		if code, _ := call("PUT", at+"items/"+uuid.NewString()); code != want {
			t.Errorf("%v: %d, want %d", err, code, want)
		}
	}
}
