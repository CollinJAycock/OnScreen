//go:build integration

// What happens to an audiobook, its author or its series when somebody gives their folder another name.
//
// Run with: go test -tags "dev integration" -run Integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

// bookShelf is a library of audiobooks.
type bookShelf struct {
	t    *testing.T
	pool *pgxpool.Pool
	q    *gen.Queries
	lib  uuid.UUID
}

func newBookShelf(t *testing.T) *bookShelf {
	pool := testdb.New(t)
	q := gen.New(pool)
	return &bookShelf{t, pool, q, seedLibrary(context.Background(), t, q, "shelf-"+uuid.NewString()[:8])}
}

func (b *bookShelf) exec(sql string, args ...any) {
	b.t.Helper()
	if _, err := b.pool.Exec(context.Background(), sql, args...); err != nil {
		b.t.Fatal(err)
	}
}

// item adds one, "book_author", "book_series", "audiobook" or "audiobook_chapter". number is -1 for none.
func (b *bookShelf) item(kind, title string, parent uuid.UUID, number int32) uuid.UUID {
	b.t.Helper()
	return seedChild(context.Background(), b.t, b.q, b.lib, parent, kind, title, number, "")
}

// chapter adds one with a file.
func (b *bookShelf) chapter(title string, book uuid.UUID, number int32) uuid.UUID {
	b.t.Helper()
	id := b.item("audiobook_chapter", title, book, number)
	seedMediaFile(context.Background(), b.t, b.q, id, "/shelf/"+id.String()+"/"+title+".mp3")
	return id
}

