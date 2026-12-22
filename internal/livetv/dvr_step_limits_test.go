package livetv

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeDetectMain is commercial detection's ffmpeg: it records its argv in
// the file named by DVR_FAKE_DETECT, then writes ~1.5 MB of '\r'-ended
// progress updates with no newline (what ffmpeg's stats line does over a
// long stretch with no black/silence event) followed by a detection line,
// and exits 0.
func fakeDetectMain() {
	_ = os.WriteFile(os.Getenv("DVR_FAKE_DETECT"), []byte(strings.Join(os.Args[1:], "\n")), 0o644)
	w := bufio.NewWriter(os.Stderr)
	for i := 0; i < 20000; i++ {
		_, _ = w.WriteString("frame=12345 fps=250 q=-0.0 size=N/A time=01:23:45.67 bitrate=N/A speed=10.0x    \r")
	}
	_, _ = w.WriteString("\n[blackdetect @ 0x1] black_start:10 black_end:11 black_duration:1\n")
	_ = w.Flush()
	os.Exit(0)
}

// fakeHangMain is a wedged ffmpeg/ffprobe: it never finishes.
func fakeHangMain() {
	time.Sleep(10 * time.Minute)
	os.Exit(0)
}

// within runs f and fails the test if it doesn't return in time. ctx is
// cancelled at cleanup, so a step left hanging by a failure is killed.
func within(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("still blocked after %s: the single post-processing runner would be wedged", d)
	}
}

// A stderr "line" past parseDetectOutput's 1 MB token used to stop the
// scanner with nothing draining the pipe: ffmpeg blocked on its write,
// cmd.Wait never returned, and the single runner (with every later
// recording's post-processing) waited forever. Detection now asks for
// -nostats and drains stderr to EOF.
func TestHeuristicCommercials_OverlongStderrLineDoesNotDeadlock(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("DVR_FAKE_DETECT", argsFile)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pp := NewPostProcessor(PostProcessConfig{FFmpegBin: os.Args[0]}, newPPFakeStore(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	var err error
	within(t, 30*time.Second, func() {
		_, err = pp.heuristicCommercials(ctx, "rec.ts", mediaInfo{HasVideo: true, HasAudio: true, DurationSec: 3600})
	})
	if err != nil {
		t.Fatalf("detection: %v", err)
	}
	args, rerr := os.ReadFile(argsFile)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains("\n"+string(args)+"\n", "\n-nostats\n") {
		t.Errorf("detection args lack -nostats:\n%s", args)
	}
}

func shortStepLimits(t *testing.T) {
	t.Helper()
	oldProbe, oldSlack := ppProbeTimeout, ppStepSlack
	ppProbeTimeout, ppStepSlack = 300*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { ppProbeTimeout, ppStepSlack = oldProbe, oldSlack })
}

// A wedged ffprobe or ffmpeg step fails its job instead of holding the
// runner: each step runs under a deadline derived from the recording.
func TestPostProcess_WedgedStepsAreStopped(t *testing.T) {
	shortStepLimits(t)
	t.Setenv("DVR_FAKE_HANG", "1")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pp := NewPostProcessor(PostProcessConfig{FFmpegBin: os.Args[0], FFprobeBin: os.Args[0]}, newPPFakeStore(),
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	src := filepath.Join(t.TempDir(), "rec.ts")
	tiny := mediaInfo{HasVideo: true, HasAudio: true, DurationSec: 0.001}

	within(t, 30*time.Second, func() {
		if _, err := pp.probeMedia(ctx, src); err == nil || !strings.Contains(err.Error(), "stopped") {
			t.Errorf("probe: err = %v, want a stopped-after-timeout error", err)
		}
	})
	within(t, 30*time.Second, func() {
		_, err := pp.rewrite(ctx, uuid.New(), src, src+".out.mkv", PostProcessSettings{Remux: true}, tiny)
		if err == nil || !strings.Contains(err.Error(), "stopped") {
			t.Errorf("remux: err = %v, want a stopped-after-timeout error", err)
		}
	})
	within(t, 30*time.Second, func() {
		if _, err := pp.heuristicCommercials(ctx, src, tiny); err == nil || !strings.Contains(err.Error(), "stopped") {
			t.Errorf("detection: err = %v, want a stopped-after-timeout error", err)
		}
	})
}

func TestStepTimeout(t *testing.T) {
	slack := ppStepSlack
	if got := stepTimeout(3600, transcodeSpeedFactor); got != slack+8*time.Hour {
		t.Errorf("1 h transcode: %v", got)
	}
	if got := stepTimeout(0, copySpeedFactor); got != slack+12*time.Hour {
		t.Errorf("unknown duration: %v, want the 12 h stand-in", got)
	}
	if got := stepTimeout(1e12, copySpeedFactor); got != slack+48*time.Hour {
		t.Errorf("absurd duration: %v, want the 48 h cap", got)
	}
}
