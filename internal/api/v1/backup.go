package v1

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"

	_ "github.com/jackc/pgx/v5/stdlib" // goose driver for post-restore migrate-up

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/dbtools"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/valkey"
)

// BackupHandler exposes admin-only DB backup/restore operations.
//
// Backup streams a pg_dump custom-format archive (already compressed) as
// the response body. Restore accepts a multipart upload, spools it to a
// temp file, peeks at the embedded goose_db_version table to determine
// the schema version captured in the dump, and gates the restore on that
// version:
//
//   - dump version > server version: refuse with 409 (the dump references
//     schema this binary doesn't know about; restoring would leave the
//     server unable to read the data). Operator can pass ?force=true to
//     attempt anyway.
//   - dump version == server version: restore proceeds normally.
//   - dump version  < server version: restore proceeds, then the handler
//     runs `goose up` against the restored database so the schema ends up
//     matching this binary's expectations. The operator does not have to
//     remember a follow-up step.
//
// The restore itself is all or nothing (dbtools.Restore).
//
// Requires pg_dump and pg_restore on PATH. They ship in the runtime
// Docker image via the postgresql17-client Alpine package.
type BackupHandler struct {
	databaseURL     string
	logger          *slog.Logger
	audit           *audit.Logger
	expectedVersion int64
	migFS           fs.FS // used by goose to bring an older restored dump forward
	reauth          ReauthVerifier
	// tickets holds the one-time download tickets the step-up mints
	// (DownloadTicket) and Download spends. In-process until
	// WithDownloadTickets shares them through Valkey.
	tickets *backupTickets
}

// NewBackupHandler builds a handler bound to a database URL and the
// migrations FS that defines what schema version this binary expects.
// expectedVersion is precomputed (HighestVersion of migFS) so the handler
// doesn't re-scan on every request and can fail loudly at startup if the
// FS is malformed.
func NewBackupHandler(databaseURL string, expectedVersion int64, migFS fs.FS, logger *slog.Logger) *BackupHandler {
	return &BackupHandler{
		databaseURL:     databaseURL,
		logger:          logger,
		expectedVersion: expectedVersion,
		migFS:           migFS,
		tickets:         newBackupTickets(nil, logger),
	}
}

// WithDownloadTickets shares download tickets through Valkey, so the step-up
// and the download can land on different API instances. nil keeps them in
// this process.
func (h *BackupHandler) WithDownloadTickets(v *valkey.Client) *BackupHandler {
	h.tickets = newBackupTickets(v, h.logger)
	return h
}

// auditActionBackupRestoreDenied records a restore refused at step-up
// re-authentication (the dump is never applied). Named alongside
// audit.ActionBackupRestore, the way settings.worker_credentials.denied pairs
// with its reveal.
const auditActionBackupRestoreDenied = "backup.restore.denied"

// auditActionBackupDownloadDenied records a backup download ticket refused at
// step-up re-authentication: what a hijacked admin session trying to pull the
// database looks like.
const auditActionBackupDownloadDenied = "backup.download.denied"

// WithAudit wires the audit logger so backup/restore actions are recorded.
func (h *BackupHandler) WithAudit(a *audit.Logger) *BackupHandler {
	h.audit = a
	return h
}

// WithReauth requires a step-up credential check (password, plus TOTP when the
// admin has 2FA) before a restore runs and before a download ticket is minted.
// A download hands over every password hash and encrypted secret on the
// server, so it needs the same re-proof as a restore. Restore destroys the whole database and
// runs as the app's DB role, so it must not be reachable on an admin session
// alone (a stolen cookie or an XSS-driven request) — the operator must re-prove
// their password at the moment of restore. nil leaves restore gated only by the
// admin check + CSRF guard.
func (h *BackupHandler) WithReauth(v ReauthVerifier) *BackupHandler {
	h.reauth = v
	return h
}

