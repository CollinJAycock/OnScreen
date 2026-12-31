package v1

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/scanner"
	"github.com/onscreen/onscreen/internal/subtitles/ocr"
	"github.com/onscreen/onscreen/internal/transcode"
	"github.com/onscreen/onscreen/internal/valkey"
)

// workerClient is shared across all segment/playlist proxy requests to the
// worker's local segment HTTP server. Connection pooling avoids per-request
// TCP handshakes on the internal network.
var workerClient = &http.Client{
	Timeout: 30 * time.Second,
	Transport: &http.Transport{
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	},
}

// NativeTranscodeMediaService defines the media operations needed by the native transcode handler.
type NativeTranscodeMediaService interface {
	GetItem(ctx context.Context, id uuid.UUID) (*media.Item, error)
	GetFile(ctx context.Context, id uuid.UUID) (*media.File, error)
	GetFiles(ctx context.Context, itemID uuid.UUID) ([]media.File, error)
}

// SessionKiller can kill an in-progress FFmpeg process for a session.
type SessionKiller interface {
	KillSession(sessionID string)
}

// StreamCaps holds a user's admin-set streaming ceilings. Zero means "no cap"
// (fall back to the server-wide default).
type StreamCaps struct {
	ConcurrentStreams int
	BitrateKbps       int
	// RemoteBitrateKbps is the user's internet-only bitrate cap (migration
	// 00046): applied, with the server's internet limit, only when the client
	// is outside the home network. See effectiveStreamCap.
	RemoteBitrateKbps int
	// Quality is the user's own playback-quality choice. Read with the caps
	// (one query) but applied differently: see QualityProfile.
	Quality QualityProfile
}

// UserStreamCapsReader reads a user's admin-set streaming caps. Optional on the
// handler (WithUserCaps); nil = no per-user caps, so the server-wide defaults
// apply. Read at transcode-start (not from the token) so an admin change takes
// effect on the user's next stream.
type UserStreamCapsReader interface {
	GetStreamCaps(ctx context.Context, userID uuid.UUID) (StreamCaps, error)
}

// NativeTranscodeHandler handles HLS transcoding for the native web player.
type NativeTranscodeHandler struct {
	sessions   *transcode.SessionStore
	segToken   *transcode.SegmentTokenManager
	media      NativeTranscodeMediaService
	access     LibraryAccessChecker
	watchLimit ItemWatchLimit        // optional; when set, Start blocks playback that's outside allowed hours / past the daily cap
	converts   func(media.File) bool // optional; see WithConverts
	elsewhere  Elsewhere             // optional; see WithElsewhere
	// accruer charges watch-limit usage from segment fetches. Live HLS has no
	// progress beacon it can rely on — a client can simply not send one — so
	// the segment fetch itself is the accounting signal, exactly as it is the
	// liveness signal for TouchActivity.
	accruer  *usageAccruer
	audit    *audit.Logger
	cfg      *config.Config
	logger   *slog.Logger
	killer   SessionKiller        // optional — set for embedded worker deployments
	userCaps UserStreamCapsReader // optional — per-user admin concurrent/bitrate caps
	// streamLimit counts direct plays toward an admin-set concurrent-stream
	// limit. Optional — nil = only transcode sessions count.
	streamLimit *StreamLimit
	// remotePolicy is the server-wide internet streaming limit + extra home
	// networks (Settings ▸ Transcode). Optional — nil = no internet limit.
	remotePolicy RemoteStreamPolicyReader
	// decisions remembers each created session's decision so the item's
	// progress reports are attributed after the session is gone. Optional.
	decisions *PlayDecisionRecorder
	// stops refuses Start for a (user, item, client) an admin just stopped
	// (WithPlaybackStops). Optional; nil blocks nothing.
	stops *PlaybackStopGuard
	// tokens mints the per-file stream token embedded in a job's SourceURL
	// so a remote worker without shared storage can pull the source over
	// HTTP. Optional — when nil, jobs carry no SourceURL and workers must
	// reach the file on a local/shared path.
	tokens *auth.TokenMaker
	// store is the media-byte backend. Optional — when nil, mediaStore()
	// defaults to mediastore.Local, whose SignedURL returns "" (can't offload),
	// so buildSourceURL falls through to the LAN stream-token URL exactly as
	// before. An object-storage backend returns a presigned bucket/CDN URL the
	// worker reads source from directly, off the app tier (HA roadmap §3).
	store mediastore.Store

	// refVerdicts remembers refuseReferenceContainer's sniff of an
	// object-storage source per file and object version (see
	// sniffObjectReference).
	refVerdicts referenceVerdicts

	// verifySource is the pre-flight source-readability check called from
	// Start before the session is dispatched. Defaults to
	// scanner.VerifySource; tests inject a no-op so they can exercise the
	// session/dispatch path without a real on-disk file.
	verifySource func(ctx context.Context, path string) (scanner.SourceStatus, error)

	// probe overrides scanner.ProbeFile for lazyReprobe. Tests inject canned
	// results; nil uses the real ffprobe.
	probe func(ctx context.Context, path string) (*scanner.ProbeResult, error)

	// staticEnabled + staticRoot serve pre-encoded ("static") ABR ladders from
	// the media store when one exists, instead of starting a live session
	// (HA roadmap §5). staticRoot is the key prefix (STATIC_ABR_ROOT) and must
	// match the encoder's. Off unless WithStaticABR is called.
	staticEnabled bool
	staticRoot    string

	// optimized lets the play decision hand an optimized=1 client a pre-made
	// optimized version instead of a transcode (optimize.go). Optional.
	optimized OptimizedLister

	// subOffsets and extSubs give a subtitle burn-in its timing offset: the
	// stream's admin offset, else the offset set on its OCR'd text version.
	// Optional; without them a burn-in runs unshifted.
	subOffsets SubtitleStreamOffsetReader
	extSubs    ExternalSubLister

	// abrLock makes ABR rung-child create/restart exclusive across API
	// instances (WithABRLock). Optional; nil = in-process lock only.
	abrLock *valkey.Client
}

// NewNativeTranscodeHandler creates a NativeTranscodeHandler.
func NewNativeTranscodeHandler(
	sessions *transcode.SessionStore,
	segToken *transcode.SegmentTokenManager,
	media NativeTranscodeMediaService,
	cfg *config.Config,
	logger *slog.Logger,
) *NativeTranscodeHandler {
	return &NativeTranscodeHandler{
		sessions: sessions,
		segToken: segToken,
		media:    media,
		cfg:      cfg,
		logger:   logger,
	}
}

// WithBurnInOffsets lets a subtitle burn-in apply the stream's timing offset
// (see burnInOffsetMS).
func (h *NativeTranscodeHandler) WithBurnInOffsets(offsets SubtitleStreamOffsetReader, subs ExternalSubLister) *NativeTranscodeHandler {
	h.subOffsets = offsets
	h.extSubs = subs
	return h
}

// WithLibraryAccess attaches per-library ACL enforcement to Start.
func (h *NativeTranscodeHandler) WithLibraryAccess(a LibraryAccessChecker) *NativeTranscodeHandler {
	h.access = a
	return h
}

// LibraryAccessWired reports whether the library-ACL checker is wired.
// A nil checker fails OPEN (serves every library), so api.Handlers.
// ValidateLibraryAccess asserts this at startup and refuses to boot
// without it.
func (h *NativeTranscodeHandler) LibraryAccessWired() bool { return h.access != nil }

// WithConverts has a stream refused, or converted by the server that the title comes from
// (WithElsewhere), when this server can't convert the picture of its
// file fast enough.
func (h *NativeTranscodeHandler) WithConverts(fast func(media.File) bool) *NativeTranscodeHandler {
	h.converts = fast
	return h
}

// WithUserCaps attaches the per-user streaming-cap reader. When nil, Start uses
// only the server-wide concurrent + bitrate limits.
func (h *NativeTranscodeHandler) WithUserCaps(c UserStreamCapsReader) *NativeTranscodeHandler {
	h.userCaps = c
	return h
}

// WithStreamLimit attaches the concurrent-stream limit that counts direct
// plays as well as transcode sessions (see StreamLimit).
func (h *NativeTranscodeHandler) WithStreamLimit(l *StreamLimit) *NativeTranscodeHandler {
	h.streamLimit = l
	return h
}

// WithRemotePolicy attaches the internet streaming limit reader used by the
// play decision and Start to hold remote clients to a lower bitrate.
func (h *NativeTranscodeHandler) WithRemotePolicy(p RemoteStreamPolicyReader) *NativeTranscodeHandler {
	h.remotePolicy = p
	return h
}

// WithAudit attaches the audit logger so transcode session creation is recorded.
func (h *NativeTranscodeHandler) WithAudit(a *audit.Logger) *NativeTranscodeHandler {
	h.audit = a
	return h
}

// WithWatchLimit attaches the parental watch-limit store so Start refuses to
// spin up a session when the user is outside their allowed hours or past their
// daily cap. nil = no enforcement.
// Memo-wrapped for the same reason as ItemHandler.WithWatchLimit: the static-ABR
// gate now runs on rung playlists and segments, which are hot.
func (h *NativeTranscodeHandler) WithWatchLimit(wl ItemWatchLimit) *NativeTranscodeHandler {
	h.watchLimit = newWatchLimitMemo(wl)
	// Accrue against the UNMEMOISED store: the memo exists to make the
	// read-side gate cheap on hot routes, but writes must not be deduped or
	// the daily counter would under-count.
	h.accruer = newUsageAccruer(wl)
	return h
}

// SetSessionKiller wires the embedded worker so Stop can kill FFmpeg immediately.
func (h *NativeTranscodeHandler) SetSessionKiller(k SessionKiller) {
	h.killer = k
}

// WithStreamTokenMaker wires the token maker used to mint a job's HTTP
// source URL (a stream token bound to the source file). Without it, jobs
// carry no SourceURL and remote workers must reach the file on a shared
// path. Returns the handler for chaining.
func (h *NativeTranscodeHandler) WithStreamTokenMaker(m *auth.TokenMaker) *NativeTranscodeHandler {
	h.tokens = m
	return h
}

// WithMediaStore attaches the media-byte backend buildSourceURL consults to
// offload source reads to object storage / a CDN. When nil, mediaStore() falls
// back to mediastore.Local (returns "" from SignedURL), so single-node and
// shared-storage deployments behave exactly as before — opt-in and non-breaking.
func (h *NativeTranscodeHandler) WithMediaStore(s mediastore.Store) *NativeTranscodeHandler {
	h.store = s
	return h
}

// mediaStore returns the configured backend, defaulting to local-filesystem
// serving when none is wired.
func (h *NativeTranscodeHandler) mediaStore() mediastore.Store {
	if h.store == nil {
		return mediastore.Local{}
	}
	return h.store
}

// WithStaticABR enables serving pre-encoded ABR ladders from the media store.
// root is the static key prefix (STATIC_ABR_ROOT), matching the encoder's. When
// unset, the handler always serves live ABR. Returns the handler for chaining.
func (h *NativeTranscodeHandler) WithStaticABR(root string) *NativeTranscodeHandler {
	h.staticEnabled = true
	h.staticRoot = root
	return h
}

// WithVerifySource overrides the pre-flight source-readability check called
// from Start. Tests use this to skip the real ffprobe (their file paths
// don't exist on disk); production wiring leaves it nil and the handler
// uses scanner.VerifySource.
func (h *NativeTranscodeHandler) WithVerifySource(fn func(ctx context.Context, path string) (scanner.SourceStatus, error)) *NativeTranscodeHandler {
	h.verifySource = fn
	return h
}

// buildSourceURL returns an HTTP URL a worker can read the source from
// when it can't reach the file on its own filesystem: this server's
// /media/stream/{file_id} with a 24 h stream token bound to that file.
// One token per playback session — startABR builds it once on the parent
// and every rung child reuses it (all rungs read the same source file).
// Returns "" when no token maker is wired or no LAN IP is detectable, in
// which case the worker falls back to the local FilePath.
//
// srcKey is the media store key for the source (today the absolute FilePath).
// When the store can offload (object storage / CDN), its presigned URL is
// preferred over the LAN stream-token URL — the worker then reads source
// straight from the bucket/CDN, off the app tier. The Local backend returns ""
// (can't offload), so single-node and shared-storage deployments fall through to
// the existing LAN-token path unchanged.
func (h *NativeTranscodeHandler) buildSourceURL(ctx context.Context, claims *auth.Claims, fileID uuid.UUID, srcKey string) string {
	if signed, err := h.mediaStore().SignedURL(ctx, srcKey, auth.StreamTokenTTL); err == nil && signed != "" {
		return signed
	}

	if h.tokens == nil || claims == nil {
		return ""
	}
	lan := detectLANIP()
	if lan == "" {
		return ""
	}
	tok, err := h.tokens.IssueStreamToken(*claims, fileID)
	if err != nil {
		h.logger.Warn("build source url: issue stream token", "err", err)
		return ""
	}
	port := "7070"
	if _, p, err := net.SplitHostPort(h.cfg.ListenAddr); err == nil && p != "" {
		port = p
	}
	return fmt.Sprintf("http://%s:%s/media/stream/%s?token=%s",
		lan, port, fileID, url.QueryEscape(tok))
}

type transcodeStartRequest struct {
	FileID           *string `json:"file_id,omitempty"`
	Height           int     `json:"height"`             // 0 = no constraint (use source height)
	PositionMS       int64   `json:"position_ms"`        // start offset in ms
	VideoCopy        bool    `json:"video_copy"`         // true = copy video stream, only transcode audio
	AudioStreamIndex *int    `json:"audio_stream_index"` // nil = default (first) audio stream
	// SupportsHEVC/SupportsAV1 are TRI-STATE: absent (nil) defers to the
	// X-Client-Capabilities header; an explicit value overrides the header in
	// BOTH directions. Explicit false matters — it's how a client reports a
	// codec its own capability probe claimed but a real decode disproved
	// (Windows Chrome answers isTypeSupported=true for HEVC without the HEVC
	// Video Extensions installed, then rejects the append). See clientCaps.
	SupportsHEVC *bool `json:"supports_hevc"` // client can decode HEVC (H.265) output
	SupportsAV1  *bool `json:"supports_av1"`  // client can decode AV1 output — used to auto-prefer AV1 re-encode for AV1 source files
	// SegmentContainer "ts" asks for MPEG-TS segments where the server would
	// otherwise package HEVC as fMP4. Samsung's AVPlay plays HEVC in TS but not
	// the fMP4 HLS ffmpeg writes. Absent (or anything else) keeps today's
	// behaviour. AV1 output is fMP4 regardless (MPEG-TS has no AV1 type).
	SegmentContainer string `json:"segment_container,omitempty"`
	// AudioRate speeds an audio-only source up (or down) on the server,
	// pitch kept, for players that ignore playbackRate (Samsung's webview):
	// an audiobook at 1.5x. Clamped to 0.5-3; ignored for a video source.
	// The stream's clock then runs at content / rate (the client scales it).
	AudioRate *float64 `json:"audio_rate,omitempty"`
	// NightMode evens a video's sound out for late viewing: loud scenes
	// quieter, speech louder (transcode.NightModeFilter). The sound becomes
	// stereo AAC, so nothing is passed through to a receiver; the picture is
	// still copied when video_copy asks and the format allows. Read by
	// playback-decision too, which then never answers directPlay.
	NightMode bool `json:"night_mode,omitempty"`
	// PlaybackRate is the speed the player will run this stream at, sent when
	// it is above 1: the server converts that much faster to stay ahead. The
	// media itself is unchanged. Held to transcode.MaxPlaybackRate; the
	// response says what the session was paced for.
	PlaybackRate *float64 `json:"playback_rate,omitempty"`
	// BurnSubtitleStreamIndex paints an image subtitle stream (PGS, VobSub,
	// DVB, XSUB) into the picture: the ABSOLUTE stream index, the number item
	// details give as subtitle_streams[].index. nil = no burn-in. A burn-in is
	// always a full video re-encode (video_copy is ignored) on a single
	// rendition, never the ABR ladder or a pre-encoded one.
	BurnSubtitleStreamIndex *int `json:"burn_subtitle_stream_index"`
}

