package media

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// An artist can have several albums of one title: six of Weezer's are called "Weezer",
// and "Rubber Soul" had other songs in the US than in the UK. And one album can lie in
// several folders, as FLAC and as MP3, and have songs of several years. What says which
// it is are the songs: on one album, a number is one song.

// AlbumSong is a file, with what it says about the album that it is from.
type AlbumSong struct {
	Path         string
	Title        string
	Disc, Number int       // 0: unknown
	Year         int       // 0: unknown
	ReleaseGroup uuid.UUID // the album in MusicBrainz: all its editions have the same
	// Length is only asked for if the rest doesn't say enough, as the file may have to
	// be read for it. 0: unknown. It can be nil.
	Length func() time.Duration
}

// AlbumTrack is a file of an album, with the entry that it is on.
type AlbumTrack struct {
	AlbumID, TrackID uuid.UUID
	AlbumSong
}

// AlbumFile is the file that an album is looked up for (CreateItemParams.Album).
type AlbumFile struct {
	AlbumSong
	// Key is the same for all files that are known to be from one album.
	Key string
	// Beside returns the songs in the file's folder that are from the same album, and
	// itself. One song alone says little.
	Beside func() []AlbumSong
	// TitleIn returns the title that the album has in the file at path, or "" if that can't
	// be read. It can be nil.
	TitleIn func(path string) string
}

// discFolderRE finds a disc marker in the name of the folder holding a song: "CD1",
// "CD 2", "Disc 3", "disk_04", "Album (Disc 2)", "Album [CD2]". The marker must stand on
// its own ("Disco 2000", "ABCD 1" don't count).
var discFolderRE = regexp.MustCompile(`(?i)(?:^|[\s(\[_.-])(?:cd|dis[ck])[\s_.-]*(\d{1,2})(?:$|[\s)\]_.-])`)

// DiscFolder reads the name of a folder that is for one disc of an album: "Album (Disc 2)"
// is "Album" and 2, and "CD2" is "" and 2. Any other name comes back as it is, with 0.
func DiscFolder(name string) (album string, disc int) {
	at := discFolderRE.FindStringSubmatchIndex(name)
	if at == nil {
		return name, 0
	}
	disc, _ = strconv.Atoi(name[at[2]:at[3]])
	return strings.TrimRight(name[:at[0]], " _.-([,"), disc
}

// AlbumFolder is the folder of the album that the song at path is from. All its discs
// have the same.
func AlbumFolder(path string) string {
	dir := filepath.Dir(path)
	name := filepath.Base(dir)
	switch album, _ := DiscFolder(name); album {
	case name:
		return dir
	case "":
		return filepath.Dir(dir)
	default:
		return filepath.Join(filepath.Dir(dir), album)
	}
}

type songPlace struct{ disc, number int }

func (s *AlbumSong) place() songPlace { return songPlace{max(s.Disc, 1), s.Number} }

func (s *AlbumSong) length() time.Duration {
	if s.Length == nil {
		return 0
	}
	return s.Length()
}

// HasTitle reports whether the title says more than the number does: "Track 03" doesn't.
func (s *AlbumSong) HasTitle() bool {
	key := titleKeyOf(s.Title)
	word := strings.TrimRight(key.latin, "0123456789")
	number, _ := strconv.Atoi(key.latin[len(word):])
	switch {
	case key.other != "":
		return true
	case word == "" || word == "unknown" || number > 0:
		return number > 0 && number != s.Number
	}
	return true
}

// AlikeTitles reports whether two songs with one number can be the same by their titles:
// "Come Together" and "01 Come Together (Remastered)".
func AlikeTitles(a, b string) bool {
	x, y := titleKeyOf(a), titleKeyOf(b)
	switch {
	case x == y:
		return true
	case x.other != "" && y.other != "":
		return partOf(x.other, y.other, 2)
	}
	return partOf(x.latin, y.latin, 4)
}

// partOf reports whether one contains the other, which has at least this many letters.
func partOf(a, b string, letters int) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	return utf8.RuneCountInString(a) >= letters && strings.Contains(b, a)
}

// isCopyOf reports whether two files with one number are the same song: by their titles, or
// by their names, if only the format is another one.
func (s *AlbumSong) isCopyOf(other *AlbumSong) bool {
	return AlikeTitles(s.Title, other.Title) || withoutExt(s.Path) == withoutExt(other.Path)
}

type songPair struct{ a, b *AlbumSong }

