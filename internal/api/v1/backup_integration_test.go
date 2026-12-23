//go:build integration

// Backup/restore round-trip against a real Postgres testcontainer.
// Gated by the `integration` build tag because it needs Docker, pg_dump,
// and pg_restore on PATH.
//
// Run with: go test -tags=integration ./internal/api/v1/ -run TestBackup
package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/testdb"
)

func skipIfMissingPGTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"pg_dump", "pg_restore"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH: %v", tool, err)
		}
	}
}

// TestBackup_RoundTrip_Integration is the canonical "backup → wipe →
// restore" round-trip we promised admins works. Inserts a sentinel row,
// dumps, deletes the sentinel, restores, verifies the sentinel returns.
func TestBackup_RoundTrip_Integration(t *testing.T) {
	skipIfMissingPGTools(t)
	pool, dsn := testdb.NewWithDSN(t)
	testBackupRoundTrip(t, pool, dsn)
}

// TestBackup_RoundTripConverted_Integration: on an install converted by
// convert-app-role.sql the extensions belong to the superuser, so pg_restore
// --clean can't drop or re-comment them. The restore must still land and
// report clean.
func TestBackup_RoundTripConverted_Integration(t *testing.T) {
	skipIfMissingPGTools(t)
	pool, dsn := testdb.NewConvertedWithDSN(t, nil)
	testBackupRoundTrip(t, pool, dsn)
}

func testBackupRoundTrip(t *testing.T, pool *pgxpool.Pool, dsn string) {
	t.Helper()
	ctx := context.Background()

	const sentinelKey = "backup_roundtrip_sentinel"
	const sentinelValue = `"42"`
	if _, err := pool.Exec(ctx,
		`INSERT INTO server_settings (key, value) VALUES ($1, $2::jsonb)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		sentinelKey, sentinelValue); err != nil {
		t.Fatalf("seed sentinel: %v", err)
	}

	expected, err := migrations.Highest()
	if err != nil {
		t.Fatalf("migrations.Highest: %v", err)
	}
	h := NewBackupHandler(dsn, expected, migrations.FS, slog.Default()).WithReauth(allowReauth{})

	// 1. Download backup (through the password step-up's one-time ticket).
	admin := uuid.New()
	dumpResp := download(h, admin, mintTicket(t, h, admin))
	if dumpResp.Code != http.StatusOK {
		t.Fatalf("download: status %d, body=%s", dumpResp.Code, dumpResp.Body.String())
	}
	if v := dumpResp.Header().Get("X-OnScreen-Schema-Version"); v != strconv.FormatInt(expected, 10) {
		t.Errorf("X-OnScreen-Schema-Version: got %q want %d", v, expected)
	}
	dump := dumpResp.Body.Bytes()
	if len(dump) == 0 {
		t.Fatal("download: empty body")
	}

	// 2. Wipe the sentinel.
	if _, err := pool.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, sentinelKey); err != nil {
		t.Fatalf("delete sentinel: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM server_settings WHERE key = $1`, sentinelKey).Scan(&n); err != nil {
		t.Fatalf("count after delete: %v", err)
	}
	if n != 0 {
		t.Fatalf("post-delete: expected 0 rows, got %d", n)
	}

	// 3. Restore.
	body, contentType := buildMultipart(t, "backup.dump", dump)
	restReq := backupReq(http.MethodPost, "/api/v1/admin/restore", "", admin)
	restReq.Body = io.NopCloser(body)
	restReq.Header.Set("Content-Type", contentType)
	restResp := httptest.NewRecorder()
	h.Restore(restResp, restReq)
	if restResp.Code != http.StatusOK {
		t.Fatalf("restore: status %d, body=%s", restResp.Code, restResp.Body.String())
	}

	var envelope struct {
		Data struct {
			ExitError     string `json:"exit_error"`
			DumpVersion   int64  `json:"dump_version"`
			ServerVersion int64  `json:"server_version"`
			Migrated      bool   `json:"migrated"`
		} `json:"data"`
	}
	if err := json.Unmarshal(restResp.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode restore response: %v (body=%s)", err, restResp.Body.String())
	}
	if envelope.Data.ExitError != "" {
		t.Errorf("pg_restore exit error: %s", envelope.Data.ExitError)
	}
	if envelope.Data.DumpVersion != expected {
		t.Errorf("dump_version: got %d want %d", envelope.Data.DumpVersion, expected)
	}
	if envelope.Data.ServerVersion != expected {
		t.Errorf("server_version: got %d want %d", envelope.Data.ServerVersion, expected)
	}
	if envelope.Data.Migrated {
		t.Error("migrated should be false when dump_version == server_version")
	}

	// 4. Verify sentinel is back. The pg_restore --clean dropped and
	// recreated the table, so the existing pgxpool prepared statements
	// for that table are invalidated. Reset connections by closing the
	// pool and opening a fresh one would be ideal, but a fresh query
	// works because pgxpool re-prepares on relation OID change.
	var got string
	if err := pool.QueryRow(ctx,
		`SELECT value::text FROM server_settings WHERE key = $1`, sentinelKey).Scan(&got); err != nil {
		t.Fatalf("read sentinel after restore: %v", err)
	}
	if got != sentinelValue {
		t.Errorf("sentinel value: got %q want %q", got, sentinelValue)
	}
}

