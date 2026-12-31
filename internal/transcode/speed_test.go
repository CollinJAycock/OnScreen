package transcode

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The clips are what they are meant to be: a film in 1080p, and one in 4K whose HDR has to
// be turned into ordinary colours. Without the right marks that fails, and a box would look
// as if it couldn't do it at all.
func TestSpeedClips(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " isn't here")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	want := map[string]string{
		"hd.mkv":  "h264,1920,1080,yuv420p",
		"uhd.mkv": "hevc,3840,2160,yuv420p10le,tv,bt2020nc,smpte2084,bt2020",
	}
	clips := speedClips(0.2)
	for _, c := range clips {
		path := filepath.Join(t.TempDir(), c.name)
		if out, err := exec.CommandContext(ctx, "ffmpeg", c.args(path)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", c.name, err, out)
		}
		out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "v", "-of", "csv=p=0", "-show_entries",
			"stream=codec_name,width,height,pix_fmt,color_range,color_space,color_transfer,color_primaries", path).Output()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(out)); !strings.HasPrefix(got, want[c.name]) {
			t.Errorf("%s: %s, want %s", c.name, got, want[c.name])
		}
	}
	if len(clips) != 2 || !clips[1].job.NeedsToneMap || clips[0].job.NeedsToneMap {
		t.Error("the second clip is the one with HDR")
	}
}
