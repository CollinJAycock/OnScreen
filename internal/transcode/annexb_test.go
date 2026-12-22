package transcode

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A video copy into MPEG-TS segments names the Annex B filter for its codec;
// fMP4, re-encodes, audio-only sessions and other codecs get none of it.
func TestBuildHLS_TSCopyAnnexB(t *testing.T) {
	build := func(a BuildArgs) []string {
		a.InputPath, a.SessionDir, a.SegmentPrefix = "/media/clip.mp4", "/tmp/sessions/x", "seg"
		a.AudioStreamIndex = -1
		if a.AudioCodec == "" {
			a.AudioCodec = "aac"
		}
		return BuildHLS(a)
	}
	for _, tc := range []struct {
		name string
		a    BuildArgs
		want string // "" = no -bsf:v at all
	}{
		{"H.264 copy into TS", BuildArgs{Encoder: EncoderCopy, IsH264: true}, h264AnnexBBSF},
		{"H.264 copy, VOD-remux pieces", BuildArgs{Encoder: EncoderCopy, IsH264: true, KeyframePieces: true}, h264AnnexBBSF},
		{"HEVC copy into TS on request", BuildArgs{Encoder: EncoderCopy, IsHEVC: true, TSSegments: true}, hevcAnnexBBSF},
		{"HEVC copy into fMP4", BuildArgs{Encoder: EncoderCopy, IsHEVC: true}, ""},
		{"H.264 copy forced to fMP4 (TrueHD passthrough)", BuildArgs{Encoder: EncoderCopy, IsH264: true, AudioCodec: "copy", AudioPassthrough: true}, ""},
		{"H.264 re-encode", BuildArgs{Encoder: EncoderSoftware, IsH264: true}, ""},
		{"another codec copied (no filter for it)", BuildArgs{Encoder: EncoderCopy}, ""},
		{"audio only", BuildArgs{Encoder: EncoderCopy, IsH264: true, AudioOnly: true}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := build(tc.a)
			got := argAfter(args, "-bsf:v")
			if got != tc.want {
				t.Errorf("-bsf:v %q, want %q in: %s", got, tc.want, strings.Join(args, " "))
			}
			if n := strings.Count(strings.Join(args, " "), "-bsf:v"); n > 1 {
				t.Errorf("%d -bsf:v options, want at most 1", n)
			}
		})
	}
}

// The real thing. An MP4 whose first NAL unit is one byte long (an empty SEI,
// as some encoders write: Bodycam (2026) WEBRip on QA) starts its first sample
// with 00 00 00 01, so ffmpeg's mpegts muxer took it for Annex B and wrote the
// whole remux length-prefixed with no SPS/PPS. The server's own args must give
// segments that open with parameter sets, and no "startcode missing".
func TestBuildHLS_TSCopyAnnexB_ffmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	raw := filepath.Join(dir, "raw.h264")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=24:duration=6",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-bsf:v", "h264_mp4toannexb", "-f", "h264", raw).CombinedOutput(); err != nil {
		t.Skipf("fixture: %v %s", err, b)
	}
	es, err := os.ReadFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	quirk := filepath.Join(dir, "quirk.h264")
	if err := os.WriteFile(quirk, append([]byte{0, 0, 0, 1, 0x06}, es...), 0o644); err != nil {
		t.Fatal(err)
	}
	// Video-only MP4 first (the raw stream has no timestamps, so muxing the
	// audio in the same step lets -shortest cut it to nothing), then the audio
	// the server's args map (0:a:0) with the video copied, first NAL intact.
	vonly := filepath.Join(dir, "quirk_v.mp4")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-r", "24", "-i", quirk, "-c", "copy", vonly).CombinedOutput(); err != nil {
		t.Skipf("fixture mp4: %v %s", err, b)
	}
	src := filepath.Join(dir, "quirk.mp4")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", vonly, "-f", "lavfi", "-i", "sine=frequency=440:duration=6",
		"-map", "0:v", "-map", "1:a", "-c:v", "copy", "-c:a", "aac", "-shortest", "-movflags", "+faststart", src).CombinedOutput(); err != nil {
		t.Skipf("fixture mp4 with audio: %v %s", err, b)
	}
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	args := BuildHLS(BuildArgs{InputPath: src, Encoder: EncoderCopy, IsH264: true, AudioStreamIndex: -1, AudioCodec: "aac",
		SessionDir: out, SegmentPrefix: "seg"})
	// Drop pacing so the test doesn't run in real time.
	var trimmed []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-readrate" || args[i] == "-readrate_initial_burst" || args[i] == "-readrate_catchup" {
			i++
			continue
		}
		trimmed = append(trimmed, args[i])
	}
	cmd := exec.Command("ffmpeg", trimmed...)
	cmd.Dir = out
	log, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, log)
	}
	if bytes.Contains(log, []byte("startcode missing")) {
		t.Errorf("ffmpeg wrote length-prefixed H.264 into TS:\n%s", log)
	}
	segs, _ := filepath.Glob(filepath.Join(out, "*.ts"))
	if len(segs) == 0 {
		t.Fatalf("no segments in %s", out)
	}
	es0 := filepath.Join(dir, "seg0.h264")
	if b, err := exec.Command("ffmpeg", "-v", "error", "-y", "-i", segs[0], "-map", "0:v:0", "-c", "copy", "-f", "h264", es0).CombinedOutput(); err != nil {
		t.Fatalf("first segment has no decodable H.264 (no SPS/PPS?): %v %s", err, b)
	}
	got, _ := os.ReadFile(es0)
	if !bytes.Contains(got, []byte{0, 0, 1, 0x67}) && !bytes.Contains(got, []byte{0, 0, 1, 0x27}) {
		t.Error("first segment carries no SPS")
	}
}
