package media

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// RetitledBook is an author, a series or an audiobook that an admin has given another title, with one of the
// books below it, or itself, and a file of that. What it is known by to a scan is the folder of the file.
type RetitledBook struct {
	ID          uuid.UUID
	Type        string // "book_author", "book_series" or "audiobook"
	FirstAuthor string // who the book was by when it was filed
	File        AudiobookFile
}

// ListRetitledBooks lists the authors, the series and the audiobooks of a library that an admin has given another
// title, with the oldest file of each book below them in each folder.
func (s *Service) ListRetitledBooks(ctx context.Context, libraryID uuid.UUID) ([]RetitledBook, error) {
	books, err := s.rw.ListRetitledBooks(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list audiobooks with edited titles: %w", err)
	}
	return books, nil
}

// TitleKey is what SameTitle compares, for looking titles up.
func TitleKey(title string) string {
	key := titleKeyOf(title)
	return key.latin + "\x00" + key.other
}
