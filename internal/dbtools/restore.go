package dbtools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrBadArchive means a backup can't be read to its end: it is damaged,
	// cut off, or not one that pg_dump --format=custom wrote.
	ErrBadArchive = errors.New("the backup can't be read to its end")
	// ErrRestoreRunning means another restore of this database isn't done yet.
	ErrRestoreRunning = errors.New("another restore is running")
	// ErrTablesBusy means somebody kept using the tables, so they couldn't be
	// replaced.
	ErrTablesBusy = errors.New("the tables are in use")
	// ErrCommitUnknown means the connection broke while the restore was being
	// committed, so it may or may not have taken effect. After any other error
	// of Restore the database is as it was.
	ErrCommitUnknown = errors.New("the restore may or may not have taken effect")
)

// How long Restore waits for the tables: this long for a lock, so that the
// server's requests, which queue up behind it, get on in between, and this
// often. A nightly backup of a large database holds on to them for minutes.
// (Variables, for the tests.)
var (
	tableLockWait  = "10s"
	tableLockTries = 12
)

// Restore replaces what OnScreen has in the database with the contents of a
// backup (pg_dump --format=custom), or changes nothing.
//
// It is one transaction, from dropping the old tables to the last index on the
// new ones. Whatever goes wrong on the way (a damaged file, a full disk, a
// server that is stopped) leaves the database as it was, and nobody else sees
// it half restored, or without accounts and so open to first-run setup. Until
// it is done, everybody else's queries wait.
//
// pg_restore can't do that itself. Its --single-transaction gives up at the
// first statement the database refuses, and some are refused on a good restore
// (a setting only a newer PostgreSQL knows, extensions another role owns). So
// it only unpacks the backup, and the statements run here.
//
// Everything this role owns in the public schema is replaced, not only what
// the backup has: what a newer version added would stay, keep the tables it
// refers to from being dropped, and make the migrations that add it fail.
// Extensions, other schemas and other roles' tables are left alone. If
// something of theirs is built on OnScreen's tables, or has the name of one in
// the backup, the restore is refused.
//
// check runs before the commit, in the transaction, where every name needs its
// schema. Its error undoes the restore. after runs when the restore has taken
// effect, and until it is done no other restore starts: that one would drop the
// tables that after may be migrating.
func Restore(ctx context.Context, dsn, pgRestore, archive string, check func(context.Context, pgx.Tx) error, after func(context.Context)) error {
	cfg, err := pgx.ParseConfig(StripPoolParams(dsn))
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	// Not pgx's simple protocol, which insists on UTF-8: this database, or the
	// one the backup is from, may have another encoding.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	var tx pgx.Tx
	defer func() { // undoes what isn't committed, and lets the next restore in
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if tx != nil {
			_ = tx.Rollback(ctx)
		}
		_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock_all()`)
		_ = conn.Close(ctx)
	}()

	var free bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext('onscreen:restore'))`).Scan(&free); err != nil {
		return err
	}
	if !free {
		return ErrRestoreRunning
	}
	tx, err = beginEmpty(ctx, conn)
	if err != nil {
		return err
	}
	err = unpack(ctx, pgRestore, archive,
		func(sql string) error {
			_, err := tx.Exec(ctx, sql)
			return err
		},
		func(sql string, rows io.Reader) error {
			_, err := conn.PgConn().CopyFrom(ctx, rows, sql)
			return err
		})
	if err != nil {
		return err
	}
	if conn.PgConn().TxStatus() != 'T' {
		return fmt.Errorf("%w: the backup ended the transaction itself", ErrCommitUnknown)
	}
	if err := check(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		// Whatever the error says: a pooler has one of its own for a database
		// that is gone. One that only refuses leaves the connection open.
		if conn.IsClosed() {
			return fmt.Errorf("%w: %w", ErrCommitUnknown, err)
		}
		return err
	}
	after(ctx)
	return nil
}

// CheckArchive reads a backup to its end without touching a database, so that
// a damaged one is refused before anything has to wait for it.
func CheckArchive(ctx context.Context, pgRestore, archive string) error {
	return unpack(ctx, pgRestore, archive,
		func(string) error { return nil },
		func(_ string, rows io.Reader) error {
			_, err := io.Copy(io.Discard, rows)
			return err
		})
}

