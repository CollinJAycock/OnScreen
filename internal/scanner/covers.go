package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"image/jpeg"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// The cover of an album is made from the picture in one of its songs, or else from the one beside
// them (cover.jpg), and the picture of an artist from the one in their folder. When somebody puts
// another one there, it is made anew. One that was looked up, or that somebody has chosen, stays
// (artwork.MadeFrom).
//
// The songs of an album can have several pictures. Its cover stays as long as one of them still has
// the one that it was made from, or the folder. One from beside the songs also goes when all of them
// have got a picture of their own.

// albumArtFilenames lists the on-disk cover-art filenames we check (in
// order) in an album's directory. Matches Plex + Jellyfin + MusicBrainz
// Picard's defaults. Checked case-insensitively against the real
// directory listing so "Cover.JPG" and "Folder.jpeg" still match.
var albumArtFilenames = []string{
	"cover.jpg", "cover.jpeg", "cover.png",
	"folder.jpg", "folder.jpeg", "folder.png",
	"album.jpg", "album.jpeg", "album.png",
	"front.jpg", "front.jpeg", "front.png",
	"poster.jpg", "poster.jpeg", "poster.png",
}

// artistArtFilenames lists the on-disk artist-portrait filenames we
// check in the artist directory. Restricted to "artist.jpg" only —
// the historic "folder.jpg" / "poster.jpg" / "cover.jpg" fallbacks
// are ambiguous: they're album covers in flat-album layouts, library
// art in shared-parent layouts, and only artist portraits in the
// dedicated-artist-folder case. The QA bug — every artist showing
// AC/DC's image — was every flat-album artist reading the same
// folder.jpg from the music library root and copying its bytes as
// their personal portrait. Drop the ambiguous filenames; users with
// dedicated artist folders can name the portrait "artist.jpg" and
// the enricher (TheAudioDB) covers everyone else.
var artistArtFilenames = []string{
	"artist.jpg", "artist.jpeg", "artist.png",
}

// picturePlace is where a picture for a cover is: in a song, or beside the songs in a folder. book is
// set for those of an audiobook, and artist for the folder of an artist.
type picturePlace struct {
	path   string
	beside bool
	book   bool
	artist bool
}

// albumCover is what a scan knows about the cover of an album. That of an audiobook works in the same
// way (extractAudiobookArt): its files are the songs then, and book is set.
type albumCover struct {
	book bool

	// folders have songs of the album. places are the songs and these folders, once they are
	// listed: that takes a query, and a look at the disk.
	folders map[string]bool
	places  []picturePlace
	listed  bool

	// asked is a cover whose picture was looked for in places, up to next. It is at found, if that
	// isn't empty.
	asked artwork.Made
	next  int
	found picturePlace

	// bare is a song without a picture, if that isn't empty. The places up to checked have one.
	bare    string
	checked int

	// unmarked is what the cover was made from if it doesn't say so, once that was found out.
	unmarked *artwork.Made

	// skip is set when nothing can be done about the cover: it can't be written, or it can't be told
	// what it was made from. The other songs don't try it again.
	skip bool
}

// insideFirst is when v2.2.0 came out. Until then, the picture beside the songs went first. So a
// cover from there doesn't say that the songs had none.
var insideFirst = time.Date(2026, time.May, 9, 0, 0, 0, 0, time.UTC)

// coverOf returns what the scan knows about the cover of an album.
func (st *scanState) coverOf(album uuid.UUID) *albumCover {
	fresh := &albumCover{folders: map[string]bool{}}
	if st == nil {
		return fresh
	}
	known, _ := st.covers.LoadOrStore(album, fresh)
	return known.(*albumCover)
}

// lockPicture lets one file at a time give an item a picture. Two scans of a library can overlap.
func (s *Scanner) lockPicture(item uuid.UUID) (unlock func()) {
	lock := &s.pictureLocks[int(item[len(item)-1])%len(s.pictureLocks)]
	lock.Lock()
	return lock.Unlock
}

