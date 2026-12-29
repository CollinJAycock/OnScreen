//go:build integration

// What happens to a song, an album or an artist when somebody corrects the tags.
//
// Run with: go test -tags "dev integration" -run Integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func pgID(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

func TestRefileMusicItem_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "refile-"+uuid.New().String()[:8])
	artist := seedChild(ctx, t, q, lib, uuid.Nil, "artist", "Elton John", -1, "")
	from := seedChild(ctx, t, q, lib, artist, "album", "Old", -1, "")
	to := seedChild(ctx, t, q, lib, artist, "album", "New", -1, "")
	song := seedChild(ctx, t, q, lib, from, "track", "Old song", 3, "")
	taken := seedChild(ctx, t, q, lib, to, "track", "Another", 1, "")
	set := func(id uuid.UUID, columns string) {
		t.Helper()
		if _, err := pool.Exec(ctx, "UPDATE media_items SET "+columns+" WHERE id = $1", id); err != nil {
			t.Fatal(err)
		}
	}
	set(song, "disc_number = 2, year = 1976, summary = 'mine', musicbrainz_release_id = gen_random_uuid()")
	release, seven := uuid.New(), int32(7)
	refile := func(id, parent uuid.UUID, title string, number *int32) error {
		return q.RefileMusicItem(ctx, gen.RefileMusicItemParams{ID: id, ParentID: pgID(parent), Title: title, SortTitle: title,
			Index: number, MusicbrainzReleaseGroupID: pgID(release)})
	}
	if err := refile(song, to, "New song", &seven); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetMediaItem(ctx, song)
	if err != nil {
		t.Fatal(err)
	}
	if got.ParentID != pgID(to) || got.Title != "New song" || got.SortTitle != "New song" || got.Index == nil || *got.Index != 7 || got.DiscNumber != nil ||
		got.Year == nil || *got.Year != 1976 || got.MusicbrainzReleaseGroupID != pgID(release) || got.MusicbrainzReleaseID.Valid || got.Summary == nil || *got.Summary != "mine" {
		t.Errorf("the song is %+v", got)
	}

	// What an admin has edited stays.
	set(song, "title = 'Mine', sort_title = 'Mine', locked_fields = '{title}'")
	if err := refile(song, to, "Newer song", &seven); err != nil {
		t.Fatal(err)
	}
	if err := refile(from, artist, "Corrected", nil); err != nil {
		t.Fatal(err)
	}
	got, _ = q.GetMediaItem(ctx, song)
	album, _ := q.GetMediaItem(ctx, from)
	if got.Title != "Mine" || got.SortTitle != "Mine" || album.Title != "Corrected" {
		t.Errorf("the song is called %q, and the album %q", got.Title, album.Title)
	}

	// Two songs can't have one number on an album.
	one := int32(1)
	if err := refile(song, to, "Newer song", &one); err == nil {
		t.Errorf("the song took the number of %s", taken)
	}
}

