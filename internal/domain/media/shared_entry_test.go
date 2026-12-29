package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// oneEach is a library that has every title and number once, as the unique indexes
// have it, and lists the items below a parent in their order.
type oneEach struct {
	*mockQuerier
	order []uuid.UUID
}

func (q *oneEach) add(it Item) uuid.UUID {
	it.ID = uuid.New()
	q.items[it.ID] = it
	q.order = append(q.order, it.ID)
	return it.ID
}

var errTaken = &pgconn.PgError{Code: "23505", ConstraintName: "idx_media_items_library_type_title_year"}

func (q *oneEach) CreateMediaItem(ctx context.Context, p CreateItemParams) (Item, error) {
	for _, it := range q.items {
		if it.Type == p.Type && p.ParentID == nil && it.ParentID == nil && it.Title == p.Title {
			return Item{}, errTaken
		}
	}
	it, err := q.mockQuerier.CreateMediaItem(ctx, p)
	q.order = append(q.order, it.ID)
	return it, err
}

func (q *oneEach) ListMediaItemChildren(_ context.Context, parent uuid.UUID) (out []Item, err error) {
	for _, id := range q.order {
		if it := q.items[id]; it.ParentID != nil && *it.ParentID == parent {
			out = append(out, it)
		}
	}
	return out, nil
}

