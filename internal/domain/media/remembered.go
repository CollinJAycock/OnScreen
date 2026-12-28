package media

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// A scan hides an item when its files are missing, and the library remembers it
// for a while (ADR-011). Usually the files themselves are back at some point:
// their drive was away. This is for the other case: the drive has died, and now
// there is another copy of the film or episode. Where a scan would make a new
// item for it, recall brings the remembered one back, with the watch progress
// and everything that was edited.

// RememberedItem is an item that is hidden because its files are missing: what
// another copy of it is recognized by.
type RememberedItem struct {
	ID            uuid.UUID
	Type          string
	ParentID      *uuid.UUID
	Title         string
	OriginalTitle *string
	Year          *int
	Index         *int
	DiscNumber    *int
	TMDBID        *int
	FilePaths     []string // the missing files, also those of the items below it
}

// LoadRemembered reads what a library remembers into the scan's cache. A scan
// calls it before it looks at any file, as it brings items back and moves their
// files along (MoveMissingFile), and what a file was called says what it was.
func (s *Service) LoadRemembered(ctx context.Context, libraryID uuid.UUID) error {
	_, err := scanCacheFrom(ctx).rememberedItems(ctx, libraryID, s.rw.ListRememberedItems)
	return err
}

// recall brings back the item that p's file belongs to, if the library still
// remembers it. It returns nil if there is none, and a new one has to be made.
func (s *Service) recall(ctx context.Context, p CreateItemParams) (*Item, error) {
	if p.Type == "photo" {
		return nil, nil // two cameras both have an IMG_0001
	}
	cache := scanCacheFrom(ctx)
	remembered, err := cache.rememberedItems(ctx, p.LibraryID, s.rw.ListRememberedItems)
	if err != nil {
		return nil, err
	}
	r := remembered.find(p)
	if r == nil {
		return nil, nil
	}

	// It can be back already, for another file of this scan.
	item, err := s.rw.GetMediaItem(ctx, r.ID)
	if err == nil {
		return &item, nil
	}
	if !errors.Is(mapNotFound(err), ErrNotFound) {
		return nil, err
	}
	// Or it has been deleted in the app since the scan read the list. Then its
	// files are no longer known, and it stays deleted.
	if !slices.ContainsFunc(r.FilePaths, func(path string) bool {
		f, err := s.rw.GetMediaFileByPath(ctx, path)
		return err == nil && f.Status == "missing"
	}) {
		return nil, nil
	}
	if err := s.RestoreItemAncestry(ctx, r.ID); errors.Is(err, ErrConflict) {
		return nil, nil // something else has its place by now
	} else if err != nil {
		return nil, err
	}
	if item, err = s.rw.GetMediaItem(ctx, r.ID); err != nil {
		return nil, err
	}
	if cache != nil && cache.OnRecall != nil {
		cache.OnRecall(ctx, &item)
	}
	return &item, nil
}

// rememberedItems is what a library remembers, laid out for looking it up: a
// scan can add thousands of files while the items of thousands more are
// remembered.
type rememberedItems map[rememberedPlace][]*rememberedEntry

type rememberedPlace struct {
	itemType string
	parent   uuid.UUID // uuid.Nil at the top level
}

type rememberedEntry struct {
	RememberedItem
	titles []string // as rememberedTitle has them
	// names are the titles and years that a scan makes of the missing files'
	// names. Only read when they are needed.
	names func() []fileName
}

type fileName struct {
	title string
	year  *int
}