// clientCaps resolves the effective client playback capabilities for a transcode
// request. The source of truth is the X-Client-Capabilities header (parsed into a
// transcode.ClientCapabilities — codecs, channels, resolution, bit-depth); the
// per-request booleans (supports_hevc/av1) are tri-state
// refinements: absent defers to the header (so header-only clients and clients
// that haven't migrated off the booleans both keep today's behavior), present
// wins in both directions. See docs/capability-profiles.md.
func clientCaps(r *http.Request, body transcodeStartRequest) (caps transcode.ClientCapabilities, hasProfile bool) {
	raw := r.Header.Get("X-Client-Capabilities")
	caps = transcode.ParseCapabilities(raw)
	// An explicit body boolean overrides the header — INCLUDING downgrades.
	// The header is memoized from the client's capability probe, and probes
	// lie: Windows Chrome enumerates a platform HEVC decoder and reports
	// isTypeSupported=true with the HEVC Video Extensions missing, then MSE
	// rejects the actual append. When the player proves a codec undecodable it
	// re-requests with supports_hevc=false — under the old OR-in ("never
	// downgrade a header claim") that demotion was discarded, preferHEVC stayed
	// on, and the fallback transcode came back as the very codec that had just
	// failed. Absent (nil) still means "header stands", so no-opinion clients
	// lose nothing.
	if body.SupportsHEVC != nil {
		caps.SupportsHEVC = *body.SupportsHEVC
	}
	if body.SupportsAV1 != nil {
		caps.SupportsAV1 = *body.SupportsAV1
	}
	return caps, raw != ""
}

type transcodeStartResponse struct {
	SessionID   string `json:"session_id"`
	PlaylistURL string `json:"playlist_url"`
	Token       string `json:"token"`
	// StartOffsetSec is the content position the stream content begins
	// at (keyframe-aligned). May be earlier than the requested
	// position_ms when video is being stream-copied — input-side -ss
	// snaps back to the previous keyframe. The client uses this for
	// its scrubber-time mapping so the UI matches what's on screen
	// instead of advertising an exact resume that the codec can't
	// honor.
	StartOffsetSec float64 `json:"start_offset_sec"`
	// Seg0AudioGapSec is how far into the stream (in seconds) the
	// player should seek on startup to skip silent video at the head
	// of segment 0. With AC3 → AAC re-encode after a mid-stream -ss,
	// the AAC encoder's first valid frame lands a few seconds after
	// video's first packet — starting playback at this offset gets
	// A/V synced from the first audible frame instead of showing
	// silent video while the audio pipeline warms up. Zero when no
	// gap was measurable (seg 0 still being written, probe failed,
	// or gap below the resolution threshold).
	Seg0AudioGapSec float64 `json:"seg0_audio_gap_sec"`
	// AudioRate is the speed the server applied to an audio-only session
	// (request audio_rate), 0 when none: a client that asked for one and
	// gets 0 back is on a server without it, and plays at 1x.
	AudioRate float64 `json:"audio_rate,omitempty"`
	// NightMode says the session's sound is filtered (request night_mode).
	// Absent when it isn't: no sound to filter, or no worker that can.
	NightMode bool `json:"night_mode,omitempty"`
	// PlaybackRate is the fastest speed this session stays ahead of (request
	// playback_rate); absent = normal speed only.
	PlaybackRate float64 `json:"playback_rate,omitempty"`
	// SegmentFormat is the container of the session's HLS segments: "ts"
	// (MPEG-TS .ts) or "fmp4" (.m4s with an EXT-X-MAP init segment). A player
	// that must be told up front rather than reading the playlist — a
	// Chromecast's Default Media Receiver needs hlsSegmentFormat /
	// hlsVideoSegmentFormat in the LOAD — reads it here. Exact for a remux
	// and for an ABR ladder. For a single-rendition re-encode that preferred
	// HEVC or AV1 it is the prediction: a worker without that encoder falls
	// back to H.264 in .ts, which the media playlist then shows (it is
	// authoritative once served). Absent on a pre-encoded (static) ladder,
	// whose master playlist names its codecs; read the playlist there.
	SegmentFormat string `json:"segment_format,omitempty"`
	// FullTimeline says the playlist is a complete VOD playlist over the
	// whole item (a VOD remux or an ABR ladder): every position is in it from
	// the start, so the player seeks anywhere natively instead of
	// re-issuing a session at a position its growing playlist hasn't
	// reached. Absent (false) on an EVENT session.
	FullTimeline bool `json:"full_timeline,omitempty"`
}

// segmentFormatOf names a VideoOutput's segment container the way the
// transcode-start response reports it (SegmentFormat).
func segmentFormatOf(v transcode.VideoOutput) string {
	if v.NeedsFMP4() {
		return "fmp4"
	}
	return "ts"
}

// Burn-in refusals. The first three are the caller's to fix (400); the last
// is the fleet's (503): every registered worker predates burn-in.
const (
	codeInvalidSubtitleStream = "INVALID_SUBTITLE_STREAM"
	codeSubtitleNotImage      = "SUBTITLE_NOT_IMAGE"
	codeBurnInUnsupported     = "BURN_IN_UNSUPPORTED"
	codeBurnInUnavailable     = "BURN_IN_UNAVAILABLE"
)

// burnInRefusal checks a burn_subtitle_stream_index against the file it would
// burn from. It returns the error code and the message's catalog key and
// placeholders to refuse with, or "" when the stream can be burned. parts is
// the stacked-movie part list (nil for a lone file): a concat of parts has no
// single stream numbering to point at.
func burnInRefusal(file *media.File, parts []media.File, streamIdx int) (code, key string, params i18n.Params) {
	var found *SubtitleStreamJSON
	for _, s := range parseJSONBSubtitleStreams(file.SubtitleStreams) {
		if s.Index == streamIdx {
			s := s
			found = &s
			break
		}
	}
	switch {
	case found == nil:
		return codeInvalidSubtitleStream, "error.burnIn.notSubtitleStream", i18n.Params{"index": strconv.Itoa(streamIdx)}
	case !ocr.IsImageBased(found.Codec):
		return codeSubtitleNotImage, "error.burnIn.textStream",
			i18n.Params{"index": strconv.Itoa(streamIdx), "codec": found.Codec}
	case parts != nil:
		return codeBurnInUnsupported, "error.burnIn.multiPart", nil
	}
	return "", "", nil
}

// burnInCanvas is the subtitle canvas a burn-in of stream streamIdx is drawn
// on (transcode.PGSBurnCanvas): set for a PGS track on a cropped video, 0, 0
// otherwise. VobSub and DVB carry their size in the stream, so ffmpeg knows
// it from the start.
func burnInCanvas(file *media.File, streamIdx int) (int, int) {
	if file.ResolutionW == nil || file.ResolutionH == nil {
		return 0, 0
	}
	for _, s := range parseJSONBSubtitleStreams(file.SubtitleStreams) {
		if s.Index != streamIdx {
			continue
		}
		switch strings.ToLower(s.Codec) {
		case "hdmv_pgs_subtitle", "pgssub":
			return transcode.PGSBurnCanvas(*file.ResolutionW, *file.ResolutionH)
		}
		return 0, 0
	}
	return 0, 0
}

// burnInOffsetMS is the timing correction a burn-in applies to an embedded
// stream: the stream's admin offset (subtitle_stream_offsets) when one is
// set, else the offset on the stream's OCR'd text version, which is where an
// admin who fixed the timing of an image track will have set it (the stream
// offset endpoint refuses image streams). 0 when neither exists or a lookup
// fails: the burn-in still plays, just unshifted.
func (h *NativeTranscodeHandler) burnInOffsetMS(ctx context.Context, fileID uuid.UUID, streamIdx int) int64 {
	if h.subOffsets != nil {
		off, err := h.subOffsets.GetSubtitleStreamOffset(ctx, gen.GetSubtitleStreamOffsetParams{
			FileID: fileID, StreamIndex: int32(streamIdx),
		})
		if err != nil {
			h.logger.WarnContext(ctx, "burn-in: subtitle stream offset", "file_id", fileID, "stream", streamIdx, "err", err)
		} else if off != 0 {
			return int64(off)
		}
	}
	if h.extSubs != nil {
		rows, err := h.extSubs.List(ctx, fileID)
		if err != nil {
			h.logger.WarnContext(ctx, "burn-in: list external subtitles", "file_id", fileID, "err", err)
			return 0
		}
		if row := ocrVersionOf(rows, streamIdx); row != nil {
			return int64(row.OffsetMs)
		}
	}
	return 0
}

// ocrVersionOf finds the OCR'd text version of embedded stream streamIdx among
// a file's external subtitles (source "ocr", source_id "stream_<index>").
func ocrVersionOf(rows []gen.ExternalSubtitle, streamIdx int) *gen.ExternalSubtitle {
	want := "stream_" + strconv.Itoa(streamIdx)
	for i := range rows {
		if rows[i].Source == "ocr" && rows[i].SourceID != nil && *rows[i].SourceID == want {
			return &rows[i]
		}
	}
	return nil
}

