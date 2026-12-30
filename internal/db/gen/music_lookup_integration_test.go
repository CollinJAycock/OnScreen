//go:build integration

// The albums and artists that the scheduled music_metadata run asks about.
//
// Run with: go test -tags "dev integration" -run Integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestMusicToLookUp_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "music-lookup-"+uuid.New().String()[:8])
	names := map[uuid.UUID]string{}
	set := func(id uuid.UUID, columns string) {
		t.Helper()
		if _, err := pool.Exec(ctx, "UPDATE media_items SET "+columns+" WHERE id = $1", id); err != nil {
			t.Fatal(err)
		}
	}
	age := 0
	add := func(parent uuid.UUID, kind, title, columns string) uuid.UUID {
		t.Helper()
		id := seedChild(ctx, t, q, lib, parent, kind, title, -1, "")
		names[id] = title
		age++
		set(id, "created_at = NOW() - make_interval(hours => 100 - "+string(rune('0'+age/10))+string(rune('0'+age%10))+")")
		if columns != "" {
			set(id, columns)
		}
		if kind == "album" {
			seedChild(ctx, t, q, lib, id, "track", "Song", 1, "")
		}
		return id
	}
	const picture, text = "poster_path = 'p.jpg'", "summary = 's'"
	looked := func(days string) string {
		return "last_enrich_attempted_at = NOW() - make_interval(days => " + days + ")"
	}
	artist := add(uuid.Nil, "artist", "artist", "")
	pictured := add(uuid.Nil, "artist", "artist with a picture", picture)
	add(pictured, "album", "complete", picture+", "+text)
	add(pictured, "album", "without a description", picture)
	add(artist, "album", "without a cover", text)
	bare := add(artist, "album", "with nothing", "")
	add(artist, "album", "looked up 20 days ago", looked("20"))
	add(artist, "album", "looked up 40 days ago", looked("40"))
	add(artist, "album", "looked up 50 days ago", looked("50"))
	add(artist, "album", "deleted", "deleted_at = NOW()")
	add(uuid.Nil, "artist", "only named on a track", "")
	add(uuid.Nil, "movie", "a movie", "")
	empty := add(uuid.Nil, "artist", "with a deleted album", "")
	add(empty, "album", "deleted too", "deleted_at = NOW()")

	list := func(limit int32) (out []string, due int64) {
		t.Helper()
		rows, err := q.ListMusicToLookUp(ctx, gen.ListMusicToLookUpParams{RetryAfterHours: 30 * 24, BatchLimit: limit})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			out, due = append(out, names[r.ID]), r.Due
		}
		return out, due
	}
	want := []string{"with nothing", "without a cover", "artist", "looked up 50 days ago", "looked up 40 days ago", "without a description"}
	if got, due := list(100); !slices.Equal(got, want) || due != 6 {
		t.Errorf("got %q (%d), want %q", got, due, want)
	}
	if got, due := list(2); !slices.Equal(got, want[:2]) || due != 6 {
		t.Errorf("two of them: %q (%d), want %q", got, due, want[:2])
	}

	if err := q.TouchMediaItemEnrichAttempt(ctx, bare); err != nil {
		t.Fatal(err)
	}
	if got, _ := list(1); !slices.Equal(got, want[1:2]) {
		t.Errorf("after one was looked up: %q, want %q", got, want[1:2])
	}
	if err := q.ClearMediaItemEnrichAttempt(ctx, bare); err != nil {
		t.Fatal(err)
	}
	if got, _ := list(1); !slices.Equal(got, want[:1]) {
		t.Errorf("after it was forgotten: %q, want %q", got, want[:1])
	}
}

// An album or artist that somebody gives another title is looked up again. A film isn't.
func TestMusicToLookUp_Integration_NewTitle(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "music-title-"+uuid.New().String()[:8])
	for _, tc := range []struct {
		name, kind string
		edit       gen.EditMediaItemMetadataParams
		again      bool
	}{
		{"another title", "album", gen.EditMediaItemMetadataParams{SetFields: []string{"title"}, Title: "Abbey Road"}, true},
		{"another name", "artist", gen.EditMediaItemMetadataParams{SetFields: []string{"title", "sort_title"}, Title: "The Beatles", SortTitle: "Beatles"}, true},
		{"the same title", "album", gen.EditMediaItemMetadataParams{SetFields: []string{"title"}, Title: "Old", LockFields: []string{"title"}}, false},
		{"something else", "album", gen.EditMediaItemMetadataParams{SetFields: []string{"genres"}, Genres: []string{"Rock"}}, false},
		{"a film", "movie", gen.EditMediaItemMetadataParams{SetFields: []string{"title"}, Title: "New"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.edit.ID = seedChild(ctx, t, q, lib, uuid.Nil, tc.kind, "Old", -1, "")
			if err := q.TouchMediaItemEnrichAttempt(ctx, tc.edit.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := q.EditMediaItemMetadata(ctx, tc.edit); err != nil {
				t.Fatal(err)
			}
			at, err := q.GetMediaItemEnrichAttemptedAt(ctx, tc.edit.ID)
			if err != nil {
				t.Fatal(err)
			}
			if at.Valid == tc.again {
				t.Errorf("it is looked up again: %v, want %v", !at.Valid, tc.again)
			}
			if _, err := pool.Exec(ctx, `DELETE FROM media_items WHERE id = $1`, tc.edit.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}