func TestRefileBookItem_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	austen, bronte := b.item("book_author", "Jane Austen", uuid.Nil, -1), b.item("book_author", "Anne Bronte", uuid.Nil, -1)
	emma, other := b.item("audiobook", "Emma", austen, -1), b.item("audiobook", "Another", bronte, -1)
	two := b.item("audiobook_chapter", "Two", emma, 2)
	b.item("audiobook_chapter", "Taken", other, 1)
	b.exec(`UPDATE media_items SET original_title = 'Jane Austen', summary = 'mine' WHERE id = $1`, emma)
	refile := func(id, parent uuid.UUID, title, author string, number *int32) error {
		p := gen.RefileBookItemParams{ID: id, Title: title, SortTitle: strings.ToLower(title), Number: number}
		if parent != uuid.Nil {
			p.ParentID = pgID(parent)
		}
		if author != "" {
			p.OriginalTitle = &author
		}
		return b.q.RefileBookItem(ctx, p)
	}
	for _, tc := range []struct {
		name          string
		locked        string
		id, parent    uuid.UUID
		title, author string
		want          string
	}{
		{"a chapter in its book", "{}", two, emma, "The Ball", "", "The Ball, the ball, , 2, Emma"},
		{"in another one", "{}", two, other, "Two", "", "Two, two, , 7, Another"},
		{"with an edited title", "{title}", two, emma, "The Ball", "", "Two, two, , 7, Emma"},
		{"with an edited sort title", "{sort_title}", two, emma, "The Ball", "", "The Ball, two, , 7, Emma"},
		{"a book", "{}", emma, bronte, "Emma (1815)", "Anne Bronte", "Emma (1815), emma (1815), Anne Bronte, , Anne Bronte"},
		{"with an edited author", "{original_title}", emma, austen, "Emma", "Jane Austen", "Emma, emma, Anne Bronte, , Jane Austen"},
		{"without one", "{}", emma, austen, "Emma", "", "Emma, emma, Anne Bronte, , Jane Austen"},
		{"an author", "{}", austen, uuid.Nil, "Austen, Jane", "", "Austen, Jane, austen, jane, , , "},
		{"something else", "{}", b.item("album", "Album", uuid.Nil, -1), uuid.Nil, "New", "", "Album, Album, , , "},
	} {
		b.exec(`UPDATE media_items SET locked_fields = $2 WHERE id = $1`, tc.id, tc.locked)
		var number *int32
		if seven := int32(7); tc.id == two {
			number = &seven
		}
		if err := refile(tc.id, tc.parent, tc.title, tc.author, number); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got string
		if err := b.pool.QueryRow(ctx, `
			SELECT concat_ws(', ', i.title, i.sort_title, COALESCE(i.original_title, ''), COALESCE(i.index::text, ''), COALESCE(p.title, ''))
			FROM media_items i LEFT JOIN media_items p ON p.id = i.parent_id WHERE i.id = $1`, tc.id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	if one := int32(1); refile(two, other, "Two", "", &one) == nil {
		t.Error("two chapters of a book have the same number")
	}
}

func TestIsBookRenamed_Integration(t *testing.T) {
	b := newBookShelf(t)
	type entries struct{ older, newer, book, chapter uuid.UUID } // the chapter came to the newer one, in a book
	for _, kind := range []string{"book_author", "book_series", "audiobook"} {
		for _, tc := range []struct {
			name string
			as   func(e entries)
			want bool
		}{
			{"its files came from the older one", func(entries) {}, true},
			{"it has a file of its own", func(e entries) { b.chapter("New", e.book, 2) }, false},
			{"which is hidden", func(e entries) {
				b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, b.chapter("New", e.book, 2))
			}, true},
			{"it has a new entry without a file", func(e entries) { b.item("audiobook_chapter", "New", e.book, 2) }, true},
			{"it has a new entry for a file from the older one", func(e entries) {
				b.exec(`UPDATE media_files SET media_item_id = $2 WHERE media_item_id = $1`, e.chapter, b.item("audiobook_chapter", "New", e.book, 2))
			}, true},
			{"it has no file any more", func(e entries) { b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, e.chapter) }, false},
			{"an admin has edited it", func(e entries) {
				b.exec(`UPDATE media_items SET locked_fields = '{summary}' WHERE id = $1`, e.newer)
			}, false},
			{"the older one is the newer one", func(e entries) {
				b.exec(`UPDATE media_items SET created_at = NOW() + interval '1 day' WHERE id = $1`, e.older)
			}, false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				var e entries
				e.older = b.item(kind, "Old "+kind+tc.name, uuid.Nil, -1)
				e.chapter = b.chapter("One", e.older, 1)
				e.newer = b.item(kind, "New "+kind+tc.name, uuid.Nil, -1)
				if e.book = e.newer; kind != "audiobook" {
					e.book = b.item("audiobook", "Emma", e.newer, -1) // made with it
				}
				b.exec(`UPDATE media_items SET parent_id = $2 WHERE id = $1`, e.chapter, e.book)
				tc.as(e)
				got, err := b.q.IsBookRenamed(context.Background(), gen.IsBookRenamedParams{OlderID: e.older, NewerID: e.newer})
				if err != nil || got != tc.want {
					t.Errorf("got %v, %v, want %v", got, err, tc.want)
				}
			})
		}
	}
}

