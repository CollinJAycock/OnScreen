package v1

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
)

type denyReauth struct{}

func (denyReauth) VerifyReauth(context.Context, uuid.UUID, string, string) error {
	return errors.New("bad password")
}

type auditCapture struct{ ch chan gen.InsertAuditLogParams }

func (a *auditCapture) InsertAuditLog(_ context.Context, p gen.InsertAuditLogParams) error {
	a.ch <- p
	return nil
}

// fakePGRestoreOnPath puts a pg_restore first on PATH that finds the same
// little in every file, so Restore accepts the upload and reaches the step-up
// check without real Postgres tools. It writes down how it was called in the
// file whose path it returns.
func fakePGRestoreOnPath(t *testing.T) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls.txt")
	const rows = "1\t1\tt\t2026-01-01 00:00:00"
	name, body := "pg_restore", "#!/bin/sh\necho \"$@\" >> '"+calls+"'\ncat <<'END'\nCOPY public.goose_db_version (id, version_id, is_applied, tstamp) FROM stdin;\n"+rows+"\n\\.\nEND\n"
	if runtime.GOOS == "windows" {
		name, body = "pg_restore.bat", "@echo %* >> \""+calls+"\"\r\n@echo COPY public.goose_db_version (id, version_id, is_applied, tstamp) FROM stdin;\r\n@echo "+rows+"\r\n@echo \\.\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

type reauthFunc func() error

func (f reauthFunc) VerifyReauth(context.Context, uuid.UUID, string, string) error { return f() }

// A two-factor code is good for a minute at most, and reading a large backup to
// its end takes longer than that on a small server. The code has to be checked
// before, or such a backup can't be restored with one.
func TestBackupRestore_CodeCheckedBeforeTheLongRead(t *testing.T) {
	calls := fakePGRestoreOnPath(t)
	asked := false
	h := NewBackupHandler("postgres://unused", 0, nil, slog.Default()).WithReauth(reauthFunc(func() error {
		asked = true
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Errorf("the schema version wasn't looked at first: %v", err)
		}
		if strings.Contains(string(b), "--section") {
			t.Errorf("the file was read to its end before the code was checked:\n%s", b)
		}
		return errors.New("bad code")
	}))

	body, contentType := buildRestoreForm(t, "big.dump")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/restore", body)
	req.Header.Set("Content-Type", contentType)
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uuid.New(), IsAdmin: true}))
	rec := httptest.NewRecorder()
	h.Restore(rec, req)

	if !asked || rec.Code != http.StatusForbidden {
		t.Fatalf("asked for the code: %v, status %d, want 403; body=%s", asked, rec.Code, rec.Body.String())
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "--section") {
		t.Errorf("a file whose sender didn't pass the check was read to its end:\n%s", b)
	}
}

func buildRestoreForm(t *testing.T, filename string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("not a real dump"))
	_ = mw.WriteField("password", "wrong")
	_ = mw.Close()
	return &buf, mw.FormDataContentType()
}

// A restore refused at step-up must leave an audit record (like a denied
// worker-credentials reveal), not just a WARN line.
func TestBackupRestore_ReauthFailureIsAudited(t *testing.T) {
	fakePGRestoreOnPath(t)
	capture := &auditCapture{ch: make(chan gen.InsertAuditLogParams, 1)}
	h := NewBackupHandler("postgres://unused", 0, nil, slog.Default()).
		WithReauth(denyReauth{}).
		WithAudit(audit.New(capture, slog.Default()))

	body, contentType := buildRestoreForm(t, "evil.dump")
	uid := uuid.New()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/restore", body)
	req.Header.Set("Content-Type", contentType)
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uid, IsAdmin: true}))
	rec := httptest.NewRecorder()
	h.Restore(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status: got %d, want 403; body=%s", rec.Code, rec.Body.String())
	}
	select {
	case p := <-capture.ch:
		if p.Action != auditActionBackupRestoreDenied {
			t.Errorf("audit action: got %q, want %q", p.Action, auditActionBackupRestoreDenied)
		}
		if !p.UserID.Valid || uuid.UUID(p.UserID.Bytes) != uid {
			t.Errorf("audit actor: got %v, want %s", p.UserID, uid)
		}
		if p.Target == nil || *p.Target != "evil.dump" {
			t.Errorf("audit target: got %v, want evil.dump", p.Target)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no audit entry written for the refused restore")
	}
}
