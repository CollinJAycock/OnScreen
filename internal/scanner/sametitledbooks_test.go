package scanner

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

func TestTellApart(t *testing.T) {
	jane, series := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name  string
		books []byline
		want  []int
	}{
		{"two authors", []byline{{author: "Jane Austen"}, {author: "Anne Bronte"}, {author: "Jane Austen"}, {author: "Emily Dickinson"}}, []int{0, 1, 0, 2}},
		{"an author with several names", []byline{{author: "Jane Austen"}, {author: "Austen, Jane"}, {author: "JANE AUSTEN"}}, []int{0, 0, 0}},
		{"an author with an edited name", []byline{{author: "J. A.", authorID: jane}, {author: "Anne Bronte", authorID: uuid.New()}, {author: "Jane Austen", authorID: jane}, {author: "Austen, Jane"}}, []int{0, 1, 0, 0}},
		{"nobody", []byline{{}, {author: "Jane Austen"}, {}}, []int{0, 1, 0}},
		{"two series", []byline{{author: "Jane Austen", series: "Emma"}, {author: "Jane Austen", series: "Persuasion"}, {author: "Austen, Jane", series: "emma"}}, []int{0, 1, 0}},
		{"a series with an edited title", []byline{{author: "Jane Austen", series: "Emma", seriesID: series}, {author: "Jane Austen", series: "Works", seriesID: series}}, []int{0, 0}},
		{"in a series, and not", []byline{{author: "Jane Austen"}, {author: "Jane Austen", series: "Novels"}, {author: "Jane Austen", series: "Novels"}}, []int{0, 0, 0}},
		{"in two series, and in none", []byline{{author: "Jane Austen"}, {author: "Jane Austen", series: "Novels"}, {author: "Jane Austen", series: "Works"}, {author: "Jane Austen"}}, []int{0, 1, 2, 0}},
		{"two authors with a series each, which is called the same", []byline{{author: "Jane Austen", series: "Novels"}, {author: "Anne Bronte", series: "Novels"}, {author: "Jane Austen"}}, []int{0, 1, 0}},
		{"two series of one author, and one of another", []byline{{author: "Anne Bronte", series: "A"}, {author: "Jane Austen", series: "B"}, {author: "Jane Austen", series: "C"}, {author: "Anne Bronte"}, {author: "Jane Austen", series: "B"}}, []int{0, 1, 2, 0, 1}},
	} {
		if got := tellApart(tc.books); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMergeAudiobooks(t *testing.T) {
	year := func(n int) *int { return &n }
	jane, emma := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name  string
		books []media.ShelvedBook
		want  string // "ba": the second one goes into the first
	}{
		{"by two authors", []media.ShelvedBook{{TitleKey: "poems", FirstAuthor: "Jane Austen"}, {TitleKey: "poems", FirstAuthor: "Anne Bronte"}}, ""},
		{"by one", []media.ShelvedBook{{TitleKey: "poems", FirstAuthor: "Jane Austen"}, {TitleKey: "poems", FirstAuthor: "Austen, Jane"}, {TitleKey: "poems", Author: "Jane Austen"}}, "ba ca"},
		{"by one entry", []media.ShelvedBook{{TitleKey: "poems", AuthorID: jane, FirstAuthor: "Jane Austen"}, {TitleKey: "poems", AuthorID: jane, FirstAuthor: "A Pen Name"}}, "ba"},
		{"by one, who has an edited name", []media.ShelvedBook{{TitleKey: "poems", FirstAuthor: "Jane Austen", Author: "J. A.", AuthorID: jane}, {TitleKey: "poems", FirstAuthor: "Austen, Jane", Author: "Austen, Jane", AuthorID: uuid.New()}}, "ba"},
		{"by nobody", []media.ShelvedBook{{TitleKey: "poems", FirstAuthor: "Jane Austen"}, {TitleKey: "poems"}, {TitleKey: "poems"}}, "cb"},
		{"with two titles", []media.ShelvedBook{{TitleKey: "emma", FirstAuthor: "Jane Austen"}, {TitleKey: "poems", FirstAuthor: "Jane Austen"}, {TitleKey: "poems", FirstAuthor: "Anne Bronte"}, {TitleKey: "poems", FirstAuthor: "Austen, Jane"}}, "db"},
		{"of two years", []media.ShelvedBook{{TitleKey: "poems", Year: year(1816), FirstAuthor: "Jane Austen"}, {TitleKey: "poems", Year: year(1846), FirstAuthor: "Jane Austen"},
			{TitleKey: "poems", FirstAuthor: "Jane Austen"}, {TitleKey: "poems", Year: year(1816), FirstAuthor: "Jane Austen"}}, "ca da"},
		{"in two series", []media.ShelvedBook{{TitleKey: "cd1", FirstAuthor: "Jane Austen", Series: "Emma"}, {TitleKey: "cd1", FirstAuthor: "Jane Austen", Series: "Persuasion"}, {TitleKey: "cd1", FirstAuthor: "Austen, Jane", Series: "Emma"}}, "ca"},
		{"in one", []media.ShelvedBook{{TitleKey: "cd1", FirstAuthor: "Jane Austen", Series: "Emma (1815)", SeriesID: emma}, {TitleKey: "cd1", FirstAuthor: "Jane Austen", Series: "Emma (1815)", SeriesID: emma}}, "ba"},
	} {
		names := map[uuid.UUID]string{}
		for i := range tc.books {
			tc.books[i].ID = uuid.New()
			names[tc.books[i].ID] = string(rune('a' + i))
		}
		svc := newMockMediaService()
		svc.namesakes = tc.books
		res, err := New(svc, nil, nil, slog.New(slog.DiscardHandler)).mergeAudiobooks(context.Background(), uuid.New())
		var got []string
		for _, pair := range svc.mergedBooks {
			got = append(got, names[pair.LoserID]+names[pair.SurvivorID])
		}
		if got := strings.Join(got, " "); err != nil || got != tc.want || res.MergedItems != len(svc.mergedBooks) {
			t.Errorf("%s: got %q, %+v, %v, want %q", tc.name, got, res, err, tc.want)
		}
	}
	svc := newMockMediaService()
	svc.dedupeErr = errors.New("connection lost")
	if _, err := New(svc, nil, nil, slog.New(slog.DiscardHandler)).mergeAudiobooks(context.Background(), uuid.New()); err == nil {
		t.Error("an error is no library without namesakes")
	}
}

