package db

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

type fakeRoleRow struct {
	super bool
	err   error
}

func (r fakeRoleRow) Scan(dest ...any) error {
	if r.err == nil {
		*dest[0].(*bool) = r.super
	}
	return r.err
}

func (r fakeRoleRow) QueryRow(context.Context, string, ...any) pgx.Row { return r }

func TestWarnIfSuperuser(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  fakeRoleRow
		want bool
	}{
		{"superuser", fakeRoleRow{super: true}, true},
		{"ordinary role", fakeRoleRow{}, false},
		{"check failed", fakeRoleRow{super: true, err: errors.New("boom")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			WarnIfSuperuser(context.Background(), tc.row, slog.New(slog.NewTextHandler(&buf, nil)))
			if got := strings.Contains(buf.String(), "level=WARN"); got != tc.want {
				t.Errorf("warned = %v, want %v (log: %s)", got, tc.want, buf.String())
			}
		})
	}
}