// With one title and two numbers they are two items.
func TestFindOrCreateHierarchyItem_OneTitleTwoNumbers(t *testing.T) {
	n := func(i int) *int { return &i }
	parent, season := uuid.New(), uuid.New()
	track := func(title string, index, disc *int) Item {
		return Item{Type: "track", ParentID: &parent, Title: title, Index: index, DiscNumber: disc}
	}
	const none, former = -1, 0
	for _, tc := range []struct {
		name     string
		siblings []Item
		p        CreateItemParams
		known    bool // the file is on the first sibling
		want     int  // index into siblings
	}{
		{"a song of that title with another number", []Item{track("Interlude", n(3), nil)}, CreateItemParams{Type: "track", Title: "Interlude", Index: n(7)}, false, none},
		{"with that number", []Item{track("Interlude", n(3), nil), track("Interlude", n(7), nil)}, CreateItemParams{Type: "track", Title: "Interlude", Index: n(7)}, false, 1},
		{"without a number", []Item{track("Interlude", n(3), nil), track("Interlude", nil, nil)}, CreateItemParams{Type: "track", Title: "Interlude", Index: n(7)}, false, 1},
		{"by a file without a number", []Item{track("Interlude", n(3), nil), track("Interlude", n(7), nil)}, CreateItemParams{Type: "track", Title: "Interlude"}, false, 0},
		{"an edition with another order", []Item{track("Alpha", n(1), nil), track("Beta", n(2), nil)}, CreateItemParams{Type: "track", Title: "Beta", Index: n(1)}, false, 1},
		{"the same, the other way round", []Item{track("Alpha", n(1), nil), track("Beta", n(2), nil)}, CreateItemParams{Type: "track", Title: "Alpha", Index: n(2)}, false, 0},
		{"a song with another title", []Item{track("Alpha", n(1), nil)}, CreateItemParams{Type: "track", Title: "Alpha (Remastered)", Index: n(1)}, false, 0},
		{"another disc", []Item{track("Interlude", n(3), n(1))}, CreateItemParams{Type: "track", Title: "Interlude", Index: n(3), DiscNumber: n(2)}, false, none},
		{"the number was corrected", []Item{track("Song", n(5), nil)}, CreateItemParams{Type: "track", Title: "Song", Index: n(6)}, true, former},
		{"the number was corrected, and another song has it", []Item{track("Song", n(5), nil), track("Another", n(6), nil)}, CreateItemParams{Type: "track", Title: "Song", Index: n(6)}, true, former},
		{"the number was corrected, and another one of that title came first", []Item{track("Song", n(5), nil), track("Song", n(4), nil)}, CreateItemParams{Type: "track", Title: "Song", Index: n(6)}, true, former},
		{"title and number were corrected", []Item{track("Song", n(5), nil)}, CreateItemParams{Type: "track", Title: "Another", Index: n(6)}, true, none},
		{"the title was corrected, and there is no number", []Item{track("Song", nil, nil)}, CreateItemParams{Type: "track", Title: "Another"}, true, former},
		{"the same, and there is a song of that title", []Item{track("Song", nil, nil), track("Another", n(6), nil)}, CreateItemParams{Type: "track", Title: "Another"}, true, 1},
		{"another title, and there is no number", []Item{track("Song", nil, nil)}, CreateItemParams{Type: "track", Title: "Another"}, false, none},

		{"an episode called like its neighbour's number", []Item{{Type: "episode", ParentID: &parent, Title: "Episode 3", Index: n(1)}}, CreateItemParams{Type: "episode", Title: "Episode 3", Index: n(3)}, false, none},
		{"the same, and the neighbour is there", []Item{{Type: "episode", ParentID: &parent, Title: "Episode 3", Index: n(1)}, {Type: "episode", ParentID: &parent, Title: "The Third", Index: n(3)}}, CreateItemParams{Type: "episode", Title: "Episode 3", Index: n(3)}, false, 1},
		{"a season called like another one", []Item{{Type: "season", ParentID: &parent, Title: "Season 2", Index: n(1)}}, CreateItemParams{Type: "season", Title: "Season 2", Index: n(2)}, false, none},

		{"a chapter with another number", []Item{{Type: "audiobook_chapter", ParentID: &parent, Title: "Interlude", Index: n(3)}}, CreateItemParams{Type: "audiobook_chapter", Title: "Interlude", Number: n(7)}, false, none},
		{"a chapter with that number", []Item{{Type: "audiobook_chapter", ParentID: &parent, Title: "Interlude", Index: n(3)}}, CreateItemParams{Type: "audiobook_chapter", Title: "Interlude", Number: n(3)}, false, 0},
		{"another chapter with that number", []Item{{Type: "audiobook_chapter", ParentID: &parent, Title: "Interlude", Index: n(3)}}, CreateItemParams{Type: "audiobook_chapter", Title: "The Road", Number: n(3)}, false, none},
		{"a chapter whose number was corrected", []Item{{Type: "audiobook_chapter", ParentID: &parent, Title: "The Road", Index: n(3)}}, CreateItemParams{Type: "audiobook_chapter", Title: "The Road", Number: n(4)}, true, former},
		{"a chapter with a number that another one has", []Item{{Type: "audiobook_chapter", ParentID: &parent, Title: "The Road", Index: n(3)}, {Type: "audiobook_chapter", ParentID: &parent, Title: "Home", Index: n(4)}}, CreateItemParams{Type: "audiobook_chapter", Title: "The Road", Number: n(4)}, false, none},

		{"an item of another parent", []Item{{Type: "track", ParentID: &season, Title: "Song", Index: n(1)}}, CreateItemParams{Type: "track", Title: "Song", Index: n(1)}, false, none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &oneEach{mockQuerier: newMockQuerier()}
			svc := NewService(q, q, slog.Default())
			var ids []uuid.UUID
			for _, it := range tc.siblings {
				ids = append(ids, q.add(it))
			}
			tc.p.ParentID = &parent
			if tc.known {
				tc.p.FormerItem = &ids[0]
			}
			ctx := WithScanCache(context.Background(), NewScanCache(0))
			for range 2 { // from the database, and from the scan's cache
				got, err := svc.FindOrCreateHierarchyItem(ctx, tc.p)
				if err != nil {
					t.Fatal(err)
				}
				if at := slices.Index(ids, got.ID); at != tc.want {
					t.Errorf("got item %d, want %d", at, tc.want)
				}
			}
		})
	}
}

