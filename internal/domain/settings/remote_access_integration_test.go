//go:build integration

package settings

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/onscreen/onscreen/internal/testdb"
)

func TestRemoteAccess_Integration(t *testing.T) {
	pool := testdb.New(t)
	s := New(pool, slog.Default())
	ctx := t.Context()
	if c, err := s.RemoteAccess(ctx); err != nil || c.MapPort || c.Protocol != "TCP" {
		t.Errorf("never set: %+v %v", c, err)
	}
	if err := s.SetRemoteAccess(ctx, RemoteAccessConfig{MapPort: true, ExternalPort: 32400}); err != nil {
		t.Fatal(err)
	}
	if c, err := s.RemoteAccess(ctx); err != nil || !c.MapPort || c.ExternalPort != 32400 {
		t.Errorf("on: %+v %v", c, err)
	}
	// A value nobody can read counts as off, so that the page opens and a good
	// one can be saved.
	if _, err := pool.Exec(ctx, `UPDATE server_settings SET value = 'x' WHERE key = $1`, keyRemoteAccess); err != nil {
		t.Fatal(err)
	}
	if c, err := s.RemoteAccess(ctx); err != nil || c.MapPort {
		t.Errorf("damaged: %+v %v", c, err)
	}
	pool.Close()
	if _, err := s.RemoteAccess(ctx); !errors.Is(err, ErrRemoteAccessUnread) {
		t.Errorf("no database: %v", err)
	}
}