func TestBooksBelow_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	author := b.item("book_author", "Isaac Asimov", uuid.Nil, -1)
	series := b.item("book_series", "Foundation", author, -1)
	book, loose, hidden := b.item("audiobook", "Foundation", series, -1), b.item("audiobook", "Nemesis", author, -1), b.item("audiobook", "Hidden", author, -1)
	chapter := b.item("audiobook_chapter", "One", book, 1)
	for item, path := range map[uuid.UUID]string{chapter: "/a/f/f/1.mp3", loose: "/a/nemesis.m4b", hidden: "/a/hidden.m4b", b.item("book_author", "Another", uuid.Nil, -1): "/b/1.mp3"} {
		seedMediaFile(ctx, t, b.q, item, path)
	}
	missing := seedMediaFile(ctx, t, b.q, chapter, "/a/f/f/1.m4b")
	b.exec(`UPDATE media_files SET status = 'missing', missing_since = NOW() WHERE id = $1`, missing)
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, hidden)
	for id, want := range map[uuid.UUID][]string{author: {"/a/f/f/1.mp3", "/a/nemesis.m4b"}, series: {"/a/f/f/1.mp3"}, chapter: {"/a/f/f/1.mp3"}, loose: {"/a/nemesis.m4b"}, uuid.New(): {}} {
		if got, err := b.q.ListFilePathsBelow(ctx, id); err != nil || !slices.Equal(got, want) {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
	}

	// An author, or a series, is there as long as there is a book, whether that has a file or not.
	empty := b.item("book_author", "Empty", uuid.Nil, -1)
	of := b.item("book_author", "With an empty series", uuid.Nil, -1)
	inside := b.item("book_series", "Empty", of, -1)
	beside := b.item("book_series", "Empty beside a book", author, -1)
	gone := b.item("book_author", "With a hidden book", uuid.Nil, -1)
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, b.item("audiobook", "Gone", gone, -1))
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, b.item("book_author", "Hidden", uuid.Nil, -1))
	b.exec(`DELETE FROM media_items WHERE title = 'Another'`)
	elsewhere := seedLibrary(ctx, t, b.q, "elsewhere-"+uuid.NewString()[:8])
	seedChild(ctx, t, b.q, elsewhere, seedChild(ctx, t, b.q, elsewhere, uuid.Nil, "book_author", "Empty", -1, ""), "book_series", "Empty", -1, "")
	got, err := b.q.ListEmptyBookAuthors(ctx, b.lib)
	want := []uuid.UUID{empty, of, inside, beside, gone}
	byID := func(x, y uuid.UUID) int { return strings.Compare(x.String(), y.String()) }
	slices.SortFunc(got, byID)
	slices.SortFunc(want, byID)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("without a book are %v, %v, want %v", got, err, want)
	}
}

// The file of an audiobook is on another item now. What a user has heard goes along, unless they have heard
// something of that one as well. The history does so in any case.
func TestMoveListening_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	book := b.item("audiobook", "Emma", uuid.Nil, -1)
	chapter, other := b.item("audiobook_chapter", "Emma", book, 1), b.item("audiobook", "Other", uuid.Nil, -1)
	users := make([]uuid.UUID, 3)
	for i := range users {
		user, err := b.q.CreateUser(ctx, gen.CreateUserParams{Username: "u-" + uuid.NewString()[:8]})
		if err != nil {
			t.Fatal(err)
		}
		users[i] = user.ID
	}
	play := func(user, item uuid.UUID, at int64) {
		b.exec(`INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms) VALUES ($1, $2, 'stop', $3, 1000)`, user, item, at)
	}
	play(users[0], book, 100)
	play(users[0], book, 200)
	play(users[1], book, 300)
	play(users[1], chapter, 400)
	play(users[2], other, 500)
	b.exec(`INSERT INTO watch_progress (user_id, media_id, mark_state, marked_at) VALUES ($1, $2, 'watched', NOW())`, users[2], book)
	for _, item := range []uuid.UUID{book, chapter, other} {
		if _, err := b.q.CreateAudiobookBookmark(ctx, gen.CreateAudiobookBookmarkParams{UserID: users[0], BookID: book, ItemID: item, PositionMs: 1, MaxPerBook: 100}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.q.MoveListening(ctx, gen.MoveListeningParams{FromID: book, ToID: chapter}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		what, sql string
		args      []any
		want      string
	}{
		{"events", `SELECT string_agg(media_id::text, ' ' ORDER BY position_ms) FROM watch_events`, nil, strings.Repeat(chapter.String()+" ", 4) + other.String()},
		{"progress of the first user", `SELECT string_agg(media_id || ' ' || position_ms || ' ' || media_type, ', ') FROM watch_progress WHERE user_id = $1`, []any{users[0]}, chapter.String() + " 200 audiobook_chapter"},
		{"progress of one who has heard both", `SELECT string_agg(position_ms || ' ' || media_type, ', ' ORDER BY position_ms) FROM watch_progress WHERE user_id = $1`, []any{users[1]}, "300 audiobook, 400 audiobook_chapter"},
		{"mark", `SELECT string_agg(mark_state, ', ') FROM watch_progress WHERE user_id = $1 AND media_id = $2`, []any{users[2], chapter}, "watched"},
		{"bookmarks", `SELECT count(*) FILTER (WHERE item_id = $1) || ' ' || count(*) FROM audiobook_bookmarks`, []any{chapter}, "2 3"},
	} {
		var got string
		if err := b.pool.QueryRow(ctx, want.sql, want.args...).Scan(&got); err != nil || got != want.want {
			t.Errorf("%s: got %q, %v, want %q", want.what, got, err, want.want)
		}
	}
}

// Pictures that weren't moved stay where they are.
func TestMoveMediaItemArt_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	id := b.item("audiobook", "Emma", uuid.Nil, -1)
	b.exec(`UPDATE media_items SET poster_path = 'a/1', fanart_path = 'a/2', thumb_path = 'a/3', logo_path = 'a/4', banner_path = 'a/5', updated_at = NOW() - interval '1 day' WHERE id = $1`, id)
	path := func(p string) *string { return &p }
	for _, step := range []struct {
		to   gen.MoveMediaItemArtParams
		want string
	}{
		{gen.MoveMediaItemArtParams{PosterPath: path("b/1"), ThumbPath: path("b/3"), BannerPath: path("b/5")}, "b/1 a/2 b/3 a/4 b/5 -"},
		{gen.MoveMediaItemArtParams{FanartPath: path("b/2"), LogoPath: path("b/4"), DiscArtPath: path("b/6")}, "b/1 b/2 b/3 b/4 b/5 b/6"},
	} {
		step.to.ID = id
		if err := b.q.MoveMediaItemArt(ctx, step.to); err != nil {
			t.Fatal(err)
		}
		var got string
		if err := b.pool.QueryRow(ctx, `SELECT concat_ws(' ', poster_path, fanart_path, thumb_path, logo_path, banner_path, COALESCE(disc_art_path, '-')) || CASE WHEN updated_at < NOW() - interval '1 hour' THEN ', but clients keep the old ones' ELSE '' END FROM media_items WHERE id = $1`, id).Scan(&got); err != nil || got != step.want {
			t.Errorf("the pictures are %s, %v, want %s", got, err, step.want)
		}
	}
}

