package scanner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// ListRetitledBooks lists the entries with an edited title, as the database does.
func (l *renamedBooks) ListRetitledBooks(context.Context, uuid.UUID) (books []media.RetitledBook, err error) {
	for _, path := range l.rows {
		file := l.fileByPath[path]
		book := l.items[file.MediaItemID]
		if book.Type == "audiobook_chapter" {
			book = l.items[*book.ParentID]
		}
		first := placeOf(path, []string{l.root}).author
		if book.OriginalTitle != nil {
			first = *book.OriginalTitle
		}
		for item := book; item != nil; item = l.items[derefUUID(item.ParentID)] {
			if slices.Contains(item.LockedFields, media.FieldTitle) {
				books = append(books, media.RetitledBook{ID: item.ID, Type: item.Type, FirstAuthor: first, File: media.AudiobookFile{BookID: book.ID, FileID: file.ID, Path: path}})
			}
		}
	}
	return books, l.retitledErr
}

func (l *renamedBooks) FindTopLevelItem(_ context.Context, _ uuid.UUID, kind, title string) (*media.Item, error) {
	for _, item := range l.items {
		if item.Type == kind && item.ParentID == nil && media.SameTitle(item.Title, title) {
			return item, nil
		}
	}
	return nil, nil
}

func (l *renamedBooks) ListChildren(_ context.Context, parent uuid.UUID) (items []media.Item, err error) {
	for _, item := range l.items {
		if derefUUID(item.ParentID) == parent {
			items = append(items, *item)
		}
	}
	return items, nil
}

// MergeAudiobooks has what is below one item go to another one.
func (l *renamedBooks) MergeAudiobooks(_ context.Context, pairs []media.DuplicatePair) (media.DedupeResult, error) {
	for _, pair := range pairs {
		for _, item := range l.items {
			if derefUUID(item.ParentID) == pair.LoserID {
				item.ParentID = &l.items[pair.SurvivorID].ID
			}
		}
		delete(l.items, pair.LoserID)
	}
	return media.DedupeResult{MergedItems: len(pairs)}, l.mixedErr
}

// add writes a file as newRenamedBooks does.
func (l *renamedBooks) add(file string, tags ...string) {
	l.t.Helper()
	name := l.path(file + ".flac")
	writeTaggedFLAC(l.t, name, append(tags, "TITLE="+file[strings.LastIndexAny(file, " /")+1:], "COMMENT="+file)...)
}

// New files go to the entry of their folder, whatever an admin has called it.
func TestRetitledAudiobooks_NewFiles(t *testing.T) {
	quietCovers(t)
	emma := "Jane Austen/Emma/01 One"
	for _, tc := range []struct {
		name  string
		files []string
		as    func(l *renamedBooks)
		later string
		want  string // where that goes
	}{
		{"a chapter", []string{emma}, func(l *renamedBooks) { l.edit("Emma", "Our Emma") }, "Jane Austen/Emma/02 Two", "Jane Austen / Our Emma <Emma> / 2 Two <new>"},
		{"a book", []string{emma}, func(l *renamedBooks) { l.edit("Jane Austen", "J. A.") }, "Jane Austen/Persuasion/01 One", "J. A. <Jane Austen> / Persuasion <new> / 1 One <new>"},
		{"a book in one file", []string{emma}, func(l *renamedBooks) { l.edit("Jane Austen", "J. A.") }, "Jane Austen/Persuasion", "J. A. <Jane Austen> / Persuasion <new>"},
		{"a book in a series", []string{"Jane Austen/Novels/Emma/01 One"}, func(l *renamedBooks) { l.edit("Novels", "All") }, "Jane Austen/Novels/Persuasion/01 Two", "Jane Austen / All <Novels> / Persuasion <new> / 1 Two <new>"},
		{"at the top of the library", []string{"Emma"}, func(l *renamedBooks) { l.edit("Jane Austen", "J. A.") }, "Persuasion", "J. A. <Jane Austen> / Persuasion <new>"},
		{"by somebody else", []string{emma}, func(l *renamedBooks) { l.edit("Jane Austen", "J. A."); l.edit("Emma", "Our Emma") }, "Anne Bronte/Emma/01 Eins", "Anne Bronte <new> / Emma <new> / 1 Eins <new>"},
		{"there is an author with the name, too", []string{emma, "Anne Bronte/Agnes/01 One"}, func(l *renamedBooks) {
			l.edit("Jane Austen", "J. A.")
			l.item("book_author", "Anne Bronte").Title = "Jane Austen"
		},
			"Jane Austen/Persuasion/01 Two", "Jane Austen <Anne Bronte> / Persuasion <new> / 1 Two <new>"},
		{"there is a book with the name, too", []string{emma, "Jane Austen/Sanditon/01 One"}, func(l *renamedBooks) { l.edit("Emma", "Our Emma"); l.item("audiobook", "Sanditon").Title = "Emma" },
			"Jane Austen/Emma/02 Two", "Jane Austen / Emma <Sanditon> / 2 Two <new>"},
		{"there is an author with the name, too, and the series is edited", []string{"Jane Austen/Novels/Emma/01 One", "Anne Bronte/Agnes/01 One"}, func(l *renamedBooks) {
			l.edit("Jane Austen", "J. A.")
			l.edit("Novels", "All")
			l.item("book_author", "Anne Bronte").Title = "Jane Austen"
		}, "Jane Austen/Novels/Persuasion/01 Two", "Jane Austen <Anne Bronte> / Novels <new> / Persuasion <new> / 1 Two <new>"},
		{"two authors have files there", []string{emma, "Jane Austen/Sanditon/01 One"}, func(l *renamedBooks) {
			l.edit("Jane Austen", "J. A.")
			other := &media.Item{ID: uuid.New(), LibraryID: l.id, Type: "book_author", Title: "A. J.", LockedFields: []string{media.FieldTitle}}
			l.items[other.ID], l.item("audiobook", "Sanditon").ParentID = other, &other.ID
		}, "Jane Austen/Persuasion/01 Two", "Jane Austen <new> / Persuasion <new> / 1 Two <new>"},
		{"the edited one is gone", []string{emma}, func(l *renamedBooks) {
			l.edit("Emma", "Our Emma")
			l.retitledErr = errors.New("connection lost")
		}, "Jane Austen/Emma/02 Two", "Jane Austen / Emma <new> / 2 Two <new>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedBooks(t, tc.files...)
			tc.as(l)
			before := l.books()
			var tags []string
			if !strings.Contains(tc.later, "/") {
				tags = []string{"ARTIST=Jane Austen"}
			}
			l.add(tc.later, tags...)
			l.scan(strings.TrimSuffix(tc.later, tc.later[strings.LastIndex(tc.later, "/")+1:]))
			l.wantBooks("after the scan", append(before, tc.want)...)
		})
	}
}

