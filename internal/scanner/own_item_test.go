package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// A file that is known by its name stays on its item when it is read again, whatever
// the item is called by now, if there is a reason for that title.
func TestProcessFile_KnownFileStays(t *testing.T) {
	quietCovers(t)
	id := 42
	locked := func(it *media.Item) { it.LockedFields = []string{"title"} }
	// The items are called what the file says, but for the one that is changed.
	type item struct{ kind, title string }
	for _, tc := range []struct {
		name, library, file string
		tags                []string
		items               []item // the file's own first, then those above it
		changed             int
		title               string
		how                 func(it *media.Item)
		stays               bool
		retitled            string
	}{
		{name: "film with the title in its name", library: "movie", file: "Film (2020).mkv", items: []item{{"movie", "Film"}}, title: "Film", stays: true},
		{name: "film with an edited title", library: "movie", file: "Film (2020).mkv", items: []item{{"movie", "Film"}}, title: "Edited", how: locked, stays: true},
		{name: "film with its title in the metadata", library: "movie", file: "Film (2020).mkv", items: []item{{"movie", "Film"}}, title: "The Film", how: func(it *media.Item) { it.TMDBID = &id }, stays: true},
		{name: "film with a title that an older scanner has made", library: "movie", file: "Film (2020).mkv", items: []item{{"movie", "Film"}}, title: "Film 1080p"},
		{name: "film on an item of another type", library: "movie", file: "Film (2020).mkv", items: []item{{"episode", "Film"}}, title: "Film"},
		{name: "film on an item of another library", library: "movie", file: "Film (2020).mkv", items: []item{{"movie", "Film"}}, title: "Film", how: func(it *media.Item) { it.LibraryID = uuid.New() }},
		{name: "comic", library: "book", file: "Batman/01.cbz", items: []item{{"book", "Batman 01"}}, title: "Edited", how: locked, stays: true},
		{name: "comic with a title that an older scanner has made", library: "book", file: "Batman/01.cbz", items: []item{{"book", "Batman 01"}}, title: "Batman_01_x"},
		{name: "manga", library: "manga", file: "SnK v01.cbz", items: []item{{"book", "SnK v01"}}, title: "Attack on Titan", how: func(it *media.Item) { it.AniListID = &id }, stays: true},
		{name: "music video", library: "music", file: "Artist/Artist - Video.mp4", items: []item{{"music_video", "Video"}, {"artist", "Artist"}}, title: "Live", how: locked, stays: true},
		{name: "music video with an older title", library: "music", file: "Artist/Artist - Video.mp4", items: []item{{"music_video", "Video"}, {"artist", "Artist"}}, title: "Artist - Video"},
		{name: "podcast episode, whatever its title", library: "podcast", file: "Cast/e1.mp3", items: []item{{"podcast_episode", "e1"}, {"podcast", "Cast"}}, title: "The first one", stays: true},
		{name: "video without a number in a show library", library: "show", file: "Making of.mkv", items: []item{{"episode", "Making of"}}, title: "Edited", how: locked, stays: true},
		{name: "episode of a show whose name now has a number", library: "show", file: "Show - S01E01.mkv", items: []item{{"episode", "Show - S01E01"}}, title: "Edited", how: locked},

		{name: "book in one file", library: "audiobook", file: "Author/x.flac", tags: []string{"TITLE=Book"}, items: []item{{"audiobook", "Book"}, {"book_author", "Author"}}, title: "Edited", how: locked, stays: true},
		{name: "book with a corrected title", library: "audiobook", file: "Author/x.flac", tags: []string{"TITLE=Book"}, items: []item{{"audiobook", "Book"}, {"book_author", "Author"}}, title: "Bokk", stays: true, retitled: "Book"},
		{name: "book of an author with an edited name", library: "audiobook", file: "Author/x.flac", tags: []string{"TITLE=Book"}, items: []item{{"audiobook", "Book"}, {"book_author", "Author"}}, changed: 1, title: "The Author", how: locked, stays: true},
		{name: "book of another author", library: "audiobook", file: "Author/x.flac", tags: []string{"TITLE=Book"}, items: []item{{"audiobook", "Book"}, {"book_author", "Author"}}, changed: 1, title: "Somebody else"},
		{name: "book without the author that its folder has", library: "audiobook", file: "Author/x.flac", tags: []string{"TITLE=Book"}, items: []item{{"audiobook", "Book"}}, title: "Book"},
		{name: "chapter", library: "audiobook", file: "Author/Book/01.flac", tags: []string{"TITLE=The Road"}, items: []item{{"audiobook_chapter", "The Road"}, {"audiobook", "Book"}, {"book_author", "Author"}}, title: "Edited", how: locked, stays: true},
		{name: "chapter with a corrected title", library: "audiobook", file: "Author/Book/01.flac", tags: []string{"TITLE=The Road"}, items: []item{{"audiobook_chapter", "The Road"}, {"audiobook", "Book"}, {"book_author", "Author"}}, title: "The Raod", stays: true, retitled: "The Road"},
		{name: "chapter of a book with an edited title", library: "audiobook", file: "Author/Book/01.flac", tags: []string{"TITLE=The Road"}, items: []item{{"audiobook_chapter", "The Road"}, {"audiobook", "Book"}, {"book_author", "Author"}}, changed: 1, title: "Edited", how: locked, stays: true},
		{name: "chapter that was merged into another book", library: "audiobook", file: "Author/Book/01.flac", tags: []string{"TITLE=The Road"}, items: []item{{"audiobook_chapter", "The Road"}, {"audiobook", "Book"}, {"book_author", "Author"}}, changed: 1, title: "Another Book"},
		{name: "chapter of a book in a series", library: "audiobook", file: "Author/Series/Book/01.flac", tags: []string{"TITLE=The Road"}, items: []item{{"audiobook_chapter", "The Road"}, {"audiobook", "Book"}, {"book_series", "Series"}, {"book_author", "Author"}}, changed: 2, title: "Edited", how: locked, stays: true},
		{name: "chapter from before there were series", library: "audiobook", file: "Author/Series/Book/01.flac", tags: []string{"TITLE=The Road"}, items: []item{{"audiobook_chapter", "The Road"}, {"audiobook", "Book"}, {"book_author", "Author"}}, title: "The Road"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, library, svc := t.TempDir(), uuid.New(), newMockMediaService()
			path := filepath.Join(root, filepath.FromSlash(tc.file))
			if tc.tags != nil {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				writeTaggedFLAC(t, path, tc.tags...)
			} else {
				touchFile(t, path)
			}
			var own, above *media.Item
			for i := len(tc.items) - 1; i >= 0; i-- {
				own = svc.itemWith(tc.items[i].kind, tc.items[i].title)
				own.LibraryID = library
				if above != nil {
					own.ParentID = &above.ID
				}
				if i == tc.changed {
					own.Title = tc.title
					if tc.how != nil {
						tc.how(own)
					}
				}
				above = own
			}
			file := media.File{ID: uuid.New(), MediaItemID: own.ID, FilePath: path, FileSize: 99, Status: "active", ScannedAt: time.Now()}
			svc.fileByPath[path], svc.filesByItem[own.ID] = &file, []media.File{file}

			item, _, _, err := newTestScanner(svc).processFile(context.Background(), library, tc.library, path, []string{root})
			if err != nil {
				t.Fatal(err)
			}
			if got := svc.fileCalls[0].MediaItemID; got != item.ID || (got == own.ID) != tc.stays {
				t.Errorf("the file stays: %v, want %v", got == own.ID, tc.stays)
			}
			if tc.stays && len(svc.flatCalls)+len(svc.hierarchyCalls) > 0 {
				t.Errorf("looked up %v and %v", svc.flatCalls, svc.hierarchyCalls)
			}
			if got := len(svc.titleCalls) > 0 && svc.titleCalls[0] == tc.retitled; got != (tc.retitled != "") || !got && len(svc.titleCalls) > 0 {
				t.Errorf("retitled %q, want %q", svc.titleCalls, tc.retitled)
			}
		})
	}
}

