package v1

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/transcode"
	"github.com/onscreen/onscreen/internal/valkey"
)

// On-demand adaptive-bitrate HLS (the Jellyfin model). The parent
// session runs no ffmpeg: playlist.m3u8 serves a master listing the
// ladder, each variant's media playlist is SERVER-PREDICTED from the
// source duration (so every rung shares one segment timeline), and a
// segment request transcodes that rung ON DEMAND, seeking ffmpeg to the
// requested segment's offset. At most one rung is actively encoding (the
// one the player is fetching); the others idle out via the worker's
// activity-based reaper. Reuses BuildHLS + the worker + the segment
// proxy — no encode-pipeline changes.
//
// Rungs are addressed by their Label ("1080p"); the child transcode
// session for a rung is keyed "{parentID}-r{label}".

// abrChildLocks serializes create/restart of a given rung child so two
// concurrent segment fetches don't both spawn an ffmpeg. This per-process
// mutex is the fast path: same-instance contenders queue here without a
// Valkey round trip each. Segment requests for one session aren't pinned to
// an instance, so a replicated API tier also needs the cross-instance lock
// layered on top of it (WithABRLock → lockRungChild).
//
// Stop and the progress beacon drop a session's entries explicitly
// (cleanupRungChildren, releaseABRChildLocks), but a session can also end
// without either running here: it idles out of Valkey by TTL (tab or TV
// closed, no DELETE), or another replica handles its stop. Those entries are
// swept instead: abrChildLocks.lock drops, at most once a minute, every
// unheld entry nobody has locked for abrLockIdleTTL, the way abrHeads ages out
// its entries.
var abrChildLocks abrLockMap

// abrLockIdleTTL is how long an unheld rung lock may go unused before the
// sweep drops it: the transcode session TTL, so a child whose session is still
// alive in Valkey keeps its entry. Dropping one early is harmless anyway — the
// next lock call recreates it (see abrLockMap.lock).
const abrLockIdleTTL = 4 * time.Hour

// abrLockSweepEvery bounds how often abrLockMap.lock walks the maps.
const abrLockSweepEvery = time.Minute

type abrChildMutex struct {
	mu       sync.Mutex
	lastUsed atomic.Int64 // UnixNano of the last lock call
}

// abrLockMap is the per-child mutex map with an idle sweep.
type abrLockMap struct {
	m         sync.Map // childID -> *abrChildMutex
	lastSweep atomic.Int64
}

// lock takes childID's in-process mutex and returns its unlock.
func (l *abrLockMap) lock(childID string, now time.Time) (unlock func()) {
	l.sweep(now)
	for {
		v, _ := l.m.LoadOrStore(childID, &abrChildMutex{})
		e := v.(*abrChildMutex)
		e.lastUsed.Store(now.UnixNano())
		e.mu.Lock()
		// The sweep (or a Delete) may have dropped this entry between
		// LoadOrStore and Lock; a later caller then gets a fresh mutex, which
		// holding this orphan would not exclude. Retry against the map.
		if cur, ok := l.m.Load(childID); ok && cur == v {
			return e.mu.Unlock
		}
		e.mu.Unlock()
	}
}

// Delete drops childID's entry (its session is being torn down).
func (l *abrLockMap) Delete(childID string) { l.m.Delete(childID) }

// len counts the entries (tests).
func (l *abrLockMap) len() int {
	n := 0
	l.m.Range(func(_, _ any) bool { n++; return true })
	return n
}

// sweep drops idle entries, at most once per abrLockSweepEvery. A mutex is
// only dropped while the sweep itself holds it (TryLock), so a holder is never
// left sharing its child with a fresh mutex. It also drops abrLastRestart
// stamps older than abrMinRestartInterval: claimForcedRestart treats those
// exactly like a missing stamp.
func (l *abrLockMap) sweep(now time.Time) {
	last := l.lastSweep.Load()
	if now.UnixNano()-last < int64(abrLockSweepEvery) || !l.lastSweep.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	idleCutoff := now.Add(-abrLockIdleTTL).UnixNano()
	l.m.Range(func(k, v any) bool {
		e := v.(*abrChildMutex)
		if e.lastUsed.Load() < idleCutoff && e.mu.TryLock() {
			l.m.CompareAndDelete(k, v)
			e.mu.Unlock()
		}
		return true
	})
	abrLastRestart.Range(func(k, v any) bool {
		if t, ok := v.(time.Time); !ok || now.Sub(t) >= abrMinRestartInterval {
			abrLastRestart.CompareAndDelete(k, v)
		}
		return true
	})
}

// abrLastRestart stamps the last FORCED restart per child ID, so a client
// cannot span-kill encodes by alternating segment indices. Cleared alongside
// the child's lock in abrForget, and stale stamps are swept with the locks.
// With WithABRLock the stamp lives in Valkey instead (abrRestartKey), so the
// floor holds across API instances.
var abrLastRestart sync.Map // childID -> time.Time

// Cross-instance rung lock (WithABRLock). The critical section is a few
// Valkey ops plus a kill and a job dispatch — well under a second — so the TTL
// is generous headroom, and the lease renews itself if it ever runs long. The
// wait budget sits under the 10 s segment wait so a request that loses the race
// still has time to find the winner's segments.
const abrLockTTL = 15 * time.Second

var abrLockWait = 8 * time.Second // var so tests can shorten it

func abrLockKey(childID string) string    { return "transcode:abrlock:" + childID }
func abrRestartKey(childID string) string { return "transcode:abrrestart:" + childID }

// WithABRLock makes rung-child create/restart exclusive across API instances
// through a Valkey lease, on top of the in-process mutex. Without it the lock
// is per-process — correct for a single API instance only.
func (h *NativeTranscodeHandler) WithABRLock(v *valkey.Client) *NativeTranscodeHandler {
	h.abrLock = v
	return h
}

// lockRungChild takes the per-child lock: the in-process mutex first, then the
// Valkey lease when configured. ok=false means another instance held the lease
// for the whole wait budget — it is (re)starting this very child, so the
// caller must not start a second one; it falls through to waiting for the
// winner's segments. A Valkey error fails open to the in-process lock alone
// (logged): a rare duplicate encode beats refusing playback while Valkey is
// degraded, and the incarnation scheme keeps a duplicate's files apart.
func (h *NativeTranscodeHandler) lockRungChild(ctx context.Context, childID string) (unlock func(), ok bool) {
	muUnlock := abrChildLocks.lock(childID, time.Now())
	if h.abrLock == nil {
		return muUnlock, true
	}
	lease, err := h.abrLock.Lock(ctx, abrLockKey(childID), abrLockTTL, abrLockWait)
	switch {
	case err == nil:
		return func() {
			relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			_ = lease.Release(relCtx)
			cancel()
			muUnlock()
		}, true
	case errors.Is(err, valkey.ErrLockTimeout), ctx.Err() != nil:
		muUnlock()
		return nil, false
	default:
		h.logger.WarnContext(ctx, "abr rung lock unavailable; using in-process lock only",
			"child", childID, "err", err)
		return muUnlock, true
	}
}

