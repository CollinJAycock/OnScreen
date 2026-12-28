package scanner

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// Up to v3.2.1, files that only had a title or a folder in common could be filed
// as versions of one item: two shows in one folder, the "Christmas" of two years,
// the "01.cbz" of two comics, the chapters of a book that all carry its title. A
// full scan looks for them by their names, and files them anew. The item stays
// with its oldest file, the one that it was made for.

// findMisfiled returns the files of a library that are on the wrong item, by path.
// Where the item has nothing else on it, it goes with its file: then it is the
// value, and else uuid.Nil.
func (s *Scanner) findMisfiled(ctx context.Context, libraryID uuid.UUID, libraryType string, roots []string) map[string]uuid.UUID {
	misfiled := map[string]uuid.UUID{}
	if isShowLikeLibrary(libraryType) {
		shows, err := s.media.ListShowFiles(ctx, libraryID)
		if err != nil {
			s.logger.WarnContext(ctx, "look for shows that share an entry failed", "library_id", libraryID, "err", err)
		}
		misfiled = misfiledEpisodes(shows)
	}
	switch libraryType {
	case "show", "anime", "cartoons", "home_video", "audiobook", "book", "manga":
		items, err := s.media.ListItemsWithSeveralFiles(ctx, libraryID)
		if err != nil {
			s.logger.WarnContext(ctx, "look for files that share an entry failed", "library_id", libraryID, "err", err)
		}
		for _, item := range items {
			for _, path := range misfiledVersions(item, roots) {
				if _, ok := misfiled[path]; !ok {
					misfiled[path] = uuid.Nil
				}
			}
		}
	}
	return misfiled
}

// misfiledVersions returns those of an item's files, the oldest first, that
// aren't versions of the first one. Of an episode, the number decides.
func misfiledVersions(item media.ItemFiles, roots []string) (misfiled []string) {
	if item.Type == "episode" {
		return misnumberedEpisodes(item)
	}
	first := item.FilePaths[0]
	for i, path := range item.FilePaths[1:] {
		other := false
		switch item.Type {
		case "home_video":
			sameFile := item.FileHashes[0] != "" && item.FileHashes[i+1] == item.FileHashes[0]
			other = homeVideoKey(path, roots) != homeVideoKey(first, roots) && !sameFile
		case "audiobook_chapter":
			// With one number in their names they are two copies. All others are
			// read again: the tags may say more.
			a, oka := chapterNumber(first, 0)
			b, okb := chapterNumber(path, 0)
			other = !oka || !okb || a != b
		case "book":
			other = !isEPUB(first) && !isEPUB(path) && !media.SameTitle(bookTitle(path, roots), bookTitle(first, roots))
		}
		if other {
			misfiled = append(misfiled, path)
		}
	}
	return misfiled
}

// misnumberedEpisodes returns the files of an episode that have another number
// than it, if there are some with its number.
func misnumberedEpisodes(item media.ItemFiles) (misfiled []string) {
	for _, path := range item.FilePaths {
		identity, ok := parseEpisodeIdentity(path)
		if ok && item.Index != nil && identity.episode != *item.Index {
			misfiled = append(misfiled, path)
		}
	}
	if len(misfiled) == len(item.FilePaths) {
		return nil // the item has a wrong number, and they may still be one episode
	}
	return misfiled
}

// misfiledEpisodes returns the files that are on a show and look like another
// one's (see findMisfiled). That takes evidence, as a show's files can be named in
// more than one way: an episode that is there under both names, or a show with the
// other name.
//
// Only files that don't lie in the folder of a season count. If one name in a
// folder is another show's, the folder is one for anything, and so are the other
// names there. In a folder that is named after the show, only a name with
// something added is another show's: "Naruto Shippuden", not "NRT".
func misfiledEpisodes(shows []media.ShowFiles) map[string]uuid.UUID {
	misfiled := map[string]uuid.UUID{}
	known := map[string]string{}
	key := func(name string) string { // see media.ShowKey; a show's files mostly have one name
		k, ok := known[name]
		if !ok {
			k = media.ShowKey(name)
			known[name] = k
		}
		return k
	}
	titled := map[string][]uuid.UUID{} // the shows that have a title
	for _, show := range shows {
		for _, title := range show.Titles() {
			titled[key(title)] = append(titled[key(title)], show.ID)
		}
	}
	for _, show := range shows {
		for path, item := range misfiledOnShow(show, key, titled) {
			misfiled[path] = item
		}
	}
	return misfiled
}

