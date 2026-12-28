package transcode

import (
	"fmt"
	"math"
	"path/filepath"
	"strings"

	"github.com/onscreen/onscreen/internal/ffsafe"
)

// Encoder is a supported FFmpeg video encoder.
type Encoder string

const (
	EncoderNVENC    Encoder = "h264_nvenc"
	EncoderAMF      Encoder = "h264_amf"
	EncoderVAAPI    Encoder = "h264_vaapi"
	EncoderQSV      Encoder = "h264_qsv"
	EncoderSoftware Encoder = "libx264"

	// HEVC (H.265) output encoders — used for 4K to reduce bitrate ~40%.
	EncoderHEVCNVENC    Encoder = "hevc_nvenc"
	EncoderHEVCQSV      Encoder = "hevc_qsv"   // Intel Quick Sync HEVC (Skylake+)
	EncoderHEVCVAAPI    Encoder = "hevc_vaapi" // Linux generic GPU
	EncoderHEVCAMF      Encoder = "hevc_amf"   // AMD GPUs on Windows
	EncoderHEVCSoftware Encoder = "libx265"

	// AV1 output encoders — large-source archival use case where the
	// bitrate savings (~40% over HEVC) justify the encode cost.
	// SVT-AV1 is the only software encoder that's actually fast
	// enough for live transcode at 1080p; AOMENC stays out of the
	// list because it's ~10× slower in tests.
	EncoderAV1Software Encoder = "libsvtav1"
	EncoderAV1NVENC    Encoder = "av1_nvenc" // RTX 40-series only
	EncoderAV1QSV      Encoder = "av1_qsv"   // Intel ARC and 11th-gen+ iGPU
	EncoderAV1VAAPI    Encoder = "av1_vaapi" // Intel ARC / AMD RDNA3 via VA-API (native ffmpeg branch)
	EncoderAV1AMF      Encoder = "av1_amf"   // AMD RDNA3 dGPU on Windows (Ryzen iGPUs through Phoenix lack the AV1 block)
)

// EncoderOpts holds per-deployment encoder tuning knobs. Operators set these
// via environment variables to match their GPU model and upload bandwidth.
// All fields have sensible defaults; zero values are replaced at build time.
type EncoderOpts struct {
	NVENCPreset  string  // NVENC preset: "p1" (fastest) .. "p7" (best quality), default "p4"
	NVENCTune    string  // NVENC tune: "hq", "ll", "ull", default "hq"
	NVENCRC      string  // NVENC rate control: "vbr", "cbr", "constqp", default "vbr"
	MaxrateRatio float64 // maxrate = bitrate × ratio, default 1.5 (50% headroom)
}

// DefaultEncoderOpts returns the default encoder options.
func DefaultEncoderOpts() EncoderOpts {
	return EncoderOpts{
		NVENCPreset:  "p4",
		NVENCTune:    "hq",
		NVENCRC:      "vbr",
		MaxrateRatio: 1.5,
	}
}

// BuildArgs holds the inputs needed to construct an FFmpeg HLS transcode command.
type BuildArgs struct {
	// Input
	InputPath string
	// ConcatParts, when set, makes InputPath a concat list the worker wrote
	// from exactly these parts (a stacked movie): the input is opened with
	// ffsafe.ConcatInputArgs instead of the single-file allowlist.
	ConcatParts []ffsafe.ConcatPart
	StartOffset float64 // seconds (seek to this position)

	// Video
	Encoder      Encoder
	Width        int
	Height       int
	BitrateKbps  int
	NeedsToneMap bool // HDR→SDR tone mapping (ADR-030)
	// CudaTonemap opts into the all-VRAM CUDA HDR→SDR path: NVDEC decode into
	// CUDA memory, scale_cuda downscale, tonemap_cuda HDR→SDR, NVENC — all in
	// VRAM, no round-trips. tonemap_cuda is our curated patch (jellyfin-ffmpeg's
	// filter on mainline 8.1.1); it needs only CUDA, not Vulkan, so it's the
	// preferred HDR path on NVIDIA hosts where libplacebo can't init (TrueNAS).
	// The worker sets it from a startup probe (NeedsToneMap + NVENC + HEVC/H.264)
	// and falls back to libplacebo / scale_cuda+zscale / software on failure.
	CudaTonemap bool
	HasZscale   bool // zscale filter available (libzimg) for software tonemap
	// ForceFMP4 pins the segment container to fMP4 regardless of which
	// encoder was actually selected — see Job.ForceFMP4. Set when the
	// client is already holding a playlist that promised .m4s.
	ForceFMP4 bool
	// TSSegments: HEVC output as MPEG-TS at the client's request — see
	// VideoOutput.TSSegments.
	TSSegments bool
	// AudioRate speeds an audio-only session up (or down) on the server
	// (atempo, pitch kept): for players that ignore playbackRate (Samsung's
	// webview). 0 or 1 = normal. The stream's own clock then runs at
	// content / AudioRate; the client scales it back.
	AudioRate float64
	// NightMode evens the sound out for late viewing (NightModeFilter): loud
	// scenes quieter, speech louder, stereo out. Video sessions only, and only
	// where the audio is encoded to AAC: a copied track can't be filtered.
	NightMode bool
	// OutputTSOffsetSec shifts output media timestamps so they start at this
	// content time instead of zero. `-ss` rebases the timeline, which is right
	// for a solo mid-stream start (the client maps via StartOffsetSec) but
	// wrong for an ABR rung child, whose segments are spliced into a predicted
	// full-timeline playlist: without the shift, a child restarted at segment N
	// emits segment N with segment 0's timestamps and the player lurches to
	// 0:00 or stalls on the splice. See Job.OutputTSOffsetSec.
	OutputTSOffsetSec float64
	// CopyTS keeps the source timestamps through the seek (`-copyts`), and
	// with OutputTSOffsetSec they become source time + one constant per file
	// in EVERY run of a VOD remux (vodremux.go). Without it the run from 0
	// is shifted by the B-frame delay and a restart is not, so pieces from
	// two runs don't splice. Also drops the make_zero shift below, which
	// would undo it.
	CopyTS bool
	// KeyframePieces cuts an HLS segment ("piece") at every keyframe
	// (-hls_time RemuxPieceHLSTime) instead of every SegmentDuration, so
	// every boundary a VOD remux plan chose is a piece boundary in every
	// run. MPEG-TS pieces keep their timestamps (mpegts_copyts).
	KeyframePieces bool
	// AudioOnly builds an audio-only HLS session: no video map, no encoder, no
	// filters, MPEG-TS segments. The pipeline used to hard-map `0:v:0`, which
	// killed ffmpeg instantly ("Stream map '0:v:0' matches no streams") for
	// every source with no video stream — the exact files (undeclared-container
	// music, .dsf/.ape rips, audiobooks) the decision engine deliberately
	// routes here.
	AudioOnly bool
	// NoAudio drops the audio map + audio args for sources with no audio
	// stream. The mirror image of AudioOnly: the unconditional `-map 0:a:0`
	// made every audio-less video (screen recordings, silent home video,
	// timelapses) die on the stream map the same way.
	NoAudio bool
	// Force8Bit pins the OUTPUT to 8-bit regardless of encoder family. The
	// H.264 encoders always strip to 8-bit (they reject 10-bit input), but the
	// HEVC/AV1 variants happily emit Main 10 — which is exactly wrong when the
	// bit-depth REDUCTION is why the client was sent to transcode at all: an
	// 8-bit-only HEVC client got a 10-bit HEVC "fix" it couldn't decode, audio
	// over a black screen. Set from the client's declared MaxVideoBitDepth.
	Force8Bit bool
	// OutputLimits holds a re-encode to the client's declared H.264 profile
	// and per-codec level (TranscodeJob.OutputLimits): -profile:v / -level in
	// the encoder's own form (outputLimitArgs). Ignored on a copy.
	OutputLimits OutputLimits
	// HasLibfdkAAC selects the libfdk_aac encoder over the native aac encoder for
	// AAC output. libfdk is higher quality and — critically — far faster to start
	// on multichannel audio: a 7.1 TrueHD source's first HLS segment took ~15s
	// with native aac vs ~5s with libfdk (native aac's multichannel startup
	// dominated HDR-transcode time-to-first-segment). The worker sets it from a
	// startup encoder probe; falls back to native aac when libfdk isn't built in.
	HasLibfdkAAC bool
	// HasLibplacebo enables GPU HDR→SDR tonemap via the libplacebo (Vulkan)
	// filter — the preferred path: vendor-agnostic, GPU-resident, and far
	// faster than software zscale on 4K HDR (it also does the downscale). When
	// set, the tonemap runs on the GPU and the zscale chain is skipped.
	HasLibplacebo bool
	IsVAAPI       bool // VAAPI needs hwupload filter
	IsHEVC        bool // source is HEVC (informational, NVDEC auto-selects decoder)
	// QSVDecode opts into Intel QSV hardware HEVC decode (-hwaccel qsv -c:v
	// hevc_qsv) on the input, offloading the 4K HEVC decode from the CPU.
	// Only honored for HEVC sources on a re-encode; the worker sets it from
	// TRANSCODE_QSV_DECODE and falls back to software decode on failure.
	QSVDecode bool
	// QSVVRAM opts into the full-VRAM Intel QSV path for SDR HEVC/H.264/AV1
	// re-encodes on a QSV encoder: QSV decodes straight into QSV (VA) surfaces
	// (-hwaccel qsv -hwaccel_output_format qsv -c:v {hevc,h264,av1}_qsv), vpp_qsv
	// scales in GPU memory, and the QSV encoder reads those surfaces directly —
	// the Intel analogue of the NVDEC→scale_cuda→NVENC path. Requires ONE Intel
	// GPU to both decode and encode (the system-memory QSVDecode path stays for
	// the iGPU-decode/dGPU-encode split). SDR-only: HDR tonemap has no trusted
	// QSV filter, so it keeps the libplacebo/zscale path. Opt-in
	// (TRANSCODE_QSV_VRAM), default off, software fallback on failure — needs
	// validation on real Intel hardware before it's trusted.
	QSVVRAM bool
	// VAAPIVRAM opts into the full-VRAM VAAPI path for SDR re-encodes on a VAAPI
	// encoder: VAAPI hardware-decodes into VA surfaces (-hwaccel vaapi
	// -hwaccel_output_format vaapi), scale_vaapi runs in GPU memory, and the
	// VAAPI encoder reads those surfaces — no software decode, no hwupload (the
	// default VAAPI path software-decodes then uploads). Same single-GPU + SDR-
	// only constraints, opt-in (TRANSCODE_VAAPI_VRAM), default off, software
	// fallback — needs validation on real Intel/AMD hardware.
	VAAPIVRAM bool
	// VAAPITonemap opts into the all-VRAM VAAPI HDR→SDR path (the VAAPI analogue of
	// CudaTonemap): VAAPI hardware-decodes the HDR source into VA surfaces,
	// scale_vaapi downscales in GPU memory keeping the HDR signal, tonemap_vaapi
	// does HDR→SDR on the GPU, and the VAAPI encoder reads the result — all in VRAM,
	// no software zscale, no hwdownload. Replaces the CPU zscale tonemap that the
	// default VAAPI HDR path uses. SDR uses VAAPIVRAM; this is the HDR counterpart.
	// The worker sets it from a startup probe of the tonemap_vaapi chain (the iHD
	// driver's HDR-metadata handling varies, so it's probe-gated) and falls back to
	// the software zscale path on failure.
	VAAPITonemap bool
	// CudaHevcDecode opts into NVDEC hardware HEVC decode (-c:v hevc_cuvid) on
	// the input, offloading the (4K-bound) HEVC decode to the GPU while keeping
	// frames in system memory so the existing scale/tonemap/encode chain runs
	// unchanged — like QSVDecode, but for NVIDIA. Only honored for HEVC sources
	// on a re-encode; the worker sets it from a startup decode probe and falls
	// back to software decode on failure. Distinct from the AV1 full-VRAM
	// (-hwaccel_output_format cuda) path.
	CudaHevcDecode bool
	// CudaVRAM opts into the full-VRAM path for SDR HEVC/H.264 re-encodes: NVDEC
	// decodes straight into CUDA memory (-hwaccel cuda -hwaccel_output_format
	// cuda -c:v {hevc,h264}_cuvid) and scale_cuda downscales in VRAM, so the
	// 4K→1080p scale never touches the CPU and frames feed NVENC zero-copy. The
	// HEVC/H.264 analogue of the AV1 full-VRAM path. SDR-only: HDR re-encodes
	// need a tonemap, which on this build runs through libplacebo (Vulkan) and
	// so keeps the CudaHevcDecode (system-memory) path instead. The worker sets
	// it from a startup probe of the full cuvid→scale_cuda→NVENC chain (the
	// historically fragile mainline path) and falls back to software on failure.
	CudaVRAM bool
	// CudaHDRTonemap opts into the GPU-assisted HDR path for HEVC/H.264: NVDEC
	// decodes into CUDA memory, scale_cuda downscales in VRAM keeping 10-bit
	// (p010, so the HDR signal survives), then the frame is hwdownload'd and the
	// zscale tonemap runs on the now-small (e.g. 1080p) frame. This puts the
	// expensive 4K pixel work on the GPU while only the light tonemap touches the
	// CPU. It's the fallback for hosts where libplacebo (Vulkan) is unavailable —
	// notably TrueNAS, whose GPU passthrough doesn't inject the Vulkan stack. The
	// worker sets it (NeedsToneMap + cuda_scale + zscale + no libplacebo + NVENC);
	// libplacebo, when present, is still preferred and takes precedence.
	CudaHDRTonemap bool
	// IsAV1 marks an AV1 source. Required so video_copy remux switches
	// the HLS container to fMP4 + av01 tag — mpegts has no AV1 stream
	// type, so an `-c:v copy` into mpegts segments crashes the muxer
	// (Could not find tag for codec av1 in stream #0).
	IsAV1 bool
	// IsH264 marks an H.264 source. Used to pin the h264_cuvid decoder on the
	// CudaVRAM path; H.264 NVDEC is the most mature, so it shares the same
	// scale_cuda→NVENC machinery the HEVC probe validates.
	IsH264 bool

	// Audio (ADR-018)
	AudioCodec       string // "copy" | "aac" | "eac3" | "ac3" (receiver encode, IsDolbyEncode)
	AudioChannels    int    // 0 = keep source
	AudioBitrateKbps int    // 0 = auto
	AudioStreamIndex int    // -1 = default (first); >= 0 = specific stream index
	// AudioPassthrough: the AudioCodec "copy" track is TrueHD or DTS kept
	// for the client's receiver (TranscodeJob.AudioPassthrough). The output
	// is then fMP4 (the caller sets ForceFMP4 too; see TranscodeJob.ForcesFMP4)
	// and ffmpeg's mp4 muxer is told -strict -2, which it requires for TrueHD.
	AudioPassthrough bool
	// DolbyVision is what a video copy does with the source's Dolby Vision
	// (TranscodeJob.DolbyVision); DVProfileKey is the source's profile key.
	// Ignored unless the video is copied.
	DolbyVision  DVMode
	DVProfileKey string
	// DVReshape: the source is Dolby Vision profile 5 and this is a re-encode
	// (TranscodeJob.ReshapesDolbyVision). Its pixels are IPT, not YCbCr, and
	// only each frame's Dolby Vision metadata turns them back into a picture,
	// so the tone-map must apply it: tonemap_cuda's apply_dovi, on by default.
	// The metadata reaches it only from ffmpeg's own HEVC decoder (hevc_cuvid,
	// QSV and VAAPI decode drop it), so the decode is software and the CUDA
	// chain uploads the frame itself (hwupload_cuda). The worker sets it only
	// with CudaTonemap (WorkerFeatureDVTonemap); never with the zscale or VAAPI
	// tone-map, which would read IPT as HDR10 (green and purple).
	DVReshape bool
	// HEVCParamSetsInBand marks an HEVC source whose decoder configuration
	// record carries no parameter sets: they travel only in-band (an hev1
	// MP4 with an empty hvcC). A copy of it rebuilds the record from the
	// stream (hevcConfigBSF), because an hvc1 init without them is
	// undecodable. Ignored unless the video is copied.
	HEVCParamSetsInBand bool

	// BurnSubtitle paints an image subtitle stream into the picture on a
	// re-encode (TranscodeJob.BurnSubtitle); nil for none. Ignored on a
	// remux or an audio-only session. Burning switches the video chain from
	// -vf to -filter_complex and turns off every all-GPU-memory path (see
	// burnInArgs), because the overlay is a CPU filter.
	BurnSubtitle *SubtitleBurn

	// Rotated marks a source with a display rotation (a portrait phone clip);
	// see rotation.go. Alone it keeps the frames in system memory, where
	// ffmpeg's autorotate turns them (rotationArgs); with RotateOnGPU — the
	// transpose_cuda direction (transposeDir) — the CUDA chain turns them in
	// VRAM and the input's display matrix is zeroed.
	Rotated     bool
	RotateOnGPU string

	// Subtitles
	//
	// INDEX CONVENTION (important): these use the RELATIVE subtitle-stream
	// index — i.e. the Nth subtitle stream in the file (0 = first subtitle
	// track), fed to ffmpeg as `0:s:N` and `subtitles=...:si=N`. This is a
	// DIFFERENT convention from the API's subtitle_streams[].index and the
	// /media/subtitles/{file}/{index} endpoint, which use the ABSOLUTE
	// ffprobe stream index (`0:%d`). If these fields are ever populated from
	// API-supplied indices (today nothing wires them — the on-demand
	// ServeSubtitle sidecar path delivers subtitles instead), convert
	// absolute→relative first or the wrong/no track will be selected.
	ExtractSubtitles bool
	SubtitleStreams  []int // relative subtitle-stream indices to extract as WebVTT

	// Encoder tuning
	EncoderOpts EncoderOpts

	// ReadRate paces ffmpeg's input-reading speed in source-time per
	// wall-time (1.0 = real-time, 1.5 = 50 % faster). Zero disables
	// the flag entirely. Production transcodes set 1.0 so ffmpeg
	// stays alive for the full playback duration; without pacing,
	// NVDEC + NVENC encodes a 24 min episode in ~65 s and the
	// worker's post-completion session-dir cleanup wipes segments
	// while the player is still consuming them. Integration tests
	// leave this zero so a multi-output `-t 8` test (HLS + WebVTT
	// extraction) doesn't wait real-time for the WebVTT context to
	// drain a 2.5 h subtitle stream.
	ReadRate             float64
	ReadRateInitialBurst int // seconds of input read at full speed before pacing kicks in
	// ReadrateCatchup is the catch-up read multiple used alongside -readrate:
	// when a transcode falls behind real time (a GPU hiccup, a blocked output)
	// ffmpeg may read up to this many times real time until it regains its lead,
	// then settles back to ReadRate. Zero omits the flag. Probe-gated by the
	// worker (ProbeReadrateCatchup) — pre-2025 ffmpeg aborts on the unknown
	// option, which would kill every transcode. Only emitted when > ReadRate.
	ReadrateCatchup float64

	// Output
	SessionDir    string // abs path, e.g. /tmp/onscreen/sessions/{id}
	SegmentPrefix string // relative prefix for .ts files, e.g. "seg"
	// StartNumber sets the HLS first-segment index (`-start_number`). Zero
	// uses ffmpeg's default (0). Used by the auto-continue path to resume
	// numbering past the segments an earlier ffmpeg run already wrote, so
	// the continuation's segment files don't collide with the prefix.
	StartNumber int
	// PlaylistName overrides the output playlist filename within SessionDir.
	// Empty defaults to "index.m3u8" (the file the API serves). The
	// auto-continue path writes to a side playlist (e.g. "cont.m3u8") that
	// the worker stitches onto index.m3u8 itself.
	PlaylistName string
}