// Start handles POST /api/v1/items/{id}/transcode.
// Creates a transcode session and returns the HLS playlist URL with an auth token.
func (h *NativeTranscodeHandler) Start(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	itemID, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}

	claims := middleware.ClaimsFromContext(ctx)
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}

	var body transcodeStartRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}

	// Validate resolution: must be non-negative and within server caps.
	if body.Height < 0 {
		respond.BadRequest(w, r, "height must be non-negative")
		return
	}
	if body.Height > h.cfg.TranscodeMaxHeight {
		respond.BadRequest(w, r, fmt.Sprintf("height exceeds server maximum of %d", h.cfg.TranscodeMaxHeight))
		return
	}

	// Item, library ACL, rating ceiling, watch limit, admin stop and the
	// file, before spending any worker resources — the same gates, in the
	// same order, as the playback decision (resolvePlaybackTarget).
	target, ok := h.resolvePlaybackTarget(w, r, claims, itemID, body.FileID)
	if !ok {
		return
	}
	file, parts := target.file, target.parts
	// Where its picture is converted, if it has to be: nil is here.
	there := h.placeFor(ctx, file, parts)

	// Audio track selection. audio_stream_index counts AUDIO streams
	// (`-map 0:a:N`), so past the file's last one ffmpeg dies at "Stream map
	// matches no streams" before writing a playlist, and the client spins until
	// the playlist deadline. Refuse it here, before supersede kills the
	// session the viewer is still watching. Only a known stream list can be
	// judged: a row scanned before audio_streams existed keeps the old
	// behaviour, and an audio-less video drops the audio map (NoAudio) anyway.
	audioStreamIdx := -1 // -1 = default (let FFmpeg pick)
	if body.AudioStreamIndex != nil && *body.AudioStreamIndex >= 0 {
		audioStreamIdx = *body.AudioStreamIndex
		if n := transcode.SourceAudioStreamCount(file.AudioStreams); n > 0 && audioStreamIdx >= n {
			respond.BadRequest(w, r, fmt.Sprintf(
				"audio_stream_index %d is out of range: this file has %d audio tracks", audioStreamIdx, n))
			return
		}
	}

	// Subtitle burn-in: judged here, like the audio track, before supersede
	// below retires the session the viewer is watching, so a refused burn
	// leaves that stream playing. The fleet check is a 503 rather than a
	// silent no-burn: a worker that predates burn-in would drop the field and
	// play the title without the subtitles the viewer asked for.
	var burn *transcode.SubtitleBurn
	if body.BurnSubtitleStreamIndex != nil {
		idx := *body.BurnSubtitleStreamIndex
		if code, key, params := burnInRefusal(file, parts, idx); code != "" {
			respond.Fail(w, r, http.StatusBadRequest, code, key, params)
			return
		}
		if there != nil && h.ask(ctx, there) != nil {
			h.failPlace(w, r, file, there)
			return
		}
		if !h.hasFeature(ctx, there, transcode.WorkerFeatureBurnSubtitles) {
			respond.Fail(w, r, http.StatusServiceUnavailable, codeBurnInUnavailable, "error.burnIn.noWorker", nil)
			return
		}
		burn = &transcode.SubtitleBurn{StreamIndex: idx, OffsetMS: h.burnInOffsetMS(ctx, file.ID, idx)}
		burn.CanvasWidth, burn.CanvasHeight = burnInCanvas(file, idx)
		// Always a re-encode: there is no picture to paint on in a copy.
		body.VideoCopy = false
	}

	// The gates below run on every file the session will read: the one
	// file, or each part of a stacked movie. A damaged, swapped or missing
	// part 2 must refuse up-front just like a lone file would, not fail
	// mid-movie.
	verify := h.verifySource
	if verify == nil {
		verify = scanner.VerifySource
	}
	for _, src := range sessionSources(file, parts) {
		// Integrity gate: the opt-in deep-decode probe (integrity_probe task)
		// marked this file damaged — its bitstream fails software decode
		// mid-stream even though the header parses, so a transcode would only
		// produce the garbage/green output the worker's chroma check kills
		// anyway. Refuse up-front with a structured code, mirroring the
		// DecisionDamaged verdict the playback-decision endpoint returns, so a
		// decision-following client and one that skips the decision end at the
		// same clear message. Checked before VerifySource: this is a free DB
		// field read, and the probe's verdict subsumes the header-level check.
		if src.IntegrityStatus == media.IntegrityDamaged {
			h.logger.InfoContext(ctx, "transcode: refusing damaged file",
				"item_id", itemID, "file_id", src.ID)
			respond.Fail(w, r, http.StatusUnprocessableEntity, "FILE_DAMAGED", "error.playback.fileDamagedReplace", nil)
			return
		}

		// Playlist/reference-container gate — BEFORE anything runs ffprobe or
		// ffmpeg on the source. VerifySource below is an ffprobe, and ffprobe on
		// a file swapped in place for an #EXTM3U playlist opens it with the HLS
		// demuxer and follows the references inside it (file: has to stay
		// whitelisted for real media); the failed probe then also misreported
		// the file as SOURCE_UNREADABLE (422) instead of the documented 415.
		// Stored container name plus a 512-byte sniff: no ffprobe involved.
		if err := h.refuseReferenceContainer(ctx, src); err != nil {
			h.failSourceCheck(w, r, src, err)
			return
		}

		if mediastore.IsRemote(src.FilePath) {
			continue // the check above has just read some of it
		}

		// Pre-flight source verification — bounds the "spinner forever" case
		// where ffmpeg would otherwise hang trying to demux a corrupt or
		// missing file. Catches the bad input in ~1 s with a structured error
		// code the player surfaces as "This file can't be played" instead of
		// the playlist endpoint's 60 s deadline → infinite-retry spinner.
		// Cheap on healthy files (~200-500 ms; see scanner.VerifySource).
		if status, verr := verify(ctx, src.FilePath); status != scanner.SourceOK {
			switch status {
			case scanner.SourceMissing:
				h.logger.WarnContext(ctx, "transcode: source file missing",
					"file_id", src.ID, "path", src.FilePath, "err", verr)
				respond.Fail(w, r, http.StatusUnprocessableEntity, "SOURCE_MISSING", "error.playback.sourceMissing", nil)
				return
			case scanner.SourceUnreadable:
				if errors.Is(verr, scanner.ErrUnsafeContainer) {
					// Swapped for a playlist after the gate above ran;
					// VerifySource's own sniff refused it before ffprobe.
					h.logger.WarnContext(ctx, "transcode: refusing playlist/reference container",
						"file_id", src.ID, "path", src.FilePath)
					respond.Fail(w, r, http.StatusUnsupportedMediaType, "UNSUPPORTED_CONTAINER", "error.playback.unsupportedContainer", nil)
					return
				}
				h.logger.WarnContext(ctx, "transcode: source file unreadable",
					"file_id", src.ID, "path", src.FilePath, "err", verr)
				respond.Fail(w, r, http.StatusUnprocessableEntity, "SOURCE_UNREADABLE", "error.playback.sourceUnreadable", nil)
				return
			case scanner.SourceUnverified:
				// ffprobe ran out of time: no verdict, so start anyway. ffmpeg
				// opens the file itself, and a file that really is broken fails
				// there (the player shows its error) instead of a healthy but
				// slow-to-open one being called corrupt.
				h.logger.WarnContext(ctx, "transcode: source pre-flight timed out; starting anyway",
					"file_id", src.ID, "path", src.FilePath, "err", verr)
			case scanner.SourceOK:
				// Caught by the outer `!= SourceOK` guard already; the case
				// label keeps exhaustive lint happy.
			}
		}
	}

	// Last-writer-wins: if this user already has sessions running for this
	// item (typical when a phone takes over from a TV), kill them first so
	// we don't pile up GPU slots and orphan playlists.
	h.supersedeUserItem(ctx, claims.UserID, itemID)

	// Per-user concurrent-session cap. supersedeUserItem only kills
	// sessions for the SAME (user, item); a script that POSTs Start
	// repeatedly with different item IDs sails past it and accumulates
	// up to AuthLimit's 10/min × sessionTTL's 4 h = 2400 simultaneous
	// ffmpeg jobs per account. Each one pins a GPU slot and writes
	// segments to disk at real-time. Cap at 5 concurrent sessions per
	// user — 4 devices in a household plus a small slack — and reject
	// further Start requests with 429 until the user tears one down.
	// Per-user admin caps (concurrent streams + bitrate). Read from the DB so an
	// admin change applies on the next stream; zero / error = fall back to the
	// server-wide defaults (5 sessions, server bitrate ceiling).
	var streamCaps StreamCaps
	if h.userCaps != nil {
		streamCaps, _ = h.userCaps.GetStreamCaps(ctx, claims.UserID)
	}
	maxSessionsPerUser := 5
	if streamCaps.ConcurrentStreams > 0 {
		maxSessionsPerUser = streamCaps.ConcurrentStreams
		// An admin limit counts direct plays too: each one on another device
		// takes a slot, and the session cap below (including the atomic
		// re-count in CreateWithUserCap) gets what is left.
		direct := h.streamLimit.directStreams(ctx, streamRequest{
			user: claims.UserID, clientIP: canonicalIP(audit.ClientIP(r)), item: itemID,
		})
		if direct >= maxSessionsPerUser {
			h.logger.WarnContext(ctx, "per-user stream limit reached",
				"user_id", claims.UserID, "direct", direct, "cap", maxSessionsPerUser)
			refuseStreamLimit(w, r, direct, maxSessionsPerUser)
			return
		}
		maxSessionsPerUser -= direct
	}
	if active, err := h.sessions.CountByUser(ctx, claims.UserID); err == nil && active >= maxSessionsPerUser {
		h.logger.WarnContext(ctx, "per-user transcode session cap reached",
			"user_id", claims.UserID, "active", active, "cap", maxSessionsPerUser)
		respond.FailN(w, r, http.StatusTooManyRequests, "TOO_MANY_SESSIONS", "error.streamLimit.activeStreamsCap", active,
			i18n.Params{"cap": maxSessionsPerUser})
		return
	}

	// Lazy re-probe: scan-time probesize/analyzeduration limits or a
	// transient I/O blip during the initial scan can leave a file row
	// with nil VideoCodec / ResolutionW / ResolutionH / HDRType. Without
	// source dimensions and codec the planner can't pick HW decode or
	// emit the correct tonemap chain — the resulting transcode either
	// stalls (mis-sized canvas, no scale) or produces HDR-tagged SDR
	// pixels. Re-probe synchronously on the transcode-start path; cheap
	// for healthy files (probe completes in <500 ms) and only fires when
	// the row is actually missing data.
	if err := h.lazyReprobe(ctx, file); err != nil {
		h.failSourceCheck(w, r, file, err)
		return
	}

	// Dolby Vision gate. hdr_type is "dolby_vision" only for profile 5 (a file
	// with an HDR10 / HLG / SDR base layer reads as that base), whose pixels are
	// IPT: only its Dolby Vision metadata turns them into a picture. A client
	// that lists profile 5 (dovi=5 or dovi=1) gets it, kept as Dolby Vision on
	// a remux. Anyone else gets it tone-mapped to SDR by a worker that applies
	// the metadata (WorkerFeatureDVTonemap) — never a copy, which their decoder
	// would show green and purple, whatever the request asked for. With no
	// such worker it is refused with a clear error the client shows as "Dolby
	// Vision is not supported" (docs/dolby-vision.md). This mirrors the
	// transcode.Decide verdict the playback-decision endpoint returns, so a
	// client that skips the decision ends at the same outcome.
	if file.HDRType != nil && strings.EqualFold(*file.HDRType, "dolby_vision") {
		if dvCaps, _ := clientCaps(r, body); !dvCaps.SupportsDVProfile("5") {
			if !h.tonemapsDV5(ctx, file, there) {
				h.logger.InfoContext(ctx, "transcode: refusing Dolby Vision (unsupported)",
					"item_id", itemID, "file_id", file.ID)
				respond.Fail(w, r, http.StatusUnsupportedMediaType, "DOLBY_VISION_UNSUPPORTED", "error.playback.dolbyVision", nil)
				return
			}
			body.VideoCopy = false
		}
	}

	// Fold the internet streaming limit into the bitrate cap: a client outside
	// the home network (judged from the trusted client IP) is held to the
	// lowest of the user's cap, the user's internet cap and the server's
	// internet limit; a LAN client keeps just the user's cap. Everything below
	// — the copy-to-transcode escalation, the output clamp, the ABR ladder
	// ceiling — reads streamCaps.BitrateKbps, so it all follows.
	bitrateCap := resolveStreamCap(ctx, streamCaps, h.remotePolicy, audit.ClientIP(r), file)
	// The viewer's own quality profile lowers it further, on any network.
	bitrateCap = bitrateCap.withQuality(streamCaps.Quality, file)
	// So does the line to the server that a title is on.
	if there != nil && there.slow {
		bitrateCap = bitrateCap.withLine(there.kbps)
	}
	streamCaps.BitrateKbps = bitrateCap.Kbps

	// Night mode: a video that can't be repackaged as it is (VP9) is
	// re-encoded even when the client asked for a copy, because it direct-plays
	// the file and has no other way to ask for filtered sound.
	nightMode := body.NightMode && h.nightModeAvailable(ctx, file)
	if nightMode && body.VideoCopy &&
		transcode.ForStack(transcode.DecisionDirectPlay, *file) != transcode.DecisionDirectStream {
		body.VideoCopy = false
	}
	playbackRate := h.pacedPlaybackRate(ctx, body.PlaybackRate)

	// Serve a pre-encoded ("static") ABR ladder when one exists for this file —
	// the player gets a master playlist whose segments come from object storage /
	// CDN, so no live session or ffmpeg is spent (HA roadmap §5). Only when ABR is
	// enabled (the static ladder is adaptive) and not a video-copy/remux request.
	// Not for a stacked movie: a pre-encoded ladder covers one file, and
	// serving part 1's would end the movie there. Not when the source is over
	// this request's bitrate cap either: the pre-encoded rungs aren't clamped
	// to it, so the live ladder below (which is) serves. Not for a burn-in:
	// the pre-encoded rungs carry no subtitles. Nor for night mode: their
	// sound isn't filtered.
	if h.staticEnabled && h.cfg.TranscodeABR && !body.VideoCopy && parts == nil && burn == nil && !nightMode && !bitrateCap.overCap(file) &&
		file.FileHash != nil && h.staticAvailable(ctx, file.ID, *file.FileHash) {
		token := ""
		if h.tokens != nil {
			if t, terr := h.tokens.IssueStreamToken(*claims, file.ID); terr == nil {
				token = t
			}
		}
		h.logger.InfoContext(ctx, "transcode: serving static ABR ladder", "file_id", file.ID)
		// respond.Success, NOT respond.JSON: every client parses Start's reply
		// through the standard {"data": ...} envelope, and this path skipped
		// it — so whenever a pre-encoded ladder existed, the client read
		// `undefined` for playlist_url and playback failed on exactly the
		// files that had been optimized ahead of time.
		respond.Success(w, r, transcodeStartResponse{
			PlaylistURL: fmt.Sprintf("/api/v1/transcode/static/%s/master.m3u8%s", file.ID, tokenQuery(token)),
			Token:       token,
			// Already encoded, so any speed the client asks for is fine.
			PlaybackRate: requestedPlaybackRate(body.PlaybackRate),
		})
		return
	}

	// A stacked movie runs as long as all its parts together: that is the
	// timeline the ABR ladder predicts and the client's positions refer to.
	// Part 1's row describes the rest (codec, resolution, audio tracks); the
	// parts of one rip share them. With any part's length unknown the
	// duration stays unknown, which keeps the session off the ABR ladder.
	if parts != nil {
		first := *file
		first.DurationMS = media.StackDurationMS(parts)
		file = &first
	}

	// Video-copy mode: remux video (no re-encode), only transcode audio.
	// Used when the source video is already browser-compatible (H.264) but the
	// audio codec or container is not.
	var encoder string
	var width, height, bitrateKbps int
	sourceW, sourceH := 0, 0
	if file.ResolutionW != nil {
		sourceW = *file.ResolutionW
	}
	if file.ResolutionH != nil {
		sourceH = *file.ResolutionH
	}

	// Per-user bitrate cap: a direct-play (copy) whose source exceeds the ceiling
	// is forced into a clamped transcode so a guest can't sail past their cap;
	// transcodes are clamped to it below.
	capForced := false
	if streamCaps.BitrateKbps > 0 && body.VideoCopy && file.Bitrate != nil &&
		int(*file.Bitrate/1000) > streamCaps.BitrateKbps {
		body.VideoCopy = false
		capForced = true
	}

	// Resolve the client's playback capabilities BEFORE quality selection: the
	// header's maxWidth/maxHeight must constrain the OUTPUT. They used to be
	// parsed after the resolution was already chosen, so a client declaring
	// maxheight=1080 forced the transcode verdict (Decide checks the caps) and
	// then received the same 4K output it declared it couldn't display.
	caps, hasProfile := clientCaps(r, body)
	caps = streamCaps.Quality.applyTo(caps)
	h.logger.DebugContext(ctx, "resolved client capabilities",
		"profile_header", hasProfile,
		"supports_hevc", caps.SupportsHEVC, "supports_av1", caps.SupportsAV1,
		"max_audio_channels", caps.MaxAudioChannels,
		"max_w", caps.MaxWidth, "max_h", caps.MaxHeight, "max_bit_depth", caps.MaxVideoBitDepth)
	// Echo the resolved profile back so it's debuggable without log access
	// (curl -i / devtools): confirms exactly what the server thinks the client
	// can play. Set before any body write.
	w.Header().Set("X-OnScreen-Client-Caps", fmt.Sprintf(
		"profile=%t;hevc=%t;av1=%t;maxAudioChannels=%d;maxW=%d;maxH=%d;maxBitDepth=%d",
		hasProfile, caps.SupportsHEVC, caps.SupportsAV1, caps.MaxAudioChannels,
		caps.MaxWidth, caps.MaxHeight, caps.MaxVideoBitDepth))

	// The play decision is the server's: a client asking to copy video the
	// decision would re-encode (a codec or depth it declared it can't decode,
	// HDR on an SDR display, a picture above its or the viewer's resolution
	// ceiling) gets the re-encode. Start used to copy whatever it was asked to.
	if body.VideoCopy && videoCopyRefused(*file, caps, hasProfile, streamCaps.Quality,
		transcode.ServerCaps{MaxHeight: h.cfg.TranscodeMaxHeight, DVTonemap: h.tonemapsDV5(ctx, file, there)}) {
		h.logger.InfoContext(ctx, "transcode: video copy refused, the play decision is transcode",
			"item_id", itemID, "file_id", file.ID)
		body.VideoCopy = false
	}
	// A Dolby Vision profile 5 re-encode needs a worker that applies its
	// metadata while tone-mapping; any other tone-map reads its IPT colour as
	// HDR10 (green and purple). A client that lists profile 5 still reaches
	// here when it asks for, or needs, a re-encode.
	if !body.VideoCopy && transcode.DVProfileKey(*file) == "5" && !h.tonemapsDV5(ctx, file, there) {
		h.logger.InfoContext(ctx, "transcode: refusing a Dolby Vision profile 5 re-encode",
			"item_id", itemID, "file_id", file.ID)
		respond.Fail(w, r, http.StatusUnsupportedMediaType, "DOLBY_VISION_UNSUPPORTED", "error.playback.dolbyVision", nil)
		return
	}

	// The server that a title comes from converts it when the line is too slow for the
	// original, or this one, a small box perhaps, for converting it.
	if body.VideoCopy {
		there = nil
	}
	if there != nil && h.ask(ctx, there) != nil {
		h.failPlace(w, r, file, there)
		return
	}
	if there == nil && !body.VideoCopy && file.VideoCodec != nil && h.converts != nil && !h.converts(*file) {
		h.logger.InfoContext(ctx, "transcode: refused, this server converts too slowly", "item_id", itemID, "file_id", file.ID)
		respond.Fail(w, r, http.StatusConflict, "TOO_SLOW", "outposts.tooSlow", nil)
		return
	}
	if there != nil {
		streamCaps.BitrateKbps = most(streamCaps.BitrateKbps, there.kbps)
	}

	if body.VideoCopy {
		encoder = "copy"
		// No resolution or bitrate needed — video passes through unchanged.
	} else {
		maxBitrate := h.cfg.TranscodeMaxBitrate
		if streamCaps.BitrateKbps > 0 && streamCaps.BitrateKbps < maxBitrate {
			maxBitrate = streamCaps.BitrateKbps
		}
		serverCaps := transcode.ServerCaps{
			MaxBitrateKbps: maxBitrate,
			MaxWidth:       h.cfg.TranscodeMaxWidth,
			MaxHeight:      h.cfg.TranscodeMaxHeight,
		}
		if there != nil {
			serverCaps.MaxBitrateKbps = most(serverCaps.MaxBitrateKbps, there.able.Kbps)
			serverCaps.MaxWidth = most(serverCaps.MaxWidth, there.able.Width)
			serverCaps.MaxHeight = most(serverCaps.MaxHeight, there.able.Height)
		}
		// The client's requested height (explicit quality pick) and its
		// declared display ceiling both bound the output; SelectQuality mins
		// them against the server caps and the source.
		reqHeight := body.Height
		if caps.MaxHeight > 0 && (reqHeight == 0 || reqHeight > caps.MaxHeight) {
			reqHeight = caps.MaxHeight
		}
		reqWidth := caps.MaxWidth
		// A per-user or internet cap also bounds the resolution, to the
		// largest profile that fits it (720p at 4 Mbps, 1080p from 8 Mbps).
		if streamCaps.BitrateKbps > 0 {
			fit := transcode.ProfileForBitrate(streamCaps.BitrateKbps)
			if reqHeight == 0 || reqHeight > fit.MaxHeight {
				reqHeight = fit.MaxHeight
			}
			if reqWidth == 0 || reqWidth > fit.MaxWidth {
				reqWidth = fit.MaxWidth
			}
		}
		quality := transcode.SelectQuality(0, reqWidth, reqHeight, sourceW, sourceH, serverCaps)

		// SelectQuality leaves MaxWidth at the server cap when the client only
		// specified height. Recalculate it from the source aspect ratio so FFmpeg
		// produces a correctly-proportioned output instead of a padded ultrawide frame.
		if body.Height > 0 && sourceW > 0 && sourceH > 0 {
			ar := float64(sourceW) / float64(sourceH)
			w := int(math.Round(float64(quality.MaxHeight) * ar))
			if w%2 != 0 {
				w++ // encoders require even dimensions
			}
			if w > quality.MaxWidth {
				// Clamp to server width cap and recalculate height to match.
				w = quality.MaxWidth
				if w%2 != 0 {
					w--
				}
				hh := int(math.Round(float64(w) / ar))
				if hh%2 != 0 {
					hh++
				}
				quality.MaxHeight = hh
			}
			quality.MaxWidth = w
		}
		width = quality.MaxWidth
		height = quality.MaxHeight
		bitrateKbps = quality.Bitrate
	}

	sessionID := transcode.NewSessionID()
	segTok, err := h.segToken.Issue(ctx, sessionID, claims.UserID)
	if err != nil {
		h.logger.WarnContext(ctx, "issue seg token", "err", err)
		respond.InternalError(w, r)
		return
	}

	// HTTP source fallback for remote workers without shared storage (see
	// buildSourceURL). Minted once and reused by both the ABR ladder (every
	// rung child) and the single-rendition job below — one stream token per
	// playback session regardless of ladder size.
	sourceURL := h.buildSourceURL(ctx, claims, file.ID, file.FilePath)
	// A stacked movie gets one source URL per part, each with a stream token
	// bound to that part's own file (part 1's is sourceURL itself).
	srcParts := h.sourceParts(ctx, claims, parts, sourceURL)
	if there != nil {
		here := *file // the row in the database says where it is here
		here.FilePath, sourceURL, srcParts = there.keys[0], "", there.remoteParts(srcParts)
		file = &here
	}

	decision := "transcode"
	if body.VideoCopy {
		decision = "remux"
	}

	// (audioStreamIdx was resolved and range-checked right after file
	// selection; client capabilities above, before quality selection.)

	// AAC output channel count: preserve the source layout (5.1/7.1) instead of
	// always downmixing to stereo, capped by the client's declared maximum (5.1
	// default). Used by both the single-session job and the ABR ladder below.
	audioChannels := transcode.TargetAudioChannels(
		transcode.SourceAudioChannels(file.AudioStreams, audioStreamIdx), caps.MaxAudioChannels)
	audioChannels = streamCaps.Quality.audioChannels(audioChannels)
	if nightMode {
		audioChannels = 2 // all transcode.NightModeFilter puts out
	}

	isSourceHEVC := file.VideoCodec != nil && (strings.EqualFold(*file.VideoCodec, "hevc") || strings.EqualFold(*file.VideoCodec, "h265"))
	isSourceAV1 := file.VideoCodec != nil && strings.EqualFold(*file.VideoCodec, "av1")
	isSourceH264 := file.VideoCodec != nil && (strings.EqualFold(*file.VideoCodec, "h264") || strings.EqualFold(*file.VideoCodec, "avc") || strings.EqualFold(*file.VideoCodec, "avc1"))
	isSourceHDR := file.HDRType != nil && *file.HDRType != ""

	// HEVC output preference fires in two cases:
	//   - Output is 4K (≥2160 lines): saves ~40 % bitrate for the same
	//     visual quality vs H.264 at the same resolution.
	//   - Source is HEVC and the client supports it: preserves the
	//     format the source already paid for, instead of round-tripping
	//     HEVC → H.264 just because the client also speaks H.264.
	// Mirrors the AV1 source-preservation rule below.
	preferHEVC := caps.SupportsHEVC && !body.VideoCopy && (height >= 2160 || isSourceHEVC)
	// Auto-prefer AV1 output for AV1-source playback when the client supports it.
	// Avoids the AV1 → H.264 round-trip we'd otherwise do (any non-Auto quality
	// click on an AV1 source). The worker confirms an AV1 encoder is actually
	// active before honoring this; if not, it falls back to HEVC then H.264.
	// AV1 takes priority over HEVC at the worker — natural use case is "play
	// the AV1 source," and re-encoding AV1 → HEVC throws away the format
	// efficiency the source already paid for.
	preferAV1 := caps.SupportsAV1 && isSourceAV1 && !body.VideoCopy
	preferHEVC, preferAV1 = streamCaps.Quality.outputCodec(caps, body.VideoCopy, preferHEVC, preferAV1)

	// Stream-shape facts the arg builder needs. A hard -map of a missing
	// stream kills ffmpeg instantly, so both absences must be declared:
	// audio-only sources (music in undeclared containers, .dsf/.ape rips,
	// audiobooks — the decision engine deliberately routes them here) and
	// audio-less videos (screen recordings, timelapses) were both structurally
	// unplayable through this pipeline.
	sourceAudioOnly := file.VideoCodec == nil && file.AudioCodec != nil
	sourceNoAudio := file.AudioCodec == nil && file.VideoCodec != nil

	// Server-side speed for an audio-only source (see AudioRate). Only there:
	// sped audio under a copied or encoded picture would drift off it.
	audioRate := 0.0
	if body.AudioRate != nil && sourceAudioOnly {
		audioRate = math.Max(0.5, math.Min(3, *body.AudioRate))
		if math.Abs(audioRate-1) < 0.005 {
			audioRate = 0
		}
	}

	// Bit-depth ceiling: when the client declared a sub-10-bit decoder, the
	// OUTPUT must be 8-bit. Decide already forces the transcode verdict for
	// deep sources on these clients — but the job then picked an HEVC encoder
	// (source preservation) and emitted Main 10: the exact property that
	// forced the transcode, handed back to the client that can't decode it.
	// A client whose HEVC ceiling is Main (hevcProfile=main) needs the same
	// for an HEVC re-encode: Main 10 is above its profile.
	force8Bit := ((caps.MaxVideoBitDepth > 0 && caps.MaxVideoBitDepth < 10) ||
		(preferHEVC && caps.HEVCMain8Only())) && !body.VideoCopy

	// Profile / level ceiling for the re-encode (h264Profile, h264Level,
	// hevcLevel, av1Level): the picture is sized to fit the predicted output
	// codec's level at the source frame rate, the bitrate kept within it,
	// and the encoder told the level (outputLimits → the job). Nothing
	// changes for a client that declares none.
	var outputLimits *transcode.OutputLimits
	if !body.VideoCopy && !sourceAudioOnly {
		fps := 0.0
		if file.FrameRate != nil {
			fps = *file.FrameRate
		}
		if ol := transcode.OutputLimitsFor(caps, fps); !ol.IsZero() {
			outputLimits = &ol
			outCodec := "h264"
			switch {
			case preferAV1:
				outCodec = "av1"
			case preferHEVC:
				outCodec = "h265"
			}
			width, height, bitrateKbps = fitOutputLevel(outCodec, ol.LevelFor(outCodec), sourceW, sourceH, fps,
				width, height, bitrateKbps)
		}
	}

	// Audio passthrough on remux: when DirectStream was chosen for the
	// CONTAINER (the client decodes the source audio, within its channel cap,
	// and the codec is HLS-carriable), copy the audio instead of degrading it
	// through a forced AAC re-encode.
	//
	// Judged on the stream ffmpeg actually maps (audioStreamIdx), codec AND
	// channels: the file's top-level audio_codec describes only the first
	// track, so picking a DTS track behind an AC3 one used to pass the DTS
	// through untouched to a client that can't decode it — no sound. An
	// unidentifiable stream ("") is never copied.
	//
	// A codec the client passes through to a receiver (audioPassthrough) is
	// copied whatever its channel count, the receiver being the one to decode
	// it. That includes TrueHD and DTS, which no player demuxes out of MPEG-TS:
	// their copy is packaged as fMP4 (audioPassthrough below → ForceFMP4), so
	// it needs a worker that knows to (WorkerFeatureAudioPassthrough), a client
	// that didn't ask for TS segments, and a video track (an audio-only
	// session is always MPEG-TS). Failing any of those, they're converted to
	// AAC as before, or to E-AC-3 / AC-3 for the receiver (receiverAudioEncode
	// below). Only clients that declared audioPassthrough get any of
	// this: audioDecoder alone never widens the copy.
	tsSegments := strings.EqualFold(body.SegmentContainer, "ts")
	audioCopy, audioPassthrough := false, false
	// passthroughCodec names the track copied for the client's receiver
	// (audioPassthrough), on a remux or a re-encode; "" when the audio is
	// encoded to AAC or copied for the client's own decoder.
	passthroughCodec := ""
	// Night mode filters the sound, which takes decoded audio: never a copy,
	// and never an encode for the receiver below.
	selCodec := transcode.SourceAudioCodec(file, audioStreamIdx)
	if nightMode {
		selCodec = ""
	}
	if body.VideoCopy && selCodec != "" {
		alias := transcode.CanonicalAudioCodec(selCodec)
		srcCh := transcode.SourceAudioChannels(file.AudioStreams, audioStreamIdx)
		chFit := caps.MaxAudioChannels <= 0 || srcCh <= 0 || srcCh <= caps.MaxAudioChannels
		switch alias {
		case "aac", "ac3", "eac3", "mp3": // valid in both MPEG-TS and fMP4
			audioCopy = (caps.SupportsAudioCodec(alias) && chFit) || caps.PassesThroughAudio(alias)
			if audioCopy && caps.PassesThroughAudio(alias) && !(caps.SupportsAudioCodec(alias) && chFit) {
				passthroughCodec = alias
			}
		case "truehd", "dts":
			if caps.PassesThroughAudio(alias) && !tsSegments && !sourceAudioOnly &&
				h.sessions.FleetHasFeature(ctx, transcode.WorkerFeatureAudioPassthrough) {
				audioCopy, audioPassthrough = true, true
				passthroughCodec = alias
			}
		}
	} else if selCodec != "" {
		// Re-encode (v2.7): the video is converted, but a track the client
		// bitstreams to its receiver is still copied, single rendition and
		// every ABR rung alike, with the remux's fMP4 / worker-feature rules
		// for TrueHD and DTS. Not under a bitrate limit: a lossless track
		// alone can be several Mbps.
		alias := transcode.CanonicalAudioCodec(selCodec)
		bitrateLimited := streamCaps.BitrateKbps > 0 || streamCaps.Quality.MaxAudioBitrateKbps > 0
		audioCopy, audioPassthrough = transcodeAudioPassthrough(alias, caps, sourceAudioOnly, tsSegments,
			bitrateLimited, audioRate, func() bool {
				return h.hasFeature(ctx, there, transcode.WorkerFeatureAudioPassthrough)
			})
		if audioCopy {
			passthroughCodec = alias
		}
	}
	// Dolby Vision on a video copy: kept (the configuration record and each
	// frame's metadata go into the fMP4 segments) for a client that decodes
	// the file's profile, or profile 7 converted to 8.1 for one that takes
	// 8.1, where a worker can. Needs fMP4, so not for a client that asked for
	// TS segments; anyone else gets the base layer as before.
	dvMode := transcode.DVNone
	if body.VideoCopy && !tsSegments && !sourceAudioOnly && h.sessions != nil {
		canConvert := h.sessions.FleetHasFeature(ctx, transcode.WorkerFeatureDVConvert)
		if m := transcode.PlanDolbyVision(*file, caps, canConvert); m != transcode.DVNone &&
			h.sessions.FleetHasFeature(ctx, transcode.WorkerFeatureDolbyVision) {
			dvMode = m
		}
	}

	// An audio-only source over the viewer's audio bitrate is re-encoded to
	// it, not copied (a video's audio track has no reliable bitrate of its
	// own here; its re-encode is capped by AudioBitrateKbps below).
	if audioCopy && sourceAudioOnly && streamCaps.Quality.audioOver(file) {
		audioCopy = false
	}

	// Audio that isn't copied is encoded: to AAC, or, for a client that
	// bitstreams Dolby to a receiver, a multichannel track to E-AC-3 / AC-3
	// (receiverAudioEncode), so a TrueHD film on a TS-segment client (Roku)
	// or an old fleet still reaches the receiver as surround. Same bitrate
	// limit as the copy; both codecs ride TS and fMP4, so nothing else here
	// changes. audioChannels / audioKbps then describe that encode.
	audioEncode := ""
	audioKbps := streamCaps.Quality.aacKbps(audioChannels)
	if !audioCopy && !sourceNoAudio && !nightMode {
		bitrateLimited := streamCaps.BitrateKbps > 0 || streamCaps.Quality.MaxAudioBitrateKbps > 0
		if codec, ch := receiverAudioEncode(caps, transcode.SourceAudioChannels(file.AudioStreams, audioStreamIdx),
			sourceAudioOnly, bitrateLimited, func() bool {
				return h.hasFeature(ctx, there, transcode.WorkerFeatureAudioDolbyEncode)
			}); codec != "" {
			audioEncode, audioChannels, audioKbps = codec, ch, transcode.DolbyEncodeKbps
		}
	}

	// The session's HEVCOutput/AV1Output record the OUTPUT codec, which is what
	// the playlist handler derives the segment container from. On a remux that
	// is the SOURCE codec — and preferHEVC/preferAV1 above BOTH carry
	// `!body.VideoCopy`, because they gate re-encode decisions. Reading them
	// here would claim H.264 output for an HEVC remux and send the playlist
	// handler looking for .ts files ffmpeg is writing as .m4s.
	//
	// The worker overwrites these via SetWorkerInfo once it knows the encoder
	// it actually got, but the client can ask for the playlist before that
	// lands, so the initial guess has to be right on its own.
	sessVout := transcode.VideoOutput{HEVC: preferHEVC, AV1: preferAV1, ForcedFMP4: audioPassthrough, TSSegments: tsSegments}
	if body.VideoCopy {
		sessVout = transcode.ResolveVideoOutput(transcode.EncoderCopy, isSourceHEVC, isSourceAV1, audioPassthrough, tsSegments)
	}

	// For remux, use the source file bitrate (video is copied unchanged).
	// For full transcode, use the target bitrate from quality selection.
	sessionBitrate := bitrateKbps
	if body.VideoCopy && file.Bitrate != nil {
		sessionBitrate = int(*file.Bitrate / 1000)
	}

	// Now Playing attribution (display only): the viewer's address, why this
	// isn't a direct play, and the output shape. See playback_reasons.go.
	playMeta := sessionPlaybackMeta{
		clientIP:      canonicalIP(audit.ClientIP(r)),
		reasons:       startReasonMessages(file, caps, decision, body.Height, sourceH, bitrateCap, capForced),
		outW:          width,
		outH:          height,
		audioCodec:    "aac",
		audioChannels: audioChannels,
	}
	if audioCopy {
		playMeta.audioCodec = "copy"
		playMeta.audioChannels = transcode.SourceAudioChannels(file.AudioStreams, audioStreamIdx)
	}
	if passthroughCodec != "" {
		playMeta.audioPassthrough = true
		if decision == "transcode" {
			playMeta.reasons = append(playMeta.reasons, passthroughReason(passthroughCodec))
		}
	}
	if audioEncode != "" {
		// Encoded for the receiver, which decodes it: marked as passthrough.
		playMeta.audioCodec = audioEncode
		playMeta.audioPassthrough = true
		playMeta.reasons = append(playMeta.reasons,
			receiverEncodeReason(transcode.SourceAudioCodec(file, audioStreamIdx), audioEncode))
	}
	if burn != nil {
		// The burn-in is the reason when nothing else is (startReasonMessages'
		// "Requested by client" fallback); otherwise one more.
		rest := playMeta.reasons
		if len(rest) == 1 && rest[0].Key == reasonRequestedByClient {
			rest = nil
		}
		playMeta.reasons = append([]transcode.ReasonMessage{transcode.NewReasonMessage("reason.burnIn")}, rest...)
	}

	if there != nil {
		playMeta.reasons = append(playMeta.reasons, transcode.NewReasonMessage("reason.elsewhere"))
	}

	if nightMode {
		// First, and in place of the "nothing else explains it" fallbacks.
		rest := playMeta.reasons
		if len(rest) == 1 && (rest[0].Key == reasonRequestedByClient || rest[0].Key == reasonRemuxRequested) {
			rest = nil
		}
		playMeta.reasons = append([]transcode.ReasonMessage{transcode.NewReasonMessage("reason.nightMode")}, rest...)
	}

	// ── Adaptive-bitrate ladder (on-demand) ───────────────────────────────
	// When ABR is enabled and this is a full re-encode of a file with a
	// known duration + resolution that yields more than one rung, serve a
	// multi-rendition ladder instead of a single rendition. The parent
	// session runs no ffmpeg; playlist.m3u8 returns a master and each rung
	// transcodes on demand (transcode_abr.go). H.264 .ts only for now.
	// ABR is for AUTO playback only (body.Height == 0). An explicit quality
	// pick means "give me exactly this" — serving a single rendition makes
	// rung-switching (and therefore thrash) structurally impossible, which is
	// what a user who picked 1080p/4K expects. Auto still gets the adaptive
	// ladder. A subtitle burn-in runs as a single rendition too: every rung
	// would need its own overlay, and each rung restart (seek, switch) would
	// repeat the software burn.
	// Dolby Vision profile 5 runs as a single rendition too: its tone-map
	// needs a worker that applies the metadata (TranscodeJob.DVProfileKey,
	// WorkerFeatureDVTonemap), which the rung children don't carry.
	if h.cfg.TranscodeABR && decision == "transcode" && body.Height == 0 && burn == nil &&
		transcode.DVProfileKey(*file) != "5" &&
		file.DurationMS != nil && *file.DurationMS > 0 && sourceH > 0 {
		srcBitrate := 0
		if file.Bitrate != nil {
			srcBitrate = int(*file.Bitrate / 1000)
		}
		// Pick the ladder codec, mirroring the single-rendition prefer
		// rules. AV1 wins for an AV1 source the client can decode (don't
		// round-trip to H.264/HEVC). Else HEVC when the client can decode it
		// AND it pays off — an HEVC source or 4K. Else H.264 .ts, the
		// universally-decodable default. HEVC/AV1 ladders are fMP4 (.m4s).
		// Client capability is necessary but NOT sufficient: the ladder's codec
		// decides the advertised CODECS and the .m4s/.ts segment names, and a
		// fleet with no HEVC/AV1 encoder silently falls back to H.264 — so
		// advertising it made every segment 503. Confirm a node can deliver
		// before promising it.
		// A sub-10-bit client must not get an HEVC/AV1 ladder off a 10-bit
		// source: the rung children preserve source depth and would emit
		// Main 10 — the property that forced the transcode. H.264 rungs are
		// always 8-bit-stripped, so they're safe for any depth.
		sourceDepth := 0
		if file.VideoBitDepth != nil {
			sourceDepth = *file.VideoBitDepth
		}
		depthOK := !(caps.MaxVideoBitDepth > 0 && caps.MaxVideoBitDepth < 10) || sourceDepth < 10
		// Likewise an HEVC ladder for a client whose HEVC ceiling is Main.
		hevcDepthOK := depthOK && !(caps.HEVCMain8Only() && sourceDepth >= 10)
		abrCodec := transcode.LadderH264
		switch {
		// A client that asked for MPEG-TS segments keeps the H.264 ladder:
		// HEVC and AV1 ladders are fMP4 only.
		case tsSegments:
		case streamCaps.Quality.PreferredVideoCodec == "h264":
		case caps.SupportsAV1 && isSourceAV1 && depthOK && streamCaps.Quality.PreferredVideoCodec != "hevc" &&
			h.canEncode(ctx, there, "av1"):
			abrCodec = transcode.LadderAV1
		case caps.SupportsHEVC && (isSourceHEVC || sourceH >= 2160 || streamCaps.Quality.PreferredVideoCodec == "hevc") &&
			hevcDepthOK && h.canEncode(ctx, there, "hevc"):
			abrCodec = transcode.LadderHEVC
		}
		// Resolve the ladder height ceiling. An explicit quality pick wins;
		// Auto (body.Height==0) falls back to the soft TranscodeABRAutoMaxHeight
		// default so it doesn't build a 4K rung the player thrashes on (each
		// rung switch restarts ffmpeg + re-probes the source over HTTP on a
		// fleet worker); the hard TranscodeABRMaxHeight cap applies on top.
		ladderCap := abrLadderCap(body.Height, h.cfg.TranscodeABRAutoMaxHeight, h.cfg.TranscodeABRMaxHeight)
		// The client's declared display ceiling bounds the ladder the same way
		// it bounds the single-rendition output — a maxheight=1080 client must
		// not be offered (and auto-switched onto) a 4K rung.
		if caps.MaxHeight > 0 && (ladderCap == 0 || caps.MaxHeight < ladderCap) {
			ladderCap = caps.MaxHeight
		}
		// ... and so does its level for the ladder's codec (hevcLevel=4.1 is
		// 1080p30 at most): no rung above what the decoder takes.
		ladderLevel := 0
		if outputLimits != nil {
			ladderLevel = outputLimits.LevelFor(abrCodec)
			if lh := transcode.LevelMaxHeight(abrCodec, ladderLevel, sourceW, sourceH, outputLimits.FrameRate); lh > 0 &&
				(ladderCap == 0 || lh < ladderCap) {
				ladderCap = lh
			}
		}
		// Same ceiling the single-rendition path applies below: the per-user
		// stream cap wins over the server-wide default when it is lower. The
		// ladder used to ignore both and take its bitrates straight from the
		// fixed tier table, so an administered 2000 kbps user pressing Play at
		// Auto — which IS the ABR trigger — got a 1080p@8000 rung.
		abrMaxBitrate := h.cfg.TranscodeMaxBitrate
		if streamCaps.BitrateKbps > 0 && (abrMaxBitrate <= 0 || streamCaps.BitrateKbps < abrMaxBitrate) {
			abrMaxBitrate = streamCaps.BitrateKbps
		}
		if there != nil {
			abrMaxBitrate = most(abrMaxBitrate, there.able.Kbps)
			ladderCap = most(ladderCap, there.able.Height)
		}
		if lk := transcode.LevelMaxKbps(abrCodec, ladderLevel); lk > 0 && (abrMaxBitrate <= 0 || lk < abrMaxBitrate) {
			abrMaxBitrate = lk
		}
		ladder := transcode.BuildLadder(sourceW, sourceH, srcBitrate, abrCodec, ladderCap, abrMaxBitrate)
		if len(ladder) > 1 {
			h.startABR(w, r, sessionID, segTok, sourceURL, claims.UserID, itemID, file, ladder, audioStreamIdx, audioChannels, isSourceHDR, abrCodec, body.PositionMS, maxSessionsPerUser, playMeta.apply,
				func(s *transcode.Session) {
					s.Parts = srcParts
					s.Elsewhere = there != nil
					s.AudioBitrateKbps = audioKbps
					// Every rung copies the same passed-through track
					// (muxed into each rung, as the AAC is); TrueHD and DTS
					// make the whole ladder fMP4. Or every rung encodes the
					// same E-AC-3 / AC-3 for the receiver.
					s.AudioPassthroughCodec = passthroughCodec
					s.AudioEncodeCodec = audioEncode
					s.FMP4Segments = audioPassthrough
					s.OutputLimits = outputLimits
					s.NightMode = nightMode
					s.PlaybackRate = playbackRate
				})
			// startABR answers the client itself; its parent session existing
			// under sessionID is the success signal.
			if h.decisions != nil {
				if _, gerr := h.sessions.Get(ctx, sessionID); gerr == nil {
					h.decisions.Record(ctx, claims.UserID, itemID, decision)
				}
			}
			return
		}
	}

	sess := transcode.Session{
		ID:          sessionID,
		UserID:      claims.UserID,
		MediaItemID: itemID,
		FileID:      file.ID,
		Decision:    decision,
		FilePath:    file.FilePath,
		SourceURL:   sourceURL,
		PositionMS:  body.PositionMS,
		CreatedAt:   time.Now(),
		ClientName:  "OnScreenWeb",
		SegToken:    segTok,
		BitrateKbps: sessionBitrate,
		HEVCOutput:  sessVout.HEVC,
		AV1Output:   sessVout.AV1,
		TSSegments:  tsSegments,
		// A TrueHD/DTS passthrough remux is fMP4 whatever its video codec, and
		// so is a Dolby Vision copy; the playlist handler reads this back to
		// wait for .m4s.
		FMP4Segments: audioPassthrough || dvMode != transcode.DVNone,
		// Display only here (ABR children read it from their parent): Now
		// Playing names the copied track's codec, not the first track's.
		AudioStreamIndex: audioStreamIdx,
		Parts:            srcParts,
		Elsewhere:        there != nil,
	}
	playMeta.apply(&sess)
	if h.audit != nil {
		actor := claims.UserID
		h.audit.Log(ctx, &actor, audit.ActionTranscodeStart, sessionID,
			map[string]any{
				"item_id":  itemID.String(),
				"file_id":  file.ID.String(),
				"decision": decision,
				"height":   height,
			}, audit.ClientIP(r))
	}
	// Authoritative cap enforcement at write time. The pre-check above is a
	// cheap early-out; this closes the check-then-act race where concurrent
	// Starts both pass the pre-check and overshoot the cap.
	if err := h.sessions.CreateWithUserCap(ctx, sess, maxSessionsPerUser); err != nil {
		if errors.Is(err, transcode.ErrUserAtCap) {
			h.logger.WarnContext(ctx, "per-user transcode session cap reached (atomic)",
				"user_id", claims.UserID, "cap", maxSessionsPerUser)
			respond.FailN(w, r, http.StatusTooManyRequests, "TOO_MANY_SESSIONS", "error.streamLimit.activeStreams",
				maxSessionsPerUser, nil)
			return
		}
		h.logger.WarnContext(ctx, "create transcode session", "err", err)
		respond.InternalError(w, r)
		return
	}

	// Scale bitrate down for HEVC efficiency (same visual quality at lower bitrate).
	jobBitrate := bitrateKbps
	if preferHEVC {
		jobBitrate = transcode.ScaleBitrateForHEVC(bitrateKbps)
	}

	// For video-copy (remux), -ss INPUT lands on the keyframe at-or-before
	// the requested time, which can be 5–10 s earlier on sparse-GOP rips.
	// Probe the source so we know the real start time and can tell the
	// client to set its scrubber to match. Skip when offset is 0 (start
	// of file) or for full re-encode (decoder can land on any frame).
	requestedStartSec := float64(body.PositionMS) / 1000.0
	startOffsetSec := requestedStartSec

	// VOD remux (transcode_vodremux.go): a client that declared vodRemux=1
	// gets the whole file as one VOD playlist when the source's keyframe
	// index plans; it resumes by seeking, so the keyframe probe below is
	// only for the ordinary remux.
	vodPlan, vodOffset, vodOK := h.vodRemuxPlan(ctx, caps, file, body.VideoCopy, srcParts != nil, burn != nil, sourceAudioOnly)
	if body.VideoCopy && startOffsetSec > 0 && !vodOK {
		if srcParts != nil {
			// On the combined timeline: the keyframe inside the part the
			// position falls in, where the concat demuxer's seek lands.
			startOffsetSec = transcode.FindPreviousKeyframeInParts(ctx, h.readableParts(ctx, srcParts), requestedStartSec)
		} else {
			startOffsetSec = transcode.FindPreviousKeyframe(ctx, h.readable(ctx, file.FilePath), requestedStartSec)
		}
	}

	// Audio passthrough when the remux was container-driven (see audioCopy
	// above): "copy" reaches BuildHLS as `-c:a copy` with the AAC extras
	// naturally skipped. A receiver encode names its codec ("eac3" / "ac3").
	jobAudioCodec := "aac"
	switch {
	case audioCopy:
		jobAudioCodec = "copy"
	case audioEncode != "":
		jobAudioCodec = audioEncode
	}

	job := transcode.TranscodeJob{
		SessionID:        sessionID,
		FilePath:         file.FilePath,
		SourceURL:        sourceURL,
		Parts:            srcParts,
		SessionDir:       transcode.SessionDir(sessionID),
		StartOffsetSec:   startOffsetSec,
		Decision:         decision,
		Encoder:          encoder,
		Width:            width,
		Height:           height,
		BitrateKbps:      jobBitrate,
		AudioCodec:       jobAudioCodec,
		AudioChannels:    audioChannels,
		AudioBitrateKbps: audioKbps,
		AudioStreamIndex: audioStreamIdx,
		IsHEVC:           isSourceHEVC,
		IsAV1:            isSourceAV1,
		IsH264:           isSourceH264,
		AudioOnly:        sourceAudioOnly,
		NoAudio:          sourceNoAudio,
		Force8Bit:        force8Bit,
		OutputLimits:     outputLimits,
		NeedsToneMap:     isSourceHDR && !body.VideoCopy,
		PreferHEVC:       preferHEVC,
		PreferAV1:        preferAV1,
		TSSegments:       tsSegments,
		AudioRate:        audioRate,
		NightMode:        nightMode,
		PlaybackRate:     playbackRate,
		AudioPassthrough: audioPassthrough,
		BurnSubtitle:     burn,
		DolbyVision:      dvMode,
		DVProfileKey:     transcode.DVProfileKey(*file),
		Elsewhere:        there != nil,
		EnqueuedAt:       time.Now(),
	}
	h.logger.InfoContext(ctx, "transcode job created",
		"session_id", sessionID,
		"decision", decision,
		"requested_height", body.Height,
		"source_w", sourceW, "source_h", sourceH,
		"output_w", width, "output_h", height,
		"bitrate_kbps", jobBitrate,
		"prefer_hevc", preferHEVC,
		"prefer_av1", preferAV1,
		"ts_segments", tsSegments,
		"source_codec", func() string {
			if file.VideoCodec != nil {
				return *file.VideoCodec
			}
			return ""
		}(),
		"needs_tonemap", job.NeedsToneMap,
		"supports_hevc", caps.SupportsHEVC,
		"supports_av1", caps.SupportsAV1,
		"audio_channels", audioChannels,
		"audio_passthrough", audioPassthrough,
		"passthrough_codec", passthroughCodec,
		"audio_encode", audioEncode,
		"output_limits", outputLimits != nil,
		"burn_subtitle", burn != nil,
		"night_mode", nightMode,
		"playback_rate", playbackRate,
		"dolby_vision", string(dvMode),
		"client_profile", hasProfile,
	)

	if vodOK {
		h.decisions.Record(ctx, claims.UserID, itemID, decision)
		h.startVODRemux(w, r, sess, job, vodPlan, vodOffset, *file.DurationMS, body.PositionMS)
		return
	}

	workerAddr, err := h.sessions.DispatchJob(ctx, job)
	if err != nil {
		h.logger.ErrorContext(ctx, "dispatch transcode job failed", "session_id", sessionID, "err", err)
		// Clean up the orphaned Valkey session — FFmpeg will never start.
		_ = h.sessions.Delete(ctx, sessionID)
		// The fleet changed between the feature checks above and here: the
		// only worker that could take this job went away.
		if errors.Is(err, transcode.ErrNoCapableWorker) && burn != nil {
			respond.Fail(w, r, http.StatusServiceUnavailable, codeBurnInUnavailable, "error.burnIn.noWorker", nil)
			return
		}
		if there != nil {
			failRemote(w, r, h.logger, file, err)
			return
		}
		respond.InternalError(w, r)
		return
	}
	if workerAddr != "" {
		h.logger.InfoContext(ctx, "dispatched to worker", "session_id", sessionID, "worker", workerAddr)
	}
	// Attributes the item's progress reports, also after the session is gone.
	h.decisions.Record(ctx, claims.UserID, itemID, decision)

	// For mid-stream video-copy sessions, the AAC encoder needs a few
	// seconds of warmup after the seek before its first valid frame
	// arrives — seg 0 then carries silent video at the head. Wait
	// for seg 0 to be finalized, measure the audio/video PTS gap,
	// and hand it to the client so the player skips the silent head
	// on startup. Capped so a stuck FFmpeg can't stall session
	// creation; on timeout we fall back to the bare keyframe offset
	// and the user sees the old silent-head behavior — the same as
	// before this probe landed, so it's a no-op not a regression.
	//
	// The probe reads segment files off disk, so it needs to know which
	// container they are in — an HEVC/AV1 remux writes fMP4, which it cannot
	// probe and declines immediately rather than blocking for the full cap.
	//
	// LOCAL disk only: on a fleet deployment the job just dispatched to a
	// REMOTE worker (workerAddr non-empty) and its segments never appear in
	// this host's session dir — the probe used to poll the empty local path
	// for the full 5 s cap, adding a flat five seconds to every mid-stream
	// remux start and never measuring anything. The gap feature is simply
	// unavailable off-box; skip it honestly.
	var seg0AudioGap float64
	if body.VideoCopy && startOffsetSec > 0 && workerAddr == "" {
		if gap, ok := transcode.WaitForSeg0Audio(ctx, transcode.SessionDir(sessionID), sessVout, 5*time.Second); ok {
			seg0AudioGap = gap
			h.logger.InfoContext(ctx, "seg 0 audio gap measured",
				"session_id", sessionID,
				"gap_sec", gap,
			)
		}
	}

	playlistURL := fmt.Sprintf("/api/v1/transcode/sessions/%s/playlist.m3u8?token=%s",
		sessionID, segTok)

	// Client vanished while we were creating the session (BACK during the
	// buffering spinner cancels OkHttp's call, which closes the connection):
	// the response below would go nowhere, the client never learns the
	// session id, and its teardown paths have nothing to DELETE — the
	// session runs orphaned until the idle reaper. Reap it now instead.
	if r.Context().Err() != nil {
		bg := context.WithoutCancel(r.Context())
		h.logger.InfoContext(bg,
			"transcode: client disconnected during start — reaping orphan", "session_id", sessionID)
		if sess, gerr := h.sessions.Get(bg, sessionID); gerr == nil && sess != nil {
			h.tearDown(bg, sess, segTok)
		}
		return
	}

	resp := transcodeStartResponse{
		SessionID:       sessionID,
		PlaylistURL:     playlistURL,
		Token:           segTok,
		StartOffsetSec:  startOffsetSec,
		Seg0AudioGapSec: seg0AudioGap,
		AudioRate:       audioRate,
		NightMode:       nightMode,
		PlaybackRate:    playbackRate,
		SegmentFormat:   segmentFormatOf(sess.VideoOutput()),
	}
	respond.Success(w, r, resp)
}

