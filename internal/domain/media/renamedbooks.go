package media

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

// Somebody gives the folder of an audiobook another name, or that of its author or series. A scan reads
// the files one by one, and the first one doesn't say whether the others have moved as well. So it goes
// by the new names, and makes what isn't there yet. Only the chapters go along with their files
// (CreateItemParams.Corrected). When all files are read, the old entry takes the place of the new one
// (TakePlace).

// ListFilePathsBelow lists the active files of an item and of all items below it.
func (s *Service) ListFilePathsBelow(ctx context.Context, itemID uuid.UUID) ([]string, error) {
	paths, err := s.rw.ListFilePathsBelow(ctx, itemID)
	if err != nil {
		return nil, fmt.Errorf("list the files below %s: %w", itemID, err)
	}
	return paths, nil
}

// MoveListening is for an audiobook whose file is on another item now: a book of one file has got a folder, and is
// a chapter there, or the other way round. What the users have heard of it goes along, with their bookmarks.
func (s *Service) MoveListening(ctx context.Context, from, to uuid.UUID) error {
	if err := s.rw.MoveListening(ctx, from, to); err != nil {
		return fmt.Errorf("move what was heard of %s to %s: %w", from, to, err)
	}
	return nil
}

// TakePlace gives an audiobook, a chapter of it, its author or its series, older, the title and the place of a
// newer one, and all that is below that, and hides the newer one. The older one keeps what an admin has edited,
// and what the users have done with it.
//
// It is false if the newer one is more than another name for the older one: only if this scan has made it,
// or an earlier one for files that the library knew (IsBookRenamed), it is that.
func (s *Service) TakePlace(ctx context.Context, olderID, newerID uuid.UUID) (bool, error) {
	older, err := s.liveItem(ctx, olderID)
	if err != nil || older == nil {
		return false, err
	}
	newer, err := s.liveItem(ctx, newerID)
	if err != nil || newer == nil || newer.Type != older.Type {
		return false, err
	}
	if !scanCacheFrom(ctx).hasMade(newerID) {
		if renamed, err := s.rw.IsBookRenamed(ctx, olderID, newerID); err != nil || !renamed {
			return false, err
		}
	}

	// A chapter that is left on the older one has no file any more, and may have the number of one that
	// comes.
	left, err := s.rw.ListMediaItemChildren(ctx, olderID)
	if err != nil {
		return false, fmt.Errorf("list what is below %s: %w", olderID, err)
	}
	come, err := s.rw.ListMediaItemChildren(ctx, newerID)
	if err != nil {
		return false, fmt.Errorf("list what is below %s: %w", newerID, err)
	}
	numbers := map[int]bool{}
	for _, chapter := range come {
		if chapter.Index != nil {
			numbers[*chapter.Index] = true
		}
	}
	for _, chapter := range left {
		if chapter.Index != nil && numbers[*chapter.Index] {
			if err := s.rw.SetTrackNumber(ctx, chapter.ID, nil, chapter.DiscNumber); err != nil {
				return false, fmt.Errorf("take the number of chapter %s: %w", chapter.ID, err)
			}
		}
	}
	for _, item := range come {
		if err := s.rw.ReparentMediaItem(ctx, item.ID, &olderID); err != nil {
			return false, fmt.Errorf("move %s to %s: %w", item.ID, olderID, err)
		}
	}
	if err := s.rw.ReparentMediaFilesByItem(ctx, newerID, olderID); err != nil { // of a book of one file
		return false, fmt.Errorf("move the files of %s to %s: %w", newerID, olderID, err)
	}
	if err := s.MoveListening(ctx, newerID, olderID); err != nil {
		return false, err
	}
	if err := s.rw.SoftDeleteMediaItem(ctx, newerID); err != nil {
		return false, fmt.Errorf("hide %s: %w", newerID, err)
	}
	if err := s.rw.RefileBookItem(ctx, olderID, CreateItemParams{
		ParentID: newer.ParentID, Title: newer.Title, SortTitle: newer.SortTitle, OriginalTitle: newer.OriginalTitle, Number: newer.Index,
	}); err != nil {
		return false, fmt.Errorf("rename %s: %w", olderID, err)
	}
	return true, nil
}

// refileBook gives a chapter, or a book of one file, the title and the place of p. It keeps its number if p
// has none. If another chapter has that there, it has none either.
func (s *Service) refileBook(ctx context.Context, item *Item, p CreateItemParams) error {
	if p.Number == nil {
		p.Number = item.Index
	}
	err := s.rw.RefileBookItem(ctx, item.ID, p)
	if _, taken := takenBy(err); taken && p.Number != nil {
		p.Number = nil
		err = s.rw.RefileBookItem(ctx, item.ID, p)
	}
	return err
}
