//go:build integration

// The queries by which a scan finds out what new music files were before: a tagging program has
// given them other tags and other names in one go.
//
// Run with: go test -tags=integration -run Integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestListAlbumsWithSongs_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib, other := seedLibrary(ctx, t, q, "songs-"+uuid.New().String()[:8]), seedLibrary(ctx, t, q, "other-"+uuid.New().String()[:8])
	album := func(library uuid.UUID, artist uuid.UUID, title string, songs ...string) uuid.UUID {
		t.Helper()
		id := seedChild(ctx, t, q, library, artist, "album", title, -1, "")
		for i, song := range songs {
			seedChild(ctx, t, q, library, id, "track", song, int32(i), "")
		}
		return id
	}
	hide := func(id uuid.UUID) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	artist := func(name string) uuid.UUID { return seedChild(ctx, t, q, lib, uuid.Nil, "artist", name, -1, "") }
	elton, kiki, tokyo, kino, gone := artist("The Elton John"), artist("Kiki Dee"), artist("東京"), artist("Кино"), artist("Gone")
	album(lib, elton, "Madman", "Levon")
	album(lib, elton, "Blue Moves", "TONIGHT", "Chameleon", "Cage")
	album(lib, kiki, "Free", "Free")
	album(lib, kiki, "Covers", "Tonight", "Chameleon")
	album(lib, kiki, "Loving", "Tonight", "Tonight")
	album(lib, kiki, "New", "Cage")
	album(lib, tokyo, "東京の歌", "歌")
	album(lib, kino, "Группа крови", "Кукушка")
	album(lib, gone, "Of nobody", "Tonight")
	hide(gone)
	hide(album(lib, kiki, "Hidden", "Tonight"))
	lost := album(lib, kiki, "Without it", "Another")
	hide(seedChild(ctx, t, q, lib, lost, "track", "Cage", 9, ""))
	album(other, seedChild(ctx, t, q, other, uuid.Nil, "artist", "Elton John", -1, ""), "Elsewhere", "Tonight")

	for _, tc := range []struct {
		name, artist, title string
		songs, want         []string
	}{
		{"most songs first, then by the names", "Elton John", "new", []string{"Tonight", "chameleon", "CAGE"},
			[]string{"Blue Moves by The Elton John", "Covers by Kiki Dee", "New by Kiki Dee", "Loving by Kiki Dee", "Madman by The Elton John"}},
		{"the ones of the artist", "elton john", "Blue Moves", []string{"None of them"}, []string{"Madman by The Elton John", "Blue Moves by The Elton John"}},
		{"a name in another script", "東京", "歌", []string{"None of them"}, []string{"東京の歌 by 東京"}},
		{"nothing", "Kate Bush", "Aerial", []string{"Pi"}, nil},
	} {
		rows, err := q.ListAlbumsWithSongs(ctx, gen.ListAlbumsWithSongsParams{LibraryID: lib, Artist: tc.artist, Title: tc.title, Titles: tc.songs})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rows {
			got = append(got, r.Title+" by "+r.Artist)
			if by, err := q.GetMediaItem(ctx, r.ArtistID); err != nil || by.Title != r.Artist {
				t.Errorf("%s is by %q, %v", r.Title, by.Title, err)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got\n  %q, want\n  %q", tc.name, got, tc.want)
		}
	}
}

