package api

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/library"
)

// linkedAllowed are the routes that change something, or open a file, and work
// on a linked server's titles as on any other.
var linkedAllowed = []string{
	// This server's own records about a title.
	"POST /api/v1/items/{id}/bookmarks",
	"POST /api/v1/items/{id}/dismiss-continue-watching",
	"POST /api/v1/items/{id}/favorite",
	"DELETE /api/v1/items/{id}/favorite",
	"POST /api/v1/items/{id}/issues",
	"PUT /api/v1/items/{id}/labels",
	"PUT /api/v1/items/{id}/playback-rate",
	"PUT /api/v1/items/{id}/progress",
	"PUT /api/v1/items/{id}/rating",
	"DELETE /api/v1/items/{id}/rating",
	"PUT /api/v1/items/{id}/reading-progress",
	"PUT /api/v1/items/{id}/watch-status",
	"DELETE /api/v1/items/{id}/watch-status",
	"POST /api/v1/items/{id}/watched",
	"DELETE /api/v1/items/{id}/watched",
	// Only answers a question.
	"POST /api/v1/items/{id}/playback-decision",
	// Its name, and removing it from this server.
	"PATCH /api/v1/libraries/{id}",
	"DELETE /api/v1/libraries/{id}",
	// Files this server made, or that live only here.
	"GET /media/optimized/{id}",
	"GET /media/subtitles/{fileId}/external/{subId}",
}

// Every route about one library, title or file is either refused for linked
// servers or listed above: a new one has to be thought about.
func TestLinkedRefused_CoversEveryRoute(t *testing.T) {
	routes := allRoutes(t)
	for r := range linkedRefused {
		if !slices.Contains(routes, r) {
			t.Errorf("linkedRefused has %q, which is not a route", r)
		}
	}
	about := regexp.MustCompile(`^(POST|PUT|PATCH|DELETE) (/api/v1/(items|libraries|files|admin/items)/\{|/media/)|^GET /media/(stream|download|subtitles|optimized)/`)
	for _, r := range routes {
		_, refused := linkedRefused[r]
		allowed := slices.Contains(linkedAllowed, r)
		if refused && allowed {
			t.Errorf("%s is both refused and allowed", r)
		}
		if about.MatchString(r) && !refused && !allowed && !strings.HasSuffix(r, "*") {
			t.Errorf("%s: add it to linkedRefused, or to linkedAllowed if it works on a linked server's titles", r)
		}
	}
}

// The refusal has to happen inside the real router: the middleware only knows
// the route when it runs in a group.
func TestLinkedRefused_InTheRouter(t *testing.T) {
	linked, own, kims := uuid.New(), uuid.New(), uuid.New()
	var fail error
	downloads := false
	access := true
	router, _, tok := newTestRouterWith(t, t.TempDir(), func(h *Handlers) {
		h.Linked = linkedStub{func(id uuid.UUID) (uuid.UUID, bool, error) { return kims, id == linked, fail }, &downloads}
		fillHandlers(h)
		h.LibraryAccess = libraryAccessFunc(func(library uuid.UUID) (bool, error) { return library != kims || access, nil })
	})
	call := func(route, id string) (code int, body string) {
		method, path, _ := strings.Cut(route, " ")
		path = strings.ReplaceAll(path, "{"+linkedRefused[route]+"}", id)
		path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, "0")
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		defer func() {
			if recover() != nil { // the empty handler was reached
				code, body = 0, ""
			}
		}()
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	for route := range linkedRefused {
		if code, body := call(route, linked.String()); plays[route] != !strings.Contains(body, "LINKED_SERVER") || !plays[route] && code != http.StatusConflict {
			t.Errorf("%s on a linked server's: %d %s, want 409 LINKED_SERVER unless it plays", route, code, body)
		}
		if _, body := call(route, own.String()); strings.Contains(body, "LINKED_SERVER") {
			t.Errorf("%s on this server's own was refused", route)
		}
	}
	// Their admin allows downloads: then these work, and nothing else that didn't.
	downloads = true
	for route := range linkedRefused {
		if _, body := call(route, linked.String()); (plays[route] || taken[route]) != !strings.Contains(body, "LINKED_SERVER") {
			t.Errorf("%s when downloads are allowed: %s", route, body)
		}
	}
	// Who can't see the library isn't told that there is one.
	access = false
	for route := range linkedRefused {
		if code, body := call(route, linked.String()); code != http.StatusNotFound || strings.Contains(body, "LINKED_SERVER") {
			t.Errorf("%s without access: %d %s, want 404", route, code, body)
		}
	}
	access = true
	// Not knowing is not a yes.
	fail = errors.New("database is down")
	if code, _ := call("DELETE /api/v1/items/{id}", linked.String()); code != http.StatusInternalServerError {
		t.Errorf("when the lookup fails: %d, want 500", code)
	}
}