// readRate is the -readrate for this job: real time, or the speed the source
// is played at when that is faster — the player's own (PlaybackRate) or an
// audiobook's sped up here (AudioRate). At a flat 1x a player at 2x drains the
// 60 s lead in a minute and then stalls over and over.
func (j TranscodeJob) readRate() float64 {
	return math.Max(math.Max(1, math.Min(MaxPlaybackRate, j.PlaybackRate)), j.AudioRate)
}

// readrateCatchupRate returns the -readrate_catchup multiple to request when
// the ffmpeg build supports it (probe-gated), or 0 to omit the flag. Twice the
// read rate lets a transcode that briefly fell behind the player regain its
// lead quickly without racing to completion (the very thing -readrate is there
// to prevent).
func readrateCatchupRate(supported bool, readRate float64) float64 {
	if supported {
		return 2.0 * readRate
	}
	return 0
}

// SegmentDuration is the HLS segment duration in seconds (ADR-007).
const SegmentDuration = 4

// isHTTPURL reports whether p is an http(s) URL (a remote HTTP source
// input) rather than a local filesystem path, so the input-side reconnect
// options are only added when they apply.
func isHTTPURL(p string) bool {
	return strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://")
}

// probeCapArgs caps input probing for every encode and for the worker's
// pre-probe (sourceProbeArgs). Files with many streams (e.g. Blu-ray rips
// with 10+ PGS subtitle tracks) otherwise burn up to analyzeduration per
// subtitle stream finding codec parameters it can't determine; only the
// video and audio parameters matter here. Input options: they must precede
// the input.
var probeCapArgs = []string{"-analyzeduration", "3000000", "-probesize", "5000000"}

