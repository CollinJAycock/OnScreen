package scanner

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A container's declared duration is attacker-controlled: a 5 s MKV whose
// Segment Duration says 1e8 s probes as 1e8 s, and the ABR playlist, VOD
// remux plan and trickplay renderer all size their work from it.

func TestPlausibleDurationSec(t *testing.T) {
	const week = 7 * 24 * 3600
	av := func(dur string, tags map[string]string) ffprobeStream {
		return ffprobeStream{CodecType: "video", Duration: dur, Tags: tags}
	}
	cases := []struct {
		name string
		in   ffprobeOutput
		want float64
	}{
		{"movie", ffprobeOutput{
			Format:  ffprobeFormat{Duration: "7200.040000", Size: "4000000000"},
			Streams: []ffprobeStream{av("7200.040000", nil), {CodecType: "audio", Duration: "7199.98"}},
		}, 7200.04},
		{"mkv with statistics tags", ffprobeOutput{
			Format: ffprobeFormat{Duration: "5400.5", Size: "2000000000"},
			Streams: []ffprobeStream{
				av("", map[string]string{"DURATION": "01:30:00.500000000"}),
				{CodecType: "audio", Tags: map[string]string{"DURATION-eng": "01:29:59.990000000"}},
			},
		}, 5400.5},
		{"forged header, honest stream tags", ffprobeOutput{
			Format: ffprobeFormat{Duration: "100000000.000000", Size: "900000"},
			Streams: []ffprobeStream{
				av("", map[string]string{"DURATION": "00:00:05.000000000"}),
				{CodecType: "audio", Tags: map[string]string{"DURATION": "00:00:05.010000000"}},
			},
		}, 5.01},
		{"forged header, no stream durations: capped by size", ffprobeOutput{
			Format:  ffprobeFormat{Duration: "100000000", Size: "1000000"},
			Streams: []ffprobeStream{av("", nil)},
		}, 8000},
		{"forged header, big file: capped at a week", ffprobeOutput{
			Format:  ffprobeFormat{Duration: "100000000", Size: "100000000000"},
			Streams: []ffprobeStream{av("", nil)},
		}, week},
		{"one stream without a duration skips the stream check", ffprobeOutput{
			Format:  ffprobeFormat{Duration: "36000", Size: "8000000000"},
			Streams: []ffprobeStream{av("60", nil), {CodecType: "audio"}},
		}, 36000},
		{"cover art does not count", ffprobeOutput{
			Format: ffprobeFormat{Duration: "3600", Size: "100000000"},
			Streams: []ffprobeStream{
				{CodecType: "audio", Duration: "3600"},
				{CodecType: "video", Duration: "0.04", Disposition: map[string]int{"attached_pic": 1}},
			},
		}, 3600},
		{"100 h audiobook", ffprobeOutput{
			Format:  ffprobeFormat{Duration: "360000", Size: "1440000000"},
			Streams: []ffprobeStream{{CodecType: "audio", Duration: "360000"}},
		}, 360000},
		{"8 kbit/s speech", ffprobeOutput{
			Format:  ffprobeFormat{Duration: "36000", Size: "36000000"},
			Streams: []ffprobeStream{{CodecType: "audio"}},
		}, 36000},
		{"unknown size (remote source)", ffprobeOutput{
			Format:  ffprobeFormat{Duration: "7200"},
			Streams: []ffprobeStream{av("", nil)},
		}, 7200},
		{"no duration", ffprobeOutput{Format: ffprobeFormat{Size: "1000"}}, 0},
		{"zero", ffprobeOutput{Format: ffprobeFormat{Duration: "0"}}, 0},
		{"negative", ffprobeOutput{Format: ffprobeFormat{Duration: "-5"}}, 0},
		{"nan", ffprobeOutput{Format: ffprobeFormat{Duration: "nan"}}, 0},
		{"inf", ffprobeOutput{Format: ffprobeFormat{Duration: "inf", Size: "1000000"}}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := plausibleDurationSec(&c.in)
			if math.Abs(got-c.want) > 0.001 {
				t.Fatalf("plausibleDurationSec = %v, want %v", got, c.want)
			}
		})
	}
}

// TestProbeFile_ClampsForgedSegmentDuration is the verifier's repro: a real
// 5 s MKV whose Segment Duration element is patched to 1e8 s.
func TestProbeFile_ClampsForgedSegmentDuration(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	path := filepath.Join(t.TempDir(), "forged.mkv")
	gen := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=s=160x90:r=10:d=5",
		"-c:v", "libx264", "-preset", "ultrafast", path)
	if err := gen.Run(); err != nil {
		t.Fatalf("generate clip: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Matroska Info/Duration: ID 0x4489, size 8, float64 in TimecodeScale
	// units (1 ms by default).
	i := bytes.Index(data, []byte{0x44, 0x89, 0x88})
	if i < 0 {
		t.Fatal("no 8-byte Duration element in the generated MKV")
	}
	binary.BigEndian.PutUint64(data[i+3:], math.Float64bits(1e8*1000))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := ProbeFile(context.Background(), path)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if res.DurationMs == nil {
		t.Fatal("no duration")
	}
	if *res.DurationMs > 10_000 || *res.DurationMs < 4_000 {
		t.Fatalf("DurationMs = %d, want ~5000 (header claimed 1e8 s)", *res.DurationMs)
	}
}