// lazyReprobe fills in source metadata a scan left NULL (codec, resolution,
// HDR type, bitrate) by re-probing the file synchronously. Cheap for healthy
// files (<500 ms) and only fires when the row is actually missing data.
//
// Shared by transcode Start AND the playback-decision endpoint. Decide used
// to skip it: a video row that lost its VideoCodec during scanning read as
// "audio-only", which skips the video capability check entirely, so the
// endpoint handed out directPlay/directStream verdicts for video the client
// may not decode at all — and the client then trusted the verdict over its
// own local heuristics.
//
// Returns scanner.ErrUnsafeContainer when the file is a playlist/reference
// container (HLS, DASH, concat, SDP): callers must refuse to decode it, because
// those demuxers open other resources named inside the file. That covers files
// indexed before the scanner started refusing them — whether the scan stored
// their container name or failed to probe them and kept minimal metadata. Every
// other probe failure is logged and swallowed, as before.
func (h *NativeTranscodeHandler) lazyReprobe(ctx context.Context, file *media.File) error {
	if err := h.refuseReferenceContainer(ctx, file); err != nil {
		return err
	}
	if file.VideoCodec != nil && file.ResolutionW != nil && file.ResolutionH != nil || mediastore.IsRemote(file.FilePath) {
		return nil // a linked server probes its own
	}
	probed, perr := h.probeFile(ctx, file.FilePath)
	if perr != nil {
		if errors.Is(perr, scanner.ErrUnsafeContainer) {
			return perr
		}
		h.logger.WarnContext(ctx, "transcode: lazy re-probe failed",
			"file_id", file.ID, "path", file.FilePath, "err", perr)
		return nil
	}
	if probed == nil {
		return nil
	}
	if probed.VideoCodec != nil && file.VideoCodec == nil {
		file.VideoCodec = probed.VideoCodec
	}
	if probed.ResolutionW != nil && file.ResolutionW == nil {
		file.ResolutionW = probed.ResolutionW
	}
	if probed.ResolutionH != nil && file.ResolutionH == nil {
		file.ResolutionH = probed.ResolutionH
	}
	if probed.HDRType != nil && file.HDRType == nil {
		file.HDRType = probed.HDRType
	}
	if probed.Bitrate != nil && file.Bitrate == nil {
		file.Bitrate = probed.Bitrate
	}
	vc, hdr := "", ""
	if file.VideoCodec != nil {
		vc = *file.VideoCodec
	}
	if file.HDRType != nil {
		hdr = *file.HDRType
	}
	h.logger.InfoContext(ctx, "transcode: lazy re-probe filled missing source metadata",
		"file_id", file.ID,
		"video_codec", vc,
		"hdr", hdr)
	return nil
}

