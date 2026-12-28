package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// IntegritySuspectSource hands out the files a transcode flagged as possibly
// damaged (transcode.SessionStore: ffmpeg failed after every retry, or the
// hardware pipeline put out dead chroma). Each file goes to one caller.
type IntegritySuspectSource interface {
	PopIntegritySuspects(ctx context.Context, n int) ([]uuid.UUID, error)
}

// IntegritySuspectFiles reads a flagged file and records the probe's verdict.
type IntegritySuspectFiles interface {
	GetFile(ctx context.Context, id uuid.UUID) (*media.File, error)
	SetFileIntegrity(ctx context.Context, id uuid.UUID, status string, detail *string) error
}

// IntegritySuspectDrainer probes, one at a time, every file a failed play
// flagged, so a damaged file is marked after its first failure instead of
// waiting for the opt-in nightly sweep (IntegrityProbeHandler), which is off
// by default. It's cheap where the sweep isn't: only files that already
// failed get decoded. A file the sweep or an earlier flag already judged is
// left alone; a probe that can't run leaves it unchecked, as the sweep does.
type IntegritySuspectDrainer struct {
	src      IntegritySuspectSource
	files    IntegritySuspectFiles
	probe    IntegrityProbe
	logger   *slog.Logger
	interval time.Duration
	batch    int
}

// NewIntegritySuspectDrainer builds a drainer that checks the queue every 30
// seconds and probes up to 3 files per check.
func NewIntegritySuspectDrainer(src IntegritySuspectSource, files IntegritySuspectFiles, probe IntegrityProbe, logger *slog.Logger) *IntegritySuspectDrainer {
	return &IntegritySuspectDrainer{src: src, files: files, probe: probe, logger: logger, interval: 30 * time.Second, batch: 3}
}

// Run drains the queue until ctx ends. Run it on one node (the master lock).
func (d *IntegritySuspectDrainer) Run(ctx context.Context) {
	t := time.NewTicker(d.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.DrainOnce(ctx)
		}
	}
}

// DrainOnce pops one batch and probes it. It returns how many files got a
// verdict.
func (d *IntegritySuspectDrainer) DrainOnce(ctx context.Context) int {
	ids, err := d.src.PopIntegritySuspects(ctx, d.batch)
	if err != nil {
		d.logger.WarnContext(ctx, "integrity suspects: read queue", "err", err)
		return 0
	}
	judged := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return judged
		}
		f, err := d.files.GetFile(ctx, id)
		if err != nil {
			if !errors.Is(err, media.ErrNotFound) {
				d.logger.WarnContext(ctx, "integrity suspects: read file", "file_id", id, "err", err)
			}
			continue
		}
		if f.IntegrityStatus != "" && f.IntegrityStatus != media.IntegrityUnchecked {
			continue // already judged; a changed file is reset to unchecked by the scanner
		}
		if mediastore.IsRemote(f.FilePath) {
			continue // the server that has the file judges it
		}
		var durationMS int64
		if f.DurationMS != nil {
			durationMS = *f.DurationMS
		}
		status, detail, err := d.probe(ctx, f.FilePath, durationMS)
		if err != nil {
			d.logger.WarnContext(ctx, "integrity suspects: probe failed, file left unchecked",
				"file_id", id, "path", f.FilePath, "err", err)
			continue
		}
		if err := d.files.SetFileIntegrity(ctx, id, status, detail); err != nil {
			d.logger.WarnContext(ctx, "integrity suspects: record verdict", "file_id", id, "err", err)
			continue
		}
		judged++
		if status == media.IntegrityDamaged {
			msg := ""
			if detail != nil {
				msg = *detail
			}
			d.logger.InfoContext(ctx, "integrity suspects: file damaged after a failed play",
				"file_id", id, "path", f.FilePath, "detail", msg)
		} else {
			d.logger.InfoContext(ctx, "integrity suspects: file decodes cleanly; the failed play wasn't the file",
				"file_id", id, "path", f.FilePath)
		}
	}
	return judged
}