// claimForcedRestart applies abrMinRestartInterval to a forced restart and
// stamps it, reporting whether the restart may go ahead. Called under the rung
// lock. With Valkey the check and the stamp are one SET NX PX shared by every
// instance; on a Valkey error it falls back to the in-process stamp.
func (h *NativeTranscodeHandler) claimForcedRestart(ctx context.Context, childID string) bool {
	if h.abrLock != nil {
		fresh, err := h.abrLock.SetNX(ctx, abrRestartKey(childID), "1", abrMinRestartInterval)
		if err == nil {
			return fresh
		}
	}
	if last, ok := abrLastRestart.Load(childID); ok {
		if t, _ := last.(time.Time); time.Since(t) < abrMinRestartInterval {
			return false
		}
	}
	abrLastRestart.Store(childID, time.Now())
	return true
}

// abrMinRestartInterval floors the gap between forced restarts of one child.
// Comfortably above human scrub cadence and far below the cost of an encode
// respawn, so legitimate seeking never notices it.
const abrMinRestartInterval = 2 * time.Second

// startABR creates an ABR parent session (no ffmpeg) and responds with
// the master playlist URL. Called from Start when ABR is enabled, the
// decision is a full re-encode, and the source has a usable ladder.
func (h *NativeTranscodeHandler) startABR(
	w http.ResponseWriter, r *http.Request,
	sessionID, segTok, sourceURL string, userID, itemID uuid.UUID,
	file *media.File, ladder []transcode.Rendition,
	audioStreamIndex, audioChannels int, needsToneMap bool, codec string, positionMS int64,
	maxSessionsPerUser int,
	// decorate stamps display-only attribution (client IP, transcode
	// reasons — see sessionPlaybackMeta) on the parent before it is stored.
	decorate ...func(*transcode.Session),
) {
	ctx := r.Context()
	sess := transcode.Session{
		ID:          sessionID,
		UserID:      userID,
		MediaItemID: itemID,
		FileID:      file.ID,
		Decision:    "transcode",
		FilePath:    file.FilePath,
		// One HTTP source URL for the whole ladder — every rung child reuses
		// it (all rungs read the same source file). See buildSourceURL.
		SourceURL:        sourceURL,
		PositionMS:       positionMS,
		CreatedAt:        time.Now(),
		ClientName:       "OnScreenWeb",
		SegToken:         segTok,
		ABR:              true,
		ABRRenditions:    ladder,
		DurationMS:       *file.DurationMS,
		AudioStreamIndex: audioStreamIndex,
		AudioChannels:    audioChannels,
		NeedsToneMap:     needsToneMap,
		// HEVC/AV1 ladders are fMP4 (.m4s + init.mp4); H.264 stays mpegts
		// .ts. One codec for the whole ladder, chosen by client capability
		// in Start.
		HEVCOutput: codec == transcode.LadderHEVC,
		AV1Output:  codec == transcode.LadderAV1,
	}
	// Carry the SOURCE codec so rung children can request hardware decode
	// (AV1 NVDEC, opt-in QSV HEVC) — the worker keys decode off the source,
	// and without this the per-rung jobs lose it and fall back to software.
	if file.VideoCodec != nil {
		switch strings.ToLower(*file.VideoCodec) {
		case "hevc", "h265":
			sess.SourceIsHEVC = true
		case "av1":
			sess.SourceIsAV1 = true
		case "h264", "avc", "avc1":
			sess.SourceIsH264 = true
		}
	}
	if file.FrameRate != nil {
		sess.FrameRate = *file.FrameRate
	}
	for _, d := range decorate {
		if d != nil {
			d(&sess)
		}
	}
	if h.audit != nil {
		actor := userID
		h.audit.Log(ctx, &actor, audit.ActionTranscodeStart, sessionID, map[string]any{
			"item_id": itemID.String(),
			"file_id": file.ID.String(),
			"abr":     true,
			"rungs":   len(ladder),
		}, audit.ClientIP(r))
	}
	// Authoritative cap enforcement at write time, same as the single-rendition
	// path. This used to be a plain Create, so the per-user concurrent-stream
	// cap (including an admin-set per-user limit) had NO atomic backstop on the
	// ABR path — only Start's cheap pre-check, which is a check-then-act race
	// that concurrent Starts both pass. Since ABR is the default for a full
	// re-encode, that was the common path.
	if err := h.sessions.CreateWithUserCap(ctx, sess, maxSessionsPerUser); err != nil {
		if errors.Is(err, transcode.ErrUserAtCap) {
			h.logger.WarnContext(ctx, "per-user transcode session cap reached (atomic, abr)",
				"user_id", userID, "cap", maxSessionsPerUser)
			respond.FailN(w, r, http.StatusTooManyRequests, "TOO_MANY_SESSIONS", "error.streamLimit.activeStreams",
				maxSessionsPerUser, nil)
			return
		}
		h.logger.ErrorContext(ctx, "create ABR session", "err", err)
		respond.InternalError(w, r)
		return
	}
	h.logger.InfoContext(ctx, "ABR session created",
		"session_id", sessionID, "rungs", len(ladder),
		"duration_ms", sess.DurationMS, "top_rung", ladder[0].Label)

	// StartOffsetSec is 0, NOT the resume position: it means "the stream's
	// content begins at this offset", and an ABR playlist covers the full
	// timeline from 0 — every rung's predicted playlist starts at the first
	// segment. Reporting positionMS here told the client the whole stream was
	// shifted by the resume point, so the player showed the resume time on the
	// scrubber while actually playing from 0:00, and then saved that phantom
	// position back over the user's real progress. The client resumes on an
	// ABR stream by SEEKING to its requested position, which the full-timeline
	// playlist supports directly.
	respond.Success(w, r, transcodeStartResponse{
		SessionID:      sessionID,
		PlaylistURL:    fmt.Sprintf("/api/v1/transcode/sessions/%s/playlist.m3u8?token=%s", sessionID, segTok),
		Token:          segTok,
		StartOffsetSec: 0,
		// Fixed for the ladder's life: rung children keep the parent's
		// container even when a worker falls back to another encoder
		// (abrIsFMP4 → ForceFMP4).
		SegmentFormat: segmentFormatOf(sess.VideoOutput()),
		FullTimeline:  true,
		NightMode:     sess.NightMode,
		PlaybackRate:  sess.PlaybackRate,
	})
}

