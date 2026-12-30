package media

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestNameKey(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"Jane Austen", "Austen, Jane", true},
		{"Jane Austen", "jane  AUSTEN", true},
		{"Jane Austen", "Jane Austin", false},
		{"J. R. R. Tolkien", "JRR Tolkien", true},
		{"J.R.R. Tolkien", "Tolkien, J. R. R.", true},
		{"J. R. R. Tolkien", "J. R. Tolkien", false},
		{"Sarah J. Maas", "Maas, Sarah J", true},
		{"George R.R. Martin", "George R. R. Martin", true},
		{"Emily Brontë", "Bronte, Emily", true},
		{"Terry Pratchett & Neil Gaiman", "Neil Gaiman and Terry Pratchett", true},
		{"Лев Толстой", "Толстой, Лев", true},
		{"Лев Толстой", "Фёдор Достоевский", false},
		{"???", "!!!", false},
		{"???", " ??? ", true},
		{"", "Jane Austen", false},
	} {
		if got := NameKey(tc.a) == NameKey(tc.b); got != tc.same {
			t.Errorf("%q and %q are %q and %q", tc.a, tc.b, NameKey(tc.a), NameKey(tc.b))
		}
	}
}

// Two titles have the same key if they are the same title.
func TestTitleKey(t *testing.T) {
	titles := []string{"The Hobbit", "hobbit", "Emma", "Émma", "東京", "大阪", "", "?"}
	for _, a := range titles {
		for _, b := range titles {
			if got := TitleKey(a) == TitleKey(b); got != SameTitle(a, b) {
				t.Errorf("%q and %q have the same key: %v", a, b, got)
			}
		}
	}
}

// An audiobook without an author isn't the one of an author with its title.
func TestFindOrCreateHierarchyItem_WithoutAnAuthor(t *testing.T) {
	library, author := uuid.New(), uuid.New()
	hers := Item{ID: uuid.New(), LibraryID: library, Type: "audiobook", Title: "Poems", ParentID: &author}
	loose := Item{ID: uuid.New(), LibraryID: library, Type: "audiobook", Title: "Poems"}
	for _, tc := range []struct {
		name  string
		found []Item // by the search for the title
		want  uuid.UUID
	}{
		{"only hers is there", []Item{hers}, uuid.Nil},
		{"there is one without an author, too", []Item{hers, loose}, loose.ID},
	} {
		q := newMockQuerier()
		q.searchResults = tc.found
		item, err := NewService(q, q, slog.New(slog.DiscardHandler)).FindOrCreateHierarchyItem(context.Background(),
			CreateItemParams{LibraryID: library, Type: "audiobook", Title: "Poems", SortTitle: "poems"})
		if err != nil || item.ID == hers.ID || tc.want != uuid.Nil && item.ID != tc.want {
			t.Errorf("%s: got %+v, %v", tc.name, item, err)
		}
	}
}

// shelfQuerier has audiobooks of one title, or an error.
type shelfQuerier struct {
	*mockQuerier
	err, restoreErr error
	restored        []uuid.UUID
	going           []uuid.UUID
	pair            DuplicatePair
}

func (q *shelfQuerier) ListAudiobooksOfOneTitle(context.Context, uuid.UUID) ([]ShelvedBook, error) {
	return []ShelvedBook{{Author: "Jane Austen"}}, q.err
}

func (q *shelfQuerier) ListAudiobooksOfOneFolder(context.Context, uuid.UUID) ([]DuplicatePair, error) {
	return []DuplicatePair{q.pair}, q.err
}

func (q *shelfQuerier) ListSpreadAudiobooks(context.Context, uuid.UUID) ([]AudiobookFile, error) {
	return []AudiobookFile{{Path: "/a"}}, q.err
}

func (q *shelfQuerier) ListAudiobookNamesakes(_ context.Context, _ uuid.UUID, titles []string) ([]ShelvedBook, error) {
	return []ShelvedBook{{Author: titles[0]}}, q.err
}

func (q *shelfQuerier) ListRetitledBooks(context.Context, uuid.UUID) ([]RetitledBook, error) {
	return []RetitledBook{{Type: "book_author"}}, q.err
}

func (q *shelfQuerier) RestoreMediaItemAncestry(context.Context, uuid.UUID) error {
	return q.restoreErr
}