// extractAlbumArt gives an album the picture in its song at path, or the one beside that, if it has
// no cover yet, or if its cover was made from another one that isn't in the files any more. inside
// is false if the song is known to have none.
//
// The picture in the song goes first. The one beside it is for all songs in the folder, and they can
// be from several albums: "AC+DC/Album1-track1.flac", "AC+DC/Album2-track1.flac". The cover has the
// album's ID in its name for the same reason.
func (s *Scanner) extractAlbumArt(ctx context.Context, album *media.Item, path string, roots []string, inside bool) {
	defer s.lockPicture(album.ID)()
	if now, err := s.media.GetItem(ctx, album.ID); err == nil {
		album = now // another song can have given it a cover
	}
	known, song, folder := scanStateFrom(ctx).coverOf(album.ID), picturePlace{path: path}, picturePlace{path: filepath.Dir(path), beside: true}
	known.folders[folder.path] = true
	s.sawArt(ctx, album.ID, artFolder{dir: folder.path})

	own := filepath.Join(folder.path, album.ID.String()+"-poster.jpg")
	cover := s.coverFile(ctx, album, own, known, roots)
	marked, isMade := s.madeFrom(ctx, cover, album.ID)
	if known.skip || cover != "" && !isMade {
		return
	}
	var picture []byte
	if inside {
		picture, _ = s.pictureAt(ctx, song, roots)
	}
	if len(picture) == 0 {
		known.bare = path
	}
	made := marked
	if cover != "" && made.Picture == "" {
		var err error
		if made, err = s.sourceOf(ctx, album.ID, known, cover, song, picture, roots); err != nil {
			s.artSeen.Store(artFor{album.ID, artFolder{dir: folder.path}}, uint64(0)) // the next scan tries it again
			known.skip = true
			return
		}
		if written, err := mediastore.StatFile(ctx, s.mediaStore(), cover); made.Beside && len(picture) > 0 && (err != nil || written.ModTime.Before(insideFirst)) {
			return
		}
	}

	at, all := song, made.Beside && len(picture) > 0 && s.allHavePictures(ctx, album.ID, known, path, roots)
	if len(picture) == 0 || made.Beside && !all {
		if other, _ := s.pictureAt(ctx, folder, roots); len(other) > 0 {
			picture, at = other, folder
		}
	}
	if len(picture) == 0 {
		return
	}
	want := artwork.Made{Of: album.ID, Beside: at.beside, Picture: artwork.PictureHash(picture)}
	switch same := want.Picture == made.Picture; {
	case cover == "":
		known.skip = !s.makePoster(ctx, album, own, nil, want, picture, roots)
	case same && all:
		made = want
		fallthrough
	case same || !all && s.isStillThere(ctx, album.ID, known, made, at, roots):
		if made != marked {
			known.skip = !s.markPoster(ctx, cover, made, roots)
		}
		return
	default:
		if !s.makePoster(ctx, album, cover, &marked, want, picture, roots) {
			return
		}
	}
	known.asked, known.next, known.found = want, 0, at
}

// coverFile returns the file with an album's cover, or "" if it has none. An album has one cover,
// whatever folder that lies in. If none of its songs is there any more, it is moved to own, which is
// beside one of them: somebody can have chosen it, and may delete the old folder.
func (s *Scanner) coverFile(ctx context.Context, album *media.Item, own string, known *albumCover, roots []string) string {
	cover := s.resolveArtworkPath(ctx, album.PosterPath, roots)
	if filepath.Base(cover) != filepath.Base(own) {
		// It has none, or "poster.jpg", up to v1.1.2: all albums in the folder have that one.
		if !s.isPicture(ctx, own) {
			return ""
		}
		s.setPoster(ctx, album, own, roots)
		return own
	}
	if known.skip || known.folders[filepath.Dir(cover)] || !s.listPlaces(ctx, album.ID, known) || known.folders[filepath.Dir(cover)] {
		return cover
	}
	picture, err := s.readCover(ctx, cover, roots)
	if err == nil {
		err = s.writePoster(ctx, own, picture)
	}
	if err != nil {
		s.logger.WarnContext(ctx, "move a cover failed", "item_id", album.ID, "from", cover, "to", own, "err", err)
		known.skip = true
		return cover
	}
	if !s.setPoster(ctx, album, own, roots) {
		return cover
	}
	if same, ok := s.isSameFile(cover, own); ok && !same {
		s.deletePicture(ctx, cover)
	}
	return own
}