// The item that a file was on comes before another one of that title.
func TestFindOrCreateHierarchyItem_FormerItemFirst(t *testing.T) {
	n := func(i int) *int { return &i }
	parent := uuid.New()
	q := &oneEach{mockQuerier: newMockQuerier()}
	q.add(Item{Type: "track", ParentID: &parent, Title: "Interlude", Index: n(3)})
	former := q.add(Item{Type: "track", ParentID: &parent, Title: "Interlude", Index: n(5)})
	q.add(Item{Type: "track", ParentID: &parent, Title: "Interlude", Index: n(8)})
	got, err := NewService(q, q, slog.Default()).FindOrCreateHierarchyItem(context.Background(),
		CreateItemParams{Type: "track", ParentID: &parent, Title: "Interlude", Index: n(6), FormerItem: &former})
	if err != nil || got.ID != former {
		t.Errorf("got %+v, %v, want the item it was on", got, err)
	}
}

// An episode that was on another show takes its item along, if it is this one.
func TestFindOrCreateHierarchyItem_EpisodeOfAnotherShow(t *testing.T) {
	n := func(i int) *int { return &i }
	from, to := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name  string
		item  Item
		there bool // the season has that episode already
		want  bool
	}{
		{"alone on its item", Item{Type: "episode", ParentID: &from, Title: "Of the other show", Index: n(2)}, false, true},
		{"its own show has it", Item{Type: "episode", ParentID: &from, Title: "Of the other show", Index: n(2)}, true, false},
		{"on an episode with another number", Item{Type: "episode", ParentID: &from, Title: "Of the other show", Index: n(3)}, false, false},
		{"on something else", Item{Type: "movie", Title: "Of the other show", Index: n(2)}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &oneEach{mockQuerier: newMockQuerier()}
			svc := NewService(q, q, slog.Default())
			former, there := q.add(tc.item), uuid.Nil
			if tc.there {
				there = q.add(Item{Type: "episode", ParentID: &to, Title: "The Second", Index: n(2)})
			}
			got, err := svc.FindOrCreateHierarchyItem(context.Background(), CreateItemParams{Type: "episode", ParentID: &to, Title: "Episode 2", Index: n(2), FormerItem: &former})
			if err != nil {
				t.Fatal(err)
			}
			if (got.ID == former) != tc.want || tc.there && got.ID != there {
				t.Errorf("got %+v, want the old item: %v", got, tc.want)
			}
			if *got.ParentID != to || !tc.there && got.Title != "Episode 2" {
				t.Errorf("got %+v, want it in the new season without the old title", got)
			}
			if !tc.want && q.items[former].Title != "Of the other show" {
				t.Error("the old item was changed")
			}
		})
	}
	t.Run("deleted meanwhile", func(t *testing.T) {
		q := &oneEach{mockQuerier: newMockQuerier()}
		id := uuid.New()
		got, err := NewService(q, q, slog.Default()).FindOrCreateHierarchyItem(context.Background(), CreateItemParams{Type: "episode", ParentID: &to, Title: "Episode 2", Index: n(2), FormerItem: &id})
		if err != nil || got.ID == id {
			t.Errorf("got %v, %v, want a new item", got, err)
		}
	})
}

// videoLibrary has home videos whose files are named "2024-05-01 Title.mp4".
type videoLibrary struct {
	*oneEach
	svc   *Service
	cache *ScanCache
	ctx   context.Context
}

func videoKey(itemType, file string) string {
	if itemType != "home_video" {
		return ""
	}
	return strings.TrimSuffix(path.Base(file), path.Ext(file))
}

func newVideoLibrary() *videoLibrary {
	l := &videoLibrary{oneEach: &oneEach{mockQuerier: newMockQuerier()}, cache: NewScanCache(0)}
	l.svc = NewService(l, l, slog.Default())
	l.cache.FileKey = videoKey
	l.cache.FileTitle = func(itemType, file string) (string, *int) {
		_, title, _ := strings.Cut(videoKey(itemType, file), " ")
		return title, nil
	}
	l.ctx = WithScanCache(context.Background(), l.cache)
	return l
}

