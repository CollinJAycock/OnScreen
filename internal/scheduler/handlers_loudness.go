package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/loudness"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// LoudnessFile is one active track file of an album, as the loudness
// analysis needs it: where it is, what it is now (size + hash), where its
// ReplayGain came from, and its stored measurement if that is of the
// file's current bytes.
type LoudnessFile struct {
	ID          uuid.UUID
	TrackID     uuid.UUID
	Path        string
	Size        int64
	Hash        *string
	DurationMS  *int64
	FromTags    bool // replaygain_source = 'tags': never written here
	Measured    bool // a current measurement (or recorded failure) exists
	Measurement loudness.Measurement
}

// LoudnessStore is the database surface of the loudness_analysis task.
// Kept local so the scheduler doesn't drag in db/gen.
type LoudnessStore interface {
	ListAlbumsNeedingLoudness(ctx context.Context, libraryID *uuid.UUID, limit int32) ([]uuid.UUID, error)
	CountAlbumsNeedingLoudness(ctx context.Context, libraryID *uuid.UUID) (int64, error)
	ListAlbumLoudnessFiles(ctx context.Context, albumID uuid.UUID) ([]LoudnessFile, error)
	// RecordLoudness stores a measurement of the file as it is now.
	RecordLoudness(ctx context.Context, f LoudnessFile, m loudness.Measurement) error
	// SetAnalyzedReplayGain writes measured values unless the file's
	// values came from tags (written=false then).
	SetAnalyzedReplayGain(ctx context.Context, fileID uuid.UUID, rg loudness.ReplayGain) (written bool, err error)
}

// LoudnessMeasure measures one file. Wired to loudness.Measure in main
// (behind the media store's signed URL for object storage); a func type so
// tests can stand in for ffmpeg. An error wrapping loudness.ErrToolUnavailable
// or exec.ErrNotFound means ffmpeg can't be started at all: nothing is
// recorded and the run stops. mediastore.ErrReferenceObject (the object is a
// playlist, not media) is the file's own verdict, recorded until its bytes
// change. Any other error is this file's: the per-file timeout, or its
// source couldn't be resolved or read (a missing object, a transient object
// store error). It is recorded as a tool failure, retried after
// loudness.ToolFailureRetryAfter, and the run moves on.
type LoudnessMeasure func(ctx context.Context, path string) (loudness.Measurement, error)

// LoudnessAnalysisConfig is the optional JSON payload for the
// loudness_analysis task.
type LoudnessAnalysisConfig struct {
	// MaxFiles caps how many files one run measures (failed attempts
	// count). ebur128 decodes each file in full (a few seconds for a
	// CD-length track), so the default keeps a nightly run to tens of
	// minutes; an album that has started is always finished, so a run can
	// go a little over.
	MaxFiles int `json:"max_files"`
	// BudgetMinutes stops a run after this long even with files left
	// (checked between files, so one file can overrun it). Default 120.
	BudgetMinutes int `json:"budget_minutes"`
	// LibraryID optionally scopes the run to one library (UUID string).
	LibraryID string `json:"library_id"`
}

const (
	defaultLoudnessMaxFiles = 500
	maxLoudnessMaxFiles     = 5000

	defaultLoudnessBudgetMinutes = 120
	maxLoudnessBudgetMinutes     = 480
)

// LoudnessAnalysisHandler gives music files without ReplayGain tags
// measured ReplayGain: EBU R128 integrated loudness and true peak per track
// (ffmpeg ebur128), converted to ReplayGain 2.0 (−18 LUFS reference), and
// an album gain from the album's tracks together. The values go into the
// same media_files columns tag values do, marked 'analyzed', so every
// client's normalisation starts working without a client change. Files
// whose values came from tags are measured when they share an album with
// untagged files (their loudness counts towards the album gain) but are
// never written.
//
// Seeded DISABLED like the integrity probe: decoding every track costs real
// CPU and I/O on a large library. It runs on this server, not the transcode
// fleet: the files are already reachable here and the work is a plain
// decode. Each run picks up where the last stopped; a file whose bytes
// change is measured again.
type LoudnessAnalysisHandler struct {
	store   LoudnessStore
	measure LoudnessMeasure
	logger  *slog.Logger
	now     func() time.Time
}

// NewLoudnessAnalysisHandler constructs the handler.
func NewLoudnessAnalysisHandler(store LoudnessStore, measure LoudnessMeasure, logger *slog.Logger) *LoudnessAnalysisHandler {
	return &LoudnessAnalysisHandler{store: store, measure: measure, logger: logger, now: time.Now}
}

