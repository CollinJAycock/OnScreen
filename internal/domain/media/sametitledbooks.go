package media

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Two audiobooks can have one title. Whether they are one book is up to who they are by, and to their
// series (scanner.tellApart).

// ShelvedBook is an audiobook with the author and the series that it is filed under.
type ShelvedBook struct {
	ID             uuid.UUID
	Author, Series string // "" if there is none
	FirstAuthor    string // what the folder of the author, or the tags, called them: they can have another name

	// Of ListAudiobooksOfOneTitle:
	AuthorID, SeriesID uuid.UUID // uuid.Nil if there is none
	Year               *int
	TitleKey           string // what titles are compared by

	// Of ListAudiobookNamesakes:
	SeriesRetitled bool      // somebody has given the series another title
	HiddenAt       time.Time // zero if it is there
	HiddenChapters []int     // the numbers of those that are
}

// AudiobookFile is a file of an audiobook, on a chapter of it or on the book itself.
type AudiobookFile struct {
	BookID, ItemID, FileID uuid.UUID
	Number                 *int // of the chapter
	Path                   string
	Since                  time.Time // when the library has got to know it
}

// NameKey is what the names of authors are compared by, and those of series: "Austen, Jane" is Jane Austen,
// and "J. R. R. Tolkien" is JRR Tolkien.
func NameKey(name string) string {
	var words []string
	letters := false // the last word is one or more of these
	for _, word := range nameWords(name) {
		letter := utf8.RuneCountInString(word) == 1
		if letter && letters {
			words[len(words)-1] += word
		} else {
			words = append(words, word)
		}
		letters = letter
	}
	if len(words) == 0 {
		return strings.TrimSpace(name)
	}
	slices.Sort(words)
	return strings.Join(words, " ")
}

// ListAudiobooksOfOneTitle lists the audiobooks of a library that share their title with another one, title by
// title. The one that others are merged into, if they are one book, comes first. Those without files don't count.
func (s *Service) ListAudiobooksOfOneTitle(ctx context.Context, libraryID uuid.UUID) ([]ShelvedBook, error) {
	books, err := s.rw.ListAudiobooksOfOneTitle(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list audiobooks of one title: %w", err)
	}
	return books, nil
}

// MergeAudiobooksOfOneFolder makes one of the audiobooks whose chapters lie in one folder.
func (s *Service) MergeAudiobooksOfOneFolder(ctx context.Context, libraryID uuid.UUID) (DedupeResult, error) {
	pairs, err := s.rw.ListAudiobooksOfOneFolder(ctx, libraryID)
	if err != nil {
		return DedupeResult{}, fmt.Errorf("list audiobooks of one folder: %w", err)
	}
	return s.MergeAudiobooks(ctx, pairs)
}

// MergeAudiobooks makes one audiobook of two for each pair: the chapters go to the one that survives. Those of
// one number are versions of each other then. It does so for authors and series, too, whose books go along.
func (s *Service) MergeAudiobooks(ctx context.Context, pairs []DuplicatePair) (DedupeResult, error) {
	var res DedupeResult
	err := s.applyDedupePairs(ctx, pairs, "audiobook", &res)
	return res, err
}

// ListSpreadAudiobooks lists the files of the audiobooks that lie in more than one folder, and of those that have
// several files and no chapters, book by book, the oldest file first.
func (s *Service) ListSpreadAudiobooks(ctx context.Context, libraryID uuid.UUID) ([]AudiobookFile, error) {
	files, err := s.rw.ListSpreadAudiobooks(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list audiobooks in several folders: %w", err)
	}
	return files, nil
}

// ListAudiobookNamesakes lists the audiobooks with one of these titles, also the hidden ones, the oldest first.
func (s *Service) ListAudiobookNamesakes(ctx context.Context, libraryID uuid.UUID, titles []string) ([]ShelvedBook, error) {
	books, err := s.rw.ListAudiobookNamesakes(ctx, libraryID, titles)
	if err != nil {
		return nil, fmt.Errorf("list audiobooks with a title: %w", err)
	}
	return books, nil
}

// RestoreAudiobook brings back an audiobook that was merged into another one, with its author, its series and
// its chapters. Those that are still there, on the other book, are going to move back: no other one of their
// title or number comes back for them. ErrConflict if there is another author of that name by now.
func (s *Service) RestoreAudiobook(ctx context.Context, id uuid.UUID, going []uuid.UUID) error {
	if err := s.RestoreItemAncestry(ctx, id); err != nil {
		return err
	}
	if err := s.rw.RestoreAudiobookChapters(ctx, id, going); err != nil {
		return fmt.Errorf("bring back the chapters of audiobook %s: %w", id, err)
	}
	return nil
}
