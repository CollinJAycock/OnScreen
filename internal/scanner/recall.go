package scanner

import (
	"context"
	"path/filepath"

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
	if agent, ok := s.agent.(interface{ Forget(*media.Item) }); ok {
		agent.Forget(item)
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
