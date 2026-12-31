package v1

import (
	"context"
	"encoding/json"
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

type fakeOutposts struct {
	*fakeLinkStore
	homes map[uuid.UUID]link.Household
	terms map[uuid.UUID]link.OutpostTerms
	fail  error
}

func (f *fakeOutposts) Terms(context.Context) (map[uuid.UUID]link.OutpostTerms, error) {
	return f.terms, nil
}

func (f *fakeOutposts) SetLockDays(_ context.Context, id uuid.UUID, days int) error {
	t := f.terms[id]
	t.LockDays = days
	f.terms[id] = t
	return nil
}

func (f *fakeOutposts) SetWithheld(_ context.Context, id uuid.UUID, libraries []uuid.UUID) error {
	t := f.terms[id]
	t.Withheld = libraries
	f.terms[id] = t
	return nil
}

func (f *fakeOutposts) KeepableLibraries(context.Context) ([]link.OutpostLibrary, error) {
	return []link.OutpostLibrary{{Name: "Films", Type: "movie"}}, nil
}

func (f *fakeOutposts) CreateOutpostInvite(_ context.Context, _ link.Secret, _ uuid.UUID, expires time.Time, h link.Household) (link.Invite, error) {
	if f.fail != nil {
		return link.Invite{}, f.fail
	}
	i := link.Invite{ID: uuid.New(), Kind: link.KindOutpost, ExpiresAt: expires}
	f.invites[i.ID], f.homes[i.ID] = i, h
	return i, nil
}

func (f *fakeOutposts) SetHousehold(_ context.Context, id uuid.UUID, h link.Household) error {
	if f.fail != nil {
		return f.fail
	}
	f.homes[id] = h
	return nil
}

func (f *fakeOutposts) Households(context.Context) (map[uuid.UUID][]link.OutpostAccount, error) {
	out := map[uuid.UUID][]link.OutpostAccount{}
	for id, h := range f.homes {
		for _, a := range h.Accounts {
			out[id] = append(out[id], link.OutpostAccount{ID: a, Username: "anna", Profiles: 2, Caretaker: a == h.Caretaker})
		}
	}
	return out, nil
}

func (f *fakeOutposts) Candidates(context.Context) ([]link.OutpostAccount, error) {
	return []link.OutpostAccount{{Username: "cleo"}}, nil
}

type fakeSetup struct{ err error }

func (f *fakeSetup) SetupCode(context.Context, uuid.UUID, link.Secret, time.Time) (string, error) {
	return "OSL1-code", f.err
}

func outpostRouter(t *testing.T, enabled bool, peers ...link.Peer) (*fakeOutposts, *fakeSetup, func(method, path, body string) (int, string)) {
	t.Helper()
	store := &fakeOutposts{fakeLinkStore: newFakeLinkStore(peers...), homes: map[uuid.UUID]link.Household{}, terms: map[uuid.UUID]link.OutpostTerms{}}
	setup := &fakeSetup{}
	h := NewLinksHandler(&memLinkSettings{cfg: settings.LinksConfig{Enabled: enabled, Accept: true, Name: "Main"}}, store, &fakeLinkManager{}, "Main", ":7369", slog.Default()).
		WithOutposts(store, setup)
	r := chi.NewRouter()
	r.Get("/links", h.Get)
	r.Patch("/links/{id}", h.Update)
	r.Delete("/links/{id}", h.Delete)
	r.Get("/outposts", h.Outposts)
	r.Post("/outposts/codes", h.CreateSetupCode)
	r.Put("/outposts/speed", h.SetOutpostSpeed)
	r.Put("/links/settings", h.UpdateSettings)
	r.Patch("/outposts/{id}", h.UpdateOutpost)
	r.Delete("/outposts/{id}", h.DeleteOutpost)
	return store, setup, func(method, path, body string) (int, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
}

func TestOutposts_SetupCode(t *testing.T) {
	anna := uuid.New()
	store, setup, call := outpostRouter(t, true)
	body := `{"accounts":["` + anna.String() + `"],"caretaker":"` + anna.String() + `"}`
	code, got := call("POST", "/outposts/codes", body)
	if code != http.StatusCreated || !strings.Contains(got, "OSL1-code") {
		t.Fatalf("%d %s", code, got)
	}
	var view struct{ Data outpostsDTO }
	if code, got = call("GET", "/outposts", ""); code != http.StatusOK || json.Unmarshal([]byte(got), &view) != nil || len(view.Data.Codes) != 1 {
		t.Fatalf("%d %s", code, got)
	}
	if a := view.Data.Codes[0].Accounts; len(a) != 1 || a[0].ID != anna || !a[0].Caretaker || a[0].Profiles != 2 {
		t.Errorf("the code is for %+v", a)
	}
	if len(view.Data.People) != 1 || view.Data.People[0].Username != "cleo" {
		t.Errorf("who can be chosen: %+v", view.Data.People)
	}
	if strings.Contains(got, "OSL1-code") {
		t.Error("the code is shown again")
	}
	if _, got = call("GET", "/links", ""); !strings.Contains(got, `"invites":[]`) {
		t.Errorf("a setup code is among the invites for other servers: %s", got)
	}

	// No code that can't work, and nothing left of it.
	setup.err = link.ErrNoWayIn
	if code, got = call("POST", "/outposts/codes", body); code != http.StatusConflict || !strings.Contains(got, "OUTPOST_NOT_REACHABLE") || len(store.invites) != 1 {
		t.Errorf("%d %s, %d codes", code, got, len(store.invites))
	}
	setup.err = nil
	for err, want := range map[error]string{link.ErrNoAccounts: "OUTPOST_NO_ACCOUNTS", link.ErrAccount: "OUTPOST_ACCOUNT_INVALID"} {
		store.fail = err
		if code, got = call("POST", "/outposts/codes", body); code != http.StatusUnprocessableEntity || !strings.Contains(got, want) {
			t.Errorf("%v: %d %s, want 422 %s", err, code, got, want)
		}
	}
	_, _, off := outpostRouter(t, false)
	if code, got = off("POST", "/outposts/codes", body); code != http.StatusConflict || !strings.Contains(got, "LINK_DISABLED") {
		t.Errorf("while linked servers are off: %d %s", code, got)
	}
}

// Outposts and other admins' servers are kept in one table, but each set of
// endpoints knows only its own.
func TestOutposts_ApartFromLinkedServers(t *testing.T) {
	cabin := link.Peer{ID: uuid.New(), Name: "Cabin", Kind: link.KindOutpost, Status: link.StatusActive}
	kim := link.Peer{ID: uuid.New(), Name: "Kim", Kind: link.KindServer, Status: link.StatusActive}
	store, _, call := outpostRouter(t, true, cabin, kim)
	anna, ben := uuid.New(), uuid.New()
	store.homes[cabin.ID] = link.Household{Accounts: []uuid.UUID{anna}}

	if _, got := call("GET", "/outposts", ""); !strings.Contains(got, "Cabin") || strings.Contains(got, "Kim") {
		t.Errorf("outposts: %s", got)
	}
	if _, got := call("GET", "/links", ""); strings.Contains(got, "Cabin") || !strings.Contains(got, "Kim") {
		t.Errorf("links: %s", got)
	}
	for _, c := range []struct{ method, path string }{
		{"PATCH", "/links/" + cabin.ID.String()}, {"DELETE", "/links/" + cabin.ID.String()},
		{"PATCH", "/outposts/" + kim.ID.String()}, {"DELETE", "/outposts/" + kim.ID.String()}, {"DELETE", "/outposts/" + uuid.NewString()},
	} {
		if code, got := call(c.method, c.path, `{"label":"x"}`); code != http.StatusNotFound {
			t.Errorf("%s %s: %d %s, want 404", c.method, c.path, code, got)
		}
	}

	code, got := call("PATCH", "/outposts/"+cabin.ID.String(), `{"label":"Lake house","accounts":["`+ben.String()+`"],"caretaker":null}`)
	if h := store.homes[cabin.ID]; code != http.StatusOK || !strings.Contains(got, "Lake house") || len(h.Accounts) != 1 || h.Accounts[0] != ben || h.Caretaker != uuid.Nil {
		t.Errorf("%d %s, household %+v", code, got, h)
	}
	if code, _ = call("PATCH", "/outposts/"+cabin.ID.String(), `{"label":"Lake"}`); code != http.StatusOK || store.homes[cabin.ID].Accounts[0] != ben {
		t.Errorf("a new name alone: %d, household %+v; want it as it was", code, store.homes[cabin.ID])
	}
	if code, _ = call("DELETE", "/outposts/"+cabin.ID.String(), ""); code != http.StatusNoContent || len(store.peers) != 1 {
		t.Errorf("remove: %d, %d left", code, len(store.peers))
	}
}

// What the admin sets about the files an outpost keeps, and what it says about itself.
func TestOutposts_Terms(t *testing.T) {
	cabin := link.Peer{ID: uuid.New(), Name: "Cabin", Kind: link.KindOutpost, Status: link.StatusActive}
	store, _, call := outpostRouter(t, true, cabin)
	store.terms[cabin.ID] = link.OutpostTerms{LockDays: 60, Report: []byte(`{"titles":12}`)}
	if _, got := call("GET", "/outposts", ""); !strings.Contains(got, `"lock_days":60`) || !strings.Contains(got, `"report":{"titles":12}`) ||
		!strings.Contains(got, `"withheld":[]`) || !strings.Contains(got, `"name":"Films"`) {
		t.Errorf("%s", got)
	}
	films := uuid.New()
	if code, got := call("PATCH", "/outposts/"+cabin.ID.String(), `{"lock_days":0,"withheld":["`+films.String()+`"]}`); code != http.StatusOK ||
		store.terms[cabin.ID].LockDays != 0 || len(store.terms[cabin.ID].Withheld) != 1 {
		t.Errorf("%d %s", code, got)
	}
	for _, days := range []string{"-1", "4000"} {
		if code, _ := call("PATCH", "/outposts/"+cabin.ID.String(), `{"lock_days":`+days+`}`); code != http.StatusUnprocessableEntity {
			t.Errorf("%s days: %d", days, code)
		}
	}
	if code, got := call("PUT", "/outposts/speed", `{"kbps":20000}`); code != http.StatusNoContent {
		t.Errorf("speed: %d %s", code, got)
	}
	if code, _ := call("PUT", "/outposts/speed", `{"kbps":5}`); code != http.StatusUnprocessableEntity {
		t.Errorf("a speed that makes no sense: %d", code)
	}
	// Saving the other settings leaves it as it is.
	if code, got := call("PUT", "/links/settings", `{"enabled":true,"name":"Main"}`); code != http.StatusOK {
		t.Errorf("settings: %d %s", code, got)
	}
	if _, got := call("GET", "/outposts", ""); !strings.Contains(got, `"kbps":20000`) {
		t.Errorf("the speed is gone: %s", got)
	}
}