// isSameFile reports whether two paths lead to one file, as "blue moves" and "Blue Moves" can. ok is
// false if that can't be told.
func (s *Scanner) isSameFile(a, b string) (same, ok bool) {
	if a == b || !mediastore.IsLocal(s.mediaStore()) {
		return a == b, true
	}
	one, errOne := os.Stat(a)
	other, errOther := os.Stat(b)
	if errOne != nil || errOther != nil {
		return false, false
	}
	return os.SameFile(one, other), true
}

// listPlaces lists where an album can have pictures. false if it can't be told.
func (s *Scanner) listPlaces(ctx context.Context, album uuid.UUID, known *albumCover) bool {
	if known.listed {
		return true
	}
	songs, err := s.listSongs(ctx, album, known.book)
	if err != nil {
		s.logger.WarnContext(ctx, "list the files with a cover failed", "item_id", album, "err", err)
		return false
	}
	for _, path := range songs {
		if scanStateFrom(ctx).hasMisfiled(path) {
			continue
		}
		known.places = append(known.places, picturePlace{path: path, book: known.book})
		if dir := filepath.Dir(path); !known.folders[dir] && s.posterExists(ctx, path) {
			known.folders[dir] = true
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(known.folders)) {
		known.places = append(known.places, picturePlace{path: dir, beside: true, book: known.book})
	}
	known.listed = true
	return true
}

// listSongs returns the files of an album, or those of an audiobook: its own one, or its chapters'.
func (s *Scanner) listSongs(ctx context.Context, item uuid.UUID, book bool) (paths []string, err error) {
	if !book {
		songs, err := s.media.ListAlbumSongs(ctx, []uuid.UUID{item})
		return pathsOf(songs), err
	}
	chapters, err := s.media.ListChildren(ctx, item)
	if err != nil {
		return nil, err
	}
	for _, part := range append([]media.Item{{ID: item}}, chapters...) {
		files, err := s.media.GetFiles(ctx, part.ID)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			paths = append(paths, file.FilePath)
		}
	}
	return paths, nil
}

// isStillThere reports whether an album still has the picture that its cover was made from, where it
// was: in a song, or beside the songs. isnt is a place that hasn't. Many songs of an album can ask
// for it in a scan, and most of them get by with what is known.
func (s *Scanner) isStillThere(ctx context.Context, album uuid.UUID, known *albumCover, made artwork.Made, isnt picturePlace, roots []string) bool {
	if made.Picture == "" {
		return false
	}
	if known.asked != made {
		known.asked, known.next, known.found = made, 0, picturePlace{}
	}
	if known.found.path != "" && known.found != isnt || !s.listPlaces(ctx, album, known) {
		return true
	}
	known.found = picturePlace{}
	for ; known.next < len(known.places); known.next++ {
		at := known.places[known.next]
		if at == isnt || at.beside != made.Beside {
			continue
		}
		if picture, err := s.pictureAt(ctx, at, roots); err != nil || len(picture) > 0 && artwork.PictureHash(picture) == made.Picture {
			known.found = at
			return true
		}
	}
	return false
}

// allHavePictures reports whether all songs of an album have a picture, as the one at path does.
func (s *Scanner) allHavePictures(ctx context.Context, album uuid.UUID, known *albumCover, path string, roots []string) bool {
	if known.bare != "" && known.bare != path || !s.listPlaces(ctx, album, known) {
		return false
	}
	known.bare = ""
	for ; known.checked < len(known.places); known.checked++ {
		at := known.places[known.checked]
		if at.beside || at.path == path {
			continue
		}
		if picture, err := s.pictureAt(ctx, at, roots); err != nil || len(picture) == 0 && s.posterExists(ctx, at.path) {
			known.bare = at.path
			return false
		}
	}
	return true
}

