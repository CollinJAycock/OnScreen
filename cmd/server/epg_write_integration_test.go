//go:build integration

// EPG refresh writes against a real Postgres: a refresh's programmes go in
// one transaction in pgx batches, an unchanged programme is not rewritten,
// and a failing row either aborts the whole refresh (XMLTV) or is skipped
// on its own (Schedules Direct).
//
// Run with: go test -tags "dev integration" -run Integration ./cmd/server/...
package main

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/livetv"
	"github.com/onscreen/onscreen/internal/testdb"
)

func seedEPGTestChannel(t *testing.T, q *gen.Queries) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	tuner, err := q.CreateTunerDevice(ctx, gen.CreateTunerDeviceParams{
		Type: "m3u", Name: "epg-" + uuid.New().String()[:6], Config: []byte(`{}`), TuneCount: 1,
	})
	if err != nil {
		t.Fatalf("CreateTunerDevice: %v", err)
	}
	ch, err := q.UpsertChannel(ctx, gen.UpsertChannelParams{TunerID: tuner.ID, Number: "1", Name: "EPG"})
	if err != nil {
		t.Fatalf("UpsertChannel: %v", err)
	}
	return ch.ID
}

func epgXmins(t *testing.T, pool *pgxpool.Pool, ch uuid.UUID) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT source_program_id, xmin::text FROM epg_programs WHERE channel_id = $1`, ch)
	if err != nil {
		t.Fatalf("read xmin: %v", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, x string
		if err := rows.Scan(&id, &x); err != nil {
			t.Fatal(err)
		}
		out[id] = x
	}
	return out
}

func TestEPGWrite_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	a := newLiveTVAdapter(q, pool)
	ch := seedEPGTestChannel(t, q)

	base := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
	// More rows than one batch chunk, so the chunking is exercised.
	n := epgWriteChunk*2 + 7
	ps := make([]livetv.UpsertEPGProgramParams, n)
	for i := range ps {
		desc := fmt.Sprintf("desc %d", i)
		ps[i] = livetv.UpsertEPGProgramParams{
			ChannelID: ch, SourceProgramID: fmt.Sprintf("p%04d", i),
			Title: "Show", Description: &desc, Category: []string{"News"},
			StartsAt: base.Add(time.Duration(i) * 30 * time.Minute),
			EndsAt:   base.Add(time.Duration(i+1) * 30 * time.Minute),
		}
	}
	written, err := a.UpsertEPGPrograms(ctx, ps, nil)
	if err != nil || written != n {
		t.Fatalf("UpsertEPGPrograms = %d, %v; want %d, nil", written, err, n)
	}
	before := epgXmins(t, pool, ch)
	if len(before) != n {
		t.Fatalf("rows = %d, want %d", len(before), n)
	}

	t.Run("unchanged rows are not rewritten", func(t *testing.T) {
		changed := fmt.Sprintf("changed %d", 3)
		ps[3].Description = &changed
		ps[5].Category = []string{"News", "Sports"}
		if _, err := a.UpsertEPGPrograms(ctx, ps, nil); err != nil {
			t.Fatalf("re-upsert: %v", err)
		}
		after := epgXmins(t, pool, ch)
		for id, x := range before {
			want := id == "p0003" || id == "p0005"
			if got := after[id] != x; got != want {
				t.Errorf("row %s rewritten=%v, want %v", id, got, want)
			}
		}
		var desc string
		if err := pool.QueryRow(ctx, `SELECT description FROM epg_programs WHERE channel_id=$1 AND source_program_id='p0003'`, ch).Scan(&desc); err != nil || desc != changed {
			t.Errorf("changed description = %q, %v; want %q", desc, err, changed)
		}
	})

	t.Run("strict mode rolls the whole refresh back on a failing row", func(t *testing.T) {
		bad := []livetv.UpsertEPGProgramParams{
			{ChannelID: ch, SourceProgramID: "strict-ok", Title: "ok", StartsAt: base, EndsAt: base.Add(time.Hour)},
			// Unknown channel: FK violation.
			{ChannelID: uuid.New(), SourceProgramID: "strict-bad", Title: "bad", StartsAt: base, EndsAt: base.Add(time.Hour)},
		}
		if _, err := a.UpsertEPGPrograms(ctx, bad, nil); err == nil {
			t.Fatal("want an error for the failing row")
		}
		var c int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM epg_programs WHERE source_program_id = 'strict-ok'`).Scan(&c)
		if c != 0 {
			t.Error("rows before the failure were committed; want the refresh rolled back")
		}
	})

	t.Run("lenient mode skips only the failing row", func(t *testing.T) {
		mk := func(id string, chID uuid.UUID) livetv.UpsertEPGProgramParams {
			return livetv.UpsertEPGProgramParams{ChannelID: chID, SourceProgramID: id, Title: id, StartsAt: base, EndsAt: base.Add(time.Hour)}
		}
		batch := []livetv.UpsertEPGProgramParams{mk("len-a", ch), mk("len-bad", uuid.New()), mk("len-b", ch)}
		var failed []string
		written, err := a.UpsertEPGPrograms(ctx, batch, func(p livetv.UpsertEPGProgramParams, _ error) {
			failed = append(failed, p.SourceProgramID)
		})
		if err != nil || written != 2 {
			t.Fatalf("lenient = %d, %v; want 2, nil", written, err)
		}
		if len(failed) != 1 || failed[0] != "len-bad" {
			t.Errorf("failed rows = %v, want [len-bad]", failed)
		}
		var c int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM epg_programs WHERE source_program_id IN ('len-a','len-b')`).Scan(&c)
		if c != 2 {
			t.Errorf("good rows written = %d, want 2", c)
		}
	})
}
