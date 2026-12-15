package transcode

import (
	"strings"
	"testing"
)

func TestParseSourceProbe(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		wantDeg int
		wantKb  int
	}{
		{
			name:    "portrait phone clip: display-matrix rotation + bitrate",
			out:     "rotation=-90\nbit_rate=16000000\n",
			wantDeg: 270, // -90 normalized into [0,360)
			wantKb:  16000,
		},
		{
			name:    "legacy rotate tag, 90 (clockwise: 270 counter-clockwise)",
			out:     "rotate=90\nbit_rate=12000000\n",
			wantDeg: 270,
			wantKb:  12000,
		},
		{
			name:    "upside down",
			out:     "rotation=180\n",
			wantDeg: 180,
			wantKb:  0,
		},
		{
			name:    "no rotation (landscape)",
			out:     "bit_rate=9000000\n",
			wantDeg: 0,
			wantKb:  9000,
		},
		{
			name:    "rotation 0 is treated as upright",
			out:     "rotation=0\nbit_rate=5000000\n",
			wantDeg: 0,
			wantKb:  5000,
		},
		{
			name:    "repeated rotation lines: first non-zero wins, not clobbered",
			out:     "rotation=-90\nrotation=-90\nrotation=-90\n",
			wantDeg: 270,
			wantKb:  0,
		},
		{
			name:    "empty / probe failure",
			out:     "",
			wantDeg: 0,
			wantKb:  0,
		},
		{
			name:    "garbage values ignored",
			out:     "rotation=abc\nbit_rate=notanumber\n",
			wantDeg: 0,
			wantKb:  0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseSourceProbe(tc.out)
			if got.rotationDeg != tc.wantDeg {
				t.Errorf("rotationDeg: got %d, want %d", got.rotationDeg, tc.wantDeg)
			}
			if got.bitrateKbps != tc.wantKb {
				t.Errorf("bitrateKbps: got %d, want %d", got.bitrateKbps, tc.wantKb)
			}
		})
	}
}

// ffprobe's display matrix dump (the worker's -of default=nw=1) is read row by
// row; its rotation and signs pick the transpose_cuda direction ffmpeg's
// autorotate would use. Outputs are ffprobe's own for clips made with
// -display_rotation 90 / -90 / 90 + -display_hflip.
func TestParseSourceProbe_DisplayMatrix(t *testing.T) {
	cases := []struct {
		name    string
		out     string
		wantDeg int
		wantDir string
	}{
		{"rotate 90 (portrait, home button right)", "extradata_size=46\ndisplaymatrix=\n00000000:            0      -65536           0\n00000001:        65536           0           0\n00000002:            0           0  1073741824\n\nrotation=90\nbit_rate=5539706\n", 90, "cclock"},
		{"rotate -90", "displaymatrix=\n00000000:            0       65536           0\n00000001:       -65536           0           0\n00000002:            0           0  1073741824\n\nrotation=-90\n", 270, "clock"},
		{"rotate 90, mirrored", "displaymatrix=\n00000000:            0      -65536           0\n00000001:       -65536           0           0\n00000002:            0           0  1073741824\n\nrotation=90\n", 90, "clock_flip"},
		{"legacy rotate tag only (clockwise 90)", "rotate=90\n", 270, "clock"},
		{"rotate 180", "rotation=180\n", 180, "reversal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := parseSourceProbe(tc.out)
			if p.rotationDeg != tc.wantDeg {
				t.Errorf("rotationDeg %d, want %d", p.rotationDeg, tc.wantDeg)
			}
			if got := transposeDir(p.rotationDeg, p.matrix, p.hasMatrix); got != tc.wantDir {
				t.Errorf("transposeDir %q, want %q (matrix %v, read %v)", got, tc.wantDir, p.matrix, p.hasMatrix)
			}
		})
	}
	// The legacy tag is the clockwise "rotate" a player applies; ffmpeg turns
	// it into a -90 matrix, so it maps like the "rotate -90" row: "clock".
}