// serveABRMaster writes the master playlist for an ABR parent session.
// Called by Playlist when the session is ABR. Instant — no ffmpeg.
func (h *NativeTranscodeHandler) serveABRMaster(w http.ResponseWriter, r *http.Request, sess *transcode.Session, token string) {
	codecs := ""
	if len(sess.ABRRenditions) > 0 {
		topH := sess.ABRRenditions[0].Height // [0] = tallest rung
		// The rungs' level is held to the client's declared one, and their
		// audio may be a passed-through track or E-AC-3 / AC-3 encoded for
		// the receiver: CODECS names both.
		audioCodec := abrAudioCodec(sess)
		levelCap := 0
		switch {
		case sess.AV1Output:
			if sess.OutputLimits != nil {
				levelCap = sess.OutputLimits.AV1Level
			}
			codecs = transcode.MasterCodecs(transcode.LadderAV1, topH, levelCap, audioCodec)
		case sess.HEVCOutput:
			if sess.OutputLimits != nil {
				levelCap = sess.OutputLimits.HEVCLevel
			}
			codecs = transcode.MasterCodecs(transcode.LadderHEVC, topH, levelCap, audioCodec)
		}
	}
	audioKbps := abrAudioKbps(sess)
	master := transcode.BuildMasterPlaylistAudio(sess.ABRRenditions, codecs, audioKbps, func(rd transcode.Rendition) string {
		return publicSeg(h.segBase(), fmt.Sprintf("/api/v1/transcode/sessions/%s/abr/%s/index.m3u8?token=%s", sess.ID, rd.Label, token))
	})
	w.Header().Set("Content-Type", "application/x-mpegURL")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	_, _ = w.Write([]byte(master))
}