// refuseReferenceContainer returns scanner.ErrUnsafeContainer when file is a
// playlist/reference container, judged WITHOUT running ffprobe — Start calls it
// before any probe touches the source, and lazyReprobe (so Decide) calls it
// before its own re-probe.
//
// The stored row only describes the file as it was when last scanned. A real
// movie.mkv later replaced at the same path by an #EXTM3U / ffconcat file keeps
// its old row (Container=matroska, full codec info) until a rescan notices. So
// sniff the actual first bytes on every Start/Decide — one open + a read that
// stops at the first NUL (a few bytes for real media). Fleet workers pulling
// source over HTTP read this same server-local file, so the sniff here covers
// them too.
//
// With object storage the same check reads the object through the store
// (mediastore.SniffReference): the worker is handed a signed URL, and ffmpeg
// runs an http input with the network stack on, so a manifest object would
// have it fetch every URL the manifest names. Start runs this for every part
// before buildSourceURL signs one. The verdict is remembered per file and
// object version (size + modtime), so a repeat costs a HEAD rather than a GET.
// An object that can't be read (after one retry) is refused with
// errSourceUnchecked, and a missing one with mediastore.ErrNotFound: unlike a
// local file, which ffmpeg opens without the network stack, the worker would
// open the signed URL with it, so an unchecked object must not reach it.
// failSourceCheck writes the response for each.
func (h *NativeTranscodeHandler) refuseReferenceContainer(ctx context.Context, file *media.File) error {
	if file.Container != nil && scanner.IsReferenceDemuxer(*file.Container) {
		return scanner.ErrUnsafeContainer
	}
	store := h.mediaStore()
	if mediastore.IsLocal(store) && !mediastore.IsRemote(file.FilePath) {
		if scanner.LooksLikeReferenceContainer(file.FilePath) {
			return scanner.ErrUnsafeContainer
		}
		return nil
	}
	ref, err := h.sniffObjectReference(ctx, store, file)
	if errors.Is(err, mediastore.ErrReferenceObject) {
		return scanner.ErrUnsafeContainer
	}
	if err != nil {
		return uncheckedSource(err)
	}
	if ref {
		return scanner.ErrUnsafeContainer
	}
	return nil
}

