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
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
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

// TestBackup_RoundTripConverted_Integration: an install from before v3.3, whose
// role is a superuser and owns the extensions too, and the same one after
// convert-app-role.sql. The extensions belong to somebody else then, so
// OnScreen can't drop or re-comment them, as a backup would have it do. The
// restore must do without.
func TestBackup_RoundTripConverted_Integration(t *testing.T) {
	skipIfMissingPGTools(t)
	pool, dsn := testdb.NewConvertedWithDSN(t, func(old *pgxpool.Pool) {
		testBackupRoundTrip(t, old, old.Config().ConnString())
	})
	testBackupRoundTrip(t, pool, dsn)
}

func testBackupRoundTrip(t *testing.T, pool *pgxpool.Pool, dsn string) {
	t.Helper()
	ctx := context.Background()

	runSQL(t, pool, newAdmin, `SELECT ''`)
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
			DumpVersion   int64 `json:"dump_version"`
			ServerVersion int64 `json:"server_version"`
			Migrated      bool  `json:"migrated"`
		} `json:"data"`
	}
	if err := json.Unmarshal(restResp.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode restore response: %v (body=%s)", err, restResp.Body.String())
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

	// 4. Verify sentinel is back. The restore dropped and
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
	runSQL(t, pool, newAdmin, `SELECT ''`)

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

	pool, plain := testdb.NewWithDSN(t)
	runSQL(t, pool, newAdmin, `SELECT ''`)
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
			DumpVersion  int64  `json:"dump_version"`
			Migrated     bool   `json:"migrated"`
			MigrateError string `json:"migrate_error"`
		} `json:"data"`
	}
	if err := json.Unmarshal(restResp.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode restore response: %v (body=%s)", err, restResp.Body.String())
	}
	d := envelope.Data
	if d.DumpVersion != expected-1 {
		t.Errorf("dump_version = %d, want %d", d.DumpVersion, expected-1)
	}
	if !d.Migrated || d.MigrateError != "" {
		t.Errorf("migrate forward after restore: migrated=%v error=%q", d.Migrated, d.MigrateError)
	}
}

// takeBackup downloads a backup as the page does.
func takeBackup(t *testing.T, h *BackupHandler) []byte {
	t.Helper()
	admin := uuid.New()
	resp := download(h, admin, mintTicket(t, h, admin))
	if resp.Code != http.StatusOK {
		t.Fatalf("download: status %d, body=%s", resp.Code, resp.Body.String())
	}
	return resp.Body.Bytes()
}

// restoreBackup uploads a backup as the page does.
func restoreBackup(ctx context.Context, t *testing.T, h *BackupHandler, dump []byte) *httptest.ResponseRecorder {
	t.Helper()
	body, contentType := buildMultipart(t, "backup.dump", dump)
	req := backupReq(http.MethodPost, "/api/v1/admin/restore", "", uuid.New())
	req = req.WithContext(middleware.WithClaims(ctx, &auth.Claims{UserID: uuid.New(), Username: "anna", IsAdmin: true}))
	req.Body = io.NopCloser(body)
	req.Header.Set("Content-Type", contentType)
	resp := httptest.NewRecorder()
	h.Restore(resp, req)
	return resp
}