// ABRVariantPlaylist serves the server-predicted media playlist for one
// rung. GET /sessions/{sid}/abr/{rung}/index.m3u8 — lists every segment
// for the full duration so the player has the whole timeline up front
// and can switch to / seek within this rung at any point. No ffmpeg runs
// until the player actually fetches a segment.
func (h *NativeTranscodeHandler) ABRVariantPlaylist(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "sid")
	rungLabel := chi.URLParam(r, "rung")
	token := r.URL.Query().Get("token")

	snaps, ok := h.authorizeSegment(w, r, token, sessionID, sessionID)
	if !ok {
		return
	}
	sess := snaps[0]
	if sess == nil || !sess.ABR {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if findRung(sess.ABRRenditions, rungLabel) == nil {
		http.Error(w, "unknown rung", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/x-mpegURL")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	// Streamed, not built: even capped at maxPredictedSegments a playlist is
	// ~13 MB, and building it as a string (then copying it to []byte) held
	// two copies per concurrent GET.
	bw := bufio.NewWriterSize(w, 32<<10)
	if err := writePredictedVariantPlaylist(bw, sess.DurationMS, sess.FrameRate, sessionID, rungLabel, token, abrIsFMP4(&sess.Session), h.segBase()); err == nil {
		_ = bw.Flush()
	}
}

// abrIsFMP4 reports whether the ladder uses fMP4 (.m4s + init.mp4) segments.
// Both HEVC and AV1 rungs do; H.264 uses MPEG-TS .ts.
//
// Delegates so this prediction cannot diverge from what the worker actually
// muxed — see transcode.VideoOutput.
func abrIsFMP4(sess *transcode.Session) bool {
	return sess.VideoOutput().NeedsFMP4()
}

// abrSegExt is the segment file extension for the ladder's codec: fMP4
// (.m4s) for HEVC/AV1, MPEG-TS (.ts) for H.264.
func abrSegExt(fmp4 bool) string {
	if fmp4 {
		return ".m4s"
	}
	return ".ts"
}

// abrSegmentBoundarySec returns the content time (seconds) at which segment
// segIdx begins. ffmpeg forces a keyframe on the first frame whose timestamp
// is >= segIdx*SegmentDuration (force_key_frames expr:gte(t,n_forced*N)), so
// the real boundary is frame-quantized: ceil(segIdx*SegmentDuration*fps)/fps.
// Predicting the same value keeps the advertised timeline and the encoded
// segments aligned to <1 frame. With fps unknown (≤0) we fall back to the
// nominal flat grid.
func abrSegmentBoundarySec(segIdx int, fps float64) float64 {
	segDur := float64(transcode.SegmentDuration)
	if fps <= 0 {
		return float64(segIdx) * segDur
	}
	return math.Ceil(float64(segIdx)*segDur*fps) / fps
}

// predictedSegmentCount returns how many segments the predicted variant
// playlist advertises for this session, i.e. the exclusive upper bound on a
// legitimate global segment index. Returns 0 when the duration is unknown, in
// which case the caller must not bound (a 0 duration is a probe failure, not
// an empty file, and refusing everything would break playback).
//
// The playlist writer loops over exactly this count, so the ceiling can never
// drift from the playlist the client was handed.
func predictedSegmentCount(sess *transcode.Session) int {
	if sess == nil {
		return 0
	}
	return predictedSegmentCountFor(sess.DurationMS, sess.FrameRate)
}

// predictedSegmentCountFor is the number of segments covering durationMS,
// capped at maxPredictedSegments; 0 for an unknown (<=0) duration. Segment i
// is advertised while it starts before the end (segment 0 always) and has a
// positive length: a frame rate under 1/SegmentDuration can quantize two
// boundaries onto one frame, which ends the list, as it always has.
func predictedSegmentCountFor(durationMS int64, fps float64) int {
	if durationMS <= 0 {
		return 0
	}
	total := float64(durationMS) / 1000.0
	for i := range maxPredictedSegments {
		start := abrSegmentBoundarySec(i, fps)
		if i > 0 && start >= total || abrSegmentBoundarySec(i+1, fps) <= start {
			return i
		}
	}
	return maxPredictedSegments
}

// maxPredictedSegments caps the predicted playlist and the segment indices
// the segment handler accepts: at the 4 s segment duration this is over 55
// hours of content, far past any real media file. The duration comes from
// the file's own (scan-time clamped) header, so this cap is what bounds a
// forged one: about 13 MB of playlist at most. It used to bound only the
// count; the playlist builder itself looped until the duration was covered.
const maxPredictedSegments = 50_000

// buildPredictedVariantPlaylist is writePredictedVariantPlaylist into a
// string.
func buildPredictedVariantPlaylist(durationMS int64, fps float64, sid, rung, token string, fmp4 bool, baseURL string) string {
	var b strings.Builder
	_ = writePredictedVariantPlaylist(&b, durationMS, fps, sid, rung, token, fmp4, baseURL)
	return b.String()
}

// writePredictedVariantPlaylist writes a VOD media playlist covering the
// whole source (up to maxPredictedSegments). Segment boundaries are
// frame-quantized to match what ffmpeg will actually cut (see
// abrSegmentBoundarySec); the last segment carries the remainder. Segment
// URIs are global indices the segment handler maps to on-demand transcode
// offsets.
func writePredictedVariantPlaylist(w io.Writer, durationMS int64, fps float64, sid, rung, token string, fmp4 bool, baseURL string) error {
	segDur := transcode.SegmentDuration
	total := float64(durationMS) / 1000.0
	ext := abrSegExt(fmp4)

	if _, err := fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", segDur); err != nil {
		return err
	}
	// fMP4 (HEVC) segments need the shared init segment up front.
	if fmp4 {
		if _, err := fmt.Fprintf(w, "#EXT-X-MAP:URI=\"%s\"\n", publicSeg(baseURL, fmt.Sprintf("/api/v1/transcode/sessions/%s/abr/%s/seg/init.mp4?token=%s", sid, rung, token))); err != nil {
			return err
		}
	}
	for i := range predictedSegmentCountFor(durationMS, fps) {
		start := abrSegmentBoundarySec(i, fps)
		end := min(abrSegmentBoundarySec(i+1, fps), total)
		if _, err := fmt.Fprintf(w, "#EXTINF:%.3f,\n%s\n", end-start,
			publicSeg(baseURL, fmt.Sprintf("/api/v1/transcode/sessions/%s/abr/%s/seg/%d%s?token=%s", sid, rung, i, ext, token))); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "#EXT-X-ENDLIST\n")
	return err
}

// ABRVariantSegment serves one segment of one rung, transcoding it on
// demand. GET /sessions/{sid}/abr/{rung}/seg/{name} — name is "N.ts"
// (H.264), "N.m4s" (HEVC fMP4), or "init.mp4" (the HEVC init segment).
// Ensures a child transcode session for the rung is producing global
// segment N (starting/seeking ffmpeg to its offset when needed), then
// serves it.
func (h *NativeTranscodeHandler) ABRVariantSegment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sessionID := chi.URLParam(r, "sid")
	rungLabel := chi.URLParam(r, "rung")
	name := filepath.Base(chi.URLParam(r, "name"))
	token := r.URL.Query().Get("token")
	childID := abrChildID(sessionID, rungLabel)

	// The parent and the rung child are read in the token check's round trip.
	// known is the child as of that read (nil = none running yet); the steady
	// state — a running child that covers the request — needs no other read.
	snaps, ok := h.authorizeSegment(w, r, token, sessionID, sessionID, childID)
	if !ok {
		return
	}
	parentSnap, known := snaps[0], snaps[1]
	if parentSnap == nil || !parentSnap.ABR {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	parent := &parentSnap.Session
	rung := findRung(parent.ABRRenditions, rungLabel)
	if rung == nil {
		http.Error(w, "unknown rung", http.StatusNotFound)
		return
	}

	// Telemetry: record which rung the player's ABR logic is pulling, and keep
	// the parent's /sessions card live (playback activity rides on the rung
	// children otherwise). Free when the rung is unchanged and the parent's
	// stamp is fresh.
	h.sessions.NoteRendition(ctx, parentSnap, rungLabel)

	ext := abrSegExt(abrIsFMP4(parent))

	// fMP4 init segment is codec config only — position-independent. Ensure a
	// child is running (any offset — a mid-stream child's init is identical)
	// and serve its init.mp4. Passing a real segment index here used to
	// restart a mid-film child from zero on every hls.js quality switch.
	if name == "init.mp4" {
		if !rungChildCovers(known, abrAnySeg) {
			if h.ensureRungChild(ctx, parent, *rung, childID, abrAnySeg, false) {
				tryAgain(w)
				return
			}
		}
		child, ready := h.waitRungSegmentFrom(ctx, childID, "init.mp4", abrColdStartWait, known)
		if !ready {
			http.Error(w, "init not ready", http.StatusServiceUnavailable)
			return
		}
		if child == nil {
			// Re-fetch AFTER the wait so WorkerAddr is the now-stamped value — a
			// cold child stamps it ~1 s in, and serveChildFile uses it to decide
			// proxy-to-worker vs. local disk. (A wait that read the child itself
			// returns the read that found the file, which already is.)
			var err error
			if child, err = h.sessions.GetSnapshot(ctx, childID); err != nil {
				http.Error(w, "init not ready", http.StatusServiceUnavailable)
				return
			}
		}
		h.sessions.StampActivity(ctx, child)
		h.serveChildFile(w, r, &child.Session, childID, "init.mp4")
		return
	}

	globalSeg, err := strconv.Atoi(strings.TrimSuffix(name, ext))
	if err != nil || globalSeg < 0 {
		http.Error(w, "bad segment", http.StatusBadRequest)
		return
	}
	// Reject indices past the end of the media. Any non-negative integer used
	// to be accepted, and an unreachable one is not a cheap 404 — it routes
	// straight into the forced-restart branch below, which kills the running
	// ffmpeg, wipes its directory and dispatches a new job. Alternating an
	// in-range and an out-of-range index therefore span-killed encodes at
	// whatever rate the client could issue requests, across every rung label
	// (separate mutexes) and every permitted parent session. The predicted
	// playlist length is already computed for the variant playlist; reuse it
	// as the ceiling so a bogus index costs a 404 instead of a respawn.
	if total := predictedSegmentCount(parent); total > 0 && globalSeg >= total {
		http.Error(w, "segment out of range", http.StatusNotFound)
		return
	}

	// Create the rung child if absent (ensureRungChild also restarts it when
	// the request is behind its StartSeg). A child the token check already
	// read that covers the request is exactly what ensureRungChild would
	// return for, so it is used as is, without taking the rung lock.
	child := known
	if !rungChildCovers(child, globalSeg) {
		if h.ensureRungChild(ctx, parent, *rung, childID, globalSeg, false) {
			tryAgain(w)
			return
		}
		if child, err = h.sessions.GetSnapshot(ctx, childID); err != nil {
			http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	localSeg := globalSeg - child.StartSeg

	// Restart the encode at this segment unless the running child can serve it
	// promptly — i.e. it's at/before the encode head (already produced) or one
	// of the next few about to be written. A forward seek past the head becomes
	// a ~1 s restart at the target instead of a 30 s wait for a segment that
	// won't land for many seconds. (Backward to before StartSeg was already
	// handled by ensureRungChild above.)
	head := rungHead(ctx, &child.Session, localSeg, ext)
	if !abrReachableSoon(head, localSeg) {
		if h.ensureRungChild(ctx, parent, *rung, childID, globalSeg, true) { // restart at globalSeg
			tryAgain(w)
			return
		}
		if child, err = h.sessions.GetSnapshot(ctx, childID); err != nil {
			http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
			return
		}
		localSeg = 0
	}
	localName := fmt.Sprintf("seg%05d%s", localSeg, ext)

	// Wait for the child to produce the local segment, with a budget matched
	// to what we're waiting FOR. A segment at/behind the encode head should be
	// on disk already (children keep every segment), so a long wait there just
	// delays the recovery restart when the child is actually dead — the case
	// that used to freeze a resume for the full 30 s: an idle-killed child
	// whose session was still in Valkey looked "about to produce" and the
	// handler waited out the whole deadline before restarting. A short-window
	// segment gets a couple of segment-durations; only a cold start earns the
	// full spin-up budget.
	wait := abrColdStartWait
	if head >= 0 {
		wait = abrImminentWait
		if localSeg <= head {
			wait = abrProducedWait
		}
	}
	// A miss means the child died or stalled spinning up; restart once and
	// wait a final time with the full cold-start budget.
	served, ready := h.waitRungSegmentFrom(ctx, childID, localName, wait, child)
	if !ready {
		if h.ensureRungChild(ctx, parent, *rung, childID, globalSeg, true) {
			tryAgain(w)
			return
		}
		if child, err = h.sessions.GetSnapshot(ctx, childID); err != nil {
			http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
			return
		}
		localName = "seg00000" + ext
		if served, ready = h.waitRungSegmentFrom(ctx, childID, localName, abrColdStartWait, child); !ready {
			http.Error(w, "segment not ready", http.StatusServiceUnavailable)
			return
		}
	}

	// Serve from the read that found the file: its WorkerAddr and directory
	// are the ones the readiness check used. Only when that poll couldn't read
	// the child is it re-fetched, so serveChildFile uses the now-stamped
	// WorkerAddr (a cold child's address lands ~1 s after dispatch).
	if served == nil {
		served = child
		if fresh, err := h.sessions.GetSnapshot(ctx, childID); err == nil {
			served = fresh
		}
	}
	h.sessions.StampActivity(ctx, served)
	h.serveChildFile(w, r, &served.Session, childID, localName)
}

// tryAgain has a player ask once more in a moment.
func tryAgain(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	http.Error(w, "segment unavailable", http.StatusServiceUnavailable)
}

// rungChildCovers reports whether child — as already read, nil = none — is a
// child ensureRungChild would keep for a non-forced request at globalSeg: any
// child for abrAnySeg, else one that started at or before globalSeg.
func rungChildCovers(child *transcode.SessionSnapshot, globalSeg int) bool {
	return child != nil && (globalSeg == abrAnySeg || globalSeg >= child.StartSeg)
}

// abrHeadTTL bounds how long rungHead trusts a remembered head.
const abrHeadTTL = 30 * time.Second

// abrHeads remembers the encode head this instance last read for each rung
// child (rungHead). Cleared with the child's locks; entries older than
// abrHeadTTL are ignored and swept.
var abrHeads abrHeadCache

type abrHeadEntry struct {
	dir, addr, ext string // the incarnation directory, worker and extension the head was read for
	head           int
	at             time.Time
}

type abrHeadCache struct {
	mu        sync.Mutex
	m         map[string]abrHeadEntry
	lastSweep time.Time
}

func (c *abrHeadCache) lookup(childID, dir, addr, ext string, now time.Time) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[childID]
	if !ok || e.dir != dir || e.addr != addr || e.ext != ext || now.Sub(e.at) >= abrHeadTTL {
		return -1, false
	}
	return e.head, true
}

func (c *abrHeadCache) store(childID string, e abrHeadEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]abrHeadEntry)
	}
	c.m[childID] = e
	if e.at.Sub(c.lastSweep) >= time.Minute {
		for k, old := range c.m {
			if e.at.Sub(old.at) >= abrHeadTTL {
				delete(c.m, k)
			}
		}
		c.lastSweep = e.at
	}
}

