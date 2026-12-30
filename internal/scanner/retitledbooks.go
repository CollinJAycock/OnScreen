package scanner

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// An admin gives an audiobook, its author or its series another title. The files that a library knows stay on
// their entries, whatever these are called (goesBy). A new file has none yet, and its folder has the old name. But
// the files that lie there already say whose folder it is.

// bookKey is what the folder of an author, a series or a book is known by. The author of a file at the top of the
// library is the one in its tags.
type bookKey struct{ level, author, series, title string }

func (p bookPlace) key(level string) bookKey {
	key := bookKey{level: level, author: media.TitleKey(p.author)}
	if level != "book_author" {
		key.series = media.TitleKey(p.series)
	}
	if level == "audiobook" {
		key.title = media.TitleKey(p.title)
	}
	return key
}

// retitledBook is the entry that a folder belongs to: somebody has given it another title, or what it lies in.
type retitledBook struct {
	id    uuid.UUID // uuid.Nil if there are two
	place bookPlace // of one of its files
}

// loadRetitledBooks notes which folders belong to authors, series and audiobooks with an edited title. A scan does so
// before the file pass, as that gives the files the names that they have now.
func (s *Scanner) loadRetitledBooks(ctx context.Context, libraryID uuid.UUID, st *scanState, roots []string) {
	books, err := s.media.ListRetitledBooks(ctx, libraryID)
	if err != nil {
		s.logger.WarnContext(ctx, "look for audiobooks with edited titles failed", "library_id", libraryID, "err", err)
		return
	}
	places, strange := make([]bookPlace, len(books)), []string{}
	for i, book := range books {
		if places[i] = bookPlaceOf(book.File.Path, roots); places[i].author == "" {
			places[i].author = book.FirstAuthor // from the tags
		}
		if !isSameName(places[i].author, book.FirstAuthor) {
			strange = append(strange, places[i].title)
		}
	}
	// A book can have files from the folder of another author. If an older scanner has put them there, that isn't
	// this one's.
	var namesakes []media.ShelvedBook
	if len(strange) > 0 {
		if namesakes, err = s.media.ListAudiobookNamesakes(ctx, libraryID, strange); err != nil {
			s.logger.WarnContext(ctx, "look for audiobooks with a title failed", "library_id", libraryID, "err", err)
			return
		}
	}
	st.retitledBooks = map[bookKey]retitledBook{}
	add := func(level string, place bookPlace, id uuid.UUID) {
		if known, ok := st.retitledBooks[place.key(level)]; ok && known.id != id {
			id = uuid.Nil
		}
		st.retitledBooks[place.key(level)] = retitledBook{id, place}
	}
	for i, book := range books {
		if st.takenBookAt(book.File.Path) != nil {
			continue
		}
		if !isSameName(places[i].author, book.FirstAuthor) {
			entry, _ := s.shelvedBook(ctx, book.File.BookID)
			if s.takenFrom(entry, places[i], book.File, namesakes) != nil {
				continue
			}
		}
		if add(book.Type, places[i], book.ID); places[i].inFolder {
			add("audiobook", places[i], book.File.BookID)
		}
	}
}

// retitledBookAt returns the author, the series or the book that a file belongs to by the folder that it lies in, if
// that has another name than the folder. parent is what it has to lie in. If there is an entry with the folder's
// name, too, that decides, and it is nil.
func (s *Scanner) retitledBookAt(ctx context.Context, libraryID uuid.UUID, level string, place bookPlace, parent *media.Item) *media.Item {
	st := scanStateFrom(ctx)
	if st == nil || st.retitledBooks[place.key(level)].id == uuid.Nil {
		return nil
	}
	item, err := s.media.GetItem(ctx, st.retitledBooks[place.key(level)].id)
	if err != nil || (parent == nil) != (item.ParentID == nil) || parent != nil && *item.ParentID != parent.ID {
		return nil
	}
	if other := s.bookNamed(ctx, libraryID, level, place, parent); other != nil && other.ID != item.ID {
		return nil
	}
	return item
}

// bookNamed returns the author, the series or the book with the name of the folder that a file lies in, or nil.
func (s *Scanner) bookNamed(ctx context.Context, libraryID uuid.UUID, level string, place bookPlace, parent *media.Item) *media.Item {
	if parent == nil {
		item, err := s.media.FindTopLevelItem(ctx, libraryID, level, place.author)
		if err != nil {
			return nil
		}
		return item
	}
	siblings, err := s.media.ListChildren(ctx, parent.ID)
	if err != nil {
		return nil
	}
	i := slices.IndexFunc(siblings, func(item media.Item) bool { return item.Type == level && media.SameTitle(item.Title, place.at(level)) })
	if i < 0 {
		return nil
	}
	return &siblings[i]
}

// joinRetitledBooks puts an author or a series that has the name of a folder to the one that the folder belongs to:
// it is there because up to v3.2.1, new files got an entry with that name. They are the same author, and the title that
// an admin has given them stays, as do the progress and the favourites in the books that move there. It stays if it has
// other files as well, or if somebody has edited it, too. Books are put together by their folders anyway
// (ListAudiobooksOfOneFolder).
func (s *Scanner) joinRetitledBooks(ctx context.Context, libraryID uuid.UUID, st *scanState, roots []string) {
	for _, level := range bookLevels[:2] {
		var pairs []media.DuplicatePair
		for key, retitled := range st.retitledBooks {
			if key.level != level || retitled.id == uuid.Nil {
				continue
			}
			in, err := s.withAbove(ctx, retitled.id)
			if err != nil {
				continue
			}
			var parent *media.Item
			if level == "book_series" {
				parent = in["book_author"]
			}
			second := s.bookNamed(ctx, libraryID, level, retitled.place, parent)
			if second == nil || second.ID == retitled.id {
				continue
			}
			if second, err = s.media.GetItem(ctx, second.ID); err != nil || len(second.LockedFields) > 0 ||
				!s.allBelow(ctx, second.ID, roots, func(path string) bool { return placeOf(path, roots).key(level) == key }) {
				continue
			}
			s.logger.InfoContext(ctx, "an author or a series with an edited title has a second entry; putting them together",
				"library_id", libraryID, "item_id", retitled.id, "title", in[level].Title, "second", second.Title)
			pairs = append(pairs, media.DuplicatePair{LoserID: second.ID, SurvivorID: retitled.id})
		}
		if _, err := s.media.MergeAudiobooks(ctx, pairs); err != nil {
			s.logger.WarnContext(ctx, "put the second entry of an author or a series to the first one failed", "library_id", libraryID, "err", err)
		}
	}
}
