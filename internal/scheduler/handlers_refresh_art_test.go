package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

type stubMissingArtLister struct {
	items      []media.ArtBackfillItem
	err        error
	limit      int32
	retryAfter time.Duration
	touched    []uuid.UUID
}

func (s *stubMissingArtLister) ListItemsMissingArtDue(_ context.Context, limit int32, retryAfter time.Duration) ([]media.ArtBackfillItem, error) {
	s.limit = limit
	s.retryAfter = retryAfter
	return s.items, s.err
}

func (s *stubMissingArtLister) TouchEnrichAttempt(_ context.Context, id uuid.UUID) error {
	s.touched = append(s.touched, id)
	return nil
}

// stubSharedArt records how many titles a run had room for.
type stubSharedArt struct {
	limits []int
	retry  time.Duration
	result [3]int
	err    error
}

func (s *stubSharedArt) GiveOwnPictures(_ context.Context, limit int, retryAfter time.Duration) (settled, failed, left int, err error) {
	s.limits, s.retry = append(s.limits, limit), retryAfter
	return s.result[0], s.result[1], s.result[2], s.err
}

// Titles that share a picture get what is left of a run's limit.
func TestRefreshMissingArt_SharedArt(t *testing.T) {
	items := func(n int) (out []media.ArtBackfillItem) {
		for range n {
			out = append(out, media.ArtBackfillItem{ID: uuid.New()})
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		missing int
		result  [3]int
		err     error
		limits  []int
		want    string
	}{
		{"nothing else to do", 0, [3]int{3, 1, 7}, nil, []int{10}, "no items missing art; own_pictures=3 failed=1 left=7"},
		{"after the missing ones", 4, [3]int{6, 0, 2}, nil, []int{6}, "candidates=4 refreshed=4 failed=0; own_pictures=6 failed=0 left=2"},
		{"no room", 10, [3]int{9, 9, 9}, nil, nil, "candidates=10 refreshed=10 failed=0"},
		{"none shares a picture", 0, [3]int{}, nil, []int{10}, "no items missing art"},
		{"it fails", 0, [3]int{}, errors.New("connection lost"), []int{10}, "no items missing art"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := &stubSharedArt{result: tc.result, err: tc.err}
			h := NewRefreshMissingArtHandler(&stubMissingArtLister{items: items(tc.missing)}, &stubMissingArtEnricher{}, slog.Default()).WithSharedArt(shared)
			got, err := h.Run(context.Background(), []byte(`{"limit": 10, "retry_after_hours": 5}`))
			if err != nil || got != tc.want {
				t.Errorf("%q, %v; want %q", got, err, tc.want)
			}
			if !slices.Equal(shared.limits, tc.limits) || len(tc.limits) > 0 && shared.retry != 5*time.Hour {
				t.Errorf("room for %v, resting %v; want %v", shared.limits, shared.retry, tc.limits)
			}
		})
	}
	t.Run("the server is stopping", func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		stop()
		shared := &stubSharedArt{}
		h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, &stubMissingArtEnricher{}, slog.Default()).WithSharedArt(shared)
		if _, err := h.Run(ctx, nil); err != nil || len(shared.limits) > 0 {
			t.Errorf("went on: %v, %v", shared.limits, err)
		}
	})
}

type stubMissingArtEnricher struct {
	errForIDs map[uuid.UUID]error
	called    []uuid.UUID
	forced    map[uuid.UUID]bool // EnrichItem (forced) vs BackfillItem
}

func (s *stubMissingArtEnricher) record(id uuid.UUID, force bool) error {
	s.called = append(s.called, id)
	if s.forced == nil {
		s.forced = map[uuid.UUID]bool{}
	}
	s.forced[id] = force
	if e, ok := s.errForIDs[id]; ok {
		return e
	}
	return nil
}

func (s *stubMissingArtEnricher) EnrichItem(_ context.Context, id uuid.UUID) error {
	return s.record(id, true)
}

func (s *stubMissingArtEnricher) BackfillItem(_ context.Context, id uuid.UUID) error {
	return s.record(id, false)
}

func TestRefreshMissingArtHandler_NoItems(t *testing.T) {
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, &stubMissingArtEnricher{}, slog.Default())
	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.Contains(out, "no items missing art") {
		t.Errorf("output: got %q, want substring 'no items missing art'", out)
	}
}

