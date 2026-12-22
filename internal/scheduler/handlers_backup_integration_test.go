//go:build integration

package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/onscreen/onscreen/internal/dbtools"
	"github.com/onscreen/onscreen/internal/testdb"
)

// TestBackupHandler_PoolParamsInDSN_Integration: the scheduled backup runs
// pg_dump on DATABASE_URL, which may carry the server pools' pool_* sizing
// (docs/deployment.md) or the HA compose's default_query_exec_mode. libpq
// refuses both, so every scheduled backup failed on such a DSN.
func TestBackupHandler_PoolParamsInDSN_Integration(t *testing.T) {
	if !dbtools.Available("pg_dump") {
		t.Skip("pg_dump not found")
	}
	_, dsn := testdb.NewWithDSN(t)
	dsn += "&pool_max_conns=4&pool_min_conns=1&default_query_exec_mode=exec"

	dir := t.TempDir()
	cfg, err := json.Marshal(BackupConfig{OutputDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewBackupHandler(dsn).Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}
	dumps, err := filepath.Glob(filepath.Join(dir, "onscreen-backup-*.dump"))
	if err != nil || len(dumps) != 1 {
		t.Fatalf("dumps in %s: %v (err %v), want one", dir, dumps, err)
	}
	if fi, err := os.Stat(dumps[0]); err != nil || fi.Size() == 0 {
		t.Fatalf("dump %s: %v, size 0 or missing", dumps[0], err)
	}
}