type linkedStub struct {
	of        func(id uuid.UUID) (uuid.UUID, bool, error)
	downloads *bool
}

func (s linkedStub) LibraryOf(_ context.Context, id uuid.UUID) (uuid.UUID, bool, error) {
	return s.of(id)
}
func (s linkedStub) MayDownload(context.Context, uuid.UUID) (bool, error) { return *s.downloads, nil }

type keptStub struct {
	id      uuid.UUID
	locked  bool
	offline bool
	err     error
}

func (k *keptStub) Kept(_ context.Context, id uuid.UUID) (bool, error) { return id == k.id, k.err }
func (k *keptStub) Locked() bool                                       { return k.locked }
func (k *keptStub) Offline() bool                                      { return k.offline }

// An outpost plays everything while its main server is there, and without it what it keeps.
// Nothing else about its titles is different from those of any linked server.
func TestKept_InTheRouter(t *testing.T) {
	kept, other := uuid.New(), uuid.New()
	stub := &keptStub{id: kept, offline: true}
	access := true
	router, _, tok := newTestRouterWith(t, t.TempDir(), func(h *Handlers) {
		h.Linked = linkedStub{func(uuid.UUID) (uuid.UUID, bool, error) { return uuid.New(), true, nil }, new(bool)}
		fillHandlers(h)
		h.Kept = stub
		h.LibraryAccess = libraryAccessFunc(func(uuid.UUID) (bool, error) { return access, nil })
	})
	// what a route answers: a code of ours, or "through" when its handler was reached.
	call := func(route string, id uuid.UUID) (got string) {
		method, path, _ := strings.Cut(route, " ")
		path = strings.ReplaceAll(path, "{"+linkedRefused[route]+"}", id.String())
		path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, "0")
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		defer func() {
			if recover() != nil {
				got = "through"
			}
		}()
		router.ServeHTTP(rec, req)
		if m := regexp.MustCompile(`"code":"([A-Z_]+)"`).FindStringSubmatch(rec.Body.String()); m != nil {
			return m[1]
		}
		return "through"
	}
	for route := range plays {
		if _, ok := linkedRefused[route]; !ok {
			t.Errorf("%s isn't a route that is refused otherwise", route)
		}
	}
	for route := range linkedRefused {
		wantKept, wantOther := "LINKED_SERVER", "LINKED_SERVER"
		if plays[route] {
			wantKept, wantOther = "through", "NOT_KEPT"
		}
		if got := call(route, kept); got != wantKept {
			t.Errorf("%s, kept: %s, want %s", route, got, wantKept)
		}
		if got := call(route, other); got != wantOther {
			t.Errorf("%s, not kept: %s, want %s", route, got, wantOther)
		}
	}
	const stream = "GET /media/stream/{id}"
	stub.offline = false
	if got := call(stream, other); got != "through" {
		t.Errorf("not kept, with the main server there: %s", got)
	}
	stub.offline, stub.locked = true, true
	if got := call(stream, kept); got != "OUTPOST_LOCKED" {
		t.Errorf("a locked outpost: %s", got)
	}
	stub.locked, access = false, false
	if got := call(stream, kept); got != "NOT_FOUND" {
		t.Errorf("without access to the library: %s", got)
	}
	access, stub.err = true, errors.New("database is down")
	if got := call(stream, kept); got != "INTERNAL" && got != "INTERNAL_ERROR" {
		t.Errorf("when it can't be told: %s", got)
	}
}

type libraryAccessFunc func(library uuid.UUID) (bool, error)