// Only a full scan looks for books with chapters in one folder: that takes a look at all files.
func TestDedupe_AudiobooksOfOneFolder(t *testing.T) {
	for _, scope := range [][]uuid.UUID{nil, {uuid.New()}} {
		svc := newMockMediaService()
		New(svc, nil, nil, slog.New(slog.DiscardHandler)).dedupe(context.Background(), uuid.New(), "audiobook", scope)
		looked := func(kind string) bool {
			return slices.ContainsFunc(svc.dedupeCalls, func(c dedupeCall) bool { return c.itemType == kind })
		}
		if !looked("cross-parent-audiobook") || looked("audiobooks of one folder") != (scope == nil) {
			t.Errorf("with the scope %v, got %+v", scope, svc.dedupeCalls)
		}
	}
}

func TestTakenFrom(t *testing.T) {
	now := time.Now()
	entry := media.ShelvedBook{ID: uuid.New(), FirstAuthor: "Jane Austen", Author: "J. A."}
	inEmma, hers := entry, media.ShelvedBook{FirstAuthor: "Anne Bronte", Author: "Anne Bronte"}
	inEmma.Series = "Emma"
	with := func(book media.ShelvedBook, change func(b *media.ShelvedBook)) media.ShelvedBook {
		change(&book)
		return book
	}
	hidden := func(at time.Time) func(b *media.ShelvedBook) {
		return func(b *media.ShelvedBook) { b.HiddenAt = at }
	}
	in := func(series string, retitled bool) media.ShelvedBook { // by the author of the entry
		return with(entry, func(b *media.ShelvedBook) { b.ID, b.Series, b.SeriesRetitled = uuid.New(), series, retitled })
	}
	atHers, atPersuasion := bookPlace{"Anne Bronte", "", "Poems", true}, bookPlace{"Jane Austen", "Persuasion", "CD 1", true}
	for _, tc := range []struct {
		name      string
		entry     media.ShelvedBook
		place     bookPlace
		namesakes []media.ShelvedBook
		want      string // the namesake, from "a"; "new" for a new entry, and "" if it stays
	}{
		{"nobody has one of that title", entry, atHers, nil, ""},
		{"it had an entry", entry, atHers, []media.ShelvedBook{entry, with(hers, hidden(now))}, "b"},
		{"it had two", entry, atHers, []media.ShelvedBook{with(hers, hidden(now)), with(hers, hidden(now.Add(time.Hour)))}, "a"},
		{"it has one", entry, atHers, []media.ShelvedBook{with(hers, hidden(now)), hers}, "b"},
		{"its author has another name now", entry, atHers, []media.ShelvedBook{with(hers, func(b *media.ShelvedBook) { b.Author = "A. B." })}, "a"},
		{"its author was looked up by another name", entry, atHers, []media.ShelvedBook{with(hers, func(b *media.ShelvedBook) { b.FirstAuthor = "" })}, "a"},
		{"another author has one", entry, atHers, []media.ShelvedBook{{FirstAuthor: "Emily Dickinson", Author: "Emily Dickinson"}}, ""},
		{"it was hidden before the file came", entry, atHers, []media.ShelvedBook{with(hers, hidden(now.Add(-time.Hour)))}, ""},
		{"it is in a series", entry, atHers, []media.ShelvedBook{with(hers, func(b *media.ShelvedBook) { b.Series, b.SeriesRetitled = "All Poems", true })}, ""},
		{"the authors were put together", entry, atHers, []media.ShelvedBook{with(hers, hidden(now)), with(hers, func(b *media.ShelvedBook) { b.Author, b.HiddenAt = "J. A.", now })}, ""},
		{"the authors got one name", entry, atHers, []media.ShelvedBook{with(hers, func(b *media.ShelvedBook) { b.Author, b.HiddenAt = "j a", now })}, ""},
		{"the author got the old name of the other", entry, atHers, []media.ShelvedBook{with(hers, func(b *media.ShelvedBook) { b.Author, b.HiddenAt = "Austen, Jane", now })}, ""},

		{"in another series", inEmma, atPersuasion, []media.ShelvedBook{in("Persuasion", false)}, "a"},
		{"in one with another title now", inEmma, atPersuasion, []media.ShelvedBook{in("Persuasion (1817)", true)}, "a"},
		{"in one of these, and in the right one", inEmma, atPersuasion, []media.ShelvedBook{in("Persuasion (1817)", true), with(in("Persuasion", false), hidden(now))}, "b"},
		{"in another one, and that of the entry has another title now", inEmma, atPersuasion,
			[]media.ShelvedBook{with(inEmma, func(b *media.ShelvedBook) { b.SeriesRetitled = true }), in("Persuasion", false)}, "b"},
		{"in a third one", inEmma, atPersuasion, []media.ShelvedBook{in("Notes", false)}, ""},
		{"in none", inEmma, atPersuasion, []media.ShelvedBook{in("", false)}, ""},
		{"the series were put together", inEmma, atPersuasion, []media.ShelvedBook{with(in("Emma", true), hidden(now))}, ""},
		{"from a series, on an entry without", entry, atPersuasion, []media.ShelvedBook{in("Persuasion", false)}, "a"},

		{"nobody wrote it", entry, bookPlace{"", "", "Poems", false}, []media.ShelvedBook{hers}, "new"},
		{"nobody wrote it, and it had an entry", entry, bookPlace{"", "", "Poems", false}, []media.ShelvedBook{hers, {HiddenAt: now}}, "b"},
	} {
		s := New(newMockMediaService(), nil, nil, slog.New(slog.DiscardHandler))
		names := map[uuid.UUID]string{uuid.Nil: "new"}
		for i := range tc.namesakes {
			if tc.namesakes[i].ID == uuid.Nil {
				tc.namesakes[i].ID = uuid.New()
			}
			names[tc.namesakes[i].ID] = string(rune('a' + i))
		}
		file := media.AudiobookFile{FileID: uuid.New(), Since: now.Add(-time.Minute)}
		var got string
		if book := s.takenFrom(tc.entry, tc.place, file, tc.namesakes); book != nil {
			got = names[book.entry]
		}
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
		s.refiled.Store(file.FileID, struct{}{})
		if book := s.takenFrom(tc.entry, tc.place, file, tc.namesakes); book != nil {
			t.Errorf("%s: it is tried again", tc.name)
		}
	}
}