// sourceOf finds out what a cover was made from that doesn't say so: an older version of OnScreen has
// made it, and would make the same from that picture. picture is the one in the song. If it is none
// that the album has, Made.Picture is empty, and it is an error if that can't be told.
func (s *Scanner) sourceOf(ctx context.Context, album uuid.UUID, known *albumCover, path string, song picturePlace, picture []byte, roots []string) (artwork.Made, error) {
	if known.unmarked != nil {
		return *known.unmarked, nil
	}
	cover, err := s.readCover(ctx, path, roots)
	if err != nil {
		return artwork.Made{}, err
	}
	if !s.listPlaces(ctx, album, known) {
		return artwork.Made{}, errors.New("the files of the album aren't known")
	}
	asked := map[string]bool{}
	for i := -1; i < len(known.places); i++ {
		at := song // it goes first: mostly, all songs have the same picture
		if i >= 0 {
			if at = known.places[i]; at == song {
				continue
			}
			if picture, err = s.pictureAt(ctx, at, roots); err != nil {
				return artwork.Made{}, err
			}
		}
		hash := artwork.PictureHash(picture)
		if len(picture) == 0 || asked[hash] {
			continue
		}
		asked[hash] = true
		if makesCover(picture, cover) {
			made := artwork.Made{Of: album, Beside: at.beside, Picture: hash}
			known.unmarked = &made
			known.asked, known.next, known.found = made, max(i, 0), at
			return made, nil
		}
	}
	known.unmarked = &artwork.Made{}
	return artwork.Made{}, nil
}

// pictureAt returns the picture in a song, or beside the songs in a folder, or nil. It is an error
// if there can be one that can't be read.
func (s *Scanner) pictureAt(ctx context.Context, at picturePlace, roots []string) (picture []byte, err error) {
	if at.beside {
		names := albumArtFilenames
		switch {
		case at.book:
			names = audiobookArtFilenames
		case at.artist:
			names = artistArtFilenames
		}
		picture, _ = s.findArt(ctx, at.path, names, roots)
		return picture, nil
	}
	defer func() {
		if r := recover(); r != nil { // a broken file, as in the file pass
			s.logger.ErrorContext(ctx, "read the picture in a song panic", "path", at.path, "panic", r)
			picture, err = nil, nil
		}
	}()
	picture, err = s.readEmbeddedArt(ctx, at.path)
	if err != nil && (s.canBeRead(ctx, at.path) || !s.posterExists(ctx, at.path)) {
		return nil, nil // it has no tags, or is gone
	}
	return picture, err
}

// extractArtistArt gives an artist the picture in their folder (artist.jpg), if they have none, or
// if theirs was made from another one that was there. It is the folder above the album's.
func (s *Scanner) extractArtistArt(ctx context.Context, artist *media.Item, path string, roots []string) {
	dir := filepath.Dir(filepath.Dir(path))
	if s.resolveArtworkPath(ctx, artist.PosterPath, roots) == "" {
		s.takeArtistPicture(ctx, artist, dir, roots)
		return
	}
	s.oncePerScan(ctx, fmt.Sprint("artist.jpg\x00", artist.ID, dir), func() bool {
		s.takeArtistPicture(ctx, artist, dir, roots)
		return true
	})
}

func (s *Scanner) takeArtistPicture(ctx context.Context, artist *media.Item, dir string, roots []string) {
	// Skip disk lookup when dir IS a library scan root. In that
	// layout every artist sits in their own folder UNDER the root, so
	// looking *in* the root would find shared/library-wide images and
	// hand the same bytes to every artist (real bug from QA: every
	// artist showed the same portrait because /music/folder.jpg got
	// re-copied as `<artist.id>-poster.jpg` for hundreds of artists).
	// "artist.jpg" at the library root is still ambiguous (whose
	// portrait?), so the carve-out applies to it, too.
	if slices.ContainsFunc(roots, func(root string) bool { return filepath.Clean(root) == filepath.Clean(dir) }) {
		return
	}
	picture, ok := s.findArt(ctx, dir, artistArtFilenames, roots)
	if !ok {
		return
	}
	defer s.lockPicture(artist.ID)()
	if now, err := s.media.GetItem(ctx, artist.ID); err == nil {
		artist = now
	}
	s.sawArt(ctx, artist.ID, artFolder{dir: dir, artist: true})
	own := filepath.Join(dir, artist.ID.String()+"-poster.jpg")
	cover := s.resolveArtworkPath(ctx, artist.PosterPath, roots)
	if cover == "" && s.isPicture(ctx, own) {
		cover = own
		s.setPoster(ctx, artist, own, roots)
	}
	if same, _ := s.isSameFile(cover, own); cover != "" && !same {
		return // it is from another folder
	}
	made, isMade := s.madeFrom(ctx, cover, artist.ID)
	if cover != "" && !isMade {
		return
	}
	want := artwork.Made{Of: artist.ID, Beside: true, Picture: artwork.PictureHash(picture)}
	switch {
	case cover == "":
		s.makePoster(ctx, artist, own, nil, want, picture, roots)
	case made.Picture == "" && s.isCoverOf(ctx, own, picture, roots):
		s.markPoster(ctx, own, want, roots)
	case made != want:
		s.makePoster(ctx, artist, own, &made, want, picture, roots)
	}
}