func TestRefreshMissingArtHandler_DefaultLimit(t *testing.T) {
	lister := &stubMissingArtLister{}
	h := NewRefreshMissingArtHandler(lister, &stubMissingArtEnricher{}, slog.Default())
	if _, err := h.Run(context.Background(), nil); err != nil {
		t.Fatalf("err: %v", err)
	}
	if lister.limit != 200 {
		t.Errorf("default limit: got %d, want 200", lister.limit)
	}
}

func TestRefreshMissingArtHandler_ConfigLimitClampsTo1000(t *testing.T) {
	lister := &stubMissingArtLister{}
	h := NewRefreshMissingArtHandler(lister, &stubMissingArtEnricher{}, slog.Default())
	if _, err := h.Run(context.Background(), []byte(`{"limit":50000}`)); err != nil {
		t.Fatalf("err: %v", err)
	}
	if lister.limit != 1000 {
		t.Errorf("clamp: got %d, want 1000", lister.limit)
	}
}

func TestRefreshMissingArtHandler_CountsRefreshAndFailure(t *testing.T) {
	good1 := uuid.New()
	good2 := uuid.New()
	bad := uuid.New()
	lister := &stubMissingArtLister{items: []media.ArtBackfillItem{
		{ID: good1, Title: "Good 1"},
		{ID: bad, Title: "Bad"},
		{ID: good2, Title: "Good 2"},
	}}
	enr := &stubMissingArtEnricher{
		errForIDs: map[uuid.UUID]error{bad: errors.New("tmdb down")},
	}
	h := NewRefreshMissingArtHandler(lister, enr, slog.Default())
	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.Contains(out, "candidates=3") || !strings.Contains(out, "refreshed=2") || !strings.Contains(out, "failed=1") {
		t.Errorf("output: got %q, want candidates=3 refreshed=2 failed=1", out)
	}
	if len(enr.called) != 3 {
		t.Errorf("EnrichItem calls: got %d, want 3", len(enr.called))
	}
}

// The automatic backfill asks only for items outside the retry interval,
// stamps every attempt (failures included) so the backlog rotates, and
// doesn't force the child cascade.
func TestRefreshMissingArtHandler_BackfillRestsAttemptedItemsAndDoesNotForce(t *testing.T) {
	ok, bad := uuid.New(), uuid.New()
	lister := &stubMissingArtLister{items: []media.ArtBackfillItem{{ID: ok, Title: "A"}, {ID: bad, Title: "B"}}}
	enr := &stubMissingArtEnricher{errForIDs: map[uuid.UUID]error{bad: errors.New("no match")}}
	h := NewRefreshMissingArtHandler(lister, enr, slog.Default())
	if _, err := h.Run(context.Background(), nil); err != nil {
		t.Fatalf("err: %v", err)
	}
	if lister.retryAfter != 24*time.Hour {
		t.Errorf("retryAfter = %v, want the 24h default", lister.retryAfter)
	}
	if len(lister.touched) != 2 || lister.touched[0] != ok || lister.touched[1] != bad {
		t.Errorf("touched = %v, want both attempts stamped (failed one too)", lister.touched)
	}
	if enr.forced[ok] || enr.forced[bad] {
		t.Errorf("automatic backfill forced the cascade: %v", enr.forced)
	}
}

func TestRefreshMissingArtHandler_RetryAfterConfig(t *testing.T) {
	for _, tc := range []struct {
		cfg  string
		want time.Duration
	}{
		{`{"retry_after_hours":0}`, 0},
		{`{"retry_after_hours":6}`, 6 * time.Hour},
		{`{"retry_after_hours":100000}`, 720 * time.Hour},
		{`{"retry_after_hours":-5}`, 0},
	} {
		lister := &stubMissingArtLister{}
		h := NewRefreshMissingArtHandler(lister, &stubMissingArtEnricher{}, slog.Default())
		if _, err := h.Run(context.Background(), []byte(tc.cfg)); err != nil {
			t.Fatalf("%s: %v", tc.cfg, err)
		}
		if lister.retryAfter != tc.want {
			t.Errorf("%s: retryAfter = %v, want %v", tc.cfg, lister.retryAfter, tc.want)
		}
	}
}