// video adds a home video that the library has.
func (l *videoLibrary) video(title string, files ...string) uuid.UUID {
	id := l.add(Item{Type: "home_video", Title: title})
	l.live = append(l.live, RememberedItem{ID: id, Type: "home_video", FilePaths: files})
	return id
}

func (l *videoLibrary) find(t *testing.T, file string, change ...func(p *CreateItemParams)) *Item {
	t.Helper()
	date, title, _ := strings.Cut(videoKey("home_video", file), " ")
	p := CreateItemParams{Type: "home_video", Title: title, SortTitle: strings.ToLower(title), FilePath: file, FileKey: date + " " + title, OtherTitles: []string{title + " · " + date}}
	for _, c := range change {
		c(&p)
	}
	got, err := l.svc.FindOrCreateItem(l.ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// unreadable doesn't say which videos it has.
type unreadable struct {
	*videoLibrary
	err error
}

func (q unreadable) ListItemFilePaths(context.Context, uuid.UUID, string) ([]RememberedItem, error) {
	return nil, q.err
}

// A home video is known by its file, not by its title.
func TestHomeVideo_WhichItem(t *testing.T) {
	hash := "content"
	for _, tc := range []struct {
		name  string
		setUp func(l *videoLibrary, id uuid.UUID, p *CreateItemParams)
		file  string
		want  bool // the video "/2023 Christmas.mp4"
	}{
		{"another year", nil, "/2024 Christmas.mp4", false},
		{"another format", nil, "/2023 Christmas.mkv", true},
		{"a copy in another folder", nil, "/smaller/2023 Christmas.mp4", true},
		{"its own file, whatever it is called", func(_ *videoLibrary, id uuid.UUID, p *CreateItemParams) { p.FormerItem = &id }, "/2024 Birthday.mp4", true},
		{"a file whose item was deleted", func(_ *videoLibrary, _ uuid.UUID, p *CreateItemParams) { gone := uuid.New(); p.FormerItem = &gone }, "/2024 Birthday.mp4", false},
		{"a file that was on something else", func(l *videoLibrary, _ uuid.UUID, p *CreateItemParams) {
			film := l.add(Item{Type: "movie", Title: "Film"})
			p.FormerItem = &film
		}, "/2023 Christmas.mkv", true},
		{"the name of a file that doesn't belong there", func(l *videoLibrary, _ uuid.UUID, _ *CreateItemParams) {
			l.cache.Misfiled = func(path string) bool { return path == "/2023 Christmas.mp4" }
		}, "/2023 Christmas.mkv", false},
		{"the video was deleted during the scan", func(l *videoLibrary, id uuid.UUID, _ *CreateItemParams) {
			if _, err := l.cache.liveItems(l.ctx, uuid.Nil, "home_video", l.ListItemFilePaths); err != nil {
				panic(err)
			}
			delete(l.items, id)
		}, "/2023 Christmas.mkv", false},

		{"the same content", func(l *videoLibrary, id uuid.UUID, p *CreateItemParams) {
			p.FileHash, l.filesByHash[hash] = &hash, []File{{MediaItemID: id, FilePath: "/2023 Christmas.mp4", Status: "active"}}
		}, "/2024 Christmas.mp4", true},
		{"the same content under another title", func(l *videoLibrary, id uuid.UUID, p *CreateItemParams) {
			p.FileHash, l.filesByHash[hash] = &hash, []File{{MediaItemID: id, FilePath: "/2023 Christmas.mp4", Status: "active"}}
		}, "/2024 Birthday.mp4", false},
		{"the same content, of a file that is missing", func(l *videoLibrary, id uuid.UUID, p *CreateItemParams) {
			p.FileHash, l.filesByHash[hash] = &hash, []File{{MediaItemID: id, FilePath: "/2023 Christmas.mp4", Status: "missing"}}
		}, "/2024 Christmas.mp4", false},
		{"its own content", func(l *videoLibrary, id uuid.UUID, p *CreateItemParams) {
			p.FileHash, l.filesByHash[hash] = &hash, []File{{MediaItemID: id, FilePath: "/2024 Christmas.mp4", Status: "active"}}
		}, "/2024 Christmas.mp4", false},
		{"the same content, of a file that doesn't belong there", func(l *videoLibrary, id uuid.UUID, p *CreateItemParams) {
			p.FileHash, l.filesByHash[hash] = &hash, []File{{MediaItemID: id, FilePath: "/2023 Christmas.mp4", Status: "active"}}
			l.cache.Misfiled = func(path string) bool { return path == "/2023 Christmas.mp4" }
		}, "/2024 Christmas.mp4", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newVideoLibrary()
			id := l.video("Christmas", "/2023 Christmas.mp4")
			got := l.find(t, tc.file, func(p *CreateItemParams) {
				if tc.setUp != nil {
					tc.setUp(l, id, p)
				}
			})
			if (got.ID == id) != tc.want {
				t.Errorf("got %q (the video that is there: %v), want %v", got.Title, got.ID == id, tc.want)
			}
		})
	}
	t.Run("one was deleted during the scan, and another one is there", func(t *testing.T) {
		l := newVideoLibrary()
		first, second := l.video("Christmas", "/2023 Christmas.mp4"), l.video("Christmas · 2023", "/x/2023 Christmas.mp4")
		if _, err := l.cache.liveItems(l.ctx, uuid.Nil, "home_video", l.ListItemFilePaths); err != nil {
			t.Fatal(err)
		}
		delete(l.items, first)
		if got := l.find(t, "/2023 Christmas.mkv"); got.ID != second {
			t.Errorf("got %q, want the one that is there", got.Title)
		}
	})
	t.Run("if the videos can't be read, none is made", func(t *testing.T) {
		q := unreadable{newVideoLibrary(), errors.New("connection lost")}
		p := CreateItemParams{Type: "home_video", Title: "Christmas", FileKey: "2024 Christmas"}
		if got, err := NewService(q, q, slog.Default()).FindOrCreateItem(q.ctx, p); !errors.Is(err, q.err) || len(q.items) != 0 {
			t.Errorf("got %v, %v, want the error and no item", got, err)
		}
	})
}

// A second home video of one title gets another one.
func TestHomeVideo_Titles(t *testing.T) {
	l := newVideoLibrary()
	l.video("Christmas", "/2022 Christmas.mp4")
	l.remembered = []RememberedItem{{ID: uuid.New(), Type: "home_video", Title: "Birthday", FilePaths: []string{"/2022 Birthday.mp4"}},
		{ID: uuid.New(), Type: "book", Title: "Beach", FilePaths: []string{"/Beach.cbz"}}}
	for _, tc := range []struct{ file, title, sort string }{
		{"/2023 Christmas.mp4", "Christmas · 2023", "christmas · 2023"},
		{"/2023 Christmas.mkv", "Christmas · 2023", "christmas · 2023"}, // the same video
		{"/2024 Christmas.mp4", "Christmas · 2024", "christmas · 2024"},
		{"/2024 Birthday.mp4", "Birthday · 2024", "birthday · 2024"}, // the missing one can be back
		{"/2024 Beach.mp4", "Beach", "beach"},
	} {
		if got := l.find(t, tc.file); got.Title != tc.title || got.SortTitle != tc.sort {
			t.Errorf("%s: %q, sorted as %q; want %q, %q", tc.file, got.Title, got.SortTitle, tc.title, tc.sort)
		}
	}
	for i := 2; i <= 4; i++ {
		got := l.find(t, fmt.Sprintf("/%d/2023 Christmas.mp4", i), func(p *CreateItemParams) { p.FileKey = fmt.Sprint("another ", i) })
		if want := fmt.Sprintf("Christmas · 2023 (%d)", i); got.Title != want || got.SortTitle != strings.ToLower(want) {
			t.Errorf("%q, sorted as %q; want %q", got.Title, got.SortTitle, want)
		}
	}
	if got := l.find(t, "/5/2023 Christmas.mp4", func(p *CreateItemParams) { p.FileKey, p.OtherTitles = "yet another", nil }); got.Title != "Christmas (2)" {
		t.Errorf("without another title: %q, want a number", got.Title)
	}

	// Outside of a scan, nothing is remembered between two files.
	l.ctx = context.Background()
	if a, b := l.find(t, "/2025 Christmas.mp4"), l.find(t, "/2026 Christmas.mp4"); a.Title != "Christmas · 2025" || b.Title != "Christmas · 2026" {
		t.Errorf("without a scan: %q and %q", a.Title, b.Title)
	}
}

// An older scan has made an entry for a video that it couldn't store. That one gets it.
func TestHomeVideo_EntryWithoutAFile(t *testing.T) {
	day := func(d int) *time.Time { at := time.Date(2024, 12, d, 23, 30, 0, 0, time.Local); return &at }
	for _, tc := range []struct {
		name   string
		change func(l *videoLibrary, left *Item, p *CreateItemParams)
		want   bool
	}{
		{"of this video", nil, true},
		{"of another day", func(_ *videoLibrary, left *Item, _ *CreateItemParams) { left.OriginallyAvailableAt = day(25) }, false},
		{"without a day", func(_ *videoLibrary, left *Item, _ *CreateItemParams) { left.OriginallyAvailableAt = nil }, false},
		{"for a video without a day", func(_ *videoLibrary, _ *Item, p *CreateItemParams) { p.OriginallyAvailableAt = nil }, false},
		{"that was made just now", func(_ *videoLibrary, left *Item, _ *CreateItemParams) { left.CreatedAt = time.Now() }, false},
		{"with a file after all", func(l *videoLibrary, left *Item, _ *CreateItemParams) {
			l.files[left.ID] = []File{{ID: uuid.New(), MediaItemID: left.ID, FilePath: "/x.mp4", Status: "active"}}
		}, false},
	} {
		for _, scan := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, in a scan %v", tc.name, scan), func(t *testing.T) {
				l := newVideoLibrary()
				if !scan {
					l.ctx = context.Background()
				}
				id := l.add(Item{Type: "home_video", Title: "Christmas", OriginallyAvailableAt: day(24), CreatedAt: time.Now().Add(-2 * time.Hour)})
				got := l.find(t, "/2024 Christmas.mp4", func(p *CreateItemParams) {
					p.OriginallyAvailableAt = day(24)
					if left := l.items[id]; tc.change != nil {
						tc.change(l, &left, p)
						l.items[id] = left
					}
				})
				if (got.ID == id) != tc.want {
					t.Errorf("got %q, that entry: %v, want %v", got.Title, got.ID == id, tc.want)
				}
			})
		}
	}
	t.Run("for the first of two videos", func(t *testing.T) {
		l := newVideoLibrary()
		id := l.add(Item{Type: "home_video", Title: "Christmas", OriginallyAvailableAt: day(24)})
		at := func(p *CreateItemParams) { p.OriginallyAvailableAt = day(24) }
		first, second, again := l.find(t, "/2023 Christmas.mp4", at), l.find(t, "/2024 Christmas.mp4", at), l.find(t, "/2023 Christmas.mkv", at)
		if first.ID != id || second.ID == id || again.ID != id {
			t.Errorf("got %q, %q and %q, want the entry for the first one, in both formats", first.Title, second.Title, again.Title)
		}
	})
}