func (c *abrHeadCache) forget(childID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, childID)
}

// rungHead is the child's encode head (segHead) as the reachability check in
// ABRVariantSegment needs it.
//
// Reading the head is a worker HTTP call that lists the child's directory, and
// a rung child keeps every segment of its run, so this was a directory listing
// that grew through the film on every segment fetch. But a run writes its
// segments in order and never removes them while its incarnation lives, so a
// head this instance has already seen at or past localSeg still proves
// localSeg was produced — the same reachable / abrProducedWait answer a fresh
// read would give — and needs no call. Anything past the remembered head asks
// the worker, which is also what moves the memory forward. The wait that
// follows still probes the segment itself, so a directory wiped behind the
// memory is caught there and restarted like a dead child.
func rungHead(ctx context.Context, child *transcode.Session, localSeg int, ext string) int {
	now := time.Now()
	dir := child.DirName()
	if head, ok := abrHeads.lookup(child.ID, dir, child.WorkerAddr, ext, now); ok && localSeg >= 0 && localSeg <= head {
		return head
	}
	head := segHead(ctx, child.WorkerAddr, dir, ext)
	if head >= 0 {
		abrHeads.store(child.ID, abrHeadEntry{dir: dir, addr: child.WorkerAddr, ext: ext, head: head, at: now})
	}
	return head
}

// serveChildFile proxies a rung-child file to the owning worker, or serves it
// from local disk (embedded worker), tagging the content type by extension.
// Both paths address the child's CURRENT incarnation directory — the segment
// server's URL path element and the on-disk name are the same string.
func (h *NativeTranscodeHandler) serveChildFile(w http.ResponseWriter, r *http.Request, child *transcode.Session, childID, name string) {
	if child.WorkerAddr != "" {
		proxyWorkerFile(w, r, child.WorkerAddr, child.DirName(), name)
		return
	}
	switch {
	case strings.HasSuffix(name, ".ts"):
		w.Header().Set("Content-Type", "video/MP2T")
	case strings.HasSuffix(name, ".m4s"), strings.HasSuffix(name, ".mp4"):
		w.Header().Set("Content-Type", "video/mp4")
	}
	http.ServeFile(w, r, filepath.Join(child.Dir(), name))
}

