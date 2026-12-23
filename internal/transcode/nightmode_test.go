package transcode

import (
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func nightArgs(night bool, codec string, channels int) BuildArgs {
	return BuildArgs{InputPath: "/media/film.mkv", Encoder: EncoderCopy, IsH264: true, AudioCodec: codec,
		AudioChannels: channels, AudioStreamIndex: -1, SessionDir: "/tmp/s", SegmentPrefix: "seg", NightMode: night}
}

func TestBuildHLS_NightMode(t *testing.T) {
	on := BuildHLS(nightArgs(true, "aac", 6))
	if got := argAfter(on, "-af"); got != "aresample=async=1,"+NightModeFilter {
		t.Errorf("-af = %q", got)
	}
	if got := argAfter(on, "-ac"); got != "2" {
		t.Errorf("-ac = %q, want 2: the filter puts out stereo", got)
	}
	if got := argAfter(on, "-c:v"); got != "copy" {
		t.Errorf("-c:v = %q: night mode must not touch the picture", got)
	}

	resumed := nightArgs(true, "aac", 2)
	resumed.StartOffset = 90
	if got := argAfter(BuildHLS(resumed), "-af"); got != NightModeFilter {
		t.Errorf("resumed -af = %q, want the night chain alone", got)
	}

	off := BuildHLS(nightArgs(false, "aac", 6))
	if got := strings.Join(off, " "); strings.Contains(got, "acompressor") || argAfter(off, "-ac") != "6" {
		t.Errorf("night mode off must change nothing: %s", got)
	}

	// Never on music or audiobooks, whatever the job says.
	book := nightArgs(true, "aac", 6)
	book.AudioOnly = true
	if got := BuildHLS(book); strings.Contains(strings.Join(got, " "), "acompressor") || argAfter(got, "-ac") != "6" {
		t.Errorf("audio-only session was filtered: %v", got)
	}
}

// The server reads as fast as the source is played, whoever does the speeding
// up: the player (PlaybackRate) or the server (AudioRate).
func TestJobReadRate(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  TranscodeJob
		want float64
	}{
		{"normal", TranscodeJob{}, 1},
		{"video at 1.5x", TranscodeJob{PlaybackRate: 1.5}, 1.5},
		{"held to the maximum", TranscodeJob{PlaybackRate: 9}, MaxPlaybackRate},
		{"slower stays real time", TranscodeJob{PlaybackRate: 0.5}, 1},
		{"audiobook sped up here", TranscodeJob{AudioRate: 3}, 3},
		{"audiobook slowed down", TranscodeJob{AudioRate: 0.75}, 1},
	} {
		if got := tc.job.readRate(); got != tc.want {
			t.Errorf("%s: readRate = %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := readrateCatchupRate(true, 1); got != 2 {
		t.Errorf("catch-up at 1x = %v, want 2 as before", got)
	}
	// ffmpeg takes the catch-up rate only above the read rate.
	if got := readrateCatchupRate(true, 2); got != 4 {
		t.Errorf("catch-up at 2x = %v, want 4", got)
	}
	if got := readrateCatchupRate(false, 2); got != 0 {
		t.Errorf("unsupported catch-up = %v, want 0", got)
	}
}

func TestJobNeeds_NightModeAndPlaybackRate(t *testing.T) {
	if got := jobNeeds(TranscodeJob{}).Features; len(got) != 0 {
		t.Errorf("plain job needs %v", got)
	}
	got := jobNeeds(TranscodeJob{NightMode: true, PlaybackRate: 1.5}).Features
	if !slices.Contains(got, WorkerFeatureNightMode) || !slices.Contains(got, WorkerFeaturePlaybackRate) {
		t.Errorf("needs %v, want both features", got)
	}
	for _, f := range []string{WorkerFeatureNightMode, WorkerFeaturePlaybackRate} {
		if !slices.Contains(workerFeatures, f) {
			t.Errorf("this build's workers don't advertise %s", f)
		}
	}
	if got := playbackRateCostCenti(100, 2); got != 200 {
		t.Errorf("cost at 2x = %d, want 200", got)
	}
	if got := playbackRateCostCenti(100, 0); got != 100 {
		t.Errorf("cost at normal speed = %d, want 100", got)
	}
}

// runNightHLS runs BuildHLS's own arguments, unpaced, and returns the playlist.
func runNightHLS(t *testing.T, a BuildArgs) string {
	t.Helper()
	if err := os.MkdirAll(a.SessionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("ffmpeg", BuildHLS(a)...)
	cmd.Dir = a.SessionDir
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, b)
	}
	return filepath.Join(a.SessionDir, "index.m3u8")
}

// stereoDB decodes a file to stereo and returns each side's level in dBFS
// between two times.
func stereoDB(t *testing.T, path string) func(from, to float64) (left, right float64) {
	t.Helper()
	pcm, err := exec.Command("ffmpeg", "-v", "error", "-allowed_extensions", "ALL", "-i", path,
		"-vn", "-ac", "2", "-ar", "8000", "-f", "s16le", "-").Output()
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return func(from, to float64) (float64, float64) {
		var sum [2]float64
		n := 0
		for i := int(from*8000) * 4; i+4 <= len(pcm) && i < int(to*8000)*4; i += 4 {
			for side := range sum {
				v := float64(int16(binary.LittleEndian.Uint16(pcm[i+side*2:]))) / 32768
				sum[side] += v * v
			}
			n++
		}
		if n == 0 {
			t.Fatalf("%s has no sound between %v and %v s", path, from, to)
		}
		return 10 * math.Log10(sum[0]/float64(n)+1e-12), 10 * math.Log10(sum[1]/float64(n)+1e-12)
	}
}

// The real thing, through the arguments a remux session runs: a 5.1 film whose
// quiet speech (centre) and loud effects (every other speaker) alternate every
// 4 s. Night mode has to close most of the gap from both ends, and may not
// move the sound against the picture.
func TestNightMode_EvensOutLoudAndQuiet(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "film.mkv")
	const loud = "*gte(mod(t,8),4)"
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size=160x90:rate=24:duration=16",
		"-f", "lavfi", "-i", "aevalsrc='0.35*sin(2*PI*180*t)"+loud+"|0.35*sin(2*PI*195*t)"+loud+
			"|0.035*sin(2*PI*700*t)*lt(mod(t,8),4)|0.5*sin(2*PI*145*t)"+loud+
			"|0.3*sin(2*PI*250*t)"+loud+"|0.3*sin(2*PI*270*t)"+loud+"':c=5.1:s=48000:d=16",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "24", "-c:a", "ac3", "-b:a", "640k",
		src).CombinedOutput(); err != nil {
		t.Skipf("fixture: %v %s", err, b)
	}
	var gap, speech, effects [2]float64
	for i, night := range []bool{false, true} {
		a := nightArgs(night, "aac", 2)
		a.InputPath, a.SessionDir = src, filepath.Join(dir, map[bool]string{false: "off", true: "on"}[night])
		level := stereoDB(t, runNightHLS(t, a))
		speech[i], _ = level(9, 11.5)
		effects[i], _ = level(13, 15)
		gap[i] = effects[i] - speech[i]
		// The effects come in at 4 s, on time with the picture.
		if before, _ := level(3.80, 3.95); before > effects[i]-3 {
			t.Errorf("night=%v: loud before 4 s (%.1f dB)", night, before)
		}
		if after, _ := level(4.05, 4.20); after < speech[i]+3 && !night {
			t.Errorf("night=%v: effects late (%.1f dB)", night, after)
		}
	}
	t.Logf("speech %.1f → %.1f dB, effects %.1f → %.1f dB, gap %.1f → %.1f dB",
		speech[0], speech[1], effects[0], effects[1], gap[0], gap[1])
	if gap[0] < 18 {
		t.Fatalf("fixture gap %.1f dB: too small to test with", gap[0])
	}
	if gap[1] > 10 || gap[1] < 2 {
		t.Errorf("night mode leaves %.1f dB between speech and effects, want 2 to 10", gap[1])
	}
	if speech[1] < speech[0]+6 {
		t.Errorf("speech only went from %.1f to %.1f dB", speech[0], speech[1])
	}
	if effects[1] > effects[0]-3 {
		t.Errorf("effects only went from %.1f to %.1f dB", effects[0], effects[1])
	}
}

