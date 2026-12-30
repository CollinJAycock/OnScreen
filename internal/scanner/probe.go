package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/onscreen/onscreen/internal/ffsafe"
)

// ProbeResult holds the technical metadata extracted from a media file by ffprobe.
type ProbeResult struct {
	Container   *string
	VideoCodec  *string
	AudioCodec  *string
	ResolutionW *int
	ResolutionH *int
	Bitrate     *int64
	DurationMs  *int64
	HDRType     *string
	// DVProfile is the Dolby Vision profile from the stream's configuration
	// record, nil when there is none. See detectHDR.
	DVProfile *int
	FrameRate *float64
	// VideoBitDepth is the primary video stream's bit depth (8/10/12), from
	// pix_fmt. Distinct from BitDepth (audio). nil when not a video stream.
	VideoBitDepth   *int
	VideoProfile    *string // ffprobe profile name, nil when unknown (videoProfileLevel)
	VideoLevel      *int    // ffprobe raw level, nil when unknown (videoProfileLevel)
	AudioStreams    []byte
	SubtitleStreams []byte
	Chapters        []byte
	// Audiophile-grade fields. Populated for the first audio stream when the
	// file is audio-only (music library) — left nil otherwise so video rows
	// don't accumulate stereo 48 kHz metadata that is redundant with the
	// audio_streams JSONB. lossless is derived from the extension/codec at
	// scan time, not from ffprobe directly.
	BitDepth      *int
	SampleRate    *int
	ChannelLayout *string
	Lossless      *bool
}

// ffprobeOutput is the top-level ffprobe JSON output structure.
type ffprobeOutput struct {
	Streams  []ffprobeStream  `json:"streams"`
	Format   ffprobeFormat    `json:"format"`
	Chapters []ffprobeChapter `json:"chapters"`
}

type ffprobeStream struct {
	Index            int               `json:"index"`
	CodecName        string            `json:"codec_name"`
	CodecType        string            `json:"codec_type"`
	Width            int               `json:"width"`
	Height           int               `json:"height"`
	RFrameRate       string            `json:"r_frame_rate"`
	AvgFrameRate     string            `json:"avg_frame_rate"`
	BitRate          string            `json:"bit_rate"`
	Channels         int               `json:"channels"`
	ChannelLayout    string            `json:"channel_layout"`
	Profile          string            `json:"profile"`
	Level            *int              `json:"level"` // video: H.264 level_idc, HEVC general_level_idc, AV1 seq_level_idx; -99 = unknown
	SampleRate       string            `json:"sample_rate"`
	BitsPerRawSample string            `json:"bits_per_raw_sample"`
	BitsPerSample    int               `json:"bits_per_sample"`
	PixFmt           string            `json:"pix_fmt"`
	Tags             map[string]string `json:"tags"`
	Disposition      map[string]int    `json:"disposition"`
	Duration         string            `json:"duration"` // seconds; absent for most MKV streams (see Tags DURATION)
	ColorTransfer    string            `json:"color_transfer"`
	ColorPrimaries   string            `json:"color_primaries"`
	SideDataList     []ffprobeSideData `json:"side_data_list"`
}

type ffprobeSideData struct {
	SideDataType string `json:"side_data_type"`
	// Set on a "DOVI configuration record".
	DVProfile *int `json:"dv_profile"`
	// DVBLCompatID says what a player without Dolby Vision can show from the
	// base layer: 0 nothing (profile 5), 1 HDR10, 2 SDR, 4 HLG, 6 HDR10
	// (UHD Blu-ray, profile 7).
	DVBLCompatID *int `json:"dv_bl_signal_compatibility_id"`
}

type ffprobeFormat struct {
	Filename   string `json:"filename"`
	FormatName string `json:"format_name"`
	Duration   string `json:"duration"`
	BitRate    string `json:"bit_rate"`
	Size       string `json:"size"` // bytes; absent when the source can't say
}

type ffprobeChapter struct {
	ID        int               `json:"id"`
	StartTime string            `json:"start_time"`
	EndTime   string            `json:"end_time"`
	Tags      map[string]string `json:"tags"`
}

