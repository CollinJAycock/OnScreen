package scanner

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// Several authors have written "Poems", and many books have a "CD 1". Two audiobooks with one title are one
// book if they are by one author: the folder that their files lie in says who that is (tellApart). Up to v3.2.1,
// the title alone counted. Each scan merged all books of one title into one of them, and the chapters of one number
// were versions of each other then. A full scan takes them apart again (takeBooksApart).

// byline is who an audiobook is by, and what series it is from.
type byline struct {
	author, series     string    // "" if there is none
	authorID, seriesID uuid.UUID // their entries; uuid.Nil if there are none, or if only the names count
}

// tellApart says which of several audiobooks with one title are one: those with the same number. They are by one
// author, by the name or by the entry, and not from two series: "Emma/CD 1" and "Persuasion/CD 1" are two books.
// "Emma" and "Novels/Emma" are one, unless there is an "Emma" in another series, too.
func tellApart(books []byline) []int {
	type part struct{ author, series int }
	authors, series, parts, from := numbered{}, map[int]numbered{}, make([]part, len(books)), map[int]map[int]bool{}
	for i, book := range books {
		author := authors.of(book.author, book.authorID)
		if parts[i].author = author; from[author] == nil {
			series[author], from[author] = numbered{}, map[int]bool{}
		}
		if book.series != "" {
			parts[i].series = series[author].of(book.series, book.seriesID)
			from[author][parts[i].series] = true
		}
	}
	which, numbers := make([]int, len(books)), map[part]int{}
	for i, p := range parts {
		if len(from[p.author]) == 1 {
			p.series = 0
		}
		if _, known := numbers[p]; !known {
			numbers[p] = len(numbers)
		}
		which[i] = numbers[p]
	}
	return which
}

// numbered has a number for each author, or series: by the name, as media.NameKey has it, and by the entry.
type numbered map[any]int

func (n numbered) of(name string, id uuid.UUID) int {
	keys := []any{media.NameKey(name), id}
	if id == uuid.Nil {
		keys = keys[:1]
	}
	number := len(n) + 1
	for _, key := range keys {
		if known := n[key]; known > 0 {
			number = known
			break
		}
	}
	for _, key := range keys {
		n[key] = cmp.Or(n[key], number)
	}
	return number
}

// ownPlace returns which of the places that the files of a book lie in is its own, should they be of several books:
// the one that it is filed by, or else the first, that of the oldest file.
func ownPlace(places []bookPlace, book media.ShelvedBook) int {
	return max(0, slices.IndexFunc(places, func(p bookPlace) bool { return isBy(book, p.author) && media.SameTitle(book.Series, p.series) }))
}

// isBy reports whether an audiobook is by an author, or was by the folders when it was filed.
func isBy(book media.ShelvedBook, author string) bool {
	return isSameName(book.FirstAuthor, author) || isSameName(book.Author, author)
}

// mergeAudiobooks makes one of the audiobooks that a library has twice (tellApart): an author can have two
// folders, "Jane Austen" and "Austen, Jane".
//
// Of a file at the top of the library, the tags say who it is by. Two of them with one title are two books if
// their tags name different authors, although one of these can be the narrator, or the publisher: a book that is
// there twice is a nuisance, but one that has become a version of another one is gone.
func (s *Scanner) mergeAudiobooks(ctx context.Context, libraryID uuid.UUID) (media.DedupeResult, error) {
	books, err := s.media.ListAudiobooksOfOneTitle(ctx, libraryID)
	if err != nil {
		return media.DedupeResult{}, err
	}
	var twice []media.DuplicatePair
	for len(books) > 0 {
		n := slices.IndexFunc(books, func(b media.ShelvedBook) bool { return b.TitleKey != books[0].TitleKey })
		if n < 0 {
			n = len(books)
		}
		lines, first := make([]byline, n), map[int]media.ShelvedBook{}
		for i, book := range books[:n] {
			lines[i] = byline{cmp.Or(book.FirstAuthor, book.Author), book.Series, book.AuthorID, book.SeriesID}
		}
		for i, which := range tellApart(lines) {
			book, kept := books[i], first[which]
			switch {
			case kept.ID == uuid.Nil:
				first[which] = book
			case kept.Year == nil || book.Year == nil || *kept.Year == *book.Year:
				twice = append(twice, media.DuplicatePair{LoserID: book.ID, SurvivorID: kept.ID})
			}
		}
		books = books[n:]
	}
	if len(twice) == 0 {
		return media.DedupeResult{}, nil
	}
	return s.media.MergeAudiobooks(ctx, twice)
}

// takenBook is an audiobook that an older scanner has merged into another one of its title.
type takenBook struct {
	entry    uuid.UUID   // the one that it had, or uuid.Nil if it gets a new one
	chapters []uuid.UUID // those that go back to it as they are
	hidden   []int       // the numbers of those that the merge has hidden, as the other book had one with that
	back     sync.Once   // see entryOf
}

// hasHidden reports whether a merge has hidden the book's own chapter with this number. Then the one that is there is
// another book's.
func (b *takenBook) hasHidden(number *int) bool {
	return number != nil && slices.Contains(b.hidden, *number)
}

