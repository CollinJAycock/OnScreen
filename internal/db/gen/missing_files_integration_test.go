//go:build integration

// The queries that keep a missing file and bring it back (ADR-011).
// Run with: go test -tags=integration ./internal/db/gen/...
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
	move := func(library uuid.UUID, hash, to string) (gen.MediaFile, error) {
		return q.MoveMissingFile(ctx, gen.MoveMissingFileParams{LibraryID: library, FileHash: &hash, NewPath: to})
	}

	t.Run("MoveMissingFile", func(t *testing.T) {
		file(movies, "/m/there.mkv", "there", -1)
		if _, err := move(movies, "there", "/m/x.mkv"); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("a file that isn't missing: %v, want no rows", err)
		}
		file(movies, "/m/old.mkv", "gone", 9)
		newer, item := file(movies, "/m/new.mkv", "gone", 1)
		if _, err := move(kids, "gone", "/k/x.mkv"); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("a file that is missing in another library: %v, want no rows", err)
		}
		exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, item) // as it is when its file is missing
		got, err := move(movies, "gone", "/m/moved.mkv")
		if err != nil || got.ID != newer || got.MediaItemID != item || got.FilePath != "/m/moved.mkv" || got.Status != "missing" || !got.MissingSince.Valid {
			t.Errorf("moved %+v, %v; want the one missing since yesterday, still missing", got, err)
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
		exec(`UPDATE media_items SET deleted_at = '2026-01-01' WHERE id = $1`, item)
		if hide(); deletedAt(item).Time.Year() != 2026 || deletedAt(item).Time.YearDay() > 2 {
			t.Errorf("hidden again at %v, want the first date", deletedAt(item).Time)
		}
		exec(`UPDATE media_items SET deleted_at = NULL WHERE id = $1`, item)
		exec(`DELETE FROM media_files WHERE id = ANY($1)`, []uuid.UUID{first, second})
		if hide(); !deletedAt(item).Valid {
			t.Error("not hidden without any file")
		}
	})
}