// SourceStatus categorises a VerifySource outcome: empty on success, or
// a reason token (e.g. "missing", "unreadable") callers map to a
// structured error code instead of a generic "playback failed."
type SourceStatus string

const (
	// SourceOK — file exists on disk and ffprobe could parse its header.
	SourceOK SourceStatus = ""
	// SourceMissing — file path doesn't resolve on disk. Typical causes:
	// drive unmounted, file moved/deleted since scan, network share down.
	SourceMissing SourceStatus = "missing"
	// SourceUnreadable — file exists but ffprobe couldn't demux it within
	// the time budget (corrupt container, zero-byte file, unsupported codec
	// at the header level). This is the fast path that replaces "spinner
	// forever" when ffmpeg would otherwise hang on a bad input.
	SourceUnreadable SourceStatus = "unreadable"
	// SourceUnverified — ffprobe gave no answer within the time budget: no
	// verdict on the file. A large MP4 whose index (moov) sits at the end, or
	// a disk spinning up, can take longer than the budget to open; callers
	// proceed (ffmpeg reads the file itself and fails loudly if it really is
	// broken) instead of calling a healthy file corrupt.
	SourceUnverified SourceStatus = "unverified"
)

// verifyBudget bounds VerifySource's ffprobe.
const verifyBudget = 5 * time.Second

// VerifySource runs a fast ffprobe against path with a 5 s budget and
// returns whether the source is playable. Used as a pre-flight gate by
// the transcode-start handler so a missing or corrupt source rejects in
// ~1 s with a structured error code, instead of stalling the encoder for
// the playlist endpoint's 60 s deadline and surfacing as an indefinite
// spinner in the player.
//
// The probe is intentionally light — `-probesize 5M -analyzeduration 1s`
// keeps healthy files at ~200-500 ms while a corrupt header bails almost
// instantly. Heavier metadata extraction stays in ProbeFile (called at
// scan time or when missing fields trigger a lazy re-probe).
//
// A playlist/reference container is refused before ffprobe opens it, exactly
// as in ProbeFile: SourceUnreadable wrapping ErrUnsafeContainer.
func VerifySource(ctx context.Context, path string) (SourceStatus, error) {
	if _, statErr := os.Stat(path); statErr != nil {
		if os.IsNotExist(statErr) {
			return SourceMissing, statErr
		}
		// Other stat errors (permission, EIO) — treat as missing for the
		// purpose of surfacing an error to the user; the message carries
		// the real reason for an admin reading server logs.
		return SourceMissing, statErr
	}
	if looksLikeReferenceContainer(path) {
		return SourceUnreadable, ErrUnsafeContainer
	}
	probeCtx, cancel := context.WithTimeout(ctx, verifyBudget)
	defer cancel()
	args := []string{
		"-v", "error",
		"-probesize", "5000000", // 5 MB cap — enough for any sane container header
		"-analyzeduration", "1000000", // 1 s of stream data
		"-show_entries", "stream=index:format=format_name",
		"-of", "json",
		// Confine the demuxer to this input's protocols so a crafted file in a
		// library can't turn a scan-time probe into an SSRF (must precede input).
		"-protocol_whitelist", ffsafe.Whitelist(path),
		path,
	}
	out, err := runFFprobe(exec.CommandContext(probeCtx, "ffprobe", args...))
	if err != nil {
		// Running out of time is no verdict on the file. It used to come back
		// as SourceUnreadable ("signal: killed"), and every such title got a
		// 422 "appears to be corrupt": on QA (2026-09-30) a 1080p remux in an
		// MP4 and, once, a WEB-DL MKV on a disk that was spinning up.
		if verifyTimedOut(ctx, probeCtx) {
			return SourceUnverified, fmt.Errorf("ffprobe verify: no answer within %s: %w", verifyBudget, err)
		}
		return SourceUnreadable, fmt.Errorf("ffprobe verify: %w", err)
	}
	return verifyVerdict(out)
}

