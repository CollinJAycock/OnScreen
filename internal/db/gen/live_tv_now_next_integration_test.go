//go:build integration

package gen

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/testdb"
)

// TestGetNowAndNextForChannels_Integration: the channels page's now/next
// query returns, per enabled channel on an enabled tuner, the first two
// programs by start time that haven't ended (a program longer than a day
// included), and reads each channel's programs through
// idx_epg_programs_channel_starts with a per-channel LIMIT instead of
// window-sorting every future program on every channel.
func TestGetNowAndNextForChannels_Integration(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	q := New(pool)

	var tuner, offTuner uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO tuner_devices (type, name) VALUES ('m3u', 'T') RETURNING id`).Scan(&tuner); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO tuner_devices (type, name, enabled) VALUES ('m3u', 'Off', false) RETURNING id`).Scan(&offTuner); err != nil {
		t.Fatal(err)
	}
	channel := func(tun uuid.UUID, name string, enabled bool) uuid.UUID {
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO channels (tuner_id, number, name, enabled) VALUES ($1, $2, $2, $3) RETURNING id`,
			tun, name, enabled).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	program := func(ch uuid.UUID, title, starts, ends string) {
		if _, err := pool.Exec(ctx, `INSERT INTO epg_programs (channel_id, source_program_id, title, starts_at, ends_at)
			VALUES ($1, $2, $2, NOW() + $3::interval, NOW() + $4::interval)`, ch, title, starts, ends); err != nil {
			t.Fatal(err)
		}
	}
	news := channel(tuner, "News", true)
	program(news, "earlier", "-3 hours", "-1 hour")
	program(news, "marathon", "-30 hours", "1 hour") // running for over a day
	program(news, "next", "1 hour", "2 hours")
	program(news, "later", "2 hours", "3 hours")
	gap := channel(tuner, "Gap", true) // nothing on now: the next two upcoming
	program(gap, "g1", "1 hour", "2 hours")
	program(gap, "g2", "2 hours", "3 hours")
	program(gap, "g3", "3 hours", "4 hours")
	off := channel(tuner, "Disabled", false)
	program(off, "hidden", "-1 hour", "1 hour")
	offT := channel(offTuner, "OnDisabledTuner", true)
	program(offT, "hidden too", "-1 hour", "1 hour")

	rows, err := q.GetNowAndNextForChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID][]string{}
	for _, r := range rows {
		got[r.ChannelID] = append(got[r.ChannelID], r.Title)
	}
	if len(got) != 2 {
		t.Fatalf("channels returned = %d, want 2 (disabled channel and tuner left out): %+v", len(got), got)
	}
	if w := []string{"marathon", "next"}; strings.Join(got[news], ",") != strings.Join(w, ",") {
		t.Errorf("News = %v, want %v", got[news], w)
	}
	if w := []string{"g1", "g2"}; strings.Join(got[gap], ",") != strings.Join(w, ",") {
		t.Errorf("Gap = %v, want %v", got[gap], w)
	}

	// A guide-sized table: 200 channels x 300 programs each.
	if _, err := pool.Exec(ctx, `
		WITH ch AS (
			INSERT INTO channels (tuner_id, number, name)
			SELECT $1, g::text, 'C' || g FROM generate_series(1, 200) g
			RETURNING id)
		INSERT INTO epg_programs (channel_id, source_program_id, title, starts_at, ends_at)
		SELECT ch.id, 'p' || n, 'P' || n,
		       NOW() + (n - 20) * interval '30 minutes', NOW() + (n - 19) * interval '30 minutes'
		FROM ch, generate_series(1, 300) n`, tuner); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ANALYZE channels; ANALYZE tuner_devices; ANALYZE epg_programs"); err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	plan := explainPlans(t, conn.Conn(), getNowAndNextForChannels)
	if strings.Contains(plan, "WindowAgg") || strings.Count(plan, "idx_epg_programs_channel_starts") != 2 {
		t.Errorf("GetNowAndNextForChannels should probe idx_epg_programs_channel_starts per channel with no window sort; plans:\n%s", plan)
	}
	if rows, err = q.GetNowAndNextForChannels(ctx); err != nil || len(rows) != 2*2+200*2 {
		t.Errorf("rows = %d (err %v), want %d", len(rows), err, 2*2+200*2)
	}
}