// beginEmpty starts a transaction and drops everything of OnScreen's in it.
func beginEmpty(ctx context.Context, conn *pgx.Conn) (pgx.Tx, error) {
	for try := 1; ; try++ {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return nil, err
		}
		if err = dropAll(ctx, tx); err == nil {
			return tx, nil
		}
		_ = tx.Rollback(ctx)
		// A deadlock with a request, or a lock that didn't come free in time.
		// Nothing has happened yet, so start again.
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || (pgErr.Code != "40P01" && pgErr.Code != "55P03") {
			return nil, err
		}
		if try == tableLockTries {
			return nil, fmt.Errorf("%w: %w", ErrTablesBusy, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// dropStatements lists the DROP statements for what the current role owns in
// the public schema, in an order that needs no CASCADE: one of those would
// also take what somebody else built on it. Views go first, each before the
// ones it reads (counted to 50, because two could read each other). Functions
// stand on both sides of the tables, since a table's index can use one, and
// one can return a table's rows, or a view's: those go before the views. A
// column's own sequence, an index, a trigger and a table's statistics go with
// their table.
const dropStatements = `
WITH RECURSIVE me AS (SELECT oid FROM pg_roles WHERE rolname = current_user),
     ext AS (SELECT classid, objid FROM pg_depend WHERE deptype = 'e'),
     views (oid, height) AS (
	SELECT oid, 0 FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind IN ('v', 'm')
	UNION
	SELECT r.ev_class, v.height + 1 FROM views v
	JOIN pg_depend d ON d.classid = 'pg_rewrite'::regclass AND d.refclassid = 'pg_class'::regclass AND d.refobjid = v.oid
	JOIN pg_rewrite r ON r.oid = d.objid AND r.ev_class <> v.oid
	WHERE v.height < 50),
     todo AS (
	SELECT CASE WHEN c.relkind IN ('v', 'm') THEN -(SELECT max(height) FROM views WHERE views.oid = c.oid)
	            WHEN c.relkind = 'f' THEN 4 WHEN c.relkind = 'S' THEN 7 ELSE 5 END AS ord,
	       CASE c.relkind WHEN 'm' THEN 'MATERIALIZED VIEW' WHEN 'v' THEN 'VIEW' WHEN 'f' THEN 'FOREIGN TABLE'
	                      WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END AS kind,
	       c.oid::regclass::text AS name
	FROM pg_class c
	WHERE c.relnamespace = 'public'::regnamespace AND c.relowner = (SELECT oid FROM me)
	  AND c.relkind IN ('r', 'p', 'v', 'm', 'S', 'f')
	  AND ('pg_class'::regclass, c.oid) NOT IN (SELECT classid, objid FROM ext)
	  AND NOT (c.relkind = 'S' AND EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass
	           AND d.objid = c.oid AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i')))
	UNION ALL
	SELECT coalesce((SELECT min(CASE WHEN coalesce(t.typrelid, d.refobjid) IN (SELECT oid FROM views) THEN -51 ELSE 3 END)
	                 FROM pg_depend d LEFT JOIN pg_type t ON d.refclassid = 'pg_type'::regclass AND t.oid = d.refobjid
	                 WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid
	                   AND (d.refclassid = 'pg_class'::regclass OR t.typrelid <> 0)), 6),
	       'ROUTINE', p.oid::regprocedure::text
	FROM pg_proc p
	WHERE p.pronamespace = 'public'::regnamespace AND p.proowner = (SELECT oid FROM me)
	  AND ('pg_proc'::regclass, p.oid) NOT IN (SELECT classid, objid FROM ext)
	UNION ALL
	SELECT 8, 'TYPE', t.oid::regtype::text
	FROM pg_type t LEFT JOIN pg_class c ON c.oid = t.typrelid
	WHERE t.typnamespace = 'public'::regnamespace AND t.typowner = (SELECT oid FROM me)
	  AND (t.typtype IN ('e', 'd', 'r') OR (t.typtype = 'c' AND c.relkind = 'c'))
	  AND ('pg_type'::regclass, t.oid) NOT IN (SELECT classid, objid FROM ext)
)
SELECT format('DROP %s %s', kind, string_agg(name, ', ' ORDER BY name))
FROM todo GROUP BY ord, kind ORDER BY ord`

func dropAll(ctx context.Context, tx pgx.Tx) error {
	// No limit of the operator's may end the transaction halfway, or afterwards
	// the connection, and with it the lock against other restores. Not every
	// PostgreSQL has all of these settings.
	if _, err := tx.Exec(ctx, `
		SELECT set_config(name, CASE name WHEN 'lock_timeout' THEN '`+tableLockWait+`' ELSE '0' END, false) FROM pg_settings
		WHERE name IN ('statement_timeout', 'lock_timeout', 'transaction_timeout', 'idle_in_transaction_session_timeout', 'idle_session_timeout')`); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, dropStatements)
	if err != nil {
		return err
	}
	drops, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, sql := range drops {
		if _, err := tx.Exec(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}

// unpack has pg_restore turn a backup into SQL. run gets the statements, copyIn
// a COPY ... FROM stdin statement and its rows, both in order.
func unpack(ctx context.Context, pgRestore, archive string, run func(sql string) error, copyIn func(sql string, rows io.Reader) error) error {
	// A section at a time: only the data section has rows, and it has nothing
	// else, so a line that starts with COPY can't be part of a function there.
	if err := unpackStatements(ctx, pgRestore, archive, "pre-data", run); err != nil {
		return err
	}
	if err := unpackData(ctx, pgRestore, archive, run, copyIn); err != nil {
		return err
	}
	return unpackStatements(ctx, pgRestore, archive, "post-data", run)
}

// unpackCommand asks for the public schema only. The rest of a backup is the
// extensions, which are there already and which only their owner may comment
// on, and schemas that somebody else made.
func unpackCommand(ctx context.Context, pgRestore, archive, section string) (cmd *exec.Cmd, stderr *bytes.Buffer) {
	cmd = exec.CommandContext(ctx, pgRestore, "--schema=public", "--section="+section, "--no-owner", "--no-acl", "--file=-", archive)
	stderr = &bytes.Buffer{}
	cmd.Stderr = stderr
	return cmd, stderr
}

// badArchive is the error for a pg_restore that gave up, in its own words.
func badArchive(ctx context.Context, err error, stderr *bytes.Buffer) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("%w: %s", ErrBadArchive, msg)
	}
	return fmt.Errorf("%w: %w", ErrBadArchive, err)
}

// unpackStatements passes a section on, and only if pg_restore finished it. It
// is one piece, because functions hold semicolons too, and finding where each
// statement ends would take a parser. In the post-data section there are no
// functions, and each index or key is a piece: PostgreSQL works through a
// message to its end even if this program is gone, with all tables locked.
func unpackStatements(ctx context.Context, pgRestore, archive, section string, run func(sql string) error) error {
	cmd, stderr := unpackCommand(ctx, pgRestore, archive, section)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return badArchive(ctx, err, stderr)
	}
	script := stdout.String()
	if runtime.GOOS == "windows" {
		// pg_restore's standard output is in text mode there, and the \r it
		// adds would end up in the text of functions.
		script = strings.ReplaceAll(script, "\r\n", "\n")
	}
	var sql strings.Builder
	for line := range strings.Lines(script) {
		if section == "post-data" && strings.HasPrefix(line, "-- Name: ") {
			if err := run(sql.String()); err != nil {
				return err
			}
			sql.Reset()
		}
		if !skipLine(line) {
			sql.WriteString(line)
		}
	}
	return run(sql.String())
}

func unpackData(ctx context.Context, pgRestore, archive string, run func(sql string) error, copyIn func(sql string, rows io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, stderr := unpackCommand(ctx, pgRestore, archive, "data")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = readData(bufio.NewReaderSize(stdout, 64<<10), run, copyIn)
	if err != nil && !errors.Is(err, ErrBadArchive) {
		cancel() // the database refused something, and there may be gigabytes left
		_ = cmd.Wait()
		return err
	}
	_, _ = io.Copy(io.Discard, stdout)
	if waitErr := cmd.Wait(); waitErr != nil {
		return badArchive(ctx, waitErr, stderr)
	}
	return err
}

// skipLine reports whether a line isn't for the database: commands to psql
// (\restrict), and a setting that a server older than pg_restore doesn't know.
// dropAll has seen to that one.
func skipLine(line string) bool {
	return strings.HasPrefix(line, `\restrict `) || strings.HasPrefix(line, `\unrestrict `) || strings.HasPrefix(line, "SET transaction_timeout ")
}

// readData reads the data section: COPY statements with their rows, and single
// lines that set something. A backup made with pg_dump --inserts has others and
// isn't supported.
func readData(r *bufio.Reader, run func(sql string) error, copyIn func(sql string, rows io.Reader) error) error {
	for {
		line, readErr := r.ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "" || strings.HasPrefix(line, "--") || skipLine(line):
		case strings.HasPrefix(line, "COPY ") && strings.HasSuffix(line, " FROM stdin;"):
			rows := &copyRows{r: r}
			err := copyIn(line, rows)
			if rows.err != nil {
				return rows.err // the reason, if the database gave up too
			}
			if err != nil {
				return err
			}
		case strings.HasSuffix(line, ";") && (strings.HasPrefix(line, "SET ") || strings.HasPrefix(line, "SELECT pg_catalog.set")):
			if err := run(line); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%w: unexpected line in its data: %.80q", ErrBadArchive, line)
		}
		if readErr == io.EOF {
			return nil
		}
	}
}

// copyRows reads the rows after a COPY statement, up to the line with \. that
// ends them. No row can look like that, because a backslash in one is doubled.
// For the same reason a \r at the end of a line isn't the row's, but
// pg_restore's (see unpackStatements), and is left out.
type copyRows struct {
	r    *bufio.Reader
	rest []byte // of what was read last
	mid  bool   // inside a line that is longer than the buffer
	done bool
	err  error
}

func (c *copyRows) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		if c.err != nil {
			return 0, c.err
		}
		if c.done {
			return 0, io.EOF
		}
		line, err := c.r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			if line[len(line)-1] == '\r' { // look at it together with what follows
				_ = c.r.UnreadByte()
				line = line[:len(line)-1]
			}
			c.rest, c.mid = line, true
			continue
		}
		if err == io.EOF {
			err = fmt.Errorf("%w: the rows of a table have no end", ErrBadArchive)
		}
		if c.err = err; err != nil {
			continue
		}
		if n := len(line); n > 1 && line[n-2] == '\r' {
			line[n-2] = '\n'
			line = line[:n-1]
		}
		if !c.mid && string(line) == "\\.\n" {
			c.done = true
			continue
		}
		c.rest, c.mid = line, false
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}
