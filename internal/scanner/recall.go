package scanner

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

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
	poster, fanart := s.isLost(ctx, item.PosterPath, roots), s.isLost(ctx, item.FanartPath, roots)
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
	s.lookUpAgain(ctx, item)
}

// isLost reports whether there is no file any more for a stored path of a picture.
func (s *Scanner) isLost(ctx context.Context, rel *string, roots []string) bool {
	return rel != nil && *rel != "" && !slices.ContainsFunc(roots, func(root string) bool {
		return s.posterExists(ctx, filepath.Join(root, filepath.FromSlash(*rel)))
	})
}

// replaceLostArtAbove is replaceLostArt for an item and those above it, after one of its
// files has moved, from one path to another. If that is because its folder has another name
// now, the pictures are in there (followArt).
func (s *Scanner) replaceLostArtAbove(ctx context.Context, id uuid.UUID, from, to string, roots []string) {
	var items []*media.Item
	for next := &id; next != nil; {
		item, err := s.media.GetItem(ctx, *next)
		if err != nil {
			break
		}
		items, next = append(items, item), item.ParentID
	}
	for _, item := range items {
		s.followArt(ctx, item, items[len(items)-1].ID, from, to, roots)
		s.replaceLostArt(ctx, item, roots)
	}
}

// followArt stores where the pictures of an item are that lay in a folder with another name. top is the item
// at the top, a show for a season.
func (s *Scanner) followArt(ctx context.Context, item *media.Item, top uuid.UUID, from, to string, roots []string) {
	var now media.ArtPaths
	paths := []struct{ was, is **string }{
		{&item.PosterPath, &now.Poster}, {&item.FanartPath, &now.Fanart}, {&item.ThumbPath, &now.Thumb},
		{&item.LogoPath, &now.Logo}, {&item.BannerPath, &now.Banner}, {&item.DiscArtPath, &now.DiscArt},
	}
	for _, path := range paths {
		if s.isLost(ctx, *path.was, roots) {
			*path.is = s.movedPicture(ctx, **path.was, item.LibraryID, top, from, to, roots)
		}
	}
	if now == (media.ArtPaths{}) {
		return
	}
	if err := s.media.MoveItemArt(ctx, item.ID, now); err != nil {
		s.logger.WarnContext(ctx, "store where moved pictures are failed", "item_id", item.ID, "err", err)
		return
	}
	for _, path := range paths {
		if *path.is != nil {
			*path.was = *path.is
		}
	}
}

// movedPicture returns where a picture is now that lay in a folder with another name, or nil if it isn't
// there. from and to are the paths of a file that has moved along with it: "Emma/CD 1/01.mp3" and
// "Emma (1815)/CD 1/01.mp3" for "Emma/<id>-poster.jpg".
//
// One that has no ID in its name, such as a film's poster.jpg, can be that of another title, if the file was
// moved into a folder that was there. So no other one may have files in there.
func (s *Scanner) movedPicture(ctx context.Context, rel string, libraryID, top uuid.UUID, from, to string, roots []string) *string {
	name := path.Base(rel)
	_, err := uuid.Parse(name[:min(len(name), 36)])
	hasID := err == nil
	for _, root := range roots {
		old := filepath.Join(root, filepath.FromSlash(rel))
		for was, is := from, to; was != is && !isLibraryRoot(was, roots) && !isLibraryRoot(is, roots); was, is = filepath.Dir(was), filepath.Dir(is) {
			below, ok := strings.CutPrefix(old, was)
			if !ok || below != "" && !os.IsPathSeparator(below[0]) {
				continue
			}
			now := is + below
			if !s.isPicture(ctx, now) {
				continue
			}
			if !hasID {
				titles, err := s.media.ListTitlesInFolder(ctx, libraryID, filepath.Dir(now))
				if err != nil || slices.ContainsFunc(titles, func(title media.FolderTitle) bool { return title.ID != top }) {
					return nil
				}
			}
			found := artworkPathOf(now, roots)
			return &found
		}
	}
	return nil
}