// abrSeekLookahead is how many not-yet-written segments past the encode head
// a request may be before we treat it as a seek and restart. It absorbs a
// player buffering a few segments ahead of a ~realtime encode; anything
// further ahead would mean a 30 s+ wait for the sequential encode to crawl
// there, so restarting at the target is faster.
const abrSeekLookahead = 6

// abrReachableSoon reports whether the running child can serve localSeg
// without a restart: it's at or before the encode head — already produced, and
// children keep every segment (hls_list_size 0 makes delete_segments a no-op)
// — or within the next abrSeekLookahead the encoder is about to write. A
// forward seek past that restarts at the target rather than waiting out a
// segment that won't land for many seconds. head is the child's current encode
// head (-1 = nothing produced yet).
func abrReachableSoon(head, localSeg int) bool {
	if localSeg < 0 {
		return false
	}
	if head < 0 {
		return localSeg <= abrSeekLookahead // child spinning up; seg 0..lookahead are imminent
	}
	return localSeg <= head+abrSeekLookahead
}

// segHead returns the child's current encode head (highest produced segment
// index for ext, -1 if none). Queries the owning worker's /seghead endpoint,
// or scans local disk for a co-located embedded worker (workerAddr empty) —
// worker-aware so the ABR seek/restart decision is correct across a fleet.
// dirName is the child's incarnation-scoped directory name (Session.DirName).
func segHead(ctx context.Context, workerAddr, dirName, ext string) int {
	if workerAddr != "" {
		url := workerURL(workerAddr, "/seghead/"+dirName+"?ext="+ext)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return -1
		}
		authWorkerReq(req)
		resp, err := workerClient.Do(req)
		if err != nil {
			return -1
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return -1
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 32))
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			return -1
		}
		return n
	}
	return transcode.HighestSegmentIndex(transcode.SessionDir(dirName), ext)
}

// highestLocalSegOnDisk scans the local session dir for the encode head. Thin
// wrapper over transcode.HighestSegmentIndex (embedded-worker path + tests).
func highestLocalSegOnDisk(dir, ext string) int {
	return transcode.HighestSegmentIndex(dir, ext)
}

// Wait budgets for waitRungSegment, matched to what the caller is waiting for
// (vars so tests can shorten them):
var (
	// abrColdStartWait covers dispatch → worker claim → ffmpeg start → first
	// segment. 4K HDR on a cold encoder legitimately takes double-digit
	// seconds to seg 0.
	abrColdStartWait = 30 * time.Second
	// abrImminentWait covers a segment within the encoder's lookahead window —
	// roughly two segment-durations of real-time encode.
	abrImminentWait = 10 * time.Second
	// abrProducedWait covers a segment at/behind the encode head, which should
	// already be on disk — anything longer only postpones the dead-child
	// restart.
	abrProducedWait = 4 * time.Second
)

// waitRungSegment polls (up to the given budget) for the child to produce
// localName, stamping activity so the worker's reaper keeps the child alive
// while a client is blocked here.
func (h *NativeTranscodeHandler) waitRungSegment(ctx context.Context, childID, localName string, budget time.Duration) bool {
	_, ok := h.waitRungSegmentFrom(ctx, childID, localName, budget, nil)
	return ok
}

// waitRungSegmentFrom is waitRungSegment for a caller that has just read the
// child (known; nil = not read): the first poll checks against known instead of
// reading it again. It returns the child as read by the poll that found the
// file — whose WorkerAddr and directory that check used — or nil when that
// poll couldn't read the child.
func (h *NativeTranscodeHandler) waitRungSegmentFrom(ctx context.Context, childID, localName string, budget time.Duration, known *transcode.SessionSnapshot) (*transcode.SessionSnapshot, bool) {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		// Re-read the child every poll, for two fields. WorkerAddr: a
		// freshly-dispatched rung child hasn't stamped its address yet (~1 s
		// until the worker claims the job and calls SetWorkerInfo), and polling
		// with an empty addr falls back to the PRIMARY's local disk — where a
		// REMOTE worker never writes — so we'd spin the whole deadline, 503,
		// and only recover on the player's retry. Incarnation: a concurrent
		// restart moves the child to a new directory mid-wait, and polling the
		// old incarnation's path would miss files the new run is writing.
		workerAddr := ""
		dirName := childID
		local := filepath.Join(transcode.SessionDir(childID), localName)
		child := known
		known = nil
		if child == nil {
			if c, err := h.sessions.GetSnapshot(ctx, childID); err == nil {
				child = c
			}
		}
		if child != nil {
			workerAddr = child.WorkerAddr
			dirName = child.DirName()
			local = filepath.Join(child.Dir(), localName)
		}
		if workerReady(ctx, workerAddr, dirName, localName, local) {
			return child, true
		}
		h.sessions.TouchActivity(ctx, childID)
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(150 * time.Millisecond):
		}
	}
	return nil, false
}

// abrAnySeg is the ensureRungChild sentinel for "any running child will do" —
// used by the init.mp4 path. The init segment is codec configuration with no
// position, and EVERY incarnation writes one at startup, so a mid-stream child
// serves it as well as a fresh one. Before this sentinel existed the init path
// passed globalSeg=0, which read as "restart unless the child already starts at
// 0" — so an hls.js quality switch mid-film (which refetches the new rung's
// init) KILLED the rung child that was busily encoding at the current position
// and restarted it at the beginning.
const abrAnySeg = -1

