package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// coverLibrary is a library on disk that whole scans run on, one file at a time.
type coverLibrary struct {
	*mockMediaService
	mu   sync.Mutex
	t    *testing.T
	id   uuid.UUID
	kind string // "music", or "audiobook"
	root string
	s    *Scanner
	rows []string // the files, the oldest first
	made int      // songs that were written; no two have the same size
	set  int      // how often the path of a picture was stored
	list int      // how often the files of an album or a book were listed
	lost bool     // no path can be stored

	remote bool             // see moveAway. For that:
	puts   int              // how often a picture was written
	full   bool             // none can be written
	bars   string           // files with this in their paths can't be read
	open   func(key string) // is told of each file that is read
}

func newCoverLibrary(t *testing.T) *coverLibrary {
	l := &coverLibrary{mockMediaService: newMockMediaService(), t: t, id: uuid.New(), kind: "music", root: t.TempDir()}
	l.restart()
	return l
}

func (l *coverLibrary) restart() {
	l.s = New(l, nil, serialConc{}, slog.New(slog.DiscardHandler))
	l.s.probeFile = func(context.Context, string) (*ProbeResult, error) { return &ProbeResult{}, nil }
	if l.remote {
		l.s.WithMediaStore(l)
	}
}

// moveAway has the scanner read the library through a store that isn't the local disk: this one.
func (l *coverLibrary) moveAway() *coverLibrary {
	l.remote = true
	l.s.WithMediaStore(l)
	return l
}

func (l *coverLibrary) Stat(ctx context.Context, key string) (mediastore.FileInfo, error) {
	return mediastore.Local{}.Stat(ctx, key)
}
func (l *coverLibrary) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "", nil
}
func (l *coverLibrary) Walk(ctx context.Context, prefix string, fn func(mediastore.ObjectInfo) error) error {
	return mediastore.Local{}.Walk(ctx, prefix, fn)
}
func (l *coverLibrary) Delete(ctx context.Context, key string) error {
	return mediastore.Local{}.Delete(ctx, key)
}
func (l *coverLibrary) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	if l.open != nil {
		l.open(key)
	}
	if l.bars != "" && strings.Contains(key, l.bars) {
		return nil, errors.New("access is denied")
	}
	return mediastore.Local{}.Open(ctx, key)
}
func (l *coverLibrary) Put(ctx context.Context, key string, data []byte) error {
	l.mu.Lock()
	l.puts++
	l.mu.Unlock()
	if l.full {
		return errors.New("no space left on device")
	}
	return mediastore.Local{}.Put(ctx, key, data)
}

func (l *coverLibrary) GetItem(ctx context.Context, id uuid.UUID) (*media.Item, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	item, err := l.mockMediaService.GetItem(ctx, id)
	if err != nil {
		return nil, err
	}
	now := *item // as from the database
	return &now, nil
}

func (l *coverLibrary) UpdateItemPosterPath(ctx context.Context, id uuid.UUID, path string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lost {
		return errors.New("the database is gone")
	}
	l.set++
	return l.mockMediaService.UpdateItemPosterPath(ctx, id, path)
}

func (l *coverLibrary) FindOrCreateHierarchyItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	for _, item := range l.items {
		if item.Type == p.Type && item.Title == p.Title && derefUUID(item.ParentID) == derefUUID(p.ParentID) {
			return l.GetItem(ctx, item.ID)
		}
	}
	item, err := l.mockMediaService.FindOrCreateHierarchyItem(ctx, p)
	if err != nil {
		return nil, err
	}
	return l.GetItem(ctx, item.ID)
}

func (l *coverLibrary) FindOrCreateItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	for _, item := range l.items {
		if item.Type == p.Type && item.Title == p.Title {
			return l.GetItem(ctx, item.ID)
		}
	}
	item, err := l.mockMediaService.FindOrCreateItem(ctx, p)
	if err != nil {
		return nil, err
	}
	return l.GetItem(ctx, item.ID)
}

func (l *coverLibrary) CreateOrUpdateFile(ctx context.Context, p media.CreateFileParams) (*media.File, bool, error) {
	old, known := l.fileByPath[p.FilePath]
	file, _, err := l.mockMediaService.CreateOrUpdateFile(ctx, p)
	file.FileHash, file.ScannedAt = p.FileHash, time.Now()
	if known {
		delete(l.files, old.ID)
		delete(l.files, file.ID)
		file.ID = old.ID
		l.files[file.ID] = file
	} else {
		l.rows = append(l.rows, p.FilePath)
	}
	return file, !known, err
}

func (l *coverLibrary) RecheckFile(_ context.Context, id uuid.UUID) error {
	l.files[id].ScannedAt = time.Unix(0, 0)
	return nil
}

func (l *coverLibrary) GetFiles(_ context.Context, item uuid.UUID) (files []media.File, err error) {
	for _, path := range l.rows {
		if file := l.fileByPath[path]; file.MediaItemID == item {
			files = append(files, *file)
		}
	}
	return files, nil
}