// songComparison is what the songs of one folder or album have in common with another's.
type songComparison struct {
	alike  []songPair // with one number and title
	others []songPair // with one number, and a title that the other side doesn't have
	untold []songPair // with one number, and a title that says nothing
	moved  int        // with a title that has another number there, which is another song's here
	found  int        // with a title that is there, and no number to compare
}

func compareSongs(a, b []AlbumSong) (c songComparison) {
	numbered := map[songPlace][]*AlbumSong{}
	titles := make([]titleKey, len(b))
	for i := range b {
		titles[i] = titleKeyOf(b[i].Title)
		if b[i].Number > 0 {
			numbered[b[i].place()] = append(numbered[b[i].place()], &b[i])
		}
	}
	for i := range a {
		s, title := &a[i], titleKeyOf(a[i].Title)
		var there []*AlbumSong
		if s.Number > 0 {
			there = numbered[s.place()]
		}
		if j := slices.IndexFunc(there, s.isCopyOf); j >= 0 && s.HasTitle() {
			c.alike = append(c.alike, songPair{s, there[j]})
			continue
		}
		if !s.HasTitle() || len(there) > 0 && !slices.ContainsFunc(there, (*AlbumSong).HasTitle) {
			if len(there) > 0 {
				c.untold = append(c.untold, songPair{s, there[0]})
			}
			continue
		}
		// As findHierarchyItem has it, the title can only be that of a song on this disc.
		elsewhere := false
		for j := range b {
			elsewhere = elsewhere || titles[j] == title && (b[j].Disc == 0 || b[j].Disc == s.place().disc)
		}
		switch {
		case elsewhere && len(there) > 0:
			c.moved++
		case elsewhere:
			c.found++
		case len(there) > 0:
			c.others = append(c.others, songPair{s, there[0]})
		}
	}
	return c
}

// sameAlbum reports whether the songs of a are from the album that has those of b, and how
// many of them it has already. The artist and the title of the album are the same.
//
// Two release groups are two albums. Else the numbers decide. If most of them are other
// songs there, it is another album, or another edition with other songs: on one album they
// would come out as versions of each other. If they are the same songs, it is one album: a
// copy in another format, or a new edition with the year of that. If they have no number in
// common, it is one album too, whatever the years: it can be a compilation, a second disc,
// or the songs that were missing.
//
// Titles can be wrong about that, and the lengths tell. The same songs with titles in
// another language are as long, and the same work in a new recording isn't.
func sameAlbum(a, b []AlbumSong) (known int, same bool) {
	if groups, others := releaseGroups(a), releaseGroups(b); len(groups) > 0 && len(others) > 0 && !haveCommon(groups, others) {
		return 0, false
	}
	c := compareSongs(a, b)
	known = len(c.alike) + c.moved + c.found
	switch {
	case len(c.others) > 0 && len(c.alike) <= len(c.others)+c.moved:
		return known, compareLengths(c.others, copyTolerance) > 0
	case known > 0:
		return known, haveCommon(years(a), years(b)) || compareLengths(c.alike, editionTolerance) >= 0
	}
	return 0, compareLengths(c.untold, editionTolerance) >= 0
}

// Two copies of a recording are as long to within a second or so, and on two editions
// there can be a longer pause at the end. Another recording is mostly further off.
const (
	copyTolerance    = 2 * time.Second
	editionTolerance = 5 * time.Second
)

// SameLength reports whether two files can be one recording by their lengths, as far as
// these are known.
func SameLength(a, b AlbumSong) bool {
	x, y := a.length(), b.length()
	return x == 0 || y == 0 || (x-y).Abs() <= editionTolerance
}

// compareLengths compares the lengths of a few songs, as one can be as long as another by
// accident: the best of five. 1: they are the same, -1: they aren't, 0: it can't tell.
func compareLengths(pairs []songPair, tolerance time.Duration) int {
	pairs = slices.Clone(pairs)
	slices.SortStableFunc(pairs, func(p, q songPair) int {
		x, y := p.a.place(), q.a.place()
		return cmp.Or(cmp.Compare(x.disc, y.disc), cmp.Compare(x.number, y.number))
	})
	same, different := 0, 0
	for _, p := range pairs[:min(len(pairs), 5)] {
		// That of the library comes first: for the other one, the file has to be read.
		there := p.b.length()
		if there == 0 {
			continue
		}
		switch here := p.a.length(); {
		case here == 0:
		case (here - there).Abs() <= tolerance:
			same++
		default:
			different++
		}
		if same == 3 {
			return 1
		}
		if different == 3 {
			return -1
		}
	}
	return 0
}