// Items that show a replaced picture change, unless they did so after it was written.
func TestTouchItemsWithArt_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	kids := seedLibrary(ctx, t, b.q, "kids-"+uuid.NewString()[:8])
	now := time.Now()
	ids := map[string]uuid.UUID{}
	add := func(title string, lib uuid.UUID, column, path string) {
		id := seedChild(ctx, t, b.q, lib, uuid.Nil, "movie", title, -1, "")
		b.exec(`UPDATE media_items SET `+column+` = $2, updated_at = $3 WHERE id = $1`, id, path, now.Add(-time.Hour))
		ids[title] = id
	}
	for _, column := range []string{"poster_path", "fanart_path", "thumb_path", "logo_path", "banner_path", "disc_art_path"} {
		add(column, b.lib, column, "Alpha/"+column+".jpg")
	}
	add("shares it", b.lib, "poster_path", "Alpha/poster_path.jpg")
	add("in other letters", b.lib, "poster_path", "alpha/Poster_Path.JPG") // on Windows, that is the same file
	add("another picture", b.lib, "poster_path", "Bravo/poster_path.jpg")
	add("in another library", kids, "poster_path", "Alpha/poster_path.jpg")
	add("deleted", b.lib, "poster_path", "Alpha/poster_path.jpg")
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, ids["deleted"])
	touch := func(when time.Time, paths ...string) (touched []string) {
		t.Helper()
		p := gen.TouchItemsWithArtParams{LibraryID: b.lib, Paths: paths}
		for range paths {
			p.Written = append(p.Written, pgtype.Timestamptz{Time: when, Valid: true})
		}
		b.exec(`UPDATE media_items SET updated_at = $1`, now.Add(-time.Hour))
		n, err := b.q.TouchItemsWithArt(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		for title, id := range ids {
			var is bool
			if err := b.pool.QueryRow(ctx, `SELECT updated_at > $2 FROM media_items WHERE id = $1`, id, now.Add(-time.Minute)).Scan(&is); err != nil {
				t.Fatal(err)
			}
			if is {
				touched = append(touched, title)
			}
		}
		if int(n) != len(touched) {
			t.Errorf("%d items, but %q have changed", n, touched)
		}
		slices.Sort(touched)
		return touched
	}
	sharing := []string{"in other letters", "poster_path", "shares it"}
	if got := touch(now, "Alpha/poster_path.jpg"); !slices.Equal(got, sharing) {
		t.Errorf("got %q, want %q", got, sharing)
	}
	if got := touch(now.Add(-2*time.Hour), "Alpha/poster_path.jpg"); len(got) > 0 {
		t.Errorf("%q changed again, although they did after the picture was written", got)
	}
	all := []string{"banner_path", "disc_art_path", "fanart_path", "in other letters", "logo_path", "poster_path", "shares it", "thumb_path"}
	if got := touch(now, "Alpha/poster_path.jpg", "Alpha/fanart_path.jpg", "Alpha/thumb_path.jpg", "Alpha/logo_path.jpg", "Alpha/banner_path.jpg", "Alpha/disc_art_path.jpg", "nobody/poster.jpg", "Alpha/poster_path.jpg"); !slices.Equal(got, all) {
		t.Errorf("got %q, want %q", got, all)
	}
	if got := touch(now); len(got) > 0 {
		t.Errorf("%q changed for no picture", got)
	}
}