// readable is what ffprobe is given to read a file: for one on a linked server, an address on
// this computer.
func (h *NativeTranscodeHandler) readable(ctx context.Context, path string) string {
	if in, err := mediastore.Input(ctx, h.mediaStore(), path); err == nil {
		return in
	}
	return path
}

func (h *NativeTranscodeHandler) readableParts(ctx context.Context, parts []transcode.SourcePart) []transcode.SourcePart {
	out := slices.Clone(parts)
	for i := range out {
		out[i].FilePath = h.readable(ctx, out[i].FilePath)
	}
	return out
}

// stackParts returns the parts of the stacked movie file belongs to, in part
// order, or nil when file plays on its own (see media.Stack). files is the
// item's file list when the caller already has it; otherwise it is read here.
// A read failure plays file alone, as before stacking existed.
func (h *NativeTranscodeHandler) stackParts(ctx context.Context, itemID uuid.UUID, file *media.File, files []media.File) []media.File {
	if file.PartIndex == nil {
		return nil // the common case: no part number, nothing to read
	}
	if files == nil {
		var err error
		if files, err = h.media.GetFiles(ctx, itemID); err != nil {
			h.logger.WarnContext(ctx, "transcode: list files for stacked parts", "item_id", itemID, "err", err)
			return nil
		}
	}
	return media.Stack(files, *file)
}