func releaseGroups(songs []AlbumSong) map[uuid.UUID]bool {
	groups := map[uuid.UUID]bool{}
	for _, s := range songs {
		if s.ReleaseGroup != uuid.Nil {
			groups[s.ReleaseGroup] = true
		}
	}
	return groups
}

func years(songs []AlbumSong) map[int]bool {
	known := map[int]bool{}
	for _, s := range songs {
		if s.Year > 0 {
			known[s.Year] = true
		}
	}
	return known
}

func albumFolders(songs []AlbumSong) map[string]bool {
	folders := map[string]bool{}
	for _, s := range songs {
		folders[AlbumFolder(s.Path)] = true
	}
	return folders
}

func haveCommon[K comparable](a, b map[K]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// unknownYears is further apart than any two years are.
const unknownYears = 10_000

// yearsBetween is how far the years of a and b are apart, or unknownYears.
func yearsBetween(a, b []AlbumSong) int {
	least := unknownYears
	for x := range years(a) {
		for y := range years(b) {
			least = min(least, max(x-y, y-x))
		}
	}
	return least
}

// closestAlbum returns which of the albums the songs are from, or -1: the one that has
// the most of them already, or else the one of about their year. One song alone, with
// another year, says nothing about that.
func closestAlbum(songs []AlbumSong, albums [][]AlbumSong) int {
	best, bestKnown, bestYears := -1, 0, 0
	for i, album := range albums {
		known, same := sameAlbum(songs, album)
		if !same {
			continue
		}
		apart := yearsBetween(songs, album)
		if len(album) == 1 && apart > 0 {
			apart = unknownYears
		}
		if best < 0 || known > bestKnown || known == bestKnown && apart < bestYears {
			best, bestKnown, bestYears = i, known, apart
		}
	}
	return best
}

// AlbumsIn sorts songs, whose albums have one artist and title, by the album that they are
// from. The first song is on the first one.
//
// What lies in one folder comes first. An album can have songs of several years there, but
// if they are in each other's way, they are from two: iTunes puts both in one folder.
func AlbumsIn(songs []AlbumSong) [][]AlbumSong {
	type release struct {
		group uuid.UUID
		year  int
	}
	var parts [][]AlbumSong
	for _, folder := range groupSongs(songs, func(s AlbumSong) string { return AlbumFolder(s.Path) }) {
		parts = append(parts, joinAlbums(groupSongs(folder, func(s AlbumSong) release { return release{s.ReleaseGroup, s.Year} }))...)
	}
	return joinAlbums(parts)
}

// joinAlbums puts together the parts that are from one album.
func joinAlbums(parts [][]AlbumSong) (albums [][]AlbumSong) {
	for _, part := range parts {
		if i := closestAlbum(part, albums); i >= 0 {
			albums[i] = append(albums[i], part...)
		} else {
			albums = append(albums, slices.Clone(part))
		}
	}
	return albums
}

func groupSongs[K comparable](songs []AlbumSong, key func(AlbumSong) K) (groups [][]AlbumSong) {
	index := map[K]int{}
	for _, s := range songs {
		i, ok := index[key(s)]
		if !ok {
			i = len(groups)
			index[key(s)], groups = i, append(groups, nil)
		}
		groups[i] = append(groups[i], s)
	}
	return groups
}

// albumCandidate is an album of the artist that a file may be from.
type albumCandidate struct {
	title titleMatch
	songs []AlbumSong
}

type titleMatch int

const (
	sameTitle titleMatch = iota
	// Somebody has given the album another title. Two of one title can hardly do without.
	// What its files call it isn't known, as they are gone.
	editedTitle
	// Its files have another title than this one.
	otherTitle
)

// pick returns which of the albums the file is from, or -1.
func (f *AlbumFile) pick(albums []albumCandidate) int {
	if len(albums) == 0 {
		return -1
	}
	// The one that has the files beside it.
	songs := f.Beside()
	beside := map[string]bool{}
	for _, s := range songs {
		beside[s.Path] = s.Path != f.Path
	}
	best, most := -1, 0
	for i, album := range albums {
		n := 0
		for _, s := range album.songs {
			if beside[s.Path] {
				n++
			}
		}
		if n > most {
			best, most = i, n
		}
	}
	if best >= 0 {
		return best
	}

	var named [][]AlbumSong
	var index []int
	for i, album := range albums {
		if album.title == sameTitle {
			named, index = append(named, album.songs), append(index, i)
		}
	}
	if i := closestAlbum(songs, named); i >= 0 {
		return index[i]
	}
	// If the title says nothing, it has to be the same songs, in the same folder.
	return slices.IndexFunc(albums, func(album albumCandidate) bool {
		known, same := sameAlbum(songs, album.songs)
		return album.title == editedTitle && same && known > 0 && haveCommon(albumFolders(songs), albumFolders(album.songs))
	})
}

// titleOf compares the title that an album's files have with the one of this file. A few
// of them have to do.
func (f *AlbumFile) titleOf(songs []AlbumSong, title string) titleMatch {
	if f.TitleIn == nil {
		return editedTitle
	}
	songs = slices.DeleteFunc(slices.Clone(songs), func(s AlbumSong) bool { return s.Path == f.Path })
	for _, s := range songs[:min(len(songs), 3)] {
		if called := f.TitleIn(s.Path); called != "" && SameTitle(called, title) {
			return sameTitle
		} else if called != "" {
			return otherTitle
		}
	}
	return editedTitle
}

// findAlbum is findHierarchyItem for the album that p.Album is from. children are those of
// the artist.
func (s *Service) findAlbum(ctx context.Context, p CreateItemParams, children []Item) *Item {
	var ids []uuid.UUID
	var found []*Item
	for i := range children {
		c := &children[i]
		if c.Type == p.Type && (SameTitle(c.Title, p.Title) || slices.Contains(c.LockedFields, FieldTitle)) {
			ids, found = append(ids, c.ID), append(found, c)
		}
	}
	if len(found) == 0 {
		return nil
	}
	songs, err := s.songsOfAlbums(ctx, p.LibraryID, ids)
	if err != nil {
		s.logger.WarnContext(ctx, "read the songs of albums with one title failed", "title", p.Title, "err", err)
	}
	albums := make([]albumCandidate, len(found))
	for i, c := range found {
		albums[i].songs = songs[c.ID]
		if !SameTitle(c.Title, p.Title) {
			albums[i].title = p.Album.titleOf(songs[c.ID], p.Title)
		}
	}
	// A file that is on one of them stays there, unless that one's files have another title.
	own := slices.Index(ids, valueOr(p.FormerItem, uuid.Nil))
	if own >= 0 && albums[own].title == sameTitle {
		return found[own]
	}
	if i := p.Album.pick(albums); i >= 0 {
		// It can be there because only some of the songs had this title at the last scan.
		// Now all have it, and the album that they are on takes it too (moveOrCreate).
		// The clean-up after the scan puts the two together.
		if p.Corrected != nil && p.FormerItem != nil && *p.FormerItem != ids[i] {
			if album := p.Corrected(); album != nil && album.CreatedAt.Before(found[i].CreatedAt) {
				return nil
			}
		}
		return found[i]
	}
	if own >= 0 && albums[own].title == editedTitle {
		return found[own]
	}
	return nil
}

func valueOr[T any](p *T, other T) T {
	if p == nil {
		return other
	}
	return *p
}

// songsOfAlbums are the songs that live albums have, with those whose files are missing,
// and those that this scan is just adding.
func (s *Service) songsOfAlbums(ctx context.Context, libraryID uuid.UUID, albums []uuid.UUID) (map[uuid.UUID][]AlbumSong, error) {
	tracks, err := s.rw.ListAlbumSongs(ctx, albums)
	if err != nil {
		return nil, err
	}
	cache := scanCacheFrom(ctx)
	remembered, err := cache.rememberedItems(ctx, libraryID, s.rw.ListRememberedItems)
	if err != nil {
		return nil, err
	}
	songs, stored := map[uuid.UUID][]AlbumSong{}, map[string]bool{}
	for _, t := range tracks {
		stored[t.Path] = true
		if !cache.isMisfiled(t.Path) {
			songs[t.AlbumID] = append(songs[t.AlbumID], t.AlbumSong)
		}
	}
	for _, id := range albums {
		songs[id] = append(songs[id], remembered.songsOf(id)...)
		for _, song := range cache.newSongs(id) {
			if !stored[song.Path] {
				songs[id] = append(songs[id], song)
			}
		}
	}
	return songs, nil
}

// tracksOf are the songs of an album whose files are missing.
func (m rememberedItems) tracksOf(album uuid.UUID) (tracks []AlbumTrack) {
	for _, t := range m.at[rememberedPlace{itemType: "track", parent: album}] {
		for _, path := range t.FilePaths {
			tracks = append(tracks, AlbumTrack{AlbumID: album, TrackID: t.ID, AlbumSong: AlbumSong{
				Path: path, Title: t.Title, Disc: valueOr(t.DiscNumber, 0), Number: valueOr(t.Index, 0),
				Year: valueOr(t.Year, 0), ReleaseGroup: valueOr(t.ReleaseGroup, uuid.Nil),
				Length: func() time.Duration { return time.Duration(valueOr(t.DurationMS, 0)) * time.Millisecond },
			}})
		}
	}
	return tracks
}

func (m rememberedItems) songsOf(album uuid.UUID) (songs []AlbumSong) {
	for _, t := range m.tracksOf(album) {
		songs = append(songs, t.AlbumSong)
	}
	return songs
}

// findAlbum returns the hidden album that p.Album is from, or nil.
func (m rememberedItems) findAlbum(p CreateItemParams) *rememberedEntry {
	var albums []albumCandidate
	var found []*rememberedEntry
	for _, e := range m.at[rememberedPlace{itemType: p.Type, parent: *p.ParentID}] {
		album := albumCandidate{songs: m.songsOf(e.ID)}
		if !SameTitle(e.Title, p.Title) {
			if !e.TitleEdited {
				continue
			}
			album.title = editedTitle
		}
		albums, found = append(albums, album), append(found, e)
	}
	if i := p.Album.pick(albums); i >= 0 {
		return found[i]
	}
	return nil
}

// addToAlbum keeps a file that this scan is adding to an album: one for each folder will do.
// Others of an album with this title can come before its songs are stored.
func (c *ScanCache) addToAlbum(album uuid.UUID, file *AlbumFile) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.added == nil {
		c.added = map[uuid.UUID]map[string]*AlbumFile{}
	}
	if c.added[album] == nil {
		c.added[album] = map[string]*AlbumFile{}
	}
	if folder := filepath.Dir(file.Path) + "\x00" + file.Key; c.added[album][folder] == nil {
		c.added[album][folder] = file
	}
}