// createFails refuses every new item.
type createFails struct {
	*videoLibrary
	err   error
	tries int
}

func (q *createFails) CreateMediaItem(context.Context, CreateItemParams) (Item, error) {
	q.tries++
	return Item{}, q.err
}

func TestHomeVideo_NoTitleLeft(t *testing.T) {
	for _, tc := range []struct {
		err   error
		tries int
	}{{errTaken, maxOtherTitles + 1}, {errors.New("connection lost"), 1}} {
		q := &createFails{videoLibrary: newVideoLibrary(), err: tc.err}
		_, err := NewService(q, q, slog.Default()).FindOrCreateItem(q.ctx, CreateItemParams{Type: "home_video", Title: "Christmas", FileKey: "2024 Christmas"})
		if !errors.Is(err, tc.err) || q.tries != tc.tries {
			t.Errorf("%v: got %v after %d tries, want it after %d", tc.err, err, q.tries, tc.tries)
		}
	}
}

// titleTaken has another item of every title.
type titleTaken struct{ *mockQuerier }

func (titleTaken) UpdateMediaItemTitle(context.Context, uuid.UUID, string, string) error {
	return errTaken
}

func TestUpdateItemTitle_Taken(t *testing.T) {
	q := titleTaken{newMockQuerier()}
	if err := NewService(q, q, slog.Default()).UpdateItemTitle(context.Background(), uuid.New(), "Film", "film"); !errors.Is(err, ErrConflict) {
		t.Errorf("got %v, want ErrConflict", err)
	}
}