// A cancelled run stops and doesn't stamp attempts it never made.
func TestRefreshMissingArtHandler_CancelledRunDoesNotTouch(t *testing.T) {
	lister := &stubMissingArtLister{items: []media.ArtBackfillItem{{ID: uuid.New()}, {ID: uuid.New()}}}
	enr := &stubMissingArtEnricher{}
	h := NewRefreshMissingArtHandler(lister, enr, slog.Default())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Run(ctx, nil); err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(enr.called) != 0 || len(lister.touched) != 0 {
		t.Errorf("cancelled run enriched %v / touched %v, want neither", enr.called, lister.touched)
	}
}

func TestRefreshMissingArtHandler_ListerErrorBubbles(t *testing.T) {
	lister := &stubMissingArtLister{err: errors.New("db down")}
	h := NewRefreshMissingArtHandler(lister, &stubMissingArtEnricher{}, slog.Default())
	if _, err := h.Run(context.Background(), nil); err == nil {
		t.Fatal("expected err when lister fails")
	}
}

// ── dangling-artwork verification ────────────────────────────────────────────

// stubArtVerifier serves keyset pages from a pre-sorted item slice and
// records ClearItemArtPaths calls as {clearPoster, clearFanart} per item.
type stubArtVerifier struct {
	items     []media.ArtPathsItem // must be sorted by ID bytes
	listErr   error
	clearErr  error
	cleared   map[uuid.UUID][2]bool
	listCalls int
}

func (s *stubArtVerifier) ListItemsWithArt(_ context.Context, afterID uuid.UUID, limit int32) ([]media.ArtPathsItem, error) {
	s.listCalls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	out := []media.ArtPathsItem{}
	for _, it := range s.items {
		if bytes.Compare(it.ID[:], afterID[:]) <= 0 {
			continue
		}
		out = append(out, it)
		if int32(len(out)) == limit {
			break
		}
	}
	return out, nil
}

func (s *stubArtVerifier) ClearItemArtPaths(_ context.Context, id uuid.UUID, clearPoster, clearFanart bool) error {
	if s.clearErr != nil {
		return s.clearErr
	}
	if s.cleared == nil {
		s.cleared = map[uuid.UUID][2]bool{}
	}
	s.cleared[id] = [2]bool{clearPoster, clearFanart}
	return nil
}

// statFor returns a stat func that reports only the given absolute paths as
// existing, each a directory when its value is true and a file otherwise
// (mediastore.Store.Stat's shape). Keys must be built with filepath.Join so
// separators match the handler's resolution on every OS.
func statFor(existing map[string]bool) ArtStatFunc {
	return func(_ context.Context, abs string) (mediastore.FileInfo, error) {
		isDir, ok := existing[abs]
		if !ok {
			return mediastore.FileInfo{}, errors.New("not found")
		}
		if isDir {
			return mediastore.FileInfo{IsDir: true}, nil
		}
		return mediastore.FileInfo{Size: 1}, nil
	}
}

// oneLib maps the zero library ID (what test items carry unless they set
// LibraryID) to a single root.
func oneLib(root string) func() map[uuid.UUID][]string {
	return func() map[uuid.UUID][]string { return map[uuid.UUID][]string{uuid.Nil: {root}} }
}

// localDirs reports a backend with real directories (local disk / NFS).
func localDirs() bool { return true }

// recordingStat wraps statFor and records every path probed.
type recordingStat struct {
	existing map[string]bool
	probed   []string
}

func (r *recordingStat) stat(ctx context.Context, abs string) (mediastore.FileInfo, error) {
	r.probed = append(r.probed, abs)
	return statFor(r.existing)(ctx, abs)
}

// seqID builds a deterministic UUID whose byte order matches its numeric
// order, so keyset pagination in the stub walks items the way Postgres would.
func seqID(n byte) uuid.UUID {
	var id uuid.UUID
	id[15] = n
	return id
}