// ensureRungChild guarantees a child rung session whose StartSeg lets it
// reach globalSeg by encoding forward. It (re)starts the child when none
// exists, when globalSeg is before the child's StartSeg, or when
// forceRestart is set (forward-seek recovery). globalSeg abrAnySeg accepts
// any existing child (see above). Serialized per child. failed: no worker took it, so there
// is nothing to wait for.
func (h *NativeTranscodeHandler) ensureRungChild(ctx context.Context, parent *transcode.Session, rung transcode.Rendition, childID string, globalSeg int, forceRestart bool) (failed bool) {
	unlock, ok := h.lockRungChild(ctx, childID)
	if !ok {
		return false // another instance holds this child's lock and is (re)starting it
	}
	defer unlock()

	child, err := h.sessions.Get(ctx, childID)
	if err != nil && !errors.Is(err, valkey.ErrNotFound) {
		// A store error isn't "no child": dispatching on it would start a
		// second encode beside a live one. The caller's wait for the segment
		// then times out into its usual 503, which the player retries.
		h.logger.WarnContext(ctx, "ABR: rung child lookup failed", "child", childID, "err", err)
		return false
	}
	if child != nil && globalSeg == abrAnySeg {
		return false // caller needs an init segment; any live incarnation has one
	}
	if child != nil && !forceRestart && globalSeg >= child.StartSeg {
		return false // existing child covers this point (forward-sequential)
	}
	// Minimum interval between FORCED restarts of the same child.
	//
	// A restart is expensive and destructive — kill ffmpeg, os.RemoveAll the
	// directory, dispatch a fresh job — and it happens before the blocking
	// wait, so a client that disconnects immediately still pays the server the
	// full cost. Without a floor, alternating segment requests span-killed
	// encodes as fast as HTTP allowed, and the queued jobs outlived the
	// attacker. A seek-happy player reaches this non-maliciously too.
	//
	// Held under the same per-child lock as the restart itself, so the check
	// and the stamp cannot race. Legitimate seeking is unaffected: a human
	// cannot scrub faster than this, and a rejected restart simply serves from
	// the existing child (possibly with a longer wait) rather than erroring.
	if forceRestart && child != nil && !h.claimForcedRestart(ctx, childID) {
		return false
	}
	startSeg := globalSeg
	if startSeg == abrAnySeg {
		startSeg = 0
	}

	// Tear down any existing child before restarting at the new offset. The
	// successor takes the SAME session ID under a NEW incarnation: the old
	// run's ffmpeg, its deferred directory wipe, and a remote worker's
	// watchdog all key off the incarnation, so nothing the dying run does can
	// touch the replacement's files — reusing the bare ID here is what used to
	// let the superseded job's delayed cleanup delete the live successor's
	// segments, and let a remote worker keep the old encoder running against
	// the recreated session forever.
	incarnation := 0
	if child != nil {
		incarnation = child.Incarnation + 1
		if h.killer != nil {
			h.killer.KillSession(childID)
		}
		_ = h.sessions.Delete(ctx, childID)
		abrHeads.forget(childID) // the next incarnation writes a new directory
		// Best-effort immediate reclaim of the old incarnation's dir on the
		// embedded box; the worker's session-aware deferred wipe is the
		// backstop (and the only cleanup on a remote worker).
		_ = os.RemoveAll(transcode.SessionDirFor(childID, child.Incarnation))
	}

	startOffset := abrSegmentBoundarySec(startSeg, parent.FrameRate)
	childSess := transcode.Session{
		ID:          childID,
		UserID:      parent.UserID,
		MediaItemID: parent.MediaItemID,
		FileID:      parent.FileID,
		Decision:    "transcode",
		FilePath:    parent.FilePath,
		CreatedAt:   time.Now(),
		SegToken:    parent.SegToken,
		StartSeg:    startSeg,
		Incarnation: incarnation,
		ParentID:    parent.ID, // marks this as a rung child; hidden from /sessions
		Elsewhere:   parent.Elsewhere,
	}
	if err := h.sessions.Create(ctx, childSess); err != nil {
		h.logger.ErrorContext(ctx, "create rung child session", "child", childID, "err", err)
		return false
	}
	// Resurrection guard: if the parent was torn down while we held the child
	// lock (Stop, supersede, or the progress-beacon stop), the cleanup pass may
	// have already run and missed the child we are about to start — leaving an
	// orphan encoder burning a GPU with no parent to stop it. Re-checking AFTER
	// creating the child closes the order: either cleanup saw our child and
	// killed it, or we see the parent gone and undo ourselves. The remaining
	// sliver (parent dies between this check and DispatchJob) self-heals — the
	// dispatched job finds its session deleted on the first watchdog tick and
	// exits within seconds.
	if _, err := h.sessions.Get(ctx, parent.ID); err != nil {
		h.logger.InfoContext(ctx, "parent gone during rung child start; aborting",
			"child", childID, "parent", parent.ID)
		_ = h.sessions.Delete(ctx, childID)
		return false
	}
	job := transcode.TranscodeJob{
		SessionID:      childID,
		Incarnation:    incarnation,
		FilePath:       parent.FilePath,
		SourceURL:      parent.SourceURL, // shared across all rungs; minted once in startABR
		Parts:          parent.Parts,     // a stacked movie's parts, likewise shared
		SessionDir:     transcode.SessionDirFor(childID, incarnation),
		StartOffsetSec: startOffset,
		// Rebase this run's media timestamps to its true content time. The
		// predicted variant playlist advertises every segment at its global
		// position, but `-ss` alone restarts ffmpeg's timeline at zero — so a
		// child restarted at segment 300 wrote segment 300 carrying segment
		// 0's timestamps, and the player lurched to 0:00 (or stalled) on
		// every rung switch and every post-seek splice.
		OutputTSOffsetSec: startOffset,
		Decision:          "transcode",
		// Encoder unset → the worker picks the best encoder of the requested
		// family: AV1 (PreferAV1) or HEVC (PreferHEVC) → fMP4 .m4s, else the
		// best H.264 → .ts. One codec for the whole ladder, set in startABR.
		// PreferAV1 wins at the worker when both are set, but startABR only
		// ever sets one.
		Encoder:    "",
		PreferHEVC: parent.HEVCOutput,
		PreferAV1:  parent.AV1Output,
		// The variant playlist was already served with .m4s URIs and an
		// EXT-X-MAP init segment whenever the ladder is HEVC/AV1. Pin the
		// container so a worker that falls back to H.264 — no HEVC encoder on
		// the node, or a rotated source forcing libx264 — still writes the
		// files the client is asking for.
		ForceFMP4: abrIsFMP4(parent),
		// Source codec — drives hardware decode on the worker (AV1 NVDEC,
		// opt-in QSV HEVC). Distinct from Prefer* (the output codec).
		IsHEVC:           parent.SourceIsHEVC,
		IsAV1:            parent.SourceIsAV1,
		IsH264:           parent.SourceIsH264,
		Width:            rung.Width,
		Height:           rung.Height,
		BitrateKbps:      rung.BitrateKbps,
		AudioCodec:       abrRungAudioCodec(parent),
		AudioChannels:    parent.AudioChannels,
		AudioBitrateKbps: parent.AudioBitrateKbps,
		AudioStreamIndex: parent.AudioStreamIndex,
		// A TrueHD/DTS track every rung copies for the client's receiver:
		// fMP4 (the parent's FMP4Segments already pinned ForceFMP4) and
		// -strict -2, on a worker with the audio_passthrough feature.
		AudioPassthrough: abrRungFMP4Audio(parent),
		NightMode:        parent.NightMode,
		PlaybackRate:     parent.PlaybackRate,
		OutputLimits:     parent.OutputLimits,
		NeedsToneMap:     parent.NeedsToneMap,
		Elsewhere:        parent.Elsewhere,
		EnqueuedAt:       time.Now(),
	}
	dispatch, cancel := ctx, context.CancelFunc(func() {})
	if job.Elsewhere {
		// A linked server takes a moment, and a player that jumps on meanwhile still wants
		// what comes of it.
		dispatch, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	}
	defer cancel()
	if _, err := h.sessions.DispatchJob(dispatch, job); err != nil {
		h.logger.ErrorContext(ctx, "dispatch rung child job", "child", childID, "err", err)
		// Without this it would look like one that is about to begin, and nobody would try
		// again.
		gone, cancel := teardownContext(ctx)
		defer cancel()
		_ = h.sessions.Delete(gone, childID)
		return true
	}
	h.logger.InfoContext(ctx, "ABR rung (re)started",
		"child", childID, "rung", rung.Label, "start_seg", startSeg,
		"incarnation", incarnation, "offset_sec", startOffset)
	return false
}