// A file that doesn't belong on an item doesn't hand the item over when it is
// replaced.
func TestTakeOver_MisfiledFile(t *testing.T) {
	for _, misfiled := range []bool{false, true} {
		q := newMockQuerier()
		svc := NewService(q, q, slog.Default())
		id := uuid.New()
		q.items[id] = Item{ID: id, Type: "book", Title: "Batman 01"}
		q.live = []RememberedItem{{ID: id, Type: "book", FilePaths: []string{"/Batman 01.cbz", "/Superman 01.cbz"}}}
		cache := NewScanCache(0)
		cache.FileTitle = func(_, file string) (string, *int) { return strings.TrimSuffix(path.Base(file), path.Ext(file)), nil }
		cache.FileGone = func(_ context.Context, path string) bool { return path == "/Superman 01.cbz" }
		cache.Misfiled = func(path string) bool { return misfiled && path == "/Superman 01.cbz" }
		got, err := svc.FindOrCreateItem(WithScanCache(context.Background(), cache), CreateItemParams{Type: "book", Title: "Superman 01", FilePath: "/new/Superman 01.cbz"})
		if err != nil || (got.ID == id) == misfiled {
			t.Errorf("misfiled %v: got %+v, %v", misfiled, got, err)
		}
	}
}

// A chapter that is remembered is known by its number as well.
func TestRecall_ChapterNumber(t *testing.T) {
	n := func(i int) *int { return &i }
	parent := uuid.New()
	q := newRememberingQuerier()
	svc := NewService(q, q, slog.Default())
	third := q.remember(RememberedItem{Type: "audiobook_chapter", ParentID: &parent, Title: "Interlude", Index: n(3), FilePaths: []string{"/3.mp3"}})
	seventh := q.remember(RememberedItem{Type: "audiobook_chapter", ParentID: &parent, Title: "Interlude", Index: n(7), FilePaths: []string{"/7.mp3"}})
	ctx := WithScanCache(context.Background(), NewScanCache(0))
	for number, want := range map[int]uuid.UUID{7: seventh, 3: third} {
		if got, err := svc.FindOrCreateHierarchyItem(ctx, CreateItemParams{Type: "audiobook_chapter", ParentID: &parent, Title: "Interlude", Number: &number}); err != nil || got.ID != want {
			t.Errorf("%d: got %v, %v, want the remembered one", number, got, err)
		}
	}
	if got, err := svc.FindOrCreateHierarchyItem(ctx, CreateItemParams{Type: "audiobook_chapter", ParentID: &parent, Title: "Interlude", Number: n(9)}); err != nil || got.ID == third || got.ID == seventh {
		t.Errorf("another number: got %v, %v, want a new one", got, err)
	}
}