// TestBackup_DumpNewerThanServer_Integration proves the version gate
// refuses dumps from a newer schema unless ?force=true.
func TestBackup_DumpNewerThanServer_Integration(t *testing.T) {
	skipIfMissingPGTools(t)

	pool, dsn := testdb.NewWithDSN(t)
	_ = pool

	expected, err := migrations.Highest()
	if err != nil {
		t.Fatalf("migrations.Highest: %v", err)
	}

	// Take a fresh dump at the real version.
	dumpHandler := NewBackupHandler(dsn, expected, migrations.FS, slog.Default()).WithReauth(allowReauth{})
	admin := uuid.New()
	dumpResp := download(dumpHandler, admin, mintTicket(t, dumpHandler, admin))
	if dumpResp.Code != http.StatusOK {
		t.Fatalf("download: status %d", dumpResp.Code)
	}
	dump := dumpResp.Body.Bytes()

	// Then construct a handler that *thinks* it expects a lower version.
	staleHandler := NewBackupHandler(dsn, expected-1, migrations.FS, slog.Default())

	body, ct := buildMultipart(t, "backup.dump", dump)
	restReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/restore", body)
	restReq.Header.Set("Content-Type", ct)
	restResp := httptest.NewRecorder()
	staleHandler.Restore(restResp, restReq)
	if restResp.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d body=%s", restResp.Code, restResp.Body.String())
	}

	// Forced retry must succeed.
	body2, ct2 := buildMultipart(t, "backup.dump", dump)
	forceReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/restore?force=true", body2)
	forceReq.Header.Set("Content-Type", ct2)
	forceResp := httptest.NewRecorder()
	staleHandler.Restore(forceResp, forceReq)
	if forceResp.Code != http.StatusOK {
		t.Fatalf("forced restore: status %d body=%s", forceResp.Code, forceResp.Body.String())
	}
}

// TestBackup_PoolParamsInDSN_Integration: the server's pools take pool_*
// sizing from DATABASE_URL (docs/deployment.md), and the HA compose adds
// pgx's default_query_exec_mode. pg_dump and pg_restore (libpq) refuse both,
// and the post-restore goose run (database/sql) sends pool_* to Postgres as
// startup parameters, which it refuses; so download, restore and the
// migrate-forward after a restore all failed on such a DSN.
func TestBackup_PoolParamsInDSN_Integration(t *testing.T) {
	skipIfMissingPGTools(t)

	_, plain := testdb.NewWithDSN(t)
	ctx := context.Background()
	dsn := plain + "&pool_max_conns=4&pool_min_conns=1&pool_max_conn_lifetime=1h&default_query_exec_mode=exec"

	expected, err := migrations.Highest()
	if err != nil {
		t.Fatalf("migrations.Highest: %v", err)
	}
	// One migration back, so the restore below has to migrate forward.
	sqlDB, err := goose.OpenDBWithDriver("pgx", plain)
	if err != nil {
		t.Fatal(err)
	}
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownContext(ctx, sqlDB, "."); err != nil {
		t.Fatalf("goose down: %v", err)
	}
	_ = sqlDB.Close()

	h := NewBackupHandler(dsn, expected, migrations.FS, slog.Default()).WithReauth(allowReauth{})
	admin := uuid.New()
	dumpResp := download(h, admin, mintTicket(t, h, admin))
	if dumpResp.Code != http.StatusOK {
		t.Fatalf("download: status %d, body=%s", dumpResp.Code, dumpResp.Body.String())
	}

	body, contentType := buildMultipart(t, "backup.dump", dumpResp.Body.Bytes())
	restReq := backupReq(http.MethodPost, "/api/v1/admin/restore", "", admin)
	restReq.Body = io.NopCloser(body)
	restReq.Header.Set("Content-Type", contentType)
	restResp := httptest.NewRecorder()
	h.Restore(restResp, restReq)
	if restResp.Code != http.StatusOK {
		t.Fatalf("restore: status %d, body=%s", restResp.Code, restResp.Body.String())
	}
	var envelope struct {
		Data struct {
			ExitError    string `json:"exit_error"`
			Stderr       string `json:"stderr"`
			DumpVersion  int64  `json:"dump_version"`
			Migrated     bool   `json:"migrated"`
			MigrateError string `json:"migrate_error"`
		} `json:"data"`
	}
	if err := json.Unmarshal(restResp.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode restore response: %v (body=%s)", err, restResp.Body.String())
	}
	d := envelope.Data
	if d.ExitError != "" {
		t.Errorf("pg_restore: %s (stderr: %s)", d.ExitError, d.Stderr)
	}
	if d.DumpVersion != expected-1 {
		t.Errorf("dump_version = %d, want %d", d.DumpVersion, expected-1)
	}
	if !d.Migrated || d.MigrateError != "" {
		t.Errorf("migrate forward after restore: migrated=%v error=%q", d.Migrated, d.MigrateError)
	}
}

func buildMultipart(t *testing.T, filename string, content []byte) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	w, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatalf("write multipart body: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return &buf, mw.FormDataContentType()
}