// DownloadTicket handles POST /api/v1/admin/backup/ticket: the step-up for a
// backup download. Body {"password", "totp_code"} (the admin's own; the code
// only with 2FA on). On success it returns a one-time ticket, valid for
// backupTicketTTL and only for this admin, that GET /admin/backup?ticket=
// spends. Without it a stolen admin cookie or bearer, or one XSS fetch in an
// admin tab, pulled the whole database (every bcrypt hash to crack offline) in
// one GET. A federated admin has no local password and proceeds, as with
// restore (logged). A refused step-up is audited as backup.download.denied.
func (h *BackupHandler) DownloadTicket(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	if h.reauth == nil {
		// Never in production (ValidateSecurityDeps refuses to start without
		// it); fail closed rather than mint a ticket with no step-up.
		respond.Fail(w, r, http.StatusNotImplemented, "NOT_CONFIGURED", "error.backup.stepUpUnavailable", nil)
		return
	}
	body, ok := decodeStepUpBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	actor := claims.UserID
	switch err := h.reauth.VerifyReauth(ctx, actor, body.Password, body.TOTPCode); {
	case err == nil:
	case errors.Is(err, ErrReauthNoLocalPassword):
		if h.logger != nil {
			h.logger.WarnContext(ctx, "backup: step-up skipped for federated admin (no local password)", "user_id", actor)
		}
	default:
		if h.logger != nil {
			h.logger.WarnContext(ctx, "backup: download step-up failed", "user_id", actor)
		}
		if h.audit != nil {
			h.audit.Log(ctx, &actor, auditActionBackupDownloadDenied, "backup", nil, audit.ClientIP(r))
		}
		respond.Fail(w, r, http.StatusForbidden, "REAUTH_FAILED", "error.reauth.incorrectParens", nil)
		return
	}
	ticket, expires, err := h.tickets.mint(ctx, actor)
	if err != nil {
		if h.logger != nil {
			h.logger.ErrorContext(ctx, "backup: mint download ticket", "err", err)
		}
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, map[string]any{
		"ticket":     ticket,
		"expires_at": expires.UTC(),
	})
}

// Download handles GET /api/v1/admin/backup?ticket=<ticket>.
//
// The ticket comes from DownloadTicket (the admin's password step-up) and is
// spent here: one download per step-up, by the admin who earned it. Without a
// live ticket the answer is 403 BACKUP_TICKET_REQUIRED, before pg_dump runs.
//
// Streams a pg_dump custom-format archive named
// onscreen-backup-YYYYMMDD-HHMMSS-vN.dump where N is the current schema
// version. The archive is internally compressed, so there is no extra
// gzip layer. The schema version is also surfaced via the
// X-OnScreen-Schema-Version header so the UI can label the file without
// re-parsing the filename.
//
// pg_dump must exist on PATH. The Docker runtime installs it via
// postgresql-client; for local dev, install the Postgres client tools.
func (h *BackupHandler) Download(w http.ResponseWriter, r *http.Request) {
	// Clear the per-request read/write deadlines. The API server sets
	// ReadTimeout 30s / WriteTimeout 60s to bound ordinary JSON handlers, but a
	// pg_dump of a real library legitimately takes minutes to produce and
	// stream — the listener would cut the response mid-download (and the upload
	// mid-read on restore), producing a truncated dump or a failed restore with
	// no useful error. Every other long-running response in the tree clears
	// these explicitly; these two did not.
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Time{})
		_ = rc.SetReadDeadline(time.Time{})
	}

	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	if err := h.tickets.take(r.Context(), claims.UserID, r.URL.Query().Get("ticket")); err != nil {
		respond.Fail(w, r, http.StatusForbidden, "BACKUP_TICKET_REQUIRED", "error.backup.ticketRequired", nil)
		return
	}

	if h.databaseURL == "" {
		h.logger.Error("backup: DATABASE_URL not configured")
		respond.InternalError(w, r)
		return
	}
	pgDump, err := dbtools.Find("pg_dump")
	if err != nil {
		h.logger.Error("backup: pg_dump not found (looked in <exeDir>/pgsql/bin then PATH)", "err", err)
		respond.Fail(w, r, http.StatusServiceUnavailable, "PG_DUMP_UNAVAILABLE", "error.backup.pgDumpMissing", nil)
		return
	}

	// Buffer the dump to a temp file before sending so a mid-stream
	// pg_dump failure produces a real HTTP error instead of a truncated
	// download. The cost is one extra disk write per backup.
	tmp, err := os.CreateTemp("", "onscreen-backup-*.dump")
	if err != nil {
		h.logger.Error("backup: create temp failed", "err", err)
		respond.InternalError(w, r)
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	// Password goes in PGPASSWORD, not argv (visible in the process table).
	dsn, dsnEnv := dbtools.CommandDSN(h.databaseURL)
	cmd := exec.CommandContext(r.Context(), pgDump,
		"--format=custom",
		"--no-owner",
		"--no-acl",
		"--compress=5",
		dsn,
	)
	cmd.Env = dsnEnv
	var stderr strings.Builder
	cmd.Stdout = tmp
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if cerr := tmp.Close(); cerr != nil && runErr == nil {
		runErr = cerr
	}
	if runErr != nil {
		h.logger.Error("pg_dump failed",
			"err", runErr,
			"stderr", strings.TrimSpace(stderr.String()),
		)
		respond.Fail(w, r, http.StatusInternalServerError, "PG_DUMP_FAILED", "error.backup.pgDumpFailed",
			i18n.Params{"detail": h.scrubDSN(strings.TrimSpace(stderr.String()))})
		return
	}

	info, err := os.Stat(tmpPath)
	if err != nil {
		h.logger.Error("backup: stat temp failed", "err", err)
		respond.InternalError(w, r)
		return
	}

	filename := fmt.Sprintf("onscreen-backup-%s-v%d.dump",
		time.Now().UTC().Format("20060102-150405"), h.expectedVersion)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("X-OnScreen-Schema-Version", strconv.FormatInt(h.expectedVersion, 10))

	f, err := os.Open(tmpPath)
	if err != nil {
		h.logger.Error("backup: open temp failed", "err", err)
		respond.InternalError(w, r)
		return
	}
	defer f.Close()
	if _, err := io.Copy(w, f); err != nil {
		h.logger.Warn("backup: copy to client failed", "err", err)
		return
	}
	h.logger.Info("backup downloaded", "filename", filename, "bytes", info.Size(), "schema_version", h.expectedVersion)

	if h.audit != nil {
		actor := claims.UserID
		h.audit.Log(r.Context(), &actor, audit.ActionBackupDownload, filename,
			map[string]any{"bytes": info.Size(), "schema_version": h.expectedVersion}, audit.ClientIP(r))
	}
}