func TestRefreshMissingArtHandler_DanglingPosterClearedAndHealed(t *testing.T) {
	id := seqID(1)
	root := filepath.FromSlash("/lib")
	poster := "The Invite (2026)tt14173636/poster.jpg"
	// Folder still there, poster.jpg inside it gone — the confirmed-dangling shape.
	exists := map[string]bool{filepath.Join(root, "The Invite (2026)tt14173636"): true}

	ver := &stubArtVerifier{items: []media.ArtPathsItem{{ID: id, Type: "movie", PosterPath: &poster}}}
	enr := &stubMissingArtEnricher{}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, enr, slog.Default()).
		WithArtVerification(ver, oneLib(root), statFor(exists), localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got, want := ver.cleared[id], [2]bool{true, false}; got != want {
		t.Errorf("cleared flags: got %v, want %v", got, want)
	}
	if len(enr.called) != 1 || enr.called[0] != id {
		t.Errorf("EnrichItem calls: got %v, want exactly [%s]", enr.called, id)
	}
	if !enr.forced[id] {
		t.Error("just-cleared item not given the forced refresh")
	}
	for _, want := range []string{"art_checked=1", "dangling_cleared=1", "candidates=1", "refreshed=1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output %q missing %q", out, want)
		}
	}
}

func TestRefreshMissingArtHandler_PresentArtUntouched(t *testing.T) {
	id := seqID(1)
	root := filepath.FromSlash("/lib")
	poster := "His Girl Friday (1940)tt0032599/poster.jpg"
	exists := map[string]bool{filepath.Join(root, "His Girl Friday (1940)tt0032599", "poster.jpg"): false}

	ver := &stubArtVerifier{items: []media.ArtPathsItem{{ID: id, Type: "movie", PosterPath: &poster}}}
	enr := &stubMissingArtEnricher{}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, enr, slog.Default()).
		WithArtVerification(ver, oneLib(root), statFor(exists), localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(ver.cleared) != 0 {
		t.Errorf("cleared: got %v, want none", ver.cleared)
	}
	if len(enr.called) != 0 {
		t.Errorf("EnrichItem calls: got %v, want none", enr.called)
	}
	if !strings.Contains(out, "art_checked=1 dangling_cleared=0; no items missing art") {
		t.Errorf("output: got %q", out)
	}
}

func TestRefreshMissingArtHandler_UnverifiableLeftAlone(t *testing.T) {
	root := filepath.FromSlash("/lib")
	gone := "Vanished (2020)/poster.jpg" // neither file nor parent dir exists
	abs := "C:/absolute/legacy/poster.jpg"
	ver := &stubArtVerifier{items: []media.ArtPathsItem{
		{ID: seqID(1), Type: "movie", PosterPath: &gone},
		{ID: seqID(2), Type: "movie", PosterPath: &abs},
	}}
	enr := &stubMissingArtEnricher{}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, enr, slog.Default()).
		WithArtVerification(ver, oneLib(root), statFor(nil), localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(ver.cleared) != 0 {
		t.Errorf("cleared: got %v, want none (unverifiable must never clear)", ver.cleared)
	}
	if len(enr.called) != 0 {
		t.Errorf("EnrichItem calls: got %v, want none", enr.called)
	}
	if !strings.Contains(out, "unverifiable=2") {
		t.Errorf("output %q missing unverifiable=2", out)
	}
}

func TestRefreshMissingArtHandler_FanartOnlyDanglingClearsJustFanart(t *testing.T) {
	id := seqID(1)
	root := filepath.FromSlash("/lib")
	poster := "Show/poster.jpg"
	fanart := "Show/fanart.jpg"
	exists := map[string]bool{
		filepath.Join(root, "Show"):               true,
		filepath.Join(root, "Show", "poster.jpg"): false,
	}

	ver := &stubArtVerifier{items: []media.ArtPathsItem{
		{ID: id, Type: "show", PosterPath: &poster, FanartPath: &fanart},
	}}
	enr := &stubMissingArtEnricher{}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, enr, slog.Default()).
		WithArtVerification(ver, oneLib(root), statFor(exists), localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if got, want := ver.cleared[id], [2]bool{false, true}; got != want {
		t.Errorf("cleared flags: got %v, want %v", got, want)
	}
	// A fanart-only clear leaves poster_path set, so the item is NOT in the
	// missing-art pool — the heal-ID merge is what re-enriches it this run.
	if len(enr.called) != 1 || enr.called[0] != id {
		t.Errorf("EnrichItem calls: got %v, want exactly [%s]", enr.called, id)
	}
	if !strings.Contains(out, "dangling_cleared=1") {
		t.Errorf("output %q missing dangling_cleared=1", out)
	}
}