func (l *coverLibrary) ListFilePathsBelow(_ context.Context, item uuid.UUID) (paths []string, err error) {
	l.list++
	for _, path := range l.rows {
		on := l.items[l.fileByPath[path].MediaItemID]
		for on.ID != item && on.ParentID != nil {
			on = l.items[*on.ParentID]
		}
		if on.ID == item {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func (l *coverLibrary) ListAlbumSongs(_ context.Context, albums []uuid.UUID) (songs []media.AlbumTrack, err error) {
	l.list++
	for _, path := range l.rows {
		song := l.items[l.fileByPath[path].MediaItemID]
		if song.Type == "track" && slices.Contains(albums, *song.ParentID) {
			songs = append(songs, media.AlbumTrack{AlbumID: *song.ParentID, TrackID: song.ID, AlbumSong: media.AlbumSong{Path: path, Title: song.Title}})
		}
	}
	return songs, l.mixedErr
}

// scan reads the library, or only a folder in it.
func (l *coverLibrary) scan(folder string) {
	l.t.Helper()
	var err error
	if folder == "" {
		_, err = l.s.ScanLibrary(context.Background(), l.id, l.kind, []string{l.root})
	} else {
		_, err = l.s.ScanDirectory(context.Background(), l.id, l.kind, l.path(folder), []string{l.root})
	}
	if err != nil {
		l.t.Fatal(err)
	}
}

// reprobe has all files read again.
func (l *coverLibrary) reprobe() {
	for _, file := range l.fileByPath {
		file.FileHash = nil
	}
}

func (l *coverLibrary) path(name string) string {
	return filepath.Join(l.root, filepath.FromSlash(name))
}

// write puts a file there that is an hour old: it is no half-written one.
func (l *coverLibrary) write(path string, data []byte) {
	l.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		l.t.Fatal(err)
	}
	l.date(path, time.Now().Add(-time.Hour))
}

func (l *coverLibrary) date(path string, at time.Time) {
	l.t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		l.t.Fatal(err)
	}
}

// coloured is a picture of one colour, "red", "green" or "blue". Others can't be read.
func coloured(t *testing.T, name string, quality int) []byte {
	t.Helper()
	colour, ok := map[string]color.RGBA{"red": {R: 255, A: 255}, "green": {G: 255, A: 255}, "blue": {B: 255, A: 255}}[name]
	if !ok {
		return []byte(name)
	}
	img := image.NewRGBA(image.Rect(0, 0, 24, 24))
	draw.Draw(img, img.Bounds(), image.NewUniform(colour), image.Point{}, draw.Src)
	var data bytes.Buffer
	if err := jpeg.Encode(&data, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

// song writes one, "Elton John/Blue Moves/01 Tonight", with a picture in it, or "" for none.
func (l *coverLibrary) song(name, album, picture string) string {
	l.t.Helper()
	path := l.path(name + ".flac")
	l.made++
	writeTaggedFLAC(l.t, path, "ARTIST=Elton John", "ALBUM="+album, "TITLE="+filepath.Base(name)[3:], "TRACKNUMBER="+filepath.Base(name)[:2], "COMMENT="+strings.Repeat(".", l.made))
	data, err := os.ReadFile(path)
	if err != nil {
		l.t.Fatal(err)
	}
	if picture != "" {
		picture := coloured(l.t, picture, 75)
		block := pictureBlock(uint32(len(picture)), picture)
		data = slices.Concat(data[:4], []byte{6, byte(len(block) >> 16), byte(len(block) >> 8), byte(len(block))}, block, data[4:])
	}
	l.write(path, data)
	return path
}

func (l *coverLibrary) picture(name, colour string) string {
	path := l.path(name)
	l.write(path, coloured(l.t, colour, 75))
	return path
}

func (l *coverLibrary) item(kind, title string) *media.Item {
	l.t.Helper()
	for _, item := range l.items {
		if item.Type == kind && item.Title == title {
			return item
		}
	}
	l.t.Fatalf("there is no %s %q", kind, title)
	return nil
}

// posterOf is the file with the picture of an item, and its colour, or what is in it.
func (l *coverLibrary) posterOf(item *media.Item) (path, colour string) {
	l.t.Helper()
	if item.PosterPath == nil {
		return "", "none"
	}
	path = l.path(*item.PosterPath)
	data, err := os.ReadFile(path)
	if err != nil {
		return path, "gone"
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return path, string(data)
	}
	r, g, b, _ := img.At(4, 4).RGBA()
	return path, map[uint32]string{r: "red", g: "green", b: "blue"}[max(r, g, b)]
}

// choose stores a picture as one that was looked up, or that an admin has chosen in an older version.
// It can be from OnScreen itself.
func (l *coverLibrary) choose(item *media.Item, folder, colour string) {
	l.t.Helper()
	provider := roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(coloured(l.t, colour, 90)))}, nil
	})
	path, err := artwork.New(l.t.TempDir()).WithHTTPClient(&http.Client{Transport: provider}).ReplacePoster(context.Background(), item.ID, "https://pictures.test/1.jpg", l.path(folder))
	l.stored(item, path, err)
}

// pick stores a picture as an admin's choice.
func (l *coverLibrary) pick(item *media.Item, folder, colour string) {
	l.t.Helper()
	path, err := artwork.New(l.t.TempDir()).ChoosePoster(context.Background(), item.ID, coloured(l.t, colour, 90), l.path(folder))
	l.stored(item, path, err)
}