// ErrNoPictureInFiles is returned by PosterFromFiles for an item whose files have none.
var ErrNoPictureInFiles = errors.New("scanner: the files have no picture")

// PosterFromFiles gives an album or an artist the picture from their files again, whatever they have now:
// it can be one that somebody has chosen, or one that was looked up. A scan takes over a new one in the
// files from then on. If they have none, that is an ErrNoPictureInFiles, and the old one stays.
func (s *Scanner) PosterFromFiles(ctx context.Context, item *media.Item, roots []string) error {
	defer s.lockPicture(item.ID)()
	if now, err := s.media.GetItem(ctx, item.ID); err == nil {
		item = now
	}
	places, err := s.picturePlaces(ctx, item, roots)
	if err != nil {
		return err
	}
	none := ErrNoPictureInFiles
	for _, at := range places {
		picture, err := s.pictureAt(ctx, at, roots)
		if err != nil {
			none = fmt.Errorf("read the picture in %s: %w", at.path, err) // there can be one
			continue
		}
		cover, err := coverFrom(picture)
		if err != nil {
			continue // there is none, or no program can show it
		}
		dir := at.path
		if !at.beside {
			dir = filepath.Dir(at.path)
		}
		old, own := s.resolveArtworkPath(ctx, item.PosterPath, roots), filepath.Join(dir, item.ID.String()+"-poster.jpg")
		if isOwn := filepath.Base(old) == filepath.Base(own); isOwn && item.Type == "album" {
			own = old // whatever folder of the album that lies in
		} else if !isOwn {
			old = ""
		}
		if err := s.writePoster(ctx, own, artwork.Made{Of: item.ID, Beside: at.beside, Picture: artwork.PictureHash(picture)}.Mark(cover)); err != nil {
			return fmt.Errorf("write the picture from the files: %w", err)
		}
		if !s.setPoster(ctx, item, own, roots) {
			return errors.New("the path of the picture from the files can't be stored")
		}
		if same, ok := s.isSameFile(old, own); old != "" && ok && !same {
			s.deletePicture(ctx, old)
		}
		return nil
	}
	return none
}

// picturePlaces lists where an album or an artist can have a picture, in the order in which the first
// scan looks: in a song and beside it, in the next one, and so on.
func (s *Scanner) picturePlaces(ctx context.Context, item *media.Item, roots []string) (places []picturePlace, err error) {
	albums := []uuid.UUID{item.ID}
	if item.Type == "artist" {
		below, err := s.media.ListChildren(ctx, item.ID)
		if err != nil {
			return nil, fmt.Errorf("list the albums of an artist: %w", err)
		}
		albums = nil
		for _, child := range below {
			if child.Type == "album" {
				albums = append(albums, child.ID)
			}
		}
	}
	songs, err := s.media.ListAlbumSongs(ctx, albums)
	if err != nil {
		return nil, fmt.Errorf("list the songs of an album: %w", err)
	}
	folders := map[string]bool{}
	for _, path := range pathsOf(songs) {
		dir := filepath.Dir(path)
		if item.Type == "artist" {
			dir = filepath.Dir(dir)
		} else {
			places = append(places, picturePlace{path: path})
		}
		if !folders[dir] && (item.Type != "artist" || !isLibraryRoot(dir, roots)) {
			folders[dir] = true
			places = append(places, picturePlace{path: dir, beside: true, artist: item.Type == "artist"})
		}
	}
	return places, nil
}

// isChosen reports whether somebody has chosen the picture at path for its item.
func (s *Scanner) isChosen(ctx context.Context, path string) bool {
	head, _ := s.headOf(ctx, path)
	return artwork.IsChosen(head)
}

// madeFrom reads what the picture of an item at path was made from. false if a scan hasn't made it.
func (s *Scanner) madeFrom(ctx context.Context, path string, item uuid.UUID) (artwork.Made, bool) {
	head, ok := s.headOf(ctx, path)
	if !ok {
		return artwork.Made{}, false
	}
	made, ok := artwork.MadeFrom(head)
	return made, ok && (made.Of == item || made.Of == uuid.Nil)
}

