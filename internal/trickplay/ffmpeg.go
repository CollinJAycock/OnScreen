package trickplay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/onscreen/onscreen/internal/ffsafe"
	"github.com/onscreen/onscreen/internal/lowprio"
)

// generateSprites extracts thumbnails from inputPath every spec.IntervalSec
// seconds, scales them into spec.ThumbWidth × spec.ThumbHeight boxes
// (letterboxed to preserve aspect), and packs them into sprite sheets of
// spec.GridCols × spec.GridRows using ffmpeg's tile filter. Each sheet is
// written as sprite_%d.jpg in outDir. Returns the sorted list of produced
// sprite filenames (basenames, not full paths).
//
// ffmpeg is shelled out with a single command; we trust its tile filter to
// handle tail padding for the last partial sheet.
//
// parts, when it names two or more files, is a stacked movie: the sprites are
// cut from all of them in order, through a concat list written to a private
// temp file (never into outDir, which is served).
func generateSprites(ctx context.Context, inputPath string, parts []ffsafe.ConcatPart, outDir string, spec Spec, durationSec int) ([]string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("trickplay mkdir %s: %w", outDir, err)
	}

	vf := spriteFilter(spec, durationSec)

	// %03d in the output template: ffmpeg emits sprite_000.jpg,
	// sprite_001.jpg, … which sort lexicographically.
	outPattern := filepath.Join(outDir, "sprite_%03d.jpg")

	// Confine the demuxer to this input's protocols so a crafted source
	// can't reach the network (must precede -i). See internal/ffsafe.
	inArgs := []string{"-protocol_whitelist", ffsafe.Whitelist(inputPath)}
	if len(parts) > 1 {
		list, err := os.CreateTemp("", "onscreen-trickplay-*.ffconcat")
		if err != nil {
			return nil, fmt.Errorf("trickplay concat list: %w", err)
		}
		listPath := list.Name()
		_ = list.Close()
		defer func() { _ = os.Remove(listPath) }()
		if err := ffsafe.WriteConcatList(listPath, parts); err != nil {
			return nil, fmt.Errorf("trickplay concat list: %w", err)
		}
		inputPath = listPath
		inArgs = ffsafe.ConcatInputArgs(parts)
	}

	// Decode keyframes only (-skip_frame nokey, before -i): the fps filter
	// keeps one frame per IntervalSec, so decoding every frame of the file
	// was almost all wasted work — a full software decode of a 4K HEVC film
	// pinned every core for most of an hour, and the backfill runs through
	// the whole library on the server's own CPU. Each thumb is now the
	// keyframe at or before its slot, at most a GOP (a few seconds) early,
	// for ~1% of the CPU (spriteFilter pads the tail past the last
	// keyframe). lowprio caps the threads of what is left and its priority,
	// so a backfill can't starve playback or Postgres.
	args := []string{
		"-nostdin", "-hide_banner", "-loglevel", "error",
		"-y",
		"-skip_frame", "nokey",
	}
	args = append(args, lowprio.InputArgs()...)
	args = append(args, inArgs...)
	args = append(args,
		"-i", inputPath,
		"-an", "-sn",
		"-vf", vf,
		"-qscale:v", "5",
	)
	args = append(args, lowprio.OutputArgs()...)
	args = append(args, outPattern)
	// Bound the run. lowprio.Run is Start+Wait, and the queue has one slot,
	// so a run that never ends (a stalled network share, or a padded-out
	// forged duration) used to hold every other item's thumbnails forever.
	budget := spriteTimeout(durationSec)
	runCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "ffmpeg", args...)
	stderr := &strings.Builder{}
	cmd.Stderr = stderr
	if err := lowprio.Run(cmd); err != nil {
		if ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("trickplay ffmpeg %s: no result within %s: %w", inputPath, budget, runCtx.Err())
		}
		return nil, fmt.Errorf("trickplay ffmpeg %s: %w (stderr: %s)", inputPath, err, strings.TrimSpace(stderr.String()))
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		return nil, fmt.Errorf("trickplay readdir %s: %w", outDir, err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		n := e.Name()
		if strings.HasPrefix(n, "sprite_") && strings.HasSuffix(n, ".jpg") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, fmt.Errorf("trickplay ffmpeg produced no sprites for %s", inputPath)
	}
	return names, nil
}

// spriteTimeoutBase is the part of a sprite run's budget that doesn't scale
// with the item's length (ffmpeg start-up, opening the file, a slow disk).
const spriteTimeoutBase = 30 * time.Minute

// spriteTimeout bounds one sprite run: the base plus half the item's
// duration. A run reads the whole file but decodes keyframes only, so a 2 h
// film gets 90 minutes, enough to read an 80 GB remux at under 20 MB/s. The
// duration it scales with is already capped (maxDurationSec, and the
// scanner's clamp), so the budget is too. A variable so tests can shorten it.
var spriteTimeout = func(durationSec int) time.Duration {
	return spriteTimeoutBase + time.Duration(durationSec/2)*time.Second
}

// spriteFilter is the -vf graph for one sprite run. The decoder only hands
// it keyframes (see generateSprites), so tpad repeats the last one forever
// and trim stops the stream at the item's duration: without them a file whose
// final keyframe lands more than an interval before the end comes up a thumb
// or a whole sheet short, and WriteVTT fails the run. trim counts duration
// from the first frame, not absolute timestamps, so a stream that doesn't
// start at 0 (MPEG-TS) isn't cut off. fps=1/N samples one frame
// every N seconds. scale+pad letterboxes each thumb into a fixed WxH box so
// the VTT #xywh coordinates line up regardless of the source video's aspect
// ratio. tile packs them into a CxR grid per output file. format=yuvj420p
// converts to full range: ffmpeg 8's mjpeg encoder refuses the limited-range
// YUV nearly all video uses ("Non full-range YUV is non-standard") unless
// -strict unofficial, which writes JPEGs browsers render washed out.
func spriteFilter(spec Spec, durationSec int) string {
	return fmt.Sprintf(
		"tpad=stop=-1:stop_mode=clone,trim=duration=%d,fps=1/%d,scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,tile=%dx%d,format=yuvj420p",
		durationSec, spec.IntervalSec,
		spec.ThumbWidth, spec.ThumbHeight,
		spec.ThumbWidth, spec.ThumbHeight,
		spec.GridCols, spec.GridRows,
	)
}
