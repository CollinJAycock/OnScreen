package media

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// A scan hides an item when its files are missing, and the library remembers it
// for a while (ADR-011). Usually the files themselves are back at some point:
// their drive was away. This is for the other case: the drive has died, and now
// there is another copy of the film or episode. Where a scan would make a new
// item for it, recall brings the remembered one back, with the watch progress
// and everything that was edited.
//
// A file can also be renamed or replaced between two scans, so that none has
// seen it missing. Its item is still there then (takeOver).

// RememberedItem is what another copy of an item is recognized by. The item is
// hidden, as its files are missing, or it is live (ListItemFilePaths).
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
	ReleaseGroup  *uuid.UUID // of a song: its album in MusicBrainz
	DurationMS    *int64
	TitleEdited   bool     // somebody has given it its title
	FilePaths     []string // its (missing) files, also those of the items below it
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
		return s.takeOver(ctx, cache, p)
	}

	// It can be back already, for another file of this scan.
	item, err := s.rw.GetMediaItem(ctx, r.ID)
	if err == nil && p.Album != nil {
		return nil, nil // findAlbum knows more songs of it by now, and hasn't taken it
	} else if err == nil {
		return &item, nil
	}
	if !errors.Is(mapNotFound(err), ErrNotFound) {
		return nil, err
	}
	return s.bringBack(ctx, r.ID, r.FilePaths)
}

// bringBack brings a hidden item back that had these files. nil if it can't be.
func (s *Service) bringBack(ctx context.Context, id uuid.UUID, paths []string) (*Item, error) {
	// It can have been deleted in the app since the scan read the list. Then its
	// files are no longer known, and it stays deleted.
	if !slices.ContainsFunc(paths, func(path string) bool {
		f, err := s.rw.GetMediaFileByPath(ctx, path)
		return err == nil && f.Status == "missing"
	}) {
		return nil, nil
	}
	if err := s.RestoreItemAncestry(ctx, id); errors.Is(err, ErrConflict) {
		return nil, nil // something else has its place by now
	} else if err != nil {
		return nil, err
	}
	item, err := s.rw.GetMediaItem(ctx, id)
	if err != nil {
		return nil, err
	}
	if cache := scanCacheFrom(ctx); cache != nil && cache.OnRecall != nil {
		cache.OnRecall(ctx, &item)
	}
	return &item, nil
}

// takeOver finds the live item whose file p's file has replaced, or was, since
// the last scan. It is nil if there is none.
//
// Mostly the item is found by its title before. This is for one that has another
// title than its file's name says, from the metadata or an edit. So the names
// decide here, and that the old file is gone: as long as it is there, the item is
// what somebody has made of that file, and the new one is what its name says.
//
// Episodes and songs are found by their number, so only the items at the top of a
// library matter.
func (s *Service) takeOver(ctx context.Context, cache *ScanCache, p CreateItemParams) (*Item, error) {
	if cache == nil || cache.FileGone == nil {
		return nil, nil
	}
	switch p.Type {
	case "movie", "show", "home_video", "book":
	default:
		return nil, nil
	}
	title := rememberedTitle(p.Title)
	for _, e := range cache.renamedItems(p.LibraryID, p.Type) {
		if len(e.namesakes(&p, title)) > 0 {
			return s.liveItem(ctx, e.ID)
		}
	}
	items, err := cache.liveItems(ctx, p.LibraryID, p.Type, s.rw.ListItemFilePaths)
	if err != nil {
		return nil, err
	}
	for _, e := range items {
		if !slices.ContainsFunc(e.namesakes(&p, title), func(path string) bool { return !cache.isMisfiled(path) && cache.gone(ctx, path) }) {
			continue
		}
		item, err := s.liveItem(ctx, e.ID)
		if item != nil && cache.OnRecall != nil {
			cache.OnRecall(ctx, item)
		}
		return item, err
	}
	return nil, nil
}