// headOf reads as much of a picture as tells where it is from.
func (s *Scanner) headOf(ctx context.Context, path string) (head []byte, ok bool) {
	if path == "" {
		return nil, false
	}
	f, err := s.mediaStore().Open(ctx, path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	head = make([]byte, artwork.MadeHead)
	n, _ := io.ReadFull(f, head)
	return head[:n], true
}

// makePoster gives an item a picture that it makes from another one, and writes it to path. old is
// what the one that is there was made from, or nil if there is none. false if it isn't written.
func (s *Scanner) makePoster(ctx context.Context, item *media.Item, path string, old *artwork.Made, from artwork.Made, picture []byte, roots []string) bool {
	cover, err := coverFrom(picture)
	if old != nil {
		if err != nil {
			s.logger.WarnContext(ctx, "a new picture can't be read; keeping the old one", "item_id", item.ID, "path", path, "err", err)
			return false
		}
		if now, isMade := s.madeFrom(ctx, path, item.ID); !isMade || now != *old {
			return false // somebody has chosen one in the meantime
		}
	} else if err != nil {
		cover = picture // clients may be able to show it
	}
	if err := s.writePoster(ctx, path, from.Mark(cover)); err != nil {
		s.logger.WarnContext(ctx, "failed to write a picture from the files", "item_id", item.ID, "path", path, "err", err)
		return false
	}
	if old != nil {
		s.logger.InfoContext(ctx, "the files have another picture now; taking it over",
			"library_id", item.LibraryID, "item_id", item.ID, "type", item.Type, "title", item.Title)
	}
	s.setPoster(ctx, item, path, roots)
	return true
}

// markPoster has a cover say what it was made from.
func (s *Scanner) markPoster(ctx context.Context, path string, from artwork.Made, roots []string) bool {
	cover, err := s.readCover(ctx, path, roots)
	if err == nil && from.Picture != "" {
		err = s.writePoster(ctx, path, from.Mark(cover))
	}
	if err != nil {
		s.logger.WarnContext(ctx, "mark a cover failed", "path", path, "err", err)
	}
	return err == nil
}

// setPoster stores where an item's picture is. Clients load it again, also if it is the same path.
func (s *Scanner) setPoster(ctx context.Context, item *media.Item, path string, roots []string) bool {
	// Only the poster: UpdateItemMetadata would also blank the genres and the summary.
	if err := s.media.UpdateItemPosterPath(ctx, item.ID, artworkPathOf(path, roots)); err != nil {
		s.logger.WarnContext(ctx, "failed to update poster_path", "item_id", item.ID, "type", item.Type, "err", err)
		return false
	}
	return true
}

// artworkPathOf is the poster_path for a picture. The /artwork/* route resolves it against the
// library's scan_paths.
func artworkPathOf(path string, roots []string) string {
	if rel := relToRoots(path, roots); rel != "" {
		return rel
	}
	return filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path)))
}

// readCover reads a cover. One that is linked to a file outside the library isn't read: it would be
// stored in the library.
func (s *Scanner) readCover(ctx context.Context, path string, roots []string) ([]byte, error) {
	if mediastore.IsLocal(s.mediaStore()) {
		return readSidecarFile(path, maxSidecarArtBytes, roots)
	}
	f, err := s.mediaStore().Open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readCapped(f, maxSidecarArtBytes)
}

// isCoverOf reports whether an older version of OnScreen has made the cover at path from a picture.
func (s *Scanner) isCoverOf(ctx context.Context, path string, picture []byte, roots []string) bool {
	cover, err := s.readCover(ctx, path, roots)
	return err == nil && makesCover(picture, cover)
}

// makesCover reports whether a cover is what OnScreen makes from a picture.
func makesCover(picture, cover []byte) bool {
	same, err := coverFrom(picture)
	return err == nil && bytes.Equal(same, cover)
}

// coverFrom makes a cover from a picture: always a JPEG.
func coverFrom(picture []byte) ([]byte, error) {
	img, err := decodeImageBytes(picture)
	if err != nil {
		return nil, err
	}
	var cover bytes.Buffer
	err = jpeg.Encode(&cover, img, &jpeg.Options{Quality: 90})
	return cover.Bytes(), err
}