// BuildHLS constructs the FFmpeg argv for an HLS transcode session.
// The caller is responsible for creating SessionDir before executing.
//
// When Encoder is "copy", video is stream-copied (no re-encode). This is
// ideal when the source video codec is already browser-compatible (H.264)
// but the audio or container needs transcoding.
func BuildHLS(a BuildArgs) []string {
	// Apply defaults for zero-value encoder opts.
	opts := a.EncoderOpts
	if opts.NVENCPreset == "" {
		opts.NVENCPreset = "p4"
	}
	if opts.NVENCTune == "" {
		opts.NVENCTune = "hq"
	}
	if opts.NVENCRC == "" {
		opts.NVENCRC = "vbr"
	}
	if opts.MaxrateRatio <= 0 {
		opts.MaxrateRatio = 1.5
	}

	videoCopy := IsVideoCopy(a.Encoder)
	a = burnInArgs(a)
	a = dvReshapeArgs(a, videoCopy)
	a = rotationArgs(a)
	burn := a.BurnSubtitle != nil

	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
	}

	// Seek to start position (fast input seek for keyframe alignment).
	//
	// `-noaccurate_seek` on the video-copy path is a LIP-SYNC fix, not an
	// optimisation. Input `-ss` lands the copied video on a keyframe at or
	// before the target — that is expected, and the caller already reports
	// the probed keyframe back to the client so the scrubber matches. But
	// ffmpeg's DEFAULT accurate seek then trims the OTHER streams to the
	// requested timestamp, and the keyframe it actually lands on is not
	// always the one FindPreviousKeyframe predicted (matroska seeks at
	// cluster granularity; nudging the target by up to 100 ms did not move
	// it). When they disagree, video begins a whole GOP earlier than the
	// audio does and the two are muxed as if aligned: the picture is late,
	// the sound runs ahead, and nothing downstream can tell, because every
	// timestamp is self-consistent — only the CONTENT is offset.
	//
	// Measured on QA (The Grey, HEVC + EAC3, remux) with the default seek:
	// -ss 46.927 -> video content 36.828, audio content 46.907 (audio 10 s
	// ahead); at three keyframes the error was -4.04 s, -1.16 s and +7.99 s
	// — inconsistent in size AND sign, which is exactly how the bug was
	// reported ("1-2 seconds, feels inconsistent"). The user's own session
	// seeked to a keyframe 1.877 s after its predecessor and heard ~1.9 s.
	//
	// `-noaccurate_seek` stops the trim, so every stream starts at the
	// container position the seek landed on. It does NOT move the video —
	// measured identical at all three keyframes — so start_offset_sec stays
	// as truthful as it was; it only brings the audio back to the picture.
	// Residual after the fix: +/-10 ms.
	//
	// Re-encode sessions are deliberately excluded: the decoder can start on
	// any frame, so accurate seek trims video and audio to the same point and
	// lands where the client asked. Measured in sync (-40 ms); forcing the
	// flag there would only make playback start early for no reason.
	if a.CopyTS {
		args = append(args, "-copyts")
	}
	if a.StartOffset > 0 {
		if a.CopyTS {
			// The offset is one of the container's own timestamps. By default -ss
			// counts from the start of the file, which is a few ms below zero when
			// a track has an encoder delay (Opus always, the other lossy codecs in
			// files made with ffmpeg 6.0 or later): with B-frames the seek then
			// lands a whole GOP early.
			args = append(args, "-seek_timestamp", "1")
		}
		args = append(args, "-ss", fmt.Sprintf("%.3f", a.StartOffset))
		if videoCopy {
			args = append(args, "-noaccurate_seek")
		}
	}

	// Pace ffmpeg input so the encoder doesn't finish faster than the
	// player consumes. NVDEC + NVENC for AV1 hits 22× real-time on a
	// desktop GPU, which means a 24-minute episode finishes encoding
	// in ~65 seconds wall time. ffmpeg then exits cleanly and the
	// worker's post-completion session-dir cleanup (worker.go) wipes
	// the segment dir 30 s later — long before the player has consumed
	// past seg ~17. Player gets a 404 wall on the next segment fetch.
	//
	// ReadRate=1.0 keeps ffmpeg alive for the whole playback duration;
	// ReadRateInitialBurst=60 lets the first 60 s of source burst at
	// full speed for fast seg0 + a deep enough initial buffer that a
	// transient network dip (e.g. a Cloudflare-tunnel throughput sag)
	// drains the client cushion without stalling — the client refills
	// the produced-but-unfetched segments from disk at network speed,
	// not at the 1x encoder pace. Standard pattern Plex / Jellyfin both
	// use. Caller decides whether to enable — e.g.
	// integration tests using `-t 8` skip this so a multi-output run
	// doesn't wait real-time for ancillary contexts.
	if a.ReadRate > 0 {
		args = append(args, "-readrate", fmt.Sprintf("%.2f", a.ReadRate))
		if a.ReadRateInitialBurst > 0 {
			args = append(args, "-readrate_initial_burst", fmt.Sprint(a.ReadRateInitialBurst))
		}
		// Let ffmpeg read faster than real time to rebuild its lead after
		// falling behind, then settle back to ReadRate. Probe-gated by the
		// worker — pre-2025 builds don't have the option.
		if a.ReadrateCatchup > a.ReadRate {
			args = append(args, "-readrate_catchup", fmt.Sprintf("%.2f", a.ReadrateCatchup))
		}
	}

	// NVDEC for AV1 sources is a narrow exception to the
	// software-decode default. The mainline-ffmpeg + driver
	// fragility documented below is HEVC-specific (decoder-surfaces
	// pool exhaustion, 10-bit cuda-frame chain failures); AV1 NVDEC
	// has a cleaner path on RTX 30+ generations and survives mainline
	// ffmpeg 8.x without those failure modes.
	//
	// Why we *need* this for AV1: software AV1 decode (dav1d) runs
	// at ~3-5× real-time on 1080p on a fast desktop CPU — narrow
	// margin once you add NVENC encode in the same process.
	// In practice this surfaces as the encoder falling behind the
	// player after ~60-70 seconds of buffered content (segments
	// 0-13 burst-produced, then encoder stalls and player times
	// out at seg14). HEVC software decode runs at 17× real-time
	// for comparison — 4× the headroom AV1 has.
	//
	// HDR paths still skip cuda decode (HDR needs a tonemap, which on
	// this build runs through libplacebo/Vulkan from system memory — so
	// HDR HEVC uses the CudaHevcDecode system-memory path instead).
	// HEVC/H.264 join the full-VRAM path only when CudaVRAM is set (gated
	// on a startup probe of the fragile mainline cuvid→scale_cuda chain);
	// AV1 has always been reliable enough to take it unconditionally — except
	// under a subtitle burn-in, whose CPU overlay needs system-memory frames.
	useCUDADecode := IsNVENCEncoder(a.Encoder) && !a.NeedsToneMap && !burn &&
		(!a.Rotated || a.RotateOnGPU != "") &&
		(a.IsAV1 || ((a.IsHEVC || a.IsH264) && a.CudaVRAM))

	if !videoCopy && !a.AudioOnly {
		// VAAPI init filter (must come before input for hardware decode).
		if a.IsVAAPI {
			args = append(args, "-vaapi_device", "/dev/dri/renderD128")
			// Full-VRAM VAAPI: hardware-decode into VA surfaces so scale_vaapi +
			// the encoder run with no software decode and no hwupload. SDR uses
			// VAAPIVRAM; HDR uses VAAPITonemap (scale_vaapi → tonemap_vaapi, all in
			// VRAM). Either way the decode stays on VA surfaces; buildVideoFilter
			// skips the hwupload when this is set. (The default VAAPI path software-
			// decodes, CPU-tonemaps for HDR, then uploads.)
			if (a.VAAPIVRAM && !a.NeedsToneMap) || a.VAAPITonemap {
				args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi")
			}
		}

		// A profile 5 source decodes in software (dvReshapeArgs), and the CUDA
		// tone-map chain uploads the frames itself (videoFilterChain), so it
		// needs a CUDA device for the filters instead of a CUDA decode.
		if a.DVReshape && usesCudaTonemap(a) {
			args = append(args, "-init_hw_device", "cuda=dvcuda", "-filter_hw_device", "dvcuda")
		}

		if useCUDADecode || a.CudaHDRTonemap || (a.CudaTonemap && !a.DVReshape) {
			// Decode to NVDEC and keep frames in VRAM. SDR (useCUDADecode):
			// scale_cuda→nv12 straight to the encoder. HDR via tonemap_cuda
			// (CudaTonemap): scale_cuda→tonemap_cuda, all VRAM. HDR fallback
			// (CudaHDRTonemap): scale_cuda→p010 then hwdownload + zscale. Either
			// way the decode lands in CUDA memory.
			args = append(args, "-hwaccel", "cuda", "-hwaccel_output_format", "cuda")
			// AV1 lets ffmpeg auto-select the decoder, but the HEVC NVDEC
			// auto-path fails to bring up the decoder on mainline ffmpeg 8.x
			// (cuvidCreateDecoder -> CUDA_ERROR_INVALID_VALUE, then a broken
			// fallback to software→cuda that scale_cuda can't consume). Pin the
			// dedicated cuvid decoder explicitly for HEVC/H.264, which works.
			// extra_hw_frames enlarges the decoder's output surface pool so
			// scale_cuda + NVENC holding references downstream don't exhaust it
			// ("No decoder surfaces left") on reference-heavy real-world sources.
			switch {
			case a.IsHEVC:
				args = append(args, "-extra_hw_frames", "8", "-c:v", "hevc_cuvid")
			case a.IsH264:
				args = append(args, "-extra_hw_frames", "8", "-c:v", "h264_cuvid")
			}
		}

		// QSV hardware HEVC decode (opt-in per worker via TRANSCODE_QSV_DECODE).
		// Offloads the 4K HEVC decode to the Intel iGPU. We deliberately DON'T
		// set -hwaccel_output_format qsv: decoded frames land back in system
		// memory, so the existing software scale/tonemap chain and the chosen
		// encoder (NVENC/AMF/software) run unchanged downstream — no cross-GPU
		// surface sharing (the worker's iGPU decodes, the dGPU encodes). Guarded
		// to HEVC sources on a re-encode; AV1 has its own CUDA carve-out above
		// and the two are mutually exclusive by source codec. Opt-in per worker
		// (TRANSCODE_QSV_DECODE); disable it for a worker if a source fails to
		// decode on QSV.
		if a.QSVDecode && a.IsHEVC && !a.QSVVRAM && !useCUDADecode && !a.CudaHDRTonemap && !a.CudaTonemap {
			args = append(args, "-hwaccel", "qsv", "-c:v", "hevc_qsv")
		}

		// Full-VRAM Intel QSV (opt-in TRANSCODE_QSV_VRAM): decode straight into
		// QSV (VA) surfaces with -hwaccel_output_format qsv and keep them there
		// through vpp_qsv + the QSV encoder — the Intel analogue of the NVDEC→
		// scale_cuda→NVENC path. SDR-only; the worker only sets QSVVRAM on a QSV
		// encoder (single Intel GPU does both decode and encode). Mutually
		// exclusive with the system-memory QSVDecode path above.
		if a.QSVVRAM && !a.NeedsToneMap && !useCUDADecode && !a.CudaHDRTonemap && !a.CudaTonemap {
			args = append(args, "-hwaccel", "qsv", "-hwaccel_output_format", "qsv")
			switch {
			case a.IsHEVC:
				args = append(args, "-c:v", "hevc_qsv")
			case a.IsH264:
				args = append(args, "-c:v", "h264_qsv")
			case a.IsAV1:
				args = append(args, "-c:v", "av1_qsv")
			}
		}

		// NVDEC hardware HEVC decode (the NVIDIA analogue of the QSV path).
		// hevc_cuvid decodes on the GPU and, with no -hwaccel_output_format
		// cuda, returns frames to system memory so the existing scale/tonemap
		// chain + NVENC encode run unchanged — this offloads the expensive 4K
		// HEVC decode that software-decoding bottlenecks below real-time (the
		// cause of the 4K-HDR stall). Gated on a real startup decode probe
		// (CudaHevcDecode) because mainline ffmpeg + some drivers fail NVDEC
		// HEVC on certain sources; the worker retries with software decode if a
		// session produces no segments. Mutually exclusive with the QSV path
		// and the AV1 full-VRAM carve-out above.
		if a.CudaHevcDecode && a.IsHEVC && !useCUDADecode && !a.CudaHDRTonemap && !a.CudaTonemap && !a.QSVDecode {
			args = append(args, "-c:v", "hevc_cuvid")
		}

		// Vulkan device for the libplacebo GPU tonemap (buildVideoFilter emits
		// the libplacebo filter when HasLibplacebo + an HDR source). Must be
		// initialized before -i so the filter can bind it. Mirrors the
		// lpTonemap condition in buildVideoFilter.
		if a.NeedsToneMap && a.HasLibplacebo && !a.IsVAAPI {
			args = append(args, "-init_hw_device", "vulkan")
		}

		// NVENC: software decode + NVENC encode (default path).
		// Setting `-hwaccel cuda -hwaccel_output_format cuda` for
		// HEVC / 10-bit sources is the textbook Jellyfin /
		// nvidia-recommended pattern, but on mainline ffmpeg 8.x +
		// recent NVIDIA drivers it's fragile across source files —
		// we hit "[hevc] No decoder surfaces left" on x265 BDRip
		// sources and h264_nvenc -22 EINVAL on the cuda-frame chain
		// for 10-bit HEVC sources. Both manifest as a 70 s playlist-
		// endpoint stall (deadline-wait for seg 0 that never comes,
		// because ffmpeg crashed at filter init).
		//
		// jellyfin-ffmpeg patches around these driver quirks; mainline
		// + Gyan.dev does not. Until we ship a Jellyfin-fork ffmpeg in
		// our installer, software input decode is the only way to make
		// NVENC reliable across HEVC sources, drivers, and mainline
		// builds. Software HEVC decode runs at 17× real-time on 1080p
		// sources and 3-4× on 4K on the CPUs that ship with NVENC-
		// capable boxes — plenty of headroom for live transcoding.
		// NVENC encode itself is unaffected (it gets nv12 frames over
		// PCIe instead of straight from VRAM; trivial copy on modern
		// PCIe-4/5). The AV1 carve-out above gets the cuda decode
		// path because dav1d software decode is too slow for parity.

		// AMF: software decode + AMF encode. Setting `-hwaccel d3d11va`
		// here looked like a free win but it picks the *first* D3D11
		// adapter — on a dual-GPU box (NVIDIA dGPU + AMD iGPU, common
		// on Ryzen X-series desktops) that's NVIDIA, and the AMF
		// encoder then refuses to bind to a non-AMD device with
		// ENODEV (-19, ffmpeg surfaces it as exit 0xffffffed).
		// Pinning d3d11va to the AMD adapter requires a per-host
		// adapter-index probe that's brittle across reboots / driver
		// updates; dropping input hwaccel for AMF lets AMF own its
		// device unambiguously, and software decode is plenty on the
		// CPU class that ships with an iGPU worth encoding through.
	}

	// HTTP source input (a remote worker pulling the source from the primary
	// over the LAN — see TranscodeJob.SourceURL). Reconnect on transient
	// blips and reuse the TCP connection for the Range requests ffmpeg issues
	// while seeking; without these a dropped connection aborts the encode
	// mid-segment. These options apply to the http(s) protocol and must
	// precede -i. No-op for a local file input.
	if isHTTPURL(a.InputPath) {
		args = append(args,
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "2",
			"-multiple_requests", "1",
		)
	}

	// Speed up container probing for files with many streams (e.g. Blu-ray
	// rips with 10+ PGS subtitle tracks). FFmpeg wastes up to analyzeduration
	// per subtitle stream trying to find codec parameters it can't determine.
	// Keep both values low — we only need video+audio params, not subtitles.
	args = append(args, probeCapArgs...)

	// Confine the demuxer to the protocols this input legitimately needs, so a
	// crafted "media" file that is really a playlist cannot make ffmpeg open
	// http(s) (SSRF) while transcoding. Input option — must precede -i. A local
	// source gets file-family only; the HTTP source additionally gets the http
	// stack. See internal/ffsafe.
	args = append(args, inputArgs(a.InputPath, a.ConcatParts)...)

	// A rotated source turned on the GPU (transpose_cuda in the chain): zero
	// the input's display matrix, or ffmpeg copies it to the output and a
	// player that honours it turns the picture a second time (rotation.go).
	if gpuRotation(a) != "" {
		args = append(args, "-display_rotation:v:0", "0")
	}

	args = append(args, "-i", a.InputPath)

	// A burn-in reads its subtitle stream through a second input of the same
	// source (burnInSubtitleInput, `1:N` in buildBurnInGraph).
	if burn {
		args = append(args, burnInSubtitleInput(a)...)
	}

	// ── Video ────────────────────────────────────────────────────────────────
	if a.AudioOnly {
		// No video output at all — no codec, no filters, no tags. The maps
		// below select only the audio stream.
	} else if videoCopy {
		// Stream copy — no re-encode, no filters, no bitrate control.
		args = append(args, "-c:v", "copy")
	} else {
		if burn {
			args = append(args, "-filter_complex", buildBurnInGraph(a))
		} else if vf := buildVideoFilter(a); vf != "" {
			args = append(args, "-vf", vf)
		}

		// Scale filter is embedded in vf; set codec and bitrate.
		// Headroom above target prevents NVENC from choking on complex scenes.
		// Configurable via TRANSCODE_MAXRATE_RATIO (default 1.5 = 50% headroom).
		maxrate := int(float64(a.BitrateKbps) * opts.MaxrateRatio)
		args = append(args,
			"-c:v", string(a.Encoder),
			"-b:v", fmt.Sprintf("%dk", a.BitrateKbps),
		)
		// SVT-AV1 rejects -maxrate unless the encoder is in CRF mode
		// ("Max Bitrate only supported with CRF mode"). VBR with target
		// bitrate is the live-stream shape we want, so just skip the
		// maxrate clamp for libsvtav1 — its internal rate control already
		// constrains output around -b:v without needing the muxer-side
		// hint that NVENC/AMF/x264 want.
		if a.Encoder != EncoderAV1Software {
			args = append(args,
				"-maxrate", fmt.Sprintf("%dk", maxrate),
				"-bufsize", fmt.Sprintf("%dk", maxrate*2),
			)
		}

		// Encoder-specific flags. NVENC preset/tune/rc are configurable via
		// TRANSCODE_NVENC_PRESET, TRANSCODE_NVENC_TUNE, TRANSCODE_NVENC_RC.
		//
		// Keyframe scheduling: every encoder uses `-force_key_frames` at
		// `SegmentDuration` boundaries so ffmpeg's HLS muxer cuts segments
		// at *exactly* SegmentDuration seconds, independent of source fps.
		// We keep `-g` as a defensive upper bound (a 4-second-without-
		// scene-cut run at 60fps shouldn't end up with a 240-frame GOP
		// nobody asked for) but DON'T set `-keyint_min`: with keyint_min
		// pinned to gopUpperBound (= SegmentDuration*30 = 120 frames),
		// force_key_frames was suppressed on any source < 30 fps. A 24
		// fps film wants keyframes at frame 96 (4 s × 24 fps), but
		// keyint_min=120 forbids them earlier than frame 120 — so
		// segments cut at 4 s started mid-GOP, MSE rejected them, and
		// the player's gap-jumper visibly skipped the playhead
		// forward every few seconds.
		gopUpperBound := fmt.Sprint(SegmentDuration * 30)
		forceKey := []string{
			"-force_key_frames",
			fmt.Sprintf("expr:gte(t,n_forced*%d)", SegmentDuration),
		}
		switch a.Encoder {
		case EncoderNVENC, EncoderHEVCNVENC, EncoderAV1NVENC:
			args = append(args,
				"-preset", opts.NVENCPreset, "-tune", opts.NVENCTune,
				"-rc", opts.NVENCRC,
				"-g", gopUpperBound,
				"-sc_threshold:v:0", "0",
				// NVENC honors -force_key_frames only as a plain I-frame
				// unless -forced-idr is set; without it the forced frames
				// aren't IDR, the HLS muxer won't split on them, and
				// segments fall back to the -g GOP boundary (e.g. 120
				// frames = 5.0 s on a 23.976 fps source instead of the
				// intended 4 s). Required for the on-demand ABR timeline,
				// whose predicted playlist assumes exact SegmentDuration cuts.
				"-forced-idr", "1",
			)
			args = append(args, forceKey...)
			// HEVC: main profile, let NVENC auto-select the level from resolution.
			if a.Encoder == EncoderHEVCNVENC {
				args = append(args, "-profile:v", "main")
			}
			// AV1 NVENC requires RTX 40-series; on older cards FFmpeg
			// fails fast with "No NVENC capable device found" — that's
			// the operator's GPU detection job, not ours.
		case EncoderAMF, EncoderHEVCAMF, EncoderAV1AMF:
			args = append(args,
				"-quality", "balanced", "-rc", "cbr",
				"-g", gopUpperBound,
				"-sc_threshold:v:0", "0",
			)
			args = append(args, forceKey...)
			if a.Encoder == EncoderHEVCAMF {
				// HEVC main profile; AV1 AMF has no equivalent profile flag
				// and picks the level automatically from input dimensions.
				args = append(args, "-profile:v", "main")
			}
		case EncoderHEVCQSV, EncoderAV1QSV:
			// Quick Sync uses its own preset names. Default to "medium"
			// for the bitrate-vs-speed sweet spot; "veryfast" cuts
			// quality noticeably on 4K HEVC, "slow" eats the realtime
			// budget on a NUC-class CPU.
			args = append(args,
				"-preset", "medium",
				"-g", gopUpperBound,
				"-sc_threshold:v:0", "0",
			)
			args = append(args, forceKey...)
			if a.Encoder == EncoderHEVCQSV {
				args = append(args, "-profile:v", "main")
			}
		case EncoderHEVCVAAPI, EncoderAV1VAAPI:
			args = append(args,
				"-g", gopUpperBound,
				"-sc_threshold:v:0", "0",
			)
			args = append(args, forceKey...)
			if a.Encoder == EncoderHEVCVAAPI {
				// HEVC main profile; AV1 VAAPI takes the level from input
				// dimensions and has no equivalent profile flag.
				args = append(args, "-profile:v", "main")
			}
		case EncoderAV1Software:
			// libsvtav1 is the only realtime-capable AV1 software
			// encoder. preset 8 is the live-streaming sweet spot per
			// the SVT-AV1 maintainer guidance — preset 4 is film-
			// archival quality but ~6× slower, preset 12 strips too
			// much detail for the bitrate.
			args = append(args,
				"-preset", "8",
				"-g", gopUpperBound,
				"-sc_threshold", "0",
			)
			args = append(args, forceKey...)
		default:
			// Software / VAAPI / QSV — expression-based keyframes work fine.
			args = append(args,
				"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", SegmentDuration),
				"-sc_threshold", "0",
			)
			// HEVC software: pin Main profile ONLY when the input is being
			// stripped to 8-bit (Force8Bit adds format=yuv420p upstream, so
			// the pin is consistent). The unconditional pin was a landmine:
			// libx265 REFUSES 10-bit input under `-profile:v main` and dies
			// at encoder init — and 10-bit is the most common HEVC content —
			// so the software-encoder last resort of every HEVC fallback
			// chain was guaranteed dead exactly when a fleet needed it.
			// Unpinned, libx265 infers main/main10 from the input pixel
			// format, and a client that reaches a 10-bit encode here has
			// declared a ≥10-bit decoder (the decision layer transcodes
			// depth-capped clients, which sets Force8Bit).
			if a.Encoder == EncoderHEVCSoftware && a.Force8Bit {
				args = append(args, "-profile:v", "main")
			}
		}
		// The client's profile / level ceiling (h264Profile, h264Level,
		// hevcLevel, av1Level) for the codec this encoder writes.
		args = append(args, outputLimitArgs(a.Encoder, a.OutputLimits, a.Width, a.Height)...)
	}

	// ── Stream mapping ───────────────────────────────────────────────────────
	// Map video stream explicitly so we can independently select an audio
	// stream. Each map is conditional on the stream class actually existing:
	// a hard `-map` of a missing stream kills ffmpeg instantly ("Stream map
	// matches no streams"), which made audio-only sources and audio-less
	// videos equally unplayable — an endless spinner while the playlist
	// endpoint waited for segments that would never come.
	// A burn-in's picture is the filtergraph's output, not the input stream.
	switch {
	case a.AudioOnly:
	case burn:
		args = append(args, "-map", "[vout]")
	default:
		args = append(args, "-map", "0:v:0")
	}
	if !a.NoAudio {
		if a.AudioStreamIndex >= 0 {
			args = append(args, "-map", fmt.Sprintf("0:a:%d", a.AudioStreamIndex))
		} else {
			args = append(args, "-map", "0:a:0")
		}
	}

	// ── Audio ────────────────────────────────────────────────────────────────
	// Prefer libfdk_aac over the native aac encoder when the build has it: the
	// native encoder is ~10s slower to emit the first segment on multichannel
	// audio (7.1 TrueHD source: ~15s vs ~5s), which dominated HDR-transcode start
	// latency. The "aac" config block below keys on the logical codec, so it still
	// applies. Falls back to native aac when libfdk isn't available.
	//
	// AudioCodec "copy" passes the source audio through untouched — used on a
	// remux whose source audio the client already decodes (AAC/AC3/EAC3/MP3
	// within its channel cap). Re-encoding those to AAC anyway, as the remux
	// path always did, burned CPU to strictly degrade audio the client could
	// have played bit-exact. The encode extras (-ac/-b:a/-af) are naturally
	// skipped by the codec keying below.
	//
	// AudioCodec "eac3" / "ac3" encodes for the client's AV receiver (see
	// IsDolbyEncode): ffmpeg's native encoders, at 5.1 at most and
	// DolbyEncodeKbps, with the same -ac downmix and alignment as AAC.
	if !a.NoAudio {
		audioCodec := a.AudioCodec
		if a.AudioCodec == "aac" && a.HasLibfdkAAC {
			audioCodec = "libfdk_aac"
		}
		args = append(args, "-c:a", audioCodec)
	}
	// -strict, one output option for two reasons. ffmpeg's mp4 muxer calls
	// TrueHD (and DTS on some builds) experimental and refuses it without -2,
	// and writes a Dolby Vision configuration record (dvcC / dvvC) only at
	// unofficial or below — without it a Dolby Vision copy reaches the client
	// as plain HDR10. -2 (experimental) is below unofficial, so it covers both.
	switch {
	case !a.NoAudio && a.AudioCodec == "copy" && a.AudioPassthrough:
		args = append(args, "-strict", "-2")
	case dvCopy(a):
		args = append(args, "-strict", "unofficial")
	}
	if !a.NoAudio && EncodesAudio(a.AudioCodec) {
		channels := a.AudioChannels
		bitrate := a.AudioBitrateKbps
		if IsDolbyEncode(a.AudioCodec) {
			if channels <= 0 {
				channels = maxDolbyEncodeChannels
			}
			channels = DolbyEncodeChannels(channels)
			if bitrate <= 0 {
				bitrate = DolbyEncodeKbps
			}
		}
		night := a.NightMode && !a.AudioOnly
		if channels <= 0 || (night && channels > 2) {
			channels = 2 // default stereo, and all NightModeFilter puts out
		}
		args = append(args, "-ac", fmt.Sprint(channels))
		if bitrate <= 0 {
			// Scale with channel count so a 5.1 / 7.1 downmix isn't starved
			// the way a flat 128k would be (128k stereo, ~64k/channel above).
			bitrate = AACBitrateKbps(channels)
		}
		args = append(args, "-b:a", fmt.Sprintf("%dk", bitrate))
		// Align audio with video on remux (video-copy + audio-reencode)
		// sessions where the source's first keyframe isn't at PTS=0.
		// aresample=async=1 lets the resampler stretch/squeeze to keep
		// audio aligned with video mid-stream. Only apply at the
		// start of the file: with mid-stream -ss, the filter buffers
		// samples for its initial resync calculation and never
		// flushes them, so segment 0 ships with zero audio packets
		// — MSE refuses to append the empty audio sourceBuffer and
		// playback stalls. FFmpeg's natural A/V alignment after a
		// keyframe-aligned -ss is already tight (sub-100 ms), so we
		// don't need the filter for resume seeks. Do not pass
		// first_pts=0 here either: it aborts the HLS muxer.
		var afilters []string
		if a.StartOffset <= 0 {
			afilters = append(afilters, "aresample=async=1")
		}
		if a.AudioOnly && a.AudioRate > 0 && a.AudioRate != 1 {
			afilters = append(afilters, AtempoFilter(a.AudioRate))
		}
		if night {
			afilters = append(afilters, NightModeFilter)
		}
		if len(afilters) > 0 {
			args = append(args, "-af", strings.Join(afilters, ","))
		}
	}

	// ── HLS output ───────────────────────────────────────────────────────────
	// HEVC and AV1 output require fMP4 segments — HLS.js's MPEG-TS
	// transmuxer doesn't support either codec. fMP4 segments are passed
	// directly to MSE without transmuxing. AV1 also has no MPEG-TS
	// stream type at all, so `-c:v copy` of an AV1 source into mpegts
	// segments crashes the muxer ("Could not find tag for codec av1");
	// AV1 source remux must therefore also route through fMP4.
	//
	// HEVC REMUX NEEDS THE SAME ROUTING, and used to miss it because the old
	// predicate carried `&& !videoCopy` — so copying an HEVC source produced
	// mpegts. Unlike AV1 this does NOT crash: MPEG-TS has a stream type for
	// HEVC (0x24), so ffmpeg writes the segments happily and the failure lands
	// entirely on the client. HLS.js cannot transmux HEVC, and no browser
	// decodes HEVC-in-TS via MSE, so the video track silently never decodes
	// while the AAC audio does — which on screen is a player that alternates
	// black and picture instead of erroring. Failing silently is exactly why
	// this outlasted the AV1 case that failed loudly.
	//
	// ResolveVideoOutput is the ONE place that answers "what comes out and in
	// what container"; see videooutput.go for why this must not be re-derived
	// per call site. ForceFMP4 is folded in there too, so the worker — which
	// hunts for these same files by extension — cannot disagree with us.
	// A TrueHD/DTS passthrough copy forces fMP4 here too, so a caller that
	// set only AudioPassthrough still can't produce a TS no player demuxes.
	// A Dolby Vision copy is fMP4 too: MPEG-TS has no configuration record.
	forceFMP4 := a.ForceFMP4 || (a.AudioPassthrough && a.AudioCodec == "copy") || dvCopy(a)
	vout := ResolveVideoOutput(a.Encoder, a.IsHEVC, a.IsAV1, forceFMP4, a.TSSegments)
	if a.AudioOnly {
		// No video stream: AAC-in-MPEG-TS, no codec tag, no init segment.
		vout = VideoOutput{}
	}
	needsFMP4 := vout.NeedsFMP4()
	segExt := vout.SegExt()
	segType := vout.SegType()

	segPattern := filepath.Join(a.SessionDir, a.SegmentPrefix+"%05d"+segExt)
	playlistName := a.PlaylistName
	if playlistName == "" {
		playlistName = "index.m3u8"
	}
	playlistPath := filepath.Join(a.SessionDir, playlistName)
	// Single muxed init + segs for fMP4 sessions. hls.js's transmuxer
	// demuxes muxed fMP4 internally before appending to the per-track
	// SourceBuffers, so we don't need ffmpeg's `-var_stream_map`
	// audio/video split (that demux was a shaka-MSE workaround during
	// the DASH era — gone now). Single-rendition muxed playlist also
	// avoids the master+child two-step that would need a child-playlist
	// route in the API; the existing `playlist.m3u8` endpoint serves
	// the one m3u8 directly.

	// Codec tag: HEVC → hvc1, AV1 → av01. Browser MSE requires the
	// modern fourCC tag rather than the codec's native one to
	// recognize the stream.
	tag := vout.TagV()
	if tag != "" {
		// Profile 5 has no HEVC base a plain hvc1 decoder could show, so its
		// sample entry is dvh1; profiles 7 and 8 stay hvc1 with the record
		// alongside, which a non-Dolby-Vision player simply ignores.
		if tag == "hvc1" && dvCopy(a) && a.DVProfileKey == "5" {
			tag = "dvh1"
		}
		args = append(args, "-tag:v", tag)
	}
	var bsfs []string
	// MPEG-TS carries Annex B. A copy out of an MP4 / MOV (avcC / hvcC,
	// length-prefixed NAL units) relies on the mpegts muxer adding
	// h264_mp4toannexb by itself, and that muxer decides from the first
	// packet alone: a source whose first NAL unit is one byte long (an empty
	// SEI some encoders write) starts with 00 00 00 01, reads as Annex B
	// already, and every frame then goes out length-prefixed with no SPS/PPS
	// ("h264 bitstream error, startcode missing"). Roku's player buffered such
	// a remux forever. Named here, the filter converts that source too; on
	// Annex B input (a TS, a recording) it passes the packets through.
	if videoCopy && !a.AudioOnly && segType == "mpegts" {
		switch {
		case vout.HEVC:
			bsfs = append(bsfs, hevcAnnexBBSF)
		case a.IsH264:
			bsfs = append(bsfs, h264AnnexBBSF)
		}
	}
	if videoCopy && !a.AudioOnly && a.DolbyVision == DVToP81 {
		bsfs = append(bsfs, dvConvertBSF)
	}
	// hvc1 and dvh1 promise every parameter set in the init's hvcC, and the
	// mp4 muxer writes no hvcC at all when the source's has none — players
	// then read the length-prefixed frames as Annex B and decode nothing.
	// Rebuild the record from the in-band parameter sets instead (Safari
	// won't take hev1, which would keep them in-band).
	if videoCopy && !a.AudioOnly && a.HEVCParamSetsInBand && (tag == "hvc1" || tag == "dvh1") {
		bsfs = append(bsfs, hevcConfigBSF)
	}
	if len(bsfs) > 0 {
		args = append(args, "-bsf:v", strings.Join(bsfs, ","))
	}

	// temp_file: write each segment as name.tmp and RENAME on completion.
	// Every serving path — the worker's segment server, the API's local
	// fallback, HighestSegmentIndex, WaitForSeg0Audio — treats "file exists"
	// as "segment complete". Without the rename, a request racing ffmpeg's
	// write got the truncated prefix of an in-progress segment with a 200,
	// and the player decoded garbage or stalled mid-buffer. The .tmp suffix
	// keeps a partial file invisible to every one of those existence checks.
	// NOTE on delete_segments: it is INERT here. With `-hls_list_size 0` no
	// entry ever leaves the playlist, and delete_segments only removes
	// segments that have rotated out — so single-rendition sessions keep every
	// segment on disk for their whole lifetime (which the ABR seek path relies
	// on: abrReachableSoon serves any already-produced segment from disk). The
	// real disk bound is the session lifecycle: idle-kill reaps abandoned
	// encodes at 60 s and the session-aware wipe reclaims the dir afterwards.
	// The flag is kept for the day a rolling window returns; the
	// hls_delete_threshold below is equally inert until then.
	hlsFlags := "independent_segments+delete_segments+temp_file"
	// For video-copy (remux), FFmpeg runs 10-100× real-time producing segments
	// almost instantly. Use a generous delete threshold (150 segments ≈ 10 min at
	// 4 s/segment) so backward seeks rarely hit a deleted file, while still
	// bounding disk usage. For full re-encode, 30 segments (≈ 2 min) suffices.
	deleteThreshold := 30
	if videoCopy {
		deleteThreshold = 150
	}
	// Rebase output timestamps to the true content time for jobs spliced into
	// a shared timeline (ABR rung children). Must precede the muxer options —
	// it is an output option and applies to the HLS output that follows.
	if a.OutputTSOffsetSec > 0 {
		args = append(args, "-output_ts_offset", fmt.Sprintf("%.6f", a.OutputTSOffsetSec))
	}
	hlsTime := fmt.Sprint(SegmentDuration)
	if a.KeyframePieces {
		hlsTime = RemuxPieceHLSTime
	}
	args = append(args,
		"-max_muxing_queue_size", "2048",
		"-f", "hls",
		"-max_delay", "5000000",
		"-hls_time", hlsTime,
		"-hls_list_size", "0", // keep all segments in playlist
		"-hls_segment_type", segType,
		"-hls_flags", hlsFlags,
		"-hls_segment_filename", segPattern,
		"-hls_delete_threshold", fmt.Sprint(deleteThreshold),
	)
	// Resume segment numbering for an auto-continue run so its segment
	// files (and playlist entries) start past the prefix the earlier run
	// already wrote. Honored only without `-hls_flags append_list`, which
	// is why the continuation writes a side playlist the worker stitches in.
	if a.StartNumber > 0 {
		args = append(args, "-start_number", fmt.Sprint(a.StartNumber))
	}
	// Mid-stream -ss + AC3→AAC re-encode leaves seg 0 declared with
	// "0 channels" and no audio packets — the AAC encoder's priming
	// samples come in with negative DTS after the seek reset and get
	// dropped by the default avoid_negative_ts=make_non_negative
	// behavior. "make_zero" shifts the whole timeline instead of
	// dropping, so the priming frames survive and seg 0 carries a
	// valid audio stream with proper channel info. The E-AC-3 / AC-3
	// encoders prime too (256 samples), so a receiver encode gets the same.
	// A CopyTS run keeps source timestamps on purpose; make_zero would move
	// its first one to 0 and break the splice with the other runs.
	if a.StartOffset > 0 && EncodesAudio(a.AudioCodec) && !a.CopyTS {
		args = append(args, "-avoid_negative_ts", "make_zero")
	}
	if needsFMP4 {
		// Single muxed init segment alongside the segs. cmd.Dir is set
		// to the session dir on the worker side; bare filename resolves
		// there.
		args = append(args, "-hls_fmp4_init_filename", "init.mp4")
	}
	// Every session's playlist is EVENT, so players start from segment 0
	// rather than jumping to the live edge: a session's stream time 0 IS the
	// position the client asked for, never something to skip past.
	//
	// Remux and audio-only sessions have always been EVENT: FFmpeg runs them
	// 10-100x real-time, so by the time HLS.js loads the playlist it sees many
	// segments and would otherwise skip ahead (liveSyncDurationCount=3 ×
	// targetDuration behind the last segment) and stall waiting past the edge.
	// Re-encodes were left without a playlist type, i.e. a live playlist,
	// which only started at 0 because a real-time encode has few segments when
	// the playlist is first read — not true of a GPU encode running several
	// times real-time, and not true of every player's live-start rule: a
	// Chromecast's Default Media Receiver starts a live playlist near its
	// edge. EVENT is the shape every first-party player (web, Android TV and
	// phone, Tizen, webOS, Roku) already plays on every remux, so making it
	// universal changes no player's handling, only where a re-encode starts.
	args = append(args, "-hls_playlist_type", "event")
	// A client that asked for MPEG-TS (Samsung AVPlay) gets segments whose
	// timestamps start at the stream's start. By default the mpegts muxer
	// offsets every timestamp by twice -max_delay (10 s here), and AVPlay
	// sometimes reports its clock in playlist time and then snaps to the
	// segments' timestamps a moment into playback: a resumed 4K film's clock
	// jumped 1.4 → 10.4 s, and position, progress and the scrubber with it.
	// mpegts_copyts leaves the timestamps as the seek made them (0-based).
	// Browsers never get this (they don't ask for TS).
	if (a.TSSegments || a.KeyframePieces) && segType == "mpegts" {
		args = append(args, "-hls_segment_options", "mpegts_copyts=1")
	} else if a.KeyframePieces {
		// The same for fMP4. Its fragments otherwise count from 0 in every run,
		// and where a run starts is only in its own init segment. A player keeps
		// the one from the first run, so the picture of a restarted run came at
		// the wrong time.
		args = append(args, "-hls_segment_options", "movflags=+frag_discont")
	}
	args = append(args, playlistPath)

	// ── Subtitle WebVTT extraction (separate output contexts) ────────────────
	// Each subtitle stream extracts to its own .vtt file as a SECOND ffmpeg
	// output. Has to come AFTER the HLS playlist positional — otherwise the
	// preceding -c:v / -b:v / etc. accumulate onto the first positional
	// output (the .vtt) and the webvtt muxer rejects it with
	// "webvtt muxer does not support any stream of type video".
	for i, streamIdx := range a.SubtitleStreams {
		vttPath := filepath.Join(a.SessionDir, fmt.Sprintf("sub%d.vtt", i))
		args = append(args,
			"-map", fmt.Sprintf("0:s:%d", streamIdx),
			"-c:s", "webvtt",
			vttPath,
		)
	}

	return args
}