// Which folders are an entry's: not those of a book that an older scanner has put on it.
func TestLoadRetitledBooks(t *testing.T) {
	l := newRenamedBooks(t, "Jane Austen/Emma/01 One", "Anne Bronte/Poems/01 Eins")
	l.edit("Jane Austen", "J. A.")
	poems, jane := l.item("audiobook", "Poems"), l.item("book_author", "J. A.")
	name := "Jane Austen"
	poems.ParentID, poems.OriginalTitle = &jane.ID, &name // as if hers had been merged into one of his
	hers := bookPlaceOf(l.path("Anne Bronte/Other/01.mp3"), []string{l.root})
	load := func() *scanState {
		st := &scanState{}
		l.s.loadRetitledBooks(context.Background(), l.id, st, []string{l.root})
		return st
	}
	l.namesakes = []media.ShelvedBook{{ID: uuid.New(), FirstAuthor: "Anne Bronte", Author: "Anne Bronte"}}
	if got := load().retitledBooks[hers.key("book_author")]; got.id != uuid.Nil {
		t.Errorf("the folder of a merged book belongs to %v", got)
	}
	l.namesakes = nil // somebody has given the two authors one name
	if got := load().retitledBooks[hers.key("book_author")]; got.id != jane.ID {
		t.Errorf("the folder of an author who has got the name belongs to %v", got)
	}
	st := &scanState{takenBooks: map[string]*takenBook{l.path("Anne Bronte/Poems/01 Eins.flac"): {}}}
	if l.s.loadRetitledBooks(context.Background(), l.id, st, []string{l.root}); st.retitledBooks[hers.key("book_author")].id != uuid.Nil {
		t.Error("the folder of a book that is taken apart belongs to the other one")
	}
	l.mockMediaService.noNamesakes = errors.New("connection lost")
	if got := load().retitledBooks; got != nil {
		t.Errorf("without knowing that, got %v", got)
	}
}

// Second entries that older versions have made go to those with an edited title.
func TestJoinRetitledBooks(t *testing.T) {
	quietCovers(t)
	for _, tc := range []struct {
		name string
		as   func(l *renamedBooks, second *media.Item) // of the author
		want string                                    // where "Persuasion" is then
	}{
		{"with the name of the folder", func(*renamedBooks, *media.Item) {}, "J. A. <Jane Austen> / Persuasion / 1 Two"},
		{"which is edited, too", func(_ *renamedBooks, second *media.Item) { second.LockedFields = []string{"summary"} }, "Jane Austen <new> / Persuasion / 1 Two"},
		{"with files elsewhere", func(l *renamedBooks, second *media.Item) { l.item("audiobook", "Agnes").ParentID = &second.ID }, "Jane Austen <new> / Persuasion / 1 Two"},
		{"with another name", func(_ *renamedBooks, second *media.Item) { second.Title = "Jane" }, "Jane <new> / Persuasion / 1 Two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedBooks(t, "Jane Austen/Emma/01 One", "Jane Austen/Persuasion/01 Two", "Anne Bronte/Agnes/01 Three")
			l.edit("Jane Austen", "J. A.")
			second := &media.Item{ID: uuid.New(), LibraryID: l.id, Type: "book_author", Title: "Jane Austen"}
			l.items[second.ID], l.item("audiobook", "Persuasion").ParentID = second, &second.ID
			tc.as(l, second)
			l.scan("Jane Austen")
			if got := l.books(); slices.Contains(got, "J. A. <Jane Austen> / Persuasion / 1 Two") {
				t.Errorf("a scan of a folder has put them together: %q", got)
			}
			l.scan("")
			if got := l.books(); !slices.Contains(got, tc.want) {
				t.Errorf("after the scan, the library has\n  %s, want\n  %s", strings.Join(got, "\n  "), tc.want)
			}
		})
	}
	l := newRenamedBooks(t, "Jane Austen/Novels/Emma/01 One", "Jane Austen/Novels/Persuasion/01 Two")
	l.edit("Novels", "All")
	second := &media.Item{ID: uuid.New(), LibraryID: l.id, Type: "book_series", Title: "Novels", ParentID: &l.item("book_author", "Jane Austen").ID}
	l.items[second.ID], l.item("audiobook", "Persuasion").ParentID = second, &second.ID
	l.scan("")
	l.wantBooks("with a second series", "Jane Austen / All <Novels> / Emma / 1 One", "Jane Austen / All <Novels> / Persuasion / 1 Two")
}