func TestSetYearAndGenres_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "values-"+uuid.New().String()[:8])
	artist := seedChild(ctx, t, q, lib, uuid.Nil, "artist", "Elton John", -1, "")
	album := seedChild(ctx, t, q, lib, artist, "album", "Blue Moves", -1, "")
	song := seedChild(ctx, t, q, lib, album, "track", "Tonight", 1, "")
	year := int32(1976)
	for _, tc := range []struct {
		name   string
		id     uuid.UUID
		locked string
		year   *int32
		genres []string
		want   string
	}{
		{"a song", song, "{}", &year, []string{"Rock", "Soul"}, "1976 {Rock,Soul}"},
		{"an album", album, "{}", &year, []string{"Rock"}, "1976 {Rock}"},
		{"the year", song, "{}", &year, nil, "1976 {Pop}"},
		{"the genres", song, "{}", nil, []string{"Rock"}, "2014 {Rock}"},
		{"with an edited year", song, "{year}", &year, []string{"Rock"}, "2014 {Rock}"},
		{"with edited genres", song, "{genres}", &year, []string{"Rock"}, "1976 {Pop}"},
		{"an artist", artist, "{}", &year, []string{"Rock"}, "2014 {Pop}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := pool.Exec(ctx, `UPDATE media_items SET year = 2014, genres = '{Pop}', summary = 'mine', locked_fields = $2 WHERE id = $1`, tc.id, tc.locked); err != nil {
				t.Fatal(err)
			}
			if err := q.SetYearAndGenres(ctx, gen.SetYearAndGenresParams{ID: tc.id, Year: tc.year, Genres: tc.genres}); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := pool.QueryRow(ctx, `SELECT year || ' ' || genres::text FROM media_items WHERE id = $1 AND summary = 'mine'`, tc.id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("it has %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRenameArtist_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "rename-"+uuid.New().String()[:8])
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	mbid := uuid.New()
	for _, tc := range []struct {
		name    string
		before  func(artist, ownSong uuid.UUID)
		renamed bool
		summary string // "" for none
	}{
		{"an artist", nil, true, ""},
		{"with an edited biography", func(artist, _ uuid.UUID) {
			exec(`UPDATE media_items SET locked_fields = '{summary}' WHERE id = $1`, artist)
		}, true, "old"},
		{"named by an admin", func(artist, _ uuid.UUID) {
			exec(`UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, artist)
		}, false, "old"},
		{"a guest on a song of their own", func(artist, song uuid.UUID) {
			exec(`INSERT INTO track_artists (track_id, artist_id, role, position) VALUES ($1, $2, 'artist', 0)`, song, artist)
		}, true, ""},
		{"a guest on another's song", func(artist, _ uuid.UUID) {
			other := seedChild(ctx, t, q, lib, uuid.Nil, "artist", "Kiki "+artist.String(), -1, "")
			song := seedChild(ctx, t, q, lib, seedChild(ctx, t, q, lib, other, "album", "Loving", -1, ""), "track", "Loving", 1, "")
			exec(`INSERT INTO track_artists (track_id, artist_id, role, position) VALUES ($1, $2, 'featured', 0)`, song, artist)
		}, false, "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			artist := seedChild(ctx, t, q, lib, uuid.Nil, "artist", "Old "+tc.name, -1, "")
			song := seedChild(ctx, t, q, lib, seedChild(ctx, t, q, lib, artist, "album", "Album", -1, ""), "track", "Song", 1, "")
			exec(`UPDATE media_items SET summary = 'old', poster_path = 'p.jpg', fanart_path = 'f.jpg', logo_path = 'l.png', banner_path = 'b.jpg', last_enrich_attempted_at = NOW() WHERE id = $1`, artist)
			if tc.before != nil {
				tc.before(artist, song)
			}
			n, err := q.RenameArtist(ctx, gen.RenameArtistParams{ID: artist, Title: "New " + tc.name, SortTitle: "New", MusicbrainzID: pgID(mbid), MusicbrainzArtistID: pgID(mbid)})
			if err != nil || (n == 1) != tc.renamed {
				t.Fatalf("%d renamed, %v, want %v", n, err, tc.renamed)
			}
			got, err := q.GetMediaItem(ctx, artist)
			if err != nil {
				t.Fatal(err)
			}
			at, _ := q.GetMediaItemEnrichAttemptedAt(ctx, artist)
			if isNew := got.Title == "New "+tc.name; isNew != tc.renamed || (got.PosterPath == nil && got.FanartPath == nil && got.LogoPath == nil && got.BannerPath == nil) != tc.renamed ||
				at.Valid == tc.renamed || (got.MusicbrainzArtistID == pgID(mbid)) != tc.renamed {
				t.Errorf("renamed: %v, the artist is %+v", tc.renamed, got)
			}
			if summary := got.Summary; (summary == nil) != (tc.summary == "") {
				t.Errorf("the biography is there: %v", summary != nil)
			}
		})
	}
}

func TestListRetitledArtists_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "retitled-"+uuid.New().String()[:8])
	file := func(song uuid.UUID, path, status string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_item_id, file_path, file_size, status) VALUES ($1, $2, 1, $3)`, song, path, status); err != nil {
			t.Fatal(err)
		}
	}
	want := map[uuid.UUID][]string{}
	for _, edited := range []bool{true, false} {
		name := map[bool]string{true: "edited", false: "as it was"}[edited]
		artist := seedChild(ctx, t, q, lib, uuid.Nil, "artist", name, -1, "")
		for _, title := range []string{"A", "B"} {
			album := seedChild(ctx, t, q, lib, artist, "album", title, -1, "")
			for n, song := range []string{"missing", "first", "second"} {
				status := "active"
				if song == "missing" {
					status = "missing"
				}
				file(seedChild(ctx, t, q, lib, album, "track", song, int32(n), ""), name+"/"+title+"/"+song, status)
			}
			if edited {
				want[artist] = append(want[artist], name+"/"+title+"/first")
			}
		}
		if edited {
			if _, err := pool.Exec(ctx, `UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, artist); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows, err := q.ListRetitledArtists(ctx, lib)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID][]string{}
	for _, r := range rows {
		got[r.ID] = append(got[r.ID], r.FilePath)
	}
	for id := range got {
		slices.Sort(got[id])
	}
	if len(got) != 1 || len(want) != 1 {
		t.Fatalf("got %v, want %v", got, want)
	}
	for id := range want {
		if !slices.Equal(got[id], want[id]) {
			t.Errorf("got %q, want a file of each album: %q", got[id], want[id])
		}
	}
}