// inputArgs are the options guarding `-i input`: the single-file protocol
// allowlist, or — for a stacked movie's server-written concat list — the
// forced concat demuxer with the allowlist its entries need. Must precede -i.
func inputArgs(input string, concatParts []ffsafe.ConcatPart) []string {
	if len(concatParts) > 0 {
		return ffsafe.ConcatInputArgs(concatParts)
	}
	return ffsafe.InputProtocolArgs(input)
}

// BuildDirectStream constructs FFmpeg argv for a container-remux (no video transcode).
// concatParts is BuildArgs.ConcatParts: set when inputPath is a stacked
// movie's concat list.
func BuildDirectStream(inputPath, sessionDir string, startOffset float64, concatParts ...ffsafe.ConcatPart) []string {
	args := []string{
		"-hide_banner",
		"-loglevel", "warning",
	}
	if startOffset > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", startOffset))
		// Everything here is `-c copy`, so this is the same lip-sync trap
		// BuildHLS documents at its own `-ss`: accurate seek trims audio to
		// the requested timestamp while the copied video can only start at
		// the keyframe the seek landed on, leaving the sound running ahead
		// of the picture by up to a GOP.
		args = append(args, "-noaccurate_seek")
	}
	// Real-time read pacing — see BuildHLS for rationale. Container
	// remux runs at 50-100× real-time which would race the worker's
	// post-completion cleanup just as hard as the transcode path.
	args = append(args, "-readrate", "1.0", "-readrate_initial_burst", "60")
	// HTTP source resilience for a remote worker pulling the source over the
	// LAN (see BuildHLS). No-op for a local file input.
	if isHTTPURL(inputPath) {
		args = append(args,
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "2",
			"-multiple_requests", "1",
		)
	}
	// Confine the demuxer to the protocols this input needs (input option —
	// must precede -i). Direct-stream is `-c copy` throughout, the same class of
	// input as BuildHLS. See internal/ffsafe.
	args = append(args, inputArgs(inputPath, concatParts)...)
	args = append(args,
		"-i", inputPath,
		"-c", "copy", // copy all streams
		"-f", "hls",
		"-hls_time", fmt.Sprint(SegmentDuration),
		"-hls_list_size", "0",
		"-hls_segment_type", "mpegts",
		// temp_file: same complete-on-rename contract as BuildHLS — see there.
		"-hls_flags", "independent_segments+delete_segments+temp_file",
		"-hls_delete_threshold", "5", // keep last 5 segments on disk
		"-hls_segment_filename", filepath.Join(sessionDir, "seg%05d.ts"),
		filepath.Join(sessionDir, "index.m3u8"),
	)
	return args
}