func (l *coverLibrary) stored(item *media.Item, path string, err error) {
	l.t.Helper()
	if err != nil {
		l.t.Fatal(err)
	}
	rel := relToRoots(path, []string{l.root})
	item.PosterPath = &rel
	l.date(path, time.Now().Add(-time.Hour))
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCovers(t *testing.T) {
	const (
		dir  = "Elton John/Blue Moves"
		keep = "as it is" // for a song that isn't written
	)
	songs := []string{"01 Tonight", "02 Cage", "03 Chameleon"}
	type step func(l *coverLibrary, album *media.Item)
	in := func(colours ...string) step { // the pictures in the three songs, or one for all
		return func(l *coverLibrary, _ *media.Item) {
			for i, song := range songs {
				if colour := colours[i%len(colours)]; colour != keep {
					l.song(dir+"/"+song, "Blue Moves", colour)
				}
			}
		}
	}
	beside := func(colour string) step {
		return func(l *coverLibrary, _ *media.Item) { l.picture(dir+"/cover.jpg", colour) }
	}
	better := func(colour string) step {
		return func(l *coverLibrary, _ *media.Item) { l.picture(dir+"/Folder.JPG", colour) }
	}
	without := func(l *coverLibrary, _ *media.Item) {
		if err := os.Remove(l.path(dir + "/cover.jpg")); err != nil {
			l.t.Fatal(err)
		}
	}
	again := func(l *coverLibrary, _ *media.Item) { l.reprobe() }
	noPath := func(l *coverLibrary, album *media.Item) { album.PosterPath = nil }
	gone := func(song string) step {
		return func(l *coverLibrary, _ *media.Item) {
			if err := os.Remove(l.path(dir + "/" + song + ".flac")); err != nil {
				l.t.Fatal(err)
			}
		}
	}
	restart := func(l *coverLibrary, _ *media.Item) { l.restart() }
	untagged := func(l *coverLibrary, _ *media.Item) { l.write(l.path(dir+"/04 Boogie.flac"), []byte("no tags")) }
	copied := func(colour string) step { // somebody has copied the cover of another album
		return func(l *coverLibrary, album *media.Item) {
			path, _ := l.posterOf(album)
			l.write(path, artwork.Made{Of: uuid.New(), Picture: artwork.PictureHash(nil)}.Mark(coloured(l.t, colour, 90)))
		}
	}
	lock := func(name string) step { return func(l *coverLibrary, _ *media.Item) { l.moveAway().bars = name } }
	choose := func(colour string) step {
		return func(l *coverLibrary, album *media.Item) { l.choose(album, dir, colour) }
	}
	pick := func(colour string) step {
		return func(l *coverLibrary, album *media.Item) { l.pick(album, dir, colour) }
	}
	older := func(colour string) step { // an older version has made the cover
		return func(l *coverLibrary, album *media.Item) {
			path, _ := l.posterOf(album)
			l.write(path, coloured(l.t, colour, 90))
		}
	}
	since := func(year int, month time.Month, day int) step { // the cover is from then
		return func(l *coverLibrary, album *media.Item) {
			path, _ := l.posterOf(album)
			l.date(path, time.Date(year, month, day, 0, 0, 0, 0, time.UTC))
		}
	}
	all := func(steps ...step) step {
		return func(l *coverLibrary, album *media.Item) {
			for _, s := range steps {
				s(l, album)
			}
		}
	}
	redBeside := all(in(""), beside("red"))
	for _, tc := range []struct {
		name  string
		steps []step   // each followed by a scan; the first one adds the album
		want  []string // the cover after each
	}{
		{"in all songs", []step{in("red"), in("blue"), in("green")}, []string{"red", "blue", "green"}},
		{"in one song after the other", []step{in("red"), in("blue", keep, keep), in(keep, "blue", keep), in(keep, keep, "blue")}, []string{"red", "red", "red", "blue"}},
		{"in the last song first", []step{in("red"), in(keep, keep, "blue"), in(keep, "blue", keep), in("blue", keep, keep)}, []string{"red", "red", "red", "blue"}},
		{"in one song only", []step{in("red"), in(keep, "blue", keep), in(keep, "blue", keep)}, []string{"red", "red", "red"}},
		{"beside the songs", []step{redBeside, beside("blue"), beside("green")}, []string{"red", "blue", "green"}},
		{"beside the songs, and they are read again", []step{redBeside, all(beside("blue"), again)}, []string{"red", "blue"}},
		{"beside the songs, under a name that goes first", []step{all(in(""), better("red")), beside("blue"), better("green")}, []string{"red", "blue", "blue"}},
		{"beside songs that have one", []step{all(in("red"), beside("red")), beside("blue"), in("red")}, []string{"red", "red", "red"}},
		{"in the songs, and the old one is still beside them", []step{all(in("red"), beside("red")), in("blue")}, []string{"red", "blue"}},
		{"in all songs, and the album has the one beside them", []step{redBeside, in("blue"), beside("green")}, []string{"red", "blue", "blue"}},
		{"in one song after the other, and the album has the one beside them", []step{redBeside, in("blue", keep, keep), in(keep, "blue", keep), in(keep, keep, "blue")}, []string{"red", "red", "red", "blue"}},
		{"in some songs, and the album has the one beside them", []step{redBeside, in("blue", keep, keep), beside("green"), in(keep, "blue", "blue")}, []string{"red", "red", "green", "blue"}},
		{"in a new song, and the album has the one beside them", []step{redBeside, func(l *coverLibrary, _ *media.Item) { l.song(dir+"/04 Boogie", "Blue Moves", "blue") }, again}, []string{"red", "red", "red"}},
		{"the same one in all songs, and another one beside them later", []step{redBeside, in("red"), beside("blue"), in("green")}, []string{"red", "red", "red", "green"}},
		{"in all songs that are left, and the album has the one beside them", []step{redBeside, all(in("blue", "blue", keep), gone("03 Chameleon"))}, []string{"red", "blue"}},
		{"the same one in all songs, and one song loses it later", []step{redBeside, in("red"), beside("blue"), in("", keep, keep)}, []string{"red", "red", "red", "red"}},
		{"in some songs, and none beside them now", []step{redBeside, all(in("blue", keep, keep), without)}, []string{"red", "blue"}},
		{"in and beside the songs", []step{all(in("red"), beside("red")), all(in("blue"), beside("blue"))}, []string{"red", "blue"}},
		{"none in the songs now", []step{in("red"), in(""), in("")}, []string{"red", "red", "red"}},
		{"none beside the songs now", []step{redBeside, all(in(""), without), again}, []string{"red", "red", "red"}},
		{"none in the songs now, and another one beside them", []step{in("red"), all(in(""), beside("blue"))}, []string{"red", "blue"}},
		{"there wasn't any", []step{in(""), beside("blue")}, []string{"none", "blue"}},
		{"there wasn't any, and the songs get it", []step{in(""), in("blue")}, []string{"none", "blue"}},
		{"one for each song", []step{in("red", "green", "blue"), in("red", "green", "blue"), in("red", keep, keep), again}, []string{"red", "red", "red", "red"}},
		{"one for each song now", []step{in("red"), in("green", "blue", "blue"), in("green", "blue", "blue"), again}, []string{"red", "green", "green", "green"}},
		{"one that can't be read", []step{in("red"), in("broken"), beside("broken"), in("blue")}, []string{"red", "red", "red", "blue"}},
		{"the first one can't be read", []step{in("broken"), in("blue")}, []string{"broken", "broken"}},
		{"a song can't be read", []step{in("red"), all(lock("02 Cage"), in("blue", keep, "blue")), all(lock(""), in(keep, "blue", keep))}, []string{"red", "red", "blue"}},

		{"in all songs that can have one", []step{all(in("red"), untagged), in("blue")}, []string{"red", "blue"}},

		{"the cover of another album", []step{in("red"), all(copied("green"), in("blue"))}, []string{"red", "green"}},
		{"an admin has chosen one", []step{in("red"), pick("green"), in("blue"), beside("blue"), again}, []string{"red", "green", "green", "green", "green"}},
		{"an admin had chosen one in an older version", []step{in("red"), choose("green"), in("blue"), beside("blue"), again}, []string{"red", "green", "green", "green", "green"}},
		{"one was looked up, and there is a new one beside the songs", []step{redBeside, choose("green"), beside("blue"), in("blue"), again}, []string{"red", "green", "green", "green", "green"}},
		{"one was chosen, and its path is lost", []step{in("red"), all(choose("green"), noPath, in("blue"))}, []string{"red", "green"}},
		{"there wasn't any, and one was looked up", []step{in(""), choose("green"), all(in("blue"), beside("blue")), again}, []string{"none", "green", "green", "green"}},

		{"an older version made it", []step{in("red"), older("red"), in("red"), in("blue")}, []string{"red", "red", "red", "blue"}},
		{"an older version made it, and it isn't in the songs now", []step{in("red"), all(older("red"), in("blue"))}, []string{"red", "blue"}},
		{"an older version made it, from the one beside", []step{redBeside, older("red"), all(beside("blue"), again)}, []string{"red", "red", "blue"}},
		{"an older version made it, from the one beside, and the songs aren't read", []step{redBeside, older("red"), beside("blue")}, []string{"red", "red", "blue"}},
		{"an older version kept it", []step{in("blue"), all(older("red"), again)}, []string{"blue", "blue"}},
		{"an older version made it, of another song's", []step{in("green", "red", "red"), all(older("red"), again), again, in("green", "green", keep), in("green", "green", "green")}, []string{"green", "red", "red", "red", "green"}},
		{"an older version made it, from the one beside, and all songs have one now", []step{redBeside, all(older("red"), in("blue"))}, []string{"red", "blue"}},
		{"an older version made it, from the one beside, and some songs have one now", []step{redBeside, all(older("red"), in("blue", keep, keep)), in(keep, "blue", "blue")}, []string{"red", "red", "blue"}},
		{"an older version made it, and a song can't be read", []step{in("green", "blue", "red"), all(older("red"), lock("02 Cage"), again), all(lock(""), again)}, []string{"green", "red", "red"}},
		{"an older version made it, and there is a new one beside the songs while one can't be read", []step{redBeside, all(older("red"), lock("02 Cage"), beside("blue")), lock("")}, []string{"red", "red", "blue"}},
		{"an older version preferred the one beside", []step{all(in("blue"), beside("red")), all(older("red"), since(2026, time.May, 8), again), again, beside("green")}, []string{"blue", "red", "red", "blue"}},
		{"a less old version didn't", []step{all(in("blue"), beside("red")), all(older("red"), since(2026, time.May, 10), again)}, []string{"blue", "blue"}},

		{"a new one is older than the cover, after a restart", []step{redBeside, all(restart, beside("blue")), all(restart, again)}, []string{"red", "red", "blue"}},
		{"a new one is newer than the cover, after a restart", []step{redBeside, all(restart, beside("blue"), func(l *coverLibrary, _ *media.Item) { l.date(l.path(dir+"/cover.jpg"), time.Now().Add(time.Minute)) })}, []string{"red", "blue"}},
	} {
		for i := range 4 {
			watched, remote := i%2 == 1, i/2 == 1
			t.Run(fmt.Sprintf("%s/watched=%v,remote=%v", tc.name, watched, remote), func(t *testing.T) {
				l := newCoverLibrary(t)
				if remote {
					l.moveAway()
				}
				var album *media.Item
				for i, step := range tc.steps {
					step(l, album)
					before, stored := "none", l.set
					if i > 0 {
						_, before = l.posterOf(album)
					}
					folder := ""
					if watched && i > 0 {
						folder = dir
					}
					l.scan(folder)
					album = l.item("album", "Blue Moves")
					if _, got := l.posterOf(album); got != tc.want[i] {
						t.Fatalf("after step %d, the cover is %s, want %s", i+1, got, tc.want[i])
					}
					// That changes the album, and clients load its cover again.
					if (l.set > stored) != (before != tc.want[i]) {
						t.Errorf("after step %d, the path was stored %d times; the cover was %s, and is %s", i+1, l.set-stored, before, tc.want[i])
					}
				}
				// Nothing is left to do.
				written := func() (at time.Time) {
					if path, _ := l.posterOf(album); path != "" {
						info, err := os.Stat(path)
						if err != nil {
							t.Fatal(err)
						}
						at = info.ModTime()
					}
					return at
				}
				before := written()
				l.scan("")
				if _, got := l.posterOf(album); got != tc.want[len(tc.want)-1] || !written().Equal(before) {
					t.Errorf("one more scan makes the cover %s, and writes it again: %v", got, !written().Equal(before))
				}
			})
		}
	}
}

// One song after the other can ask what the others have. They are only read once for that.
func TestCovers_Reads(t *testing.T) {
	const n = 30
	except := func(last, others string) func(i int) string {
		return func(i int) string {
			if i == n-1 {
				return last
			}
			return others
		}
	}
	const own, older, chosen = "", "from an older version", "chosen"
	for _, tc := range []struct {
		name  string
		was   string // the picture in the songs; the one beside them is red
		cover string // where the album's is from
		now   func(i int) string
		want  string
		times int // the songs are read for their pictures; each reads its own one
	}{
		{"another one", "red", own, except("blue", "blue"), "blue", 2},
		{"another one, and the last song has a third one", "red", own, except("green", "blue"), "blue", 2},
		{"the last song has the old one", "red", own, except("red", "blue"), "red", 2},
		{"they can't be read", "red", own, except("broken", "broken"), "red", 2},
		{"another one", "red", older, except("blue", "blue"), "blue", 2},
		{"the last song has the old one", "red", older, except("red", "blue"), "red", 2},
		{"another one", "red", chosen, except("blue", "blue"), "green", 0},
		{"instead of the one beside them", "", own, except("blue", "blue"), "blue", 2},
		{"instead of the one beside them, but not in the last song", "", own, except("", "blue"), "red", 2},
		{"instead of the one beside them", "", older, except("blue", "blue"), "blue", 3},
		{"the one beside them went first in v2.0", "blue", older, except("blue", "blue"), "red", 2},
	} {
		t.Run(tc.name+", "+tc.cover, func(t *testing.T) {
			l := newCoverLibrary(t)
			put := func(picture func(i int) string) {
				for i := range n {
					l.song(fmt.Sprintf("Elton John/Blue Moves/%02d Song %d", i+1, i+1), "Blue Moves", picture(i))
				}
			}
			put(except(tc.was, tc.was))
			if tc.was != "red" {
				l.picture("Elton John/Blue Moves/cover.jpg", "red")
			}
			l.scan("")
			album := l.item("album", "Blue Moves")
			switch tc.cover {
			case chosen:
				l.choose(album, "Elton John/Blue Moves", "green")
			case older:
				path, _ := l.posterOf(album)
				l.write(path, coloured(t, "red", 90))
				if tc.was == "blue" {
					l.date(path, insideFirst.AddDate(0, 0, -1))
				}
			}
			put(tc.now)
			count := &openedStore{coverLibrary: l}
			l.s.WithMediaStore(count)
			l.scan("")
			if _, got := l.posterOf(album); got != tc.want {
				t.Errorf("the cover is %s, want %s", got, tc.want)
			}
			// A scan opens each song for its hash and its tags, too.
			if most := (2 + tc.times) * n; count.opened > most {
				t.Errorf("%d songs were opened %d times, want %d at most", n, count.opened, most)
			}
		})
	}
}

type openedStore struct {
	*coverLibrary
	opened int
}

func (s *openedStore) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	if strings.HasSuffix(key, ".flac") {
		s.opened++
	}
	return s.coverLibrary.Open(ctx, key)
}