// transposeDir follows ffmpeg's autorotate table (fftools ffmpeg_filter.c).
func TestTransposeDir(t *testing.T) {
	const one = 1 << 16
	cases := []struct {
		name string
		deg  int
		m    [9]int64
		has  bool
		want string
	}{
		{"90 ccw plain", 90, [9]int64{0, -one, 0, one, 0, 0, 0, 0, 1 << 30}, true, "cclock"},
		{"90 ccw mirrored", 90, [9]int64{0, -one, 0, -one, 0, 0, 0, 0, 1 << 30}, true, "clock_flip"},
		{"270 ccw plain", 270, [9]int64{0, one, 0, -one, 0, 0, 0, 0, 1 << 30}, true, "clock"},
		{"270 ccw mirrored", 270, [9]int64{0, one, 0, one, 0, 0, 0, 0, 1 << 30}, true, "cclock_flip"},
		{"180", 180, [9]int64{-one, 0, 0, 0, -one, 0, 0, 0, 1 << 30}, true, "reversal"},
		{"180 as an hflip", 180, [9]int64{-one, 0, 0, 0, one, 0, 0, 0, 1 << 30}, true, "hflip"},
		{"no matrix, 90", 90, [9]int64{}, false, "cclock"},
		{"no matrix, 270", 270, [9]int64{}, false, "clock"},
		{"no matrix, 180", 180, [9]int64{}, false, "reversal"},
		{"45 degrees: no single transpose", 45, [9]int64{}, false, ""},
		{"upright", 0, [9]int64{}, false, ""},
	}
	for _, tc := range cases {
		if got := transposeDir(tc.deg, tc.m, tc.has); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func rotatedArgs(enc Encoder) BuildArgs {
	return BuildArgs{
		InputPath:     "/media/Family/IMG_0001.MOV",
		Encoder:       enc,
		IsHEVC:        true,
		BitrateKbps:   20000,
		AudioCodec:    "aac",
		CudaVRAM:      true,
		QSVVRAM:       true,
		VAAPIVRAM:     true,
		Rotated:       true,
		SessionDir:    "/tmp/sessions/x",
		SegmentPrefix: "seg",
	}
}

func inputOpts(args []string) []string {
	for i, s := range args {
		if s == "-i" {
			return args[:i]
		}
	}
	return args
}

// On the CUDA chain a rotated source turns in VRAM: the input's matrix is
// zeroed (before -i) and transpose_cuda runs first, then scale_cuda (here only
// for nv12: no target size) or the tone-map, all feeding NVENC.
func TestBuildHLS_RotateOnGPU(t *testing.T) {
	a := rotatedArgs(EncoderHEVCNVENC)
	a.RotateOnGPU = "cclock"
	args := BuildHLS(a)
	argStr := strings.Join(args, " ")
	in := strings.Join(inputOpts(args), " ")
	if !strings.Contains(in, "-hwaccel_output_format cuda") || !strings.Contains(in, "-display_rotation:v:0 0") {
		t.Errorf("want a CUDA decode with the display matrix zeroed before -i: %s", in)
	}
	if got := argAfter(args, "-vf"); !strings.HasPrefix(got, "transpose_cuda=dir=cclock,scale_cuda=format=nv12") {
		t.Errorf("-vf = %q, want transpose_cuda first, then scale_cuda to nv12", got)
	}
	if !strings.Contains(argStr, "-c:v hevc_nvenc") {
		t.Errorf("want the NVENC encoder kept: %s", argStr)
	}

	// HDR: the turn comes before the CUDA tone-map.
	a = rotatedArgs(EncoderNVENC)
	a.RotateOnGPU = "clock"
	a.CudaVRAM = false
	a.NeedsToneMap, a.CudaTonemap, a.HasZscale = true, true, true
	vf := argAfter(BuildHLS(a), "-vf")
	if !strings.HasPrefix(vf, "transpose_cuda=dir=clock,tonemap_cuda=") {
		t.Errorf("HDR -vf = %q, want transpose_cuda then tonemap_cuda", vf)
	}
}

// Without a GPU turn — no transpose_cuda in this ffmpeg, a non-NVIDIA
// encoder, an odd angle — every all-in-VRAM path is off, so the frames land
// in system memory and ffmpeg's autorotate turns them; the hardware encoder
// stays, and nothing touches the display matrix.
func TestBuildHLS_RotatedSystemMemory(t *testing.T) {
	cases := []struct {
		name string
		a    func() BuildArgs
		enc  string
	}{
		{"NVENC, SDR", func() BuildArgs { return rotatedArgs(EncoderNVENC) }, "h264_nvenc"},
		{"NVENC, AV1 source", func() BuildArgs { a := rotatedArgs(EncoderNVENC); a.IsHEVC, a.IsAV1 = false, true; return a }, "h264_nvenc"},
		{"NVENC, HDR", func() BuildArgs {
			a := rotatedArgs(EncoderNVENC)
			a.NeedsToneMap, a.CudaTonemap, a.CudaHDRTonemap, a.HasZscale = true, true, true, true
			return a
		}, "h264_nvenc"},
		{"NVENC turn on a non-CUDA encoder is ignored", func() BuildArgs { a := rotatedArgs(EncoderQSV); a.RotateOnGPU = "cclock"; return a }, "h264_qsv"},
		{"QSV", func() BuildArgs { return rotatedArgs(EncoderHEVCQSV) }, "hevc_qsv"},
		{"VAAPI", func() BuildArgs { a := rotatedArgs(EncoderVAAPI); a.IsVAAPI = true; return a }, "h264_vaapi"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := BuildHLS(tc.a())
			argStr := strings.Join(args, " ")
			in := strings.Join(inputOpts(args), " ")
			for _, bad := range []string{"-hwaccel_output_format cuda", "-hwaccel_output_format qsv", "-hwaccel_output_format vaapi", "-display_rotation"} {
				if strings.Contains(in, bad) {
					t.Errorf("input options carry %q; the frames must reach the graph in system memory: %s", bad, in)
				}
			}
			for _, bad := range []string{"transpose_cuda", "scale_cuda", "tonemap_cuda", "vpp_qsv"} {
				if strings.Contains(argStr, bad) {
					t.Errorf("%q left in a rotated source's chain: %s", bad, argStr)
				}
			}
			if !strings.Contains(argStr, "-c:v "+tc.enc) {
				t.Errorf("want the hardware encoder %s kept: %s", tc.enc, argStr)
			}
		})
	}
}

// An upright source is untouched by the rotation fields.
func TestBuildHLS_UprightIgnoresRotateOnGPU(t *testing.T) {
	a := rotatedArgs(EncoderNVENC)
	a.Rotated = false
	a.RotateOnGPU = "cclock"
	a.Width, a.Height = 1280, 720
	args := BuildHLS(a)
	if strings.Contains(strings.Join(args, " "), "transpose_cuda") || strings.Contains(strings.Join(args, " "), "-display_rotation") {
		t.Errorf("an upright source got a turn: %s", strings.Join(args, " "))
	}
	if got := argAfter(args, "-vf"); !strings.HasPrefix(got, "scale_cuda=w=1280:h=720") {
		t.Errorf("upright -vf = %q, want the usual full-VRAM scale", got)
	}
}