// misfiledOnShow is misfiledEpisodes for one show. key is media.ShowKey, and titled
// has the shows of the library by their titles' keys.
func misfiledOnShow(show media.ShowFiles, key func(name string) string, titled map[string][]uuid.UUID) map[string]uuid.UUID {
	nameOf := func(path string) string {
		identity, _ := parseEpisodeIdentity(path)
		return identity.showTitle
	}
	// The show's own files are called like it. If none is, it was renamed, and the
	// first one says what they are called.
	called := show.Titles()
	isOwn := func(name string) bool {
		return key(name) == "" || slices.ContainsFunc(called, func(own string) bool { return key(name) == key(own) })
	}
	names := make([]string, len(show.FilePaths)) // "" in the folder of a season
	renamed := true
	for i, path := range show.FilePaths {
		if !looksLikeSeasonDir(filepath.Base(filepath.Dir(path))) {
			names[i] = nameOf(path)
			renamed = renamed && (key(names[i]) == "" || !isOwn(names[i]))
		}
	}
	if renamed {
		called = append(called, nameOf(show.FilePaths[0]))
	}
	ownEpisodes := map[uuid.UUID]bool{}
	for i, id := range show.EpisodeIDs {
		if isOwn(names[i]) {
			ownEpisodes[id] = true
		}
	}

	type group struct{ folder, name string }
	groups, others, shared := map[group][]int{}, map[group]bool{}, map[string]bool{}
	for i, name := range names {
		if isOwn(name) {
			continue
		}
		folder := filepath.Dir(show.FilePaths[i])
		ofShow := media.NamedAfter(filepath.Base(folder), called)
		if ofShow && !media.IsSpinOff(name, called) {
			continue
		}
		g := group{folder, key(name)}
		groups[g] = append(groups[g], i)
		if ownEpisodes[show.EpisodeIDs[i]] || slices.ContainsFunc(titled[g.name], func(id uuid.UUID) bool { return id != show.ID }) {
			others[g] = true
			shared[folder] = shared[folder] || !ofShow
		}
	}

	misfiled := map[string]uuid.UUID{}
	for g, files := range groups {
		if !others[g] && !shared[g.folder] {
			continue
		}
		for _, i := range files {
			misfiled[show.FilePaths[i]] = uuid.Nil
		}
	}
	// An episode that only has files of another show goes there, with the oldest
	// of them.
	stays := map[uuid.UUID]bool{}
	for i, path := range show.FilePaths {
		if _, ok := misfiled[path]; !ok {
			stays[show.EpisodeIDs[i]] = true
		}
	}
	for i, path := range show.FilePaths {
		if id := show.EpisodeIDs[i]; !stays[id] {
			misfiled[path], stays[id] = id, true
		}
	}
	return misfiled
}

// isMisfiled reports whether a file is on the wrong item, and hasn't been read
// again for that since the server started.
func (s *Scanner) isMisfiled(ctx context.Context, path string, fileID uuid.UUID) bool {
	st := scanStateFrom(ctx)
	if st == nil {
		return false
	}
	if _, ok := st.misfiled[path]; !ok {
		return false
	}
	_, done := s.refiled.LoadOrStore(fileID, struct{}{})
	return !done
}

