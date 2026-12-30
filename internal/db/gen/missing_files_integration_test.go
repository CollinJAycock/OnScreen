//go:build integration

// The queries that keep a missing file and bring it back (ADR-011).
// Run with: go test -tags=integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestMissingFiles_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	movies := seedLibrary(ctx, t, q, "movies-"+uuid.NewString()[:8])
	kids := seedLibrary(ctx, t, q, "kids-"+uuid.NewString()[:8])
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// file adds a file with the hash, which has been missing for some days, or
	// isn't (-1), on an item of its own.
	file := func(library uuid.UUID, path, hash string, missingDays int) (id, item uuid.UUID) {
		t.Helper()
		item = seedMediaItem(ctx, t, q, library, path)
		id = seedMediaFile(ctx, t, q, item, path)
		exec(`UPDATE media_files SET file_hash = $2 WHERE id = $1`, id, hash)
		if missingDays >= 0 {
			if err := q.MarkMediaFileMissing(ctx, id); err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE media_files SET missing_since = NOW() - make_interval(days => $2) WHERE id = $1`, id, missingDays)
		}
		return id, item
	}
	withHash := func(library uuid.UUID, hash string) (ids []uuid.UUID) {
		t.Helper()
		rows, err := q.ListFilesWithHash(ctx, gen.ListFilesWithHashParams{LibraryID: library, FileHash: &hash})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return ids
	}

	t.Run("ListFilesWithHash", func(t *testing.T) {
		newer, _ := file(movies, "/m/new.mkv", "same", 1)
		old, _ := file(movies, "/m/old.mkv", "same", 9)
		there, _ := file(movies, "/m/there.mkv", "same", -1)
		file(movies, "/m/other.mkv", "other", 1)
		file(kids, "/k/same.mkv", "same", 1)
		if got := withHash(movies, "same"); !slices.Equal(got, []uuid.UUID{newer, old, there}) {
			t.Errorf("got %v, want the library's own: the one that went missing last, the other one, the one that is there: %v", got, []uuid.UUID{newer, old, there})
		}
		for i := range 12 {
			file(movies, fmt.Sprintf("/m/many-%d.mkv", i), "many", -1)
		}
		if got := withHash(movies, "many"); len(got) != 10 {
			t.Errorf("%d of 12 files, want a few of them, 10", len(got))
		}
		// The ones whose path ends like that of the new file come first.
		hash := "many"
		rows, err := q.ListFilesWithHash(ctx, gen.ListFilesWithHashParams{LibraryID: movies, FileHash: &hash, PathEnd: "/many-0.mkv"})
		if err != nil || len(rows) != 10 || rows[0].FilePath != "/m/many-0.mkv" {
			t.Errorf("got %+v, %v, want /m/many-0.mkv first", rows, err)
		}
	})

	t.Run("MoveMissingFile", func(t *testing.T) {
		move := func(id uuid.UUID, from, to string) (gen.MediaFile, error) {
			return q.MoveMissingFile(ctx, gen.MoveMissingFileParams{ID: id, OldPath: from, NewPath: to})
		}
		id, item := file(movies, "/m/gone.mkv", "gone", 3)
		exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, item) // as it is when its file is missing
		before, err := q.GetMediaFile(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		got, err := move(id, "/m/gone.mkv", "/m/moved.mkv")
		if err != nil || got.ID != id || got.MediaItemID != item || got.FilePath != "/m/moved.mkv" || got.Status != "missing" || got.MissingSince != before.MissingSince {
			t.Errorf("moved %+v, %v; want it missing as before", got, err)
		}
		if _, err := move(id, "/m/gone.mkv", "/m/x.mkv"); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("a file that isn't there any more: %v, want no rows", err)
		}
		renamed, _ := file(movies, "/m/name.mkv", "name", -1)
		if got, err := move(renamed, "/m/name.mkv", "/m/new name.mkv"); err != nil || got.Status != "missing" || !got.MissingSince.Valid {
			t.Errorf("a file that wasn't missing: %+v, %v; want it missing until it has been stored", got, err)
		}
	})

	t.Run("ListVersionsOfItems", func(t *testing.T) {
		_, one := file(movies, "/m/one.mkv", "v0", -1)
		first, two := file(movies, "/m/two-a.mkv", "v1", -1)
		second := seedMediaFile(ctx, t, q, two, "/m/two-b.mkv")
		_, half := file(movies, "/m/half-a.mkv", "v2", 1)
		seedMediaFile(ctx, t, q, half, "/m/half-b.mkv")
		_, unasked := file(movies, "/m/unasked-a.mkv", "v3", -1)
		seedMediaFile(ctx, t, q, unasked, "/m/unasked-b.mkv")
		rows, err := q.ListVersionsOfItems(ctx, []uuid.UUID{one, two, half})
		if err != nil {
			t.Fatal(err)
		}
		got := map[uuid.UUID]string{}
		for _, r := range rows {
			if r.MediaItemID != two {
				t.Errorf("%s is listed, but it is the only one of its item, or wasn't asked for", r.FilePath)
			}
			got[r.ID] = r.FilePath
		}
		if len(got) != 2 || got[first] != "/m/two-a.mkv" || got[second] != "/m/two-b.mkv" {
			t.Errorf("got %v, want both versions", got)
		}
	})

	t.Run("ListMissingFilesOlderThan", func(t *testing.T) {
		old, _ := file(kids, "/k/old.mkv", "k1", 31)
		file(kids, "/k/recent.mkv", "k2", 29)
		file(kids, "/k/there.mkv", "k3", -1)
		file(movies, "/m/also-old.mkv", "k4", 31)
		got, err := q.ListMissingFilesOlderThan(ctx, gen.ListMissingFilesOlderThanParams{
			LibraryID: kids, MissingSince: pgtype.Timestamptz{Time: time.Now().Add(-30 * 24 * time.Hour), Valid: true}})
		if err != nil || len(got) != 1 || got[0].ID != old {
			t.Errorf("got %d files, %v; want the library's old one", len(got), err)
		}
	})

	t.Run("SoftDeleteMediaItemIfAllFilesDeleted", func(t *testing.T) {
		deletedAt := func(item uuid.UUID) (at pgtype.Timestamptz) {
			t.Helper()
			if err := pool.QueryRow(ctx, `SELECT deleted_at FROM media_items WHERE id = $1`, item).Scan(&at); err != nil {
				t.Fatal(err)
			}
			return at
		}
		first, item := file(movies, "/m/v1.mkv", "v1", 1)
		second := seedMediaFile(ctx, t, q, item, "/m/v2.mkv")
		hide := func() {
			t.Helper()
			if err := q.SoftDeleteMediaItemIfAllFilesDeleted(ctx, item); err != nil {
				t.Fatal(err)
			}
		}
		if hide(); deletedAt(item).Valid {
			t.Error("hidden although one of two versions is there")
		}
		if err := q.MarkMediaFileMissing(ctx, second); err != nil {
			t.Fatal(err)
		}
		if hide(); !deletedAt(item).Valid {
			t.Error("not hidden although both versions are missing")
		}
		exec(`UPDATE media_items SET deleted_at = '2026-01-01 00:00:00+00' WHERE id = $1`, item)
		hide()
		if at := deletedAt(item).Time.UTC(); at.Year() != 2026 || at.YearDay() > 2 { // UTC: it is still 2025 in America
			t.Errorf("hidden again at %v, want the first date", at)
		}
		exec(`UPDATE media_items SET deleted_at = NULL WHERE id = $1`, item)
		exec(`DELETE FROM media_files WHERE id = ANY($1)`, []uuid.UUID{first, second})
		if hide(); !deletedAt(item).Valid {
			t.Error("not hidden without any file")
		}
	})
}