func TestListKnownFiles_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "known-"+uuid.New().String()[:8])
	p := "/" + uuid.NewString() + "/"
	for title, files := range map[string]map[string]string{
		"renamed":    {"new": "active", "old": "missing"},
		"as it was":  {"only": "active"},
		"two copies": {"flac": "active", "mp3": "active"},
		"away":       {"away": "missing"},
	} {
		song := seedChild(ctx, t, q, lib, uuid.Nil, "track", title, 1, "")
		for path, status := range files {
			if _, err := pool.Exec(ctx, `INSERT INTO media_files (media_item_id, file_path, file_size, status) VALUES ($1, $2, 1, $3)`, song, p+path, status); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows, err := q.ListKnownFiles(ctx, []string{p + "new", p + "only", p + "flac", p + "away", p + "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, r := range rows {
		got[r.FilePath[len(p):]] = r.Renamed
	}
	if want := map[string]bool{"new": true, "only": false, "flac": false, "away": false}; len(got) != len(want) || got["new"] != true || got["only"] || got["flac"] || got["away"] {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestIsArtistRenamed_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "renamed-"+uuid.New().String()[:8])
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	type artists struct{ older, newer, album, song uuid.UUID } // the album and its song came to the newer one
	guest := func(a artists, who uuid.UUID, on uuid.UUID) {
		exec(`INSERT INTO track_artists (track_id, artist_id, role, position) VALUES ($1, $2, 'featured', 0)`, on, who)
	}
	of := func(a artists) uuid.UUID { // a song by somebody else
		by := seedChild(ctx, t, q, lib, uuid.Nil, "artist", "Kiki "+a.newer.String(), -1, "")
		return seedChild(ctx, t, q, lib, seedChild(ctx, t, q, lib, by, "album", "Loving", -1, ""), "track", "Loving", 1, "")
	}
	for _, tc := range []struct {
		name string
		as   func(a artists)
		want bool
	}{
		{"their songs came from the older one", nil, true},
		{"they have no song any more", func(a artists) { exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, a.song) }, true},
		{"they have a song of their own", func(a artists) { seedChild(ctx, t, q, lib, a.album, "track", "New", 2, "") }, false},
		{"it is hidden", func(a artists) {
			exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, seedChild(ctx, t, q, lib, a.album, "track", "New", 2, ""))
		}, true},
		{"they have a video", func(a artists) { seedChild(ctx, t, q, lib, a.newer, "music_video", "Live", -1, "") }, false},
		{"an admin has edited them", func(a artists) { exec(`UPDATE media_items SET locked_fields = '{summary}' WHERE id = $1`, a.newer) }, false},
		{"the older one is the newer one", func(a artists) {
			exec(`UPDATE media_items SET created_at = NOW() + interval '1 day' WHERE id = $1`, a.older)
		}, false},
		{"they are a guest on their own song", func(a artists) { guest(a, a.newer, a.song) }, true},
		{"they are a guest on another's", func(a artists) { guest(a, a.newer, of(a)) }, false},
		{"the older one is", func(a artists) { guest(a, a.older, of(a)) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a artists
			a.older = seedChild(ctx, t, q, lib, uuid.Nil, "artist", "Old "+tc.name, -1, "")
			a.album = seedChild(ctx, t, q, lib, a.older, "album", "Album", -1, "")
			a.song = seedChild(ctx, t, q, lib, a.album, "track", "Song", 1, "")
			a.newer = seedChild(ctx, t, q, lib, uuid.Nil, "artist", "New "+tc.name, -1, "")
			exec(`UPDATE media_items SET parent_id = $2 WHERE id = $1`, a.album, a.newer)
			if tc.as != nil {
				tc.as(a)
			}
			got, err := q.IsArtistRenamed(ctx, gen.IsArtistRenamedParams{OlderID: a.older, NewerID: a.newer})
			if err != nil || got != tc.want {
				t.Errorf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestSetTrackNumber_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "number-"+uuid.New().String()[:8])
	album := seedChild(ctx, t, q, lib, uuid.Nil, "album", "Album", -1, "")
	song := seedChild(ctx, t, q, lib, album, "track", "Song", 1, "")
	seedChild(ctx, t, q, lib, album, "track", "Another", 2, "")
	chapter := seedChild(ctx, t, q, lib, seedChild(ctx, t, q, lib, uuid.Nil, "audiobook", "Emma", -1, ""), "audiobook_chapter", "Volume One", 1, "")
	set := func(id uuid.UUID, number, disc *int32) error {
		return q.SetTrackNumber(ctx, gen.SetTrackNumberParams{ID: id, TrackIndex: number, DiscNumber: disc})
	}
	two, five := int32(2), int32(5)
	for _, step := range []struct{ number, disc *int32 }{{nil, nil}, {&five, &two}, {nil, &two}, {&two, &two}} {
		if err := set(song, step.number, step.disc); err != nil {
			t.Fatal(err)
		}
		got, err := q.GetMediaItem(ctx, song)
		if err != nil || !sameInt32(got.Index, step.number) || !sameInt32(got.DiscNumber, step.disc) {
			t.Errorf("the song is number %v on disc %v, %v; want %v and %v", got.Index, got.DiscNumber, err, step.number, step.disc)
		}
	}
	if err := set(song, &two, nil); err == nil {
		t.Error("two songs have one number")
	}
	if err := set(album, &five, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := q.GetMediaItem(ctx, album); err != nil || got.Index != nil {
		t.Errorf("an album has the number %v, %v", got.Index, err)
	}
	if err := set(chapter, &five, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := q.GetMediaItem(ctx, chapter); err != nil || !sameInt32(got.Index, &five) {
		t.Errorf("a chapter has the number %v, %v, want 5", got.Index, err)
	}
}

func sameInt32(a, b *int32) bool { return a == b || a != nil && b != nil && *a == *b }
