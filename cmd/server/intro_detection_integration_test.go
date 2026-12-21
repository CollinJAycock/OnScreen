//go:build integration

// Intro detection's attempt records (migration 00074) against a real
// Postgres, through the production media adapter and service, with the
// external tools (ffmpeg, fpcalc) replaced by counting fakes:
//
//   - a season where detection finds no intro is not decoded again on the
//     next automatic pass, only once its episode files change;
//   - a season that comes back examines only its new or changed episodes
//     (plus a few neighbours to align against), and skips credits detection
//     where a credits marker exists;
//   - the admin re-run stays unconditional.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_IntroDetection
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/intromarker"
	"github.com/onscreen/onscreen/internal/testdb"
)

type introFixture struct {
	t    *testing.T
	pool *pgxpool.Pool
	lib  uuid.UUID
	show uuid.UUID
	dir  string

	frames map[string][]uint32 // fingerprint per file path
	fails  map[string]error    // fingerprint error per file path
	fp, bd map[string]int      // tool calls per file path
}

func newIntroFixture(t *testing.T) *introFixture {
	t.Helper()
	pool := testdb.New(t)
	lib, err := gen.New(pool).CreateLibrary(context.Background(), gen.CreateLibraryParams{
		Name: "Shows-" + uuid.NewString()[:6], Type: "show", ScanPaths: []string{t.TempDir()},
		Agent: "tmdb", Language: "en", ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &introFixture{t: t, pool: pool, lib: lib.ID, dir: t.TempDir(),
		frames: map[string][]uint32{}, fails: map[string]error{}, fp: map[string]int{}, bd: map[string]int{}}
	f.show = f.item("show", "Show "+uuid.NewString()[:6], nil, nil)
	return f
}

func (f *introFixture) item(typ, title string, parent *uuid.UUID, index *int) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `
		INSERT INTO media_items (library_id, type, title, sort_title, parent_id, index, duration_ms)
		VALUES ($1, $2, $3, $3, $4, $5, CASE WHEN $2 = 'episode' THEN 1500000 END) RETURNING id`,
		f.lib, typ, title, parent, index).Scan(&id); err != nil {
		f.t.Fatalf("insert %s: %v", typ, err)
	}
	return id
}

func (f *introFixture) season(n int) uuid.UUID {
	return f.item("season", fmt.Sprintf("Season %d", n), &f.show, &n)
}

// episode adds an episode with a file on disk carrying the given fingerprint.
func (f *introFixture) episode(season uuid.UUID, index int, frames []uint32) (uuid.UUID, string) {
	f.t.Helper()
	id := f.item("episode", fmt.Sprintf("Episode %d", index), &season, &index)
	path := filepath.Join(f.dir, uuid.NewString()+".mkv")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `
		INSERT INTO media_files (media_item_id, file_path, file_size, file_hash) VALUES ($1, $2, 1000, $3)`,
		id, path, uuid.NewString()); err != nil {
		f.t.Fatal(err)
	}
	f.frames[path] = frames
	return id, path
}

func (f *introFixture) detector() *intromarker.Detector {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &mediaAdapter{q: gen.New(f.pool)}
	return intromarker.New(f.pool, media.NewService(a, a, logger), logger).WithTools(
		func(_ context.Context, path string, _, _ int) ([]uint32, error) {
			f.fp[path]++
			if err := f.fails[path]; err != nil {
				return nil, err
			}
			return f.frames[path], nil
		},
		func(_ context.Context, path string, _, _ int) (int64, error) {
			f.bd[path]++
			return 0, nil
		})
}

// calls returns and resets the tool call totals.
func (f *introFixture) calls() (fp, bd int) {
	for _, n := range f.fp {
		fp += n
	}
	for _, n := range f.bd {
		bd += n
	}
	f.fp, f.bd = map[string]int{}, map[string]int{}
	return fp, bd
}

