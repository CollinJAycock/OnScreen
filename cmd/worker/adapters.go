package main

import (
	"context"
	"fmt"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// sessionCleanupAdapter wraps gen.Queries to implement worker.SessionCleanupService.
// The server's retention_purge task runs the same idempotent delete, so a
// deployment running both just deletes nothing on the second pass.
type sessionCleanupAdapter struct{ q *gen.Queries }

func (a *sessionCleanupAdapter) DeleteExpiredSessions(ctx context.Context) error {
	if _, err := a.q.DeleteExpiredSessions(ctx); err != nil {
		return fmt.Errorf("delete expired sessions: %w", err)
	}
	return nil
}