// verifyVerdict reads VerifySource's ffprobe output. The demuxer ffprobe
// picked is checked as in ProbeFile: the byte sniff above mirrors ffmpeg's
// content probes, but this is the demuxer's own verdict, so a disguise the
// sniff misses (or a file swapped between the two) is still refused.
func verifyVerdict(out []byte) (SourceStatus, error) {
	var v struct {
		Streams []struct {
			Index int `json:"index"`
		} `json:"streams"`
		Format struct {
			FormatName string `json:"format_name"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return SourceUnreadable, fmt.Errorf("ffprobe verify: parse: %w", err)
	}
	if IsReferenceDemuxer(v.Format.FormatName) {
		return SourceUnreadable, ErrUnsafeContainer
	}
	if len(v.Streams) == 0 {
		return SourceUnreadable, fmt.Errorf("ffprobe verify: no streams detected")
	}
	return SourceOK, nil
}

// maxProbeOutputBytes caps what ffprobe may print. Its JSON is normally a few
// KB; a crafted file declaring thousands of streams, chapters or tags could
// otherwise grow the buffer (and the JSON decode after it) without bound.
const maxProbeOutputBytes = 16 << 20

var errProbeOutputTooLarge = fmt.Errorf("ffprobe output exceeds %d bytes", maxProbeOutputBytes)

// probeOutput is an io.Writer that refuses to hold more than
// maxProbeOutputBytes. os/exec stops copying on the write error and closes the
// pipe, so ffprobe dies on its next write instead of filling memory first.
type probeOutput struct{ buf bytes.Buffer }

func (o *probeOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > maxProbeOutputBytes {
		return 0, errProbeOutputTooLarge
	}
	return o.buf.Write(p)
}

// runFFprobe runs cmd with its stdout capped at maxProbeOutputBytes.
func runFFprobe(cmd *exec.Cmd) ([]byte, error) {
	var out probeOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

// verifyTimedOut reports whether VerifySource's own budget ran out (probeCtx's
// deadline) while the caller's context was still live: a timeout, not a
// request the client abandoned.
func verifyTimedOut(parent, probeCtx context.Context) bool {
	return parent.Err() == nil && errors.Is(probeCtx.Err(), context.DeadlineExceeded)
}

// ErrUnsafeContainer is returned by ProbeFile for a file whose container is a
// playlist or reference format (HLS, DASH, concat lists, SDP/RTSP descriptors)
// rather than media. Those demuxers open OTHER resources named inside the file,
// so a crafted "movie.mkv" that is really a playlist could make ffmpeg read
// local files (or, on an http source, fetch URLs) while transcoding output that
// is streamed back to a user. The -protocol_whitelist on every ffmpeg call
// keeps such a file off the network, but file: must stay allowed for real
// media, so the only complete fix is to never index or decode these files.
var ErrUnsafeContainer = errors.New("file is a playlist/reference container, not media; refusing to index or decode it")

// referenceDemuxers are ffmpeg demuxers that follow references embedded in the
// input. None of them is a format a media library legitimately stores. (imf
// opens the track files its composition playlist names.)
var referenceDemuxers = map[string]bool{
	"hls": true, "applehttp": true, "dash": true, "concat": true,
	"sdp": true, "rtsp": true, "rtp": true, "imf": true,
}

// IsReferenceDemuxer reports whether any name in ffprobe's comma-separated
// format_name is a reference-following demuxer.
func IsReferenceDemuxer(formatName string) bool {
	for _, t := range strings.Split(formatName, ",") {
		if referenceDemuxers[strings.ToLower(strings.TrimSpace(t))] {
			return true
		}
	}
	return false
}

// LooksLikeReferenceContainer is the exported content sniff (see
// looksLikeReferenceContainer). Playback gates call it on every start because
// the stored container name only describes the file as it was at scan time —
// a file replaced in place by a playlist keeps its old row until a rescan.
// false for http(s) URLs and unreadable paths.
func LooksLikeReferenceContainer(path string) bool { return looksLikeReferenceContainer(path) }

// looksLikeReferenceContainer reports whether a local file's bytes are a
// playlist/reference format ffmpeg could select from its content. It used to
// look at the first 512 bytes only, but ffmpeg's DASH probe finds "<MPD"
// anywhere in its probe buffer, so a manifest behind a 700-byte XML comment
// passed; ffsafe.LooksLikeReferenceFile reads what ffmpeg's probes can see
// (to the first NUL, past a leading ID3 tag). Remote (http) sources are left
// to the post-probe format check.
func looksLikeReferenceContainer(path string) bool {
	return ffsafe.LooksLikeReferenceFile(path)
}

// ProbeFile runs a full ffprobe pass against path and returns the parsed
// stream / format / chapters metadata. Used by the scanner at index time
// and by the transcode-start handler's lazy re-probe for files that were
// scanned with incomplete metadata.
//
// probesize and analyzeduration cap how much data ffprobe reads — without
// them, ffprobe on MPEG-TS files can scan the entire file to detect streams.
func ProbeFile(ctx context.Context, path string) (*ProbeResult, error) {
	// 30s hard timeout so a stuck ffprobe doesn't stall the whole scan.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Refuse playlist/reference containers before ffprobe ever opens them.
	if looksLikeReferenceContainer(path) {
		return nil, ErrUnsafeContainer
	}

	args := []string{
		"-v", "quiet",
		"-probesize", "50000000", // read at most 50 MB to detect streams
		"-analyzeduration", "5000000", // analyze at most 5 s of stream data
		"-print_format", "json",
		"-show_streams",
		"-show_format",
		"-show_chapters",
		// Confine the demuxer to this input's protocols (must precede input).
		"-protocol_whitelist", ffsafe.Whitelist(path),
		path,
	}

	out, err := runFFprobe(exec.CommandContext(ctx, "ffprobe", args...))
	if err != nil {
		return nil, fmt.Errorf("ffprobe: %w", err)
	}

	var probe ffprobeOutput
	if err := json.Unmarshal(out, &probe); err != nil {
		return nil, fmt.Errorf("ffprobe parse: %w", err)
	}
	// Belt and braces for sources the byte sniff can't see (object-storage
	// URLs) or disguises it misses: trust ffprobe's own demuxer verdict.
	if IsReferenceDemuxer(probe.Format.FormatName) {
		return nil, ErrUnsafeContainer
	}

	result := &ProbeResult{}

	// Format / container.
	if probe.Format.FormatName != "" {
		// ffprobe returns comma-separated format names; take the first.
		fmtName := strings.SplitN(probe.Format.FormatName, ",", 2)[0]
		result.Container = &fmtName
	}
	if probe.Format.BitRate != "" {
		if br, err := strconv.ParseInt(probe.Format.BitRate, 10, 64); err == nil {
			result.Bitrate = &br
		}
	}
	if dur := plausibleDurationSec(&probe); dur > 0 {
		ms := int64(dur * 1000)
		result.DurationMs = &ms
	}

	var audioStreams []map[string]any
	var subtitleStreams []map[string]any

	for _, s := range probe.Streams {
		switch s.CodecType {
		case "video":
			// Skip attached pictures (embedded cover art in MKV/MP4).
			if s.Disposition["attached_pic"] == 1 {
				continue
			}
			if result.VideoCodec == nil {
				result.VideoCodec = &s.CodecName
				if s.Width > 0 {
					result.ResolutionW = &s.Width
				}
				if s.Height > 0 {
					result.ResolutionH = &s.Height
				}
				if fps := streamFrameRate(&s); fps > 0 {
					result.FrameRate = &fps
				}
				result.HDRType, result.DVProfile = detectHDR(&s)
				if bd := videoBitDepth(&s); bd > 0 {
					result.VideoBitDepth = &bd
				}
				result.VideoProfile, result.VideoLevel = videoProfileLevel(&s)
			}

		case "audio":
			lang := s.Tags["language"]
			title := s.Tags["title"]
			stream := map[string]any{
				"index":          s.Index,
				"codec":          s.CodecName,
				"channels":       s.Channels,
				"channel_layout": s.ChannelLayout,
				"sample_rate":    parseIntSafe(s.SampleRate),
				"bit_depth":      streamBitDepth(&s),
				"language":       lang,
				"title":          title,
			}
			// The codec profile is what tells "DTS-HD MA" from plain DTS and
			// "TrueHD + Atmos" / "E-AC-3 + Atmos" (JOC) from the bare codec,
			// for the client's track label. Additive: older rows lack it.
			if p := audioProfile(s.Profile); p != "" {
				stream["profile"] = p
			}
			audioStreams = append(audioStreams, stream)
			if result.AudioCodec == nil {
				result.AudioCodec = &s.CodecName
				// First-audio-stream characteristics populate the top-level
				// audiophile fields. For music files these are the definitive
				// values; for video files they describe the primary audio
				// track, which is what a client-side quality badge reflects.
				if sr := parseIntSafe(s.SampleRate); sr > 0 {
					result.SampleRate = &sr
				}
				if bd := streamBitDepth(&s); bd > 0 {
					result.BitDepth = &bd
				}
				if s.ChannelLayout != "" {
					layout := s.ChannelLayout
					result.ChannelLayout = &layout
				} else if s.Channels > 0 {
					layout := channelLayoutFromCount(s.Channels)
					result.ChannelLayout = &layout
				}
			}

		case "subtitle":
			lang := s.Tags["language"]
			title := s.Tags["title"]
			forced := s.Disposition["forced"] == 1
			// hearing_impaired is ffprobe's SDH disposition. External
			// subtitles already carry an sdh flag (from OpenSubtitles); this
			// brings embedded streams to parity so clients can label/filter
			// SDH tracks consistently regardless of source.
			sdh := s.Disposition["hearing_impaired"] == 1
			// The file's own default track: a player with no language
			// preference shows it (ExoPlayer does, from the same flag), so
			// an anime release whose dialogue track is marked default opens
			// with subtitles on every client, not just the Android ones.
			def := s.Disposition["default"] == 1
			subtitleStreams = append(subtitleStreams, map[string]any{
				"index":    s.Index,
				"codec":    s.CodecName,
				"language": lang,
				"title":    title,
				"forced":   forced,
				"sdh":      sdh,
				"default":  def,
			})
		}
	}

	// Marshal JSONB columns.
	if len(audioStreams) > 0 {
		b, _ := json.Marshal(audioStreams)
		result.AudioStreams = b
	}
	if len(subtitleStreams) > 0 {
		b, _ := json.Marshal(subtitleStreams)
		result.SubtitleStreams = b
	}

	// Chapters.
	if len(probe.Chapters) > 0 {
		var chapters []map[string]any
		for _, c := range probe.Chapters {
			title := c.Tags["title"]
			startMS := parseTimeToMS(c.StartTime)
			endMS := parseTimeToMS(c.EndTime)
			chapters = append(chapters, map[string]any{
				"title":    title,
				"start_ms": startMS,
				"end_ms":   endMS,
			})
		}
		b, _ := json.Marshal(chapters)
		result.Chapters = b
	}

	return result, nil
}

// detectHDR returns the dynamic range a player has to handle — "hdr10",
// "hlg", "dolby_vision", or nil for SDR — and the Dolby Vision profile when
// the stream carries a Dolby Vision configuration record.
//
// A Dolby Vision file reads as its base layer whenever there is one a player
// without Dolby Vision can show: profiles 7 and 8.1 carry HDR10, 8.4 HLG, 9
// SDR. Only a stream with no compatible base (profile 5, whose IPT colour
// turns green and purple under an HDR10 tonemap) is "dolby_vision", which
// clients refuse. The base layer is judged from the stream's own signalling,
// not from the record: some files carry a profile 8 record over plain BT.709
// video with no Dolby Vision data in it, and those are SDR.
func detectHDR(s *ffprobeStream) (hdr *string, dvProfile *int) {
	var dv *ffprobeSideData
	contentLight := false
	for i := range s.SideDataList {
		switch s.SideDataList[i].SideDataType {
		case "DOVI configuration record":
			dv = &s.SideDataList[i]
		case "Content light level metadata":
			contentLight = true
		}
	}

	base := ""
	switch s.ColorTransfer {
	case "smpte2084":
		base = "hdr10"
	case "arib-std-b67":
		base = "hlg"
	default:
		if contentLight {
			base = "hdr10"
		}
	}

	if dv != nil {
		if dv.DVProfile != nil {
			p := *dv.DVProfile
			dvProfile = &p
		}
		noCompatibleBase := (dv.DVBLCompatID != nil && *dv.DVBLCompatID == 0) ||
			(dv.DVProfile != nil && *dv.DVProfile == 5) ||
			// A record without a compatibility id over video that signals
			// nothing: nothing to fall back to, as before.
			(dv.DVBLCompatID == nil && base == "")
		if noCompatibleBase {
			t := "dolby_vision"
			return &t, dvProfile
		}
	}
	if base == "" {
		return nil, dvProfile
	}
	return &base, dvProfile
}

// maxFrameRate is about the most that media_files.frame_rate can hold (numeric(6,3)),
// and more than a phone's slow motion has (960). A file with more couldn't be stored.
const maxFrameRate = 999

// streamFrameRate is a video stream's frame rate, or 0 if it isn't known.
//
// r_frame_rate is ffprobe's guess at one that every frame's time fits. If these are
// uneven, as in a video from a phone or of a screen, it is the clock that they are
// counted in, often 90000 or 1000 a second. Then the average says how many frames there
// are.
func streamFrameRate(s *ffprobeStream) float64 {
	for _, rate := range []string{s.RFrameRate, s.AvgFrameRate} {
		if fps := parseFrameRate(rate); fps > 0 && fps <= maxFrameRate {
			return fps
		}
	}
	return 0
}

func parseFrameRate(s string) float64 {
	// ffprobe returns "24000/1001" format.
	var num, den int
	if n, _ := fmt.Sscanf(s, "%d/%d", &num, &den); n == 2 && den > 0 {
		return float64(num) / float64(den)
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// Bounds on a probed duration. The container's duration header is whatever
// the file says: a 5 s MKV whose Segment Duration claims 1e8 s probes as
// 1e8 s, and the ABR playlist, the VOD remux plan and trickplay all size
// their work from media_files.duration_ms.
const (
	// maxPlausibleDurationSec caps every probed duration at a week. The
	// longest real single files (multi-day audiobooks, long DVR captures)
	// are far shorter.
	maxPlausibleDurationSec = 7 * 24 * 60 * 60
	// minPlausibleBitrate (bit/s) ties a duration to the bytes behind it:
	// N seconds of anything real take at least N*minPlausibleBitrate/8
	// bytes. Speech codecs bottom out around 6 kbit/s, so 1 kbit/s is far
	// below any real file and only clamps forged headers.
	minPlausibleBitrate = 1000
)

// plausibleDurationSec returns the probed duration in seconds, clamped to
// what the file can back, or 0 when there is none:
//
//  1. When every audio/video stream reports its own duration (a stream
//     duration, or the DURATION statistics tag Matroska muxers write) and the
//     container claims more than twice the longest of them, and over five
//     minutes more, the streams win. Real files agree to within a frame or
//     two, so this only catches a forged container header.
//  2. A duration that would leave the file under minPlausibleBitrate is
//     capped at what its size allows (skipped when the size is unknown).
//  3. Nothing exceeds maxPlausibleDurationSec.
//
// Packet timestamps are no better evidence than headers (a forged file can
// put its last packet at any time), so the file's size is the bound a forger
// can't fake without paying for it in bytes.
func plausibleDurationSec(probe *ffprobeOutput) float64 {
	dur, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || !(dur > 0) || math.IsInf(dur, 0) {
		return 0
	}
	if longest := longestStreamDurationSec(probe.Streams); longest > 0 && dur > 2*longest && dur-longest > 300 {
		dur = longest
	}
	if size, err := strconv.ParseInt(probe.Format.Size, 10, 64); err == nil && size > 0 {
		if bySize := float64(size) * 8 / minPlausibleBitrate; dur > bySize {
			dur = bySize
		}
	}
	return math.Min(dur, maxPlausibleDurationSec)
}

// longestStreamDurationSec is the longest audio/video stream's own duration,
// or 0 when any of those streams doesn't report one (the stream that doesn't
// could be the long one). Cover art (attached_pic) doesn't count.
func longestStreamDurationSec(streams []ffprobeStream) float64 {
	longest := 0.0
	for i := range streams {
		s := &streams[i]
		if (s.CodecType != "video" && s.CodecType != "audio") || s.Disposition["attached_pic"] == 1 {
			continue
		}
		d := streamDurationSec(s)
		if d <= 0 {
			return 0
		}
		longest = math.Max(longest, d)
	}
	return longest
}

// streamDurationSec reads a stream's duration: ffprobe's own field, else the
// Matroska statistics tag ("DURATION" or "DURATION-<lang>", HH:MM:SS.fffffffff).
func streamDurationSec(s *ffprobeStream) float64 {
	if d, err := strconv.ParseFloat(s.Duration, 64); err == nil && d > 0 && !math.IsInf(d, 0) {
		return d
	}
	for k, v := range s.Tags {
		if u := strings.ToUpper(k); u != "DURATION" && !strings.HasPrefix(u, "DURATION-") {
			continue
		}
		var h, m int
		var sec float64
		if n, _ := fmt.Sscanf(v, "%d:%d:%f", &h, &m, &sec); n == 3 && h >= 0 && m >= 0 && sec >= 0 {
			if d := float64(h)*3600 + float64(m)*60 + sec; d > 0 && !math.IsInf(d, 0) {
				return d
			}
		}
	}
	return 0
}

func parseTimeToMS(s string) int64 {
	f, _ := strconv.ParseFloat(s, 64)
	return int64(f * 1000)
}

func parseIntSafe(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// streamBitDepth prefers bits_per_raw_sample (the source format's true depth,
// e.g. 24 for a 24-bit FLAC) and falls back to bits_per_sample (the decoded
// bits, which equals raw depth for most codecs but not all). Returns 0 when
// ffprobe exposes neither — common for lossy formats where "bit depth" is
// not a meaningful concept.
// audioProfile is ffprobe's profile name for an audio stream, or "" when it
// has none to give ("unknown" is ffprobe's word for none).
func audioProfile(p string) string {
	p = strings.TrimSpace(p)
	if strings.EqualFold(p, "unknown") {
		return ""
	}
	return p
}

func streamBitDepth(s *ffprobeStream) int {
	if s.BitsPerRawSample != "" {
		if n, err := strconv.Atoi(s.BitsPerRawSample); err == nil && n > 0 {
			return n
		}
	}
	if s.BitsPerSample > 0 {
		return s.BitsPerSample
	}
	return 0
}

// videoBitDepth derives a video stream's bit depth from its pix_fmt — the
// reliable signal (yuv420p10le → 10, p010le → 10, yuv444p12le → 12). Falls
// back to bits_per_raw_sample, then defaults to 8 for a recognized 8-bit
// pix_fmt (yuv420p, nv12, …). Returns 0 only when ffprobe exposes neither,
// so the column stays NULL and clients treat it as 8-bit. Distinct from
// streamBitDepth, which reads audio depth.
func videoBitDepth(s *ffprobeStream) int {
	pf := strings.ToLower(s.PixFmt)
	switch {
	case strings.Contains(pf, "p016") || strings.Contains(pf, "16le") || strings.Contains(pf, "16be"):
		return 16
	case strings.Contains(pf, "p012") || strings.Contains(pf, "p12") || strings.Contains(pf, "12le") || strings.Contains(pf, "12be"):
		return 12
	case strings.Contains(pf, "p010") || strings.Contains(pf, "p10") || strings.Contains(pf, "10le") || strings.Contains(pf, "10be"):
		return 10
	}
	if s.BitsPerRawSample != "" {
		if n, err := strconv.Atoi(s.BitsPerRawSample); err == nil && n > 0 {
			return n
		}
	}
	if pf != "" {
		return 8 // recognized 8-bit pix_fmt (yuv420p, nv12, yuvj420p, …)
	}
	return 0
}

// channelLayoutFromCount is the fallback when ffprobe reports channels but no
// channel_layout string (happens for some codecs and containers). Maps the
// common counts to their canonical layout names; anything exotic returns the
// count as a string ("9 channels") so the caller has *something* to display.
func channelLayoutFromCount(n int) string {
	switch n {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 3:
		return "2.1"
	case 4:
		return "quad"
	case 6:
		return "5.1"
	case 8:
		return "7.1"
	}
	return strconv.Itoa(n) + " channels"
}

// IsMP4Container reports whether faststart analysis applies to path's container
// (the ISOBMFF family). Callers gate on this before opening so non-MP4 inputs
// aren't read needlessly.
func IsMP4Container(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".mov", ".m4v", ".m4a":
		return true
	}
	return false
}

// IsFaststart reports whether an MP4/MOV file has its moov atom before mdat
// (i.e. is "faststart"). Non-faststart files require the browser to fetch the
// end of the file before playback can begin, causing silence and buffering.
// Returns true for any file format that isn't MP4/MOV (no concern there). Thin
// wrapper over IsFaststartReader for callers that have a local path.
func IsFaststart(path string) bool {
	if !IsMP4Container(path) {
		return true // not an ISOBMFF container — not applicable
	}
	f, err := os.Open(path)
	if err != nil {
		return true // assume ok if we can't read
	}
	defer f.Close()
	return IsFaststartReader(f)
}

// IsFaststartReader walks the top-level atoms of an already-open ISOBMFF file
// (media-store readable), returning whether moov precedes mdat. Assumes the
// caller has gated on IsMP4Container. Returns true (assume ok) on any read
// trouble.
func IsFaststartReader(f io.ReadSeeker) bool {
	// Walk the top-level atoms looking for moov before mdat.
	buf := make([]byte, 8)
	for {
		if _, err := io.ReadFull(f, buf); err != nil {
			break
		}
		size := int64(buf[0])<<24 | int64(buf[1])<<16 | int64(buf[2])<<8 | int64(buf[3])
		atom := string(buf[4:8])
		if atom == "moov" {
			return true // moov before mdat → faststart
		}
		if atom == "mdat" {
			return false // mdat before moov → not faststart
		}
		// Skip past this atom's body. size includes the 8-byte header.
		// size == 0 means "extends to EOF"; size == 1 means 64-bit extended size.
		// Both are rare in practice; treat as non-faststart to be safe.
		if size == 0 || size == 1 {
			return false
		}
		body := size - 8
		if body > 0 {
			if _, err := f.Seek(body, io.SeekCurrent); err != nil {
				break
			}
		}
	}
	return true // couldn't determine — assume ok
}

// ProbeImage extracts dimensions from a local image file. Thin wrapper over
// ProbeImageReader for callers that have a path.
func ProbeImage(path string) *ProbeResult {
	f, err := os.Open(path)
	if err != nil {
		return &ProbeResult{}
	}
	defer f.Close()
	return ProbeImageReader(f, path)
}

// ProbeImageReader extracts dimensions from an already-open image using Go's
// image package, so the source can be read through the media store. ext (e.g.
// the file path or name) supplies the container label. Returns a minimal
// ProbeResult with resolution only (no duration, codecs, etc.).
func ProbeImageReader(r io.Reader, name string) *ProbeResult {
	cfg, _, err := image.DecodeConfig(r)
	if err != nil {
		return &ProbeResult{}
	}
	w, h := cfg.Width, cfg.Height
	container := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	return &ProbeResult{
		Container:   &container,
		ResolutionW: &w,
		ResolutionH: &h,
	}
}

// videoProfileLevel returns a video stream's profile name and raw level as
// ffprobe reports them, each nil when unknown: ffprobe says "unknown" (or
// nothing) for a profile it can't name and -99 for an unknown level. MJPEG
// and other codecs without levels report 0 or below, which is dropped too.
func videoProfileLevel(s *ffprobeStream) (*string, *int) {
	var profile *string
	if p := strings.TrimSpace(s.Profile); p != "" && !strings.EqualFold(p, "unknown") {
		profile = &p
	}
	var level *int
	if s.Level != nil && *s.Level > 0 {
		l := *s.Level
		level = &l
	}
	return profile, level
}