func (q *shelfQuerier) RestoreAudiobookChapters(_ context.Context, id uuid.UUID, going []uuid.UUID) error {
	q.restored, q.going = append(q.restored, id), going
	return q.err
}

func TestAudiobooksOfOneTitle(t *testing.T) {
	ctx, q := context.Background(), &shelfQuerier{mockQuerier: newMockQuerier()}
	svc := NewService(q, q, slog.New(slog.DiscardHandler))
	book, going := uuid.New(), []uuid.UUID{uuid.New()}
	if books, err := svc.ListAudiobooksOfOneTitle(ctx, uuid.New()); err != nil || len(books) != 1 || books[0].Author != "Jane Austen" {
		t.Errorf("got %+v, %v", books, err)
	}
	if files, err := svc.ListSpreadAudiobooks(ctx, uuid.New()); err != nil || len(files) != 1 || files[0].Path != "/a" {
		t.Errorf("got %+v, %v", files, err)
	}
	if books, err := svc.ListAudiobookNamesakes(ctx, uuid.New(), []string{"Poems"}); err != nil || len(books) != 1 || books[0].Author != "Poems" {
		t.Errorf("got %+v, %v", books, err)
	}
	if books, err := svc.ListRetitledBooks(ctx, uuid.New()); err != nil || len(books) != 1 || books[0].Type != "book_author" {
		t.Errorf("got %+v, %v", books, err)
	}
	if err := svc.RestoreAudiobook(ctx, book, going); err != nil || len(q.restored) != 1 || q.restored[0] != book || q.going[0] != going[0] {
		t.Errorf("got %v, %v, %v", q.restored, q.going, err)
	}
	q.restoreErr = &pgconn.PgError{Code: "23505"}
	if err := svc.RestoreAudiobook(ctx, book, going); !errors.Is(err, ErrConflict) || len(q.restored) != 1 {
		t.Errorf("another author has the name: got %v, %v", err, q.restored)
	}
	q.err, q.restoreErr = errors.New("connection lost"), nil
	if _, err := svc.ListAudiobooksOfOneTitle(ctx, uuid.New()); !errors.Is(err, q.err) {
		t.Error("the error is gone")
	}
	if _, err := svc.ListSpreadAudiobooks(ctx, uuid.New()); !errors.Is(err, q.err) {
		t.Error("the error is gone")
	}
	if _, err := svc.ListAudiobookNamesakes(ctx, uuid.New(), []string{"Poems"}); !errors.Is(err, q.err) {
		t.Error("the error is gone")
	}
	if _, err := svc.ListRetitledBooks(ctx, uuid.New()); !errors.Is(err, q.err) {
		t.Error("the error is gone")
	}
	if err := svc.RestoreAudiobook(ctx, book, going); !errors.Is(err, q.err) {
		t.Error("the error is gone")
	}
}

func TestMergeAudiobooks(t *testing.T) {
	q := &shelfQuerier{mockQuerier: newMockQuerier()}
	svc := NewService(q, q, slog.New(slog.DiscardHandler))
	stays, goes := Item{ID: uuid.New(), Type: "audiobook"}, Item{ID: uuid.New(), Type: "audiobook"}
	q.items[stays.ID], q.items[goes.ID] = stays, goes
	q.pair = DuplicatePair{LoserID: goes.ID, SurvivorID: stays.ID}
	if res, err := svc.MergeAudiobooks(context.Background(), []DuplicatePair{q.pair}); err != nil || res.MergedItems != 1 {
		t.Errorf("got %+v, %v", res, err)
	}
	if res, err := svc.MergeAudiobooks(context.Background(), nil); err != nil || res.MergedItems != 0 {
		t.Errorf("without any, got %+v, %v", res, err)
	}
	if res, err := svc.MergeAudiobooksOfOneFolder(context.Background(), uuid.New()); err != nil || res.MergedItems != 1 {
		t.Errorf("in one folder, got %+v, %v", res, err)
	}
	q.err = errors.New("connection lost")
	if _, err := svc.MergeAudiobooksOfOneFolder(context.Background(), uuid.New()); !errors.Is(err, q.err) {
		t.Error("the error is gone")
	}
}