// newSongs are the songs that this scan is adding to an album, or will.
func (c *ScanCache) newSongs(album uuid.UUID) (songs []AlbumSong) {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	files := slices.Collect(maps.Values(c.added[album]))
	c.mu.Unlock()
	for _, file := range files {
		songs = append(songs, file.Beside()...)
	}
	slices.SortFunc(songs, func(a, b AlbumSong) int { return strings.Compare(a.Path, b.Path) })
	return songs
}

// ListAlbumSongs returns the active files of some albums, the oldest first.
func (s *Service) ListAlbumSongs(ctx context.Context, albums []uuid.UUID) ([]AlbumTrack, error) {
	songs, err := s.rw.ListAlbumSongs(ctx, albums)
	if err != nil {
		return nil, fmt.Errorf("list the songs of albums: %w", err)
	}
	return songs, nil
}

// ListUnevenAlbums returns the albums of a library that may be several of one title: where
// a song has several files, or the songs have several years or release groups.
func (s *Service) ListUnevenAlbums(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	ids, err := s.rw.ListUnevenAlbums(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list uneven albums %s: %w", libraryID, err)
	}
	return ids, nil
}

// AlbumPair is an album and another one with its title.
type AlbumPair struct{ ID, OtherID uuid.UUID }

// ListAlbumsDatedLikeAnother returns the albums that have the year of another one with
// their title and artist, and not one of their own songs has it.
func (s *Service) ListAlbumsDatedLikeAnother(ctx context.Context, libraryID uuid.UUID) ([]AlbumPair, error) {
	pairs, err := s.rw.ListAlbumsDatedLikeAnother(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list albums dated like another %s: %w", libraryID, err)
	}
	return pairs, nil
}