// Where nothing can be written, each album is tried once in a scan, and not again and again.
func TestCovers_NoSpace(t *testing.T) {
	for _, old := range []bool{false, true} {
		l := newCoverLibrary(t).moveAway()
		put := func(colour string) {
			for _, song := range []string{"01 Tonight", "02 Cage", "03 Chameleon"} {
				l.song("Elton John/Blue Moves/"+song, "Blue Moves", colour)
			}
		}
		put("red")
		want, writes := "none", 1
		if old { // it can't be marked
			l.scan("")
			path, _ := l.posterOf(l.item("album", "Blue Moves"))
			l.write(path, coloured(t, "red", 90))
			l.reprobe()
			want, l.puts = "red", 0
		}
		l.full = true
		l.scan("")
		album := l.item("album", "Blue Moves")
		if _, got := l.posterOf(album); got != want || l.puts != writes {
			t.Errorf("an old one: %v, the cover is %s, and %d writes were tried, want %s and %d", old, got, l.puts, want, writes)
		}
		l.full = false
		put("blue")
		l.scan("")
		if _, got := l.posterOf(album); got != "blue" {
			t.Errorf("an old one: %v, the cover is %s when there is space again", old, got)
		}
	}
}

// The songs of a new album are read at the same time, and aren't in the database before that.
func TestCovers_NewAlbum(t *testing.T) {
	const n = 8
	add := func(l *coverLibrary) (ctx context.Context, album *media.Item) {
		album = &media.Item{ID: uuid.New(), LibraryID: l.id, Type: "album", Title: "Blue Moves"}
		l.items[album.ID] = album
		read := *album
		return withScanState(context.Background(), &scanState{}), &read // before it has a cover
	}
	t.Run("at the same time", func(t *testing.T) {
		l := newCoverLibrary(t).moveAway()
		ctx, album := add(l)
		start := make(chan struct{})
		var songs sync.WaitGroup
		for i := range n {
			path := l.song(fmt.Sprintf("Elton John/Blue Moves/CD%d/%02d Song", i%2+1, i+1), "Blue Moves", "red")
			songs.Add(1)
			go func() {
				defer songs.Done()
				<-start
				l.s.extractAlbumArt(ctx, album, path, []string{l.root}, true)
			}()
		}
		close(start)
		songs.Wait()
		if _, got := l.posterOf(l.items[album.ID]); got != "red" || l.puts != 1 || l.set != 1 {
			t.Errorf("the cover is %s, was written %d times, and its path %d times", got, l.puts, l.set)
		}
	})
	t.Run("one song has a picture, and the others don't", func(t *testing.T) {
		l := newCoverLibrary(t).moveAway()
		ctx, album := add(l)
		l.picture("Elton John/Blue Moves/cover.jpg", "red")
		for _, song := range [][2]string{{"01 Tonight", ""}, {"02 Cage", "blue"}, {"03 Chameleon", ""}} {
			l.s.extractAlbumArt(ctx, album, l.song("Elton John/Blue Moves/"+song[0], "Blue Moves", song[1]), []string{l.root}, song[1] != "")
		}
		if _, got := l.posterOf(l.items[album.ID]); got != "red" {
			t.Errorf("the cover is %s", got)
		}
	})
	t.Run("each song has another picture", func(t *testing.T) {
		l := newCoverLibrary(t).moveAway()
		ctx, album := add(l)
		for i, colour := range []string{"red", "green", "blue"} {
			l.s.extractAlbumArt(ctx, album, l.song(fmt.Sprintf("Elton John/Blue Moves/%02d Song", i+1), "Blue Moves", colour), []string{l.root}, true)
		}
		if _, got := l.posterOf(l.items[album.ID]); got != "red" || l.puts != 1 {
			t.Errorf("the cover is %s, and was written %d times", got, l.puts)
		}
	})
}