// buildVideoFilter constructs the -vf filter chain for the given args.
func buildVideoFilter(a BuildArgs) string {
	filters, tail := videoFilterChain(a)
	return strings.Join(append(filters, tail...), ",")
}

// burnInArgs turns off the paths that keep frames in GPU memory when a
// subtitle burn-in is asked for, and drops a burn-in that can't apply (a
// remux or an audio-only session has no picture to paint on). The overlay is a
// CPU filter, so the picture has to reach it in system memory: the full-VRAM
// decode+scale chains (CudaVRAM, QSVVRAM, VAAPIVRAM), the VAAPI tonemap and the
// GPU-assisted HDR fallback (CudaHDRTonemap, which would tonemap on the CPU
// after its download anyway) go. Decode-only offloads that hand frames back to
// system memory (QSVDecode, CudaHevcDecode) stay, and every encoder takes
// system-memory frames: NVENC/AMF/QSV directly, VAAPI after the hwupload that
// follows the overlay. The AV1 NVDEC carve-out is gated on the burn-in where
// it's decided (useCUDADecode).
//
// The CUDA tonemap stays: scale_cuda and tonemap_cuda run in VRAM as usual and
// only the finished 8-bit frame is downloaded and padded for the overlay
// (videoFilterChain). Tonemapping on the CPU instead held an HDR burn-in at
// about real time on QA (10 Cloverfield Lane, Ryzen 9 5900X); keeping it on
// the GPU measured 1.9x with the audio and the overlay.
func burnInArgs(a BuildArgs) BuildArgs {
	if a.BurnSubtitle == nil {
		return a
	}
	if IsVideoCopy(a.Encoder) || a.AudioOnly {
		a.BurnSubtitle = nil
		return a
	}
	a.CudaVRAM, a.QSVVRAM, a.VAAPIVRAM = false, false, false
	a.VAAPITonemap, a.CudaHDRTonemap = false, false
	return a
}