// resolveArtworkPath joins relPath against each root and returns the
// first absolute path that exists in the store, or "" when none do. Used
// to tell a valid poster_path (file present, nothing to do) from a
// stale one (file missing — a prior download failed but the DB still
// advertises the reference).
func (s *Scanner) resolveArtworkPath(ctx context.Context, relPath *string, roots []string) string {
	if relPath == nil || *relPath == "" {
		return ""
	}
	for _, root := range roots {
		if abs := filepath.Join(root, filepath.FromSlash(*relPath)); s.isPicture(ctx, abs) {
			return abs
		}
	}
	return ""
}

// isPicture is posterExists, but for an empty file, which a failed download can have left.
func (s *Scanner) isPicture(ctx context.Context, path string) bool {
	info, err := mediastore.StatFile(ctx, s.mediaStore(), path)
	return err == nil && info.Size > 0
}

// artFolder is a folder with pictures for the albums or audiobooks in it, or with one for the artist
// whose folder it is. folderArt is what a scan sees of them on its way: their names, sizes and dates.
type artFolder struct {
	dir    string
	artist bool
}

type folderArt struct {
	sum    uint64
	newest time.Time
}

// artFor is a key of Scanner.artSeen.
type artFor struct {
	item   uuid.UUID
	folder artFolder
}

// noteArt notes a picture that lies beside music or audiobooks.
func noteArt(seen map[artFolder]folderArt, path string, size int64, written time.Time) {
	folder := artFolder{dir: filepath.Dir(path), artist: isArtOf(artistArtFilenames, path)}
	sum := fnv.New64a()
	_, _ = fmt.Fprint(sum, filepath.Base(path), "\x00", size, "\x00", written.UnixNano())
	art := seen[folder]
	art.sum ^= sum.Sum64()
	if written.After(art.newest) {
		art.newest = written
	}
	seen[folder] = art
}

func isArtOf(names []string, path string) bool {
	return slices.Contains(names, strings.ToLower(filepath.Base(path)))
}

// noticeArt gives an album, or its artist, the picture beside the music if that is another one than
// when the last scan came by. It is for songs that haven't changed, and reads nothing if the
// pictures haven't either.
func (s *Scanner) noticeArt(ctx context.Context, song *media.Item, path string, roots []string) {
	st, dir := scanStateFrom(ctx), filepath.Dir(path)
	if st == nil || song.ParentID == nil {
		return
	}
	covers, portrait := artFolder{dir: dir}, artFolder{dir: filepath.Dir(dir), artist: true}
	_, hasCovers := st.art[covers]
	_, hasPortrait := st.art[portrait]
	if !hasCovers && !hasPortrait {
		return
	}
	s.oncePerScan(ctx, fmt.Sprint("art\x00", *song.ParentID, dir), func() bool {
		album, err := s.parentItem(ctx, *song.ParentID)
		if err != nil || album.Type != "album" {
			return false
		}
		if hasCovers && s.isNewArt(ctx, album, covers, roots) {
			s.extractAlbumArt(ctx, album, path, roots, true)
		}
		if hasPortrait && album.ParentID != nil {
			if artist, err := s.parentItem(ctx, *album.ParentID); err == nil && s.isNewArt(ctx, artist, portrait, roots) {
				s.takeArtistPicture(ctx, artist, portrait.dir, roots)
			}
		}
		return true
	})
}

// isNewArt reports whether the pictures in a folder aren't the ones that were there when an item was
// last asked about. The first time since the server has started, one of them has to be newer than
// the item's picture.
func (s *Scanner) isNewArt(ctx context.Context, item *media.Item, folder artFolder, roots []string) bool {
	art, any := scanStateFrom(ctx).art[folder]
	last, known := s.artSeen.Swap(artFor{item.ID, folder}, art.sum)
	if known || !any {
		return known && last != art.sum
	}
	info, err := mediastore.StatFile(ctx, s.mediaStore(), s.resolveArtworkPath(ctx, item.PosterPath, roots))
	return err != nil || art.newest.After(info.ModTime)
}

// sawArt notes that an item has got what this scan has seen in a folder, if it takes that. It can be
// nothing.
func (s *Scanner) sawArt(ctx context.Context, item uuid.UUID, folder artFolder) {
	if st := scanStateFrom(ctx); st != nil && st.art != nil {
		s.artSeen.Store(artFor{item, folder}, st.art[folder].sum)
	}
}