// takenBookAt returns the book that the file at path is from, if it is on another one's entry; else nil.
func (st *scanState) takenBookAt(path string) *takenBook {
	if st == nil {
		return nil
	}
	return st.takenBooks[path]
}

// entryOf returns the entry of such a book with its author and its series, by type, for one of its files. The first
// one brings it back: without a file, it would be hidden again by another scan, or be seen if this one is stopped.
func (s *Scanner) entryOf(ctx context.Context, book *takenBook, roots []string) map[string]*media.Item {
	book.back.Do(func() { s.bringBackBook(ctx, book, roots) })
	if book.entry == uuid.Nil {
		return nil
	}
	in, err := s.withAbove(ctx, book.entry)
	if err != nil {
		s.logger.WarnContext(ctx, "read the entry of an audiobook failed", "book_id", book.entry, "err", err)
	}
	return in
}

// takeBooksApart looks for audiobooks that are several with one title. It runs before the file pass, and marks the
// files that are on the entry of another book (hasMisfiled).
//
// The entry stays with the book that it is filed by, with all that the users have heard since. Another one gets back
// what it had: the merge has only hidden that, with its progress, its favourites and its edits. A chapter without a
// file of the book that stays goes to the one that it is from.
func (s *Scanner) takeBooksApart(ctx context.Context, libraryID uuid.UUID, st *scanState, roots []string) {
	files, err := s.media.ListSpreadAudiobooks(ctx, libraryID)
	if err != nil {
		s.logger.WarnContext(ctx, "look for audiobooks that are several with one title failed", "library_id", libraryID, "err", err)
		return
	}
	st.takenBooks = map[string]*takenBook{}
	for len(files) > 0 && ctx.Err() == nil {
		n := slices.IndexFunc(files, func(f media.AudiobookFile) bool { return f.BookID != files[0].BookID })
		if n < 0 {
			n = len(files)
		}
		s.takeBookApart(ctx, libraryID, files[:n], st, roots)
		files = files[n:]
	}
}

func (s *Scanner) takeBookApart(ctx context.Context, libraryID uuid.UUID, files []media.AudiobookFile, st *scanState, roots []string) {
	places, lines, titles := make([]bookPlace, len(files)), make([]byline, len(files)), map[string]bool{}
	for i, file := range files {
		places[i] = placeOf(file.Path, roots)
		lines[i], titles[places[i].title] = byline{author: places[i].author, series: places[i].series}, true
	}
	which := tellApart(lines)
	if slices.Max(which) == 0 {
		return
	}
	entry, book := s.shelvedBook(ctx, files[0].BookID)
	if book == nil {
		return
	}
	titles[book.Title] = true
	namesakes, err := s.media.ListAudiobookNamesakes(ctx, libraryID, slices.Collect(maps.Keys(titles)))
	if err != nil {
		s.logger.WarnContext(ctx, "look for audiobooks with a title failed", "book_id", entry.ID, "err", err)
		return
	}
	byAuthor := shelves(namesakes)
	others := map[int]*takenBook{which[ownPlace(places, entry)]: nil}
	for i, n := range which {
		if _, known := others[n]; !known {
			others[n] = s.takenFrom(entry, places[i], files[i], byAuthor.by(places[i].author))
		}
	}

	stays, goes, own := map[uuid.UUID]bool{entry.ID: true}, map[uuid.UUID]*takenBook{}, []string{}
	for i, file := range files {
		other, isFrom := others[which[i]], goes[file.ItemID]
		if other == nil {
			stays[file.ItemID], own = true, append(own, file.Path)
		} else if isFrom == nil || isFrom.hasHidden(file.Number) && !other.hasHidden(file.Number) {
			goes[file.ItemID] = other
		}
	}
	if len(own) == len(files) {
		return
	}
	s.logger.InfoContext(ctx, "an audiobook was made of several with one title; taking them apart",
		"library_id", libraryID, "book_id", book.ID, "title", book.Title)
	for i, file := range files {
		if other := others[which[i]]; other != nil {
			moves := uuid.Nil
			if !stays[file.ItemID] && goes[file.ItemID] == other {
				moves, other.chapters = file.ItemID, append(other.chapters, file.ItemID)
			}
			st.misfiled[file.Path], st.takenBooks[file.Path] = moves, other
		}
	}
	s.keepOwnBookCover(ctx, book, own, roots)
}

// shelvedBook reads an audiobook with what it is filed under. book is nil if it isn't there any more.
func (s *Scanner) shelvedBook(ctx context.Context, id uuid.UUID) (entry media.ShelvedBook, book *media.Item) {
	in, err := s.withAbove(ctx, id)
	if err != nil {
		return entry, nil
	}
	book = in["audiobook"]
	if entry.ID = id; book.OriginalTitle != nil {
		entry.FirstAuthor = *book.OriginalTitle
	}
	if author := in["book_author"]; author != nil {
		entry.Author, entry.AuthorID = author.Title, author.ID
	}
	if series := in["book_series"]; series != nil {
		entry.Series, entry.SeriesID = series.Title, series.ID
	}
	return entry, book
}

