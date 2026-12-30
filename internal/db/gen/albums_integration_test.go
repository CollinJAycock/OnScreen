//go:build integration

// The queries by which a scan tells an artist's albums of one title apart: their songs
// (ListAlbumSongs, and in ListRememberedItems those whose files are missing), the albums
// that may be two (ListUnevenAlbums), albums with the title of another one
// (ListDuplicateChildItems) or with its year (ListAlbumsDatedLikeAnother), and the
// loudness of albums that were taken apart (RemeasureAlbumsOf).
// Run with: go test -tags=integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestAlbums_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	names := map[uuid.UUID]string{}
	item := func(name string, library uuid.UUID, parent *uuid.UUID, kind, title string, year any) (id uuid.UUID) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_items (library_id, parent_id, type, title, sort_title, year)
			VALUES ($1, $2, $3, $4, $4, $5) RETURNING id`, library, parent, kind, title, year).Scan(&id); err != nil {
			t.Fatal(err)
		}
		names[id] = name
		return id
	}
	files := 0
	file := func(track uuid.UUID, path string) uuid.UUID {
		t.Helper()
		id := seedMediaFile(ctx, t, q, track, path)
		files++
		exec(`UPDATE media_files SET created_at = NOW() + make_interval(mins => $2) WHERE id = $1`, id, files)
		return id
	}
	song := func(library, album uuid.UUID, number int, year any, group any, paths ...string) (id uuid.UUID) {
		t.Helper()
		id = item(fmt.Sprintf("song %d", number), library, &album, "track", fmt.Sprintf("Song %d", number), year)
		exec(`UPDATE media_items SET index = $2, musicbrainz_release_group_id = $3 WHERE id = $1`, id, number, group)
		for _, path := range paths {
			file(id, path)
		}
		return id
	}
	named := func(ids []uuid.UUID) (out []string) {
		for _, id := range ids {
			out = append(out, names[id])
		}
		slices.Sort(out)
		return out
	}
	want := func(t *testing.T, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}

	lib, other := seedLibrary(ctx, t, q, "albums-"+uuid.NewString()[:8]), seedLibrary(ctx, t, q, "other-"+uuid.NewString()[:8])
	artist, elsewhere := item("artist", lib, nil, "artist", "Weezer", nil), item("artist elsewhere", other, nil, "artist", "Weezer", nil)
	album := func(name, title string, year any) uuid.UUID { return item(name, lib, &artist, "album", title, year) }
	group, second := uuid.New(), uuid.New()
	p := "/" + uuid.NewString() + "/"

	blue := album("blue", "Weezer", 1994)
	second1 := song(lib, blue, 2, 1994, group, p+"blue/2.flac")
	song(lib, blue, 1, 1994, group, p+"blue/1.flac", p+"blue/1.mp3")
	gone := song(lib, blue, 3, 1994, group, p+"blue/3.flac")
	exec(`UPDATE media_files SET status = 'missing' WHERE file_path = $1`, p+"blue/3.flac")
	exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, gone)
	exec(`UPDATE media_items SET disc_number = 2 WHERE id = $1`, second1)
	exec(`UPDATE media_files SET duration_ms = 1500 WHERE file_path = $1`, p+"blue/2.flac")
	// The metadata has given this one the year of the first.
	green := album("green", "WEEZER", 1994)
	song(lib, green, 1, 2001, nil, p+"green/1.flac")
	years := album("songs of two years", "Hits", 1994)
	song(lib, years, 1, 1974, nil, p+"years/1.flac")
	song(lib, years, 2, 1975, nil, p+"years/2.flac")
	groups := album("songs of two release groups", "Mixed", nil)
	song(lib, groups, 1, nil, group, p+"groups/1.flac")
	song(lib, groups, 2, nil, second, p+"groups/2.flac")
	plain := album("nothing uneven", "Plain", 1994)
	song(lib, plain, 1, 1994, nil, p+"plain/1.flac")
	song(lib, plain, 2, nil, group, p+"plain/2.flac")
	foreign := item("in another library", other, &elsewhere, "album", "Weezer", 1994)
	song(other, foreign, 1, 2001, nil, p+"foreign/1.flac", p+"foreign/1.mp3")

	t.Run("ListAlbumSongs", func(t *testing.T) {
		rows, err := q.ListAlbumSongs(ctx, []uuid.UUID{blue, green, uuid.New()})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rows {
			line := fmt.Sprintf("%s: %s %d", names[r.AlbumID], strings.TrimPrefix(r.FilePath, p), *r.Year)
			if r.DiscNumber != nil {
				line += fmt.Sprintf(" disc %d", *r.DiscNumber)
			}
			if r.DurationMs != nil {
				line += fmt.Sprintf(" %d ms", *r.DurationMs)
			}
			if r.MusicbrainzReleaseGroupID == (pgtype.UUID{Bytes: group, Valid: true}) {
				line += " in the group"
			}
			got = append(got, line)
			if r.Title != fmt.Sprintf("Song %d", *r.Index) || names[r.TrackID] != fmt.Sprintf("song %d", *r.Index) {
				t.Errorf("%s has the title %q and the entry %q", r.FilePath, r.Title, names[r.TrackID])
			}
		}
		want(t, got, "blue: blue/2.flac 1994 disc 2 1500 ms in the group", "blue: blue/1.flac 1994 in the group", "blue: blue/1.mp3 1994 in the group", "green: green/1.flac 2001")
	})

	t.Run("ListUnevenAlbums", func(t *testing.T) {
		got, err := q.ListUnevenAlbums(ctx, lib)
		if err != nil {
			t.Fatal(err)
		}
		want(t, named(got), "blue", "songs of two release groups", "songs of two years")
	})

	t.Run("ListRememberedItems", func(t *testing.T) {
		exec(`UPDATE media_items SET locked_fields = '{summary,title}' WHERE id = $1`, gone)
		rows, err := q.ListRememberedItems(ctx, lib)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ID != gone || rows[0].MusicbrainzReleaseGroupID != (pgtype.UUID{Bytes: group, Valid: true}) || !rows[0].TitleEdited {
			t.Errorf("got %+v, want the song with its release group, and that its title was edited", rows)
		}
		exec(`UPDATE media_items SET locked_fields = '{summary}' WHERE id = $1`, gone)
		if rows, err = q.ListRememberedItems(ctx, lib); err != nil || len(rows) != 1 || rows[0].TitleEdited {
			t.Errorf("got %+v, %v; want a title that nobody has edited", rows, err)
		}
	})

	t.Run("ListMediaItemChildren", func(t *testing.T) {
		exec(`UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, plain)
		rows, err := q.ListMediaItemChildren(ctx, pgtype.UUID{Bytes: artist, Valid: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if edited := slices.Contains(r.LockedFields, "title"); edited != (r.ID == plain) {
				t.Errorf("%s has a title that somebody has given it: %v", names[r.ID], edited)
			}
		}
	})

	t.Run("ListDuplicateChildItems", func(t *testing.T) {
		later := album("later", "Weezer", 2016)
		defer exec(`DELETE FROM media_items WHERE id = $1`, later)
		pairs := func(kind string) (out []string) {
			rows, err := q.ListDuplicateChildItems(ctx, gen.ListDuplicateChildItemsParams{Type: kind, ParentID: pgtype.UUID{Bytes: artist, Valid: true}})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				out = append(out, names[r.LoserID]+" and "+names[r.SurvivorID])
			}
			return out
		}
		// Albums whatever their years; for others, two years are two items.
		want(t, pairs("album"), "green and blue", "later and blue")
		// The oldest one stays, unless only a newer one has a cover.
		exec(`UPDATE media_items SET year = NULL WHERE id = $1`, blue)
		exec(`UPDATE media_items SET musicbrainz_id = gen_random_uuid() WHERE id = $1`, later)
		want(t, pairs("album"), "green and blue", "later and blue")
		exec(`UPDATE media_items SET poster_path = 'later.jpg' WHERE id = $1`, later)
		want(t, pairs("album"), "blue and later", "green and later")
		exec(`UPDATE media_items SET year = 1994 WHERE id = $1`, blue)
		exec(`UPDATE media_items SET musicbrainz_id = NULL, poster_path = NULL WHERE id = $1`, later)
		exec(`UPDATE media_items SET type = 'book_series' WHERE id = ANY($1)`, []uuid.UUID{blue, green, later})
		defer exec(`UPDATE media_items SET type = 'album' WHERE id = ANY($1)`, []uuid.UUID{blue, green})
		want(t, pairs("book_series"), "green and blue")
		exec(`UPDATE media_items SET musicbrainz_id = gen_random_uuid() WHERE id = $1`, green)
		want(t, pairs("book_series"), "blue and green")
		exec(`UPDATE media_items SET musicbrainz_id = NULL WHERE id = $1`, green)
	})

	t.Run("ListAlbumsDatedLikeAnother", func(t *testing.T) {
		list := func() (out []string) {
			rows, err := q.ListAlbumsDatedLikeAnother(ctx, lib)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				out = append(out, names[r.ID]+" like "+names[r.OtherID])
			}
			return out
		}
		want(t, list(), "green like blue")
		for _, change := range []struct{ name, do, undo string }{
			{"somebody has edited the year", `UPDATE media_items SET locked_fields = '{year}' WHERE id = $1`, `UPDATE media_items SET locked_fields = '{}' WHERE id = $1`},
			{"it has another year", `UPDATE media_items SET year = 1999 WHERE id = $1`, `UPDATE media_items SET year = 1994 WHERE id = $1`},
			{"it has another title", `UPDATE media_items SET title = 'Green' WHERE id = $1`, `UPDATE media_items SET title = 'WEEZER' WHERE id = $1`},
			{"a song of its own has the year", `UPDATE media_items SET year = 1994 WHERE parent_id = $1`, `UPDATE media_items SET year = 2001 WHERE parent_id = $1`},
			{"its songs have no year", `UPDATE media_items SET year = NULL WHERE parent_id = $1`, `UPDATE media_items SET year = 2001 WHERE parent_id = $1`},
			{"it is hidden", `UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, `UPDATE media_items SET deleted_at = NULL WHERE id = $1`},
		} {
			exec(change.do, green)
			if got := list(); len(got) != 0 {
				t.Errorf("%s: got %q, want none", change.name, got)
			}
			exec(change.undo, green)
		}
		want(t, list(), "green like blue")
	})

	t.Run("RemeasureAlbumsOf", func(t *testing.T) {
		paths := []string{p + "blue/2.flac", p + "blue/1.flac", p + "blue/1.mp3", p + "green/1.flac", p + "plain/1.flac"}
		exec(`INSERT INTO media_file_loudness (file_id, file_size) SELECT id, file_size FROM media_files WHERE file_path = ANY($1)`, paths)
		exec(`UPDATE media_files SET replaygain_source = 'analyzed' WHERE file_path = ANY($1)`, paths)
		exec(`UPDATE media_files SET replaygain_source = 'tags' WHERE file_path = $1`, p+"blue/2.flac")
		if err := q.RemeasureAlbumsOf(ctx, paths[:4]); err != nil {
			t.Fatal(err)
		}
		rows, err := pool.Query(ctx, `SELECT mf.file_path FROM media_file_loudness l JOIN media_files mf ON mf.id = l.file_id WHERE mf.file_path = ANY($1) ORDER BY 1`, paths)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var path string
			if err := rows.Scan(&path); err != nil {
				t.Fatal(err)
			}
			got = append(got, strings.TrimPrefix(path, p))
		}
		want(t, got, "blue/1.mp3", "blue/2.flac", "plain/1.flac") // one measurement less for each of the two albums
	})
}