// formerItem is the item that a known file is on, for media.CreateItemParams;
// nil if it is the wrong one.
func formerItem(ctx context.Context, path string, existing *media.File) *uuid.UUID {
	if st := scanStateFrom(ctx); st != nil {
		if _, ok := st.misfiled[path]; ok {
			return nil
		}
	}
	id := existing.MediaItemID
	return &id
}

// movingEpisode is the item that goes to another show with the file at path, or
// nil (findMisfiled).
func movingEpisode(ctx context.Context, path string) *uuid.UUID {
	if st := scanStateFrom(ctx); st != nil {
		if id := st.misfiled[path]; id != uuid.Nil {
			return &id
		}
	}
	return nil
}

// dropEpisodeThumb deletes the picture that the metadata agent has loaded for an
// episode, as another show's. It would keep a file of that name.
func (s *Scanner) dropEpisodeThumb(ctx context.Context, episodeID uuid.UUID, path string) {
	store, ok := s.mediaStore().(mediastore.Deleter)
	if !ok {
		return
	}
	thumb := filepath.Join(filepath.Dir(path), episodeID.String()+".jpg")
	if err := store.Delete(ctx, thumb); err != nil {
		s.logger.WarnContext(ctx, "delete the picture of an episode failed", "episode_id", episodeID, "path", thumb, "err", err)
	}
}

// canName reports whether an item can be named after the file at path: none of
// its other files gives it another name. An older scanner may have mixed them, and
// only a full scan knows which ones don't belong there.
func (s *Scanner) canName(ctx context.Context, itemID uuid.UUID, path string, title func(path string) string) bool {
	files, err := s.media.GetFiles(ctx, itemID)
	if err != nil {
		return false
	}
	st := scanStateFrom(ctx)
	return !slices.ContainsFunc(files, func(f media.File) bool {
		if f.Status != "active" || title(f.FilePath) == title(path) {
			return false
		}
		misfiled := false
		if st != nil {
			_, misfiled = st.misfiled[f.FilePath]
		}
		return !misfiled
	})
}

// followRename names an item like its file, which has been renamed. That is for
// home videos and photos, which have no other name, and only if nobody has given
// the item a title.
func (s *Scanner) followRename(ctx context.Context, libraryType string, item *media.Item, from, to string, roots []string) {
	var before, after []string
	sortAs := sortTitle
	switch libraryType {
	case "home_video":
		before, after = homeVideoTitles(from, roots), homeVideoTitles(to, roots)
	case "photo":
		before, after = []string{photoTitle(fileStem(from))}, []string{photoTitle(fileStem(to))}
		sortAs = func(string) string { return fileStem(to) }
	default:
		return
	}
	if !slices.Contains(before, item.Title) || item.Title == after[0] || slices.Contains(item.LockedFields, "title") {
		return
	}
	for _, title := range after {
		err := s.media.UpdateItemTitle(ctx, item.ID, title, sortAs(title))
		if errors.Is(err, media.ErrConflict) {
			continue
		}
		if err != nil {
			s.logger.WarnContext(ctx, "name item like its file failed", "item_id", item.ID, "title", title, "err", err)
			return
		}
		item.Title = title
		return
	}
}

// leaveOtherEvents takes a home video out of the event folders that none of its
// files lies in. path is one of its files.
func (s *Scanner) leaveOtherEvents(ctx context.Context, itemID uuid.UUID, path string, roots []string) {
	files, err := s.media.GetFiles(ctx, itemID)
	if err != nil {
		s.logger.WarnContext(ctx, "files of a home video failed", "item_id", itemID, "err", err)
		return
	}
	events := []string{eventFolderName(path, roots)}
	for _, f := range files {
		events = append(events, eventFolderName(f.FilePath, roots))
	}
	if err := s.media.LeaveEventCollections(ctx, itemID, events); err != nil {
		s.logger.WarnContext(ctx, "leave event collections failed", "item_id", itemID, "err", err)
	}
}

// fileStem is a file's name without its extension.
func fileStem(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}