// findByFile finds the live item of a home video. A video has no other name than
// its file's, and only a file with that name, or the same file once more, is the
// same video.
func (s *Service) findByFile(ctx context.Context, p CreateItemParams) (*Item, error) {
	cache := scanCacheFrom(ctx)
	if p.FormerItem != nil {
		if item, err := s.liveItem(ctx, *p.FormerItem); err != nil || item != nil && item.Type == p.Type {
			return item, err
		}
	}
	items, err := cache.liveItems(ctx, p.LibraryID, p.Type, s.rw.ListItemFilePaths)
	if err != nil {
		return nil, err
	}
	for _, e := range items {
		if slices.ContainsFunc(e.namesakes(&p, ""), func(path string) bool { return !cache.isMisfiled(path) }) {
			if item, err := s.liveItem(ctx, e.ID); err != nil || item != nil {
				return item, err
			}
		}
	}
	if p.FileHash == nil || cache == nil || cache.FileTitle == nil {
		return nil, nil
	}
	copies, err := s.rw.ListFilesWithHash(ctx, p.LibraryID, *p.FileHash)
	if err != nil {
		return nil, err
	}
	for _, f := range copies {
		if title, _ := cache.FileTitle(p.Type, f.FilePath); f.Status != "active" || f.FilePath == p.FilePath || title != p.Title || cache.isMisfiled(f.FilePath) {
			continue
		}
		if item, err := s.liveItem(ctx, f.MediaItemID); err != nil || item != nil && item.Type == p.Type {
			return item, err
		}
	}
	return nil, nil
}

// maxOtherTitles bounds the titles tried for one new item.
const maxOtherTitles = 100

// createItem makes a new item. If another home video has its title already, or has
// it again as soon as its file is back, it takes one of p.OtherTitles, and as a
// last resort a number.
func (s *Service) createItem(ctx context.Context, p CreateItemParams) (Item, error) {
	if p.FileKey == "" {
		return s.rw.CreateMediaItem(ctx, p)
	}
	cache := scanCacheFrom(ctx)
	remembered, err := cache.rememberedItems(ctx, p.LibraryID, s.rw.ListRememberedItems)
	if err != nil {
		return Item{}, err
	}
	first, sortFirst := p.Title, p.SortTitle
	titles := append([]string{first}, p.OtherTitles...)
	for n := 0; ; n++ {
		if p.Title = titles[len(titles)-1]; n < len(titles) {
			p.Title = titles[n]
		} else {
			p.Title = fmt.Sprintf("%s (%d)", p.Title, n-len(titles)+2)
		}
		p.SortTitle = sortFirst + strings.TrimPrefix(p.Title, first)
		if remembered.hasTitle(p.Type, p.Title) {
			continue
		}
		item, err := s.rw.CreateMediaItem(ctx, p)
		if _, taken := takenBy(err); taken && n < maxOtherTitles {
			left := s.leftWithoutFile(ctx, cache, p)
			if left == nil {
				continue
			}
			item, err = *left, nil
		}
		if err == nil {
			cache.addLiveItem(p, item.ID)
		}
		return item, err
	}
}

// leftWithoutFile returns the item with p's title and date if it has no file: an older
// scan has made it for this video, and couldn't store the file. Up to v3.2.1, that was
// so with a video whose frames come at uneven times. An item that this scan has made for
// another file may not have that yet. So it takes an hour, and is only given out once.
func (s *Service) leftWithoutFile(ctx context.Context, cache *ScanCache, p CreateItemParams) *Item {
	item, err := s.rw.FindTopLevelItemByTitleYear(ctx, p.LibraryID, p.Type, p.Title, p.Year)
	if err != nil || item == nil || time.Since(item.CreatedAt) < time.Hour ||
		!sameDate(item.OriginallyAvailableAt, p.OriginallyAvailableAt) || cache.hasLiveItem(p, item.ID) {
		return nil
	}
	if files, err := s.rw.ListMediaFilesForItem(ctx, item.ID); err != nil || len(files) > 0 {
		return nil
	}
	return item
}

func sameDate(a, b *time.Time) bool {
	return a != nil && b != nil && a.Format(time.DateOnly) == b.Format(time.DateOnly)
}

// hasTitle reports whether one of the items at the top has this title.
func (m rememberedItems) hasTitle(itemType, title string) bool {
	return slices.ContainsFunc(m.at[rememberedPlace{itemType: itemType}], func(e *rememberedEntry) bool { return e.Title == title })
}