func (f libraryAccessFunc) CanAccessLibrary(_ context.Context, _, library uuid.UUID, _ bool) (bool, error) {
	return f(library)
}

func (f libraryAccessFunc) AllowedLibraryIDs(context.Context, uuid.UUID, bool) (map[uuid.UUID]struct{}, error) {
	return nil, nil
}

func TestHideLinked(t *testing.T) {
	for _, c := range []struct {
		app, agent string
		want       bool
	}{
		{"firetv", "okhttp/5.3.0", true},
		{"androidtv", "okhttp/5.3.0", false},
		{"", "okhttp/5.3.0", true}, // an Android app from before v3.3, maybe on a Fire TV
		{"", "Mozilla/5.0", false},
		{"", "Roku/DVP-15.0", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("User-Agent", c.agent)
		if c.app != "" {
			req.Header.Set(appHeader, c.app)
		}
		var got bool
		hideLinked(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = library.LinkedHidden(r.Context()) })).
			ServeHTTP(httptest.NewRecorder(), req)
		if got != c.want {
			t.Errorf("app %q agent %q: hidden = %v, want %v", c.app, c.agent, got, c.want)
		}
	}
}

// A linked library's pictures come from its own folder of the cache, to those
// who may see the library, and are fetched when they aren't there.
func TestRouter_LinkedArtwork(t *testing.T) {
	cache, lib, secret := t.TempDir(), uuid.New(), uuid.New()
	var pic bytes.Buffer
	if err := jpeg.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	put := func(rel string) {
		p := filepath.Join(cache, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, pic.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	item := uuid.NewString()
	var asked []string
	router, _, tok := newTestRouterWith(t, t.TempDir(), func(h *Handlers) {
		h.ArtworkRoots = func() []ArtworkRoot {
			return []ArtworkRoot{
				{LibraryID: lib, Paths: []string{cache}, IsPrivate: true, Linked: true},
				{LibraryID: secret, Paths: []string{cache}, IsPrivate: true, Linked: true},
			}
		}
		h.LibraryAccess = onlyLibrary(lib)
		h.LinkedArt = func(_ context.Context, rel string) error {
			asked = append(asked, rel)
			if strings.Contains(rel, "gone") {
				return errors.New("not there")
			}
			put(rel)
			return nil
		}
	})
	rel := "linked/" + lib.String() + "/" + item + "/poster-abc.jpg"
	if rec := artworkGet(t, router, tok, "/artwork/"+rel); rec.Code != http.StatusOK || !slices.Equal(asked, []string{rel}) {
		t.Errorf("first request: %d, asked for %v", rec.Code, asked)
	}
	if rec := artworkGet(t, router, tok, "/artwork/linked/"+lib.String()+"/"+item+"/gone-abc.jpg"); rec.Code != http.StatusNotFound {
		t.Errorf("a picture the other server doesn't have: %d, want 404", rec.Code)
	}

	// Without access to the library nothing is fetched or served, even when it's
	// already there.
	asked = nil
	rel = "linked/" + secret.String() + "/" + item + "/poster-abc.jpg"
	put(rel)
	for _, path := range []string{
		"/artwork/" + rel,
		// Nor by naming a library one may see on the way there.
		"/artwork/linked/" + lib.String() + "/../" + secret.String() + "/" + item + "/poster-abc.jpg",
		"/artwork/linked/" + lib.String() + "/..%2F" + secret.String() + "%2F" + item + "%2Fposter-abc.jpg",
	} {
		if rec := artworkGet(t, router, tok, path); rec.Code == http.StatusOK || len(asked) != 0 {
			t.Errorf("%s: %d, asked for %v", path, rec.Code, asked)
		}
	}
}

// onlyLibrary lets everybody see one library.
type onlyLibrary uuid.UUID

func (l onlyLibrary) CanAccessLibrary(_ context.Context, _, id uuid.UUID, _ bool) (bool, error) {
	return id == uuid.UUID(l), nil
}

func (l onlyLibrary) AllowedLibraryIDs(context.Context, uuid.UUID, bool) (map[uuid.UUID]struct{}, error) {
	return map[uuid.UUID]struct{}{uuid.UUID(l): {}}, nil
}
