package transcode

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// integritySuspectsKey is the set of media file IDs whose transcode failed the
// way a damaged file fails: ffmpeg exited with an error after every retry, or
// the hardware pipeline put out dead-chroma (green) frames. The server pops
// them and spot-decodes each one (scheduler.IntegritySuspectDrainer), so a
// broken file is marked damaged after its first failed play instead of
// waiting for the opt-in nightly sweep — or forever, with the sweep off.
const integritySuspectsKey = "transcode:integrity_suspects"

// integritySuspectsTTL bounds how long a flag waits for a server that drains
// the set (a worker newer than its server, say); each flag renews it.
const integritySuspectsTTL = 7 * 24 * time.Hour

// FlagIntegritySuspect queues a file for an integrity probe. A file flagged
// twice is probed once.
func (s *SessionStore) FlagIntegritySuspect(ctx context.Context, fileID uuid.UUID) error {
	if fileID == uuid.Nil {
		return nil
	}
	pipe := s.v.Raw().TxPipeline()
	pipe.SAdd(ctx, integritySuspectsKey, fileID.String())
	pipe.Expire(ctx, integritySuspectsKey, integritySuspectsTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// suspectIntegrity reports whether a finished video job failed the way a
// damaged file fails: ffmpeg exited with an error on its own after every
// retry (a kill — stop, supersede, idle — clears selfExited), or the hardware
// pipeline put out dead chroma, whether or not the software retry recovered.
// Audio-only jobs are left out: the integrity probe decodes video.
func suspectIntegrity(audioOnly, selfExited bool, exitErr error, deadChroma bool) bool {
	if audioOnly {
		return false
	}
	return (selfExited && exitErr != nil) || deadChroma
}

// flagIntegritySuspect queues the files behind a failed job for an integrity
// probe: the session's file, and every part of a stacked movie (which part
// failed isn't known). Best effort: a store hiccup only costs the probe.
func (w *Worker) flagIntegritySuspect(job TranscodeJob, deadChroma bool, exitErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := w.store.Get(ctx, job.SessionID)
	if err != nil || sess == nil {
		w.logger.Debug("integrity suspect: session gone, nothing flagged",
			"session_id", job.SessionID, "err", err)
		return
	}
	ids := []uuid.UUID{sess.FileID}
	for _, p := range sess.Parts {
		if id, err := uuid.Parse(p.FileID); err == nil && id != sess.FileID {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if err := w.store.FlagIntegritySuspect(ctx, id); err != nil {
			w.logger.Warn("integrity suspect: flag failed", "file_id", id, "err", err)
			continue
		}
		w.logger.Info("integrity suspect: file queued for an integrity probe",
			"session_id", job.SessionID, "file_id", id, "dead_chroma", deadChroma, "ffmpeg_err", exitErr)
	}
}

// PopIntegritySuspects takes up to n queued files off the set; each is handed
// to one caller only.
func (s *SessionStore) PopIntegritySuspects(ctx context.Context, n int) ([]uuid.UUID, error) {
	if n <= 0 {
		return nil, nil
	}
	ids, err := s.v.Raw().SPopN(ctx, integritySuspectsKey, int64(n)).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if u, err := uuid.Parse(id); err == nil {
			out = append(out, u)
		}
	}
	return out, nil
}