func TestRefreshMissingArtHandler_HealedItemAlsoInMissingListEnrichedOnce(t *testing.T) {
	id := seqID(1)
	root := filepath.FromSlash("/lib")
	poster := "Movie/poster.jpg"
	exists := map[string]bool{filepath.Join(root, "Movie"): true}

	ver := &stubArtVerifier{items: []media.ArtPathsItem{{ID: id, Type: "movie", PosterPath: &poster}}}
	lister := &stubMissingArtLister{items: []media.ArtBackfillItem{{ID: id, Title: "Movie"}}}
	enr := &stubMissingArtEnricher{}
	h := NewRefreshMissingArtHandler(lister, enr, slog.Default()).
		WithArtVerification(ver, oneLib(root), statFor(exists), localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(enr.called) != 1 {
		t.Errorf("EnrichItem calls: got %d, want 1 (no double enrich)", len(enr.called))
	}
	if !enr.forced[id] {
		t.Error("cleared item that is also in the pool lost its forced refresh")
	}
	if !strings.Contains(out, "candidates=1") {
		t.Errorf("output %q missing candidates=1", out)
	}
}

func TestRefreshMissingArtHandler_VerifyWalksAllKeysetPages(t *testing.T) {
	root := filepath.FromSlash("/lib")
	poster := "Movie/poster.jpg" // present for everyone — sweep only counts
	exists := map[string]bool{filepath.Join(root, "Movie", "poster.jpg"): false}

	items := make([]media.ArtPathsItem, 5)
	for i := range items {
		items[i] = media.ArtPathsItem{ID: seqID(byte(i + 1)), Type: "movie", PosterPath: &poster}
	}
	ver := &stubArtVerifier{items: items}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, &stubMissingArtEnricher{}, slog.Default()).
		WithArtVerification(ver, oneLib(root), statFor(exists), localDirs)
	h.batchSize = 2

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.Contains(out, "art_checked=5") {
		t.Errorf("output %q missing art_checked=5", out)
	}
	// 5 items at batch size 2 → pages of 2, 2, 1; the short page stops the walk.
	if ver.listCalls != 3 {
		t.Errorf("list calls: got %d, want 3", ver.listCalls)
	}
}

func TestRefreshMissingArtHandler_VerifyListErrorDegradesToClassicRun(t *testing.T) {
	id := seqID(1)
	lister := &stubMissingArtLister{items: []media.ArtBackfillItem{{ID: id, Title: "Movie"}}}
	ver := &stubArtVerifier{listErr: errors.New("db hiccup")}
	enr := &stubMissingArtEnricher{}
	h := NewRefreshMissingArtHandler(lister, enr, slog.Default()).
		WithArtVerification(ver, oneLib(filepath.FromSlash("/lib")), statFor(nil), localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("verification failure must not abort the run: %v", err)
	}
	if len(enr.called) != 1 {
		t.Errorf("EnrichItem calls: got %d, want 1 (missing-art phase must still run)", len(enr.called))
	}
	if !strings.Contains(out, "candidates=1") {
		t.Errorf("output: got %q", out)
	}
}

// Each claimed path is resolved against its own library's roots only: on
// object storage every probe against another library's root was a wasted
// HEAD request.
func TestRefreshMissingArtHandler_StatsOnlyTheItemsLibraryRoots(t *testing.T) {
	libA, libB := uuid.New(), uuid.New()
	rootA1, rootA2 := filepath.FromSlash("/a1"), filepath.FromSlash("/a2")
	rootB := filepath.FromSlash("/b")
	poster := "Movie/poster.jpg"
	fanart := "Movie/fanart.jpg"
	// statFor's map value is "is a directory": both art files are files.
	rs := &recordingStat{existing: map[string]bool{
		filepath.Join(rootB, "Movie", "poster.jpg"): false,
		filepath.Join(rootB, "Movie", "fanart.jpg"): false,
	}}
	ver := &stubArtVerifier{items: []media.ArtPathsItem{
		{ID: seqID(1), LibraryID: libB, Type: "movie", PosterPath: &poster, FanartPath: &fanart},
	}}
	roots := func() map[uuid.UUID][]string {
		return map[uuid.UUID][]string{libA: {rootA1, rootA2}, libB: {rootB}}
	}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, &stubMissingArtEnricher{}, slog.Default()).
		WithArtVerification(ver, roots, rs.stat, localDirs)

	if _, err := h.Run(context.Background(), nil); err != nil {
		t.Fatalf("err: %v", err)
	}
	want := []string{filepath.Join(rootB, "Movie", "poster.jpg"), filepath.Join(rootB, "Movie", "fanart.jpg")}
	if len(rs.probed) != len(want) || rs.probed[0] != want[0] || rs.probed[1] != want[1] {
		t.Errorf("probed %v, want exactly %v (one stat per file, own library only)", rs.probed, want)
	}
}