// An album has one cover, and the folder of its second disc doesn't change that.
func TestCovers_TwoFolders(t *testing.T) {
	for _, chosen := range []string{"", "Elton John/Blue Moves/CD1", "Elton John/Blue Moves/CD2"} {
		t.Run(chosen, func(t *testing.T) {
			l := newCoverLibrary(t)
			put := func(first, second string) {
				l.picture("Elton John/Blue Moves/CD1/cover.jpg", first)
				l.picture("Elton John/Blue Moves/CD2/cover.jpg", second)
				for _, song := range []string{"CD1/01 Tonight", "CD1/02 Cage", "CD2/03 Chameleon", "CD2/04 Boogie"} {
					l.song("Elton John/Blue Moves/"+song, "Blue Moves", "")
				}
			}
			put("red", "green")
			l.scan("")
			album, want := l.item("album", "Blue Moves"), "red"
			if chosen != "" {
				l.choose(album, chosen, "blue")
				want = "blue"
			}
			at, _ := l.posterOf(album)
			for i, again := range []func(){
				func() { l.reprobe(); l.scan("") },
				func() { put("red", "green"); l.scan("") },
				func() { l.reprobe(); l.scan("Elton John/Blue Moves/CD2") },
				func() {
					put("red", "green")
					l.picture("Elton John/Blue Moves/CD2/cover.jpg", "blue")
					l.scan("Elton John/Blue Moves/CD2")
				},
			} {
				again()
				if path, got := l.posterOf(album); got != want || path != at {
					t.Fatalf("after %d, the cover is %s in %s, want %s in %s", i+1, got, path, want, at)
				}
			}
			if chosen == "" {
				want = "green"
			}
			put("green", "green")
			l.scan("")
			if _, got := l.posterOf(album); got != want {
				t.Errorf("with a new picture in both folders, the cover is %s, want %s", got, want)
			}
		})
	}
}

