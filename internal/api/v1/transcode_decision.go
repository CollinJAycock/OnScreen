package v1

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/transcode"
)

// playbackDecisionResponse tells the client how to play a file: play it
// directly, remux the container only, or transcode. The client maps the
// decision onto its existing playback paths — directPlay → the direct file
// URL; directStream → a video-copy (remux) transcode; transcode → a full
// transcode. Centralizing the decision here (was: each client deciding
// locally) is Phase 2 of docs/capability-profiles.md.
type playbackDecisionResponse struct {
	// Decision: directPlay | directStream | transcode | unsupported | damaged.
	// unsupported = content the server refuses to transcode for this client
	// (Dolby Vision); damaged = the integrity probe marked the file's
	// bitstream undecodable — no playback path exists on any client.
	Decision string `json:"decision"`
	FileID   string `json:"file_id"` // the file the decision applies to
	// Reason is set when the server overrode a capability verdict:
	// remote_bitrate_limit (or user_bitrate_limit) = the client is outside
	// the home network and the source exceeds its streaming cap, so it must
	// transcode. Additive — clients that ignore it just see "transcode".
	// optimized_version = the source would need a transcode, and the server
	// chose a pre-made optimized version instead (OptimizedVersion); only
	// ever sent to a client that declared optimized=1.
	Reason string `json:"reason,omitempty"`
	// MaxBitrateKbps is the cap the transcode will be held to, with Reason.
	MaxBitrateKbps int `json:"max_bitrate_kbps,omitempty"`
	// OptimizedVersion, with reason optimized_version and decision
	// directPlay, is the version to play from its stream_url. file_id stays
	// the source's.
	OptimizedVersion *OptimizedVersionJSON `json:"optimized_version,omitempty"`
	// SourceDecision / SourceReason are the verdict for the source file
	// itself when an optimized version replaced it — what the client falls
	// back to if it can't play the version (e.g. a non-default audio track,
	// which the version doesn't carry).
	SourceDecision string `json:"source_decision,omitempty"`
	SourceReason   string `json:"source_reason,omitempty"`
	// NightMode says a stream started with night_mode will have its sound
	// filtered (request night_mode). Absent when it won't: nothing to filter,
	// or no worker that can, and the verdict is the ordinary one.
	NightMode bool `json:"night_mode,omitempty"`
}

