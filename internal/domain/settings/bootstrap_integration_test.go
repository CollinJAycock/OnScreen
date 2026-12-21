//go:build integration

package settings

import (
	"context"
	"log/slog"
	"testing"

	"github.com/onscreen/onscreen/internal/testdb"
)

// TestBootstrapLoads_PoolParamsInDSN_Integration: the server and workers read
// the general and tracing config at boot on DATABASE_URL, which may carry the
// pools' pool_* sizing (docs/deployment.md). Sent as startup parameters
// those made PostgreSQL refuse the one-shot connection, and the loaders
// quietly fell back to the defaults: base URL, log level, CORS origins and
// tracing all lost.
func TestBootstrapLoads_PoolParamsInDSN_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()
	svc := New(pool, slog.Default())
	if err := svc.SetGeneral(ctx, GeneralConfig{BaseURL: "https://media.example", LogLevel: "debug"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetOTel(ctx, OTelConfig{Enabled: true, Endpoint: "http://otel.example:4318", SampleRatio: 0.5}); err != nil {
		t.Fatal(err)
	}

	for _, d := range []string{dsn, dsn + "&pool_max_conns=4&pool_min_conns=1&pool_max_conn_lifetime=1h"} {
		if got := LoadGeneralConfig(ctx, d); got.BaseURL != "https://media.example" || got.LogLevel != "debug" {
			t.Errorf("LoadGeneralConfig(%s) = %+v, want the stored config", d, got)
		}
		if got := LoadOTelConfig(ctx, d); !got.Enabled || got.Endpoint != "http://otel.example:4318" {
			t.Errorf("LoadOTelConfig(%s) = %+v, want the stored config", d, got)
		}
	}
}
