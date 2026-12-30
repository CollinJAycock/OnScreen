package v1

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
)

type refuseReauth struct{}

func (refuseReauth) VerifyReauth(context.Context, uuid.UUID, string, string) error {
	return errors.New("invalid password")
}

// A refused password answers 403 like every other step-up. This one said 401,
// which the web app takes for an expired session: it renewed the session and
// asked again, so each wrong password or code counted twice.
func TestWorkerCredentials_RefusedStepUpIsNo401(t *testing.T) {
	h := NewSettingsHandler(&mockSettingsService{}, slog.Default())
	h.SetWorkerCredentials(refuseReauth{}, "", "", "")
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"password":"x"}`))
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uuid.New(), IsAdmin: true}))
	rec := httptest.NewRecorder()
	h.WorkerCredentials(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"REAUTH_FAILED"`) {
		t.Errorf("got %d %s, want 403 REAUTH_FAILED", rec.Code, rec.Body)
	}
}

func TestRewriteHostToLAN(t *testing.T) {
	const lan = "10.0.0.5"
	cases := []struct {
		name, in, want string
	}{
		{
			"database_url localhost",
			"postgres://postgres:s3cret@localhost:5432/onscreen?sslmode=disable",
			"postgres://postgres:s3cret@10.0.0.5:5432/onscreen?sslmode=disable",
		},
		{
			"database_url 127.0.0.1",
			"postgres://postgres:s3cret@127.0.0.1:5432/onscreen?sslmode=disable",
			"postgres://postgres:s3cret@10.0.0.5:5432/onscreen?sslmode=disable",
		},
		{
			"valkey_url localhost",
			"redis://localhost:6379",
			"redis://10.0.0.5:6379",
		},
		{
			"valkey_url 127.0.0.1",
			"redis://127.0.0.1:6379",
			"redis://10.0.0.5:6379",
		},
		{
			"already a remote host is untouched",
			"postgres://postgres:s3cret@db.lan:5432/onscreen",
			"postgres://postgres:s3cret@db.lan:5432/onscreen",
		},
	}
	for _, c := range cases {
		if got := rewriteHostToLAN(c.in, lan); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}

	// No LAN IP detected → leave the DSN as-is (UI shows the placeholder host).
	const ph = "postgres://postgres:s3cret@localhost:5432/onscreen"
	if got := rewriteHostToLAN(ph, ""); got != ph {
		t.Errorf("empty lan should be a no-op, got %q", got)
	}
}