// The songs of an album get another folder. The cover goes along when the last one has left the old
// one, and nothing is left behind there.
func TestCovers_Moved(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		t.Run(fmt.Sprintf("chosen=%v", chosen), func(t *testing.T) {
			l := newCoverLibrary(t)
			var songs []string
			for _, song := range []string{"01 Tonight", "02 Cage", "03 Chameleon"} {
				songs = append(songs, l.song("Elton John/Blue Moves/"+song, "Blue Moves", "red"))
			}
			l.scan("")
			album, want := l.item("album", "Blue Moves"), "red"
			if chosen {
				l.choose(album, "Elton John/Blue Moves", "green")
				want = "green"
			}
			old, _ := l.posterOf(album)
			to := l.path("Elton John/1976 - Blue Moves")
			if err := os.Mkdir(to, 0o755); err != nil {
				t.Fatal(err)
			}
			for i, path := range songs {
				if err := os.Rename(path, filepath.Join(to, filepath.Base(path))); err != nil {
					t.Fatal(err)
				}
				l.scan("")
				path, got := l.posterOf(album)
				if got != want {
					t.Errorf("after %d songs, the cover is %s, want %s", i+1, got, want)
				}
				_, err := os.Stat(old)
				if left := i < len(songs)-1; (filepath.Dir(path) == to) == left || (err == nil) != left {
					t.Errorf("after %d songs, the cover lies in %s, and the old file: %v", i+1, filepath.Dir(path), err)
				}
			}
		})
	}
}

// An admin can choose a cover while the scan reads the songs.
func TestCovers_ChosenMeanwhile(t *testing.T) {
	l := newCoverLibrary(t).moveAway()
	put := func(colour string) {
		l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", colour)
		l.song("Elton John/Blue Moves/02 Cage", "Blue Moves", colour)
	}
	put("red")
	l.scan("")
	album := l.item("album", "Blue Moves")
	put("blue")
	opened := 0
	l.open = func(key string) {
		if strings.HasSuffix(key, "02 Cage.flac") {
			if opened++; opened == 1 { // for the first song: whether this one has the old picture
				l.choose(album, "Elton John/Blue Moves", "green")
			}
		}
	}
	l.scan("")
	if _, got := l.posterOf(album); got != "green" || opened == 0 {
		t.Errorf("the cover is %s, and the second song was opened %d times", got, opened)
	}
}

// The database can be gone while a cover is moved. Then the album still has the old one.
func TestCovers_MovedInVain(t *testing.T) {
	l := newCoverLibrary(t)
	path := l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "red")
	l.scan("")
	to := l.path("Elton John/1976 - Blue Moves/01 Tonight.flac")
	if err := os.Mkdir(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, to); err != nil {
		t.Fatal(err)
	}
	album := l.item("album", "Blue Moves")
	old, _ := l.posterOf(album)
	l.lost = true
	l.scan("")
	if at, got := l.posterOf(album); got != "red" || at != old {
		t.Errorf("the cover is %s in %s", got, at)
	}
	l.lost = false
	l.reprobe()
	l.scan("")
	if at, got := l.posterOf(album); got != "red" || filepath.Dir(at) != filepath.Dir(to) {
		t.Errorf("a scan later, the cover is %s in %s", got, at)
	}
}

// A tagging program can be at work during the scan. What a song had when another one asked may have
// changed when it is read.
func TestCovers_SlowTagger(t *testing.T) {
	for _, beside := range []bool{false, true} {
		t.Run(fmt.Sprintf("beside=%v", beside), func(t *testing.T) {
			l := newCoverLibrary(t)
			songs := []string{"01 Tonight", "02 Cage", "03 Chameleon", "04 Boogie"}
			old := "red"
			if beside {
				old = ""
				l.picture("Elton John/Blue Moves/cover.jpg", "red")
			}
			for _, song := range songs {
				l.song("Elton John/Blue Moves/"+song, "Blue Moves", old)
			}
			l.scan("")
			album, ctx := l.item("album", "Blue Moves"), withScanState(context.Background(), &scanState{})
			for i, song := range songs {
				l.s.extractAlbumArt(ctx, album, l.song("Elton John/Blue Moves/"+song, "Blue Moves", "blue"), []string{l.root}, true)
				want := "red"
				if i == len(songs)-1 {
					want = "blue"
				}
				if _, got := l.posterOf(album); got != want {
					t.Errorf("after %d songs, the cover is %s, want %s", i+1, got, want)
				}
			}
		})
	}
}

