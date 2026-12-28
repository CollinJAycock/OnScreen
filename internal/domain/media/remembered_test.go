package media

import (
	"context"
	"errors"
	"log/slog"
	"path"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// rememberingQuerier has items that are hidden, as their files are missing, on
// top of the live ones of mockQuerier.
type rememberingQuerier struct {
	*mockQuerier
	hidden     map[uuid.UUID]Item
	restoreErr error
	lists      int // how often the remembered items were read
}

func newRememberingQuerier() *rememberingQuerier {
	return &rememberingQuerier{mockQuerier: newMockQuerier(), hidden: map[uuid.UUID]Item{}}
}

// remember adds a hidden item whose only missing files are these.
func (q *rememberingQuerier) remember(r RememberedItem) uuid.UUID {
	r.ID = uuid.New()
	q.remembered = append(q.remembered, r)
	q.hidden[r.ID] = Item{ID: r.ID, Type: r.Type, Title: r.Title, ParentID: r.ParentID, Index: r.Index}
	for _, p := range r.FilePaths {
		q.fileByPath[p] = File{ID: uuid.New(), MediaItemID: r.ID, FilePath: p, Status: "missing"}
	}
	return r.ID
}

func (q *rememberingQuerier) ListRememberedItems(ctx context.Context, lib uuid.UUID) ([]RememberedItem, error) {
	q.lists++
	return q.mockQuerier.ListRememberedItems(ctx, lib)
}

func (q *rememberingQuerier) RestoreMediaItemAncestry(_ context.Context, id uuid.UUID) error {
	if q.restoreErr != nil {
		return q.restoreErr
	}
	if it, ok := q.hidden[id]; ok {
		q.items[id] = it
		delete(q.hidden, id)
	}
	return nil
}

// lookUp does what the scanner does for these params.
func lookUp(ctx context.Context, svc *Service, p CreateItemParams) (*Item, error) {
	switch p.Type {
	case "movie", "home_video", "book", "photo", "book_author":
		return svc.FindOrCreateItem(ctx, p)
	}
	return svc.FindOrCreateHierarchyItem(ctx, p)
}

// nameAndYear reads "Title (2020).mkv", for a film, and the show of
// "Show/S01E01.mkv".
func nameAndYear(itemType, file string) (string, *int) {
	switch itemType {
	case "movie":
		title, rest, ok := strings.Cut(path.Base(file), " (")
		if !ok || len(rest) < 4 {
			return "", nil
		}
		year := 0
		for _, c := range rest[:4] {
			year = year*10 + int(c-'0')
		}
		return title, &year
	case "show":
		return path.Base(path.Dir(file)), nil
	}
	return "", nil
}

func TestRecall_WhichItem(t *testing.T) {
	n := func(i int) *int { return &i }
	s := func(s string) *string { return &s }
	parent, otherParent := uuid.New(), uuid.New()
	film := func(title string, year *int, files ...string) RememberedItem {
		return RememberedItem{Type: "movie", Title: title, Year: year, FilePaths: append(files, "/films/"+uuid.NewString()+".mkv")}
	}
	below := func(typ, title string, index *int, files ...string) RememberedItem {
		return RememberedItem{Type: typ, ParentID: &parent, Title: title, Index: index, FilePaths: append(files, "/x/"+uuid.NewString()+".mkv")}
	}
	track := func(title string, index, disc *int, files ...string) RememberedItem {
		r := below("track", title, index, files...)
		r.DiscNumber = disc
		return r
	}
	const none = -1
	for _, tc := range []struct {
		name       string
		remembered []RememberedItem
		p          CreateItemParams
		want       int // index into remembered
	}{
		{"film", []RememberedItem{film("Other", n(2020)), film("Film", n(2020))}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, 1},
		{"film, spelled another way", []RememberedItem{film("The Léon: Part Two", n(1994))}, CreateItemParams{Type: "movie", Title: "leon part two", Year: n(1994)}, 0},
		{"film of another year", []RememberedItem{film("Film", n(1984))}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, none},
		{"the year decides", []RememberedItem{film("Film", nil), film("Film", n(2020)), film("Film", n(1984)), film("Film", nil)}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, 1},
		{"no year stored", []RememberedItem{film("Film", nil)}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, 0},
		{"no year in the name", []RememberedItem{film("Film", n(2020))}, CreateItemParams{Type: "movie", Title: "Film"}, 0},
		{"by its original title", []RememberedItem{{Type: "movie", Title: "Spirited Away", OriginalTitle: s("Sen to Chihiro"), FilePaths: []string{"/a"}}}, CreateItemParams{Type: "movie", Title: "Sen to Chihiro"}, 0},
		{"titles in other scripts", []RememberedItem{film("Кино", nil)}, CreateItemParams{Type: "movie", Title: "東京"}, none},
		{"the same title in another script", []RememberedItem{film("東京", nil)}, CreateItemParams{Type: "movie", Title: "東京"}, 0},
		{"titles without a letter", []RememberedItem{film("!!!", nil)}, CreateItemParams{Type: "movie", Title: "???"}, none},
		{"the same title without a letter", []RememberedItem{film("???", nil)}, CreateItemParams{Type: "movie", Title: "???"}, 0},
		{"no title at all", []RememberedItem{film("", nil)}, CreateItemParams{Type: "movie"}, none},
		{"by its TMDB id", []RememberedItem{film("Film", n(2020)), {Type: "movie", Title: "X", TMDBID: n(5), FilePaths: []string{"/a"}}}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020), TMDBID: n(5)}, 1},
		{"another TMDB id", []RememberedItem{{Type: "movie", Title: "Film", Year: n(2020), TMDBID: n(6), FilePaths: []string{"/Film (2020).mkv"}}}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020), TMDBID: n(5)}, none},
		{"by what the missing file was called", []RememberedItem{film("Renamed", n(2019), "/films/Film (2020).mkv")}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, 0},
		{"by what the missing file was called, of another year", []RememberedItem{film("Renamed", n(2019), "/films/Film (1984).mkv")}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, none},
		{"the file's name before the title", []RememberedItem{film("Renamed", n(2020), "/films/Film (2020).mkv"), film("Film", n(2020), "/films/Another (2020).mkv")}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, 0},
		{"the first of equals", []RememberedItem{film("Film", n(2020)), film("Film", n(2020))}, CreateItemParams{Type: "movie", Title: "Film", Year: n(2020)}, 0},
		{"the same file name, but for the extension", []RememberedItem{film("Renamed", nil, "/films/a/movie.avi")}, CreateItemParams{Type: "movie", Title: "movie", FilePath: "/films/a/movie.mkv"}, 0},
		{"that file name in another folder", []RememberedItem{film("Renamed", nil, "/films/a/movie.avi")}, CreateItemParams{Type: "movie", Title: "movie", FilePath: "/films/b/movie.mkv"}, none},
		{"a file name that goes on", []RememberedItem{film("Renamed", nil, "/films/a/movie.part2.avi")}, CreateItemParams{Type: "movie", Title: "movie", FilePath: "/films/a/movie.mkv"}, none},
		{"an item of another type", []RememberedItem{{Type: "show", Title: "Film", FilePaths: []string{"/a"}}}, CreateItemParams{Type: "movie", Title: "Film"}, none},

		{"show", []RememberedItem{{Type: "show", Title: "Show", Year: n(2020), FilePaths: []string{"/tv/x/1.mkv"}}}, CreateItemParams{Type: "show", Title: "Show"}, 0},
		{"show, by what its files were called", []RememberedItem{{Type: "show", Title: "Renamed", FilePaths: []string{"/old/Pilot/1.mkv", "/old/Show/1.mkv"}}}, CreateItemParams{Type: "show", Title: "Show", FolderPath: "/new/Show/"}, 0},
		{"show in the folder of another one", []RememberedItem{{Type: "show", Title: "Show", FilePaths: []string{"/tv/incoming/1.mkv"}}}, CreateItemParams{Type: "show", Title: "Another", FolderPath: "/tv/incoming/"}, none},

		{"home video with the same title", []RememberedItem{{Type: "home_video", Title: "Birthday", FilePaths: []string{"/2023 Birthday.mp4"}}}, CreateItemParams{Type: "home_video", Title: "Birthday", FilePath: "/2024 Birthday.mp4"}, none},
		{"home video with the same name", []RememberedItem{{Type: "home_video", Title: "Emma is five", FilePaths: []string{"/2024 Birthday.mp4"}}}, CreateItemParams{Type: "home_video", Title: "Birthday", FilePath: "/2024 Birthday.mkv"}, 0},
		{"book", []RememberedItem{{Type: "book", Title: "Book", OriginalTitle: s("Author"), FilePaths: []string{"/a"}}}, CreateItemParams{Type: "book", Title: "Book"}, 0},
		{"book about the author of another one", []RememberedItem{{Type: "book", Title: "Book", OriginalTitle: s("Author"), FilePaths: []string{"/a"}}}, CreateItemParams{Type: "book", Title: "Author"}, none},

		{"season", []RememberedItem{below("season", "Season 2", n(2)), below("season", "The Beginning", n(1))}, CreateItemParams{Type: "season", ParentID: &parent, Title: "Season 1", Index: n(1)}, 1},
		{"episode", []RememberedItem{below("episode", "Pilot", n(1)), below("episode", "TBA", n(2))}, CreateItemParams{Type: "episode", ParentID: &parent, Title: "Episode 1", Index: n(1)}, 0},
		{"episode of that title", []RememberedItem{below("episode", "TBA", n(2))}, CreateItemParams{Type: "episode", ParentID: &parent, Title: "TBA", Index: n(3)}, none},
		{"episode without a number", []RememberedItem{below("episode", "TBA", nil)}, CreateItemParams{Type: "episode", ParentID: &parent, Title: "TBA"}, none},
		{"episode of another season", []RememberedItem{below("episode", "Pilot", n(1))}, CreateItemParams{Type: "episode", ParentID: &otherParent, Title: "Pilot", Index: n(1)}, none},
		{"season instead of the episode", []RememberedItem{below("season", "Season 1", n(1))}, CreateItemParams{Type: "episode", ParentID: &parent, Title: "Season 1", Index: n(1)}, none},

		{"track", []RememberedItem{track("Interlude", n(1), n(1)), track("Interlude", n(3), n(1))}, CreateItemParams{Type: "track", ParentID: &parent, Title: "interlude", Index: n(3), DiscNumber: n(1)}, 1},
		{"track of another disc", []RememberedItem{track("Song", n(1), n(2))}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Song", Index: n(1), DiscNumber: n(1)}, none},
		{"track of the first disc, by a file that doesn't say so", []RememberedItem{track("Song", n(1), n(2)), track("Song", n(1), n(1))}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Song", Index: n(1)}, 1},
		{"track without a disc", []RememberedItem{track("Song", n(1), nil)}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Song", Index: n(1), DiscNumber: n(2)}, 0},
		{"track with that number", []RememberedItem{track("Song", n(1), nil)}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Another Song", Index: n(1)}, none},
		{"track with another number", []RememberedItem{track("Song", n(1), nil)}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Song", Index: n(2)}, none},
		{"track without a number, after one with it", []RememberedItem{track("Song", nil, nil), track("Song", n(2), nil)}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Song", Index: n(2)}, 1},
		{"track without a number", []RememberedItem{track("Song", nil, nil)}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Song", Index: n(2)}, 0},
		{"track with an edited title, by its file's name", []RememberedItem{track("Edited", n(1), nil, "/m/01 Song.mp3")}, CreateItemParams{Type: "track", ParentID: &parent, Title: "Song", Index: n(1), FilePath: "/m/01 Song.flac"}, 0},
		{"album", []RememberedItem{below("album", "Album", nil)}, CreateItemParams{Type: "album", ParentID: &parent, Title: "Album", Year: n(2011)}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newRememberingQuerier()
			svc := NewService(q, q, slog.Default())
			ids := []uuid.UUID{}
			for _, r := range tc.remembered {
				ids = append(ids, q.remember(r))
			}
			cache := NewScanCache(0)
			cache.FileTitle = nameAndYear
			got, err := lookUp(WithScanCache(context.Background(), cache), svc, tc.p)
			if err != nil {
				t.Fatal(err)
			}
			at := none
			for i, id := range ids {
				if id == got.ID {
					at = i
				}
			}
			if at != tc.want {
				t.Errorf("got item %d, want %d", at, tc.want)
			}
		})
	}
}

// An item that is there comes first.
func TestRecall_LiveItemFirst(t *testing.T) {
	q := newRememberingQuerier()
	svc := NewService(q, q, slog.Default())
	lib := uuid.New()
	live, err := q.CreateMediaItem(context.Background(), CreateItemParams{LibraryID: lib, Type: "movie", Title: "Film"})
	if err != nil {
		t.Fatal(err)
	}
	q.remember(RememberedItem{Type: "movie", Title: "Film", FilePaths: []string{"/a.mkv"}})
	got, err := svc.FindOrCreateItem(context.Background(), CreateItemParams{LibraryID: lib, Type: "movie", Title: "Film"})
	if err != nil || got.ID != live.ID {
		t.Errorf("got %v, %v, want the live item %v", got, err, live.ID)
	}
}

// The remembered items are read once per scan, and as they are at its start.
func TestRecall_ReadOncePerScan(t *testing.T) {
	q := newRememberingQuerier()
	svc := NewService(q, q, slog.Default())
	first := q.remember(RememberedItem{Type: "movie", Title: "Renamed", FilePaths: []string{"/Film (2020).mkv"}})
	scan := func() context.Context {
		cache := NewScanCache(0)
		cache.FileTitle = nameAndYear
		return WithScanCache(context.Background(), cache)
	}
	year := 2020
	ctx, lib := scan(), uuid.New()
	if err := svc.LoadRemembered(ctx, lib); err != nil {
		t.Fatal(err)
	}
	// The film's own file is back in another place, and the film with it.
	q.items[first] = q.hidden[first]
	q.remembered = nil
	for range 2 {
		got, err := svc.FindOrCreateItem(ctx, CreateItemParams{LibraryID: lib, Type: "movie", Title: "Film", Year: &year})
		if err != nil || got.ID != first {
			t.Errorf("got %v, %v, want the film that is back, %v", got, err, first)
		}
	}
	for _, title := range []string{"A", "B", "C"} {
		if _, err := svc.FindOrCreateItem(ctx, CreateItemParams{LibraryID: lib, Type: "movie", Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	if q.lists != 1 {
		t.Errorf("read %d times, want once", q.lists)
	}
	if _, err := svc.FindOrCreateItem(scan(), CreateItemParams{LibraryID: lib, Type: "movie", Title: "D"}); err != nil || q.lists != 2 {
		t.Errorf("read %d times (%v), want once more for another scan", q.lists, err)
	}
	if _, err := svc.FindOrCreateItem(ctx, CreateItemParams{LibraryID: uuid.New(), Type: "movie", Title: "E"}); err != nil || q.lists != 3 {
		t.Errorf("read %d times (%v), want once more for another library", q.lists, err)
	}
}

// If they can't be read, no new item is made: it would take the place of one
// that the library remembers. The next file tries again.
func TestRecall_ReadFails(t *testing.T) {
	for _, p := range []CreateItemParams{{Type: "movie", Title: "Film"}, {Type: "show", Title: "Film"}} {
		q := newRememberingQuerier()
		svc := NewService(q, q, slog.Default())
		id := q.remember(RememberedItem{Type: p.Type, Title: "Film", FilePaths: []string{"/a.mkv"}})
		ctx := WithScanCache(context.Background(), NewScanCache(0))
		q.rememberedErr = errors.New("connection lost")
		if err := svc.LoadRemembered(ctx, uuid.Nil); !errors.Is(err, q.rememberedErr) {
			t.Errorf("%s: LoadRemembered says %v", p.Type, err)
		}
		if got, err := lookUp(ctx, svc, p); !errors.Is(err, q.rememberedErr) || len(q.items) != 0 {
			t.Errorf("%s: got %v, %v and %d items, want the error and no item", p.Type, got, err, len(q.items))
		}
		q.rememberedErr = nil
		if got, err := lookUp(ctx, svc, p); err != nil || got.ID != id {
			t.Errorf("%s: got %v, %v, want the remembered item", p.Type, got, err)
		}
	}
}

func TestRecall_NotAfterAll(t *testing.T) {
	conflict := &pgconn.PgError{Code: "23505", ConstraintName: "idx_media_items_library_type_title_year"}
	for _, tc := range []struct {
		name    string
		change  func(q *rememberingQuerier)
		wantErr bool
	}{
		{"it was deleted in the app meanwhile", func(q *rememberingQuerier) { q.fileByPath = map[string]File{} }, false},
		{"its file is on another item by now", func(q *rememberingQuerier) {
			for p, f := range q.fileByPath {
				f.Status = "active"
				q.fileByPath[p] = f
			}
		}, false},
		{"something else has its place", func(q *rememberingQuerier) { q.restoreErr = conflict }, false},
		{"the database is away", func(q *rememberingQuerier) { q.restoreErr = errors.New("connection lost") }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newRememberingQuerier()
			svc := NewService(q, q, slog.Default())
			id := q.remember(RememberedItem{Type: "movie", Title: "Film", FilePaths: []string{"/a.mkv", "/b.mkv"}})
			cache := NewScanCache(0)
			cache.OnRecall = func(context.Context, *Item) { t.Error("told of an item that isn't back") }
			ctx := WithScanCache(context.Background(), cache)
			if err := svc.LoadRemembered(ctx, uuid.Nil); err != nil {
				t.Fatal(err)
			}
			tc.change(q)
			got, err := svc.FindOrCreateItem(ctx, CreateItemParams{Type: "movie", Title: "Film"})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tc.wantErr)
			}
			if err == nil && got.ID == id {
				t.Error("the item is back")
			}
			if _, hidden := q.hidden[id]; !hidden {
				t.Error("the item isn't hidden any more")
			}
			if tc.wantErr && len(q.items) != 0 {
				t.Error("a new item was made")
			}
		})
	}
}

// Two files with one title aren't one video: what the first one was found to be
// says nothing about the second.
func TestRecall_NextFileOfThatTitle(t *testing.T) {
	q := newRememberingQuerier()
	svc := NewService(q, q, slog.Default())
	id := q.remember(RememberedItem{Type: "home_video", Title: "Emma is five", FilePaths: []string{"/2023 Birthday.mp4"}})
	ctx := WithScanCache(context.Background(), NewScanCache(0))
	for i, file := range []string{"/2023 Birthday.mkv", "/2024 Birthday.mkv"} {
		got, err := svc.FindOrCreateItem(ctx, CreateItemParams{Type: "home_video", Title: "Birthday", FilePath: file})
		if err != nil {
			t.Fatal(err)
		}
		if want := i == 0; (got.ID == id) != want {
			t.Errorf("%s is on the remembered item: %v, want %v", file, got.ID == id, want)
		}
	}
}

// The scan hears of an item that is back, before anybody works with it.
func TestRecall_TellsTheScan(t *testing.T) {
	q := newRememberingQuerier()
	svc := NewService(q, q, slog.Default())
	id := q.remember(RememberedItem{Type: "movie", Title: "Film", FilePaths: []string{"/a.mkv"}})
	cache, told := NewScanCache(0), 0
	cache.OnRecall = func(_ context.Context, item *Item) {
		told++
		if item.ID != id {
			t.Errorf("told of %v, want %v", item.ID, id)
		}
		item.Title = "changed"
	}
	ctx := WithScanCache(context.Background(), cache)
	for i := range 2 {
		got, err := svc.FindOrCreateItem(ctx, CreateItemParams{Type: "movie", Title: "Film"})
		if err != nil || got.ID != id {
			t.Fatalf("got %v, %v", got, err)
		}
		if i == 0 && got.Title != "changed" {
			t.Error("the caller doesn't have what the scan changed")
		}
	}
	if told != 1 {
		t.Errorf("told %d times, want once", told)
	}
}

func TestRecall_NoPhotos(t *testing.T) {
	q := newRememberingQuerier()
	svc := NewService(q, q, slog.Default())
	id := q.remember(RememberedItem{Type: "photo", Title: "IMG 0001", FilePaths: []string{"/2023/IMG_0001.jpg"}})
	got, err := svc.FindOrCreateItem(context.Background(), CreateItemParams{Type: "photo", Title: "IMG 0001"})
	if err != nil || got.ID == id {
		t.Errorf("got %v, %v, want a new item", got, err)
	}
}
