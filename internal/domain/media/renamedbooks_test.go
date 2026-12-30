package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// chapterShelf is a library of audiobooks. As in the database, two chapters of a book can't have the same
// number.
type chapterShelf struct {
	*mockQuerier
	renamed bool           // IsBookRenamed
	fails   map[string]int // how many calls of a method go well before one fails; the others always do
	hidden  []uuid.UUID
	heard   [][2]uuid.UUID // MoveListening
	below   []string       // ListFilePathsBelow
}

var errShelf = errors.New("connection lost")

func (q *chapterShelf) fail(method string) error {
	left, ok := q.fails[method]
	if !ok {
		return nil
	}
	q.fails[method]--
	if left > 0 {
		return nil
	}
	return errShelf
}

func (q *chapterShelf) add(kind, title string, parent *uuid.UUID, number int) uuid.UUID {
	item := Item{ID: uuid.New(), Type: kind, Title: title, SortTitle: strings.ToLower(title), ParentID: parent}
	if number > 0 {
		item.Index = &number
	}
	q.items[item.ID] = item
	return item.ID
}

func (q *chapterShelf) GetMediaItem(ctx context.Context, id uuid.UUID) (Item, error) {
	if err := q.fail("get"); err != nil {
		return Item{}, err
	}
	return q.mockQuerier.GetMediaItem(ctx, id)
}

func (q *chapterShelf) ListMediaItemChildren(ctx context.Context, parent uuid.UUID) ([]Item, error) {
	if err := q.fail("list"); err != nil {
		return nil, err
	}
	return q.mockQuerier.ListMediaItemChildren(ctx, parent)
}

func (q *chapterShelf) IsBookRenamed(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return q.renamed, q.fail("asked")
}

// put stores an item, unless its number is taken.
func (q *chapterShelf) put(item Item) error {
	for _, other := range q.items {
		if other.ID != item.ID && other.Index != nil && item.Index != nil && *other.Index == *item.Index && sameID(other.ParentID, item.ParentID) {
			return &pgconn.PgError{Code: "23505", ConstraintName: "idx_media_items_parent_type_index"}
		}
	}
	q.items[item.ID] = item
	return nil
}

func sameID(a, b *uuid.UUID) bool { return a == b || a != nil && b != nil && *a == *b }

func (q *chapterShelf) SetTrackNumber(_ context.Context, id uuid.UUID, number, _ *int) error {
	if err := q.fail("number"); err != nil {
		return err
	}
	item := q.items[id]
	item.Index = number
	return q.put(item)
}

func (q *chapterShelf) ReparentMediaItem(_ context.Context, id uuid.UUID, parent *uuid.UUID) error {
	if err := q.fail("move"); err != nil {
		return err
	}
	item := q.items[id]
	item.ParentID = parent
	return q.put(item)
}

func (q *chapterShelf) ReparentMediaFilesByItem(_ context.Context, from, to uuid.UUID) error {
	if err := q.fail("files"); err != nil {
		return err
	}
	q.files[to], q.files[from] = append(q.files[to], q.files[from]...), nil
	return nil
}

func (q *chapterShelf) MoveListening(_ context.Context, from, to uuid.UUID) error {
	q.heard = append(q.heard, [2]uuid.UUID{from, to})
	return q.fail("heard")
}

func (q *chapterShelf) SoftDeleteMediaItem(ctx context.Context, id uuid.UUID) error {
	if err := q.fail("hide"); err != nil {
		return err
	}
	q.hidden = append(q.hidden, id)
	return q.mockQuerier.SoftDeleteMediaItem(ctx, id)
}

func (q *chapterShelf) RefileBookItem(_ context.Context, id uuid.UUID, p CreateItemParams) error {
	if err := q.fail("refile"); err != nil {
		return err
	}
	item := q.items[id]
	if !sameID(item.ParentID, p.ParentID) {
		item.Index = p.Number
	}
	item.ParentID, item.Title, item.SortTitle, item.OriginalTitle = p.ParentID, p.Title, p.SortTitle, p.OriginalTitle
	return q.put(item)
}

func (q *chapterShelf) ListFilePathsBelow(context.Context, uuid.UUID) ([]string, error) {
	return q.below, q.fail("below")
}