// An album that was made of two can have the cover of the other one. That lies with the other songs.
func TestKeepOwnCover(t *testing.T) {
	for _, own := range []string{"blue", ""} {
		l := newCoverLibrary(t)
		green := l.song("Weezer/Green/01 Photograph", "Weezer", "green")
		l.scan("")
		album := l.item("album", "Weezer")
		blue := l.song("Weezer/Blue/01 Jonas", "Weezer", own)
		l.s.keepOwnCover(context.Background(), album.ID, []media.AlbumSong{{Path: green}, {Path: blue}}, []string{l.root})
		if _, got := l.posterOf(album); got != "green" {
			t.Errorf("one of its songs is there, and the cover is %s", got)
		}
		l.s.keepOwnCover(context.Background(), album.ID, []media.AlbumSong{{Path: blue}}, []string{l.root})
		want := own
		if own == "" {
			want = "none"
		}
		if album.PosterPath != nil && *album.PosterPath == "" {
			album.PosterPath = nil
		}
		if _, got := l.posterOf(album); got != want {
			t.Errorf("the cover is %s, want %s", got, want)
		}
	}
}

// One that an admin has chosen is the album's own, wherever it lies.
func TestKeepOwnCover_Chosen(t *testing.T) {
	l := newCoverLibrary(t)
	l.song("Weezer/Green/01 Photograph", "Weezer", "green")
	l.scan("")
	album := l.item("album", "Weezer")
	l.pick(album, "Weezer/Green", "red")
	blue := l.song("Weezer/Blue/01 Jonas", "Weezer", "blue")
	l.s.keepOwnCover(context.Background(), album.ID, []media.AlbumSong{{Path: blue}}, []string{l.root})
	if path, got := l.posterOf(album); got != "red" {
		t.Errorf("the cover is %s, in %s", got, path)
	}
}

// Files that a full scan has found on the wrong album say nothing about its cover.
func TestCovers_Misfiled(t *testing.T) {
	l := newCoverLibrary(t)
	other := l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "red")
	own := l.song("Elton John/Blue Moves/02 Cage", "Blue Moves", "red")
	l.scan("")
	album := l.item("album", "Blue Moves")
	l.song("Elton John/Blue Moves/02 Cage", "Blue Moves", "blue")
	for _, misfiled := range []bool{false, true} {
		st, want := &scanState{}, "red"
		if misfiled {
			st.misfiled, want = map[string]uuid.UUID{other: uuid.Nil}, "blue"
		}
		l.s.extractAlbumArt(withScanState(context.Background(), st), album, own, []string{l.root}, true)
		if _, got := l.posterOf(album); got != want {
			t.Errorf("misfiled %v: the cover is %s, want %s", misfiled, got, want)
		}
	}
}

// On Windows and macOS, a folder with another spelling is the same one. Its cover isn't moved onto
// itself, and deleted then.
func TestCovers_MovedOntoItself(t *testing.T) {
	l := newCoverLibrary(t)
	path := l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "red")
	l.picture("Elton John/artist.jpg", "red")
	l.scan("")
	if err := os.Rename(l.path("Elton John"), l.path("ELTON JOHN")); err != nil {
		t.Fatal(err)
	}
	l.rename(path, l.path("ELTON JOHN/Blue Moves/01 Tonight.flac"))
	for _, colour := range []string{"red", "blue"} {
		l.picture("ELTON JOHN/artist.jpg", colour)
		l.reprobe()
		l.scan("")
		for _, item := range []*media.Item{l.item("album", "Blue Moves"), l.item("artist", "Elton John")} {
			want := "red"
			if item.Type == "artist" {
				want = colour
			}
			if _, got := l.posterOf(item); got != want {
				t.Errorf("the picture of the %s is %s, want %s", item.Type, got, want)
			}
		}
	}
}

func (l *coverLibrary) rename(from, to string) {
	file := l.fileByPath[from]
	delete(l.fileByPath, from)
	file.FilePath, l.fileByPath[to] = to, file
	l.rows[slices.Index(l.rows, from)] = to
}

// A link in the place of a cover can lead out of the library. What it leads to isn't copied into it.
func TestCovers_MovedLink(t *testing.T) {
	l := newCoverLibrary(t)
	secret := filepath.Join(t.TempDir(), "secret")
	l.write(secret, []byte("a secret"))
	song := l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "red")
	l.scan("")
	album := l.item("album", "Blue Moves")
	path, _ := l.posterOf(album)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, path); err != nil {
		t.Skip("no links here:", err)
	}
	to := l.path("Elton John/1976 - Blue Moves/01 Tonight.flac")
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(song, to); err != nil {
		t.Fatal(err)
	}
	l.scan("")
	if _, err := os.Stat(filepath.Join(filepath.Dir(to), filepath.Base(path))); err == nil {
		t.Error("the linked file was copied")
	}
	if got, err := os.ReadFile(secret); err != nil || string(got) != "a secret" {
		t.Errorf("the linked file is %q now: %v", got, err)
	}
}

// Two albums lie in one folder. The picture beside the songs is for the one whose songs have none.
func TestCovers_OneFolder(t *testing.T) {
	l := newCoverLibrary(t)
	l.picture("Elton John/All/cover.jpg", "red")
	l.song("Elton John/All/01 Tonight", "Blue Moves", "green")
	l.song("Elton John/All/02 Levon", "Madman", "")
	l.song("Elton John/All/03 Daniel", "Rock", "")
	check := func(when, moves, madman, rock string) {
		t.Helper()
		l.scan("")
		for title, want := range map[string]string{"Blue Moves": moves, "Madman": madman, "Rock": rock} {
			if _, got := l.posterOf(l.item("album", title)); got != want {
				t.Errorf("%s, the cover of %s is %s, want %s", when, title, got, want)
			}
		}
	}
	check("at first", "green", "red", "red")
	l.picture("Elton John/All/cover.jpg", "blue")
	check("with another one beside them", "green", "blue", "blue")
	l.song("Elton John/All/02 Levon", "Madman", "red")
	check("with one of its own", "green", "red", "blue")
	l.song("Elton John/All/01 Tonight", "Blue Moves", "blue")
	check("with another one of its own", "blue", "red", "blue")
}

