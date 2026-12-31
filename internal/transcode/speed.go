package transcode

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// EncoderName is the encoder this worker picks when it may choose.
func (w *Worker) EncoderName() string { return string(BestH264Encoder(w.encoders)) }

// clip is a short film that MeasureSpeed makes and converts.
type clip struct {
	name    string
	seconds float64
	make    []string // ffmpeg arguments, without the output
	job     TranscodeJob
}

// speedLimit ends a measurement. Whatever hasn't finished by then is far too slow. It is
// below idleKillThreshold, which would end it too.
const speedLimit = 50 * time.Second

// MeasureSpeed converts two short clips the way a film is converted for somebody who is
// watching, and returns how many seconds of film that is in a second: for 1080p, and for
// 4K with HDR that is turned into ordinary colours. 0 is for what can't be converted at
// all.
func (w *Worker) MeasureSpeed(ctx context.Context) (hd, uhd float64, err error) {
	dir, err := os.MkdirTemp("", "onscreen-speed-")
	if err != nil {
		return 0, 0, err
	}
	defer os.RemoveAll(dir)
	clips := speedClips(1)
	speeds := make([]float64, len(clips))
	for i, c := range clips {
		if speeds[i], err = w.measure(ctx, filepath.Join(dir, c.name), c); err != nil {
			return 0, 0, fmt.Errorf("measure %s: %w", c.name, err)
		}
	}
	return speeds[0], speeds[1], nil
}

// speedClips are the films to convert. part makes them shorter, for tests.
func speedClips(part float64) []clip {
	one := func(name, size string, seconds float64, job TranscodeJob, look string, encode ...string) clip {
		seconds *= part
		return clip{name, seconds, append([]string{"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=24:duration=%g", size, seconds),
			"-vf", "noise=alls=8:allf=t," + look, "-preset", "ultrafast"}, encode...), job}
	}
	return []clip{
		one("hd.mkv", "1920x1080", 10, TranscodeJob{IsH264: true, Width: 1920, Height: 1080, BitrateKbps: 8000},
			"format=yuv420p", "-c:v", "libx264", "-b:v", "10M"),
		one("uhd.mkv", "3840x2160", 5, TranscodeJob{IsHEVC: true, NeedsToneMap: true, Width: 1920, Height: 1080, BitrateKbps: 8000},
			"format=yuv420p10le,setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc:range=tv",
			"-c:v", "libx265", "-b:v", "30M", "-x265-params", "log-level=error"),
	}
}

func (c clip) args(path string) []string {
	return append(append([]string{"-hide_banner", "-v", "error", "-y"}, c.make...), path)
}

func (w *Worker) measure(ctx context.Context, path string, c clip) (float64, error) {
	making, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(making, "ffmpeg", c.args(path)...).CombinedOutput(); err != nil { //nolint:gosec // G204: our own arguments
		return 0, fmt.Errorf("make a clip: %w: %s", err, out)
	}
	id := "speed-" + uuid.NewString()
	job := c.job
	job.SessionID, job.FilePath, job.SessionDir, job.Decision, job.AudioStreamIndex, job.NoAudio = id, path, SessionDir(id), "transcode", -1, true
	now := time.Now()
	if err := w.store.Create(ctx, Session{ID: id, Decision: "transcode", FilePath: path, CreatedAt: now, LastActivityAt: now}); err != nil {
		return 0, err
	}
	defer func() {
		_ = w.store.Delete(context.WithoutCancel(ctx), id)
		_ = os.RemoveAll(SessionDir(id))
	}()
	running, stop := context.WithTimeout(ctx, speedLimit)
	defer stop()
	err := w.runJob(running, job)
	took := time.Since(now)
	switch {
	case ctx.Err() != nil:
		return 0, ctx.Err()
	case running.Err() != nil:
		return c.seconds / speedLimit.Seconds(), nil // or less
	case err != nil:
		return 0, err
	}
	// Whether it did all of it: an encoder that fails leaves nothing behind.
	if n := HighestSegmentIndex(SessionDir(id), ".ts"); n < 0 {
		return 0, nil
	}
	return math.Round(100*c.seconds/took.Seconds()) / 100, nil
}