// buildBurnInGraph is the -filter_complex graph of a subtitle burn-in: the
// usual video chain up to the overlay point, the subtitle stream (rendered to
// frames by ffmpeg's sub2video) shifted by its offset and scaled the way the
// picture was, the overlay, then the chain's tail (8-bit strip, VAAPI upload).
// The overlay sits after scaling and tonemapping so it paints on the output
// frame, at output resolution, in SDR. eof_action=pass and repeatlast=0 let
// the picture through untouched once the subtitle stream runs out, instead of
// freezing its last cue or ending the video.
//
// The output is 8-bit. overlay paints in 8-bit yuv420 unless told otherwise,
// and its output list includes an alpha format (yuva420p): an encoder that
// takes alpha (libx265 lists it, then refuses it at init) negotiates that and
// dies, so the tail always ends in a plain format. Asking overlay for a 10-bit
// mode would keep a 10-bit SDR source 10-bit, but every client decodes 8-bit
// and a burn-in is a fallback path; HDR sources are tonemapped to 8-bit
// before the overlay anyway.
//
// The subtitle stream comes from a second input of the same source
// (burnInSubtitleInput) seeked to the same point, so a cue already on screen
// at the seek point is skipped (its packet is before the seek), and subtitles
// show from the next cue on.
func buildBurnInGraph(a BuildArgs) string {
	pre, tail := videoFilterChain(a)
	if len(pre) == 0 {
		pre = []string{"null"}
	}

	var sub []string
	if off := a.BurnSubtitle.OffsetMS; off != 0 {
		sign := "+"
		if off < 0 {
			sign, off = "-", -off
		}
		sub = append(sub, fmt.Sprintf("setpts=PTS%s%.3f/TB", sign, float64(off)/1000))
	}
	// The subtitle canvas is the source frame's size (PGS and VobSub are
	// authored against it), so scale it exactly as the picture was scaled:
	// stretched to the box by libplacebo, fitted and padded (transparent)
	// by the software scaler.
	if a.Width > 0 && a.Height > 0 {
		if a.NeedsToneMap && a.HasLibplacebo && !a.IsVAAPI && !usesCudaTonemap(a) {
			sub = append(sub, fmt.Sprintf("scale=%d:%d", a.Width, a.Height))
		} else {
			sub = append(sub, fmt.Sprintf(
				"scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black@0",
				a.Width, a.Height, a.Width, a.Height))
		}
	}
	if len(sub) == 0 {
		sub = []string{"null"}
	}

	// The tail is empty, or starts with format=yuv420p (the 8-bit strip) or
	// format=nv12 (the VAAPI upload): either way it ends overlay's alpha.
	if len(tail) == 0 {
		tail = []string{"format=yuv420p"}
	}
	overlay := "overlay=eof_action=pass:repeatlast=0," + strings.Join(tail, ",")
	return fmt.Sprintf("[0:v:0]%s[v];[1:%d]%s[s];[v][s]%s[vout]",
		strings.Join(pre, ","), a.BurnSubtitle.StreamIndex, strings.Join(sub, ","), overlay)
}

// usesCudaTonemap reports whether the video chain tonemaps with tonemap_cuda
// (the all-VRAM NVIDIA HDR path), which takes precedence over libplacebo.
func usesCudaTonemap(a BuildArgs) bool {
	return a.CudaTonemap && a.NeedsToneMap && !a.IsVAAPI && (a.IsHEVC || a.IsH264)
}

// dvReshapeArgs keeps a profile 5 re-encode (BuildArgs.DVReshape) on a path
// whose frames carry the Dolby Vision metadata: software decode, then the CUDA
// tone-map. Every hardware decode and the VAAPI / zscale-after-scale_cuda HDR
// chains are switched off; they would drop the metadata. A video copy ignores
// the flag.
func dvReshapeArgs(a BuildArgs, videoCopy bool) BuildArgs {
	if !a.DVReshape || videoCopy {
		a.DVReshape = false
		return a
	}
	a.CudaHevcDecode, a.CudaVRAM, a.CudaHDRTonemap = false, false, false
	a.QSVDecode, a.QSVVRAM = false, false
	a.VAAPIVRAM, a.VAAPITonemap = false, false
	return a
}

// burnInSubtitleInput is the second `-i` of a burn-in: the same source again,
// read only for the subtitle stream the overlay paints.
//
// Why a second input: overlay can't emit a frame until it holds the subtitle
// frame that covers it, and an image subtitle's next packet can sit seconds
// ahead in the file. Read through the video's own input, getting there means
// demuxing everything in between, and with an audio track also being encoded
// the demuxer stalls on the audio queue before it reaches that packet — the
// whole session then crawls at about real time with no lead at all. Measured
// on QA (10 Cloverfield Lane, HEVC 10-bit + E-AC-3 + 48 PGS tracks, NVENC):
// 11 segments in 40 s through one input, 19 with this second one, against 23
// with no audio at all. A live session at 0.34x stalled the Fire TV's
// playlist.
//
// It takes the first input's seek, probe limits and protocol guards, but not
// its -readrate: it has to run ahead of the picture to find the next cue, and
// only the subtitle packets it reads are decoded. Video and audio still come
// from input 0, so the session's pacing is unchanged.
func burnInSubtitleInput(a BuildArgs) []string {
	var args []string
	if a.StartOffset > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", a.StartOffset))
	}
	if isHTTPURL(a.InputPath) {
		args = append(args,
			"-reconnect", "1",
			"-reconnect_streamed", "1",
			"-reconnect_delay_max", "2",
			"-multiple_requests", "1",
		)
	}
	args = append(args, probeCapArgs...)
	if b := a.BurnSubtitle; b != nil && b.CanvasWidth > 0 && b.CanvasHeight > 0 {
		args = append(args, "-canvas_size", fmt.Sprintf("%dx%d", b.CanvasWidth, b.CanvasHeight))
	}
	args = append(args, inputArgs(a.InputPath, a.ConcatParts)...)
	return append(args, "-i", a.InputPath)
}