// Run is the scheduler entry point.
func (h *LoudnessAnalysisHandler) Run(ctx context.Context, rawCfg json.RawMessage) (string, error) {
	cfg := LoudnessAnalysisConfig{MaxFiles: defaultLoudnessMaxFiles, BudgetMinutes: defaultLoudnessBudgetMinutes}
	if len(rawCfg) > 0 {
		if err := json.Unmarshal(rawCfg, &cfg); err != nil {
			return "", fmt.Errorf("parse config: %w", err)
		}
	}
	if cfg.MaxFiles <= 0 {
		cfg.MaxFiles = defaultLoudnessMaxFiles
	}
	if cfg.MaxFiles > maxLoudnessMaxFiles {
		cfg.MaxFiles = maxLoudnessMaxFiles
	}
	if cfg.BudgetMinutes <= 0 {
		cfg.BudgetMinutes = defaultLoudnessBudgetMinutes
	}
	if cfg.BudgetMinutes > maxLoudnessBudgetMinutes {
		cfg.BudgetMinutes = maxLoudnessBudgetMinutes
	}
	var libraryID *uuid.UUID
	if cfg.LibraryID != "" {
		id, err := uuid.Parse(cfg.LibraryID)
		if err != nil {
			return "", fmt.Errorf("parse library_id: %w", err)
		}
		libraryID = &id
	}

	// Each album needs at least one measurement, so MaxFiles albums is
	// always enough to fill the budget.
	albums, err := h.store.ListAlbumsNeedingLoudness(ctx, libraryID, int32(cfg.MaxFiles))
	if err != nil {
		return "", fmt.Errorf("list albums needing loudness: %w", err)
	}
	if len(albums) == 0 {
		return "no music files awaiting loudness analysis", nil
	}

	st := loudnessStats{deadline: h.now().Add(time.Duration(cfg.BudgetMinutes) * time.Minute)}
	for _, albumID := range albums {
		if ctx.Err() != nil || st.attempted >= cfg.MaxFiles || st.toolErr != nil {
			break
		}
		if h.now().After(st.deadline) {
			st.outOfTime = true
			break
		}
		if err := h.analyzeAlbum(ctx, albumID, &st); err != nil {
			h.logger.WarnContext(ctx, "loudness_analysis: album failed", "album_id", albumID, "err", err)
			st.failed++
		}
	}

	remaining, err := h.store.CountAlbumsNeedingLoudness(ctx, libraryID)
	if err != nil {
		remaining = -1
	}
	summary := fmt.Sprintf("albums=%d measured=%d written=%d silent=%d unmeasurable=%d timed_out=%d unreadable=%d failed=%d remaining_albums=%d",
		st.albums, st.measured, st.written, st.silent, st.unmeasurable, st.timedOut, st.unreadable, st.failed, remaining)
	if st.outOfTime {
		summary += " out_of_time=true"
	}
	if st.toolErr != nil {
		// Every remaining file would fail the same way; the run is marked
		// failed with the cause so the operator sees it (ffmpeg missing).
		return summary, fmt.Errorf("loudness measurement could not run, stopped: %w", st.toolErr)
	}
	return summary, nil
}

type loudnessStats struct {
	albums, measured, written, silent, unmeasurable, timedOut, failed int
	// unreadable counts files whose source couldn't be resolved or read
	// (recorded as tool failures, like timeouts).
	unreadable int
	// attempted counts measurements started, failed ones included: the
	// MaxFiles cap. A run of stalls used to never reach it.
	attempted int
	deadline  time.Time // the run's time budget
	outOfTime bool      // stopped by the budget
	// toolErr is ffmpeg failing to start at all (not anything one file
	// did); it stops the run.
	toolErr error
}

// loudnessToolUnavailable reports whether a measure error means ffmpeg
// can't be started at all, so every other file would fail the same way.
func loudnessToolUnavailable(err error) bool {
	return errors.Is(err, loudness.ErrToolUnavailable) || errors.Is(err, exec.ErrNotFound)
}