// It finds the same books as isBy does.
func TestShelf(t *testing.T) {
	names := []string{"", "Jane Austen", "Austen, Jane", "J. A.", "George MacDonald", "George Mac Donald", "Mac Donald, George"}
	var books []media.ShelvedBook
	for _, first := range names {
		for _, author := range names {
			books = append(books, media.ShelvedBook{ID: uuid.New(), FirstAuthor: first, Author: author})
		}
	}
	byAuthor := shelves(books)
	for _, name := range append(names, "Anne Bronte") {
		want := map[uuid.UUID]bool{}
		for _, book := range books {
			if isBy(book, name) {
				want[book.ID] = true
			}
		}
		got := byAuthor.by(name)
		if len(got) != len(want) || slices.ContainsFunc(got, func(b media.ShelvedBook) bool { return !want[b.ID] }) {
			t.Errorf("%q has %d books, want %d", name, len(got), len(want))
		}
	}
}

// mixedBooks is a library of audiobooks in which an older version has made one of those with one title. As
// with the database, what it has hidden of the others can come back.
type mixedBooks struct {
	*renamedBooks
	hidden  map[uuid.UUID]*media.Item
	refuses bool // to bring one back
}

// newMixedBooks reads files as newRenamedBooks does. The first one is on the entry that has stayed.
func newMixedBooks(t *testing.T, files ...string) *mixedBooks {
	quietCovers(t)
	l := &mixedBooks{newRenamedBooks(t, files...), map[uuid.UUID]*media.Item{}, false}
	probe := l.s.probeFile
	l.s = New(l, nil, serialConc{}, slog.New(slog.DiscardHandler))
	l.s.probeFile = probe
	for _, item := range l.items {
		if author := l.s.authorOf(context.Background(), item); item.Type == "audiobook" {
			item.OriginalTitle = &author.Title
		}
	}
	bookOf := func(item *media.Item) *media.Item {
		if item.Type == "audiobook_chapter" {
			return l.items[*item.ParentID]
		}
		return item
	}
	hide := func(item *media.Item) {
		l.hidden[item.ID] = item
		delete(l.items, item.ID)
	}
	stays := bookOf(l.items[l.fileByPath[l.path(files[0]+".flac")].MediaItemID])
	others := map[uuid.UUID]*media.Item{}
	for _, path := range l.rows {
		item := l.items[l.fileByPath[path].MediaItemID]
		if item == nil { // another file of its chapter has come before
			continue
		}
		book := bookOf(item)
		if book.ID == stays.ID || !media.SameTitle(book.Title, stays.Title) {
			continue
		}
		others[book.ID] = book
		into := stays
		if item.ID != book.ID {
			into = nil
			for _, chapter := range l.items {
				if derefUUID(chapter.ParentID) == stays.ID && chapter.Index != nil && item.Index != nil && *chapter.Index == *item.Index {
					into = chapter
				}
			}
		}
		if into == nil {
			item.ParentID = &stays.ID
			continue
		}
		for _, file := range l.fileByPath {
			if file.MediaItemID == item.ID {
				file.MediaItemID = into.ID
			}
		}
		hide(item)
	}
	for _, book := range others {
		hide(book)
	}
	for range 2 { // series, and then authors
		for _, item := range l.items {
			if (item.Type == "book_series" || item.Type == "book_author") && !slices.ContainsFunc(l.all(false), func(below *media.Item) bool { return derefUUID(below.ParentID) == item.ID }) {
				hide(item)
			}
		}
	}
	return l
}