// sessionSources is every file a session reads: the parts of a stacked
// movie, else the one file.
func sessionSources(file *media.File, parts []media.File) []*media.File {
	if parts == nil {
		return []*media.File{file}
	}
	out := make([]*media.File, len(parts))
	for i := range parts {
		out[i] = &parts[i]
	}
	return out
}

// sourceParts describes a stacked movie's parts for the worker, each with
// its own HTTP source URL (a stream token is bound to one file, so every part
// needs its own). part1URL is the URL already minted for part 1. nil when
// parts is.
func (h *NativeTranscodeHandler) sourceParts(ctx context.Context, claims *auth.Claims, parts []media.File, part1URL string) []transcode.SourcePart {
	if parts == nil {
		return nil
	}
	out := make([]transcode.SourcePart, len(parts))
	for i, p := range parts {
		u := part1URL
		if i > 0 {
			u = h.buildSourceURL(ctx, claims, p.ID, p.FilePath)
		}
		var dur int64
		if p.DurationMS != nil {
			dur = *p.DurationMS
		}
		out[i] = transcode.SourcePart{FileID: p.ID.String(), FilePath: p.FilePath, SourceURL: u, DurationMS: dur}
	}
	return out
}

// probeFile indirects scanner.ProbeFile so tests can stub the ffprobe exec.
func (h *NativeTranscodeHandler) probeFile(ctx context.Context, path string) (*scanner.ProbeResult, error) {
	if h.probe != nil {
		return h.probe(ctx, path)
	}
	return scanner.ProbeFile(ctx, path)
}

// Stop handles DELETE /api/v1/transcode/sessions/{sid}.
//
// Auth: Bearer (user/admin), NOT the segment token. Asymmetric on
// purpose — Playlist + Segment use the seg-token because hls.js can't
// attach Authorization headers to fragment fetches, so we issue a
// short-lived per-session token bound to the URL. A leaked seg-token
// must not be enough to kill someone's session, so the control-plane
// (Start/Stop) requires the user's Bearer cookie/header. The `token`
// query param here is consulted only as a *fallback hint* by tearDown
// when revoking the seg-token, not for auth.
func (h *NativeTranscodeHandler) Stop(w http.ResponseWriter, r *http.Request) {
	// Stop is the request clients most often abandon (app exit, navigating
	// away). Run it on a detached context so a hang-up mid-way still revokes
	// the token and deletes the session — otherwise it stays in Now Playing
	// and against the user's stream cap, and a remote worker encodes on until
	// its idle reaper.
	ctx, cancel := teardownContext(r.Context())
	defer cancel()
	sessionID := chi.URLParam(r, "sid")
	token := r.URL.Query().Get("token")

	claims := middleware.ClaimsFromContext(ctx)
	if claims == nil {
		// No credential of the user's own (the route's
		// RequiredOrQueryCapability let it through for its ?token=): the
		// session's segment token is the proof, as on every playlist and
		// segment fetch of that session. The Roku channel through 1.1
		// stops its sessions this way; it can't send a bearer on this call.
		h.stopWithSessionToken(ctx, w, r, sessionID, token)
		return
	}
	sess, err := h.sessions.Get(ctx, sessionID)
	if err == nil && sess != nil {
		// Owner-only for regular users. An ADMIN may stop any user's
		// session (the Plex/Emby/Jellyfin "stop this stream" moderation
		// affordance) — audit-logged with both parties so a moderation
		// action is always attributable.
		if sess.UserID != claims.UserID {
			if !claims.IsAdmin {
				respond.Forbidden(w, r)
				return
			}
			h.logger.InfoContext(ctx, "transcode: admin stopped another user's session",
				"session_id", sess.ID, "admin_id", claims.UserID,
				"owner_id", sess.UserID, "client_name", sess.ClientName)
			if h.audit != nil {
				actor := claims.UserID
				h.audit.Log(ctx, &actor, audit.ActionTranscodeStop, sess.ID,
					map[string]any{
						"owner_id": sess.UserID.String(),
						"reason":   "admin_terminated",
					}, "")
			}
		}
		h.tearDown(ctx, sess, token)
	}

	respond.NoContent(w)
}

// stopWithSessionToken is Stop for a caller whose only credential is the
// session's own segment token: it must be the token issued for this session,
// to the session's owner. A token that doesn't validate (wrong session,
// expired, already revoked by an earlier stop) is a 401; a valid one for a
// session that's already gone is the same 204 a bearer stop gets.
// ctx is Stop's detached teardown context.
func (h *NativeTranscodeHandler) stopWithSessionToken(ctx context.Context, w http.ResponseWriter, r *http.Request, sessionID, token string) {
	if token == "" || h.segToken == nil {
		respond.Unauthorized(w, r)
		return
	}
	tokSession, userID, err := h.segToken.Validate(ctx, token)
	if err != nil || tokSession != sessionID {
		respond.Unauthorized(w, r)
		return
	}
	if sess, err := h.sessions.Get(ctx, sessionID); err == nil && sess != nil {
		if sess.UserID != userID {
			respond.Forbidden(w, r)
			return
		}
		h.tearDown(ctx, sess, token)
	}
	respond.NoContent(w)
}

// TerminateSession tears sess down exactly as Stop does — kill ffmpeg (and
// ABR rung children), revoke the segment token, delete the session, wipe its
// directory. Used by the admin Now Playing stop (POST /sessions/{id}/stop),
// which does its own authorization and audit logging.
func (h *NativeTranscodeHandler) TerminateSession(ctx context.Context, sess *transcode.Session) {
	h.tearDown(ctx, sess, "")
}

// tearDown executes the kill-revoke-delete-rmrf cleanup for a single
// session. Called by Stop (explicit shutdown) and by the supersede path
// in Start (last-writer-wins). fallbackToken is only consulted when the
// session row has no SegToken stamped on it — older sessions sometimes
// carry the token only in the URL.
func (h *NativeTranscodeHandler) tearDown(ctx context.Context, sess *transcode.Session, fallbackToken string) {
	// Detached from the caller: a cancelled request must not leave the token
	// live and the session in Valkey (see Stop).
	ctx, cancel := teardownContext(ctx)
	defer cancel()
	// Kill FFmpeg immediately if we have an embedded worker reference.
	// For remote workers, the Delete below triggers the worker's heartbeat
	// loop to notice the missing session and kill its own process.
	if h.killer != nil {
		h.killer.KillSession(sess.ID)
	}
	// ABR parents own per-rung child sessions; reap them too.
	if sess.ABR {
		h.cleanupRungChildren(ctx, sess)
	}
	// A VOD-remux parent owns one child run; reap it too.
	if sess.VODRemux {
		h.cleanupVODRemuxChild(ctx, sess)
	}
	revokeToken := sess.SegToken
	if revokeToken == "" {
		revokeToken = fallbackToken
	}
	if revokeToken != "" {
		if err := h.segToken.Revoke(ctx, revokeToken); err != nil {
			h.logger.WarnContext(ctx, "transcode teardown: revoke segment token failed",
				"session_id", sess.ID, "err", err)
		}
	}
	if err := h.sessions.Delete(ctx, sess.ID); err != nil {
		h.logger.WarnContext(ctx, "transcode teardown: delete session failed",
			"session_id", sess.ID, "err", err)
	}
	safeID := filepath.Base(sess.ID)
	// Delay the wipe so any in-flight client prefetches against the
	// just-killed session don't race the rm -rf and 404. The session
	// is already gone from Valkey and the seg token is revoked, so
	// new requests fail at auth — only requests already past auth at
	// this instant are at risk, and 30s is well past their lifetime.
	go func() {
		time.Sleep(30 * time.Second)
		_ = os.RemoveAll(transcode.SessionDir(safeID))
	}()
}

// teardownTimeout bounds a teardown once it no longer ends with the request:
// a few Valkey round trips per session (and per ABR rung).
const teardownTimeout = 10 * time.Second

// teardownContext detaches ctx from its cancellation (keeping its values for
// logging) and bounds it by teardownTimeout — the pattern Start uses to reap
// a session whose client hung up mid-start.
func teardownContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), teardownTimeout)
}

// supersedeUserItem kills any sessions the same user already has running
// for mediaItemID. Matches Plex/Jellyfin: starting playback on a new
// device implicitly stops the old one. Logged so operators can see why a
// player suddenly went dark when a phone took over.
func (h *NativeTranscodeHandler) supersedeUserItem(ctx context.Context, userID, mediaItemID uuid.UUID) {
	prior, err := h.sessions.ListByUserItem(ctx, userID, mediaItemID)
	if err != nil {
		// Best-effort — if the lookup fails the user just ends up with two
		// concurrent sessions, the same as the pre-supersede behavior. Log
		// and let Start proceed.
		h.logger.WarnContext(ctx, "supersede: list prior sessions",
			"user_id", userID, "item_id", mediaItemID, "err", err)
		return
	}
	for i := range prior {
		p := &prior[i]
		h.logger.InfoContext(ctx, "transcode: superseding prior session",
			"superseded_session", p.ID,
			"user_id", userID, "item_id", mediaItemID,
			"client_name", p.ClientName)
		if h.audit != nil {
			actor := userID
			h.audit.Log(ctx, &actor, audit.ActionTranscodeStop, p.ID,
				map[string]any{
					"item_id": mediaItemID.String(),
					"reason":  "superseded",
				}, "")
		}
		h.tearDown(ctx, p, "")
	}
}

// playlistReadyWait bounds how long Playlist waits for a session's worker and
// first segment before answering 503. A var so tests can shorten it.
var playlistReadyWait = 60 * time.Second

const (
	// playlistFetchTimeout bounds the index.m3u8 fetch once seg0 is ready.
	playlistFetchTimeout = 10 * time.Second
	// playlistWriteSlack is how far past playlistReadyWait Playlist moves its
	// write deadline: the last readiness HEAD overrunning the wait (3 s), the
	// index fetch, and writing a few-KB body.
	playlistWriteSlack = 15 * time.Second
)