// cleanupRungChildren tears down every rung child of an ABR parent.
// Called from Stop/supersede so killing the parent reaps its rungs.
func (h *NativeTranscodeHandler) cleanupRungChildren(ctx context.Context, parent *transcode.Session) {
	for _, rd := range parent.ABRRenditions {
		childID := abrChildID(parent.ID, rd.Label)
		// Read the child BEFORE deleting it: its incarnation names the
		// directory the current run is writing to.
		dir := transcode.SessionDir(childID)
		if child, err := h.sessions.Get(ctx, childID); err == nil {
			dir = child.Dir()
		}
		if h.killer != nil {
			h.killer.KillSession(childID)
		}
		_ = h.sessions.Delete(ctx, childID)
		// Drop the per-child mutex. abrChildLocks is a process-lifetime
		// sync.Map that was only ever inserted into — one entry per playback
		// session per ladder rung, never removed — so a long-running server
		// accumulated a mutex for every rung of every stream it had ever
		// served. This is the natural reap point: the child session is being
		// torn down, so nothing can be waiting on its lock.
		abrChildLocks.Delete(childID)
		abrLastRestart.Delete(childID)
		abrHeads.forget(childID)
		go func(d string) { time.Sleep(30 * time.Second); _ = os.RemoveAll(d) }(dir)
	}
}

// releaseABRChildLocks drops the per-rung mutexes for a parent whose sessions
// were deleted OUTSIDE cleanupRungChildren — today that's the progress-beacon
// stop, which removes parent and children straight from the store
// (DeleteByMedia matches them by user+item). The processes die via the
// worker's watchdog and the dirs via its session-aware wipe, but the lock map
// is API-process state that only this side can reap; before this, every
// beacon-stopped ABR playback leaked one mutex per rung forever.
func releaseABRChildLocks(parent *transcode.Session) {
	for _, rd := range parent.ABRRenditions {
		childID := abrChildID(parent.ID, rd.Label)
		abrChildLocks.Delete(childID)
		abrLastRestart.Delete(childID)
		abrHeads.forget(childID)
	}
}

// abrLadderCap resolves the ABR ladder height ceiling. An explicit client
// quality pick (requestedHeight>0) wins; otherwise Auto uses autoMax — the soft
// default that keeps Auto off a thrash-prone 4K rung. The operator hard cap
// (hardCap, 0 = none) always applies on top. A 0 return means no cap (the
// ladder runs to source height). autoMax of 0 leaves Auto uncapped.
func abrLadderCap(requestedHeight, autoMax, hardCap int) int {
	ceiling := requestedHeight
	if ceiling == 0 {
		ceiling = autoMax
	}
	if hardCap > 0 && (ceiling == 0 || hardCap < ceiling) {
		ceiling = hardCap
	}
	return ceiling
}

func abrChildID(parentID, rungLabel string) string {
	return filepath.Base(parentID) + "-r" + rungLabel
}

func findRung(rends []transcode.Rendition, label string) *transcode.Rendition {
	for i := range rends {
		if rends[i].Label == label {
			return &rends[i]
		}
	}
	return nil
}

// abrRungAudioCodec is a rung child's audio: "copy" when the parent passes a
// track through to the client's receiver (every rung carries the same
// copied track), "eac3" / "ac3" when every rung encodes that for the
// receiver, else AAC.
func abrRungAudioCodec(parent *transcode.Session) string {
	switch {
	case parent.AudioPassthroughCodec != "":
		return "copy"
	case transcode.IsDolbyEncode(parent.AudioEncodeCodec):
		return parent.AudioEncodeCodec
	}
	return "aac"
}

// abrAudioCodec is the codec of the rungs' muxed audio as the master
// playlist's CODECS names it (transcode.AudioCodecString): the
// passed-through track's, the receiver encode's, or "" for AAC.
func abrAudioCodec(parent *transcode.Session) string {
	if parent.AudioPassthroughCodec != "" {
		return parent.AudioPassthroughCodec
	}
	if transcode.IsDolbyEncode(parent.AudioEncodeCodec) {
		return parent.AudioEncodeCodec
	}
	return ""
}

// abrAudioKbps is the master playlist's BANDWIDTH allowance for the rungs'
// audio: the passed-through track's estimate, the receiver encode's
// bitrate, or 0 for the AAC allowance.
func abrAudioKbps(parent *transcode.Session) int {
	if parent.AudioPassthroughCodec != "" {
		return transcode.PassthroughAudioKbps(parent.AudioPassthroughCodec)
	}
	if transcode.IsDolbyEncode(parent.AudioEncodeCodec) {
		return transcode.DolbyEncodeKbps
	}
	return 0
}

// abrRungFMP4Audio reports whether the rungs copy TrueHD or DTS, which only
// fMP4 carries (TranscodeJob.AudioPassthrough).
func abrRungFMP4Audio(parent *transcode.Session) bool {
	switch parent.AudioPassthroughCodec {
	case "truehd", "dts":
		return true
	}
	return false
}