func (l *mixedBooks) all(hidden bool) (items []*media.Item) {
	from := l.items
	if hidden {
		from = l.hidden
	}
	for _, item := range from {
		items = append(items, item)
	}
	return items
}

func (l *mixedBooks) since(path string) time.Time {
	return time.Unix(1_000_000, 0).Add(time.Duration(slices.Index(l.rows, path)) * time.Hour)
}

func (l *mixedBooks) ListSpreadAudiobooks(context.Context, uuid.UUID) (files []media.AudiobookFile, err error) {
	for _, path := range l.rows {
		file := l.fileByPath[path]
		item := l.items[file.MediaItemID]
		book := item.ID
		if item.Type == "audiobook_chapter" {
			book = *item.ParentID
		}
		files = append(files, media.AudiobookFile{BookID: book, ItemID: item.ID, FileID: file.ID, Number: item.Index, Path: path, Since: l.since(path)})
	}
	slices.SortStableFunc(files, func(a, b media.AudiobookFile) int { return strings.Compare(a.BookID.String(), b.BookID.String()) })
	return files, l.mixedErr
}

func (l *mixedBooks) ListAudiobookNamesakes(_ context.Context, _ uuid.UUID, titles []string) (books []media.ShelvedBook, err error) {
	for _, hidden := range []bool{false, true} {
		for _, item := range l.all(hidden) {
			if item.Type != "audiobook" || !slices.ContainsFunc(titles, func(title string) bool { return media.SameTitle(title, item.Title) }) {
				continue
			}
			book := media.ShelvedBook{ID: item.ID, FirstAuthor: *item.OriginalTitle}
			if hidden {
				book.HiddenAt = time.Unix(2_000_000, 0)
			}
			for _, chapter := range l.all(true) {
				if derefUUID(chapter.ParentID) == item.ID && chapter.Index != nil {
					book.HiddenChapters = append(book.HiddenChapters, *chapter.Index)
				}
			}
			for id := item.ParentID; id != nil; {
				above := l.items[*id]
				if above == nil {
					above = l.hidden[*id]
				}
				if above.Type == "book_series" {
					book.Series, book.SeriesRetitled = above.Title, len(above.LockedFields) > 0
				} else {
					book.Author = above.Title
				}
				id = above.ParentID
			}
			books = append(books, book)
		}
	}
	return books, l.dedupeErr
}