// pgsCanvases are the Blu-ray presentation sizes a PGS track is authored on,
// smallest first. All 16:9.
var pgsCanvases = [...][2]int{{1280, 720}, {1920, 1080}, {3840, 2160}}

// PGSBurnCanvas is the canvas to burn a PGS track from a video of w x h on:
// the smallest Blu-ray presentation size that holds the video, or 0, 0 to
// leave ffmpeg's default (the video's own size) when that is already right.
//
// A PGS track's size is only known once its first cue decodes, so ffmpeg
// starts the burn-in's subtitle input on the video's size and switches it to
// the track's own size (1920x1080) when that cue arrives. On a cropped video
// (1920x1040, 1920x800) the switch changes the subtitle's aspect, so the
// fit-and-pad scale in buildBurnInGraph changes its output size mid-stream.
// ffmpeg 8.1 rode that out; ffmpeg 9.1 refuses the frame and the filter graph
// ends with "Invalid argument": no segment is written (from a seek), or the
// stream stops at the first cue (from the start). Starting the subtitle input
// on the track's real canvas means
// no switch at all; when the guess is a size off (a 1080p track on a 4K
// video, a 1080p track on a 720p re-encode) it is still 16:9, so the scale's
// output stays put. Measured on QA (10 Things I Hate About You, 1920x1040,
// 1920x1080 PGS): no canvas = 0 segments from a 10-minute seek on ffmpeg 9.1;
// 1920x1080 = segments as fast as ffmpeg 8.1, the subtitles drawn identically.
//
// Full-frame videos (exactly a presentation size) and SD ones (a DVD-sized
// track on a DVD-sized frame) keep the default, which already matches.
func PGSBurnCanvas(w, h int) (int, int) {
	if w <= 0 || h <= 0 || (w <= 720 && h <= 576) {
		return 0, 0
	}
	for _, c := range pgsCanvases {
		if w == c[0] && h == c[1] {
			return 0, 0
		}
	}
	for _, c := range pgsCanvases {
		if w <= c[0] && h <= c[1] {
			return c[0], c[1]
		}
	}
	return 0, 0
}

// videoFilterChain builds the video filters in two parts: the chain proper and
// a tail that has to come after anything painted onto the output frame. The
// tail is the 8-bit strip and, under a burn-in, the VAAPI upload (without one,
// the VAAPI upload sits mid-chain ahead of scale_vaapi). -vf runs the two
// back to back; a burn-in puts the overlay between them.
func videoFilterChain(a BuildArgs) (filters, tail []string) {
	burn := a.BurnSubtitle != nil

	isNVENC := a.Encoder == EncoderNVENC || a.Encoder == EncoderHEVCNVENC
	isAMF := a.Encoder == EncoderAMF || a.Encoder == EncoderHEVCAMF || a.Encoder == EncoderAV1AMF
	isQSV := a.Encoder == EncoderQSV || a.Encoder == EncoderHEVCQSV || a.Encoder == EncoderAV1QSV
	// Must stay in lockstep with the decode-side useCUDADecode in BuildHLS: when
	// the input decodes into CUDA memory, the scale filter must be scale_cuda so
	// frames stay in VRAM. AV1 always; HEVC/H.264 SDR only when CudaVRAM is set.
	useCUDADecode := IsNVENCEncoder(a.Encoder) && !a.NeedsToneMap && !burn &&
		(!a.Rotated || a.RotateOnGPU != "") &&
		(a.IsAV1 || ((a.IsHEVC || a.IsH264) && a.CudaVRAM))
	// Intel full-VRAM scale paths — must stay in lockstep with the decode-side
	// QSVVRAM/VAAPIVRAM branches in BuildHLS. When the input decodes into QSV/VA
	// surfaces, scale with the matching GPU filter (vpp_qsv / scale_vaapi) so
	// frames never leave VRAM. SDR-only (HDR keeps the software/libplacebo path).
	useQSVVRAM := isQSV && a.QSVVRAM && !a.NeedsToneMap
	useVAAPIVRAM := a.IsVAAPI && a.VAAPIVRAM && !a.NeedsToneMap

	// HDR→SDR tone mapping (zscale + tonemap=hable on the CPU). zscale operates
	// on CPU frames and can't reach hardware surfaces, so it runs before any
	// hwupload; its output is 8-bit bt709 yuv420p in CPU memory, ready for any
	// downstream encoder (software, NVENC, AMF, QSV, VAAPI) to pass through or
	// upload to a hardware surface.
	//
	// AMF + QSV + VAAPI included unconditionally because none has a vendor
	// tonemap filter we trust in mainline ffmpeg (`tonemap_amf` / `tonemap_qsv`
	// don't exist; `tonemap_vaapi`'s HDR-metadata handling varies by driver).
	// The all-CUDA pipeline (-hwaccel cuda → scale_cuda → tonemap_opencl) was
	// also retired for fragility on mainline ffmpeg 8.x + recent NVIDIA drivers
	// (see the BuildArgs comment) — NVENC/AMF/QSV all share this software path.
	// zscale is slower than a true GPU pipeline but correct across every family.
	// Preferred GPU tonemap: libplacebo (Vulkan). Vendor-agnostic and
	// GPU-resident, so it sustains 4K HDR where software zscale can't (a 4K
	// HDR transcode tonemaps at full resolution — the scale-before-tonemap
	// trick can't help when output is also 4K — and a laptop falls below
	// realtime and times out). libplacebo also does the downscale and the
	// 8-bit downconvert, so it replaces BOTH the zscale chain and the software
	// scale; -init_hw_device vulkan is added in BuildHLS. Skipped on the VAAPI
	// encode path (that stays on VAAPI surfaces). Software zscale is the
	// fallback when libplacebo/Vulkan isn't available on the host.
	lpTonemap := a.NeedsToneMap && a.HasLibplacebo && !a.IsVAAPI

	// All-VRAM VAAPI HDR via tonemap_vaapi: scale_vaapi downscale (keeps the HDR
	// signal) + tonemap_vaapi HDR→SDR, both on VA surfaces, straight to the VAAPI
	// encoder — no CPU zscale, no hwdownload. The VAAPI analogue of cudaTonemap;
	// probe-gated (VAAPITonemap) because the iHD driver's HDR handling varies.
	vaapiTonemap := a.VAAPITonemap && a.NeedsToneMap && a.IsVAAPI &&
		(a.Encoder == EncoderVAAPI || a.Encoder == EncoderHEVCVAAPI || a.Encoder == EncoderAV1VAAPI)

	needsSoftwareTonemap := !lpTonemap && !vaapiTonemap && a.NeedsToneMap && a.HasZscale &&
		(a.Encoder == EncoderSoftware || a.Encoder == EncoderHEVCSoftware ||
			isAMF || isQSV || isNVENC || a.IsVAAPI)

	// zscale-based HDR→SDR chain (libzimg required in the FFmpeg build).
	toneMap := strings.Join([]string{
		"zscale=t=linear:npl=100",
		"format=gbrpf32le",
		"zscale=p=bt709",
		"tonemap=tonemap=hable:desat=0",
		"zscale=t=bt709:m=bt709:r=tv",
		"format=yuv420p",
	}, ",")

	// Software scale shared by the NVENC / AMF / QSV / software encoders.
	swScale := ""
	if a.Width > 0 && a.Height > 0 {
		swScale = fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2", a.Width, a.Height, a.Width, a.Height)
	}

	// On the pure software-scale path, scale BEFORE tonemapping so the
	// expensive zscale chain processes OUTPUT-resolution frames (e.g. 1080p)
	// instead of the source's (e.g. 4K) — for a 4K→1080p HDR transcode that's
	// ~4× fewer pixels through the dominant CPU stage. The `scale` filter
	// preserves the input's transfer/primaries metadata, so the subsequent
	// zscale chain still linearizes the HDR signal correctly. VAAPI keeps
	// tonemap → hwupload → scale_vaapi (scale_vaapi needs hardware frames),
	// except under a burn-in, where VAAPI scales on the CPU too so the overlay
	// can paint before the upload. The AV1 cuda-decode path carries no tonemap.
	swTonemapScaleFirst := needsSoftwareTonemap && swScale != "" && (!a.IsVAAPI || burn) && !useCUDADecode

	// All-VRAM NVIDIA HDR via tonemap_cuda: scale_cuda downscale + tonemap_cuda
	// HDR→SDR, both in CUDA memory, straight to NVENC — no CPU, no hwdownload, no
	// Vulkan. The preferred HDR path on NVIDIA (works on TrueNAS where libplacebo
	// can't init); decode is in CUDA memory (CudaTonemap → full-VRAM decode).
	cudaTonemap := usesCudaTonemap(a)

	// GPU-assisted HDR fallback (no tonemap_cuda, no libplacebo): scale_cuda does
	// the expensive downscale in VRAM keeping 10-bit (p010 — nv12 would clip the
	// HDR signal to 8-bit before tonemapping), then hwdownload hands the small
	// frame to the same zscale tonemap the software path uses.
	cudaHDRTonemap := a.CudaHDRTonemap && a.NeedsToneMap && a.HasZscale &&
		!cudaTonemap && !lpTonemap && !a.IsVAAPI && (a.IsHEVC || a.IsH264)

	// A rotated source on a CUDA chain is turned first, in VRAM, so the scale
	// box and the tone-map see the upright picture (rotation.go). With no
	// target size the SDR chain still needs scale_cuda for its 8-bit nv12.
	if dir := gpuRotation(a); dir != "" {
		filters = append(filters, "transpose_cuda=dir="+dir)
		if useCUDADecode && (a.Width <= 0 || a.Height <= 0) {
			filters = append(filters, "scale_cuda=format=nv12")
		}
	}

	switch {
	case cudaTonemap:
		// scale_cuda keeps 10-bit (no format=), tonemap_cuda does HDR→SDR to nv12;
		// the CUDA nv12 frame feeds NVENC directly.
		tm := "tonemap_cuda=tonemap=bt2390:t=bt709:m=bt709:p=bt709:r=tv:format=nv12"
		// Profile 5: the software-decoded frame (which carries its Dolby
		// Vision metadata) goes up to the GPU first; tonemap_cuda's apply_dovi
		// (on by default) turns its IPT into a picture before tone-mapping.
		if a.DVReshape {
			filters = append(filters, "format=p010le", "hwupload_cuda")
		}
		if a.Width > 0 && a.Height > 0 {
			filters = append(filters,
				fmt.Sprintf("scale_cuda=w=%d:h=%d:force_original_aspect_ratio=decrease", a.Width, a.Height), tm)
		} else {
			filters = append(filters, tm)
		}
		// Under a burn-in the finished 8-bit frame comes down to system memory
		// for the overlay, padded to the output box the way the software scale
		// pads (scale_cuda has no pad), so the subtitle canvas — scaled and
		// padded the same way in buildBurnInGraph — lines up with the picture.
		if burn {
			filters = append(filters, "hwdownload", "format=nv12")
			if a.Width > 0 && a.Height > 0 {
				filters = append(filters, fmt.Sprintf("pad=%d:%d:(ow-iw)/2:(oh-ih)/2", a.Width, a.Height))
			}
		}
	case lpTonemap:
		// libplacebo (Vulkan): tonemap + scale + 8-bit downconvert in one GPU
		// pass, then hwdownload to CPU yuv420p for the encoder. a.Width/Height
		// are already aspect-correct (computed by the API / ladder), so no pad.
		lp := "libplacebo=tonemapping=bt.2390:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv:format=yuv420p"
		if a.Width > 0 && a.Height > 0 {
			lp = fmt.Sprintf("libplacebo=w=%d:h=%d:tonemapping=bt.2390:colorspace=bt709:color_primaries=bt709:color_trc=bt709:range=tv:format=yuv420p", a.Width, a.Height)
		}
		filters = append(filters, lp, "hwdownload", "format=yuv420p")
	case cudaHDRTonemap:
		// scale_cuda downscale in VRAM at 10-bit, then download + zscale tonemap
		// on the smaller frame. format=p010le keeps the HDR signal through the
		// resize; scale_cuda propagates the source's transfer/primaries metadata
		// so the zscale chain linearizes the PQ/HLG signal correctly (same
		// assumption as the software `scale` path). No pad — Width/Height are
		// already aspect-correct.
		sc := "scale_cuda=format=p010le"
		if a.Width > 0 && a.Height > 0 {
			sc = fmt.Sprintf("scale_cuda=w=%d:h=%d:force_original_aspect_ratio=decrease:format=p010le", a.Width, a.Height)
		}
		filters = append(filters, sc, "hwdownload", "format=p010le", toneMap)
	case vaapiTonemap:
		// All-VRAM VAAPI HDR: scale_vaapi downscales on VA surfaces keeping the HDR
		// signal (no format=, so 10-bit p010 survives the resize), then tonemap_vaapi
		// does HDR→SDR to nv12 on the GPU. Both stay in VRAM and feed the VAAPI
		// encoder zero-copy — no CPU zscale, no hwdownload. No pad (scale_vaapi's
		// decrease flag preserves aspect; Width/Height are already correct).
		tm := "tonemap_vaapi=format=nv12:matrix=bt709:primaries=bt709:transfer=bt709"
		if a.Width > 0 && a.Height > 0 {
			filters = append(filters,
				fmt.Sprintf("scale_vaapi=w=%d:h=%d:force_original_aspect_ratio=decrease", a.Width, a.Height), tm)
		} else {
			filters = append(filters, tm)
		}
	case swTonemapScaleFirst:
		filters = append(filters, swScale, toneMap)
	default:
		if needsSoftwareTonemap {
			filters = append(filters, toneMap)
		}
		// VAAPI hwupload prep — after the tonemap chain so HDR sources are
		// downconverted to bt709 yuv420p in CPU first, then re-formatted to
		// nv12 and uploaded to a VAAPI surface for scale_vaapi + encode. Skipped
		// on the full-VRAM VAAPI path: the input was hardware-decoded straight
		// into VA surfaces, so there's nothing to upload. Under a burn-in the
		// upload moves to the tail, after the overlay, and the scale below is
		// the software one.
		if a.IsVAAPI && !useVAAPIVRAM && !burn {
			filters = append(filters, "format=nv12", "hwupload")
		}
		// Scale to target resolution, maintaining aspect ratio.
		if a.Width > 0 && a.Height > 0 {
			switch {
			case useQSVVRAM:
				// Full-VRAM Intel QSV: vpp_qsv scales in QSV (VA) memory and outputs
				// nv12 (8-bit), downconverting 10-bit sources on the GPU — the Intel
				// analogue of scale_cuda. No pad (vpp_qsv has none); the API's
				// Width/Height are already aspect-correct.
				filters = append(filters, fmt.Sprintf("vpp_qsv=w=%d:h=%d:format=nv12", a.Width, a.Height))
			case !burn && (a.Encoder == EncoderVAAPI || a.Encoder == EncoderHEVCVAAPI || a.Encoder == EncoderAV1VAAPI):
				// scale_vaapi runs on VA surfaces — fed by the hwupload above on the
				// default path, or directly by the hardware decode on VAAPIVRAM.
				// format=nv12 forces 8-bit (a no-op after the nv12 hwupload; on the
				// VRAM path it downconverts a 10-bit hardware-decoded surface).
				filters = append(filters, fmt.Sprintf("scale_vaapi=w=%d:h=%d:force_original_aspect_ratio=decrease:format=nv12", a.Width, a.Height))
			case useCUDADecode:
				// Full-VRAM NVDEC path (AV1 always; HEVC/H.264 SDR when probed
				// OK): keep frames in VRAM through scaling. scale_cuda outputs nv12
				// (8-bit) so 10-bit sources are downconverted in GPU memory — no
				// CPU touch, no pad filter (no pad_cuda exists; the decrease flag
				// preserves aspect).
				filters = append(filters, fmt.Sprintf("scale_cuda=w=%d:h=%d:force_original_aspect_ratio=decrease:format=nv12", a.Width, a.Height))
			default:
				filters = append(filters, swScale)
			}
		}
	}

	h264Family := a.Encoder == EncoderAMF || a.Encoder == EncoderQSV || a.Encoder == EncoderNVENC || a.Encoder == EncoderSoftware
	// Force8Bit widens the strip to the HEVC/AV1 encoders on the
	// software-frame paths. Those encoders accept 10-bit (Main 10) — which is
	// exactly the problem when the client declared an 8-bit decoder and the
	// bit-depth REDUCTION is why this transcode exists: without the strip the
	// output carried the same 10-bit property that forced the transcode, and
	// libx265 with its Main profile pin refused the 10-bit input outright.
	// The VRAM chains are excluded for the same reason as ever (their filters
	// already emit 8-bit nv12 on-GPU; a CPU format filter would force a
	// round-trip), and they land at 8-bit anyway.
	force8 := a.Force8Bit && (IsHEVCEncoder(a.Encoder) || IsAV1Encoder(a.Encoder))
	if !needsSoftwareTonemap && !lpTonemap && !useCUDADecode && !useQSVVRAM && !useVAAPIVRAM && !cudaTonemap && !cudaHDRTonemap && (h264Family || force8) {
		// h264_amf / h264_qsv / h264_nvenc all reject 10-bit input
		// ("10-bit input video is not supported"). libx264 *accepts*
		// 10-bit input but emits 10-bit High 10 profile H.264 — valid
		// bitstream, but most browsers can't decode it (Chromium has
		// no 10-bit H.264 decoder). The tonemap chain above ends in
		// format=yuv420p and covers HDR sources; this branch handles
		// the rare 10-bit SDR source (some anime, AV1 10-bit archival
		// masters) and is a no-op on 8-bit input. HEVC variants of
		// these encoders accept 10-bit (Main10), so we only strip for
		// them under Force8Bit (above). Skipped on the CUDA-decode path:
		// scale_cuda already emits nv12 (8-bit) in VRAM, and inserting a
		// CPU format filter would force a hwdownload that defeats the
		// purpose of keeping the pipeline in GPU memory.
		tail = append(tail, "format=yuv420p")
	}
	// A burn-in's VAAPI upload, after the overlay painted on the CPU frame.
	// No scale_vaapi follows: the frame was scaled before the overlay.
	if burn && a.IsVAAPI {
		tail = append(tail, "format=nv12", "hwupload")
	}

	return filters, tail
}