// Up to v1.1.2, the cover was called poster.jpg, and all albums in the folder had the same. It isn't
// written to: it can be somebody's own.
func TestCovers_OldName(t *testing.T) {
	l := newCoverLibrary(t)
	l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "blue")
	l.scan("")
	album := l.item("album", "Blue Moves")
	path, _ := l.posterOf(album)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	old := l.path("Elton John/Blue Moves/poster.jpg")
	l.write(old, coloured(t, "red", 90))
	rel := "Elton John/Blue Moves/poster.jpg"
	album.PosterPath = &rel
	l.reprobe()
	l.scan("")
	if now, got := l.posterOf(album); got != "blue" || now != path {
		t.Errorf("the cover is %s in %s", got, now)
	}
	if data, err := os.ReadFile(old); err != nil || !bytes.Equal(data, coloured(t, "red", 90)) {
		t.Errorf("poster.jpg was changed: %v", err)
	}
}

func TestCovers_Artist(t *testing.T) {
	const song, portrait = "Elton John/Blue Moves/01 Tonight", "Elton John/artist.jpg"
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("the songs are read again %v", again), func(t *testing.T) {
			l := newCoverLibrary(t)
			l.song(song, "Blue Moves", "green")
			l.song("Elton John/Rock/01 Daniel", "Rock", "red")
			var artist *media.Item
			scan := func(when, want string, changes bool) {
				t.Helper()
				if again {
					l.reprobe()
				}
				stored := l.set
				l.scan("Elton John")
				artist = l.item("artist", "Elton John")
				if _, got := l.posterOf(artist); got != want {
					t.Errorf("%s, the picture is %s, want %s", when, got, want)
				}
				if (l.set > stored) != changes {
					t.Errorf("%s, a path was stored %d times", when, l.set-stored)
				}
				if _, got := l.posterOf(l.item("album", "Blue Moves")); got != "green" {
					t.Errorf("%s, the cover of the album is %s", when, got)
				}
			}
			scan("without one", "none", true) // those of the albums
			l.picture(portrait, "red")
			scan("with the first one", "red", true)
			scan("a second time", "red", false)
			l.picture(portrait, "blue")
			scan("with another one", "blue", true)
			if err := os.Remove(l.path(portrait)); err != nil {
				t.Fatal(err)
			}
			scan("with none", "blue", false)

			// An older version has made it.
			path, _ := l.posterOf(artist)
			l.write(path, coloured(t, "red", 90))
			l.picture(portrait, "red")
			scan("with the one from an older version", "red", false)
			l.write(path, coloured(t, "blue", 90))
			l.picture(portrait, "green")
			scan("with another one than that", "green", true)

			l.choose(artist, "Elton John", "blue")
			l.picture(portrait, "red")
			scan("after an admin has chosen one", "blue", false)
			l.choose(artist, "Elton John/Blue Moves", "red") // as in the app
			l.picture(portrait, "blue")
			scan("after an admin has chosen one in the app", "red", false)
		})
	}
}

// The first scan sees the picture with the songs, and the next one another picture with an old date.
func TestCovers_ArtistFromTheStart(t *testing.T) {
	l := newCoverLibrary(t)
	l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "")
	for _, colour := range []string{"red", "blue"} {
		l.picture("Elton John/artist.jpg", colour)
		l.scan("")
		if _, got := l.posterOf(l.item("artist", "Elton John")); got != colour {
			t.Errorf("the picture is %s, want %s", got, colour)
		}
	}
}

// The albums of an artist can lie in two folders. One of them has the picture.
func TestCovers_TwoArtistFolders(t *testing.T) {
	l := newCoverLibrary(t)
	put := func(first, second string) {
		l.picture("Elton John/artist.jpg", first)
		l.picture("John, Elton/artist.jpg", second)
		l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "")
		l.song("John, Elton/Rock/01 Daniel", "Rock", "")
	}
	for i, tc := range [][3]string{{"red", "blue", "red"}, {"red", "blue", "red"}, {"red", "green", "red"}, {"blue", "green", "blue"}} {
		put(tc[0], tc[1])
		l.scan("")
		if _, got := l.posterOf(l.item("artist", "Elton John")); got != tc[2] {
			t.Errorf("after scan %d, the picture is %s, want %s", i+1, got, tc[2])
		}
	}
}

// The picture of an artist is only loaded into the folder above the albums. In the library's own
// folder, it could be anybody's.
func TestCovers_NoArtistFolder(t *testing.T) {
	l := newCoverLibrary(t)
	l.song("Blue Moves/01 Tonight", "Blue Moves", "green")
	l.picture("artist.jpg", "red")
	l.scan("")
	if _, got := l.posterOf(l.item("artist", "Elton John")); got != "none" {
		t.Errorf("the picture is %s", got)
	}
}

func TestNoteArt(t *testing.T) {
	at := time.Date(2026, time.May, 9, 12, 0, 0, 0, time.UTC)
	type file struct {
		path string
		size int64
		at   time.Time
	}
	sum := func(files ...file) uint64 {
		seen := map[artFolder]folderArt{}
		for _, f := range files {
			noteArt(seen, f.path, f.size, f.at)
		}
		if len(seen) != 1 {
			t.Fatalf("%d folders", len(seen))
		}
		return seen[artFolder{dir: filepath.Dir(files[0].path)}].sum
	}
	cover, folder := file{"Blue Moves/cover.jpg", 10, at}, file{"Blue Moves/folder.jpg", 10, at}
	if sum(cover, folder) != sum(folder, cover) {
		t.Error("the order matters")
	}
	for name, other := range map[string][]file{
		"another size": {{cover.path, 11, at}}, "another date": {{cover.path, 10, at.Add(-time.Second)}}, "another name": {folder}, "one more": {cover, folder},
	} {
		if sum(cover) == sum(other...) {
			t.Errorf("%s isn't seen", name)
		}
	}
	seen := map[artFolder]folderArt{}
	noteArt(seen, "Elton John/Artist.JPG", 10, at)
	noteArt(seen, "Elton John/cover.jpg", 10, at.Add(time.Hour))
	noteArt(seen, "Elton John/folder.jpg", 10, at)
	if got := seen[artFolder{"Elton John", true}]; len(seen) != 2 || got.newest != at {
		t.Errorf("the artist's: %+v of %d", got, len(seen))
	}
	if got := seen[artFolder{"Elton John", false}]; got.newest != at.Add(time.Hour) {
		t.Errorf("the album's: %+v", got)
	}
}
