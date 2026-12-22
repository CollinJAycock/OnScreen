//go:build integration

// The DVR matcher runs every minute. These tests pin the two queries it
// leans on so a large guide doesn't turn each run into a full rewrite:
// UpsertRecording must leave an unchanged recording alone, and
// ListEPGProgramsForMatch must read only the programmes the enabled rules
// can match.
//
// Run with: go test -tags "dev integration" -run Integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

// TestDVR_Integration_UpsertRecordingSkipsUnchangedRow — re-running the
// matcher with the same values must not rewrite the recording (no new row
// version, updated_at kept), and must report that nothing was written.
func TestDVR_Integration_UpsertRecordingSkipsUnchangedRow(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	user := seedUser(ctx, t, q, "dvr-noop-"+uuid.New().String()[:8])
	chID := seedTunerChannel(t, q, "dvr-noop-tuner-"+uuid.New().String()[:6])
	starts := time.Now().Add(time.Hour).Truncate(time.Second)
	ends := starts.Add(time.Hour)
	progID := seedEPGProgram(t, pool, chID, "EP-noop-"+uuid.New().String()[:6], starts, ends)

	sub := "Pilot"
	params := gen.UpsertRecordingParams{
		UserID: user, ChannelID: chID,
		ProgramID: pgtype.UUID{Bytes: progID, Valid: true},
		Title:     "Show", Subtitle: &sub,
		StartsAt: pgtype.Timestamptz{Time: starts, Valid: true},
		EndsAt:   pgtype.Timestamptz{Time: ends, Valid: true},
	}
	r1, err := q.UpsertRecording(ctx, params)
	if err != nil {
		t.Fatalf("UpsertRecording (first): %v", err)
	}
	var xmin1 string
	if err := pool.QueryRow(ctx, `SELECT xmin::text FROM recordings WHERE id = $1`, r1.ID).Scan(&xmin1); err != nil {
		t.Fatalf("read xmin: %v", err)
	}

	// Identical values: no write, so no row comes back.
	if _, err := q.UpsertRecording(ctx, params); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("UpsertRecording (unchanged) err = %v, want pgx.ErrNoRows (no rewrite)", err)
	}
	var xmin2 string
	if err := pool.QueryRow(ctx, `SELECT xmin::text FROM recordings WHERE id = $1`, r1.ID).Scan(&xmin2); err != nil {
		t.Fatalf("read xmin: %v", err)
	}
	if xmin1 != xmin2 {
		t.Errorf("unchanged re-upsert rewrote the row (xmin %s -> %s)", xmin1, xmin2)
	}
	got, err := q.GetRecording(ctx, r1.ID)
	if err != nil {
		t.Fatalf("GetRecording: %v", err)
	}
	if !got.UpdatedAt.Time.Equal(r1.UpdatedAt.Time) {
		t.Errorf("updated_at bumped by an unchanged re-upsert: %v -> %v", r1.UpdatedAt.Time, got.UpdatedAt.Time)
	}

	// A real change (the guide moved the airing) still updates the row,
	// including a NULL -> value change on a nullable column.
	params.EndsAt = pgtype.Timestamptz{Time: ends.Add(30 * time.Minute), Valid: true}
	season := int32(2)
	params.SeasonNum = &season
	r3, err := q.UpsertRecording(ctx, params)
	if err != nil {
		t.Fatalf("UpsertRecording (changed): %v", err)
	}
	if r3.ID != r1.ID || !r3.EndsAt.Time.Equal(params.EndsAt.Time) || r3.SeasonNum == nil || *r3.SeasonNum != 2 {
		t.Errorf("changed re-upsert not applied: %+v", r3)
	}
}

// TestDVR_Integration_ListEPGProgramsForMatchScopes — the matcher's read
// returns only programmes on the rules' channels or named by a 'once'
// rule, still inside the window and on enabled channels; all_channels
// widens it to every enabled channel.
func TestDVR_Integration_ListEPGProgramsForMatchScopes(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	chA := seedTunerChannel(t, q, "dvr-m-a-"+uuid.New().String()[:6])
	chB := seedTunerChannel(t, q, "dvr-m-b-"+uuid.New().String()[:6])
	chC := seedTunerChannel(t, q, "dvr-m-c-"+uuid.New().String()[:6])

	now := time.Now()
	in := func(ch uuid.UUID, tag string) uuid.UUID {
		return seedEPGProgram(t, pool, ch, tag+"-"+uuid.New().String()[:6], now.Add(time.Hour), now.Add(2*time.Hour))
	}
	aProg := in(chA, "a")
	bProg := in(chB, "b")
	cProg := in(chC, "c")
	// Outside the window on channel A.
	late := seedEPGProgram(t, pool, chA, "late-"+uuid.New().String()[:6], now.Add(72*time.Hour), now.Add(73*time.Hour))

	from := pgtype.Timestamptz{Time: now, Valid: true}
	to := pgtype.Timestamptz{Time: now.Add(48 * time.Hour), Valid: true}
	ids := func(rows []gen.ListEPGProgramsForMatchRow) map[uuid.UUID]bool {
		m := map[uuid.UUID]bool{}
		for _, r := range rows {
			m[r.ID] = true
		}
		return m
	}

	rows, err := q.ListEPGProgramsForMatch(ctx, gen.ListEPGProgramsForMatchParams{
		WindowFrom: from, WindowTo: to,
		ChannelIds: []uuid.UUID{chA},
		ProgramIds: []uuid.UUID{bProg},
	})
	if err != nil {
		t.Fatalf("ListEPGProgramsForMatch: %v", err)
	}
	got := ids(rows)
	if !got[aProg] || !got[bProg] {
		t.Errorf("scoped read missed a matchable programme: %v", got)
	}
	if got[cProg] {
		t.Error("scoped read returned a programme on a channel no rule names")
	}
	if got[late] {
		t.Error("scoped read returned a programme outside the window")
	}

	rows, err = q.ListEPGProgramsForMatch(ctx, gen.ListEPGProgramsForMatchParams{
		WindowFrom: from, WindowTo: to, AllChannels: true,
		ChannelIds: []uuid.UUID{}, ProgramIds: []uuid.UUID{},
	})
	if err != nil {
		t.Fatalf("ListEPGProgramsForMatch (all): %v", err)
	}
	got = ids(rows)
	if !got[aProg] || !got[bProg] || !got[cProg] {
		t.Errorf("all_channels read missed programmes: %v", got)
	}

	// A disabled channel stays out even when a rule names it.
	if err := q.SetChannelEnabled(ctx, gen.SetChannelEnabledParams{ID: chA, Enabled: false}); err != nil {
		t.Fatalf("SetChannelEnabled: %v", err)
	}
	rows, err = q.ListEPGProgramsForMatch(ctx, gen.ListEPGProgramsForMatchParams{
		WindowFrom: from, WindowTo: to,
		ChannelIds: []uuid.UUID{chA}, ProgramIds: []uuid.UUID{},
	})
	if err != nil {
		t.Fatalf("ListEPGProgramsForMatch (disabled): %v", err)
	}
	if ids(rows)[aProg] {
		t.Error("programme on a disabled channel returned to the matcher")
	}
}