func (l *mixedBooks) RestoreAudiobook(_ context.Context, id uuid.UUID, going []uuid.UUID) error {
	if l.refuses {
		return media.ErrConflict
	}
	back := func(item *media.Item) {
		l.items[item.ID] = item
		delete(l.hidden, item.ID)
	}
	for at := &id; at != nil; {
		item := l.items[*at]
		if item == nil {
			item = l.hidden[*at]
			back(item)
		}
		at = item.ParentID
	}
	for _, chapter := range l.all(true) {
		if derefUUID(chapter.ParentID) == id && !slices.ContainsFunc(going, func(other uuid.UUID) bool {
			return l.items[other].Title == chapter.Title
		}) {
			back(chapter)
		}
	}
	return nil
}

// The entries come back with their files. If the scan is stopped before that, nothing has changed.
func TestTakeBooksApart_Stopped(t *testing.T) {
	l := newMixedBooks(t, "Jane Austen/Poems/01 One", "Anne Bronte/Poems/01 Eins", "Anne Bronte/Poems/02 Zwei")
	st, before := &scanState{misfiled: map[string]uuid.UUID{}}, len(l.items)
	l.s.takeBooksApart(context.Background(), l.id, st, []string{l.root})
	if len(st.takenBooks) != 2 || len(l.items) != before {
		t.Errorf("%d files are from another book, and there are %d entries instead of %d", len(st.takenBooks), len(l.items), before)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if l.s.takeBooksApart(stopped, l.id, st, []string{l.root}); len(st.takenBooks) != 0 {
		t.Error("a stopped scan goes on")
	}
}

// Up to v3.2.1, a scan made one of all audiobooks with one title. The next full one takes them apart.
func TestTakeBooksApart(t *testing.T) {
	poems := []string{"Jane Austen/Poems/01 One", "Anne Bronte/Poems/01 Eins", "Anne Bronte/Poems/02 Zwei"}
	sorted := []string{"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Jane Austen / Poems / 1 One"}
	for _, tc := range []struct {
		name  string
		files []string
		as    func(l *mixedBooks)
		mixed []string // before the scan, if that isn't clear
		want  []string
	}{
		{"by two authors", poems, nil, []string{"Jane Austen / Poems / 1 One", "Jane Austen / Poems / 1 One", "Jane Austen / Poems / 2 Zwei"}, sorted},
		{"in one file", []string{"Jane Austen/Poems", "Anne Bronte/Poems"}, nil, []string{"Jane Austen / Poems", "Jane Austen / Poems"}, []string{"Anne Bronte / Poems", "Jane Austen / Poems"}},
		{"in two formats", []string{"Jane Austen/Poems/01 One", "Anne Bronte/Poems/02 Zwei", "Anne Bronte/Poems/02 Zwei.m4b"}, nil,
			[]string{"Jane Austen / Poems / 1 One", "Jane Austen / Poems / 2 Zwei", "Jane Austen / Poems / 2 Zwei"},
			[]string{"Anne Bronte / Poems / 2 Zwei", "Anne Bronte / Poems / 2 Zwei", "Jane Austen / Poems / 1 One"}},
		{"from two series", []string{"Jane Austen/Emma/CD 1/01 Volume One", "Jane Austen/Persuasion/CD 1/01 Chapter 1", "Jane Austen/Persuasion/CD 1/02 Chapter 2"}, nil, nil, []string{
			"Jane Austen / Emma / CD 1 / 1 Volume One", "Jane Austen / Persuasion / CD 1 / 1 Chapter 1", "Jane Austen / Persuasion / CD 1 / 2 Chapter 2"}},
		{"from two series, and the older one was merged", []string{"Jane Austen/Persuasion/CD 1/01 Chapter 1", "Jane Austen/Emma/CD 1/01 Volume One", "Jane Austen/Emma/CD 1/02 Volume Two"}, nil,
			[]string{"Jane Austen / Persuasion / CD 1 / 1 Chapter 1", "Jane Austen / Persuasion / CD 1 / 1 Chapter 1", "Jane Austen / Persuasion / CD 1 / 2 Volume Two"},
			[]string{"Jane Austen / Emma / CD 1 / 1 Volume One", "Jane Austen / Emma / CD 1 / 2 Volume Two", "Jane Austen / Persuasion / CD 1 / 1 Chapter 1"}},
		{"by three, and the chapter of one has an older file of another", append(slices.Clone(poems), "Emily Dickinson/Poems/01 Uno", "Emily Dickinson/Poems/02 Due"), func(l *mixedBooks) {
			anne, emily := slices.Index(l.rows, l.path("Anne Bronte/Poems/02 Zwei.flac")), slices.Index(l.rows, l.path("Emily Dickinson/Poems/02 Due.flac"))
			l.rows[anne], l.rows[emily] = l.rows[emily], l.rows[anne]
		}, []string{"Jane Austen / Poems / 1 One", "Jane Austen / Poems / 1 One", "Jane Austen / Poems / 1 One", "Jane Austen / Poems / 2 Zwei", "Jane Austen / Poems / 2 Zwei"},
			append([]string{"Emily Dickinson / Poems / 1 Uno", "Emily Dickinson / Poems / 2 Due"}, sorted...)},
		{"the one that has stayed has an author with an edited name", poems, func(l *mixedBooks) { l.edit("Jane Austen", "J. A.") }, nil, []string{
			"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "J. A. <Jane Austen> / Poems / 1 One"}},
		{"the one that has stayed has another title", poems, func(l *mixedBooks) { l.edit("Poems", "Her Poems") }, nil, []string{
			"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Jane Austen / Her Poems <Poems> / 1 One"}},
		{"a book in one file, on one with chapters", []string{"Jane Austen/Poems/01 One", "Anne Bronte/Poems"}, nil, []string{"Jane Austen / Poems", "Jane Austen / Poems / 1 One"},
			[]string{"Anne Bronte / Poems", "Jane Austen / Poems / 1 One"}},
		{"a book in one file, on one with chapters, and it can't come back", []string{"Jane Austen/Poems/01 One", "Anne Bronte/Poems"}, func(l *mixedBooks) { l.refuses = true }, nil,
			[]string{"Anne Bronte <new> / Poems <new>", "Jane Austen / Poems / 1 One"}},
		{"it can't come back", poems, func(l *mixedBooks) { l.refuses = true }, nil, []string{
			"Anne Bronte <new> / Poems <new> / 1 Eins <new>", "Anne Bronte <new> / Poems <new> / 2 Zwei", "Jane Austen / Poems / 1 One"}},
		{"the others can't be read", poems, func(l *mixedBooks) { l.dedupeErr = errors.New("connection lost") }, nil, []string{
			"Jane Austen / Poems / 1 One", "Jane Austen / Poems / 1 One", "Jane Austen / Poems / 2 Zwei"}},
		{"the files can't be read", poems, func(l *mixedBooks) { l.mixedErr = errors.New("connection lost") }, nil, []string{
			"Jane Austen / Poems / 1 One", "Jane Austen / Poems / 1 One", "Jane Austen / Poems / 2 Zwei"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newMixedBooks(t, tc.files...)
			if tc.mixed != nil {
				l.wantBooks("before the scan", tc.mixed...)
			}
			if tc.as != nil {
				tc.as(l)
			}
			l.scan("")
			l.wantBooks("after the scan", tc.want...)
			l.scan("")
			l.reprobe()
			l.scan("")
			if l.mixedErr == nil && l.dedupeErr == nil {
				l.wantBooks("after two more", tc.want...)
			}
		})
	}
}
