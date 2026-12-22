package v1

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/valkey"
)

type allowReauth struct{ err error }

func (a allowReauth) VerifyReauth(context.Context, uuid.UUID, string, string) error { return a.err }

func backupReq(method, target, body string, uid uuid.UUID) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	return req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uid, IsAdmin: true}))
}

// mintTicket runs the step-up endpoint and returns the ticket it hands out.
func mintTicket(t *testing.T, h *BackupHandler, uid uuid.UUID) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.DownloadTicket(rec, backupReq(http.MethodPost, "/api/v1/admin/backup/ticket", `{"password":"pw"}`, uid))
	if rec.Code != http.StatusOK {
		t.Fatalf("ticket: status %d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Ticket    string    `json:"ticket"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Data.Ticket == "" {
		t.Fatalf("ticket response %s: %v", rec.Body.String(), err)
	}
	return resp.Data.Ticket
}

func download(h *BackupHandler, uid uuid.UUID, ticket string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.Download(rec, backupReq(http.MethodGet, "/api/v1/admin/backup?ticket="+url.QueryEscape(ticket), "", uid))
	return rec
}

// passedGate: the download got past the ticket check. pg_dump is kept off
// PATH, so a request that passed answers 503 PG_DUMP_UNAVAILABLE; one that
// didn't answers 403 BACKUP_TICKET_REQUIRED before pg_dump is looked for.
func passedGate(t *testing.T, rec *httptest.ResponseRecorder) bool {
	t.Helper()
	switch {
	case rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "BACKUP_TICKET_REQUIRED"):
		return false
	case rec.Code == http.StatusServiceUnavailable && strings.Contains(rec.Body.String(), "PG_DUMP_UNAVAILABLE"):
		return true
	}
	t.Fatalf("unexpected download answer %d: %s", rec.Code, rec.Body.String())
	return false
}

// A full database dump (every password hash, every encrypted secret) needs a
// step-up like restore does: a stolen admin cookie or bearer, or an XSS fetch
// in an admin tab, used to pull it with one GET. The GET now needs a one-time
// ticket that only the password step-up mints.
func TestBackupDownload_RequiresStepUpTicket(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no pg_dump: see passedGate
	admin, other := uuid.New(), uuid.New()
	h := NewBackupHandler("postgres://unused", 1, nil, slog.Default()).WithReauth(allowReauth{})

	if passedGate(t, download(h, admin, "")) {
		t.Fatal("a download with no ticket got past the gate")
	}
	if passedGate(t, download(h, admin, "made-up")) {
		t.Fatal("an unknown ticket got past the gate")
	}

	ticket := mintTicket(t, h, admin)
	if !passedGate(t, download(h, admin, ticket)) {
		t.Fatal("a fresh ticket was refused")
	}
	if passedGate(t, download(h, admin, ticket)) {
		t.Fatal("a ticket was honoured twice")
	}

	// Bound to the admin who earned it.
	ticket = mintTicket(t, h, admin)
	if passedGate(t, download(h, other, ticket)) {
		t.Fatal("another admin's ticket was honoured")
	}

	// Short-lived.
	ticket = mintTicket(t, h, admin)
	h.tickets.now = func() time.Time { return time.Now().Add(backupTicketTTL + time.Second) }
	if passedGate(t, download(h, admin, ticket)) {
		t.Fatal("an expired ticket was honoured")
	}
}

// A wrong password mints nothing and is audited; a federated admin (no local
// password to re-prove) gets a ticket, as with restore.
func TestBackupDownloadTicket_StepUp(t *testing.T) {
	capture := &auditCapture{ch: make(chan gen.InsertAuditLogParams, 1)}
	uid := uuid.New()
	h := NewBackupHandler("postgres://unused", 1, nil, slog.Default()).
		WithReauth(denyReauth{}).
		WithAudit(audit.New(capture, slog.Default()))
	rec := httptest.NewRecorder()
	h.DownloadTicket(rec, backupReq(http.MethodPost, "/api/v1/admin/backup/ticket", `{"password":"guess"}`, uid))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "REAUTH_FAILED") {
		t.Fatalf("status %d body=%s, want 403 REAUTH_FAILED", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ticket\"") {
		t.Errorf("a refused step-up returned a ticket: %s", rec.Body.String())
	}
	select {
	case p := <-capture.ch:
		if p.Action != auditActionBackupDownloadDenied {
			t.Errorf("audit action %q, want %q", p.Action, auditActionBackupDownloadDenied)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no audit entry for the refused step-up")
	}

	fed := NewBackupHandler("postgres://unused", 1, nil, slog.Default()).WithReauth(allowReauth{err: ErrReauthNoLocalPassword})
	if mintTicket(t, fed, uid) == "" {
		t.Fatal("federated admin got no ticket")
	}

	// No verifier wired: fail closed.
	bare := NewBackupHandler("postgres://unused", 1, nil, slog.Default())
	rec = httptest.NewRecorder()
	bare.DownloadTicket(rec, backupReq(http.MethodPost, "/api/v1/admin/backup/ticket", `{}`, uid))
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("no verifier: status %d, want 501", rec.Code)
	}
}

// With Valkey wired, the step-up and the download can land on different
// instances, and only one of them can spend a ticket.
func TestBackupTickets_SharedThroughValkey(t *testing.T) {
	mr := miniredis.RunT(t)
	vc, err := valkey.New(context.Background(), "redis://"+mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = vc.Close() })
	ctx := context.Background()
	a, b := newBackupTickets(vc, slog.Default()), newBackupTickets(vc, slog.Default())
	uid := uuid.New()

	ticket, _, err := a.mint(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range mr.Keys() {
		if strings.Contains(k, ticket) {
			t.Errorf("valkey key %q carries the ticket itself", k)
		}
	}
	if err := b.take(ctx, uid, ticket); err != nil {
		t.Fatalf("instance B refused instance A's ticket: %v", err)
	}
	if err := a.take(ctx, uid, ticket); err == nil {
		t.Fatal("instance A honoured a ticket B already spent")
	}
}
