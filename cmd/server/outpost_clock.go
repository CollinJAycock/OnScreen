package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
)

// clockKeeper keeps sign-ins on an outpost alive when the box's clock is put right.
// Tokens go by a clock that doesn't jump (auth.Clock). What is stored has to outlast
// a restart, so it goes by the system's clock, and is moved when that is.
type clockKeeper struct {
	clock  *auth.Clock
	q      sessionShifter
	uptime func() time.Duration // since the box started; 0 when unknown
	logger *slog.Logger

	mu sync.Mutex
}

type sessionShifter interface {
	ShiftSessions(ctx context.Context, arg gen.ShiftSessionsParams) (int64, error)
}

// Settle moves the sign-ins that were stored by a wrong clock. It has to come before
// anything that looks whether one has expired.
func (k *clockKeeper) Settle(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	by, old := k.clock.Jump()
	if by == 0 {
		return nil
	}
	// The clock was wrong since the box started, so also before this program did.
	since := old.Add(-max(k.uptime(), k.clock.Running()) - time.Minute)
	n, err := k.q.ShiftSessions(ctx, gen.ShiftSessionsParams{
		Since: pgtype.Timestamptz{Time: since, Valid: true},
		Until: pgtype.Timestamptz{Time: old.Add(time.Second), Valid: true},
		By:    by,
	})
	if err != nil {
		return fmt.Errorf("move sign-ins after the clock was put right: %w", err)
	}
	k.clock.Settled(by)
	k.logger.InfoContext(ctx, "the clock was put right", "by", by.Round(time.Second).String(), "sign_ins_moved", n)
	return nil
}

// Run looks every few seconds.
func (k *clockKeeper) Run(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := k.Settle(ctx); err != nil && ctx.Err() == nil {
				k.logger.WarnContext(ctx, "outpost clock", "err", err)
			}
		}
	}
}

// boxUptime reads how long a Linux box has been running, 0 elsewhere. In a container
// it is the box's as well.
func boxUptime() time.Duration {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	first, _, _ := strings.Cut(string(b), " ")
	s, err := strconv.ParseFloat(first, 64)
	if err != nil || s < 0 {
		return 0
	}
	return time.Duration(s * float64(time.Second))
}

// settledRetention clears expired sign-ins only after Settle.
type settledRetention struct {
	*gen.Queries
	clock *clockKeeper
}

func (r settledRetention) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	if r.clock != nil {
		if err := r.clock.Settle(ctx); err != nil {
			return 0, err
		}
	}
	return r.Queries.DeleteExpiredSessions(ctx)
}