// An audiobook without a file of its own isn't empty as long as it has chapters.
func TestSoftDeleteMediaItemIfAllFilesDeleted_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	with, without, loose := b.item("audiobook", "With chapters", uuid.Nil, -1), b.item("audiobook", "With a hidden one", uuid.Nil, -1), b.item("audiobook", "In one file", uuid.Nil, -1)
	b.item("audiobook_chapter", "One", with, 1)
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, b.item("audiobook_chapter", "One", without, 1))
	file := seedMediaFile(ctx, t, b.q, loose, "/loose.m4b")
	hidden := func(id uuid.UUID) (hidden bool) {
		t.Helper()
		if err := b.q.SoftDeleteMediaItemIfAllFilesDeleted(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := b.pool.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM media_items WHERE id = $1`, id).Scan(&hidden); err != nil {
			t.Fatal(err)
		}
		return hidden
	}
	if hidden(with) || !hidden(without) || hidden(loose) {
		t.Error("only the one without a file and without a chapter is empty")
	}
	b.exec(`UPDATE media_files SET status = 'missing', missing_since = NOW() WHERE id = $1`, file)
	if !hidden(loose) {
		t.Error("its file is missing, and it is still there")
	}
}

// Bookmarks are listed with the book that their chapter is in, whatever it was in when they were made.
func TestListAudiobookBookmarks_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	user, err := b.q.CreateUser(ctx, gen.CreateUserParams{Username: "u-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatal(err)
	}
	emma, end, loose := b.item("audiobook", "Emma", uuid.Nil, -1), b.item("audiobook", "Emma, the End", uuid.Nil, -1), b.item("audiobook", "Loose", uuid.Nil, -1)
	one, two, three := b.item("audiobook_chapter", "One", emma, 1), b.item("audiobook_chapter", "Two", emma, 2), b.item("audiobook_chapter", "Three", emma, 3)
	mark := func(book, item uuid.UUID, at int64) {
		t.Helper()
		if _, err := b.q.CreateAudiobookBookmark(ctx, gen.CreateAudiobookBookmarkParams{UserID: user.ID, BookID: book, ItemID: item, PositionMs: at, MaxPerBook: 100}); err != nil {
			t.Fatal(err)
		}
	}
	mark(emma, three, 1)
	mark(emma, two, 20)
	mark(emma, one, 2)
	mark(emma, two, 3)
	mark(loose, loose, 5)
	mark(loose, loose, 4)
	want := func(book uuid.UUID, want ...int64) {
		t.Helper()
		rows, err := b.q.ListAudiobookBookmarks(ctx, gen.ListAudiobookBookmarksParams{UserID: user.ID, BookID: book})
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, row := range rows {
			got = append(got, row.PositionMs)
		}
		if !slices.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	want(emma, 2, 3, 20, 1)
	b.exec(`UPDATE media_items SET parent_id = $2 WHERE id = $1`, three, end)
	want(emma, 2, 3, 20)
	want(end, 1)
	want(loose, 4, 5)
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, two)
	want(emma, 2)
}