// IsNVENCEncoder reports whether enc is any NVENC encoder. All three (H.264,
// HEVC, AV1) can consume NVDEC cuda frames directly, so they share the AV1
// cuda-decode fast path — `av1_nvenc` must be included or an AV1→AV1 ladder
// silently falls back to software dav1d decode (too slow for 4K).
func IsNVENCEncoder(enc Encoder) bool {
	switch enc {
	case EncoderNVENC, EncoderHEVCNVENC, EncoderAV1NVENC:
		return true
	default:
		return false
	}
}

// IsQSVEncoder reports whether enc is any Intel Quick Sync encoder. All three
// read QSV (VA) surfaces directly, so they share the full-VRAM QSVVRAM path.
func IsQSVEncoder(enc Encoder) bool {
	switch enc {
	case EncoderQSV, EncoderHEVCQSV, EncoderAV1QSV:
		return true
	default:
		return false
	}
}

// IsVAAPIEncoder reports whether enc is any VAAPI encoder. All three read VA
// surfaces directly, so they share the full-VRAM VAAPIVRAM path.
func IsVAAPIEncoder(enc Encoder) bool {
	switch enc {
	case EncoderVAAPI, EncoderHEVCVAAPI, EncoderAV1VAAPI:
		return true
	default:
		return false
	}
}

// IsHEVCEncoder returns true if the encoder produces HEVC (H.265) output.
func IsHEVCEncoder(enc Encoder) bool {
	switch enc {
	case EncoderHEVCNVENC, EncoderHEVCQSV, EncoderHEVCVAAPI,
		EncoderHEVCAMF, EncoderHEVCSoftware:
		return true
	default:
		return false
	}
}

// IsAV1Encoder returns true if the encoder produces AV1 output.
// AV1 needs the same fMP4 segment treatment as HEVC for HLS — the
// MPEG-TS muxer doesn't carry AV1 cleanly across all browsers.
func IsAV1Encoder(enc Encoder) bool {
	switch enc {
	case EncoderAV1Software, EncoderAV1NVENC, EncoderAV1QSV,
		EncoderAV1VAAPI, EncoderAV1AMF:
		return true
	default:
		return false
	}
}

// AtempoFilter is the ffmpeg filter that plays audio at `rate` with its pitch
// kept, for an audio-only session the client asked to be sped up. atempo takes
// 0.5-100 per instance on current ffmpeg; anything under 0.5 is chained.
func AtempoFilter(rate float64) string {
	var parts []string
	for rate < 0.5 {
		parts = append(parts, "atempo=0.5")
		rate /= 0.5
	}
	parts = append(parts, fmt.Sprintf("atempo=%.4g", rate))
	return strings.Join(parts, ",")
}

// NightModeFilter is night mode's audio filter chain: a stereo mix with the
// centre channel (speech) in front, compressed, then limited.
//
//   - pan names every speaker a source may have; ffmpeg skips the ones a
//     layout lacks, and "<" scales the sum so it can't clip. A stereo source
//     passes through unchanged and a mono one (its only channel is FC) goes
//     to both sides, so one chain serves every layout.
//   - acompressor holds everything above -32 dB to a quarter of its rise and
//     lifts the whole by 10 dB. link=maximum turns both sides down together,
//     so the picture doesn't lean when one side is loud.
//   - alimiter catches what the compressor's 10 ms attack lets through;
//     latency=1 takes its look-ahead back out, so the sound stays in sync.
//
// On a 5.1 test signal the 24 dB between quiet speech and loud effects
// becomes about 6 dB (TestNightMode_EvensOutLoudAndQuiet). Not dynaudnorm or
// loudnorm: both look seconds ahead, which delays the first segment.
const NightModeFilter = "pan=stereo|FL<FL+1.4*FC+0.6*BL+0.6*SL+0.3*LFE|FR<FR+1.4*FC+0.6*BR+0.6*SR+0.3*LFE," +
	"acompressor=threshold=-32dB:ratio=4:makeup=10dB:attack=10:release=300:knee=6:detection=rms:link=maximum," +
	"alimiter=limit=0.89:level=0:latency=1"

// MaxPlaybackRate is the fastest video speed a session is paced for
// (TranscodeJob.PlaybackRate).
const MaxPlaybackRate = 2.0

// hevcConfigBSF rebuilds an HEVC copy's decoder configuration record from
// the in-band parameter sets (BuildArgs.HEVCParamSetsInBand): the frames go
// to Annex B, extract_extradata hands the parameter sets to the mp4 muxer,
// which writes them into the hvcC and drops them from the frames. A parameter
// set that changes mid-stream is lost that way, so it runs only for a source
// whose record is empty — one that won't decode as hvc1 at all otherwise.
const hevcConfigBSF = "hevc_mp4toannexb,extract_extradata"

// h264AnnexBBSF and hevcAnnexBBSF turn a copied stream into the Annex B an
// MPEG-TS segment needs (see BuildHLS: the muxer's own choice reads only the
// first packet).
const (
	h264AnnexBBSF = "h264_mp4toannexb"
	hevcAnnexBBSF = "hevc_mp4toannexb"
)

// hevcConfigEmptySize is the size of an hvcC with no parameter-set arrays:
// the 22-byte header plus a zero numOfArrays byte.
const hevcConfigEmptySize = 23

// dvCopy reports whether the session copies Dolby Vision video through (kept
// or converted): a video copy with a Dolby Vision mode.
func dvCopy(a BuildArgs) bool {
	return a.DolbyVision != DVNone && IsVideoCopy(a.Encoder) && !a.AudioOnly
}
