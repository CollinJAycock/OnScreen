//go:build integration

// Files that go missing and come back, against a real Postgres, through the
// production adapters, media service and scanner:
//
//   - a file that a full scan doesn't find is gone from the library, but not
//     forgotten: when it is back, so is its item, with the watch progress and
//     what an admin has changed, in every type of library;
//   - it is deleted by a later full scan of its own library, once the grace
//     period is over;
//   - one that comes back under another name, in another library, or after
//     something else has taken its place, isn't lost either.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_MissingFile
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/scanner"
)

type missingFixture struct {
	*sizeFixture
	user uuid.UUID
	away string // a folder outside the library
	// tagged is how often tagSongs has written songs.
	tagged int
}

func newMissingFixture(t *testing.T, libraryType string) *missingFixture {
	t.Helper()
	f := &missingFixture{sizeFixture: newSizeFixture(t, libraryType), away: t.TempDir()}
	f.sc.WithPhotoStore(photoScanStore{q: f.q})
	user, err := f.q.CreateUser(context.Background(), gen.CreateUserParams{Username: "u-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatal(err)
	}
	f.user = user.ID
	return f
}

// newScanner is another scanner for the library, as after a restart.
func (f *missingFixture) newScanner(agent scanner.MetadataAgent, conc scanner.ConcurrencyProvider) *scanner.Scanner {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &mediaAdapter{q: f.q}
	return scanner.New(media.NewService(a, a, logger), agent, conc, logger).WithPhotoStore(photoScanStore{q: f.q})
}

// write puts a file into the library that differs from all others.
func (f *missingFixture) write(name string) string {
	f.t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	base := filepath.Base(path)
	switch filepath.Ext(path) {
	case ".jpg":
		writeOld(f.t, path, append(photoTestJPEG(f.t, 8, 8), base...))
	case ".cbz":
		writeOld(f.t, path, comic(f.t, len(base)))
	case ".flac":
		artist := filepath.Base(filepath.Dir(filepath.Dir(path)))
		writeVorbisFLAC(f.t, path, "TITLE="+base, "ARTIST="+artist, "ALBUM="+filepath.Base(filepath.Dir(path)), "TRACKNUMBER=1")
	default:
		writeOld(f.t, path, []byte(base))
	}
	return path
}

// move renames a file as it is, with its date.
func (f *missingFixture) move(from, to string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(from, to); err != nil {
		f.t.Fatal(err)
	}
}

// noCoverLookups creates audiobooks (author, title, author, title, ...) that
// have a picture already, so that a scan doesn't look for one online.
func (f *missingFixture) noCoverLookups(books ...string) {
	f.t.Helper()
	for _, name := range []string{"a.jpg", "b.jpg"} { // a picture that isn't there is looked for again
		writeOld(f.t, filepath.Join(f.root, name), photoTestJPEG(f.t, 8, 8))
	}
	for i := 0; i < len(books); i += 2 {
		var id uuid.UUID
		f.one(&id, `INSERT INTO media_items (library_id, type, title, sort_title, poster_path) VALUES ($1, 'book_author', $2, $2, 'a.jpg') RETURNING id`, f.lib.ID, books[i])
		f.exec(`INSERT INTO media_items (library_id, type, title, sort_title, original_title, parent_id, poster_path) VALUES ($1, 'audiobook', $2, $2, $3, $4, 'b.jpg')`, f.lib.ID, books[i+1], books[i], id)
	}
}

// takeAway moves a file out of the library and returns what brings it back.
func (f *missingFixture) takeAway(path string) (back func()) {
	f.t.Helper()
	to := filepath.Join(f.away, uuid.NewString())
	f.move(path, to)
	return func() { f.t.Helper(); f.move(to, path) }
}

// use has the user half-way through the item, and an admin edit it.
func (f *missingFixture) use(item uuid.UUID) {
	f.t.Helper()
	f.exec(`
		INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, occurred_at)
		VALUES ($1, $2, 'stop', 1800000, 3600000, NOW())`, f.user, item)
	f.exec(`UPDATE media_items SET summary = 'edited', locked_fields = ARRAY(SELECT DISTINCT unnest(locked_fields || '{summary}'::text[])) WHERE id = $1`, item)
}

func (f *missingFixture) wantUsed(when string, item uuid.UUID) {
	f.t.Helper()
	var progress, edited int
	f.one(&progress, `SELECT count(*) FROM user_watch_state WHERE user_id = $1 AND media_id = $2 AND position_ms > 0`, f.user, item)
	f.one(&edited, `SELECT count(*) FROM media_items WHERE id = $1 AND summary = 'edited' AND deleted_at IS NULL`, item)
	if progress != 1 || edited != 1 {
		f.t.Errorf("%s: progress %d, edited %d on the file's item; want both", when, progress, edited)
	}
}

// listed returns the live items of a library that have a file, or had one.
func (f *missingFixture) listed(library uuid.UUID) []string {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT mi.title || ' [' || COALESCE((SELECT string_agg(regexp_replace(mf.file_path, '^.*[/\\]', ''), ', ' ORDER BY mf.file_path)
		       FROM media_files mf WHERE mf.media_item_id = mi.id AND mf.status = 'active'), '') || ']'
		FROM media_items mi
		WHERE mi.library_id = $1 AND mi.deleted_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM media_items c WHERE c.parent_id = mi.id AND c.deleted_at IS NULL)
		ORDER BY 1`, library)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *missingFixture) wantListed(when string, library uuid.UUID, want ...string) {
	f.t.Helper()
	if got := f.listed(library); !slices.Equal(got, want) {
		f.t.Errorf("%s: the library has\n  %q, want\n  %q", when, got, want)
	}
}

func (f *missingFixture) known(path string) bool {
	f.t.Helper()
	var n int
	f.one(&n, `SELECT count(*) FROM media_files WHERE file_path = $1`, path)
	return n == 1
}

func (f *missingFixture) scanAs(lib gen.Library, roots ...string) {
	f.t.Helper()
	if _, err := f.sc.ScanLibrary(context.Background(), lib.ID, lib.Type, roots); err != nil {
		f.t.Fatal(err)
	}
}

func (f *missingFixture) library(name string, root string) gen.Library {
	f.t.Helper()
	lib, err := f.q.CreateLibrary(context.Background(), gen.CreateLibraryParams{Name: name, Type: f.lib.Type, ScanPaths: []string{root},
		Agent: "tmdb", Language: "en", ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour})
	if err != nil {
		f.t.Fatal(err)
	}
	return lib
}

func TestIntegration_MissingFile_ComesBack(t *testing.T) {
	for _, tc := range []struct{ library, file, other string }{
		{"movie", "Film (2020)/Film (2020).mkv", "Other (2021).mkv"},
		{"show", "Show/Season 01/Show - S01E01.mkv", "Other/Season 01/Other - S01E01.mkv"},
		{"anime", "Show/Season 01/Show - S01E01.mkv", "Other/Season 01/Other - S01E01.mkv"},
		{"music", "Artist/Album/01 Track.flac", "Other/Album/01 Track 1.flac"},
		{"music", "Artist/Artist - Video.mp4", "Other/Other - Video.mp4"},
		{"audiobook", "Author/Book/Book.m4b", "Other/Other Book/Other Book.m4b"},
		{"audiobook", "Author/Book/01.mp3", "Other/Other Book/01 .mp3"},
		{"podcast", "Cast/2024-05-01 Episode.mp3", "Other/2024-05-02 Episode.mp3"},
		{"home_video", "2024-05-01 Birthday.mp4", "2024-05-02 Beach.mp4"},
		{"book", "Comic 01.cbz", "Another Comic 02.cbz"},
		{"photo", "2024/IMG_1.jpg", "2024/IMG_02.jpg"},
		{"dvr", "News - 2026-12-26 2000 [abcd1234].mp4", "Quiz - 2026-12-26 2000 [abcd1235].mp4"},
	} {
		for _, touched := range []bool{false, true} {
			name := tc.library + " " + filepath.Ext(tc.file)
			if touched {
				name += ", with another date"
			}
			t.Run(name, func(t *testing.T) {
				f := newMissingFixture(t, tc.library)
				if tc.library == "audiobook" {
					f.noCoverLookups("Author", "Book", "Other", "Other Book")
				}
				path := f.write(tc.file)
				f.write(tc.other)
				f.scan()
				f.scan()
				before, all := f.row(path), f.listed(f.lib.ID)
				f.use(before.MediaItemID)

				back := f.takeAway(path)
				f.scan()
				if got := f.listed(f.lib.ID); len(got) != 1 {
					t.Errorf("while the file is away the library has %q, want one item", got)
				}
				back()
				if touched {
					if err := os.Chtimes(path, time.Now(), time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				f.scan()
				after := f.row(path)
				if after.ID != before.ID || after.MediaItemID != before.MediaItemID || after.Status != "active" {
					t.Errorf("the file has row %v on item %v (%s), want %v on %v", after.ID, after.MediaItemID, after.Status, before.ID, before.MediaItemID)
				}
				f.wantUsed("after the file is back", after.MediaItemID)
				f.wantListed("after the file is back", f.lib.ID, all...)
				f.scan()
				f.wantListed("after another scan", f.lib.ID, all...)
			})
		}
	}
}

func TestIntegration_MissingFile_IsDeletedAfterTheGracePeriod(t *testing.T) {
	f := newMissingFixture(t, "movie")
	gone, late := f.write("Gone (2020).mkv"), f.write("Late (2020).mkv")
	f.write("Other (2021).mkv")
	f.write("Another (2021).mkv")
	f.scan()
	item := f.row(late).MediaItemID
	f.use(item)
	f.takeAway(gone)
	back := f.takeAway(late)
	f.scan()
	f.scan()
	if !f.known(gone) || !f.known(late) {
		t.Fatal("deleted within the grace period")
	}

	// The grace period is over. No scan has looked for the files since, and one
	// of another library doesn't count.
	f.exec(`UPDATE media_files SET missing_since = missing_since - INTERVAL '31 days' WHERE status = 'missing'`)
	other := f.library("Other", t.TempDir())
	writeOld(t, filepath.Join(other.ScanPaths[0], "X (2020).mkv"), []byte("x"))
	f.scanAs(other, other.ScanPaths...)
	if !f.known(gone) || !f.known(late) {
		t.Error("deleted by the scan of another library")
	}
	back()
	f.scan()
	if f.known(gone) {
		t.Error("still known after the grace period")
	}
	if got := f.row(late).MediaItemID; got != item {
		t.Error("the file that is back has a new item")
	}
	f.wantUsed("the file that is back", item)
	f.wantListed("at the end", f.lib.ID, "Another [Another (2021).mkv]", "Late [Late (2020).mkv]", "Other [Other (2021).mkv]")
}

// A scan that finds less than half of the known files thinks that a drive isn't
// there. It hides nothing then, and mustn't delete anything either.
func TestIntegration_MissingFile_StaysKnownWhenMostFilesAreAway(t *testing.T) {
	f := newMissingFixture(t, "movie")
	first := f.write("First (2020).mkv")
	var rest []string
	for i := range 5 {
		rest = append(rest, f.write(fmt.Sprintf("Film %c (2020).mkv", 'A'+i)))
	}
	f.scan()
	f.takeAway(first)
	f.scan()
	f.exec(`UPDATE media_files SET missing_since = missing_since - INTERVAL '31 days' WHERE status = 'missing'`)
	for _, path := range rest[1:] {
		f.takeAway(path)
	}
	f.scan()
	if !f.known(first) {
		t.Error("deleted by a scan that found one file of six")
	}
	if got := f.listed(f.lib.ID); len(got) != 5 {
		t.Errorf("the library has %q, want the five films", got)
	}
}

func TestIntegration_MissingFile_ComesBackElsewhere(t *testing.T) {
	setup := func(t *testing.T, name string) (f *missingFixture, path string, before gen.MediaFile) {
		f = newMissingFixture(t, "movie")
		path = f.write(name)
		f.write("Other (2021).mkv")
		f.scan()
		before = f.row(path)
		f.use(before.MediaItemID)
		return f, path, before
	}
	t.Run("under another name", func(t *testing.T) {
		f, path, before := setup(t, "Film (2020).mkv")
		f.takeAway(path)()
		moved := filepath.Join(f.root, "Film (2020)", "Film (2020) [1080p].mkv")
		f.move(path, filepath.Join(f.away, "x"))
		f.scan()
		f.move(filepath.Join(f.away, "x"), moved)
		f.scan()
		if after := f.row(moved); after.ID != before.ID || after.MediaItemID != before.MediaItemID {
			t.Errorf("the file has row %v on item %v, want %v on %v", after.ID, after.MediaItemID, before.ID, before.MediaItemID)
		}
		f.wantUsed("after the move", before.MediaItemID)
		f.wantListed("after the move", f.lib.ID, "Film [Film (2020) [1080p].mkv]", "Other [Other (2021).mkv]")
	})
	t.Run("under another name, with another title in the metadata", func(t *testing.T) {
		f, path, before := setup(t, "Film (2020).mkv")
		f.exec(`UPDATE media_items SET title = 'The Movie of the Film', year = 2019 WHERE id = $1`, before.MediaItemID)
		away, moved := filepath.Join(f.away, "x"), filepath.Join(f.root, "Film (2020)", "Film (2020) [1080p].mkv")
		f.move(path, away)
		f.scan()
		f.move(away, moved)
		f.scan()
		if after := f.row(moved); after.ID != before.ID || after.MediaItemID != before.MediaItemID {
			t.Errorf("the file has row %v on item %v, want %v on %v", after.ID, after.MediaItemID, before.ID, before.MediaItemID)
		}
		f.wantUsed("after the move", before.MediaItemID)
		f.wantListed("after the move", f.lib.ID, "Other [Other (2021).mkv]", "The Movie of the Film [Film (2020) [1080p].mkv]")
	})
	t.Run("renamed without a scan in between", func(t *testing.T) {
		f, path, before := setup(t, "Film (2020).mkv")
		moved := filepath.Join(f.root, "Film (2020)", "Film (2020) [1080p].mkv")
		f.move(path, moved)
		f.scan()
		if after := f.row(moved); after.MediaItemID != before.MediaItemID {
			t.Errorf("the file is on item %v, want %v", after.MediaItemID, before.MediaItemID)
		}
		f.wantUsed("after the move", before.MediaItemID)
		f.wantListed("after the move", f.lib.ID, "Film [Film (2020) [1080p].mkv]", "Other [Other (2021).mkv]")
	})
	t.Run("with its title corrected", func(t *testing.T) {
		f, path, _ := setup(t, "Flim (2002).mkv")
		away := filepath.Join(f.away, "x")
		f.move(path, away)
		f.scan()
		f.move(away, filepath.Join(f.root, "Film (2020).mkv"))
		f.scan()
		f.wantListed("after the rename", f.lib.ID, "Film [Film (2020).mkv]", "Other [Other (2021).mkv]")
	})
	t.Run("in another library", func(t *testing.T) {
		f, path, before := setup(t, "Film (2020).mkv")
		other := f.library("Kids", t.TempDir())
		moved := filepath.Join(other.ScanPaths[0], "Film (2020).mkv")
		f.move(path, moved)
		f.scan()
		for range 2 {
			f.scanAs(other, other.ScanPaths...)
			f.scan()
		}
		f.wantListed("the old library", f.lib.ID, "Other [Other (2021).mkv]")
		f.wantListed("the new library", other.ID, "Film [Film (2020).mkv]")
		if f.row(moved).ID == before.ID {
			t.Error("the file took its row along to the other library")
		}
	})
	t.Run("its folder in another library now", func(t *testing.T) {
		f, path, _ := setup(t, "kids/Film (2020).mkv")
		kids := filepath.Join(f.root, "kids")
		f.write("adults/Third (2020).mkv")
		f.scan()
		f.scanAs(f.lib, filepath.Join(f.root, "adults"))
		if f.known(path) {
			t.Error("a file outside the library's folders is still known")
		}
		other := f.library("Kids", kids)
		for range 2 {
			f.scanAs(other, kids)
			f.scanAs(f.lib, filepath.Join(f.root, "adults"))
		}
		f.wantListed("the old library", f.lib.ID, "Third [Third (2020).mkv]")
		f.wantListed("the new library", other.ID, "Film [Film (2020).mkv]")
	})
}

// Something else can have taken the item's place while its file was away. The
// file is one more version of that then, and not hidden for good. (Another copy
// of a film or episode doesn't take the place: see
// TestIntegration_ReplacedFile_KeepsItsEntry.)
func TestIntegration_MissingFile_PlaceTakenMeanwhile(t *testing.T) {
	for _, tc := range []struct{ library, file, other, second, want string }{
		{"movie", "Film (2020).mkv", "Other (2021).mkv", "Film (2020) 720p.mkv", "Film [Film (2020) 720p.mkv, Film (2020).mkv]"},
		{"show", "Show/Season 01/Show - S01E01.mkv", "Show/Season 01/Show - S01E02.mkv", "Show/Season 01/Show - S01E01 720p.mkv",
			"Episode 1 [Show - S01E01 720p.mkv, Show - S01E01.mkv]"},
		{"show", "Show/Season 01/Show - S01E01.mkv", "Other/Season 01/Other - S01E02.mkv", "Show/Season 01/Show - S01E01 720p.mkv",
			"Episode 1 [Show - S01E01 720p.mkv, Show - S01E01.mkv]"},
		{"home_video", "2024-05-01 Birthday.mp4", "2024-05-02 Beach.mp4", "copy/2024-05-01 Birthday.mp4", "Birthday [2024-05-01 Birthday.mp4, 2024-05-01 Birthday.mp4]"},
	} {
		for _, touched := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s beside %s, with another date %v", tc.library, filepath.Base(tc.other), touched), func(t *testing.T) {
				f := newMissingFixture(t, tc.library)
				path := f.write(tc.file)
				f.write(tc.other)
				f.scan()
				back := f.takeAway(path)
				f.scan()
				writeOld(t, filepath.Join(f.root, filepath.FromSlash(tc.second)), []byte("another copy"))
				f.scan()
				back()
				if touched {
					if err := os.Chtimes(path, time.Now(), time.Now()); err != nil {
						t.Fatal(err)
					}
				}
				f.scan()
				if got := f.listed(f.lib.ID); len(got) != 2 || !slices.Contains(got, tc.want) {
					t.Errorf("the library has %q, want %q and one more", got, tc.want)
				}
			})
		}
	}
	t.Run("movie, by one that has its title in the metadata", func(t *testing.T) {
		f := newMissingFixture(t, "movie")
		path, taker := f.write("Film (2020).mkv"), f.write("Flim (2021).mkv")
		f.write("Other (2021).mkv")
		f.scan()
		back := f.takeAway(path)
		f.scan()
		f.exec(`UPDATE media_items SET title = 'Film', sort_title = 'Film', year = 2020 WHERE id = $1`, f.row(taker).MediaItemID)
		back()
		f.scan()
		f.wantListed("with the file back", f.lib.ID, "Film [Film (2020).mkv, Flim (2021).mkv]", "Other [Other (2021).mkv]")
	})
	t.Run("dvr", func(t *testing.T) {
		f := newDVRLibraryFixture(t)
		r1, quiz := f.record("News", "", 0, 0, evening(0)), f.record("Quiz", "", 0, 0, evening(0))
		f.finish(r1)
		f.finish(quiz)
		settle(t, r1, quiz)
		f.scan()
		if err := os.Rename(r1.path, r1.path+".away"); err != nil {
			t.Fatal(err)
		}
		f.scan()
		f.wantTitles("while the file is away", "", "Quiz")
		r2 := f.record("News", "", 0, 0, evening(1))
		f.finish(r2)
		settle(t, r2)
		if err := os.Rename(r1.path+".away", r1.path); err != nil {
			t.Fatal(err)
		}
		f.scan()
		f.wantOwnItems("after one scan", r1, r2, quiz)
		f.wantTitles("after one scan", "", "News", "News · 2026-12-26", "Quiz")
	})
}

// One of two versions is away: the film stays, with the other.
func TestIntegration_MissingFile_OneOfTwoVersions(t *testing.T) {
	f := newMissingFixture(t, "movie")
	path := f.write("Film (2020) 1080p.mkv")
	f.write("Film (2020) 720p.mkv")
	f.write("Other (2021).mkv")
	f.scan()
	item := f.row(path).MediaItemID
	f.use(item)
	back := f.takeAway(path)
	f.scan()
	f.wantUsed("while one version is away", item)
	f.wantListed("while one version is away", f.lib.ID, "Film [Film (2020) 720p.mkv]", "Other [Other (2021).mkv]")
	svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, nil)
	if files, err := svc.GetFiles(context.Background(), item); err != nil || len(files) != 1 {
		t.Errorf("the film offers %d versions (%v), want 1", len(files), err)
	}
	back()
	f.scan()
	f.wantUsed("with both versions", item)
	f.wantListed("with both versions", f.lib.ID, "Film [Film (2020) 1080p.mkv, Film (2020) 720p.mkv]", "Other [Other (2021).mkv]")
}
