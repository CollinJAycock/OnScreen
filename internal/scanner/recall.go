package scanner

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// fileTitle is what the file pass looks up an item of this type by, from the
// name of a file (media.ScanCache.FileTitle).
//
// A film's name has to have the year: without it, "movie.mkv" in one folder
// would be the "movie.mkv" that was in another.
func fileTitle(itemType, path string, roots []string) (title string, year *int) {
	switch itemType {
	case "movie":
		if title, year, _ = parseMovieFilename(path); year == nil {
			title = ""
		}
	case "show":
		if identity, ok := parseEpisodeIdentity(path); ok {
			title = identity.showTitle
		}
	case "home_video":
		title = homeVideoTitles(path, roots)[0]
	case "book":
		if !isEPUB(path) { // which has its title inside
			title = bookTitle(path, roots)
		}
	}
	return title, year
}

// fileKey is what a file is known by where its title says too little
// (media.ScanCache.FileKey).
func fileKey(itemType, path string, roots []string) string {
	if itemType == "home_video" {
		return homeVideoKey(path, roots)
	}
	return ""
}

// ownItem returns the item that a known file is on, own, which the file's name led to
// when it was filed there. nil if there is none of this type.
//
// The name need not lead to it again. The metadata or an edit can have given it
// another title since, and looked up by its own, a film that is replaced under its
// name, or only read again, would get a new item, without the watch progress. So
// the file stays, as long as goesBy says that it still belongs there.
func (s *Scanner) ownItem(ctx context.Context, libraryID uuid.UUID, own *uuid.UUID, itemType string) *media.Item {
	if own == nil {
		return nil
	}
	item, err := s.media.GetItem(ctx, *own)
	if err != nil || item.LibraryID != libraryID || item.Type != itemType {
		return nil
	}
	return item
}

// goesBy reports whether title, which a file's name, folder or tags give an item, is
// that item's, or whether it has another one for a reason: somebody has edited it, or
// it is that of the film, show or manga that the item was matched to.
func goesBy(item *media.Item, title string) bool {
	return media.SameTitle(item.Title, title) || slices.Contains(item.LockedFields, media.FieldTitle) ||
		item.TMDBID != nil || item.TVDBID != nil || item.AniListID != nil
}

// takesTitle is goesBy for a title that the file has inside, where it can have been
// corrected: then the item gets the new one. false if another item has that already.
// The file is a version of that one now.
func (s *Scanner) takesTitle(ctx context.Context, item *media.Item, title string) bool {
	if goesBy(item, title) {
		return true
	}
	if err := s.media.UpdateItemTitle(ctx, item.ID, title, sortTitle(title)); err != nil {
		if !errors.Is(err, media.ErrConflict) {
			s.logger.WarnContext(ctx, "retitle item failed", "item_id", item.ID, "title", title, "err", err)
		}
		return false
	}
	item.Title, item.SortTitle = title, sortTitle(title)
	return true
}

// replaceLostArt has an item that is back get new pictures if the ones it had
// are gone. They lie beside its files, and it is back for a file in another
// place, or for another one altogether. Their paths are cleared: an item without
// a picture gets one, like a new item does.
func (s *Scanner) replaceLostArt(ctx context.Context, item *media.Item, roots []string) {
	gone := func(rel *string) bool {
		if rel == nil || *rel == "" {
			return false
		}
		for _, root := range roots {
			if s.posterExists(ctx, filepath.Join(root, filepath.FromSlash(*rel))) {
				return false
			}
		}
		return true
	}
	poster, fanart := gone(item.PosterPath), gone(item.FanartPath)
	if !poster && !fanart {
		return
	}
	if err := s.media.ClearItemArtPaths(ctx, item.ID, poster, fanart); err != nil {
		s.logger.WarnContext(ctx, "clear the paths of lost pictures failed", "item_id", item.ID, "err", err)
		return
	}
	if poster {
		item.PosterPath = nil
	}
	if fanart {
		item.FanartPath = nil
	}
	if agent, ok := s.agent.(interface {
		Forget(context.Context, *media.Item)
	}); ok {
		agent.Forget(ctx, item)
	}
}

// replaceLostArtAbove is replaceLostArt for an item and those above it.
func (s *Scanner) replaceLostArtAbove(ctx context.Context, id uuid.UUID, roots []string) {
	for next := &id; next != nil; {
		item, err := s.media.GetItem(ctx, *next)
		if err != nil {
			return
		}
		s.replaceLostArt(ctx, item, roots)
		next = item.ParentID
	}
}