// One filter chain for every layout a file may have: it starts, and sound
// from the front reaches both sides.
func TestNightMode_EveryLayout(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	for _, layout := range []string{"mono", "stereo", "2.1", "quad", "5.0", "5.1", "5.1(side)", "6.1", "7.1"} {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			src := filepath.Join(dir, "film.mkv")
			if b, err := exec.Command("ffmpeg", "-v", "error", "-y",
				"-f", "lavfi", "-i", "testsrc=size=64x36:rate=24:duration=3",
				"-f", "lavfi", "-i", "sine=frequency=500:duration=3,aformat=channel_layouts=mono,pan="+layout+"|"+frontPan(layout),
				"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "flac", src).CombinedOutput(); err != nil {
				t.Fatalf("fixture: %v %s", err, b)
			}
			a := nightArgs(true, "aac", 2)
			a.InputPath, a.SessionDir = src, filepath.Join(dir, "out")
			left, right := stereoDB(t, runNightHLS(t, a))(1, 2)
			if left < -40 || right < -40 || math.Abs(left-right) > 1 {
				t.Errorf("left %.1f dB, right %.1f dB, want sound on both sides alike", left, right)
			}
		})
	}
}

func frontPan(layout string) string {
	if layout == "mono" {
		return "FC=c0"
	}
	return "FL=c0|FR=c0"
}
