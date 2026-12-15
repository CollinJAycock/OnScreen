package transcode

import "math"

// Rotated sources (portrait phone clips, stored as a landscape frame plus a
// display matrix that says "rotate 90°").
//
// ffmpeg bakes the rotation into the picture by itself (autorotate), but only
// on frames in system memory: it skips GPU frames (fftools ffmpeg_filter.c,
// "TODO: insert hwaccel enabled filters like transpose_vaapi"). A rotated
// source on a CUDA, QSV or VAAPI all-in-VRAM chain therefore came out sideways,
// so the worker used to send every rotated source to libx264 on the CPU:
// decode, scale, HDR tone-map and encode, at the source's full resolution — a
// 4K phone clip, often HDR, on the CPU even on a GPU worker.
//
// Now a rotated source keeps its hardware encoder, and the frames reach the
// filter graph one of two ways:
//
//   - RotateOnGPU (NVIDIA, an ffmpeg with transpose_cuda — 9.0+): the CUDA
//     chain keeps the frames in VRAM and turns them with transpose_cuda first,
//     before scale_cuda / tonemap_cuda. The input's display matrix is zeroed
//     (-display_rotation 0) so the output carries no "rotate" of its own on top:
//     ffmpeg 9 copies an un-applied matrix to the output, and a player that
//     honours it would turn the already-turned picture again.
//   - otherwise every all-in-VRAM path is off (rotationArgs): the decode lands
//     in system memory — NVDEC and QSV system-memory decode still apply — and
//     ffmpeg's autorotate turns it, on any ffmpeg and any GPU vendor.

// transposeDir is the transpose_cuda direction that undoes a display rotation
// the way ffmpeg's autorotate does (fftools get_rotation and the transpose it
// inserts), or "" when there's nothing to turn or no single transpose does it
// (an angle that isn't a multiple of 90°). rotationDeg is ffprobe's
// "rotation" (counter-clockwise degrees, normalized to [0,360)); m is the
// display matrix when ffprobe printed one — its signs pick the mirrored
// variants. Without one the rotation is taken as unmirrored.
func transposeDir(rotationDeg int, m [9]int64, hasMatrix bool) string {
	// ffmpeg's theta: the clockwise angle, normalized to [0,360).
	theta := math.Mod(float64(360-rotationDeg%360), 360)
	if !hasMatrix {
		m = plainRotationMatrix(rotationDeg)
	}
	switch {
	case math.Abs(theta-90) < 1:
		if m[3] > 0 {
			return "cclock_flip"
		}
		return "clock"
	case math.Abs(theta-180) < 1:
		h, v := m[0] < 0, m[4] < 0
		switch {
		case h && v:
			return "reversal"
		case h:
			return "hflip"
		case v:
			return "vflip"
		}
		return ""
	case math.Abs(theta-270) < 1:
		if m[3] < 0 {
			return "clock_flip"
		}
		return "cclock"
	}
	return ""
}

// plainRotationMatrix is the unmirrored display matrix of a counter-clockwise
// rotation that's a multiple of 90° (zeros elsewhere), for a source that only
// carries the legacy "rotate" tag.
func plainRotationMatrix(rotationDeg int) [9]int64 {
	const one = 1 << 16
	switch ((rotationDeg % 360) + 360) % 360 {
	case 90:
		return [9]int64{0, -one, 0, one, 0, 0, 0, 0, 1 << 30}
	case 180:
		return [9]int64{-one, 0, 0, 0, -one, 0, 0, 0, 1 << 30}
	case 270:
		return [9]int64{0, one, 0, -one, 0, 0, 0, 0, 1 << 30}
	}
	return [9]int64{one, 0, 0, 0, one, 0, 0, 0, 1 << 30}
}

// rotationArgs keeps a rotated source's frames where its rotation can be
// applied. Without RotateOnGPU every all-in-VRAM path goes (the CUDA scale and
// tone-map chains, QSV and VAAPI VRAM, the VAAPI tone-map), so the decode
// lands in system memory and ffmpeg's autorotate turns it; system-memory
// hardware decode (CudaHevcDecode, QSVDecode) and the hardware encoder stay.
// With RotateOnGPU the CUDA chain turns the frames itself, and only the
// non-CUDA VRAM paths go.
func rotationArgs(a BuildArgs) BuildArgs {
	if !a.Rotated {
		a.RotateOnGPU = ""
		return a
	}
	a.QSVVRAM, a.VAAPIVRAM, a.VAAPITonemap = false, false, false
	if a.RotateOnGPU == "" || !IsNVENCEncoder(a.Encoder) {
		a.RotateOnGPU = ""
		a.CudaVRAM, a.CudaTonemap, a.CudaHDRTonemap = false, false, false
	}
	return a
}

// cudaFramesDecode reports whether BuildHLS decodes into CUDA memory: the
// full-VRAM NVDEC path (AV1 always; HEVC/H.264 SDR with CudaVRAM) or a CUDA
// HDR chain. Must match the -hwaccel_output_format cuda branch in BuildHLS.
func cudaFramesDecode(a BuildArgs) bool {
	burn := a.BurnSubtitle != nil
	useCUDADecode := IsNVENCEncoder(a.Encoder) && !a.NeedsToneMap && !burn &&
		(!a.Rotated || a.RotateOnGPU != "") &&
		(a.IsAV1 || ((a.IsHEVC || a.IsH264) && a.CudaVRAM))
	return useCUDADecode || a.CudaHDRTonemap || (a.CudaTonemap && !a.DVReshape)
}

// gpuRotation is the transpose_cuda direction the CUDA chain applies, or ""
// when the frames aren't on the GPU (or there's nothing to turn).
func gpuRotation(a BuildArgs) string {
	if a.Rotated && a.RotateOnGPU != "" && cudaFramesDecode(a) {
		return a.RotateOnGPU
	}
	return ""
}