// runSQL runs statements and returns the first value of the last one's first row.
func runSQL(t *testing.T, pool *pgxpool.Pool, statements ...string) (got string) {
	t.Helper()
	for i, q := range statements {
		if i < len(statements)-1 {
			if _, err := pool.Exec(t.Context(), q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		} else if err := pool.QueryRow(t.Context(), q).Scan(&got); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return got
}

const newAdmin = `INSERT INTO users (username, password_hash, is_admin) VALUES ('anna', 'x', true) ON CONFLICT DO NOTHING`

// migrate moves the schema with goose.
func migrate(t *testing.T, dsn string, move func(ctx context.Context, db *sql.DB) error) {
	t.Helper()
	db, err := goose.OpenDBWithDriver("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := move(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

// TestRestore_OlderBackup_Integration: a backup from before migrations that
// added tables, one of them pointing at the titles, restored over a server
// that has them. pg_restore --clean leaves those tables, which kept the
// current titles beside the backup's files, and then the migrations failed on
// them.
func TestRestore_OlderBackup_Integration(t *testing.T) {
	skipIfMissingPGTools(t)
	pool, dsn := testdb.NewWithDSN(t)
	expected, err := migrations.Highest()
	if err != nil {
		t.Fatal(err)
	}
	const old = 67 // v3.1
	entries := &auditCapture{ch: make(chan gen.InsertAuditLogParams, 9)}
	h := NewBackupHandler(dsn, expected, migrations.FS, slog.Default()).WithReauth(allowReauth{}).WithAudit(audit.New(entries, slog.Default()))
	const (
		addTitle = `INSERT INTO media_items (library_id, type, title, sort_title) SELECT id, 'movie', '%[1]s', '%[1]s' FROM libraries`
		titles   = `SELECT string_agg(title, ', ' ORDER BY title) FROM media_items`
	)
	migrate(t, dsn, func(ctx context.Context, db *sql.DB) error { return goose.DownToContext(ctx, db, ".", old) })
	runSQL(t, pool, newAdmin, `INSERT INTO libraries (name, type, scan_paths, agent) VALUES ('Films', 'movie', '{/films}', 'local')`,
		fmt.Sprintf(addTitle, "One"), fmt.Sprintf(addTitle, "Two"), titles)
	dump := takeBackup(t, h)

	// The server is updated, and life goes on.
	migrate(t, dsn, func(ctx context.Context, db *sql.DB) error { return goose.UpContext(ctx, db, ".") })
	runSQL(t, pool, `DELETE FROM media_items WHERE title = 'Two'`, fmt.Sprintf(addTitle, "Three"),
		`UPDATE users SET username = 'renamed'`, titles)

	resp := restoreBackup(t.Context(), t, h, dump)
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"migrated":true`) || !strings.Contains(resp.Body.String(), `"migrate_error":""`) {
		t.Errorf("restore: %d %s", resp.Code, resp.Body.String())
	}
	if got := runSQL(t, pool, titles); got != "One, Two" {
		t.Errorf("titles: %s", got)
	}
	if got := runSQL(t, pool, `SELECT string_agg(username, ',') FROM users`); got != "anna" {
		t.Errorf("accounts: %s", got)
	}
	if got := runSQL(t, pool, `SELECT max(version_id)::text FROM goose_db_version WHERE is_applied`); got != strconv.FormatInt(expected, 10) {
		t.Errorf("schema version %s, want %d", got, expected)
	}
	// The backup is in place even if a migration after it fails, and the answer
	// says that one did.
	failing := fstest.MapFS{"99999_x.sql": {Data: []byte("-- +goose Up\nSELECT 1/0;\n")}}
	resp = restoreBackup(t.Context(), t, NewBackupHandler(dsn, 99999, failing, slog.Default()).WithReauth(allowReauth{}), dump)
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"migrated":false`) || !strings.Contains(resp.Body.String(), "division by zero") {
		t.Errorf("a migration that fails: %d %s", resp.Code, resp.Body.String())
	}
	// By an administrator the backup doesn't know, so the entry can only name
	// them.
	for found := false; !found; {
		select {
		case p := <-entries.ch:
			found = p.Action == audit.ActionBackupRestore
			if found && (p.UserID.Valid || !strings.Contains(string(p.Detail), `"username":"anna"`)) {
				t.Errorf("audit log: account %v, %s", p.UserID, p.Detail)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no audit entry for the restore")
		}
	}
}

// TestRestore_NothingChanges_Integration: a restore that can't go through,
// for a reason found at the start, in the middle or at the end, leaves the
// server as it was. It used to empty the database first, which also opened
// first-run setup to anyone on the network.
func TestRestore_NothingChanges_Integration(t *testing.T) {
	skipIfMissingPGTools(t)
	temp := t.TempDir()
	t.Setenv("TMPDIR", temp)
	t.Setenv("TMP", temp) // Windows
	pool, dsn := testdb.NewWithDSN(t)
	expected, err := migrations.Highest()
	if err != nil {
		t.Fatal(err)
	}
	h := NewBackupHandler(dsn, expected, migrations.FS, slog.Default()).WithReauth(allowReauth{})
	// Enough that a cut goes through the rows, past what is read first.
	runSQL(t, pool, `INSERT INTO server_settings (key, value) SELECT 'filler' || g, md5(g::text) || md5((g + 1)::text) FROM generate_series(1, 20000) g`, `SELECT ''`)
	noAdmin := takeBackup(t, h)
	runSQL(t, pool, newAdmin, `SELECT ''`)
	good := takeBackup(t, h)
	const state = `SELECT (SELECT string_agg(username, ',') FROM users) || (SELECT md5(string_agg(key || value, ',' ORDER BY key)) FROM server_settings)
		|| (SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace)`
	before := runSQL(t, pool, state)
	// The minor version of the file's format, after "PGDMP" and the major one.
	newer := bytes.Clone(good)
	newer[6] = 99
	// Too large to be kept in memory.
	picture := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 40<<20)...)

	for _, c := range []struct {
		name, code string
		status     int
		dump       []byte
		prepare    string
	}{
		{"cut off", "BACKUP_UNREADABLE", http.StatusUnprocessableEntity, good[:len(good)*7/10], ""},
		{"not a backup", "is damaged or isn't an OnScreen backup", http.StatusUnprocessableEntity, picture, ""},
		{"from newer tools", "made with newer PostgreSQL tools", http.StatusUnprocessableEntity, newer, ""},
		{"no administrator in it", "BACKUP_NO_ADMIN", http.StatusUnprocessableEntity, noAdmin, ""},
		{"something else is built on the tables", "RESTORE_FAILED", http.StatusInternalServerError, good,
			`CREATE SCHEMA reports CREATE VIEW accounts AS SELECT username FROM public.users`},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.prepare != "" {
				runSQL(t, pool, c.prepare, `SELECT ''`)
			}
			resp := restoreBackup(t.Context(), t, h, c.dump)
			if resp.Code != c.status || !strings.Contains(resp.Body.String(), c.code) || !strings.Contains(resp.Body.String(), "Nothing was changed") {
				t.Errorf("%d %s", resp.Code, resp.Body.String())
			}
			if after := runSQL(t, pool, state); after != before {
				t.Errorf("the database changed from %s to %s", before, after)
			}
		})
	}
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("left in the temp folder: %v %v", left, err)
	}
}