// rememberedItems reads what a library remembers, once per scan. Without a
// cache (outside a scan) it is read each time.
func (c *ScanCache) rememberedItems(ctx context.Context, libraryID uuid.UUID, list func(context.Context, uuid.UUID) ([]RememberedItem, error)) (rememberedItems, error) {
	var fileTitle func(itemType, path string) (string, *int)
	if c != nil {
		c.rememberedMu.Lock()
		defer c.rememberedMu.Unlock()
		if known, ok := c.remembered[libraryID]; ok {
			return known, nil
		}
		fileTitle = c.FileTitle
	}
	items, err := list(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	out := rememberedItems{}
	for _, it := range items {
		e := &rememberedEntry{RememberedItem: it, titles: []string{rememberedTitle(it.Title)}}
		// Of a book, the original title is the author.
		if it.OriginalTitle != nil && (it.Type == "movie" || it.Type == "show") {
			e.titles = append(e.titles, rememberedTitle(*it.OriginalTitle))
		}
		e.names = sync.OnceValue(func() (names []fileName) {
			if fileTitle == nil {
				return nil
			}
			for _, path := range e.FilePaths {
				title, year := fileTitle(e.Type, path)
				n := fileName{rememberedTitle(title), year}
				if title != "" && !slices.ContainsFunc(names, func(o fileName) bool { return o.title == n.title && sameNumber(o.year, n.year) }) {
					names = append(names, n)
				}
			}
			return names
		})
		place := rememberedPlace{itemType: it.Type}
		if it.ParentID != nil {
			place.parent = *it.ParentID
		}
		out[place] = append(out[place], e)
	}
	if c != nil {
		if c.remembered == nil {
			c.remembered = map[uuid.UUID]rememberedItems{}
		}
		c.remembered[libraryID] = out
	}
	return out, nil
}

// find returns the item that p looks up, the surest match first, or nil.
func (m rememberedItems) find(p CreateItemParams) (best *rememberedEntry) {
	place := rememberedPlace{itemType: p.Type}
	if p.ParentID != nil {
		place.parent = *p.ParentID
	}
	title, bestRank := rememberedTitle(p.Title), 0
	for _, e := range m[place] {
		if rank := e.rank(&p, title); rank > bestRank {
			best, bestRank = e, rank
		}
	}
	return best
}

// rank says how sure it is that p is this item. 0: it isn't.
//
// The rules are those for the items that are there (findItemByTitle,
// findHierarchyItem), but stricter. If one of those is taken for the new file,
// the user has two copies of one film where they expected two films, and can see
// the other one. Here the new film would have the title, picture and watch
// progress of one that is gone. So a show isn't known by its folder: that may be
// one for all that is new.
//
// The names of the missing files count for more than the item's title. That may
// have changed since, with the metadata or by an admin's edit.
func (e *rememberedEntry) rank(p *CreateItemParams, title string) int {
	sameTitle := title != "" && slices.Contains(e.titles, title)
	switch {
	case p.Type == "season", p.Type == "episode" && p.ParentID != nil:
		// Only their number tells them apart: "TBA" is many episodes.
		if p.Index != nil && sameNumber(e.Index, p.Index) {
			return 1
		}
		return 0

	case p.ParentID != nil:
		if e.sameName(p) {
			return 3
		}
		// A track's number alone doesn't do: on another edition of the album it
		// is another song. But of three "Interlude"s it says which.
		if !sameTitle || e.Index != nil && p.Index != nil && *e.Index != *p.Index ||
			e.DiscNumber != nil && *e.DiscNumber != TrackDisc(p.DiscNumber) {
			return 0
		}
		if sameNumber(e.Index, p.Index) {
			return 2
		}
		return 1

	case p.TMDBID != nil && e.TMDBID != nil:
		if *p.TMDBID == *e.TMDBID {
			return 5
		}
		return 0

	case e.sameName(p):
		return 4
	case slices.ContainsFunc(e.names(), func(n fileName) bool { return n.title == title && sameNumber(n.year, p.Year) }):
		return 3

	case !sameTitle, p.Type == "home_video": // every year has its "Birthday"
		return 0
	case sameNumber(e.Year, p.Year):
		return 2
	case e.Year == nil, p.Year == nil:
		return 1
	}
	return 0
}

// sameName reports whether one of the missing files had the new one's name, but
// for the extension, in the same folder.
func (e *rememberedEntry) sameName(p *CreateItemParams) bool {
	name := strings.TrimSuffix(p.FilePath, filepath.Ext(p.FilePath))
	return slices.ContainsFunc(e.FilePaths, func(path string) bool {
		return strings.TrimSuffix(path, filepath.Ext(path)) == name
	})
}

// rememberedTitle is what titles are compared by, as SameTitle does. A title
// without any letter or digit ("???") is only the same as itself.
func rememberedTitle(title string) string {
	if key := titleKeyOf(title); key != (titleKey{}) {
		return key.latin + "\x00" + key.other
	}
	return strings.ToLower(strings.TrimSpace(title))
}

func sameNumber(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