// RemeasureAlbumsOf has the loudness of the albums that these files are on worked out again.
func (s *Service) RemeasureAlbumsOf(ctx context.Context, paths []string) error {
	if err := s.rw.RemeasureAlbumsOf(ctx, paths); err != nil {
		return fmt.Errorf("measure albums again: %w", err)
	}
	return nil
}

// MoveTrack puts a song on another album, with all that belongs to it. ErrConflict if that
// has one with its number.
func (s *Service) MoveTrack(ctx context.Context, id, albumID uuid.UUID) error {
	if err := s.rw.ReparentMediaItem(ctx, id, &albumID); err != nil {
		if _, taken := takenBy(err); taken {
			return ErrConflict
		}
		return fmt.Errorf("move track %s: %w", id, err)
	}
	return nil
}

// TrackNumber is the number that a song has in its files now.
type TrackNumber struct {
	ID     uuid.UUID
	Number int
	Disc   *int
}

// RenumberTracks gives songs of an album other numbers. One that another song has is only free
// if that gets another one too.
func (s *Service) RenumberTracks(ctx context.Context, albumID uuid.UUID, numbers []TrackNumber) error {
	songs, err := s.rw.ListMediaItemChildren(ctx, albumID)
	if err != nil {
		return fmt.Errorf("list the songs of %s: %w", albumID, err)
	}
	numbers = slices.DeleteFunc(slices.Clone(numbers), func(n TrackNumber) bool {
		return !slices.ContainsFunc(songs, func(song Item) bool { return song.ID == n.ID })
	})
	for refused := true; refused; {
		taken := map[songPlace]bool{}
		for _, song := range songs {
			if song.Index != nil && !slices.ContainsFunc(numbers, func(n TrackNumber) bool { return n.ID == song.ID }) {
				taken[songPlace{TrackDisc(song.DiscNumber), *song.Index}] = true
			}
		}
		i := slices.IndexFunc(numbers, func(n TrackNumber) bool {
			place := songPlace{TrackDisc(n.Disc), n.Number}
			defer func() { taken[place] = true }()
			return taken[place]
		})
		if refused = i >= 0; refused {
			numbers = slices.Delete(numbers, i, i+1)
		}
	}
	// First without any, as two can have changed theirs.
	for _, n := range numbers {
		if err := s.rw.SetTrackNumber(ctx, n.ID, nil, n.Disc); err != nil {
			return fmt.Errorf("renumber track %s: %w", n.ID, err)
		}
	}
	for _, n := range numbers {
		if err := s.rw.SetTrackNumber(ctx, n.ID, &n.Number, n.Disc); err != nil {
			return fmt.Errorf("renumber track %s: %w", n.ID, err)
		}
	}
	return nil
}