// shelf has audiobooks by the names of their authors. Thousands of books can have a "CD 1".
type shelf map[string][]media.ShelvedBook

func shelves(books []media.ShelvedBook) shelf {
	byAuthor := shelf{}
	for _, book := range books {
		keys := append(authorKeys(book.FirstAuthor), authorKeys(book.Author)...)
		slices.Sort(keys)
		for _, key := range slices.Compact(keys) {
			byAuthor[key] = append(byAuthor[key], book)
		}
	}
	return byAuthor
}

// by returns the books that isBy says are by an author.
func (s shelf) by(author string) []media.ShelvedBook {
	keys := authorKeys(author)
	books := slices.Clone(s[keys[0]])
	for _, book := range s[keys[1]] {
		if !slices.ContainsFunc(books, func(b media.ShelvedBook) bool { return b.ID == book.ID }) {
			books = append(books, book)
		}
	}
	return books
}

// authorKeys are what isSameName compares: two names that have one in common are one author's.
func authorKeys(name string) []string {
	return []string{"title " + media.TitleKey(name), "name " + media.NameKey(name)}
}

// takenFrom returns the book that the files in a place are from while they are on the entry of another one, and nil
// if they belong there. file is the oldest of them.
//
// They are from another one if that has an entry of its own, or had one that a merge has hidden. If it was below this
// one's author, they belong there: somebody has given two authors one name, or two series, and so their books are one.
// Nobody can have chosen that for a file without an author.
func (s *Scanner) takenFrom(entry media.ShelvedBook, place bookPlace, file media.AudiobookFile, namesakes []media.ShelvedBook) *takenBook {
	if _, tried := s.refiled.Load(file.FileID); tried {
		return nil // it can't be read, or stored
	}
	namesakes = slices.DeleteFunc(slices.Clone(namesakes), func(b media.ShelvedBook) bool {
		return b.ID == entry.ID || !isBy(b, place.author) || (b.SeriesID != uuid.Nil) != (place.series != "") ||
			!media.SameTitle(b.Series, place.series) && !b.SeriesRetitled || !b.HiddenAt.IsZero() && b.HiddenAt.Before(file.Since)
	})
	switch {
	case slices.ContainsFunc(namesakes, func(b media.ShelvedBook) bool {
		return (b.AuthorID == entry.AuthorID || isBy(entry, b.Author)) && (b.SeriesID == entry.SeriesID || media.SameTitle(b.Series, entry.Series))
	}):
		return nil
	case len(namesakes) > 0:
		its := slices.MinFunc(namesakes, func(a, b media.ShelvedBook) int { // the oldest of them
			return cmp.Or(falseFirst(!media.SameTitle(a.Series, place.series), !media.SameTitle(b.Series, place.series)), falseFirst(!a.HiddenAt.IsZero(), !b.HiddenAt.IsZero()))
		})
		return &takenBook{entry: its.ID, hidden: its.HiddenChapters}
	case place.author == "":
		return &takenBook{}
	}
	return nil
}

func falseFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

// bringBackBook brings back what a merge has hidden of an audiobook: its entry with the author and the series, and the
// chapters. It gets a new entry if there is another author with that name by now.
func (s *Scanner) bringBackBook(ctx context.Context, book *takenBook, roots []string) {
	if book.entry == uuid.Nil {
		return
	}
	if err := s.media.RestoreAudiobook(ctx, book.entry, book.chapters); err != nil {
		if !errors.Is(err, media.ErrConflict) {
			s.logger.WarnContext(ctx, "bring back an audiobook failed", "book_id", book.entry, "err", err)
		}
		book.entry = uuid.Nil
		return
	}
	if in, err := s.withAbove(ctx, book.entry); err == nil {
		for _, item := range in {
			s.replaceLostArt(ctx, item, roots)
		}
	}
}

// keepOwnBookCover is keepOwnCover for an audiobook: if its cover lies with files that aren't its own any more, it
// gets a new one, and so does the author who has the same. One that wasn't made from those files goes along with it.
func (s *Scanner) keepOwnBookCover(ctx context.Context, book *media.Item, files, roots []string) {
	cover := s.resolveArtworkPath(ctx, book.PosterPath, roots)
	if cover == "" || slices.ContainsFunc(files, func(path string) bool { return isBelow(path, filepath.Dir(cover)) }) {
		return
	}
	if made, isMade := s.madeFrom(ctx, cover, book.ID); isMade && !made.LookedUp && isPictureOf(book, cover) {
		if err := s.media.ClearItemArtPaths(ctx, book.ID, true, false); err != nil {
			s.logger.WarnContext(ctx, "clear the path of a cover failed", "book_id", book.ID, "err", err)
			return
		}
		s.deletePicture(ctx, cover)
	}
	if _, author := s.drawMovedBook(ctx, book.ID, files[0], roots); author != nil {
		s.shareAnotherCover(ctx, author.ID, []string{*book.PosterPath}, roots)
	}
}
