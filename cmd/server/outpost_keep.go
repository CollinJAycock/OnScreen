package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
	"github.com/onscreen/onscreen/internal/observability"
	"github.com/onscreen/onscreen/internal/scrobble"
	"github.com/onscreen/onscreen/internal/streaming"
	"github.com/onscreen/onscreen/internal/transcode"
)

// keepDir is where an outpost keeps files.
func keepDir(cfg *config.Config) string {
	if cfg.KeepPath != "" {
		return cfg.KeepPath
	}
	return cfg.CacheSubdir("kept")
}

// mainOnline reports whether an outpost is connected to its main server.
func mainOnline(m *link.Manager, peers func(ctx context.Context) ([]link.Peer, error)) func(ctx context.Context) bool {
	return func(ctx context.Context) bool {
		all, err := peers(ctx)
		if err != nil {
			return false
		}
		status := m.Status(ctx)
		for _, p := range all {
			if p.Kind != link.KindMain || p.Status != link.StatusActive {
				continue
			}
			for _, live := range status.Peers {
				if live.ID == p.ID {
					return live.Connected
				}
			}
		}
		return false
	}
}

// watched lists the titles somebody is watching right now.
func watched(sessions *transcode.SessionStore, tracker *streaming.Tracker, logger *slog.Logger) func(ctx context.Context) map[uuid.UUID]bool {
	return func(ctx context.Context) map[uuid.UUID]bool {
		out := map[uuid.UUID]bool{}
		list, err := sessions.List(ctx)
		if err != nil {
			logger.WarnContext(ctx, "outpost: list what is playing", "err", err)
		}
		for _, s := range list {
			out[s.MediaItemID] = true
		}
		for _, e := range tracker.List() {
			out[e.MediaItemID] = true
		}
		return out
	}
}

// outpostHistory stores what people watch on outposts, and tells their Trakt, Last.fm and
// ListenBrainz accounts, as it does with what they watch here.
func outpostHistory(pool *pgxpool.Pool, s *scrobble.Service, logger *slog.Logger) linkshare.History {
	return linkshare.History{Pool: pool,
		Played: func(person uuid.UUID, plays []linkshare.Play) {
			out := make([]scrobble.Play, len(plays))
			for i, p := range plays {
				out[i] = scrobble.Play{MediaID: p.Title, PositionMS: p.Position.Milliseconds(), At: p.At}
				if ms := p.Duration.Milliseconds(); ms > 0 {
					out[i].DurationMS = &ms
				}
			}
			observability.SafeGo(logger, "outpost.scrobble", func() { s.OnPlayedElsewhere(context.Background(), person, out) })
		},
		Marked: func(person uuid.UUID, titles []uuid.UUID, at time.Time) {
			observability.SafeGo(logger, "outpost.scrobble", func() { s.OnMarkedElsewhere(context.Background(), person, titles, at) })
		}}
}

// streamEnder ends what people are watching.
type streamEnder struct {
	tokens   *transcode.SegmentTokenManager
	sessions *transcode.SessionStore
	stop     interface {
		TerminateSession(ctx context.Context, sess *transcode.Session)
	}
	logger *slog.Logger
}

// End revokes the tokens that players fetch pieces of a stream with, which outlive the
// sign-in otherwise, and stops the conversions.
func (e streamEnder) End(ctx context.Context, people []uuid.UUID) {
	for _, id := range people {
		if err := e.tokens.RevokeAllForUser(ctx, id); err != nil {
			e.logger.WarnContext(ctx, "outpost: end somebody's streams", "err", err)
		}
		list, err := e.sessions.ListByUser(ctx, id)
		if err != nil {
			e.logger.WarnContext(ctx, "outpost: end somebody's streams", "err", err)
		}
		for i := range list {
			e.stop.TerminateSession(ctx, &list[i])
		}
	}
}

// measureSpeed finds out how fast this outpost converts, once for each version and
// encoder. Nobody is watching anything when a box is new, and later it takes a minute.
func measureSpeed(ctx context.Context, k *linkshare.Keeper, w *transcode.Worker, logger *slog.Logger) {
	if w == nil {
		return
	}
	had := k.Speed()
	if had.By == version && had.Encoder == w.EncoderName() && !had.At.IsZero() {
		return
	}
	hd, uhd, err := w.MeasureSpeed(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.WarnContext(ctx, "outpost: couldn't measure how fast it converts video", "err", err)
		}
		return
	}
	s := linkshare.Speed{HD: hd, UHD: uhd, Encoder: w.EncoderName(), By: version, At: time.Now().UTC()}
	if err := k.SetSpeed(ctx, s); err != nil {
		logger.WarnContext(ctx, "outpost: keep how fast it converts video", "err", err)
		return
	}
	logger.InfoContext(ctx, "outpost: measured how fast it converts video", "encoder", s.Encoder, "hd", s.HD, "uhd_hdr", s.UHD)
}
