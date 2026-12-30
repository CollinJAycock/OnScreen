package v1

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/onscreen/onscreen/internal/dbtools"
)

// parseGooseVersion is a small text parser; exercise its happy path,
// the alternate (unschema-prefixed) COPY header, mixed applied/unapplied
// rows, and the "no data" failure modes.

func TestParseGooseVersion_HappyPath(t *testing.T) {
	in := `--
-- PostgreSQL database dump
--

COPY public.goose_db_version (id, version_id, is_applied, tstamp) FROM stdin;
1	0	t	2026-01-01 00:00:00
2	1	t	2026-01-01 00:00:01
3	2	t	2026-01-01 00:00:02
4	5	t	2026-01-01 00:00:03
\.

--
-- end
--
`
	got, err := parseGooseVersion([]byte(in))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 5 {
		t.Errorf("got version %d, want 5", got)
	}
}

func TestParseGooseVersion_UnschemaPrefixed(t *testing.T) {
	in := `COPY goose_db_version (id, version_id, is_applied, tstamp) FROM stdin;
1	40	t	2026-04-22 00:00:00
\.
`
	got, err := parseGooseVersion([]byte(in))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != 40 {
		t.Errorf("got version %d, want 40", got)
	}
}

func TestParseGooseVersion_IgnoresUnapplied(t *testing.T) {
	// goose records rollbacks by writing an is_applied=f row; only the
	// most recent applied row counts as the "current" version.
	in := `COPY public.goose_db_version (id, version_id, is_applied, tstamp) FROM stdin;
1	10	t	2026-01-01 00:00:00
2	11	t	2026-01-02 00:00:00
3	11	f	2026-01-03 00:00:00
\.
`
	got, err := parseGooseVersion([]byte(in))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The rollback row is is_applied=f and is skipped, so 11 still
	// counts as the highest applied (the prior is_applied=t row).
	if got != 11 {
		t.Errorf("got version %d, want 11 (rollback row should be ignored)", got)
	}
}

func TestParseGooseVersion_NoTable(t *testing.T) {
	in := `--
-- nothing to see here, no goose_db_version COPY block
--
COPY public.something_else (id) FROM stdin;
1
\.
`
	_, err := parseGooseVersion([]byte(in))
	if err == nil {
		t.Fatal("expected error when goose_db_version block missing")
	}
	if !strings.Contains(err.Error(), "goose_db_version") {
		t.Errorf("error should mention goose_db_version, got: %v", err)
	}
}

func TestParseGooseVersion_TableEmpty(t *testing.T) {
	in := `COPY public.goose_db_version (id, version_id, is_applied, tstamp) FROM stdin;
\.
`
	_, err := parseGooseVersion([]byte(in))
	if err == nil {
		t.Fatal("expected error when table empty")
	}
	if !strings.Contains(err.Error(), "no applied rows") {
		t.Errorf("error should mention 'no applied rows', got: %v", err)
	}
}

// Every way a restore can fail has its own code (docs/api/ERROR_CODES.md), and
// "Nothing was changed" is only said where that is certain.
func TestRestoreFailed(t *testing.T) {
	h := NewBackupHandler("", 0, nil, slog.Default())
	refused := &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}
	for _, c := range []struct {
		err       error
		status    int
		code      string
		unchanged bool
	}{
		{errNoAdmin, http.StatusUnprocessableEntity, "BACKUP_NO_ADMIN", true},
		{dbtools.ErrRestoreRunning, http.StatusConflict, "RESTORE_RUNNING", false},
		{fmt.Errorf("%w: %w", dbtools.ErrTablesBusy, refused), http.StatusServiceUnavailable, "DATABASE_BUSY", true},
		{fmt.Errorf("%w: %w", dbtools.ErrCommitUnknown, refused), http.StatusInternalServerError, "RESTORE_UNKNOWN", false},
		{fmt.Errorf("restore: %w", refused), http.StatusInternalServerError, "RESTORE_FAILED", true},
		{errors.New("dial tcp: lookup db.example.org"), http.StatusInternalServerError, "RESTORE_FAILED", true},
	} {
		rec := httptest.NewRecorder()
		h.restoreFailed(rec, httptest.NewRequest(http.MethodPost, "/", nil), "x.dump", c.err)
		body := rec.Body.String()
		if rec.Code != c.status || !strings.Contains(body, c.code) || strings.Contains(body, "Nothing was changed") != c.unchanged {
			t.Errorf("%v: %d %s", c.err, rec.Code, body)
		}
		if strings.Contains(body, "example.org") {
			t.Errorf("names the database's host: %s", body)
		}
	}
}