// An item whose library isn't in the root map (deleted, or the lookup
// failed) can't be resolved: nothing is probed and nothing cleared.
func TestRefreshMissingArtHandler_UnknownLibraryUnverifiable(t *testing.T) {
	poster := "Movie/poster.jpg"
	rs := &recordingStat{}
	ver := &stubArtVerifier{items: []media.ArtPathsItem{
		{ID: seqID(1), LibraryID: uuid.New(), Type: "movie", PosterPath: &poster},
	}}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, &stubMissingArtEnricher{}, slog.Default()).
		WithArtVerification(ver, oneLib(filepath.FromSlash("/lib")), rs.stat, localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(rs.probed) != 0 || len(ver.cleared) != 0 {
		t.Errorf("probed %v cleared %v, want neither", rs.probed, ver.cleared)
	}
	if !strings.Contains(out, "unverifiable=1") {
		t.Errorf("output %q missing unverifiable=1", out)
	}
}

// On object storage directory keys never exist, so the folder probe that
// tells "file deleted" from "folder unreachable" can't see anything and a
// missing file could never be cleared. The sweep is skipped outright rather
// than spend a HEAD per stored poster and fanart every run for nothing; the
// missing-art backfill still runs.
func TestRefreshMissingArtHandler_ObjectStoreSkipsVerification(t *testing.T) {
	root := filepath.FromSlash("/lib")
	poster, fanart := "Movie/poster.jpg", "Movie/fanart.jpg"
	rs := &recordingStat{existing: map[string]bool{filepath.Join(root, "Movie"): true}}
	ver := &stubArtVerifier{items: []media.ArtPathsItem{
		{ID: seqID(1), Type: "movie", PosterPath: &poster, FanartPath: &fanart},
	}}
	lister := &stubMissingArtLister{items: []media.ArtBackfillItem{{ID: seqID(9), Title: "No Poster"}}}
	enr := &stubMissingArtEnricher{}
	rootCalls := 0
	roots := func() map[uuid.UUID][]string {
		rootCalls++
		return oneLib(root)()
	}
	h := NewRefreshMissingArtHandler(lister, enr, slog.Default()).
		WithArtVerification(ver, roots, rs.stat, func() bool { return false })

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(rs.probed) != 0 || ver.listCalls != 0 || rootCalls != 0 {
		t.Errorf("probed %v, list calls %d, root lookups %d; want none on object storage",
			rs.probed, ver.listCalls, rootCalls)
	}
	if len(ver.cleared) != 0 {
		t.Errorf("cleared %v, want none", ver.cleared)
	}
	if !strings.Contains(out, "art_check=skipped (object storage)") || strings.Contains(out, "art_checked=") {
		t.Errorf("output %q: want the skipped note and no art_checked count", out)
	}
	if len(enr.called) != 1 || enr.called[0] != seqID(9) || enr.forced[seqID(9)] {
		t.Errorf("enriched %v (forced %v), want the missing-art pool still backfilled", enr.called, enr.forced)
	}
}

func TestRefreshMissingArtHandler_NoRootsSkipsVerification(t *testing.T) {
	poster := "Movie/poster.jpg"
	ver := &stubArtVerifier{items: []media.ArtPathsItem{{ID: seqID(1), Type: "movie", PosterPath: &poster}}}
	h := NewRefreshMissingArtHandler(&stubMissingArtLister{}, &stubMissingArtEnricher{}, slog.Default()).
		WithArtVerification(ver, func() map[uuid.UUID][]string { return nil }, statFor(nil), localDirs)

	out, err := h.Run(context.Background(), nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if ver.listCalls != 0 {
		t.Errorf("list calls: got %d, want 0 (no roots → nothing resolvable)", ver.listCalls)
	}
	if len(ver.cleared) != 0 {
		t.Errorf("cleared: got %v, want none", ver.cleared)
	}
	if !strings.Contains(out, "art_checked=0") {
		t.Errorf("output: got %q", out)
	}
}