// analyzeAlbum measures the album's files that have no current measurement,
// then writes track and album gain to every file whose values aren't tags.
// The album gain is written only when every file of the album has been
// measured: a file left for a later run (the tool couldn't run, the time
// budget ran out) holds it back. A file that timed out, or whose source
// couldn't be resolved or read, is recorded as a tool failure and counts as
// measured-without-a-value, like a file ffmpeg could not decode, until that
// record expires.
func (h *LoudnessAnalysisHandler) analyzeAlbum(ctx context.Context, albumID uuid.UUID, st *loudnessStats) error {
	files, err := h.store.ListAlbumLoudnessFiles(ctx, albumID)
	if err != nil {
		return err
	}
	st.albums++
	complete := true
	for i := range files {
		f := &files[i]
		if f.Measured {
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		if h.now().After(st.deadline) {
			st.outOfTime = true
			complete = false
			break
		}
		st.attempted++
		m, err := h.measure(ctx, f.Path)
		timedOut := false
		if err != nil {
			if ctx.Err() != nil {
				// Shutdown or a cancelled run: not the file's doing.
				return nil
			}
			switch {
			case loudnessToolUnavailable(err):
				// ffmpeg can't be started at all (missing, exec failed):
				// every other file would fail the same way. Nothing is
				// recorded against the file; what this album has measured
				// still gets its track gain, and the run stops.
				h.logger.WarnContext(ctx, "loudness_analysis: ffmpeg could not be started",
					"file_id", f.ID, "path", f.Path, "err", err)
				st.failed++
				st.toolErr = err
				complete = false
			case errors.Is(err, mediastore.ErrReferenceObject):
				// The stored object is a playlist or reference file, not
				// media: a verdict on the file, held until its bytes change
				// like an ffmpeg one.
				m = loudness.Measurement{Error: err.Error()}
			default:
				// This file's problem, not the tool's: the per-file timeout
				// (a stalled read on a slow share or signed URL), or its
				// source couldn't be resolved or read (a missing object, a
				// transient object-store error). Recorded, so the next run
				// moves past it instead of stopping on it or spending
				// another ten minutes on it first; the record expires after
				// ToolFailureRetryAfter.
				timedOut = errors.Is(err, context.DeadlineExceeded)
				h.logger.WarnContext(ctx, "loudness_analysis: file could not be read, will retry later",
					"file_id", f.ID, "path", f.Path, "timed_out", timedOut, "err", err)
				m = loudness.Measurement{Error: loudness.ToolFailurePrefix + err.Error()}
			}
			if st.toolErr != nil {
				break
			}
		}
		if err := h.store.RecordLoudness(ctx, *f, m); err != nil {
			h.logger.WarnContext(ctx, "loudness_analysis: record failed", "file_id", f.ID, "err", err)
			st.failed++
			complete = false
			continue
		}
		switch {
		case loudness.IsToolFailure(m.Error) && timedOut:
			st.timedOut++
		case loudness.IsToolFailure(m.Error):
			st.unreadable++
		case m.Error != "":
			st.measured++
			st.unmeasurable++
			h.logger.InfoContext(ctx, "loudness_analysis: file could not be measured",
				"file_id", f.ID, "path", f.Path, "detail", m.Error)
		case m.IntegratedLUFS == nil:
			st.measured++
			st.silent++
		default:
			st.measured++
		}
		f.Measured, f.Measurement = true, m
	}

	values := AlbumReplayGain(files, complete)
	for _, f := range files {
		rg, ok := values[f.ID]
		if !ok || f.FromTags {
			continue
		}
		written, err := h.store.SetAnalyzedReplayGain(ctx, f.ID, rg)
		if err != nil {
			h.logger.WarnContext(ctx, "loudness_analysis: write replaygain failed", "file_id", f.ID, "err", err)
			st.failed++
			continue
		}
		if written {
			st.written++
		}
	}
	return nil
}

// AlbumReplayGain computes the ReplayGain values of an album's measured
// files: each file's own track gain and peak, and — when withAlbum is set —
// the album gain and peak shared by all of them. Files with no usable
// measurement (unmeasured, failed, silent) get no entry. A track held by
// several files (the same song as FLAC and MP3) counts once towards the
// album, by its first file.
func AlbumReplayGain(files []LoudnessFile, withAlbum bool) map[uuid.UUID]loudness.ReplayGain {
	out := map[uuid.UUID]loudness.ReplayGain{}
	var tracks []loudness.Track
	seenTrack := map[uuid.UUID]bool{}
	var albumPeak *float64
	usable := 0
	for _, f := range files {
		m := f.Measurement
		if !f.Measured || m.Error != "" || m.IntegratedLUFS == nil {
			continue
		}
		usable++
		gain := loudness.TrackGain(*m.IntegratedLUFS)
		rg := loudness.ReplayGain{TrackGain: &gain}
		if m.TruePeak != nil {
			p := *m.TruePeak
			rg.TrackPeak = &p
			if albumPeak == nil || p > *albumPeak {
				albumPeak = &p
			}
		}
		out[f.ID] = rg
		if !seenTrack[f.TrackID] && f.DurationMS != nil {
			seenTrack[f.TrackID] = true
			tracks = append(tracks, loudness.Track{IntegratedLUFS: *m.IntegratedLUFS, DurationMS: *f.DurationMS})
		}
	}
	if !withAlbum || usable == 0 {
		return out
	}
	lufs, ok := loudness.AlbumLoudness(tracks)
	if !ok {
		return out
	}
	albumGain := loudness.TrackGain(lufs)
	for id, rg := range out {
		g := albumGain
		rg.AlbumGain = &g
		if albumPeak != nil {
			p := *albumPeak
			rg.AlbumPeak = &p
		}
		out[id] = rg
	}
	return out
}