// addLiveItem adds a new home video to those of liveItems, so that the next file
// of its name finds it.
func (c *ScanCache) addLiveItem(p CreateItemParams, id uuid.UUID) {
	if c == nil {
		return
	}
	e := c.entry(RememberedItem{ID: id, Type: p.Type, FilePaths: []string{p.FilePath}})
	c.rememberedMu.Lock()
	defer c.rememberedMu.Unlock()
	key := liveItemsKey{p.LibraryID, p.Type}
	if known, ok := c.live[key]; ok {
		c.live[key] = append(known[:len(known):len(known)], e) // others may be reading known
	}
}

// hasLiveItem reports whether liveItems has this item.
func (c *ScanCache) hasLiveItem(p CreateItemParams, id uuid.UUID) bool {
	if c == nil {
		return false
	}
	c.rememberedMu.Lock()
	defer c.rememberedMu.Unlock()
	return slices.ContainsFunc(c.live[liveItemsKey{p.LibraryID, p.Type}], func(e *rememberedEntry) bool { return e.ID == id })
}

// liveItem is GetMediaItem, with nil for an item that isn't there any more.
func (s *Service) liveItem(ctx context.Context, id uuid.UUID) (*Item, error) {
	item, err := s.rw.GetMediaItem(ctx, id)
	if errors.Is(mapNotFound(err), ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// rememberName keeps what a file was called that has just moved, for the item at
// the top that it belongs to. Its row has the new name by now, and that alone
// doesn't say whether the file is still what it was: the name may have been
// corrected.
func (s *Service) rememberName(ctx context.Context, cache *ScanCache, libraryID, itemID uuid.UUID, path string) error {
	item, err := s.liveItem(ctx, itemID)
	for err == nil && item != nil && item.ParentID != nil {
		item, err = s.liveItem(ctx, *item.ParentID)
	}
	if err != nil || item == nil {
		return err
	}
	cache.rememberedMu.Lock()
	defer cache.rememberedMu.Unlock()
	if cache.renamed == nil {
		cache.renamed = map[liveItemsKey][]*rememberedEntry{}
	}
	key := liveItemsKey{libraryID, item.Type}
	cache.renamed[key] = append(cache.renamed[key], cache.entry(RememberedItem{ID: item.ID, Type: item.Type, TMDBID: item.TMDBID, FilePaths: []string{path}}))
	return nil
}

type liveItemsKey struct {
	libraryID uuid.UUID
	itemType  string
}

func (c *ScanCache) renamedItems(libraryID uuid.UUID, itemType string) []*rememberedEntry {
	c.rememberedMu.Lock()
	defer c.rememberedMu.Unlock()
	return c.renamed[liveItemsKey{libraryID, itemType}]
}

// liveItems are the items at the top of a library with their files, as they are
// when a scan first asks: with the first file that it knows no item for. Without a
// cache (outside a scan) they are read each time.
func (c *ScanCache) liveItems(ctx context.Context, libraryID uuid.UUID, itemType string, list func(context.Context, uuid.UUID, string) ([]RememberedItem, error)) ([]*rememberedEntry, error) {
	key := liveItemsKey{libraryID, itemType}
	if c != nil {
		c.rememberedMu.Lock()
		defer c.rememberedMu.Unlock()
		if known, ok := c.live[key]; ok {
			return known, nil
		}
	}
	items, err := list(ctx, libraryID, itemType)
	if err != nil {
		return nil, err
	}
	out := make([]*rememberedEntry, len(items))
	for i, it := range items {
		out[i] = c.entry(it)
	}
	if c == nil {
		return out, nil
	}
	if c.live == nil {
		c.live = map[liveItemsKey][]*rememberedEntry{}
	}
	c.live[key] = out
	return out, nil
}

// gone reports whether there is no file at path any more.
func (c *ScanCache) gone(ctx context.Context, path string) bool {
	return c != nil && c.FileGone != nil && c.FileGone(ctx, path)
}

// rememberedItems is what a library remembers, laid out for looking it up: a
// scan can add thousands of files while the items of thousands more are
// remembered.
type rememberedItems struct {
	at   map[rememberedPlace][]*rememberedEntry
	byID map[uuid.UUID]*rememberedEntry
}

type rememberedPlace struct {
	itemType string
	parent   uuid.UUID // uuid.Nil at the top level
}

type rememberedEntry struct {
	RememberedItem
	titles []string // as rememberedTitle has them
	// names are the titles and years that a scan makes of its files' names, in
	// the order of FilePaths; without a title where the scan doesn't go by the
	// name. Only read when they are needed.
	names func() []fileName
}

// entry gets an item ready for looking it up.
func (c *ScanCache) entry(it RememberedItem) *rememberedEntry {
	e := &rememberedEntry{RememberedItem: it, titles: []string{rememberedTitle(it.Title)}}
	// Of a book, the original title is the author.
	if it.OriginalTitle != nil && (it.Type == "movie" || it.Type == "show") {
		e.titles = append(e.titles, rememberedTitle(*it.OriginalTitle))
	}
	e.names = sync.OnceValue(func() []fileName {
		names := make([]fileName, len(e.FilePaths))
		for i, path := range e.FilePaths {
			if c != nil && c.FileTitle != nil {
				title, year := c.FileTitle(e.Type, path)
				names[i].title, names[i].year = rememberedTitle(title), year
			}
			names[i].key = c.fileKey(e.Type, path)
		}
		return names
	})
	return e
}

func (c *ScanCache) fileKey(itemType, path string) string {
	if c == nil || c.FileKey == nil {
		return ""
	}
	return c.FileKey(itemType, path)
}

func (c *ScanCache) isMisfiled(path string) bool {
	return c != nil && c.Misfiled != nil && c.Misfiled(path)
}

type fileName struct {
	title string
	year  *int
	key   string // see CreateItemParams.FileKey
}

// rememberedItems reads what a library remembers, once per scan. Without a
// cache (outside a scan) it is read each time.
func (c *ScanCache) rememberedItems(ctx context.Context, libraryID uuid.UUID, list func(context.Context, uuid.UUID) ([]RememberedItem, error)) (rememberedItems, error) {
	if c != nil {
		c.rememberedMu.Lock()
		defer c.rememberedMu.Unlock()
		if known, ok := c.remembered[libraryID]; ok {
			return known, nil
		}
	}
	items, err := list(ctx, libraryID)
	if err != nil {
		return rememberedItems{}, err
	}
	out := rememberedItems{map[rememberedPlace][]*rememberedEntry{}, map[uuid.UUID]*rememberedEntry{}}
	for _, it := range items {
		place := rememberedPlace{itemType: it.Type}
		if it.ParentID != nil {
			place.parent = *it.ParentID
		}
		e := c.entry(it)
		out.at[place], out.byID[it.ID] = append(out.at[place], e), e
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
	if p.Album != nil && p.ParentID != nil {
		return m.findAlbum(p)
	}
	place := rememberedPlace{itemType: p.Type}
	if p.ParentID != nil {
		place.parent = *p.ParentID
	}
	title, bestRank := rememberedTitle(p.Title), 0
	for _, e := range m.at[place] {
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
		number := p.number()
		if !sameTitle || e.Index != nil && number != nil && *e.Index != *number ||
			e.DiscNumber != nil && *e.DiscNumber != TrackDisc(p.DiscNumber) {
			return 0
		}
		if sameNumber(e.Index, number) {
			return 2
		}
		return 1

	case p.TMDBID != nil && e.TMDBID != nil:
		if *p.TMDBID == *e.TMDBID {
			return 4
		}
		return 0

	case len(e.namesakes(p, title)) > 0:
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

// sameName reports whether one of the item's files had the new one's name, but
// for the extension, in the same folder.
func (e *rememberedEntry) sameName(p *CreateItemParams) bool {
	return slices.ContainsFunc(e.FilePaths, func(path string) bool { return withoutExt(path) == withoutExt(p.FilePath) })
}

// namesakes are the files of an item that p's file is named like: the same but
// for the extension, in the same folder, or with the same title and year in the
// name, or the same key where the title says too little.
func (e *rememberedEntry) namesakes(p *CreateItemParams, title string) (paths []string) {
	if p.TMDBID != nil && e.TMDBID != nil && *p.TMDBID != *e.TMDBID {
		return nil // another film of that name
	}
	name := withoutExt(p.FilePath)
	for i, n := range e.names() {
		same := title != "" && n.title == title && sameNumber(n.year, p.Year)
		if p.FileKey != "" {
			same = n.key == p.FileKey
		}
		if same || withoutExt(e.FilePaths[i]) == name {
			paths = append(paths, e.FilePaths[i])
		}
	}
	return paths
}

func withoutExt(path string) string { return strings.TrimSuffix(path, filepath.Ext(path)) }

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