// books lists the chapters, "Emma (1815)/1 Volume One".
func (q *chapterShelf) books() string {
	var out []string
	for _, item := range q.items {
		if item.Type == "audiobook_chapter" {
			line := item.Title
			if item.Index != nil {
				line = fmt.Sprintf("%d %s", *item.Index, line)
			}
			for parent := item.ParentID; parent != nil; {
				above := q.items[*parent]
				line, parent = above.Title+"/"+line, above.ParentID
			}
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// The old entry of a renamed audiobook takes the place of the one that a scan has made for the new name. So do
// authors and series.
func TestTakePlace(t *testing.T) {
	austen := "Jane Austen"
	for _, tc := range []struct {
		name string
		as   func(q *chapterShelf, older, newer *uuid.UUID, ctx *context.Context)
		want string // the chapters after that; "" if the two stay
		err  bool
	}{
		{name: "this scan has made the new one", want: "Austen/Emma (1815)/1 Volume One, Austen/Emma (1815)/2 Volume Two"},
		{name: "an earlier scan has", as: func(q *chapterShelf, _, _ *uuid.UUID, ctx *context.Context) {
			q.renamed, *ctx = true, WithScanCache(*ctx, NewScanCache(0))
		}, want: "Austen/Emma (1815)/1 Volume One, Austen/Emma (1815)/2 Volume Two"},
		{name: "not in a scan", as: func(q *chapterShelf, _, _ *uuid.UUID, ctx *context.Context) {
			q.renamed, *ctx = true, context.Background()
		}, want: "Austen/Emma (1815)/1 Volume One, Austen/Emma (1815)/2 Volume Two"},
		{name: "the old one has a chapter without a file", as: func(q *chapterShelf, older, _ *uuid.UUID, _ *context.Context) {
			q.add("audiobook_chapter", "Gone", older, 2)
			q.add("audiobook_chapter", "Gone, too", older, 3)
			q.add("audiobook_chapter", "Unnumbered", older, 0)
		}, want: "Austen/Emma (1815)/1 Volume One, Austen/Emma (1815)/2 Volume Two, Austen/Emma (1815)/3 Gone, too, Austen/Emma (1815)/Gone, Austen/Emma (1815)/Unnumbered"},

		{name: "the new one was there", as: func(_ *chapterShelf, _, _ *uuid.UUID, ctx *context.Context) {
			*ctx = WithScanCache(*ctx, NewScanCache(0))
		}},
		{name: "the old one is gone", as: func(q *chapterShelf, older, _ *uuid.UUID, _ *context.Context) { delete(q.items, *older) }},
		{name: "the new one is gone", as: func(q *chapterShelf, _, newer *uuid.UUID, _ *context.Context) { *newer = uuid.New() }},
		{name: "the new one is something else", as: func(q *chapterShelf, _, newer *uuid.UUID, _ *context.Context) {
			item := q.items[*newer]
			item.Type = "book_series"
			q.items[*newer] = item
		}},
		{name: "the old one can't be read", as: func(q *chapterShelf, _, _ *uuid.UUID, _ *context.Context) { q.fails["get"] = 0 }, err: true},
		{name: "the new one can't be read", as: func(q *chapterShelf, _, _ *uuid.UUID, _ *context.Context) { q.fails["get"] = 1 }, err: true},
		{name: "it can't be asked", as: func(q *chapterShelf, _, _ *uuid.UUID, ctx *context.Context) {
			q.fails["asked"], *ctx = 0, context.Background()
		}, err: true},
		{name: "the old one's chapters can't be listed", as: func(q *chapterShelf, _, _ *uuid.UUID, _ *context.Context) { q.fails["list"] = 0 }, err: true},
		{name: "the new one's can't", as: func(q *chapterShelf, _, _ *uuid.UUID, _ *context.Context) { q.fails["list"] = 1 }, err: true},
		{name: "a number can't be taken", as: func(q *chapterShelf, older, _ *uuid.UUID, _ *context.Context) {
			q.add("audiobook_chapter", "Gone", older, 2)
			q.fails["number"] = 0
		}, err: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &chapterShelf{mockQuerier: newMockQuerier(), fails: map[string]int{}}
			svc, cache := NewService(q, q, nil), NewScanCache(0)
			ctx := WithScanCache(context.Background(), cache)
			author := q.add("book_author", "Austen", nil, 0)
			older := q.add("audiobook", "Emma", &author, 0)
			made, err := svc.FindOrCreateHierarchyItem(ctx, CreateItemParams{Type: "audiobook", Title: "Emma (1815)", SortTitle: "emma (1815)", ParentID: &author})
			if err != nil {
				t.Fatal(err)
			}
			newer, item := made.ID, *made
			item.OriginalTitle = &austen
			q.items[newer] = item
			q.add("audiobook_chapter", "Volume One", &newer, 1)
			q.add("audiobook_chapter", "Volume Two", &newer, 2)
			was := q.books()
			if tc.as != nil {
				tc.as(q, &older, &newer, &ctx)
				if tc.want == "" {
					was = q.books()
				}
			}
			got, err := svc.TakePlace(ctx, older, newer)
			if tc.err != (err != nil) || err != nil && !errors.Is(err, errShelf) || got != (tc.want != "") {
				t.Fatalf("got %v, %v, want %v", got, err, tc.want != "")
			}
			if want := tc.want; want == "" {
				if books := q.books(); books != was || len(q.hidden) > 0 {
					t.Errorf("it isn't moved, but the books are %q, and were %q", books, was)
				}
			} else if books := q.books(); books != want || !slices.Equal(q.hidden, []uuid.UUID{newer}) {
				t.Errorf("the books are %q, want %q", books, want)
			} else if by := q.items[older].OriginalTitle; by == nil || *by != austen {
				t.Errorf("the book is by %v, want %s", by, austen)
			}
		})
	}
}

// What goes wrong half-way through is an error, and the new entry is only hidden when all that was below it
// has moved.
func TestTakePlace_Fails(t *testing.T) {
	for _, tc := range []struct {
		method string
		hidden bool
	}{{"move", false}, {"files", false}, {"heard", false}, {"hide", false}, {"refile", true}} {
		q := &chapterShelf{mockQuerier: newMockQuerier(), renamed: true, fails: map[string]int{tc.method: 0}}
		older, newer := q.add("audiobook", "Emma", nil, 0), q.add("audiobook", "Emma (1815)", nil, 0)
		q.add("audiobook_chapter", "Volume One", &newer, 1)
		if got, err := NewService(q, q, nil).TakePlace(context.Background(), older, newer); got || !errors.Is(err, errShelf) || len(q.hidden) > 0 != tc.hidden {
			t.Errorf("%s: got %v, %v, hidden: %v", tc.method, got, err, q.hidden)
		}
	}
}

// A chapter gets the number that the new one has in the other book.
func TestTakePlace_Chapter(t *testing.T) {
	q := &chapterShelf{mockQuerier: newMockQuerier(), renamed: true}
	from, to := q.add("audiobook", "Emma", nil, 0), q.add("audiobook", "Emma (1815)", nil, 0)
	older, newer := q.add("audiobook_chapter", "Volume One", &from, 1), q.add("audiobook_chapter", "Volume One", &to, 4)
	if got, err := NewService(q, q, nil).TakePlace(context.Background(), older, newer); err != nil || !got || q.books() != "Emma (1815)/4 Volume One" || q.items[older].ID != older {
		t.Errorf("got %v, %v, and the books are %q", got, err, q.books())
	}
}

// A book of one file has it itself, and what the users have heard.
func TestTakePlace_OneFile(t *testing.T) {
	q := &chapterShelf{mockQuerier: newMockQuerier(), renamed: true}
	older, newer := q.add("audiobook", "Emma", nil, 0), q.add("audiobook", "Emma (1815)", nil, 0)
	q.files[newer] = []File{{FilePath: "/Emma (1815).m4b"}}
	if got, err := NewService(q, q, nil).TakePlace(context.Background(), older, newer); err != nil || !got || len(q.files[older]) != 1 || q.items[older].Title != "Emma (1815)" {
		t.Errorf("got %v, %v, with the files %v, called %q", got, err, q.files[older], q.items[older].Title)
	}
	if !slices.Equal(q.heard, [][2]uuid.UUID{{newer, older}}) {
		t.Errorf("what was heard went %v, want it on the old entry", q.heard)
	}
}

// A chapter goes along with its file. It has the number that the file's new name has, or else its old one, if no
// other chapter has that.
func TestFindOrCreateHierarchyItem_MovedChapter(t *testing.T) {
	five, one := 5, 1
	for _, tc := range []struct {
		name   string
		to     string
		number *int
		want   string
	}{
		{"to another book", "Emma", &five, "Emma/1 First, Emma/5 The Ball, Other/1 Taken"},
		{"without a number", "Emma", nil, "Emma/1 First, Emma/2 The Ball, Other/1 Taken"},
		{"with one that another chapter has", "Emma", &one, "Emma/1 First, Emma/The Ball, Other/1 Taken"},
		{"in the same book", "Other", &five, "Emma/1 First, Other/1 Taken, Other/2 The Ball"}, // RenumberTracks is for that
		{"the database is away", "Emma", &five, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &chapterShelf{mockQuerier: newMockQuerier(), fails: map[string]int{}}
			books := map[string]uuid.UUID{"Emma": q.add("audiobook", "Emma", nil, 0), "Other": q.add("audiobook", "Other", nil, 0)}
			emma, other, to := books["Emma"], books["Other"], books[tc.to]
			q.add("audiobook_chapter", "First", &emma, 1)
			q.add("audiobook_chapter", "Taken", &other, 1)
			chapter := q.add("audiobook_chapter", "Volume Two", &other, 2)
			if tc.want == "" {
				q.fails["refile"] = 0
			}
			got, err := NewService(q, q, nil).FindOrCreateHierarchyItem(context.Background(), CreateItemParams{
				Type: "audiobook_chapter", Title: "The Ball", SortTitle: "the ball", ParentID: &to, Number: tc.number,
				Corrected: func() *Item { item := q.items[chapter]; return &item },
			})
			if tc.want == "" {
				if !errors.Is(err, errShelf) {
					t.Errorf("got %v, %v, want an error", got, err)
				}
				return
			}
			if err != nil || got.ID != chapter {
				t.Fatalf("got %v, %v, want the chapter that the file was on", got, err)
			}
			if books := q.books(); books != tc.want {
				t.Errorf("the books are %q, want %q", books, tc.want)
			}
		})
	}
}

// All books of an author can begin with the same file. When their folder gets another name, each book keeps
// its own.
func TestMoveMissingFile_TheMostAlike(t *testing.T) {
	for _, tc := range []struct{ to, from string }{
		{"/Jane Austen/Emma/00.mp3", "/Austen/Emma/00.mp3"},
		{"/Jane Austen/Persuasion/00.mp3", "/Austen/Persuasion/00.mp3"},
		{"/Austen/Emma/00 Intro.mp3", "/Austen/Emma/00.mp3"},
		{"/Bronte/Agnes Grey (1847)/00.mp3", "/Bronte/Agnes Grey/00.mp3"},
		{"/Zadie/1.mp3", "/Austen/Persuasion/00.mp3"}, // the first one, if none is like it
	} {
		q := newMockQuerier()
		for i, path := range []string{"/Austen/Persuasion/00.mp3", "/Bronte/Agnes Grey/00.mp3", "/Austen/Emma/00.mp3"} {
			q.filesByHash["intro"] = append(q.filesByHash["intro"], File{ID: uuid.New(), FilePath: path, Status: []string{"missing", "active", "active"}[i]})
		}
		cache := NewScanCache(0)
		cache.FileGone = func(context.Context, string) bool { return true }
		svc := NewService(q, q, slog.New(slog.DiscardHandler))
		if _, from, err := svc.MoveMissingFile(WithScanCache(context.Background(), cache), uuid.New(), "intro", tc.to); err != nil || from != tc.from {
			t.Errorf("%s was %s, %v, want %s", tc.to, from, err, tc.from)
		}
	}
}

// The row of a file that a scan has just moved is missing until the file is stored. Another file with the same
// content doesn't get it in that moment.
func TestMoveMissingFile_OnlyOnce(t *testing.T) {
	q := newMockQuerier()
	for _, path := range []string{"/Austen/Emma/00.mp3", "/Austen/Persuasion/00.mp3"} {
		q.filesByHash["intro"] = append(q.filesByHash["intro"], File{ID: uuid.New(), FilePath: path, Status: "active"})
	}
	cache := NewScanCache(0)
	cache.FileGone = func(_ context.Context, path string) bool { return !strings.Contains(path, "(") }
	ctx, svc := WithScanCache(context.Background(), cache), NewService(q, q, slog.New(slog.DiscardHandler))
	for _, tc := range []struct{ to, from string }{
		{"/Austen/Emma (1815)/00.mp3", "/Austen/Emma/00.mp3"},
		{"/Austen/Persuasion (1817)/00.mp3", "/Austen/Persuasion/00.mp3"},
	} {
		if _, from, err := svc.MoveMissingFile(ctx, uuid.New(), "intro", tc.to); err != nil || from != tc.from {
			t.Errorf("%s was %s, %v, want %s", tc.to, from, err, tc.from)
		}
	}
	if _, from, err := svc.MoveMissingFile(ctx, uuid.New(), "intro", "/Austen/Lady Susan (1871)/00.mp3"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a third one was %s, %v; there were only two", from, err)
	}
}

func TestAlike(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"/Austen/Emma/01.mp3", "/Jane Austen/Emma/01.mp3", 2},
		{"/Austen/Emma/01.mp3", "/Austen/Emma/02.mp3", 2},
		{"/Austen/Emma/01.mp3", "/Austen/Emma (1815)/01.mp3", 2},
		{"/Austen/Emma/01.mp3", "/Bronte/Emma (1815)/02.mp3", 0},
		{"/Austen/Emma/01.mp3", "/Austen/Emma/01.mp3", 3},
		{"/Austen/Austen/01.mp3", "/Austen/01.mp3", 2},
		{`C:\Books\Austen\Emma\01.mp3`, `C:\Books\Jane Austen\Emma\01.mp3`, 4},
		{"", "/01.mp3", 0},
	} {
		if got := alike(tc.a, tc.b); got != tc.want {
			t.Errorf("%q and %q: got %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestListFilePathsBelow(t *testing.T) {
	q := &chapterShelf{mockQuerier: newMockQuerier(), fails: map[string]int{"below": 1}, below: []string{"/Emma/01.mp3"}}
	svc := NewService(q, q, nil)
	if got, err := svc.ListFilePathsBelow(context.Background(), uuid.New()); err != nil || !slices.Equal(got, q.below) {
		t.Errorf("got %v, %v", got, err)
	}
	if _, err := svc.ListFilePathsBelow(context.Background(), uuid.New()); !errors.Is(err, errShelf) {
		t.Errorf("got %v, want the error", err)
	}
}

func TestMoveItemArt(t *testing.T) {
	q := &movedArt{mockQuerier: newMockQuerier()}
	svc, id, poster := NewService(q, q, nil), uuid.New(), "Emma (1815)/poster.jpg"
	if err := svc.MoveItemArt(context.Background(), id, ArtPaths{Poster: &poster}); err != nil || q.id != id || q.to.Poster != &poster {
		t.Errorf("got %v, for %v: %+v", err, q.id, q.to)
	}
	q.err = errShelf
	if err := svc.MoveItemArt(context.Background(), id, ArtPaths{}); !errors.Is(err, errShelf) {
		t.Errorf("got %v, want the error", err)
	}
}

func TestPicturesReplaced(t *testing.T) {
	q := &movedArt{mockQuerier: newMockQuerier()}
	svc, library := NewService(q, q, nil), uuid.New()
	if n, err := svc.PicturesReplaced(context.Background(), library, nil); n != 0 || err != nil || q.id == library {
		t.Errorf("got %d, %v for no pictures, and the database was asked: %v", n, err, q.id == library)
	}
	pictures := []ReplacedPicture{{Path: "Alpha/poster.jpg"}, {Path: "Alpha/fanart.jpg"}}
	if n, err := svc.PicturesReplaced(context.Background(), library, pictures); n != 2 || err != nil || q.id != library {
		t.Errorf("got %d, %v", n, err)
	}
	q.err = errShelf
	if _, err := svc.PicturesReplaced(context.Background(), library, pictures); !errors.Is(err, errShelf) {
		t.Errorf("got %v, want the error", err)
	}
}

type movedArt struct {
	*mockQuerier
	id  uuid.UUID
	to  ArtPaths
	err error
}

func (q *movedArt) TouchItemsWithArt(_ context.Context, library uuid.UUID, pictures []ReplacedPicture) (int64, error) {
	q.id = library
	return int64(len(pictures)), q.err
}

func (q *movedArt) MoveMediaItemArt(_ context.Context, id uuid.UUID, to ArtPaths) error {
	q.id, q.to = id, to
	return q.err
}