// Under another name, a file can be another thing: it goes by that.
func TestProcessFile_RenamedFileGoesByItsName(t *testing.T) {
	root, library, svc := t.TempDir(), uuid.New(), newMockMediaService()
	path := filepath.Join(root, "Film (2020).mkv")
	touchFile(t, path)
	item := svc.itemWith("movie", "Flim")
	item.LibraryID, item.LockedFields = library, []string{"title"}
	moved := &movedFile{svc, &media.File{ID: uuid.New(), MediaItemID: item.ID, FilePath: path, Status: "missing"}}
	if _, _, _, err := New(moved, nil, nil, newTestScanner(svc).logger).processFile(context.Background(), library, "movie", path, []string{root}); err != nil {
		t.Fatal(err)
	}
	if len(svc.flatCalls) != 1 || svc.fileCalls[0].MediaItemID == item.ID {
		t.Errorf("the renamed file wasn't looked up: %v", svc.flatCalls)
	}
}

// movedFile has one row that belongs to every new file: it was renamed.
type movedFile struct {
	*mockMediaService
	row *media.File
}

func (m *movedFile) MoveMissingFile(context.Context, uuid.UUID, string, string) (*media.File, string, error) {
	return m.row, "Flim.mkv", nil
}

// An EPUB that is replaced has its title inside, where it can have been corrected. If
// another book has that one already, the file is a version of it.
func TestProcessBook_KnownEPUB(t *testing.T) {
	path := writeMetaEPUB(t, t.TempDir(), "x.epub", "<dc:title>The Book</dc:title>")
	for _, tc := range []struct {
		name, title   string
		locked, taken bool
		want          string // "" if it is looked up
	}{
		{name: "the same title", title: "The Book", want: "The Book"},
		{name: "a corrected title", title: "Teh Book", want: "The Book"},
		{name: "an edited title", title: "Edited", locked: true, want: "Edited"},
		{name: "another book with that title", title: "Teh Book", taken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newMockMediaService()
			item := svc.itemWith("book", tc.title)
			if tc.locked {
				item.LockedFields = []string{"title"}
			}
			if tc.taken {
				svc.takenTitles = []string{"The Book"}
			}
			got, err := newTestScanner(svc).processBook(context.Background(), item.LibraryID, path, []string{filepath.Dir(path)}, &item.ID)
			if err != nil {
				t.Fatal(err)
			}
			if (got.ID == item.ID) != (tc.want != "") || tc.want != "" && got.Title != tc.want || len(svc.flatCalls) > 0 != (tc.want == "") {
				t.Errorf("on %q (its own: %v), looked up %d times; want %q", got.Title, got.ID == item.ID, len(svc.flatCalls), tc.want)
			}
		})
	}
}