// Decision handles POST /api/v1/items/{id}/playback-decision. It resolves the
// client's capability profile (X-Client-Capabilities header, legacy booleans
// folded in) and the target file, then returns the server-authoritative play
// decision from transcode.Decide. Read-only and cheap — no session, no worker;
// the subsequent transcode-start re-runs all validation. The optional request
// body mirrors transcode-start (file_id + legacy supports_* flags) so a client
// can select a specific file and stay back-compatible.
func (h *NativeTranscodeHandler) Decision(w http.ResponseWriter, r *http.Request) {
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

	// Body is optional — capabilities normally arrive in the header. Tolerate
	// an empty/missing/garbage body rather than 400ing a header-only request.
	var body transcodeStartRequest
	_ = json.NewDecoder(r.Body).Decode(&body)

	// Exactly Start's gates and file selection, so this can't answer
	// directPlay for a play Start (or the stream) would refuse — a profile
	// outside its allowed hours, or one an admin just stopped.
	target, ok := h.resolvePlaybackTarget(w, r, claims, itemID, body.FileID)
	if !ok {
		return
	}
	file, parts := target.file, target.parts

	// Fill metadata a scan left NULL before deciding — the same lazy re-probe
	// Start runs. Without it a video row with a lost VideoCodec read as
	// "audio-only", skipped the video capability check entirely, and this
	// endpoint handed out directPlay for video the client can't decode; the
	// client then trusted the verdict over its own heuristics.
	if err := h.lazyReprobe(ctx, file); err != nil {
		h.failSourceCheck(w, r, file, err)
		return
	}
	// The other parts get Start's container gate too; a damaged one damages
	// the movie.
	damagedPart := false
	for _, p := range sessionSources(file, parts) {
		if err := h.refuseReferenceContainer(ctx, p); err != nil {
			h.failSourceCheck(w, r, p, err)
			return
		}
		if p.IntegrityStatus == media.IntegrityDamaged {
			damagedPart = true
		}
	}

	// An admin-set concurrent-stream limit, counting direct plays: refuse
	// here, before the client starts a stream the server would cut off.
	if h.streamLimit.Blocks(w, r, streamRequest{
		user: claims.UserID, clientIP: canonicalIP(audit.ClientIP(r)), item: itemID,
	}) {
		return
	}

	var userCaps StreamCaps
	if h.userCaps != nil {
		userCaps, _ = h.userCaps.GetStreamCaps(ctx, claims.UserID)
	}
	there := h.placeFor(ctx, file, parts)
	caps, hasProfile := clientCaps(r, body)
	// The viewer's resolution ceiling (quality profile) bounds the verdict
	// like a display that can't show more.
	caps = userCaps.Quality.applyTo(caps)
	serverCaps := transcode.ServerCaps{
		MaxHeight: h.cfg.TranscodeMaxHeight,
		DVConvert: h.dvConvertAvailable(ctx, file, caps),
		DVTonemap: h.tonemapsDV5(ctx, file, there),
	}
	decision := transcode.Decide(*file, caps, serverCaps)
	if parts != nil {
		// Never directPlay: one file is one part. The session concatenates
		// them (see transcode.ForStack).
		decision = transcode.ForStack(decision, *file)
		if damagedPart {
			decision = transcode.DecisionDamaged
		}
	}

	// Night mode: the server filters the sound, so the original file is never
	// the answer. Same rule as a stacked movie: a remux when the video can be
	// copied into HLS, else a transcode.
	nightMode := body.NightMode && h.nightModeAvailable(ctx, file)
	if nightMode {
		decision = transcode.ForStack(decision, *file)
	}

	// Internet streaming limit: a remote client (judged from the trusted
	// client IP) must not direct-play or remux a source above its cap — the
	// verdict becomes transcode and Start clamps the output to the cap. LAN
	// clients are untouched.
	var reason string
	var capKbps int
	var bc streamCap
	if decision == transcode.DecisionDirectPlay || decision == transcode.DecisionDirectStream ||
		(caps.AcceptsOptimized && wantsOptimized(decision)) {
		bc = resolveStreamCap(ctx, userCaps, h.remotePolicy, audit.ClientIP(r), file)
		if decision != transcode.DecisionTranscode {
			if why, ok := remoteDecisionOverride(bc, file); ok {
				decision, reason, capKbps = transcode.DecisionTranscode, why, bc.Kbps
			}
		}
		// The viewer's own quality profile, on any network: a direct play
		// over their video (or, for music, audio) bitrate transcodes.
		bc = bc.withQuality(userCaps.Quality, file)
		if decision != transcode.DecisionTranscode && userCaps.Quality.overQuality(file) {
			decision, reason, capKbps = transcode.DecisionTranscode, ReasonQualityProfile, bc.Kbps
		}
	}

	// A linked server's title that the line is too slow for: that server converts it.
	if there != nil && there.slow && (decision == transcode.DecisionDirectPlay || decision == transcode.DecisionDirectStream) {
		decision, reason, capKbps = transcode.DecisionTranscode, ReasonLinkSpeed, there.kbps
	}

	// Optimized version: a client that declared optimized=1 and would now
	// transcode gets a pre-made version that fits its profile and its
	// bitrate cap, played directly, instead. The source's own verdict rides
	// along for the client's fallback.
	var optimized *OptimizedVersionJSON
	var sourceDecision, sourceReason string
	// Not in night mode: a version is played as it is, sound included.
	if nightMode {
		caps.AcceptsOptimized = false
	}
	if v := h.optimizedChoice(ctx, itemID, file, decision, caps, serverCaps, bc.Kbps); v != nil {
		ov := toOptimizedVersionJSON(*v, h.tokens, claims)
		optimized = &ov
		sourceDecision, sourceReason = decision.String(), reason
		decision, reason, capKbps = transcode.DecisionDirectPlay, ReasonOptimizedVersion, 0
	}

	h.logger.DebugContext(ctx, "playback decision",
		"item_id", itemID, "file_id", file.ID, "decision", decision.String(), "reason", reason,
		"optimized", optimized != nil,
		"profile_header", hasProfile, "max_audio_channels", caps.MaxAudioChannels,
		"supports_hevc", caps.SupportsHEVC, "supports_av1", caps.SupportsAV1)
	// Echo the resolved profile for debugging (same header transcode-start sets).
	w.Header().Set("X-OnScreen-Client-Caps", fmt.Sprintf(
		"profile=%t;hevc=%t;av1=%t;maxAudioChannels=%d;maxW=%d;maxH=%d;maxBitDepth=%d",
		hasProfile, caps.SupportsHEVC, caps.SupportsAV1, caps.MaxAudioChannels,
		caps.MaxWidth, caps.MaxHeight, caps.MaxVideoBitDepth))

	// respond.Success wraps in the standard {"data": ...} envelope that every
	// client's ApiResponse<T> parser expects — using respond.JSON here (raw body)
	// made all clients fail to parse and silently fall back to local decisions.
	respond.Success(w, r, playbackDecisionResponse{
		Decision:         decision.String(),
		FileID:           file.ID.String(),
		Reason:           reason,
		MaxBitrateKbps:   capKbps,
		OptimizedVersion: optimized,
		SourceDecision:   sourceDecision,
		SourceReason:     sourceReason,
		NightMode:        nightMode && playable(decision),
	})
}
