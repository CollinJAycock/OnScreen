//go:build integration

// The queries that file DVR recordings under library items of their own
// (media.Recording). Run with: go test -tags=integration ./internal/db/gen/...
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

func TestDVR_Integration_RecordingItems(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	user := seedUser(ctx, t, q, "dvr-items-"+uuid.NewString()[:8])
	channel := seedTunerChannel(t, q, "dvr-items")
	insert := func(sql string, args ...any) (id uuid.UUID) {
		t.Helper()
		if err := pool.QueryRow(ctx, sql+" RETURNING id", args...).Scan(&id); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return id
	}
	day := func(d int) time.Time { return time.Date(2026, 12, d, 20, 0, 0, 0, time.UTC) }
	library := func(name string) uuid.UUID {
		return insert(`INSERT INTO libraries (name, type, scan_paths) VALUES ($1, 'dvr', '{/dvr}')`, name)
	}
	lib, other := library("DVR"), library("Other DVR")
	item := func(lib uuid.UUID, title string) uuid.UUID {
		return insert(`INSERT INTO media_items (library_id, type, title, sort_title, year, created_at) VALUES ($1, 'movie', $2, $2, 2026, $3)`, lib, title, day(20))
	}
	file := func(item uuid.UUID, path, status string, added time.Time) uuid.UUID {
		return insert(`INSERT INTO media_files (media_item_id, file_path, file_size, status, created_at) VALUES ($1, $2, 1, $3, $4)`, item, path, status, added)
	}
	recording := func(path, status string, at time.Time, item *uuid.UUID) uuid.UUID {
		return insert(`
			INSERT INTO recordings (user_id, channel_id, title, subtitle, season_num, episode_num, status, starts_at, ends_at, file_path, item_id)
			VALUES ($1, $2, 'News', 'Late', 2, 5, $3, $4, $4, $5, $6)`, user, channel, status, at, path, item)
	}

	shared, film := item(lib, "News"), item(lib, "Casablanca")
	n1, n2 := file(shared, "/dvr/n1.mp4", "active", day(21)), file(shared, "/dvr/n2.mp4", "active", day(22))
	file(shared, "/dvr/gone.mp4", "missing", day(20))
	kept := file(film, "/dvr/kept.mp4", "active", day(26)) // its recording was deleted from the list
	file(item(other, "News"), "/dvr/elsewhere.mp4", "active", day(20))
	deleted := item(lib, "Deleted")
	back := file(deleted, "/dvr/back.mp4", "active", day(28))
	if _, err := pool.Exec(ctx, `UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, deleted); err != nil {
		t.Fatal(err)
	}
	r2, r1 := recording("/dvr/n2.mp4", "completed", day(27), &shared), recording("/dvr/n1.mp4", "failed", day(25), nil)

	t.Run("GetRecordingByFile", func(t *testing.T) {
		path := func(s string) *string { return &s }
		if _, err := q.GetRecordingByFile(ctx, path("/dvr/kept.mp4")); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("a file without a recording: %v, want no rows", err)
		}
		got, err := q.GetRecordingByFile(ctx, path("/dvr/n2.mp4"))
		if err != nil || got.ID != r2 || got.Title != "News" || *got.Subtitle != "Late" || *got.SeasonNum != 2 || *got.EpisodeNum != 5 ||
			got.Status != "completed" || !got.StartsAt.Time.Equal(day(27)) {
			t.Errorf("got %+v, %v", got, err)
		}
		// Up to v2.4, two users' recordings of one programme shared a file.
		recording("/dvr/both.mp4", "failed", day(1), nil)
		running := recording("/dvr/both.mp4", "recording", day(1), nil)
		recording("/dvr/both.mp4", "completed", day(1), nil)
		if got, err := q.GetRecordingByFile(ctx, path("/dvr/both.mp4")); err != nil || got.ID != running {
			t.Errorf("of three with one file got %+v, %v; want the running one", got, err)
		}
	})

	t.Run("ListRecordingFiles", func(t *testing.T) {
		type row struct {
			file, item, recording, linked uuid.UUID
			title                         string
			named, deleted                bool
			files                         int64
		}
		list := func() []row {
			t.Helper()
			rows, err := q.ListRecordingFiles(ctx, lib)
			if err != nil {
				t.Fatal(err)
			}
			var out []row
			for _, r := range rows {
				out = append(out, row{r.FileID, r.ItemID, r.RecordingID.Bytes, r.LinkedItemID.Bytes, r.ItemTitle, r.ItemNamed, r.ItemDeleted, r.ItemFiles})
				if r.RecordingID.Valid != (r.Title != nil && r.Status != nil && r.SeasonNum != nil && r.StartsAt.Valid) || r.ItemType != "movie" {
					t.Errorf("row = %+v", r)
				}
			}
			return out
		}
		check := func(when string, filmNamed, newsNamed bool) {
			t.Helper()
			want := []row{ // in the order they aired, or were added
				{n1, shared, r1, uuid.Nil, "News", newsNamed, false, 2},
				{kept, film, uuid.Nil, uuid.Nil, "Casablanca", filmNamed, false, 1},
				{n2, shared, r2, shared, "News", newsNamed, false, 2},
				{back, deleted, uuid.Nil, uuid.Nil, "Deleted", false, true, 1},
			}
			got := list()
			if len(got) != len(want) {
				t.Fatalf("%s: %+v, want %+v", when, got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Errorf("%s: row %d = %+v, want %+v", when, i, got[i], want[i])
				}
			}
		}
		check("at first", false, false)
		if _, err := pool.Exec(ctx, `UPDATE media_items SET tmdb_id = 289 WHERE id = $1`, film); err != nil {
			t.Fatal(err)
		}
		check("matched", true, false)
		if _, err := pool.Exec(ctx, `UPDATE media_items SET locked_fields = '{summary,title}' WHERE id = $1`, shared); err != nil {
			t.Fatal(err)
		}
		check("locked", true, true)
	})

	t.Run("MoveRecordingFile", func(t *testing.T) {
		own := item(lib, "News · 2026-12-27")
		if _, err := pool.Exec(ctx, `UPDATE media_items SET created_at = NOW(), deleted_at = NOW() WHERE id = $1`, own); err != nil {
			t.Fatal(err)
		}
		for file, to := range map[uuid.UUID]uuid.UUID{n2: own, n1: shared} { // n1 stays
			if err := q.MoveRecordingFile(ctx, gen.MoveRecordingFileParams{ID: file, MediaItemID: to}); err != nil {
				t.Fatal(err)
			}
		}
		for name, tc := range map[string]struct {
			item  uuid.UUID
			files int
			added time.Time
		}{"new item": {own, 1, day(22)}, "old item": {shared, 2, day(21)}} {
			var files int
			var added time.Time
			if err := pool.QueryRow(ctx, `
				SELECT (SELECT count(*) FROM media_files WHERE media_item_id = mi.id), created_at
				FROM media_items mi WHERE id = $1 AND deleted_at IS NULL`, tc.item).Scan(&files, &added); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if files != tc.files || !added.Equal(tc.added) {
				t.Errorf("the %s has %d files and was added %v, want %d and %v", name, files, added, tc.files, tc.added)
			}
		}
	})

	t.Run("RenameRecordingItem", func(t *testing.T) {
		rename := func(id uuid.UUID, title string) {
			t.Helper()
			if err := q.RenameRecordingItem(ctx, gen.RenameRecordingItemParams{ID: id, Type: "episode", Title: title,
				AiredOn: pgtype.Date{Time: day(26), Valid: true}}); err != nil {
				t.Fatal(err)
			}
		}
		check := func(id uuid.UUID, title, sortTitle string, aired time.Time) {
			t.Helper()
			var gotType, gotTitle, gotSort string
			var gotAired time.Time
			if err := pool.QueryRow(ctx, `SELECT type, title, sort_title, originally_available_at FROM media_items WHERE id = $1`, id).
				Scan(&gotType, &gotTitle, &gotSort, &gotAired); err != nil {
				t.Fatal(err)
			}
			if gotType != "episode" || gotTitle != title || gotSort != sortTitle || gotAired.Format(time.DateOnly) != aired.Format(time.DateOnly) {
				t.Errorf("%s %q sorted as %q, aired %v; want an episode %q sorted as %q, aired %v", gotType, gotTitle, gotSort, gotAired, title, sortTitle, aired)
			}
		}
		quiz := item(lib, "Quiz -")
		rename(quiz, "Quiz · S02E05")
		check(quiz, "Quiz · S02E05", "Quiz · S02E05", day(26))
		if _, err := pool.Exec(ctx, `UPDATE media_items SET sort_title = 'q', locked_fields = '{sort_title}', originally_available_at = $2 WHERE id = $1`, quiz, day(1)); err != nil {
			t.Fatal(err)
		}
		rename(quiz, "Quiz · S02E06")
		check(quiz, "Quiz · S02E06", "q", day(1))
	})

	t.Run("SetRecordingItem", func(t *testing.T) {
		for id, want := range map[uuid.UUID]bool{r2: true, r1: false} { // only a completed one
			if err := q.SetRecordingItem(ctx, gen.SetRecordingItemParams{ID: id, ItemID: pgtype.UUID{Bytes: film, Valid: true}}); err != nil {
				t.Fatal(err)
			}
			var linked bool
			if err := pool.QueryRow(ctx, `SELECT item_id IS NOT DISTINCT FROM $2 FROM recordings WHERE id = $1`, id, film).Scan(&linked); err != nil || linked != want {
				t.Errorf("linked = %v (%v), want %v", linked, err, want)
			}
		}
	})
}
