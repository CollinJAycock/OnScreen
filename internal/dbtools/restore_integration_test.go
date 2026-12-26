//go:build integration

package dbtools

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/onscreen/onscreen/internal/testdb"
)

// TestRestore_Integration: what a restore replaces, what it leaves alone, and
// that it is all or nothing. The admin page's side of it is in
// internal/api/v1.
func TestRestore_Integration(t *testing.T) {
	pgRestore, err := exec.LookPath("pg_restore")
	if err != nil {
		t.Skip(err)
	}
	ctx := t.Context()
	pool, dsn := testdb.NewWithDSN(t)
	run := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	ask := func(sql string) (s string) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	// Everything in the public schema, without the extensions and what is theirs.
	const inPublic = ` FROM pg_depend d
		WHERE refclassid = 'pg_namespace'::regclass AND refobjid = 'public'::regnamespace
		  AND classid <> 'pg_extension'::regclass AND NOT EXISTS (
			SELECT 1 FROM pg_depend e WHERE e.classid = d.classid AND e.objid = d.objid AND e.deptype = 'e')`

	run(`INSERT INTO users (username, password_hash, is_admin) VALUES ('anna', 'x', true)`)
	dump := func(options ...string) (archive string) {
		t.Helper()
		archive = filepath.Join(t.TempDir(), "a.dump")
		options = append(options, "--format=custom", "--no-owner", "--no-acl", "--file="+archive, dsn)
		if out, err := exec.CommandContext(ctx, "pg_dump", options...).CombinedOutput(); err != nil {
			t.Fatalf("pg_dump: %v %s", err, out)
		}
		return archive
	}
	archive := dump()
	objects := ask(`SELECT count(*)::text` + inPublic)
	fine := func(context.Context, pgx.Tx) error { return nil }
	done := func(context.Context) {}
	never := func(context.Context) { t.Error("went on after a restore that failed") }

	// What a later version might add, of every kind, tied to what is there.
	run(`CREATE TYPE mood AS ENUM ('good');
		CREATE DOMAIN score AS int CHECK (VALUE > 0);
		CREATE TABLE later (id uuid REFERENCES users (id), m mood, s score);
		CREATE FUNCTION later_users(m mood) RETURNS SETOF users LANGUAGE sql AS 'SELECT * FROM users';
		CREATE FUNCTION fold(text) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT lower($1)';
		CREATE INDEX later_fold ON users (fold(username));
		CREATE VIEW later_view AS SELECT id, m FROM later;
		CREATE MATERIALIZED VIEW later_matview AS SELECT id FROM later;
		CREATE VIEW later_top AS SELECT id FROM later_matview;
		CREATE MATERIALIZED VIEW later_peak AS SELECT id FROM later_top;
		CREATE FUNCTION later_peaks() RETURNS SETOF later_peak LANGUAGE sql AS 'SELECT * FROM later_peak';
		CREATE SEQUENCE later_seq;
		DELETE FROM users; INSERT INTO users (username, password_hash) VALUES ('carl', 'x')`)
	// Somebody else's, in the same database.
	run(`CREATE SCHEMA reports; CREATE TABLE reports.mine (n int); INSERT INTO reports.mine VALUES (42)`)

	t.Run("the last check says no", func(t *testing.T) {
		no := errors.New("no")
		var seen string
		err := Restore(ctx, dsn, pgRestore, archive, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT string_agg(username, ',') FROM public.users`).Scan(&seen); err != nil {
				return err
			}
			return no
		}, never)
		if !errors.Is(err, no) || seen != "anna" {
			t.Errorf("%v, and the check saw %q", err, seen)
		}
		if got := ask(`SELECT string_agg(username, ',') FROM users`); got != "carl" {
			t.Errorf("afterwards: %q", got)
		}
		run(`SELECT * FROM later_view, later_users('good')`)
	})

	t.Run("something is built on the tables", func(t *testing.T) {
		run(`CREATE VIEW reports.accounts AS SELECT username FROM public.users`)
		err := Restore(ctx, dsn, pgRestore, archive, fine, never)
		if err == nil || !strings.Contains(err.Error(), "depend") {
			t.Errorf("got %v", err)
		}
		if got := ask(`SELECT username FROM reports.accounts`); got != "carl" {
			t.Errorf("afterwards: %q", got)
		}
		run(`DROP VIEW reports.accounts`)
	})

	t.Run("somebody keeps using a table", func(t *testing.T) {
		defer func(wait string, tries int) { tableLockWait, tableLockTries = wait, tries }(tableLockWait, tableLockTries)
		tableLockWait, tableLockTries = "100ms", 2
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `LOCK TABLE users IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		if err := Restore(ctx, dsn, pgRestore, archive, fine, never); !errors.Is(err, ErrTablesBusy) {
			t.Errorf("got %v", err)
		}
		if got := ask(`SELECT string_agg(username, ',') FROM users`); got != "carl" {
			t.Errorf("afterwards: %q", got)
		}
		// Now somebody who lets go of it before the second try.
		free := make(chan error, 1)
		time.AfterFunc(500*time.Millisecond, func() { free <- tx.Rollback(ctx) })
		no := errors.New("no")
		if err := Restore(ctx, dsn, pgRestore, archive, func(context.Context, pgx.Tx) error { return no }, never); !errors.Is(err, no) {
			t.Errorf("once the table is free: %v", err)
		}
		if err := <-free; err != nil {
			t.Error(err)
		}
	})

	t.Run("replaces everything of OnScreen's", func(t *testing.T) {
		var second error
		if err := Restore(ctx, dsn, pgRestore, archive, fine, func(ctx context.Context) {
			second = Restore(ctx, dsn, pgRestore, archive, fine, never)
		}); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(second, ErrRestoreRunning) {
			t.Errorf("another one before this one was done: %v", second)
		}
		if got := ask(`SELECT string_agg(username, ',') FROM users`); got != "anna" {
			t.Errorf("accounts: %q", got)
		}
		if got := ask(`SELECT count(*)::text` + inPublic); got != objects {
			t.Errorf("%s objects, were %s", got, objects)
		}
		if got := ask(`SELECT n::text FROM reports.mine`); got != "42" {
			t.Errorf("the other schema: %q", got)
		}
	})

	t.Run("the connection breaks at the commit", func(t *testing.T) {
		run(`UPDATE users SET username = 'renamed'`)
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		u.Host = breakAtCommit(t, u.Host)
		if err := Restore(ctx, u.String(), pgRestore, archive, fine, never); !errors.Is(err, ErrCommitUnknown) {
			t.Errorf("got %v", err)
		}
		if got := ask(`SELECT string_agg(username, ',') FROM users`); got != "anna" {
			t.Errorf("it was committed, but the accounts are %q", got)
		}
	})

	// A database made without a UTF-8 locale, or a backup from one.
	t.Run("another encoding than UTF-8", func(t *testing.T) {
		err := Restore(ctx, dsn+"&client_encoding=SQL_ASCII", pgRestore, dump("--encoding=SQL_ASCII"), func(ctx context.Context, tx pgx.Tx) error {
			var n int
			return tx.QueryRow(ctx, `SELECT 1 FROM public.users WHERE username = $1`, "anna").Scan(&n)
		}, done)
		if err != nil {
			t.Error(err)
		}
	})

	t.Run("a request and the restore wait for each other", func(t *testing.T) {
		request, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer request.Rollback(ctx)
		if _, err := request.Exec(ctx, `LOCK TABLE users IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		restored := make(chan error, 1)
		go func() { restored <- Restore(ctx, dsn, pgRestore, archive, fine, done) }()
		for waiting := "0"; waiting == "0" && len(restored) == 0; time.Sleep(20 * time.Millisecond) {
			waiting = ask(`SELECT count(*)::text FROM pg_locks WHERE relation = 'users'::regclass AND NOT granted`)
		}
		// A table dropped before users. PostgreSQL ends the one of the two that
		// has waited for a second, normally the restore.
		if _, err := request.Exec(ctx, `SELECT 1 FROM libraries`); err != nil {
			t.Log(err)
		}
		_ = request.Rollback(ctx)
		if err := <-restored; err != nil {
			t.Error(err)
		}
	})

	// The backup may be from a database whose owner has another name.
	t.Run("no owners", func(t *testing.T) {
		if err := unpackStatements(ctx, pgRestore, archive, "pre-data", func(sql string) error {
			if strings.Contains(sql, " OWNER TO ") {
				return errors.New("it names the owner")
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	})

	// PostgreSQL builds every index it was sent, even for a server that has been
	// stopped, and the one started next waits for the tables.
	t.Run("one index at a time", func(t *testing.T) {
		most := 0
		err := unpackStatements(ctx, pgRestore, archive, "post-data", func(sql string) error {
			most = max(most, strings.Count(sql, "CREATE INDEX")+strings.Count(sql, "ADD CONSTRAINT"))
			return nil
		})
		if err != nil || most != 1 {
			t.Errorf("%d in one go, %v", most, err)
		}
	})

	// If this fails, a migration added a kind of object that dropStatements
	// doesn't know, and restoring a backup from before it would fail.
	t.Run("nothing stays behind", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if err := dropAll(ctx, tx); err != nil {
			t.Fatal(err)
		}
		var rest string
		if err := tx.QueryRow(ctx, `SELECT coalesce(string_agg(pg_describe_object(classid, objid, 0), ', '), '')`+inPublic).Scan(&rest); err != nil || rest != "" {
			t.Errorf("still in the public schema: %s %v", rest, err)
		}
	})
}

// breakAtCommit stands between one client and the database. It passes on the
// commit, but not the answer: like a pooler whose database is gone, it has one
// of its own.
func breakAtCommit(t *testing.T, database string) (address string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		client, err := l.Accept()
		if err != nil {
			return
		}
		defer client.Close()
		server, err := net.Dial("tcp", database)
		if err != nil {
			return
		}
		defer server.Close()
		var committing atomic.Bool
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			buf := make([]byte, 64<<10)
			for {
				n, err := server.Read(buf)
				if err != nil || committing.Load() {
					return
				}
				_, _ = client.Write(buf[:n])
			}
		}()
		buf := make([]byte, 64<<10)
		for {
			n, err := client.Read(buf)
			if err != nil {
				return
			}
			committing.Store(bytes.Contains(buf[:n], []byte("commit\x00")))
			_, _ = server.Write(buf[:n])
			if committing.Load() {
				<-answered
				msg, _ := (&pgproto3.ErrorResponse{Severity: "FATAL", Code: "08P01", Message: "server conn crashed?"}).Encode(nil)
				_, _ = client.Write(msg)
				return
			}
		}
	}()
	return l.Addr().String()
}