// restoreLimit ends a restore that hangs. A large library on a slow disk can
// take a long time over its indexes.
const restoreLimit = 6 * time.Hour

// errNoAdmin: nobody could manage the server after restoring this backup, and
// with no account at all in it, first-run setup would be open to anyone on the
// network.
var errNoAdmin = errors.New("restore: the backup has no administrator account")

// Restore handles POST /api/v1/admin/restore.
//
// Accepts a multipart form with field "file" containing a pg_dump
// custom-format archive. The upload is spooled to a temp file and read to its
// end, so a damaged one is refused before anything happens. The handler reads
// the dump's goose_db_version to detect the schema version, gates the restore
// on it (see type doc), has dbtools.Restore replace the database, and — if the
// dump was older than this binary expects — follows up with `goose up` to
// bring the schema forward.
//
// Once the file has arrived, the end of the request doesn't matter: closing the
// browser tab, or a proxy that has waited long enough, stops neither the
// restore nor its migrations.
//
// Query params:
//
//	?force=true — bypass the "dump newer than server" refusal.
//
// Any error answer means that the database is as it was, except when the
// message says otherwise. The one failure of a restore that has taken effect,
// migrations that don't run, is migrate_error in a 200; the server reports
// itself not ready until they have.
func (h *BackupHandler) Restore(w http.ResponseWriter, r *http.Request) {
	// Clear the per-request read/write deadlines. The API server sets
	// ReadTimeout 30s / WriteTimeout 60s to bound ordinary JSON handlers, but a
	// pg_dump of a real library legitimately takes minutes to produce and
	// stream — the listener would cut the response mid-download (and the upload
	// mid-read on restore), producing a truncated dump or a failed restore with
	// no useful error. Every other long-running response in the tree clears
	// these explicitly; these two did not.
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Time{})
		_ = rc.SetReadDeadline(time.Time{})
	}

	if h.databaseURL == "" {
		h.logger.Error("restore: DATABASE_URL not configured")
		respond.InternalError(w, r)
		return
	}

	// 2 GiB total upload cap — a custom-format dump of a huge library is
	// normally well under this. This route is exempt from the global 1 MB body
	// limit (which would otherwise truncate real dumps), so bound it here.
	// ParseMultipartForm's argument is the in-MEMORY limit — keep it small so a
	// large dump spills to temp files instead of buffering in RAM.
	const maxUpload = int64(2) << 30
	const maxFormMemory = int64(32) << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	if err := r.ParseMultipartForm(maxFormMemory); err != nil {
		respond.BadRequest(w, r, "invalid upload")
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }() // or the upload stays in the temp folder

	// Not before the upload is read: a browser that is still sending gets a
	// broken connection instead of the answer.
	pgRestore, err := dbtools.Find("pg_restore")
	if err != nil {
		h.logger.Error("restore: pg_restore not found (looked in <exeDir>/pgsql/bin then PATH)", "err", err)
		respond.Fail(w, r, http.StatusServiceUnavailable, "PG_RESTORE_UNAVAILABLE", "error.backup.pgRestoreMissing", nil)
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		respond.BadRequest(w, r, "missing file field")
		return
	}
	defer file.Close()

	tmp, err := os.CreateTemp("", "onscreen-restore-*.dump")
	if err != nil {
		h.logger.Error("restore: create temp failed", "err", err)
		respond.InternalError(w, r)
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := io.Copy(tmp, file); err != nil {
		_ = tmp.Close()
		h.logger.Error("restore: copy upload failed", "err", err)
		respond.InternalError(w, r)
		return
	}
	if err := tmp.Close(); err != nil {
		h.logger.Error("restore: close temp failed", "err", err)
		respond.InternalError(w, r)
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), restoreLimit)
	defer cancel()
	dumpVersion, err := extractDumpVersion(ctx, pgRestore, tmpPath)
	if err != nil {
		// No backup of OnScreen's is without its schema version.
		h.refuseArchive(w, r, hdr.Filename, err)
		return
	}

	force := r.URL.Query().Get("force") == "true"
	if dumpVersion > 0 && h.expectedVersion > 0 && dumpVersion > h.expectedVersion && !force {
		respond.Fail(w, r, http.StatusConflict, "DUMP_NEWER_THAN_SERVER", "error.backup.dumpNewer",
			i18n.Params{"dump": strconv.FormatInt(dumpVersion, 10), "server": strconv.FormatInt(h.expectedVersion, 10)})
		return
	}

	// Step-up re-authentication. Restore wipes and replaces the whole database,
	// so require the admin to re-prove their password (and TOTP, if enrolled) at
	// the moment of restore — an admin session alone (a stolen cookie, or an
	// XSS-driven request from the admin's own browser) must not be enough. The
	// password/totp_code fields ride the same multipart form as the upload.
	//
	// This runs AFTER the version check, on purpose: TOTP codes are single-use,
	// so verifying first spent the code on an attempt that then 409'd, and the
	// UI's "Restore anyway" retry (same form, same code) failed as a replay.
	// Looking at the uploaded dump before step-up exposes nothing an admin
	// session could not already read. And it runs BEFORE the file is read to its
	// end: a large one takes longer than a code is valid.
	if h.reauth != nil {
		claims := middleware.ClaimsFromContext(ctx)
		if claims == nil {
			respond.Unauthorized(w, r)
			return
		}
		switch err := h.reauth.VerifyReauth(ctx, claims.UserID, r.FormValue("password"), r.FormValue("totp_code")); {
		case err == nil:
			// Verified — proceed.
		case errors.Is(err, ErrReauthNoLocalPassword):
			// Federated (OIDC/SAML/LDAP) admin: there is no local password to
			// step up with, so requiring one would lock them out of restore
			// entirely. The admin check and the CSRF guard still gate this
			// endpoint — the same protection these accounts had before step-up
			// existed — so proceed, but record it.
			if h.logger != nil {
				h.logger.WarnContext(r.Context(), "restore: step-up skipped for federated admin (no local password)",
					"user_id", claims.UserID)
			}
		default:
			if h.logger != nil {
				h.logger.WarnContext(r.Context(), "restore: step-up reauth failed", "user_id", claims.UserID)
			}
			// Audited like a denied worker-credentials reveal: a refused
			// step-up on the most destructive admin action is what a hijacked
			// admin session guessing the password looks like.
			if h.audit != nil {
				actor := claims.UserID
				h.audit.Log(r.Context(), &actor, auditActionBackupRestoreDenied, hdr.Filename, nil, audit.ClientIP(r))
			}
			respond.Fail(w, r, http.StatusForbidden, "REAUTH_FAILED", "error.reauth.incorrectParens", nil)
			return
		}
	}

	if err := dbtools.CheckArchive(ctx, pgRestore, tmpPath); err != nil {
		h.refuseArchive(w, r, hdr.Filename, err)
		return
	}

	claims := middleware.ClaimsFromContext(ctx)
	var actor uuid.UUID
	if claims != nil {
		actor = claims.UserID
	}
	h.logger.Info("restore: replacing the database", "filename", hdr.Filename, "size", hdr.Size,
		"dump_version", dumpVersion, "server_version", h.expectedVersion)
	var actorRestored, migrated bool
	var migrateErr error
	err = dbtools.Restore(ctx, h.databaseURL, pgRestore, tmpPath, func(ctx context.Context, tx pgx.Tx) error {
		var admins bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM public.users WHERE is_admin),
			EXISTS (SELECT 1 FROM public.users WHERE id = $1)`, actor).Scan(&admins, &actorRestored); err != nil {
			return err
		}
		if !admins {
			return errNoAdmin
		}
		return nil
	}, func(ctx context.Context) {
		// If the dump was older than what this binary expects, bring the schema
		// forward so the running server doesn't immediately 500 on missing
		// columns.
		if dumpVersion >= h.expectedVersion || h.migFS == nil {
			return
		}
		if migrateErr = runGooseUp(ctx, h.databaseURL, h.migFS); migrateErr != nil {
			h.logger.Error("restore: goose up after restore failed",
				"err", migrateErr, "from_version", dumpVersion, "to_version", h.expectedVersion)
			return
		}
		migrated = true
		h.logger.Info("restore: schema migrated forward",
			"from_version", dumpVersion, "to_version", h.expectedVersion)
	})
	if err != nil {
		h.restoreFailed(w, r, hdr.Filename, err)
		return
	}

	h.logger.Info("restore complete",
		"filename", hdr.Filename,
		"size", hdr.Size,
		"dump_version", dumpVersion,
		"server_version", h.expectedVersion,
		"migrated", migrated,
	)

	if h.audit != nil && claims != nil {
		by := &actor
		if !actorRestored {
			by = nil // the entry can't refer to an account the backup doesn't have
		}
		h.audit.Log(ctx, by, audit.ActionBackupRestore, hdr.Filename,
			map[string]any{
				"username":       claims.Username,
				"size":           hdr.Size,
				"dump_version":   dumpVersion,
				"server_version": h.expectedVersion,
				"migrated":       migrated,
				"forced":         force,
			},
			audit.ClientIP(r))
	}

	respond.Success(w, r, map[string]any{
		"filename":       hdr.Filename,
		"size":           hdr.Size,
		"dump_version":   dumpVersion,
		"server_version": h.expectedVersion,
		"migrated":       migrated,
		"migrate_error":  h.scrubDSN(errString(migrateErr)),
		"forced":         force,
	})
}

// refuseArchive answers for a file that is no usable backup.
func (h *BackupHandler) refuseArchive(w http.ResponseWriter, r *http.Request, filename string, err error) {
	h.logger.Warn("restore: refused the file", "filename", filename, "err", err)
	key := "error.backup.unreadable"
	if strings.Contains(err.Error(), "unsupported version") {
		key = "error.backup.newerTools" // the file is fine, but its format is newer than this pg_restore
	}
	respond.Fail(w, r, http.StatusUnprocessableEntity, "BACKUP_UNREADABLE", key, i18n.Params{"detail": err.Error()})
}

// restoreFailed answers for a restore that didn't take effect.
func (h *BackupHandler) restoreFailed(w http.ResponseWriter, r *http.Request, filename string, err error) {
	h.logger.Error("restore failed", "filename", filename, "err", err)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, errNoAdmin):
		respond.Fail(w, r, http.StatusUnprocessableEntity, "BACKUP_NO_ADMIN", "error.backup.noAdmin", nil)
	case errors.Is(err, dbtools.ErrRestoreRunning):
		respond.Fail(w, r, http.StatusConflict, "RESTORE_RUNNING", "error.backup.restoreRunning", nil)
	case errors.Is(err, dbtools.ErrTablesBusy):
		respond.Fail(w, r, http.StatusServiceUnavailable, "DATABASE_BUSY", "error.backup.tablesBusy", nil)
	case errors.Is(err, dbtools.ErrCommitUnknown):
		respond.Fail(w, r, http.StatusInternalServerError, "RESTORE_UNKNOWN", "error.backup.commitUnknown", nil)
	case errors.As(err, &pgErr):
		respond.Fail(w, r, http.StatusInternalServerError, "RESTORE_FAILED", "error.backup.restoreFailed",
			i18n.Params{"detail": strings.TrimSpace(strings.Join([]string{pgErr.Message + ".", pgErr.Detail, pgErr.Hint}, " "))})
	default: // may name the database's host and user
		respond.Fail(w, r, http.StatusInternalServerError, "RESTORE_FAILED", "error.backup.restoreFailedLog", nil)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// scrubDSN replaces every occurrence of the DATABASE_URL with a placeholder.
// pg_dump and goose echo the connection string in error messages, and we
// stream those back to the admin client over JSON. The admin can already
// read the env var, but rendering the password into the browser response
// (and from there into client logs / error trackers / screenshots) is an
// avoidable disclosure.
func (h *BackupHandler) scrubDSN(s string) string {
	if h.databaseURL == "" {
		return s
	}
	s = strings.ReplaceAll(s, h.databaseURL, "<DATABASE_URL>")
	// The tools are now given the password-less DSN; scrub that form too so
	// host/user/database names don't leak into returned output either.
	if clean, _ := dbtools.CommandDSN(h.databaseURL); clean != h.databaseURL {
		s = strings.ReplaceAll(s, clean, "<DATABASE_URL>")
	}
	return s
}

// extractDumpVersion runs pg_restore in data-only mode against the archive
// to dump just the goose_db_version table as SQL, then parses out the
// highest applied version_id. Returns 0 with an error if the table is
// missing or no rows are present. pgRestore is the absolute path to the
// binary (resolved via dbtools.Find) so this works on Windows installs
// where the bundled tools aren't on PATH.
func extractDumpVersion(ctx context.Context, pgRestore, archivePath string) (int64, error) {
	cmd := exec.CommandContext(ctx, pgRestore,
		"--data-only",
		"--table=goose_db_version",
		"--file=-",
		archivePath,
	)
	cmd.Env = append(os.Environ(), "LC_ALL=C") // refuseArchive reads its messages
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return 0, fmt.Errorf("pg_restore --data-only goose_db_version: %w (stderr: %s)",
			err, strings.TrimSpace(stderr.String()))
	}
	return parseGooseVersion(stdout.Bytes())
}

// parseGooseVersion finds the COPY block for goose_db_version in the
// pg_restore --data-only output and returns the highest version_id where
// is_applied is true. Format reference (column order is fixed by goose):
//
//	COPY public.goose_db_version (id, version_id, is_applied, tstamp) FROM stdin;
//	1	0	t	2026-01-01 00:00:00
//	2	1	t	2026-01-01 00:00:01
//	\.
func parseGooseVersion(out []byte) (int64, error) {
	scanner := bufio.NewScanner(bytes.NewReader(out))
	// goose_db_version rows are short; the default 64KiB buffer is plenty.
	inCopy := false
	var max int64
	var rows int
	for scanner.Scan() {
		line := scanner.Text()
		if !inCopy {
			if strings.HasPrefix(line, "COPY public.goose_db_version") ||
				strings.HasPrefix(line, "COPY goose_db_version") {
				inCopy = true
			}
			continue
		}
		if line == `\.` {
			break
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 3 {
			continue
		}
		// fields[1] = version_id, fields[2] = is_applied (t/f)
		if fields[2] != "t" {
			continue
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		rows++
		if v > max {
			max = v
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	if !inCopy {
		return 0, errors.New("goose_db_version COPY block not found in dump")
	}
	if rows == 0 {
		return 0, errors.New("goose_db_version present but no applied rows")
	}
	return max, nil
}

// runGooseUp opens a one-shot stdlib connection and runs goose up against
// the embedded migrations. We can't use the existing pgxpool because this
// runs after a restore has replaced every table, which may have invalidated
// the pool's prepared statements; a fresh connection is the safe choice. The
// DSN loses its pool_* sizing first: through database/sql it would reach
// Postgres as unknown startup parameters and fail the connection.
func runGooseUp(ctx context.Context, dsn string, migFS fs.FS) error {
	db, err := goose.OpenDBWithDriver("pgx", dbtools.StripPoolParams(dsn))
	if err != nil {
		return fmt.Errorf("open db for migrate: %w", err)
	}
	defer db.Close()

	goose.SetBaseFS(migFS)
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set dialect: %w", err)
	}
	// The server is in use again by now, and a migration may lock its tables in
	// another order than a request. PostgreSQL then ends one of the two, and a
	// migration that is ended is undone and can start again.
	for try := 1; ; try++ {
		err := goose.UpContext(ctx, db, ".")
		if err == nil {
			return nil
		}
		var pgErr *pgconn.PgError
		if try == 5 || !errors.As(err, &pgErr) || pgErr.Code != "40P01" {
			return fmt.Errorf("goose up: %w", err)
		}
	}
}
