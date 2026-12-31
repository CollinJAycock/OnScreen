package v1

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
)

type fakeSharing struct {
	now   linkshare.Sharing
	saved []linkshare.ShareSetting
	play  *linkshare.PlayLimits
	added uuid.UUID
	name  string
	err   error
}

func (f *fakeSharing) Sharing(context.Context, uuid.UUID) (linkshare.Sharing, error) {
	return f.now, nil
}
func (f *fakeSharing) SetShares(_ context.Context, _ uuid.UUID, s []linkshare.ShareSetting) error {
	f.saved = s
	return nil
}
func (f *fakeSharing) SetPlayLimits(_ context.Context, _ uuid.UUID, l linkshare.PlayLimits) error {
	f.play = &l
	return nil
}
func (f *fakeSharing) Add(_ context.Context, _, library uuid.UUID, name string) (uuid.UUID, error) {
	f.added, f.name = library, name
	return uuid.New(), f.err
}

func TestLinks_Shares(t *testing.T) {
	active, waiting := uuid.New(), uuid.New()
	store := newFakeLinkStore(link.Peer{ID: active, Status: link.StatusActive}, link.Peer{ID: waiting, Status: link.StatusAwaitingApproval})
	sh := &fakeSharing{}
	h := NewLinksHandler(&memLinkSettings{}, store, &fakeLinkManager{}, "", ":7369", slog.Default()).WithSharing(sh)
	lib := uuid.New()
	put := func(id uuid.UUID, libs ...map[string]any) int {
		sh.saved = nil
		rec, _ := linkReq(t, h.UpdateShares, http.MethodPut, id.String(), map[string]any{"libraries": libs})
		return rec.Code
	}

	if code := put(active, map[string]any{"library_id": lib, "max_rating": "PG-13", "blocked_labels": []string{" Kids ", "kids"}}); code != http.StatusOK ||
		len(sh.saved) != 1 || sh.saved[0].LibraryID != lib || sh.saved[0].MaxRating != "PG-13" || !slices.Equal(sh.saved[0].BlockedLabels, []string{"kids"}) {
		t.Errorf("save: %d %+v", code, sh.saved)
	}
	// A rating nobody knows would share everything, and so would a misspelt
	// field: neither may be saved.
	for name, bad := range map[string]map[string]any{
		"unknown rating": {"library_id": lib, "max_rating": "PG13ish"},
		"unknown field":  {"library_id": lib, "max_content_rating": "PG"},
	} {
		if code := put(active, bad); code/100 != 4 || sh.saved != nil {
			t.Errorf("%s: %d, saved %+v", name, code, sh.saved)
		}
	}
	if code := put(active, map[string]any{"library_id": lib}, map[string]any{"library_id": lib, "max_rating": "G"}); code/100 != 4 || sh.saved != nil {
		t.Errorf("the same library twice: %d, saved %+v", code, sh.saved)
	}
	if rec, _ := linkReq(t, h.UpdateShares, http.MethodPut, active.String(), map[string]any{}); rec.Code != http.StatusBadRequest || sh.saved != nil {
		t.Errorf("no list: %d, must not unshare everything", rec.Code)
	}
	// What its viewers may play from here is saved with it, or stays as it was.
	limits := func(play any) int {
		sh.saved, sh.play = nil, nil
		rec, _ := linkReq(t, h.UpdateShares, http.MethodPut, active.String(), map[string]any{"libraries": []any{}, "play": play})
		return rec.Code
	}
	if code := limits(map[string]any{"max_streams": 3, "max_kbps": 20000, "max_conversions": 1}); code != http.StatusOK || sh.play == nil || *sh.play != (linkshare.PlayLimits{Streams: 3, Kbps: 20000, Conversions: 1}) {
		t.Errorf("limits: %d %+v", code, sh.play)
	}
	if code := limits(nil); code != http.StatusOK || sh.play != nil {
		t.Errorf("no limits: %d %+v", code, sh.play)
	}
	for _, bad := range []map[string]any{{"max_streams": -1}, {"max_streams": 2, "max_conversions": 101}, {"max_streams": 2, "max_conversions": -1}, {"max_streams": 101}, {"max_streams": 2, "max_kbps": 10}, {"max_streams": 2, "max_kbps": -5}, {"streams": 2}} {
		if code := limits(bad); code/100 != 4 || sh.play != nil || sh.saved != nil {
			t.Errorf("%v: %d, saved %+v %+v", bad, code, sh.play, sh.saved)
		}
	}
	// A page from before an update doesn't know everything there is to set. What it leaves out
	// stays as it is, and doesn't turn into "no limit".
	sh.now = linkshare.Sharing{Own: []linkshare.OwnLibrary{{ID: lib, Limits: linkshare.Limits{DirectOnly: true, Downloads: true}}}, Play: linkshare.PlayLimits{Streams: 4, Kbps: 9000, Conversions: 2}}
	if code := limits(map[string]any{"max_streams": 3, "max_kbps": 0}); code != http.StatusOK || *sh.play != (linkshare.PlayLimits{Streams: 3, Conversions: 2}) {
		t.Errorf("without the conversions: %d %+v", code, sh.play)
	}
	if code := put(active, map[string]any{"library_id": lib}); code != http.StatusOK || !sh.saved[0].DirectOnly || !sh.saved[0].Downloads {
		t.Errorf("without the switches: %d %+v", code, sh.saved)
	}
	if code := put(active, map[string]any{"library_id": lib, "direct_only": false, "downloads": false}); code != http.StatusOK || sh.saved[0].DirectOnly || sh.saved[0].Downloads {
		t.Errorf("turned off: %d %+v", code, sh.saved)
	}
	// Nothing is shared with a server that wasn't approved.
	if code := put(waiting, map[string]any{"library_id": lib}); code != http.StatusNotFound || sh.saved != nil {
		t.Errorf("not approved: %d, saved %+v", code, sh.saved)
	}
}

func TestLinks_AddLibrary(t *testing.T) {
	id, theirs := uuid.New(), uuid.New()
	sh := &fakeSharing{}
	h := NewLinksHandler(&memLinkSettings{}, newFakeLinkStore(link.Peer{ID: id, Status: link.StatusActive}), &fakeLinkManager{}, "", ":7369", slog.Default()).WithSharing(sh)
	body := map[string]any{"id": theirs, "name": " Kim's\u202e films "}
	for _, c := range []struct {
		err  error
		code int
		want string
	}{{nil, http.StatusCreated, ""}, {linkshare.ErrNotOffered, http.StatusConflict, "LINK_NOT_SHARED"}, {linkshare.ErrAlreadyAdded, http.StatusConflict, "LINK_ALREADY_ADDED"}} {
		sh.err = c.err
		rec, env := linkReq(t, h.AddLibrary, http.MethodPost, id.String(), body)
		if rec.Code != c.code || linkErrCode(env) != c.want {
			t.Errorf("%v: %d %q, want %d %q", c.err, rec.Code, linkErrCode(env), c.code, c.want)
		}
	}
	if sh.added != theirs || sh.name != "Kim's films" || strings.Contains(sh.name, "\u202e") {
		t.Errorf("added %s as %q", sh.added, sh.name)
	}
}
