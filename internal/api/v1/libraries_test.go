package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/itemlabel"
)

// ── mock library service ─────────────────────────────────────────────────────

type mockLibraryService struct {
	libs      []library.Library
	lib       *library.Library
	listErr   error
	getErr    error
	createErr error
	updateErr error
	deleteErr error
	scanErr   error
	created   *library.Library
}

func (m *mockLibraryService) List(_ context.Context) ([]library.Library, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.libs, nil
}
func (m *mockLibraryService) Get(_ context.Context, _ uuid.UUID) (*library.Library, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	return m.lib, nil
}
func (m *mockLibraryService) Create(_ context.Context, p library.CreateLibraryParams) (*library.Library, error) {
	if m.createErr != nil {
		return nil, m.createErr
	}
	if m.created != nil {
		return m.created, nil
	}
	lib := &library.Library{
		ID:        uuid.New(),
		Name:      p.Name,
		Type:      p.Type,
		Paths:     p.Paths,
		Agent:     p.Agent,
		Lang:      p.Lang,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	return lib, nil
}
func (m *mockLibraryService) Update(_ context.Context, p library.UpdateLibraryParams) (*library.Library, error) {
	if m.updateErr != nil {
		return nil, m.updateErr
	}
	lib := &library.Library{
		ID:        p.ID,
		Name:      p.Name,
		Paths:     p.Paths,
		Agent:     p.Agent,
		Lang:      p.Lang,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	return lib, nil
}
func (m *mockLibraryService) Delete(_ context.Context, _ uuid.UUID) error {
	return m.deleteErr
}
func (m *mockLibraryService) EnqueueScan(_ context.Context, _ uuid.UUID) error {
	return m.scanErr
}
func (m *mockLibraryService) ListForUser(ctx context.Context, _ uuid.UUID, _ bool) ([]library.Library, error) {
	return m.List(ctx)
}
func (m *mockLibraryService) CanAccessLibrary(_ context.Context, _, _ uuid.UUID, _ bool) (bool, error) {
	return true, nil
}

// ── mock media item lister ───────────────────────────────────────────────────

type mockMediaLister struct {
	items    []media.Item
	listErr  error
	count    int64
	countErr error
	// letters / lettersErr answer ListItemLetters; gotLettersFP captures
	// the filters it was called with.
	letters      []media.LetterIndex
	lettersErr   error
	gotLettersFP *media.FilterParams
	// pos / posErr answer ItemPosition and ItemPositionFiltered; gotPosItem
	// is the item asked about, gotPosFP the filters when the filtered one
	// was called (nil: the plain one).
	pos          media.ListPosition
	posErr       error
	gotPosItem   uuid.UUID
	gotPosFP     *media.FilterParams
	gotPosCalled bool
	// gotType captures the most recent item type passed to ListItems /
	// ListItemsFiltered so tests can assert the handler's `?type=`
	// override actually flowed through to the data layer.
	gotType string
	// gotFacetRank captures the rating rank passed to the genre/year facet
	// queries, and gotFacetRankSet records that a call happened at all — so a
	// test can distinguish "passed nil" from "never called".
	gotFacetRank    *int
	gotFacetRankSet bool
	// gotFacetType is the item type the genre/year facet counted.
	gotFacetType string
	// events answers ListEventCollectionsForLibrary.
	events []media.EventCollection
}

func (m *mockMediaLister) ListItems(_ context.Context, _ uuid.UUID, t string, _, _ int32) ([]media.Item, error) {
	m.gotType = t
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.items, nil
}
func (m *mockMediaLister) CountItems(_ context.Context, _ uuid.UUID, _ string) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	return m.count, nil
}
func (m *mockMediaLister) ListItemsFiltered(_ context.Context, _ uuid.UUID, t string, _, _ int32, _ media.FilterParams) ([]media.Item, error) {
	m.gotType = t
	return m.items, m.listErr
}
func (m *mockMediaLister) CountItemsFiltered(_ context.Context, _ uuid.UUID, _ string, _ media.FilterParams) (int64, error) {
	return m.count, m.countErr
}
func (m *mockMediaLister) ListItemLetters(_ context.Context, _ uuid.UUID, t string, fp media.FilterParams) ([]media.LetterIndex, error) {
	m.gotType, m.gotLettersFP = t, &fp
	return m.letters, m.lettersErr
}
func (m *mockMediaLister) ItemPosition(_ context.Context, _ uuid.UUID, t string, item uuid.UUID) (media.ListPosition, error) {
	m.gotType, m.gotPosItem, m.gotPosCalled = t, item, true
	return m.pos, m.posErr
}
func (m *mockMediaLister) ItemPositionFiltered(_ context.Context, _ uuid.UUID, t string, item uuid.UUID, fp media.FilterParams) (media.ListPosition, error) {
	m.gotType, m.gotPosItem, m.gotPosFP, m.gotPosCalled = t, item, &fp, true
	return m.pos, m.posErr
}
func (m *mockMediaLister) ListDistinctGenres(_ context.Context, _ uuid.UUID) ([]string, error) {
	return nil, nil
}
func (m *mockMediaLister) ListGenresWithCounts(_ context.Context, _ uuid.UUID, t string, rank *int, _ itemlabel.Filter) ([]media.GenreCount, error) {
	m.gotFacetRank, m.gotFacetRankSet, m.gotFacetType = rank, true, t
	return nil, nil
}
func (m *mockMediaLister) ListYearsWithCounts(_ context.Context, _ uuid.UUID, t string, rank *int, _ itemlabel.Filter) ([]media.YearCount, error) {
	m.gotFacetRank, m.gotFacetRankSet, m.gotFacetType = rank, true, t
	return nil, nil
}
func (m *mockMediaLister) ListEventCollectionsForLibrary(_ context.Context, _ uuid.UUID) ([]media.EventCollection, error) {
	return m.events, nil
}

// eventVisibility answers ListVisibleEventCollectionIDs with visible.
type eventVisibility struct {
	visible []uuid.UUID
	args    []gen.ListVisibleEventCollectionIDsParams
}

func (e *eventVisibility) ListVisibleEventCollectionIDs(_ context.Context, a gen.ListVisibleEventCollectionIDsParams) ([]uuid.UUID, error) {
	e.args = append(e.args, a)
	return e.visible, nil
}

// The home_video library's Events shelf lists event folders by their verbatim
// folder names. A rating- or label-restricted profile sees only the folders
// holding a clip it may watch; an unrestricted one sees them all, with no
// visibility query. Not wired: restricted viewers see none (fail closed).
func TestLibrary_EventCollectionsHideFoldersWithNoVisibleClip(t *testing.T) {
	libID := uuid.New()
	shown, hidden := uuid.New(), uuid.New()
	ml := &mockMediaLister{events: []media.EventCollection{
		{ID: hidden, LibraryID: libID, Name: "2024-03 Mom surgery"},
		{ID: shown, LibraryID: libID, Name: "2024-07 Beach"},
	}}
	call := func(h *LibraryHandler, claims *auth.Claims) []EventCollectionResponse {
		req := withChiParam(httptest.NewRequest("GET", "/", nil), "id", libID.String())
		req = req.WithContext(middleware.WithClaims(req.Context(), claims))
		rec := httptest.NewRecorder()
		h.EventCollections(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
		var env struct {
			Data []EventCollectionResponse `json:"data"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		return env.Data
	}
	vis := &eventVisibility{visible: []uuid.UUID{shown}}
	h := NewLibraryHandler(&mockLibraryService{}, slog.Default()).WithMedia(ml).WithEventFolderVisibility(vis)

	kid := &auth.Claims{UserID: uuid.New(), MaxContentRating: "PG"}
	if got := call(h, kid); len(got) != 1 || got[0].ID != shown.String() {
		t.Fatalf("restricted viewer got %+v, want only %s", got, shown)
	}
	if len(vis.args) != 1 || !vis.args[0].LibraryID.Valid || uuid.UUID(vis.args[0].LibraryID.Bytes) != libID {
		t.Fatalf("visibility args = %+v, want this library", vis.args)
	}
	labelled := &auth.Claims{UserID: uuid.New(), AllowedLabels: []string{"kids"}}
	if got := call(h, labelled); len(got) != 1 {
		t.Fatalf("label-restricted viewer got %d folders, want 1", len(got))
	}
	vis.args = nil
	if got := call(h, &auth.Claims{UserID: uuid.New()}); len(got) != 2 || len(vis.args) != 0 {
		t.Fatalf("unrestricted viewer got %d folders with %d queries, want 2 and 0", len(got), len(vis.args))
	}
	unwired := NewLibraryHandler(&mockLibraryService{}, slog.Default()).WithMedia(ml)
	if got := call(unwired, kid); len(got) != 0 {
		t.Fatalf("not wired: restricted viewer got %d folders, want 0", len(got))
	}
}

func newLibHandler(svc *mockLibraryService) *LibraryHandler {
	return NewLibraryHandler(svc, slog.Default())
}

// ── List ─────────────────────────────────────────────────────────────────────

func TestLibrary_List_Success(t *testing.T) {
	svc := &mockLibraryService{
		libs: []library.Library{
			{ID: uuid.New(), Name: "Movies", Type: "movie", Paths: []string{"/movies"}, Agent: "tmdb", Lang: "en", CreatedAt: time.Now(), UpdatedAt: time.Now()},
		},
	}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withClaims(httptest.NewRequest("GET", "/api/v1/libraries", nil))
	h.List(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestLibrary_List_Error(t *testing.T) {
	svc := &mockLibraryService{listErr: errors.New("db down")}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withClaims(httptest.NewRequest("GET", "/", nil))
	h.List(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

// ── Get ──────────────────────────────────────────────────────────────────────

func TestLibrary_Get_Success(t *testing.T) {
	id := uuid.New()
	svc := &mockLibraryService{
		lib: &library.Library{ID: id, Name: "Movies", Type: "movie", Agent: "tmdb", Lang: "en", CreatedAt: time.Now(), UpdatedAt: time.Now()},
	}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withClaims(withChiParam(httptest.NewRequest("GET", "/", nil), "id", id.String()))
	h.Get(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestLibrary_Get_NotFound(t *testing.T) {
	svc := &mockLibraryService{getErr: library.ErrNotFound}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withClaims(withChiParam(httptest.NewRequest("GET", "/", nil), "id", uuid.New().String()))
	h.Get(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestLibrary_Get_InvalidID(t *testing.T) {
	h := newLibHandler(&mockLibraryService{})

	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("GET", "/", nil), "id", "bad")
	h.Get(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

// ── Create ───────────────────────────────────────────────────────────────────

func TestLibrary_Create_Success(t *testing.T) {
	svc := &mockLibraryService{}
	h := newLibHandler(svc)

	body := `{"name":"Movies","type":"movie","scan_paths":["/media/movies"]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	h.Create(rec, req)

	if rec.Code != http.StatusCreated {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusCreated)
	}
}

func TestLibrary_Create_InvalidBody(t *testing.T) {
	h := newLibHandler(&mockLibraryService{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader("not json"))
	h.Create(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestLibrary_Create_ValidationError(t *testing.T) {
	svc := &mockLibraryService{
		createErr: &library.ValidationError{Field: "name", Message: "required"},
	}
	h := newLibHandler(svc)

	body := `{"name":"","type":"movie","scan_paths":["/media"]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	h.Create(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusUnprocessableEntity)
	}
}

func TestLibrary_Create_Defaults(t *testing.T) {
	// When agent, language, and scan_interval are not specified, defaults should apply.
	svc := &mockLibraryService{}
	h := newLibHandler(svc)

	body := `{"name":"Shows","type":"show","scan_paths":["/shows"]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	h.Create(rec, req)

	if rec.Code != http.StatusCreated {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusCreated)
	}
}

// ── Update ───────────────────────────────────────────────────────────────────

func TestLibrary_Update_Success(t *testing.T) {
	id := uuid.New()
	// PATCH now reads the existing row first so partial bodies can fall
	// back to current values — seed the mock with one to mimic real
	// service behaviour.
	svc := &mockLibraryService{lib: &library.Library{ID: id, Name: "Movies", Paths: []string{"/old/path"}}}
	h := newLibHandler(svc)

	body := `{"name":"Updated Movies","scan_paths":["/new/path"]}`
	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("PATCH", "/", strings.NewReader(body)), "id", id.String())
	h.Update(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestLibrary_Update_NotFound(t *testing.T) {
	// Update now does GET-then-PATCH — the not-found surface fires on
	// the initial GET, not the UpdateLibrary call.
	svc := &mockLibraryService{getErr: library.ErrNotFound}
	h := newLibHandler(svc)

	body := `{"name":"X"}`
	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("PATCH", "/", strings.NewReader(body)), "id", uuid.New().String())
	h.Update(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestLibrary_Update_ScanIntervalMinutes(t *testing.T) {
	id := uuid.New()
	svc := &mockLibraryService{lib: &library.Library{ID: id, Name: "Movies", Paths: []string{"/m"}}}
	h := newLibHandler(svc)

	body := `{"scan_interval_minutes":60}`
	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("PATCH", "/", strings.NewReader(body)), "id", id.String())
	h.Update(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
}

// Partial-update semantics: sending only is_private must not require a
// name. Previously the handler treated empty Name as set-to-empty, which
// the SQL layer rejected with a 500. Locks the v2.1 fix that drove the
// e2e policy.spec.ts is_private flow.
func TestLibrary_Update_OnlyIsPrivate(t *testing.T) {
	id := uuid.New()
	svc := &mockLibraryService{lib: &library.Library{ID: id, Name: "Existing", Paths: []string{"/a"}}}
	h := newLibHandler(svc)

	body := `{"is_private":true}`
	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("PATCH", "/", strings.NewReader(body)), "id", id.String())
	h.Update(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

// Unknown fields must 400 — without DisallowUnknownFields a typo like
// `is-private` (hyphen) silently decodes into nothing and the caller's
// intent is lost without any signal.
func TestLibrary_Update_UnknownFieldRejected(t *testing.T) {
	id := uuid.New()
	svc := &mockLibraryService{lib: &library.Library{ID: id, Name: "X"}}
	h := newLibHandler(svc)

	body := `{"is-private":true}` // hyphen instead of underscore
	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("PATCH", "/", strings.NewReader(body)), "id", id.String())
	h.Update(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want %d body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

// ── Delete ───────────────────────────────────────────────────────────────────

func TestLibrary_Delete_Success(t *testing.T) {
	svc := &mockLibraryService{}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("DELETE", "/", nil), "id", uuid.New().String())
	h.Delete(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
}

func TestLibrary_Delete_NotFound(t *testing.T) {
	svc := &mockLibraryService{deleteErr: library.ErrNotFound}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("DELETE", "/", nil), "id", uuid.New().String())
	h.Delete(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNotFound)
	}
}

// ── Refresh (scan) ───────────────────────────────────────────────────────────

func TestLibrary_Refresh_Success(t *testing.T) {
	svc := &mockLibraryService{}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("POST", "/", nil), "id", uuid.New().String())
	h.Refresh(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
}

func TestLibrary_Refresh_NotFound(t *testing.T) {
	svc := &mockLibraryService{scanErr: library.ErrNotFound}
	h := newLibHandler(svc)

	rec := httptest.NewRecorder()
	req := withChiParam(httptest.NewRequest("POST", "/", nil), "id", uuid.New().String())
	h.Refresh(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNotFound)
	}
}

// ── Items ────────────────────────────────────────────────────────────────────

func TestLibrary_Items_NoMediaService(t *testing.T) {
	svc := &mockLibraryService{}
	h := newLibHandler(svc) // no WithMedia

	rec := httptest.NewRecorder()
	req := withClaims(withChiParam(httptest.NewRequest("GET", "/", nil), "id", uuid.New().String()))
	h.Items(rec, req)

	if rec.Code != http.StatusNotImplemented {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNotImplemented)
	}
}

func TestLibrary_Items_Success(t *testing.T) {
	libID := uuid.New()
	svc := &mockLibraryService{
		lib: &library.Library{ID: libID, Name: "Movies", Type: "movie", Agent: "tmdb", Lang: "en", CreatedAt: time.Now(), UpdatedAt: time.Now()},
	}
	ml := &mockMediaLister{
		items: []media.Item{{ID: uuid.New(), Title: "Test", Type: "movie"}},
		count: 1,
	}
	h := newLibHandler(svc)
	h.WithMedia(ml)

	rec := httptest.NewRecorder()
	req := withClaims(withChiParam(httptest.NewRequest("GET", "/?limit=10&offset=0", nil), "id", libID.String()))
	h.Items(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
	var resp struct {
		Data []json.RawMessage `json:"data"`
		Meta map[string]any    `json:"meta"`
	}
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Data) != 1 {
		t.Errorf("data length: got %d, want 1", len(resp.Data))
	}
}

// TestLibrary_Items_TypeOverride covers the v2.1 `?type=` query param
// that lets callers list a non-root child type within a library — e.g.
// asking for music_video items from a music library, where the default
// rootItemType resolves to "artist". Validates the allow-list rejects
// unrelated types and accepts in-hierarchy ones.
func TestLibrary_Items_TypeOverride(t *testing.T) {
	t.Run("music library accepts ?type=music_video", func(t *testing.T) {
		libID := uuid.New()
		svc := &mockLibraryService{
			lib: &library.Library{ID: libID, Name: "Tunes", Type: "music", Agent: "musicbrainz", Lang: "en", CreatedAt: time.Now(), UpdatedAt: time.Now()},
		}
		ml := &mockMediaLister{
			items: []media.Item{{ID: uuid.New(), Title: "MV1", Type: "music_video"}},
			count: 1,
		}
		h := newLibHandler(svc).WithMedia(ml)

		rec := httptest.NewRecorder()
		req := withClaims(withChiParam(httptest.NewRequest("GET", "/?type=music_video", nil), "id", libID.String()))
		h.Items(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status: got %d body=%s", rec.Code, rec.Body.String())
		}
		if ml.gotType != "music_video" {
			t.Errorf("data layer received type=%q, want music_video", ml.gotType)
		}
	})

	t.Run("music library rejects ?type=movie", func(t *testing.T) {
		libID := uuid.New()
		svc := &mockLibraryService{
			lib: &library.Library{ID: libID, Name: "Tunes", Type: "music", Agent: "musicbrainz", Lang: "en", CreatedAt: time.Now(), UpdatedAt: time.Now()},
		}
		h := newLibHandler(svc).WithMedia(&mockMediaLister{})

		rec := httptest.NewRecorder()
		req := withClaims(withChiParam(httptest.NewRequest("GET", "/?type=movie", nil), "id", libID.String()))
		h.Items(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("expected 400 for cross-hierarchy type, got %d", rec.Code)
		}
	})

	t.Run("default falls back to root item type when ?type= absent", func(t *testing.T) {
		libID := uuid.New()
		svc := &mockLibraryService{
			lib: &library.Library{ID: libID, Name: "Tunes", Type: "music", Agent: "musicbrainz", Lang: "en", CreatedAt: time.Now(), UpdatedAt: time.Now()},
		}
		ml := &mockMediaLister{
			items: []media.Item{{ID: uuid.New(), Title: "Some Artist", Type: "artist"}},
			count: 1,
		}
		h := newLibHandler(svc).WithMedia(ml)

		rec := httptest.NewRecorder()
		req := withClaims(withChiParam(httptest.NewRequest("GET", "/", nil), "id", libID.String()))
		h.Items(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status: got %d", rec.Code)
		}
		if ml.gotType != "artist" {
			t.Errorf("default music root type: got %q, want artist", ml.gotType)
		}
	})
}

// TestValidItemTypeForLibrary covers the allow-list directly — the
// handler's BadRequest path is wired to it, but the allow-list itself
// has more shapes than one HTTP-level test would surface. Worth its
// own table-driven check.
func TestValidItemTypeForLibrary(t *testing.T) {
	cases := []struct {
		libraryType, itemType string
		want                  bool
	}{
		// music
		{"music", "artist", true},
		{"music", "album", true},
		{"music", "track", true},
		{"music", "music_video", true},
		{"music", "movie", false},
		{"music", "podcast_episode", false},
		// show
		{"show", "show", true},
		{"show", "season", true},
		{"show", "episode", true},
		{"show", "music_video", false},
		// movie
		{"movie", "movie", true},
		{"movie", "show", false},
		// podcast
		{"podcast", "podcast", true},
		{"podcast", "podcast_episode", true},
		{"podcast", "audiobook", false},
		// audiobook — full hierarchy is book_author → book_series →
		// audiobook → audiobook_chapter; all four valid through the
		// type check so detail / children fetches resolve.
		{"audiobook", "book_author", true},
		{"audiobook", "book_series", true},
		{"audiobook", "audiobook", true},
		{"audiobook", "audiobook_chapter", true},
		{"audiobook", "track", false},
		// photo
		{"photo", "photo", true},
		{"photo", "movie", false},
		// home_video — single-type, no children
		{"home_video", "home_video", true},
		{"home_video", "movie", false},
		{"home_video", "music_video", false},
		// book — single-type
		{"book", "book", true},
		{"book", "movie", false},
		{"book", "audiobook", false},
		// unknown library
		{"weird", "anything", false},
	}
	for _, c := range cases {
		got := validItemTypeForLibrary(c.libraryType, c.itemType)
		if got != c.want {
			t.Errorf("validItemTypeForLibrary(%q, %q) = %v, want %v",
				c.libraryType, c.itemType, got, c.want)
		}
	}
}

func TestLibrary_Items_LibraryNotFound(t *testing.T) {
	svc := &mockLibraryService{getErr: library.ErrNotFound}
	ml := &mockMediaLister{}
	h := newLibHandler(svc)
	h.WithMedia(ml)

	rec := httptest.NewRecorder()
	req := withClaims(withChiParam(httptest.NewRequest("GET", "/", nil), "id", uuid.New().String()))
	h.Items(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNotFound)
	}
}

// ── toLibraryResponse ────────────────────────────────────────────────────────

func TestToLibraryResponse_NilPaths(t *testing.T) {
	lib := &library.Library{
		ID:        uuid.New(),
		Name:      "Test",
		Paths:     nil,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	resp := toLibraryResponse(lib, true)
	if resp.ScanPaths == nil {
		t.Error("ScanPaths should not be nil for admin (should be empty slice)")
	}
	// Non-admin sees no scan_paths at all (omitempty drops the field).
	respUser := toLibraryResponse(lib, false)
	if respUser.ScanPaths != nil {
		t.Errorf("non-admin ScanPaths should be nil; got %v", respUser.ScanPaths)
	}
}

func TestToLibraryResponse_WithScanInterval(t *testing.T) {
	dur := 2 * time.Hour
	lib := &library.Library{
		ID:           uuid.New(),
		Name:         "Test",
		ScanInterval: &dur,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
	resp := toLibraryResponse(lib, true)
	if resp.ScanIntervalMinutes == nil {
		t.Fatal("ScanIntervalMinutes should not be nil")
	}
	if *resp.ScanIntervalMinutes != 120 {
		t.Errorf("ScanIntervalMinutes: got %d, want 120", *resp.ScanIntervalMinutes)
	}
}

// ── facet rating ceiling ─────────────────────────────────────────────────────

// withRatedClaims attaches claims carrying a content-rating ceiling.
func withRatedClaims(r *http.Request, maxRating string) *http.Request {
	return r.WithContext(middleware.WithClaims(r.Context(), &auth.Claims{
		UserID:           uuid.New(),
		MaxContentRating: maxRating,
	}))
}

// The genre and year facets are listings like any other, so they must carry the
// caller's rating ceiling into the query. A facet count computed over the whole
// library tells a restricted profile that titles it may not open exist, and how
// many — the ceiling is there precisely to withhold that.
func TestLibrary_Facets_PassCallerRatingCeiling(t *testing.T) {
	facets := map[string]func(*LibraryHandler, http.ResponseWriter, *http.Request){
		"genres": (*LibraryHandler).Genres,
		"years":  (*LibraryHandler).Years,
	}
	for name, call := range facets {
		t.Run(name, func(t *testing.T) {
			libID := uuid.New()
			svc := &mockLibraryService{lib: &library.Library{ID: libID, Type: "movie"}}
			ml := &mockMediaLister{}
			h := newLibHandler(svc)
			h.WithMedia(ml)

			req := withRatedClaims(
				withChiParam(httptest.NewRequest("GET", "/", nil), "id", libID.String()), "PG")
			call(h, httptest.NewRecorder(), req)

			if !ml.gotFacetRankSet {
				t.Fatal("facet query was never called")
			}
			if ml.gotFacetRank == nil {
				t.Fatal("facet query got a nil rating rank for a PG-restricted caller: " +
					"the ceiling never reached the query, so counts span the whole library")
			}
			if want := *contentrating.MaxRatingRank("PG"); *ml.gotFacetRank != want {
				t.Errorf("rating rank: got %d, want %d (PG)", *ml.gotFacetRank, want)
			}
		})
	}
}

// An unrestricted caller must pass nil, not a rank — otherwise every admin
// facet count would silently acquire a ceiling.
func TestLibrary_Facets_UnrestrictedCallerPassesNil(t *testing.T) {
	libID := uuid.New()
	svc := &mockLibraryService{lib: &library.Library{ID: libID, Type: "movie"}}
	ml := &mockMediaLister{}
	h := newLibHandler(svc)
	h.WithMedia(ml)

	req := withRatedClaims(
		withChiParam(httptest.NewRequest("GET", "/", nil), "id", libID.String()), "")
	h.Genres(httptest.NewRecorder(), req)

	if !ml.gotFacetRankSet {
		t.Fatal("facet query was never called")
	}
	if ml.gotFacetRank != nil {
		t.Errorf("unrestricted caller got rank %d, want nil", *ml.gotFacetRank)
	}
}

// ── facet item type ──────────────────────────────────────────────────────────

// A music library's genres and years live on its albums (read from the files'
// tags); the root artist rows carry neither. `?type=album` points the facets
// there, through the same per-library allow-list as the listing, while a
// plain request keeps counting the root type as existing clients expect.
func TestLibrary_Facets_TypeParam(t *testing.T) {
	facets := map[string]func(*LibraryHandler, http.ResponseWriter, *http.Request){
		"genres": (*LibraryHandler).Genres,
		"years":  (*LibraryHandler).Years,
	}
	cases := []struct {
		target   string
		wantCode int
		wantType string
	}{
		{"/", http.StatusOK, "artist"},
		{"/?type=album", http.StatusOK, "album"},
		{"/?type=movie", http.StatusBadRequest, ""},
	}
	for name, call := range facets {
		for _, c := range cases {
			t.Run(name+c.target, func(t *testing.T) {
				libID := uuid.New()
				svc := &mockLibraryService{lib: &library.Library{ID: libID, Type: "music"}}
				ml := &mockMediaLister{}
				h := newLibHandler(svc).WithMedia(ml)

				rec := httptest.NewRecorder()
				call(h, rec, withClaims(withChiParam(httptest.NewRequest("GET", c.target, nil), "id", libID.String())))

				if rec.Code != c.wantCode {
					t.Fatalf("status: got %d, want %d (body=%s)", rec.Code, c.wantCode, rec.Body.String())
				}
				if c.wantType == "" {
					if ml.gotFacetRankSet {
						t.Error("facet query ran for a type outside the library's allow-list")
					}
					return
				}
				if ml.gotFacetType != c.wantType {
					t.Errorf("facet counted type %q, want %q", ml.gotFacetType, c.wantType)
				}
			})
		}
	}
}

func TestFacetItemType(t *testing.T) {
	cases := []struct {
		libraryType, requested string
		want                   string
		ok                     bool
	}{
		{"music", "", "artist", true},
		{"music", "album", "album", true},
		{"music", "track", "track", true},
		{"music", "show", "", false},
		{"movie", "", "movie", true},
		{"movie", "album", "", false},
		{"anime", "", "show", true},
	}
	for _, c := range cases {
		got, ok := facetItemType(c.libraryType, c.requested)
		if got != c.want || ok != c.ok {
			t.Errorf("facetItemType(%q, %q) = %q, %v; want %q, %v",
				c.libraryType, c.requested, got, ok, c.want, c.ok)
		}
	}
}

// ── sort=artist ──────────────────────────────────────────────────────────────

// sort=artist reaches the data layer as the filtered listing's sort, ascending
// unless sort_dir says otherwise (A→Z is the natural first click, unlike the
// newest-first date sorts).
func TestLibrary_Items_SortByArtist(t *testing.T) {
	cases := []struct {
		query   string
		wantAsc bool
	}{
		{"?type=album&sort=artist", true},
		{"?type=album&sort=artist&sort_dir=asc", true},
		{"?type=album&sort=artist&sort_dir=desc", false},
	}
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			libID := uuid.New()
			svc := &mockLibraryService{lib: &library.Library{ID: libID, Type: "music"}}
			ml := &fpCapturingLister{}
			h := newLibHandler(svc).WithMedia(ml)

			rec := httptest.NewRecorder()
			h.Items(rec, withClaims(withChiParam(httptest.NewRequest("GET", "/"+c.query, nil), "id", libID.String())))

			if rec.Code != http.StatusOK {
				t.Fatalf("status: got %d body=%s", rec.Code, rec.Body.String())
			}
			if ml.gotFP == nil {
				t.Fatal("sort=artist did not take the filtered listing path")
			}
			if ml.gotFP.Sort != "artist" || ml.gotFP.SortAsc != c.wantAsc {
				t.Errorf("sort: got %q asc=%v, want artist asc=%v", ml.gotFP.Sort, ml.gotFP.SortAsc, c.wantAsc)
			}
			if ml.gotType != "album" {
				t.Errorf("type: got %q, want album", ml.gotType)
			}
		})
	}
}

// TestLibrary_ItemLetters covers the A-Z jump index: offsets follow the
// listing's direction (descending lists Z first, at the offset its last
// title-order row lands on), only a title sort has an index, and the
// listing's filters and ?type= reach the query.
func TestLibrary_ItemLetters(t *testing.T) {
	// Title order: "#" rows 0-1, A rows 2-4, C rows 5-9 (10 items).
	index := []media.LetterIndex{
		{Letter: "#", FirstRow: 0, LastRow: 1, Count: 2},
		{Letter: "A", FirstRow: 2, LastRow: 4, Count: 3},
		{Letter: "C", FirstRow: 5, LastRow: 9, Count: 5},
	}
	type entry struct {
		Letter string `json:"letter"`
		Count  int64  `json:"count"`
		Offset int64  `json:"offset"`
	}
	get := func(t *testing.T, query string) ([]entry, *mockMediaLister) {
		t.Helper()
		libID := uuid.New()
		svc := &mockLibraryService{lib: &library.Library{ID: libID, Type: "music"}}
		ml := &mockMediaLister{letters: index}
		h := newLibHandler(svc).WithMedia(ml)
		rec := httptest.NewRecorder()
		h.ItemLetters(rec, withClaims(withChiParam(httptest.NewRequest("GET", "/"+query, nil), "id", libID.String())))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d body=%s", query, rec.Code, rec.Body.String())
		}
		var resp struct {
			Data []entry `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data, ml
	}

	t.Run("ascending", func(t *testing.T) {
		got, _ := get(t, "")
		want := []entry{{"#", 2, 0}, {"A", 3, 2}, {"C", 5, 5}}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("descending", func(t *testing.T) {
		got, _ := get(t, "?sort=title&sort_dir=desc")
		want := []entry{{"C", 5, 0}, {"A", 3, 5}, {"#", 2, 8}}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("got %v, want %v", got, want)
		}
	})
	t.Run("not a title sort", func(t *testing.T) {
		got, ml := get(t, "?sort=year")
		if len(got) != 0 || ml.gotLettersFP != nil {
			t.Errorf("sort=year: got %v (queried: %v), want an empty index", got, ml.gotLettersFP != nil)
		}
	})
	t.Run("filters reach the query", func(t *testing.T) {
		_, ml := get(t, "?type=album&genre=Jazz&watch=unwatched")
		if ml.gotLettersFP == nil {
			t.Fatal("ListItemLetters not called")
		}
		if ml.gotType != "album" || ml.gotLettersFP.Genre == nil || *ml.gotLettersFP.Genre != "Jazz" || ml.gotLettersFP.Watch != "unwatched" {
			t.Errorf("got type %q, filters %+v", ml.gotType, *ml.gotLettersFP)
		}
	})
	t.Run("bad type", func(t *testing.T) {
		libID := uuid.New()
		h := newLibHandler(&mockLibraryService{lib: &library.Library{ID: libID, Type: "music"}}).WithMedia(&mockMediaLister{})
		rec := httptest.NewRecorder()
		h.ItemLetters(rec, withClaims(withChiParam(httptest.NewRequest("GET", "/?type=movie", nil), "id", libID.String())))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("type=movie on a music library: status %d, want 400", rec.Code)
		}
	})
}

// TestLibrary_ItemPosition covers GET /libraries/{id}/items/position: the
// item's row and the listing's total come back as {offset, total}; it is
// taken in the listing /items would page through (the plain title listing
// with no filter, the filtered one with the same filters, sort and ?type=
// otherwise); an item outside the listing, a hidden library and a bad
// item_id or parameter are refused.
func TestLibrary_ItemPosition(t *testing.T) {
	itemID := uuid.New()
	call := func(t *testing.T, svc LibraryServiceIface, ml *mockMediaLister, query string) *httptest.ResponseRecorder {
		t.Helper()
		h := NewLibraryHandler(svc, slog.Default()).WithMedia(ml)
		rec := httptest.NewRecorder()
		h.ItemPosition(rec, withClaims(withChiParam(httptest.NewRequest("GET", "/"+query, nil), "id", uuid.NewString())))
		return rec
	}
	photos := func() *mockLibraryService {
		return &mockLibraryService{lib: &library.Library{ID: uuid.New(), Type: "photo"}}
	}

	t.Run("offset and total", func(t *testing.T) {
		ml := &mockMediaLister{pos: media.ListPosition{Offset: 1234, Total: 5000}}
		rec := call(t, photos(), ml, "?item_id="+itemID.String()+"&sort=taken_at&sort_dir=desc")
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d body=%s", rec.Code, rec.Body.String())
		}
		if got, want := strings.TrimSpace(rec.Body.String()), `{"data":{"offset":1234,"total":5000}}`; got != want {
			t.Errorf("body %s, want %s", got, want)
		}
		if ml.gotPosItem != itemID || ml.gotType != "photo" {
			t.Errorf("asked about item %s type %q, want %s photo", ml.gotPosItem, ml.gotType, itemID)
		}
		if ml.gotPosFP == nil || ml.gotPosFP.Sort != "taken_at" || ml.gotPosFP.SortAsc {
			t.Errorf("filters %+v, want the filtered listing sorted taken_at desc", ml.gotPosFP)
		}
	})
	t.Run("no filter takes the plain listing", func(t *testing.T) {
		ml := &mockMediaLister{pos: media.ListPosition{Offset: 3, Total: 9}}
		if rec := call(t, photos(), ml, "?item_id="+itemID.String()); rec.Code != http.StatusOK {
			t.Fatalf("status %d body=%s", rec.Code, rec.Body.String())
		}
		if !ml.gotPosCalled || ml.gotPosFP != nil {
			t.Errorf("called %v, filters %+v; want the plain title listing, as /items with no filter", ml.gotPosCalled, ml.gotPosFP)
		}
	})
	t.Run("filters and type reach the query", func(t *testing.T) {
		ml := &mockMediaLister{}
		lib := &mockLibraryService{lib: &library.Library{ID: uuid.New(), Type: "music"}}
		if rec := call(t, lib, ml, "?item_id="+itemID.String()+"&type=album&genre=Jazz&watch=unwatched&year_min=1960"); rec.Code != http.StatusOK {
			t.Fatalf("status %d body=%s", rec.Code, rec.Body.String())
		}
		fp := ml.gotPosFP
		if ml.gotType != "album" || fp == nil || fp.Genre == nil || *fp.Genre != "Jazz" || fp.Watch != "unwatched" || fp.YearMin == nil || *fp.YearMin != 1960 {
			t.Errorf("type %q, filters %+v", ml.gotType, fp)
		}
	})
	t.Run("not in the listing", func(t *testing.T) {
		ml := &mockMediaLister{posErr: fmt.Errorf("media item position: %w", media.ErrNotFound)}
		if rec := call(t, photos(), ml, "?item_id="+itemID.String()); rec.Code != http.StatusNotFound {
			t.Errorf("status %d, want 404", rec.Code)
		}
	})
	t.Run("hidden library", func(t *testing.T) {
		ml := &mockMediaLister{}
		if rec := call(t, &denyLibraryService{}, ml, "?item_id="+itemID.String()); rec.Code != http.StatusNotFound {
			t.Errorf("status %d, want 404", rec.Code)
		}
		if ml.gotPosCalled {
			t.Error("position asked of a library the caller can't see")
		}
	})
	t.Run("store error", func(t *testing.T) {
		ml := &mockMediaLister{posErr: errors.New("db down")}
		if rec := call(t, photos(), ml, "?item_id="+itemID.String()); rec.Code != http.StatusInternalServerError {
			t.Errorf("status %d, want 500", rec.Code)
		}
	})
	for name, query := range map[string]string{
		"missing item_id":   "",
		"malformed item_id": "?item_id=not-a-uuid",
		"bad watch filter":  "?item_id=" + itemID.String() + "&watch=sometimes",
		"bad type":          "?item_id=" + itemID.String() + "&type=movie",
	} {
		t.Run(name, func(t *testing.T) {
			ml := &mockMediaLister{}
			if rec := call(t, photos(), ml, query); rec.Code != http.StatusBadRequest {
				t.Errorf("status %d, want 400 (body=%s)", rec.Code, rec.Body.String())
			}
			if ml.gotPosCalled {
				t.Error("position asked despite a bad request")
			}
		})
	}
}