// Playlist handles GET /api/v1/transcode/sessions/{sid}/playlist.m3u8.
// Validates the segment token, waits for FFmpeg, and serves the rewritten playlist.
func (h *NativeTranscodeHandler) Playlist(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := chi.URLParam(r, "sid")
	token := r.URL.Query().Get("token")

	// Binds the token to the requested session (otherwise a token issued for
	// session A would let the holder fetch any other session's playlist) AND
	// applies the parental gate + usage accrual. The session comes back from
	// the same round trip.
	snaps, ok := h.authorizeSegment(w, r, token, sessionID, sessionID)
	if !ok {
		return
	}
	known := snaps[0]

	// Sanitize sessionID to prevent path traversal.
	sessID := filepath.Base(sessionID)
	sessDir := transcode.SessionDir(sessID)

	// ABR parent: serve the master playlist (instant — no ffmpeg). The
	// per-rung media playlists + on-demand segments are separate routes.
	if known != nil {
		if known.ABR {
			h.serveABRMaster(w, r, &known.Session, token)
			return
		}
		// VOD-remux parent: the plan's complete playlist (instant).
		if known.VODRemux {
			h.serveVODRemuxPlaylist(w, r, &known.Session, token)
			return
		}
	}

	// Resolve the worker address for this session. Once the worker claims the
	// job it stamps WorkerAddr on the session; we use it to proxy requests in
	// multi-instance deployments. In single-instance mode WorkerAddr is still
	// set (to the embedded worker's loopback address), so proxying is used
	// universally and local-disk fallback is only a last resort.
	//
	// The waits below share one playlistReadyWait budget, which is as long as
	// the server's 60 s WriteTimeout (measured from the request headers). So a
	// session that never became ready had its 503 written after the
	// connection's write deadline and the client saw a connection reset
	// instead of the status. Move this response's deadline past the wait.
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Now().Add(playlistReadyWait + playlistWriteSlack))
	}
	var (
		workerAddr string
		stamped    *transcode.Session // the read that found workerAddr
	)
	deadline := time.Now().Add(playlistReadyWait)
	for time.Now().Before(deadline) {
		// The first pass reuses the session the token check read; a live
		// player's re-polls find the worker there and skip the Get.
		var (
			sess *transcode.Session
			err  error
		)
		if known != nil {
			sess, known = &known.Session, nil
		} else {
			sess, err = h.sessions.Get(ctx, sessionID)
		}
		if err == nil && sess.WorkerAddr != "" {
			workerAddr = sess.WorkerAddr
			stamped = sess
			break
		}
		// A MISSING session will never gain a worker address, so waiting the
		// full 60 s is pure cost: it used to run ~600 Valkey GETs and hold the
		// request open for the entire write timeout. That state is reachable
		// on demand — the progress-beacon stop path deletes the session while
		// its segment token stays valid — which made this the one handler that
		// could pin a request with unbounded concurrency. Fail fast; a session
		// that genuinely has not been created yet returns a different error.
		if errors.Is(err, valkey.ErrNotFound) {
			http.Error(w, "session not found", http.StatusNotFound)
			return
		}
		select {
		case <-ctx.Done():
			http.Error(w, "request cancelled", http.StatusServiceUnavailable)
			return
		case <-time.After(100 * time.Millisecond):
		}
	}

	// Determine segment file shape from session metadata. HEVC and AV1
	// output use fMP4 (.m4s); MPEG-TS sessions use .ts. Both layouts
	// are single-rendition muxed (audio + video in one segment file),
	// so the only difference is the file extension.
	//
	// The extension comes from transcode.VideoOutput, the same type the worker
	// derives the real filenames from. Waiting on the wrong extension here
	// doesn't 404 — it hangs until the readiness timeout and the client never
	// gets a playlist.
	//
	// The worker stamps its output flags in the same write as WorkerAddr
	// (SetWorkerInfo), so the read that found the address already holds them.
	segExt := ".ts"
	if stamped != nil {
		segExt = stamped.VideoOutput().SegExt()
	} else if sess, err := h.sessions.Get(ctx, sessionID); err == nil {
		segExt = sess.VideoOutput().SegExt()
	}
	seg0Name := "seg00000" + segExt
	seg1Name := "seg00001" + segExt

	// Wait for seg0 to land — that's the minimum a client needs to start
	// playback. Once it's ready, briefly wait for seg1 so HLS.js has 2
	// entries on its first playlist parse — but cap that wait tightly.
	// seg0-only is already enough for HLS.js to begin fetching, and on a
	// slow first segment (Turing CUDA warmup, large remux, paced readrate)
	// seg1 can lag seg0 by 10 s+; a generous grace adds that lag straight
	// onto every transcode's start latency (measured: a 4K HDR start blocked
	// ~20 s on QA — ~11 s to seg0 plus the full 10 s grace waiting on a
	// lagging seg1). A 2 s cap still covers the fast-GPU case (seg1 lands
	// ~1 s after seg0, as on the local 5080) without penalising slow ones:
	// they return seg0-only and HLS.js picks up seg1 on its next poll.
	//
	// Each poll iteration stamps TouchActivity on the session so the
	// worker's supervisor doesn't reap an actively-waiting client as
	// "idle." Without this stamp the supervisor sees LastActivityAt=0,
	// uses CreatedAt as the anchor, and kills the session at the 60 s
	// mark even though the client (this handler) is blocked in the
	// loop below.
	const seg1ExtraGrace = 2 * time.Second
	haveSeg0 := false
	var seg1Deadline time.Time
	for time.Now().Before(deadline) {
		if !haveSeg0 {
			if workerReady(ctx, workerAddr, sessID, seg0Name, filepath.Join(sessDir, seg0Name)) {
				haveSeg0 = true
				seg1Deadline = time.Now().Add(seg1ExtraGrace)
			}
		} else {
			if !time.Now().Before(seg1Deadline) ||
				workerReady(ctx, workerAddr, sessID, seg1Name, filepath.Join(sessDir, seg1Name)) {
				break
			}
		}
		h.sessions.TouchActivity(ctx, sessionID)
		select {
		case <-ctx.Done():
			http.Error(w, "request cancelled", http.StatusServiceUnavailable)
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !haveSeg0 {
		// Never produced anything in the window. ffmpeg likely died on
		// input open (bad path, corrupt source, encoder init failure).
		// Surface 503 so the player can show a useful error instead of
		// hanging on a stale playlist URL.
		http.Error(w, "playlist not ready", http.StatusServiceUnavailable)
		return
	}

	// Bounded well inside playlistWriteSlack (workerClient's own timeout is
	// 30 s) so the response still lands before the extended write deadline.
	fetchCtx, cancel := context.WithTimeout(ctx, playlistFetchTimeout)
	defer cancel()
	data, err := fetchFromWorker(fetchCtx, workerAddr, sessID, "index.m3u8", filepath.Join(sessDir, "index.m3u8"))
	if err != nil {
		http.Error(w, "playlist not ready", http.StatusServiceUnavailable)
		return
	}

	rewritten := rewritePlaylist(data, sessionID, token, h.segBase())
	w.Header().Set("Content-Type", "application/x-mpegURL")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_, _ = w.Write(rewritten)
}

// authorizeSegmentToken validates a segment token against the session it must
// be bound to, then applies the parental watch-limit gate and accrues usage
// for the owning user. Returns false having written the response on failure.
//
// EVERY live-delivery entry point must go through this. The gate used to run
// only in Start, and the live playlist/segment handlers threw away the userID
// Validate hands back — so live HLS was the one playback path with neither a
// gate nor accrual, while direct play, download, live TV and static ABR all
// had both. Two consequences, and the second is the worse one: a session begun
// inside the allowed window kept serving segments indefinitely after it
// closed (each fetch also stamping TouchActivity, so the idle reaper never
// fired), and because nothing ever accrued, the daily-minutes budget sat at
// zero forever — so it was never reached on any later day either. The comment
// on the direct-play gate puts it best: a control a client can decline to
// trigger is not a control.
//
// The per-request cost is bounded by the same short-TTL read memo the store is
// wrapped in (newWatchLimitMemo), which is what made gating the hot static
// rung routes acceptable there.
func (h *NativeTranscodeHandler) authorizeSegmentToken(
	w http.ResponseWriter, r *http.Request, token, sessionID string,
) bool {
	_, ok := h.authorizeSegment(w, r, token, sessionID)
	return ok
}

// authorizeSegment is authorizeSegmentToken for a handler that also needs
// sessions the request names (read): they come back from the same Valkey
// round trip as the token check, one entry per ID, nil for a session that is
// gone. Reading them there rather than with a Get afterwards is what keeps a
// plain segment fetch at two round trips (rate limit + this) instead of
// eight: the token check alone was three, and the session read a fourth.
func (h *NativeTranscodeHandler) authorizeSegment(
	w http.ResponseWriter, r *http.Request, token, sessionID string, read ...string,
) ([]*transcode.SessionSnapshot, bool) {
	ctx := r.Context()
	acc, err := h.segToken.Authorize(ctx, token, sessionID, read...)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	if watchLimitBlocks(w, r, h.watchLimit, h.logger, acc.UserID) {
		return nil, false
	}
	if h.accruer != nil {
		h.accruer.Tick(ctx, h.logger, acc.UserID)
	}
	return acc.Sessions, true
}

// Segment handles GET /api/v1/transcode/sessions/{sid}/seg/{name}.
func (h *NativeTranscodeHandler) Segment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := chi.URLParam(r, "sid")
	segName := chi.URLParam(r, "name")
	token := r.URL.Query().Get("token")

	// The session is read in the token check's round trip (authorizeSegment).
	snaps, ok := h.authorizeSegment(w, r, token, sessionID, sessionID)
	if !ok {
		return
	}
	sess := snaps[0]

	// Prevent path traversal — only allow the bare filename (no slashes or ..).
	segName = filepath.Base(segName)
	if segName == "." || segName == ".." {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	sessID := filepath.Base(sessionID)
	sessDir := transcode.SessionDir(sessID)
	localPath := filepath.Join(sessDir, segName)

	// Look up the worker that owns this session and proxy to its segment server.
	var workerAddr string
	if sess != nil {
		workerAddr = sess.WorkerAddr
	}

	// Stamp client-side activity. Lets the worker's idle-kill loop
	// distinguish "client still consuming" from "client crashed." A
	// browser tab closed without firing DELETE leaves the session
	// alive otherwise, and ffmpeg keeps encoding for the full 4 h
	// session TTL — wasting GPU + filling disk with segments nobody
	// will ever fetch. Throttled to one write per few seconds
	// (StampActivity); a session that is gone has nothing to stamp.
	h.sessions.StampActivity(ctx, sess)

	if workerAddr != "" {
		proxyWorkerFile(w, r, workerAddr, sessID, segName)
		return
	}
	// Fallback: local disk (worker not yet stamped or same-machine embedded worker).
	http.ServeFile(w, r, localPath)
}

// workerReady returns true if the named file is available — either via a HEAD
// request to the worker's segment server or by stat-ing the local path. An
// empty one isn't: ffmpeg creates init.mp4 a moment before it fills it, and a
// player that asked right at the start got nothing.
//
// Each call is bounded by a 3 s sub-context so a hung worker can't defeat
// the playlist endpoint's overall 60 s deadline. Without this cap, a
// single workerReady call could block on `workerClient.Timeout=30s` and
// push the handler's return to 60+30 = 90 s — long enough that the
// browser keeps the spinner up and the user perceives "hangs forever"
// rather than "errored quickly." Returning false on a per-call timeout
// is correct because the next iteration of the polling loop will retry,
// up to the outer deadline.
func workerReady(ctx context.Context, workerAddr, sessID, name, localPath string) bool {
	if workerAddr != "" {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		url := workerURL(workerAddr, "/segments/"+sessID+"/"+name)
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
		if err != nil {
			return false
		}
		authWorkerReq(req)
		resp, err := workerClient.Do(req)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK && resp.ContentLength != 0
	}
	st, err := os.Stat(localPath)
	return err == nil && st.Size() > 0
}

// maxPlaylistBytes caps the playlist/metadata body read from the worker. Real
// HLS playlists are well under 100 KB; this prevents a compromised or buggy
// worker from exhausting memory on the API process.
const maxPlaylistBytes = 5 << 20 // 5 MiB

// workerSegToken authenticates segment/seghead proxy requests to a worker's
// segment HTTP server. Set once at startup from SECRET_KEY (see
// transcode.SegmentProxyToken). Empty = no header (tests / unset key).
var workerSegToken string

// SetWorkerSegToken installs the worker segment-proxy bearer.
func SetWorkerSegToken(t string) { workerSegToken = t }

// authWorkerReq attaches the segment-proxy bearer so an unauthenticated peer
// on the network can't fetch in-progress segments directly from a worker.
func authWorkerReq(req *http.Request) {
	if workerSegToken != "" {
		req.Header.Set("Authorization", "Bearer "+workerSegToken)
	}
}

// fetchFromWorker retrieves file content from the worker's segment server or
// falls back to reading from the local filesystem.
func fetchFromWorker(ctx context.Context, workerAddr, sessID, name, localPath string) ([]byte, error) {
	if workerAddr != "" {
		url := workerURL(workerAddr, "/segments/"+sessID+"/"+name)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		authWorkerReq(req)
		resp, err := workerClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		// A non-200 body is an ERROR PAGE, not the file. This used to return
		// it as content, so a worker's "503 segment not ready" (or a 401 from
		// a token mismatch) was rewritten by the playlist pipeline and served
		// to the player as a 200 m3u8 whose body was an error string — the
		// player then failed parsing with no hint of the real cause.
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			return nil, fmt.Errorf("worker %s returned %d for %s/%s: %s",
				workerAddr, resp.StatusCode, sessID, name, strings.TrimSpace(string(body)))
		}
		return io.ReadAll(io.LimitReader(resp.Body, maxPlaylistBytes))
	}
	return os.ReadFile(localPath)
}

// proxyWorkerFile streams a file from the worker's segment HTTP server to the
// client. Used for segment (.ts) requests in multi-instance deployments.
func proxyWorkerFile(w http.ResponseWriter, r *http.Request, workerAddr, sessID, name string) {
	url := workerURL(workerAddr, "/segments/"+sessID+"/"+name)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, url, nil)
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	authWorkerReq(req)
	resp, err := workerClient.Do(req)
	if err != nil {
		http.Error(w, "segment unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		// Pass the worker's status through with an HONEST message. Everything
		// used to be labelled "segment not found" regardless, so a transient
		// "still encoding" was indistinguishable from a genuinely missing
		// segment both to the player and to whoever was reading the logs.
		if resp.StatusCode == http.StatusServiceUnavailable {
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				w.Header().Set("Retry-After", ra)
			}
			http.Error(w, "segment not ready", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "segment not found", resp.StatusCode)
		return
	}
	// Set Content-Type based on segment format.
	ct := "video/MP2T"
	if strings.HasSuffix(name, ".m4s") || strings.HasSuffix(name, ".mp4") {
		ct = "video/mp4"
	}
	w.Header().Set("Content-Type", ct)
	_, _ = io.Copy(w, resp.Body)
}

// sanitizePathComponent strips directory traversal from a path component.
// Used on session IDs and segment names before joining into filesystem paths.
// Normalizes backslashes to forward slashes so Windows-style traversal
// attempts are caught on non-Windows hosts.
func sanitizePathComponent(s string) string {
	return filepath.Base(strings.ReplaceAll(s, `\`, `/`))
}

// publicSeg prefixes a relative transcode URL with the configured public segment
// base URL (PUBLIC_SEGMENT_BASE_URL) when set, so the bandwidth-heavy segment /
// rung-playlist traffic can be routed to a direct host that bypasses a CDN/tunnel
// while the API and UI stay on the main host. Empty base → path unchanged
// (same-origin). A trailing slash on base is tolerated.
func publicSeg(base, path string) string {
	if base == "" {
		return path
	}
	return strings.TrimRight(base, "/") + path
}

// segBase returns the configured public segment base URL, or "" when no config
// is wired (e.g. test handlers) or the split is disabled. Keeps the URL builders
// nil-safe — see publicSeg / PUBLIC_SEGMENT_BASE_URL.
func (h *NativeTranscodeHandler) segBase() string {
	if h.cfg == nil {
		return ""
	}
	return h.cfg.PublicSegmentBaseURL
}

// rewritePlaylist rewrites segment URIs in an HLS playlist to API paths with the
// auth token embedded, so HLS.js can request them without extra config. Handles
// both MPEG-TS (.ts) and fMP4 (.m4s / init.mp4) segment references. When baseURL
// is non-empty, segment URLs are made absolute against it (see publicSeg) so the
// heavy segment fetches can ride a direct/CDN host while the manifest — which
// the player re-polls from the main host — stays where it was served.
func rewritePlaylist(data []byte, sessionID, token, baseURL string) []byte {
	var buf bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		// Rewrite segment file references: .ts (MPEG-TS) and .m4s/.mp4 (fMP4).
		if !strings.HasPrefix(line, "#") &&
			(strings.HasSuffix(line, ".ts") || strings.HasSuffix(line, ".m4s") || strings.HasSuffix(line, ".mp4")) {
			name := filepath.Base(line)
			line = publicSeg(baseURL, fmt.Sprintf("/api/v1/transcode/sessions/%s/seg/%s?token=%s",
				sessionID, name, token))
		}
		// Rewrite #EXT-X-MAP URI (fMP4 init segment).
		if strings.HasPrefix(line, "#EXT-X-MAP:URI=") {
			// Format: #EXT-X-MAP:URI="init.mp4"
			name := strings.TrimPrefix(line, "#EXT-X-MAP:URI=")
			name = strings.Trim(name, "\"")
			name = filepath.Base(name)
			line = fmt.Sprintf("#EXT-X-MAP:URI=\"%s\"", publicSeg(baseURL, fmt.Sprintf("/api/v1/transcode/sessions/%s/seg/%s?token=%s",
				sessionID, name, token)))
		}
		buf.WriteString(line + "\n")
	}
	return buf.Bytes()
}

// dvConvertAvailable reports whether a profile 7 file could be converted to
// Dolby Vision 8.1 for this client: it takes 8.1 but not 7, and a worker has
// the conversion. The fleet is asked only for such a file, so other decisions
// don't touch the registry.
// dvTonemapAvailable reports whether file is Dolby Vision profile 5 and a
// worker can tone-map it to SDR with its metadata applied
// (WorkerFeatureDVTonemap). Without one, profile 5 is only ever copied, for a
// client that decodes it.
func (h *NativeTranscodeHandler) dvTonemapAvailable(ctx context.Context, file *media.File) bool {
	return h.sessions != nil && transcode.DVProfileKey(*file) == "5" &&
		h.sessions.FleetHasFeature(ctx, transcode.WorkerFeatureDVTonemap)
}

func (h *NativeTranscodeHandler) dvConvertAvailable(ctx context.Context, file *media.File, caps transcode.ClientCapabilities) bool {
	if h.sessions == nil || transcode.DVProfileKey(*file) != "7" ||
		caps.SupportsDVProfile("7") || !caps.SupportsDVProfile("8.1") {
		return false
	}
	return h.sessions.FleetHasFeature(ctx, transcode.WorkerFeatureDolbyVision) &&
		h.sessions.FleetHasFeature(ctx, transcode.WorkerFeatureDVConvert)
}
