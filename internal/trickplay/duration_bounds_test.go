package trickplay

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// spriteFilter pads the stream with clones of the last keyframe out to the
// item's duration, which comes from the file's own header. A 5 s MKV probed
// as 1e8 s wrote 1665 sprites (931 MB) in 45 s on its way to ~56 GB, on the
// single trickplay slot, with no timeout.

func TestGenerateSkipsImplausibleDuration(t *testing.T) {
	for _, dur := range []int{maxDurationSec + 1, 100_000_000} {
		store := &fakeStore{}
		root := t.TempDir()
		g := New(root, store, fakeLookup{path: filepath.Join(root, "forged.mkv"), fileID: uuid.New(), duration: dur}, silentLogger())
		err := g.Generate(context.Background(), uuid.New())
		if !errors.Is(err, ErrImplausibleDuration) {
			t.Fatalf("duration %d: want ErrImplausibleDuration, got %v", dur, err)
		}
		if store.pending != 0 || store.failed != 0 {
			t.Fatalf("duration %d: must be refused before any run is recorded: %+v", dur, store)
		}
	}
}

func TestGenerateSkipsSpecPastSpriteNumbering(t *testing.T) {
	// sprite_%03d.jpg sorts lexicographically only up to 1000 sheets.
	spec := Spec{IntervalSec: 1, ThumbWidth: 32, ThumbHeight: 18, GridCols: 1, GridRows: 1}
	store := &fakeStore{}
	root := t.TempDir()
	g := New(root, store, fakeLookup{path: filepath.Join(root, "x.mkv"), duration: 2000}, silentLogger()).WithSpec(spec)
	if err := g.Generate(context.Background(), uuid.New()); !errors.Is(err, ErrImplausibleDuration) {
		t.Fatalf("2000 sheets: want ErrImplausibleDuration, got %v", err)
	}
}

func TestQueue_ImplausibleDurationIsSkipped(t *testing.T) {
	g := newQueueGen()
	store := newQueueStore()
	q := NewQueue(g, store, silentLogger())
	id := uuid.New()
	g.errFor[id] = fmt.Errorf("%w: %s", ErrImplausibleDuration, id)
	if out, err := q.Process(context.Background(), id, time.Time{}); err != nil || out != OutcomeSkipped {
		t.Fatalf("Process = %v, %v; want skipped", out, err)
	}
	if _, ok := store.skipped[id]; !ok {
		t.Fatal("item not marked skipped")
	}
}

func TestSpriteTimeout(t *testing.T) {
	if got := spriteTimeout(0); got != spriteTimeoutBase {
		t.Fatalf("spriteTimeout(0) = %v", got)
	}
	// A 2 h film gets an hour on top of the base: real runs read the whole
	// file (keyframe decode only), so the budget scales with its length.
	if got, want := spriteTimeout(7200), spriteTimeoutBase+time.Hour; got != want {
		t.Fatalf("spriteTimeout(7200) = %v, want %v", got, want)
	}
	if got := spriteTimeout(maxDurationSec); got > spriteTimeoutBase+time.Duration(maxDurationSec/2)*time.Second {
		t.Fatalf("spriteTimeout(max) = %v", got)
	}
}

// TestGenerateSpritesHonoursTimeout runs the real ffmpeg with a timeout too
// short to finish and checks the run is killed, not waited out.
func TestGenerateSpritesHonoursTimeout(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "in.mkv")
	gen := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=160x90:r=10:d=20",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "10", src)
	if err := gen.Run(); err != nil {
		t.Fatalf("generate clip: %v", err)
	}
	orig := spriteTimeout
	spriteTimeout = func(int) time.Duration { return 50 * time.Millisecond }
	defer func() { spriteTimeout = orig }()

	start := time.Now()
	// A forged-length run: 20 s of real video padded out to 30 days.
	_, err := generateSprites(context.Background(), src, nil, filepath.Join(dir, "out"), Default, 30*24*3600)
	if err == nil {
		t.Fatal("run finished inside a 50 ms budget; the test needs a longer pad")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a deadline error, got %v", err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Fatalf("timed-out run took %v to stop", took)
	}
}