// sameAlbums picks those of the pairs from ListDuplicateChildItems that are one album.
func (s *Service) sameAlbums(ctx context.Context, pairs []DuplicatePair) (same []DuplicatePair, err error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	albums := map[uuid.UUID]*Item{}
	var ids []uuid.UUID
	for _, pair := range pairs {
		for _, id := range []uuid.UUID{pair.SurvivorID, pair.LoserID} {
			if albums[id] != nil {
				continue
			}
			album, err := s.rw.GetMediaItem(ctx, id)
			if err != nil {
				return nil, err
			}
			albums[id], ids = &album, append(ids, id)
		}
	}
	tracks, err := s.rw.ListAlbumSongs(ctx, ids)
	if err != nil {
		return nil, err
	}
	songs := map[uuid.UUID][]AlbumSong{}
	for _, t := range tracks {
		songs[t.AlbumID] = append(songs[t.AlbumID], t.AlbumSong)
	}
	stay := map[uuid.UUID][]uuid.UUID{} // of each group, the survivor and those that aren't the same
	for _, pair := range pairs {
		group := stay[pair.SurvivorID]
		if group == nil {
			group = []uuid.UUID{pair.SurvivorID}
		}
		i := slices.IndexFunc(group, func(id uuid.UUID) bool {
			return canMerge(albums[pair.LoserID], albums[id], songs[pair.LoserID], songs[id])
		})
		if i >= 0 {
			same = append(same, DuplicatePair{LoserID: pair.LoserID, SurvivorID: group[i]})
			songs[group[i]] = append(songs[group[i]], songs[pair.LoserID]...)
		} else {
			group = append(group, pair.LoserID)
		}
		stay[pair.SurvivorID] = group
	}
	return same, nil
}

// canMerge reports whether two albums are one, and their songs can be put together by their
// numbers. If the years say otherwise, the titles have to be the same, and the songs or the
// folder: "Live 1994" and "Live 1995" are two.
func canMerge(a, b *Item, songsA, songsB []AlbumSong) bool {
	known, same := sameAlbum(songsA, songsB)
	c := compareSongs(songsA, songsB)
	if wrong := len(c.others) + c.moved; !same || wrong > 0 && wrong >= len(c.alike) {
		return false
	}
	return a.Year == nil || b.Year == nil || *a.Year == *b.Year ||
		SameTitle(a.Title, b.Title) && (known > 0 || haveCommon(albumFolders(songsA), albumFolders(songsB)))
}