// TestRestore_ClosedTab_Integration: once the file has arrived, a browser tab
// that is closed, or a proxy that stops waiting, ends neither the restore nor
// the migrations of an older backup.
func TestRestore_ClosedTab_Integration(t *testing.T) {
	skipIfMissingPGTools(t)
	pool, dsn := testdb.NewWithDSN(t)
	expected, err := migrations.Highest()
	if err != nil {
		t.Fatal(err)
	}
	h := NewBackupHandler(dsn, expected, migrations.FS, slog.Default()).WithReauth(allowReauth{})
	runSQL(t, pool, newAdmin, `SELECT ''`)
	migrate(t, dsn, func(ctx context.Context, db *sql.DB) error { return goose.DownContext(ctx, db, ".") })
	dump := takeBackup(t, h)
	migrate(t, dsn, func(ctx context.Context, db *sql.DB) error { return goose.UpContext(ctx, db, ".") })
	runSQL(t, pool, `UPDATE users SET username = 'renamed'`, `SELECT ''`)

	// Hold on to a table, so that the restore has to wait halfway in.
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(t.Context()))
	if _, err := tx.Exec(t.Context(), `LOCK TABLE users IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, closeTab := context.WithCancel(t.Context())
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- restoreBackup(ctx, t, h, dump) }()
	for waiting := "0"; waiting == "0"; time.Sleep(20 * time.Millisecond) {
		select {
		case resp := <-done:
			t.Fatalf("over before it had to wait: %d %s", resp.Code, resp.Body.String())
		default:
		}
		waiting = runSQL(t, pool, `SELECT count(*)::text FROM pg_locks WHERE relation = 'users'::regclass AND NOT granted`)
	}
	closeTab()
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if resp := <-done; resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"migrated":true`) {
		t.Errorf("restore: %d %s", resp.Code, resp.Body.String())
	}
	if got := runSQL(t, pool, `SELECT string_agg(username, ',') FROM users`); got != "anna" {
		t.Errorf("accounts: %s", got)
	}
}

// TestRunGooseUp_Deadlock_Integration: the migrations after a restore run while
// the server is in use, and one that is ended because it and a request wait for
// each other starts again.
func TestRunGooseUp_Deadlock_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	runSQL(t, pool, `CREATE TABLE a (); CREATE TABLE b ()`, `SELECT ''`)
	request, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer request.Rollback(context.WithoutCancel(t.Context()))
	if _, err := request.Exec(t.Context(), `LOCK TABLE b`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- runGooseUp(t.Context(), dsn, fstest.MapFS{"99999_x.sql": {Data: []byte("-- +goose Up\nLOCK TABLE a;\nLOCK TABLE b;\nCREATE TABLE c ();\n")}})
	}()
	for waiting := "0"; waiting == "0"; time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("over before it had to wait: %v", err)
		default:
		}
		waiting = runSQL(t, pool, `SELECT count(*)::text FROM pg_locks WHERE relation = 'b'::regclass AND NOT granted`)
	}
	// PostgreSQL ends the one that has waited for a second, normally the
	// migration. On a slow machine it can be this one, which is fine too.
	if _, err := request.Exec(t.Context(), `LOCK TABLE a`); err != nil {
		t.Log(err)
	}
	if err := request.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	runSQL(t, pool, `SELECT count(*)::text FROM c`)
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