func (f *introFixture) markers(kind string) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM intro_markers im JOIN media_items ep ON ep.id = im.media_item_id
		WHERE ep.library_id = $1 AND im.kind = $2`, f.lib, kind).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func randomFrames(seed uint64, n int) []uint32 {
	rng := rand.New(rand.NewPCG(seed, seed*7+1))
	out := make([]uint32, n)
	for i := range out {
		out[i] = rng.Uint32()
	}
	return out
}

func TestIntegration_IntroDetection_NoIntroSeasonNotRedecoded(t *testing.T) {
	f := newIntroFixture(t)
	ctx := context.Background()
	det := f.detector()
	s := f.season(0) // specials: no shared intro
	var eps []uuid.UUID
	var paths []string
	for i := 1; i <= 3; i++ {
		id, p := f.episode(s, i, randomFrames(uint64(i), 300))
		eps, paths = append(eps, id), append(paths, p)
	}

	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if fp, bd := f.calls(); fp != 3 || bd != 3 {
		t.Fatalf("first pass: %d fingerprints, %d blackdetects; want 3, 3", fp, bd)
	}
	if f.markers("intro") != 0 {
		t.Fatal("random audio produced an intro")
	}

	// Nothing changed: the season is not decoded again.
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if fp, bd := f.calls(); fp != 0 || bd != 0 {
		t.Fatalf("unchanged no-intro season re-decoded: %d fingerprints, %d blackdetects", fp, bd)
	}

	// A new episode: it is examined, with its neighbours to align against;
	// only it is blackdetected.
	newEp, newPath := f.episode(s, 4, randomFrames(99, 300))
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if f.fp[newPath] != 1 || f.bd[newPath] != 1 {
		t.Errorf("new episode: %d fingerprints, %d blackdetects; want 1, 1", f.fp[newPath], f.bd[newPath])
	}
	if fp, bd := f.calls(); fp != 4 || bd != 1 {
		t.Errorf("new-episode pass: %d fingerprints, %d blackdetects; want 4 (it + 3 neighbours), 1", fp, bd)
	}
	_ = newEp

	// A replaced file (new hash): only that episode is re-examined; one with
	// a credits marker isn't blackdetected again.
	if _, err := f.pool.Exec(ctx, `UPDATE media_files SET file_hash = 'replaced', file_size = 2000 WHERE file_path = $1`, paths[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE media_files SET file_hash = 'replaced' WHERE file_path = $1`, paths[2]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO intro_markers (media_item_id, kind, start_ms, end_ms, source)
		VALUES ($1, 'credits', 1400000, 1500000, 'manual')`, eps[2]); err != nil {
		t.Fatal(err)
	}
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if f.bd[paths[1]] != 1 || f.bd[paths[2]] != 0 || f.bd[paths[0]] != 0 {
		t.Errorf("replaced-file pass blackdetected %v; want only the replaced episode without a credits marker", f.bd)
	}
	if f.fp[paths[1]] != 1 || f.fp[paths[2]] != 1 {
		t.Errorf("replaced episodes not fingerprinted: %v", f.fp)
	}
	f.calls()

	// The admin re-run is unconditional.
	if err := det.RedetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if fp, bd := f.calls(); fp != 4 || bd != 4 {
		t.Errorf("admin re-run: %d fingerprints, %d blackdetects; want every episode (4, 4)", fp, bd)
	}
	// ...and DetectSeason too.
	if err := det.DetectSeason(ctx, s); err != nil {
		t.Fatal(err)
	}
	if fp, _ := f.calls(); fp != 4 {
		t.Errorf("DetectSeason fingerprinted %d episodes, want 4", fp)
	}
	// After either, the automatic pass has nothing to do.
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if fp, bd := f.calls(); fp != 0 || bd != 0 {
		t.Errorf("automatic pass after the admin re-run: %d fingerprints, %d blackdetects", fp, bd)
	}
}

func TestIntegration_IntroDetection_IntroSeasonMarkedOnce(t *testing.T) {
	f := newIntroFixture(t)
	ctx := context.Background()
	det := f.detector()
	s := f.season(1)
	intro := randomFrames(4242, 80)
	for i := 1; i <= 4; i++ {
		frames := append(append([]uint32{}, intro...), randomFrames(uint64(100+i), 200)...)
		f.episode(s, i, frames)
	}
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if n := f.markers("intro"); n != 4 {
		t.Fatalf("intro markers = %d, want 4", n)
	}
	f.calls()
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if fp, bd := f.calls(); fp != 0 || bd != 0 {
		t.Errorf("fully marked season re-decoded: %d, %d", fp, bd)
	}
}

// A missing tool is not the file's fault: nothing is recorded, and the next
// pass tries again. The first exec.ErrNotFound stops the whole pass, rather
// than decode every remaining episode's audio only for the tool to fail on
// each, and the pass returns it for the caller to log once.
func TestIntegration_IntroDetection_ToolMissingRetries(t *testing.T) {
	f := newIntroFixture(t)
	ctx := context.Background()
	det := f.detector()
	var paths []string
	for sn := 1; sn <= 2; sn++ {
		s := f.season(sn)
		for i := 1; i <= 2; i++ {
			_, p := f.episode(s, i, randomFrames(uint64(10*sn+i), 300))
			f.fails[p] = fmt.Errorf("fpcalc %s: %w", p, &exec.Error{Name: "fpcalc", Err: exec.ErrNotFound})
			paths = append(paths, p)
		}
	}
	if err := det.DetectLibrary(ctx, f.lib); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("pass with fpcalc missing: err = %v, want exec.ErrNotFound", err)
	}
	if fp, bd := f.calls(); fp != 1 || bd != 0 {
		t.Fatalf("first pass: %d fingerprints, %d blackdetects; want 1, 0 (stopped at the first missing tool)", fp, bd)
	}
	for _, p := range paths {
		delete(f.fails, p)
	}
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if fp, _ := f.calls(); fp != 4 {
		t.Errorf("pass after the tool came back fingerprinted %d, want 4 (retry)", fp)
	}
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if fp, _ := f.calls(); fp != 0 {
		t.Errorf("third pass fingerprinted %d, want 0", fp)
	}
}

// A new episode whose file isn't on disk can't be fingerprinted, so its
// neighbours aren't fingerprinted for it either: they used to be (10 minutes
// of audio each), on every pass while the file stayed missing, since the
// season is left unrecorded for a retry.
func TestIntegration_IntroDetection_MissingTargetFileSkipsNeighbours(t *testing.T) {
	f := newIntroFixture(t)
	ctx := context.Background()
	det := f.detector()
	s := f.season(1)
	for i := 1; i <= 3; i++ {
		f.episode(s, i, randomFrames(uint64(i), 300))
	}
	if err := det.DetectLibrary(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	f.calls()

	_, path := f.episode(s, 4, randomFrames(4, 300))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		if err := det.DetectLibrary(ctx, f.lib); err != nil {
			t.Fatal(err)
		}
		if fp, bd := f.calls(); fp != 0 || bd != 0 {
			t.Errorf("pass %d with the new episode's file missing: %d fingerprints, %d blackdetects; want none", pass, fp, bd)
		}
	}
}
