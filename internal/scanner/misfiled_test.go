package scanner

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// onShow is a file on a show of the library, and the episode it is on.
type onShow struct {
	path    string
	episode int
}

func showWith(title string, files ...onShow) media.ShowFiles {
	show := media.ShowFiles{ID: uuid.New(), Title: title}
	episodes := map[int]uuid.UUID{}
	for _, f := range files {
		if _, ok := episodes[f.episode]; !ok {
			episodes[f.episode] = uuid.New()
		}
		show.FilePaths = append(show.FilePaths, f.path)
		show.EpisodeIDs = append(show.EpisodeIDs, episodes[f.episode])
	}
	return show
}

func TestMisfiledEpisodes(t *testing.T) {
	original := "Shingeki no Kyojin"
	withOriginal := func(show media.ShowFiles) media.ShowFiles { show.OriginalTitle = &original; return show }
	for _, tc := range []struct {
		name  string
		shows []media.ShowFiles
		want  []string // the files that belong to another show
		along []string // those that take their episode along
	}{
		{"one show", []media.ShowFiles{showWith("Show", onShow{"/tv/Show/Show - S01E01.mkv", 1}, onShow{"/tv/Show/show.s01e01.720p.mkv", 1}, onShow{"/tv/Show/Show US - S01E02.mkv", 2})}, nil, nil},
		{"two shows with one episode", []media.ShowFiles{showWith("Show A", onShow{"/tv/incoming/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E01.mkv", 1})},
			[]string{"/tv/incoming/Show B - S01E01.mkv"}, nil},
		{"all other files of that show, and of a third one", []media.ShowFiles{showWith("Show A", onShow{"/tv/incoming/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E01.mkv", 1},
			onShow{"/tv/incoming/Show B - S01E02.mkv", 2}, onShow{"/tv/incoming/Show B - S01E02 1080p.mkv", 2}, onShow{"/tv/incoming/Show C - S01E03.mkv", 3})},
			[]string{"/tv/incoming/Show B - S01E01.mkv", "/tv/incoming/Show B - S01E02.mkv", "/tv/incoming/Show B - S01E02 1080p.mkv", "/tv/incoming/Show C - S01E03.mkv"},
			[]string{"/tv/incoming/Show B - S01E02.mkv", "/tv/incoming/Show B - S01E02 1080p.mkv", "/tv/incoming/Show C - S01E03.mkv"}},
		{"an episode of two other shows", []media.ShowFiles{showWith("Show A", onShow{"/tv/incoming/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E01.mkv", 1}, onShow{"/tv/incoming/Show C - S01E01.mkv", 1},
			onShow{"/tv/incoming/Show C - S01E02.mkv", 2}, onShow{"/tv/incoming/Show B - S01E02.mkv", 2}, onShow{"/tv/incoming/Show C - S01E02 1080p.mkv", 2})},
			[]string{"/tv/incoming/Show B - S01E01.mkv", "/tv/incoming/Show C - S01E01.mkv", "/tv/incoming/Show C - S01E02.mkv", "/tv/incoming/Show B - S01E02.mkv", "/tv/incoming/Show C - S01E02 1080p.mkv"},
			[]string{"/tv/incoming/Show C - S01E02.mkv", "/tv/incoming/Show C - S01E02 1080p.mkv"}},
		{"the show has the name of the second file", []media.ShowFiles{showWith("Show B", onShow{"/tv/incoming/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E01.mkv", 1})},
			[]string{"/tv/incoming/Show A - S01E01.mkv"}, nil},
		{"the show has another title in the metadata", []media.ShowFiles{showWith("Renamed", onShow{"/tv/incoming/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E01.mkv", 1})},
			[]string{"/tv/incoming/Show B - S01E01.mkv"}, nil},
		{"the names are the title and the original title", []media.ShowFiles{withOriginal(showWith("Attack on Titan", onShow{"/tv/incoming/Attack on Titan - S01E01.mkv", 1}, onShow{"/tv/incoming/Shingeki no Kyojin - S01E01.mkv", 1}))}, nil, nil},
		{"the first file is called something else than the show, the others aren't", []media.ShowFiles{showWith("Show A", onShow{"/tv/incoming/Show B - S01E01.mkv", 1}, onShow{"/tv/Show A/Season 1/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show A - S01E02.mkv", 2})},
			[]string{"/tv/incoming/Show B - S01E01.mkv"}, nil},

		{"another name, and no episode under both", []media.ShowFiles{showWith("Attack on Titan", onShow{"/tv/mixed/Attack on Titan - 01.mkv", 1}, onShow{"/tv/mixed/SnK - 02.mkv", 2})}, nil, nil},
		{"the same, and a show with that name", []media.ShowFiles{showWith("Show A", onShow{"/tv/incoming/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E02.mkv", 2}), showWith("Show B", onShow{"/tv/Show B/Show B - S02E01.mkv", 1})},
			[]string{"/tv/incoming/Show B - S01E02.mkv"}, []string{"/tv/incoming/Show B - S01E02.mkv"}},
		{"another name in the show's folder", []media.ShowFiles{showWith("Attack on Titan", onShow{"/tv/Attack on Titan/Attack on Titan - 01.mkv", 1}, onShow{"/tv/Attack on Titan/SnK - 01.mkv", 1})}, nil, nil},
		{"a spin-off in the show's folder", []media.ShowFiles{showWith("Naruto", onShow{"/tv/Naruto/Naruto - 01.mkv", 1}, onShow{"/tv/Naruto/Naruto Shippuden - 01.mkv", 1}, onShow{"/tv/Naruto/NRT - 02.mkv", 2})},
			[]string{"/tv/Naruto/Naruto Shippuden - 01.mkv"}, nil},
		{"a longer name in the show's folder, and no episode under both", []media.ShowFiles{showWith("Naruto", onShow{"/tv/Naruto/Naruto - 01.mkv", 1}, onShow{"/tv/Naruto/Naruto Shippuden - 02.mkv", 2})}, nil, nil},
		{"another version", []media.ShowFiles{showWith("One Piece", onShow{"/tv/One Piece/One Piece - 001.mkv", 1}, onShow{"/tv/One Piece/One Piece (Dub) - 001.mkv", 1})}, nil, nil},

		{"in the folder of a season", []media.ShowFiles{showWith("Clannad", onShow{"/tv/x/Season 2/Clannad S02E01.mkv", 1}, onShow{"/tv/x/Season 2/After Story - 01.mkv", 1})}, nil, nil},
		{"a copy beside the folders of the seasons", []media.ShowFiles{showWith("Show A", onShow{"/tv/Show A/Season 1/Show A S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E01.mkv", 1})},
			[]string{"/tv/incoming/Show B - S01E01.mkv"}, nil},
		{"only one folder is for anything", []media.ShowFiles{showWith("Show A", onShow{"/tv/incoming/Show A - S01E01.mkv", 1}, onShow{"/tv/incoming/Show B - S01E01.mkv", 1}, onShow{"/tv/other/Something - S01E05.mkv", 5})},
			[]string{"/tv/incoming/Show B - S01E01.mkv"}, nil},
		{"names without a letter", []media.ShowFiles{showWith("!!!", onShow{"/tv/incoming/!!! - S01E01.mkv", 1}, onShow{"/tv/incoming/$$$ - S01E01.mkv", 1}), showWith("???", onShow{"/tv/x/??? - S01E01.mkv", 1})}, nil, nil},
		{"a name without a letter", []media.ShowFiles{showWith("Show", onShow{"/tv/incoming/Show - S01E01.mkv", 1}, onShow{"/tv/incoming/$$$ - S01E01.mkv", 1})}, nil, nil},
		{"a second longer name in the show's folder", []media.ShowFiles{showWith("Naruto", onShow{"/tv/Naruto/Naruto - 01.mkv", 1}, onShow{"/tv/Naruto/Naruto Shippuden - 01.mkv", 1}, onShow{"/tv/Naruto/Naruto the Lost Story - 05.mkv", 5})},
			[]string{"/tv/Naruto/Naruto Shippuden - 01.mkv"}, nil},
		{"files that don't look like an episode", []media.ShowFiles{showWith("Show", onShow{"/tv/incoming/a.mkv", 1}, onShow{"/tv/incoming/b.mkv", 1})}, nil, nil},
		{"none", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := misfiledEpisodes(tc.shows)
			slices.Sort(tc.want)
			if paths := slices.Sorted(maps.Keys(got)); !slices.Equal(paths, tc.want) {
				t.Errorf("got %q, want %q", paths, tc.want)
			}
			for _, show := range tc.shows {
				for i, path := range show.FilePaths {
					id, moves := got[path], slices.Contains(tc.along, path)
					if moves && id != show.EpisodeIDs[i] || !moves && id != uuid.Nil {
						t.Errorf("%s takes %v along, want its episode: %v", path, id, moves)
					}
				}
			}
		})
	}
}

func TestMisfiledVersions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		itemType string
		index    *int
		files    []string
		hashes   []string
		want     []string
	}{
		{"episode with a neighbour", "episode", ip(1), []string{"/tv/Show S01E01.mkv", "/tv/Show S01E03.mkv", "/tv/Show S01E01 1080p.mkv"}, nil, []string{"/tv/Show S01E03.mkv"}},
		{"episode whose neighbour is older", "episode", ip(1), []string{"/tv/Show S01E03.mkv", "/tv/Show S01E01.mkv"}, nil, []string{"/tv/Show S01E03.mkv"}},
		{"episode with a wrong number", "episode", ip(5), []string{"/tv/Show S01E01.mkv", "/tv/Show S01E01 1080p.mkv"}, nil, nil},
		{"episode without a number", "episode", nil, []string{"/tv/Show S01E01.mkv", "/tv/Show S01E02.mkv"}, nil, nil},
		{"episode with a file that says nothing", "episode", ip(1), []string{"/tv/Show S01E01.mkv", "/tv/extra.mkv"}, nil, nil},

		{"home videos of two years", "home_video", nil, []string{"/v/2023-12-24 Christmas.mp4", "/v/2024-12-24 Christmas.mp4", "/v/x/2023-12-24 Christmas.mkv"}, nil, []string{"/v/2024-12-24 Christmas.mp4"}},
		{"home videos in two folders", "home_video", nil, []string{"/v/a/Day 1.mp4", "/v/b/Day 1.mp4"}, []string{"1", "2"}, []string{"/v/b/Day 1.mp4"}},
		{"the same home video in two folders", "home_video", nil, []string{"/v/a/Day 1.mp4", "/v/b/Day 1.mp4"}, []string{"1", "1"}, nil},
		{"home videos that couldn't be read", "home_video", nil, []string{"/v/a/Day 1.mp4", "/v/b/Day 1.mp4"}, []string{"", ""}, []string{"/v/b/Day 1.mp4"}},

		{"chapters", "audiobook_chapter", nil, []string{"/b/01 Book.mp3", "/b/02 Book.mp3", "/b/01 - Book.m4a"}, nil, []string{"/b/02 Book.mp3"}},
		{"chapters without a number", "audiobook_chapter", nil, []string{"/b/Prologue.mp3", "/b/The End.mp3"}, nil, []string{"/b/The End.mp3"}},
		{"chapters, one without a number", "audiobook_chapter", nil, []string{"/b/01 Book.mp3", "/b/The End.mp3"}, nil, []string{"/b/The End.mp3"}},

		{"comics", "book", nil, []string{"/v/Batman/01.cbz", "/v/Superman/01.cbz", "/v/Batman/01.cbr"}, nil, []string{"/v/Superman/01.cbz"}},
		{"comics, spelled another way", "book", nil, []string{"/v/Batman #1.cbz", "/v/x/Batman 1.cbz"}, nil, nil},
		{"books", "book", nil, []string{"/v/a/01.epub", "/v/b/01.epub", "/v/c/01.cbz"}, nil, nil},
		{"films", "movie", nil, []string{"/v/Film (2020).mkv", "/v/Another (2021).mkv"}, nil, nil},
	} {
		if tc.hashes == nil {
			for i := range tc.files {
				tc.hashes = append(tc.hashes, fmt.Sprint(i))
			}
		}
		got := misfiledVersions(media.ItemFiles{Type: tc.itemType, Index: tc.index, FilePaths: tc.files, FileHashes: tc.hashes}, []string{"/v"})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFindMisfiled(t *testing.T) {
	mixed := media.ItemFiles{Type: "home_video", FilePaths: []string{"/v/a/Day 1.mp4", "/v/b/Day 1.mp4"}, FileHashes: []string{"1", "2"}}
	misnumbered := media.ItemFiles{Type: "episode", Index: ip(1), FilePaths: []string{"/v/Show A S01E01.mkv", "/v/Show B S01E02.mkv", "/v/Show A S01E03.mkv"}}
	show := showWith("Show A", onShow{"/v/x/Show A S01E01.mkv", 1}, onShow{"/v/x/Show B S01E01.mkv", 1}, onShow{"/v/x/Show B S01E02.mkv", 2})
	for _, tc := range []struct {
		library string
		want    int
	}{{"show", 5}, {"anime", 5}, {"cartoons", 5}, {"home_video", 3}, {"audiobook", 3}, {"book", 3}, {"manga", 3}, {"movie", 0}, {"music", 0}, {"dvr", 0}} {
		svc := newMockMediaService()
		svc.severalFiles, svc.showFiles = []media.ItemFiles{mixed, misnumbered}, []media.ShowFiles{show}
		got := newTestScanner(svc).findMisfiled(context.Background(), uuid.New(), tc.library, []string{"/v"})
		if len(got) != tc.want {
			t.Errorf("%s: %d files, want %d", tc.library, len(got), tc.want)
		}
		if tc.want == 5 && got["/v/x/Show B S01E02.mkv"] != show.EpisodeIDs[2] {
			t.Errorf("%s: the episode that is only the other show's doesn't go with its file", tc.library)
		}
		svc.mixedErr, svc.severalFiles, svc.showFiles = errors.New("connection lost"), nil, nil
		if got := newTestScanner(svc).findMisfiled(context.Background(), uuid.New(), tc.library, nil); len(got) != 0 {
			t.Errorf("%s: %d files when the database is away", tc.library, len(got))
		}
	}
}

func TestHomeVideoNames(t *testing.T) {
	for _, tc := range []struct {
		path, key string
		titles    []string
	}{
		{"/v/2024-12-24 Christmas.mp4", "2024-12-24 christmas", []string{"Christmas", "Christmas · 2024-12-24"}},
		{"/v/x/20241224 - Christmas.MP4", "2024-12-24 christmas", []string{"Christmas", "Christmas · 2024-12-24"}},
		{"/v/2024-05-01.mp4", "2024-05-01 ", []string{"Home Video", "Home Video · 2024-05-01"}},
		{"/v/Day 1.mp4", "day 1", []string{"Day 1"}},
		{"/v/Trip/Day_1.mp4", "trip/day_1", []string{"Day 1", "Day 1 · Trip"}},
		{"/v/Trip/2024/Day 1.mp4", "trip/2024/day 1", []string{"Day 1", "Day 1 · 2024", "Day 1 · Trip"}},
		{"/w/Day 1.mp4", "day 1", []string{"Day 1"}},
		{"/elsewhere/Day 1.mp4", "/elsewhere/day 1", []string{"Day 1", "Day 1 · elsewhere"}},
		{"/v/12345678.mp4", "12345678", []string{"Home Video"}}, // no date
		{"/v/21010203.mp4", "21010203", []string{"Home Video"}}, // nor this
	} {
		path, roots := filepath.FromSlash(tc.path), []string{filepath.FromSlash("/v"), filepath.FromSlash("/w")}
		if got := homeVideoKey(path, roots); got != tc.key {
			t.Errorf("%s is known as %q, want %q", tc.path, got, tc.key)
		}
		if got := homeVideoTitles(path, roots); !slices.Equal(got, tc.titles) {
			t.Errorf("%s is called %q, want %q", tc.path, got, tc.titles)
		}
	}
}

func TestBookTitle(t *testing.T) {
	for path, want := range map[string]string{
		"/c/Batman/01.cbz":                 "Batman 01",
		"/c/Batman/Annual 2011.cbz":        "Batman Annual 2011",
		"/c/Batman/01 (of 04).cbr":         "Batman 01 (of 04)",
		"/c/One_Piece/Vol 02/Ch.012.cbz":   "One Piece Vol 02 Ch 012",
		"/c/One Piece/v01c005.cbz":         "One Piece v01c005",
		"/c/ワンピース/第01巻.cbz":                "ワンピース 第01巻",
		"/c/Berserk/Prologue.cbz":          "Berserk Prologue",
		"/c/DC/Watchmen.cbz":               "Watchmen",
		"/c/DC/Batman 01.cbz":              "Batman 01",
		"/c/Batman/01 - The Beginning.cbz": "01 - The Beginning",
		"/c/01.cbz":                        "01",
		"/c/2000/01.cbz":                   "2000 01",
		"/c/Batman/$.cbz":                  "$",
	} {
		if got := bookTitle(filepath.FromSlash(path), []string{filepath.FromSlash("/c")}); got != want {
			t.Errorf("%s is called %q, want %q", path, got, want)
		}
	}
	if got := bookTitle(filepath.FromSlash("/01.cbz"), nil); got != "01" {
		t.Errorf("without a folder: %q", got)
	}
}

// An EPUB has its title inside. Without one, it is called like its file, as before.
func TestProcessBook_NumberedFile(t *testing.T) {
	root := t.TempDir()
	for name, want := range map[string]string{"Batman/01.cbz": "Batman 01", "Batman/01.epub": "01"} {
		svc, path := newMockMediaService(), filepath.Join(root, filepath.FromSlash(name))
		touchFile(t, path)
		if _, err := newTestScanner(svc).processBook(context.Background(), uuid.New(), path, []string{root}, nil); err != nil {
			t.Fatal(err)
		}
		if got := svc.flatCalls[0].Title; got != want {
			t.Errorf("%s is called %q, want %q", name, got, want)
		}
	}
}

// itemWith is an item in the library with these files.
func (m *mockMediaService) itemWith(itemType, title string, paths ...string) *media.Item {
	it := &media.Item{ID: uuid.New(), Type: itemType, Title: title}
	m.items[it.ID] = it
	if m.filesByItem == nil {
		m.filesByItem = map[uuid.UUID][]media.File{}
	}
	for _, path := range paths {
		m.filesByItem[it.ID] = append(m.filesByItem[it.ID], media.File{ID: uuid.New(), MediaItemID: it.ID, FilePath: path, Status: "active"})
	}
	return it
}

func misfiledScan(misfiled map[string]uuid.UUID) context.Context {
	return withScanState(context.Background(), &scanState{misfiled: misfiled})
}

// quietCovers keeps cover lookups offline.
func quietCovers(t *testing.T) {
	prev := externalArtHTTPClient
	externalArtHTTPClient = &http.Client{Transport: refusingTransport{}}
	t.Cleanup(func() { externalArtHTTPClient = prev })
}

// A comic that is called "01" gets its folder's name in front.
func TestNameNumberedBook(t *testing.T) {
	batman, superman := filepath.FromSlash("/c/Batman/01.cbz"), filepath.FromSlash("/c/Superman/01.cbz")
	for _, tc := range []struct {
		name  string
		setUp func(svc *mockMediaService) *media.Item
		path  string
		ctx   context.Context
		want  string
		again bool
	}{
		{"alone", func(svc *mockMediaService) *media.Item { return svc.itemWith("book", "01", batman) }, batman, context.Background(), "Batman 01", false},
		{"in two formats", func(svc *mockMediaService) *media.Item {
			return svc.itemWith("book", "01", batman, filepath.FromSlash("/c/Batman/01.cbr"))
		}, batman, context.Background(), "Batman 01", false},
		{"with another title", func(svc *mockMediaService) *media.Item { return svc.itemWith("book", "Year One", batman) }, batman, context.Background(), "Year One", false},
		{"with that title from an admin", func(svc *mockMediaService) *media.Item {
			it := svc.itemWith("book", "01", batman)
			it.LockedFields = []string{"title"}
			return it
		}, batman, context.Background(), "01", false},
		{"mixed with another one, in a folder scan", func(svc *mockMediaService) *media.Item { return svc.itemWith("book", "01", batman, superman) }, superman, context.Background(), "01", false},
		{"mixed with another one, in a full scan", func(svc *mockMediaService) *media.Item { return svc.itemWith("book", "01", batman, superman) }, batman, misfiledScan(map[string]uuid.UUID{superman: uuid.Nil}), "Batman 01", false},
		{"with another one that is missing", func(svc *mockMediaService) *media.Item {
			it := svc.itemWith("book", "01", batman, superman)
			svc.filesByItem[it.ID][1].Status = "missing"
			return it
		}, batman, context.Background(), "Batman 01", false},
		{"another one has that title", func(svc *mockMediaService) *media.Item {
			svc.takenTitles = []string{"Batman 01"}
			return svc.itemWith("book", "01", batman)
		}, batman, context.Background(), "01", true},
		{"a book", func(svc *mockMediaService) *media.Item { return svc.itemWith("book", "01", "/c/Batman/01.epub") }, filepath.FromSlash("/c/Batman/01.epub"), context.Background(), "01", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newMockMediaService()
			item := tc.setUp(svc)
			again := newTestScanner(svc).nameNumberedBook(tc.ctx, item, tc.path, []string{filepath.FromSlash("/c")})
			if item.Title != tc.want || again != tc.again {
				t.Errorf("called %q, to be read again: %v; want %q, %v", item.Title, again, tc.want, tc.again)
			}
		})
	}
}

// A home video or a photo is called like its file when that is renamed.
func TestFollowRename(t *testing.T) {
	for _, tc := range []struct {
		name, library, title, from, to string
		locked                         bool
		taken                          []string
		want, sort                     string
	}{
		{"home video", "home_video", "MVI 1", "/v/MVI_1.mp4", "/v/The Beach.mp4", false, nil, "The Beach", "beach"},
		{"home video with its date in the title", "home_video", "Christmas · 2023-12-24", "/v/2023-12-24 Christmas.mp4", "/v/2024-12-24 Christmas.mp4", false, []string{"Christmas"}, "Christmas · 2024-12-24", "christmas · 2024-12-24"},
		{"every title is taken", "home_video", "MVI 1", "/v/MVI_1.mp4", "/v/x/Beach.mp4", false, []string{"Beach", "Beach · x"}, "MVI 1", ""},
		{"edited", "home_video", "Our girl", "/v/MVI_1.mp4", "/v/Beach.mp4", false, nil, "Our girl", ""},
		{"edited to be the same", "home_video", "MVI 1", "/v/MVI_1.mp4", "/v/Beach.mp4", true, nil, "MVI 1", ""},
		{"moved to another folder", "home_video", "Beach", "/v/Beach.mp4", "/v/x/Beach.mp4", false, []string{"Beach"}, "Beach", ""},
		{"photo", "photo", "IMG 1", "/v/IMG_1.jpg", "/v/The_Beach.jpg", false, nil, "The Beach", "The_Beach"},
		{"film", "movie", "Film", "/v/Film.mkv", "/v/Another.mkv", false, nil, "Film", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newMockMediaService()
			svc.takenTitles = tc.taken
			item := svc.itemWith("x", tc.title)
			if tc.locked {
				item.LockedFields = []string{"title"}
			}
			newTestScanner(svc).followRename(context.Background(), tc.library, item, filepath.FromSlash(tc.from), filepath.FromSlash(tc.to), []string{filepath.FromSlash("/v")})
			if item.Title != tc.want || item.SortTitle != tc.sort {
				t.Errorf("called %q, sorted as %q; want %q, %q", item.Title, item.SortTitle, tc.want, tc.sort)
			}
		})
	}
}

// Many rips give each file the book's title. That is no title for a chapter.
func TestProcessAudiobook_ChapterCalledLikeTheBook(t *testing.T) {
	quietCovers(t)
	for _, tc := range []struct {
		name, title, album string
		files              []string // beside the chapter "01 Prologue.flac"
		former             string   // the title of the chapter that the file is on
		want               string
	}{
		{"one of several", "Book", "", []string{"02 The Road.flac"}, "", "01 Prologue"},
		{"like the tag for the book", "Book (Unabridged)", "Book (Unabridged)", []string{"02 The Road.flac"}, "", "01 Prologue"},
		{"on a chapter with that title", "Book", "", []string{"02 The Road.flac"}, "Book", "Book"},
		{"on a chapter with another title", "Book", "", []string{"02 The Road.flac"}, "Edited", "01 Prologue"},
		{"the only file", "Book", "", []string{"cover.jpg"}, "", "Book"},
		{"a title of its own", "The Beginning", "", []string{"02 The Road.flac"}, "", "The Beginning"},
		{"no title", "", "", nil, "", "01 Prologue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, svc := t.TempDir(), newMockMediaService()
			path := filepath.Join(root, "Author", "Book", "01 Prologue.flac")
			writeTaggedFLAC(t, path, "TITLE="+tc.title, "ALBUM="+tc.album)
			for _, name := range tc.files {
				touchFile(t, filepath.Join(filepath.Dir(path), name))
			}
			var former *uuid.UUID
			if tc.former != "" {
				former = &svc.itemWith("audiobook_chapter", tc.former, path).ID
			}
			if _, err := newTestScanner(svc).processAudiobook(context.Background(), uuid.New(), path, []string{root}, former, nil); err != nil {
				t.Fatal(err)
			}
			got := svc.hierarchyCalls[len(svc.hierarchyCalls)-1]
			if got.Title != tc.want || got.Number == nil || *got.Number != 1 || got.FormerItem != former {
				t.Errorf("looked up %q, number %v, on %v; want %q, 1, %v", got.Title, got.Number, got.FormerItem, tc.want, former)
			}
		})
	}
}

// A chapter that came before the others gets its file's name then.
func TestNameUnchangedChapter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		title  string
		beside string // another file
		change func(svc *mockMediaService, item *media.Item, other string)
		want   string
	}{
		{"one of several", "Book", "02.flac", nil, "01"},
		{"alone", "Book", "cover.jpg", nil, "Book"},
		{"with a title of its own", "The Beginning", "02.flac", nil, "The Beginning"},
		{"with that title from an admin", "Book", "02.flac", func(_ *mockMediaService, item *media.Item, _ string) { item.LockedFields = []string{"title"} }, "Book"},
		{"without a book", "Book", "02.flac", func(_ *mockMediaService, item *media.Item, _ string) { item.ParentID = nil }, "Book"},
		{"with other files on it, in a folder scan", "Book", "02.flac", func(svc *mockMediaService, item *media.Item, other string) {
			svc.filesByItem[item.ID] = append(svc.filesByItem[item.ID], media.File{FilePath: other, Status: "active"})
		}, "Book"},
		{"no chapter", "Book", "02.flac", func(_ *mockMediaService, item *media.Item, _ string) { item.Type = "audiobook" }, "Book"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, svc := t.TempDir(), newMockMediaService()
			path, other := filepath.Join(dir, "01.flac"), filepath.Join(dir, tc.beside)
			touchFile(t, path)
			touchFile(t, other)
			book := svc.itemWith("audiobook", "Book")
			item := svc.itemWith("audiobook_chapter", tc.title, path)
			item.ParentID = &book.ID
			if tc.change != nil {
				tc.change(svc, item, other)
			}
			newTestScanner(svc).nameUnchangedChapter(context.Background(), item, path)
			if item.Title != tc.want {
				t.Errorf("called %q, want %q", item.Title, tc.want)
			}
		})
	}
}

// An unchanged file that is on the wrong item is read again, once in the life of
// this process.
func TestProcessFile_MisfiledIsReadOnce(t *testing.T) {
	root, svc := t.TempDir(), newMockMediaService()
	path, row := missingFile(t, svc, root, "2024-12-24 Christmas.mp4", "home_video")
	row.Status = "active"
	s := newTestScanner(svc)
	scan := func(ctx context.Context) int {
		t.Helper()
		svc.fileByPath[path], svc.flatCalls = row, nil
		if _, _, _, err := s.processFile(ctx, uuid.New(), "home_video", path, []string{root}); err != nil {
			t.Fatal(err)
		}
		return len(svc.flatCalls)
	}
	if n := scan(context.Background()); n != 0 {
		t.Fatal("an unchanged file was read again")
	}
	misfiled := misfiledScan(map[string]uuid.UUID{path: uuid.Nil})
	if n := scan(misfiled); n != 1 {
		t.Fatalf("filed %d times, want once", n)
	}
	if p := svc.flatCalls[0]; p.FormerItem != nil || p.FileKey != "2024-12-24 christmas" || p.FileHash == nil || !slices.Equal(p.OtherTitles, []string{"Christmas · 2024-12-24"}) {
		t.Errorf("looked up as %+v; want it by its file, and not on the item it was on", p)
	}
	if n := scan(misfiled); n != 0 {
		t.Error("read a second time")
	}
}

// The names of comics and chapters are put right as the scan comes past, whether or
// not their files have changed.
func TestProcessFile_PutsNamesRight(t *testing.T) {
	quietCovers(t)
	for _, tc := range []struct {
		library, file, beside, itemType, title, want string
	}{
		{"book", "Batman/01.cbz", "Batman/02.cbz", "book", "01", "Batman 01"},
		{"manga", "One Piece/v01.cbz", "One Piece/v02.cbz", "book", "v01", "One Piece v01"},
		{"audiobook", "Author/Book/01.flac", "Author/Book/02.flac", "audiobook_chapter", "Book", "01"},
	} {
		for _, changed := range []bool{false, true} {
			if changed && tc.library == "audiobook" {
				continue // by the scan after that one
			}
			t.Run(fmt.Sprintf("%s, changed %v", tc.library, changed), func(t *testing.T) {
				root, svc := t.TempDir(), newMockMediaService()
				for _, name := range []string{tc.file, tc.beside} {
					if err := os.MkdirAll(filepath.Dir(filepath.Join(root, filepath.FromSlash(name))), 0o755); err != nil {
						t.Fatal(err)
					}
					touchFile(t, filepath.Join(root, filepath.FromSlash(name)))
				}
				path, row := missingFile(t, svc, root, filepath.FromSlash(tc.file), tc.itemType)
				row.Status = "active"
				item := svc.items[row.MediaItemID]
				item.Title, item.ParentID = tc.title, &svc.itemWith("audiobook", "Book").ID
				svc.filesByItem[item.ID] = []media.File{*row}
				if changed {
					if err := os.WriteFile(path, []byte("changed since"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if _, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), tc.library, path, []string{root}); err != nil {
					t.Fatal(err)
				}
				if item.Title != tc.want {
					t.Errorf("called %q, want %q", item.Title, tc.want)
				}
			})
		}
	}
}

// keepsItems finds the item that a known file is on, as the service does.
type keepsItems struct{ *mockMediaService }

func (m keepsItems) FindOrCreateItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	if p.FormerItem != nil {
		return m.GetItem(ctx, *p.FormerItem)
	}
	return m.mockMediaService.FindOrCreateItem(ctx, p)
}

func TestProcessFile_RenamedVideoIsCalledLikeItsFile(t *testing.T) {
	root, svc := t.TempDir(), newMockMediaService()
	path, row := missingFile(t, svc, root, "Beach.mp4", "home_video")
	delete(svc.fileByPath, path)
	item := svc.items[row.MediaItemID]
	item.Title = "MVI 1"
	row.FilePath, svc.missingByHash = filepath.Join(root, "MVI_1.mp4"), map[string]*media.File{*row.FileHash: row}
	s := New(keepsItems{svc}, nil, nil, slog.Default())
	if _, _, _, err := s.processFile(context.Background(), uuid.New(), "home_video", path, []string{root}); err != nil {
		t.Fatal(err)
	}
	if item.Title != "Beach" {
		t.Errorf("called %q, want Beach", item.Title)
	}
}

// Only a full scan looks for files that share an item with something else.
func TestScan_LooksForMisfiledFiles(t *testing.T) {
	for _, full := range []bool{true, false} {
		root, svc := t.TempDir(), newMockMediaService()
		path, row := missingFile(t, svc, root, "2024-12-24 Christmas.mp4", "home_video")
		row.Status = "active"
		svc.severalFiles = []media.ItemFiles{{ID: row.MediaItemID, Type: "home_video", FilePaths: []string{filepath.Join(root, "2023-12-24 Christmas.mp4"), path}, FileHashes: []string{"a", "b"}}}
		s, err := New(svc, nil, stubConc{}, slog.New(slog.DiscardHandler)), error(nil)
		if full {
			_, err = s.ScanLibrary(context.Background(), uuid.New(), "home_video", []string{root})
		} else {
			_, err = s.ScanDirectory(context.Background(), uuid.New(), "home_video", root, []string{root})
		}
		if err != nil {
			t.Fatal(err)
		}
		if filed := len(svc.flatCalls) == 1; filed != full {
			t.Errorf("full scan %v: filed anew = %v", full, filed)
		}
	}
}

func jpegOf(t *testing.T, c color.Color, quality int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 60, 90))
	draw.Draw(img, img.Bounds(), image.NewUniform(c), image.Point{}, draw.Src)
	img.Set(30, 45, color.White)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSamePicture(t *testing.T) {
	red, small := jpegOf(t, color.RGBA{200, 0, 0, 255}, 90), new(bytes.Buffer)
	if err := jpeg.Encode(small, image.NewRGBA(image.Rect(0, 0, 6, 9)), nil); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		a, b []byte
		want bool
	}{
		{"one picture", red, red, true},
		{"saved another way", red, jpegOf(t, color.RGBA{200, 0, 0, 255}, 40), true},
		{"another picture", red, jpegOf(t, color.RGBA{0, 0, 200, 255}, 90), false},
		{"another size", jpegOf(t, color.Black, 90), small.Bytes(), false},
		{"another size, the other way round", small.Bytes(), jpegOf(t, color.Black, 90), false},
		{"no picture", nil, nil, false},
		{"no picture on one side", red, nil, false},
		{"one that can't be read here", []byte("RIFF1"), []byte("RIFF1"), true},
		{"two that can't be read here", []byte("RIFF1"), []byte("RIFF2"), false},
	} {
		if got := samePicture(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: %v", tc.name, got)
		}
	}
}

// The picture of a comic or home video is made from a file. If that has left it, the
// item gets one from a file that it still has, unless somebody has chosen another
// picture.
func TestProcessFile_PictureOfTheFileThatLeft(t *testing.T) {
	black, blue, green := color.Black, color.RGBA{0, 0, 200, 255}, color.RGBA{0, 200, 0, 255}
	comic := func(t *testing.T, path string, c color.Color) {
		t.Helper()
		touchFile(t, path) // for the folder
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		zw := zip.NewWriter(f)
		w, err := zw.Create("001.jpg")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(jpegOf(t, c, 95)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
	}
	video := func(t *testing.T, path string, c color.Color) {
		t.Helper()
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			t.Skip("ffmpeg isn't installed")
		}
		touchFile(t, path)
		r, g, b, _ := c.RGBA()
		if out, err := exec.Command("ffmpeg", "-y", "-f", "lavfi", "-i", fmt.Sprintf("color=0x%02x%02x%02x:size=64x64:duration=1", r>>8, g>>8, b>>8), path).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
	}
	for _, tc := range []struct {
		name, library, itemType string
		make                    func(*testing.T, string, color.Color)
		own, other, missing     string // files; the picture is the first one's folder's
		picture                 color.Color
		want                    color.Color
	}{
		{"comic", "book", "book", comic, "Superman/01.cbz", "Batman/01.cbz", "", black, blue},
		{"comic with its own picture", "book", "book", comic, "Superman/01.cbz", "Batman/01.cbz", "", blue, blue},
		{"comic with a chosen picture", "book", "book", comic, "Superman/01.cbz", "Batman/01.cbz", "", green, green},
		{"home video", "home_video", "home_video", video, "2023-12-24 Christmas.mp4", "2024-12-24 Christmas.mp4", "", black, blue},
		{"home video with a chosen picture", "home_video", "home_video", video, "2023-12-24 Christmas.mp4", "2024-12-24 Christmas.mp4", "", green, green},
		{"comic that another one will leave as well", "book", "book", comic, "Superman/01.cbz", "Batman/01.cbz", "", black, blue},
		{"home video whose first file is missing", "home_video", "home_video", video, "2023-12-24 Christmas.mp4", "2024-12-24 Christmas.mp4", "2022-12-24 Christmas.mp4", black, blue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, svc := t.TempDir(), newMockMediaService()
			own, other := filepath.Join(root, filepath.FromSlash(tc.own)), filepath.Join(root, filepath.FromSlash(tc.other))
			tc.make(t, own, blue)
			tc.make(t, other, black)
			item := svc.itemWith(tc.itemType, "Mixed", own, other)
			if tc.missing != "" {
				svc.filesByItem[item.ID] = append([]media.File{{FilePath: filepath.Join(root, tc.missing), Status: "missing"}}, svc.filesByItem[item.ID]...)
			}
			misfiled := map[string]uuid.UUID{other: uuid.Nil}
			if strings.Contains(tc.name, "another one") {
				third := filepath.Join(root, "Aquaman", "01.cbz")
				tc.make(t, third, green)
				svc.filesByItem[item.ID] = append([]media.File{{FilePath: third, Status: "active"}}, svc.filesByItem[item.ID]...)
				misfiled[third] = uuid.Nil
			}
			// The picture as the old scanner has left it, made from a video or comic
			// of that colour.
			model := filepath.Join(root, "model"+filepath.Ext(own))
			tc.make(t, model, tc.picture)
			s, made := newTestScanner(svc), &media.Item{ID: uuid.New(), Type: tc.itemType}
			svc.items[made.ID] = made
			if tc.itemType == "book" {
				s.extractBookCover(context.Background(), made, model, []string{root})
			} else {
				s.extractHomeVideoArt(context.Background(), made, model, []string{root}, nil)
			}
			rel := filepath.ToSlash(filepath.Join(filepath.Dir(filepath.FromSlash(tc.other)), item.ID.String()+"-poster.jpg"))
			if err := os.Rename(filepath.Join(root, *made.PosterPath), filepath.Join(root, filepath.FromSlash(rel))); err != nil {
				t.Fatal(err)
			}
			item.PosterPath = &rel

			fi, err := os.Stat(other)
			if err != nil {
				t.Fatal(err)
			}
			svc.fileByPath[other] = &media.File{ID: uuid.New(), MediaItemID: item.ID, FilePath: other, FileSize: fi.Size(), Status: "active", ScannedAt: time.Now().Add(time.Hour)}
			left, _, _, err := s.processFile(misfiledScan(misfiled), uuid.New(), tc.library, other, []string{root})
			if err != nil {
				t.Fatal(err)
			}
			for name, c := range map[*media.Item]color.Color{item: tc.want, left: black} {
				path, picture := s.readPoster(context.Background(), name, []string{root})
				img, err := decodeImageBytes(picture)
				if err != nil {
					t.Fatalf("%s: %v", path, err)
				}
				r, g, b, _ := img.At(1, 1).RGBA()
				wr, wg, wb, _ := c.RGBA()
				for _, d := range []int{int(r>>8) - int(wr>>8), int(g>>8) - int(wg>>8), int(b>>8) - int(wb>>8)} {
					if max(d, -d) > 12 {
						t.Errorf("%s has the colour %d %d %d, want %d %d %d", path, r>>8, g>>8, b>>8, wr>>8, wg>>8, wb>>8)
						break
					}
				}
			}
			moves := tc.itemType == "book" && tc.picture == color.Color(black) // to its file's folder
			if changed := *item.PosterPath != rel; changed != moves {
				t.Errorf("the picture has moved = %v: %s", changed, *item.PosterPath)
			}
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); moves && !os.IsNotExist(err) {
				t.Errorf("the old picture is still there (%v)", err)
			}
		})
	}
}

// A known file says which item it is on, if that is certain.
func TestProcessFile_FormerItem(t *testing.T) {
	quietCovers(t)
	for _, tc := range []struct {
		library, name string
		files         int // on the item
		want          bool
	}{
		{"home_video", "Beach.mp4", 1, true},
		{"home_video", "Beach.mp4", 2, true},
		{"music", "Artist/Album/01.flac", 1, true},
		{"music", "Artist/Album/01.flac", 2, false},
		{"audiobook", "Author/Book/01.flac", 1, true},
		{"audiobook", "Author/Book/01.flac", 2, false},
		{"show", "Show/Show S01E01.mkv", 1, false},
	} {
		t.Run(fmt.Sprintf("%s with %d files", tc.library, tc.files), func(t *testing.T) {
			root, svc := t.TempDir(), newMockMediaService()
			path := filepath.Join(root, filepath.FromSlash(tc.name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			_, row := missingFile(t, svc, root, tc.name, "x")
			row.Status = "active"
			svc.filesByItem = map[uuid.UUID][]media.File{row.MediaItemID: make([]media.File, tc.files)}
			if err := os.WriteFile(path, []byte("changed since"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), tc.library, path, []string{root}); err != nil {
				t.Fatal(err)
			}
			calls := append(svc.flatCalls, svc.hierarchyCalls...)
			got := calls[len(calls)-1].FormerItem
			if (got != nil) != tc.want || got != nil && *got != row.MediaItemID {
				t.Errorf("looked up on %v, want its item: %v", got, tc.want)
			}
		})
	}
}

// An episode takes its item along to its show, but not the picture.
func TestProcessShowHierarchy_MovingEpisode(t *testing.T) {
	for _, found := range []bool{true, false} { // the new show has the episode already
		root, svc := t.TempDir(), newMockMediaService()
		path := filepath.Join(root, "incoming", "Show B - S01E02.mkv")
		touchFile(t, path)
		moving := svc.itemWith("episode", "Of Show A", path)
		moving.Index = ip(2)
		thumb := filepath.Join(filepath.Dir(path), moving.ID.String()+".jpg")
		touchFile(t, thumb)
		svc.hierarchyFind = func(p media.CreateItemParams) *media.Item {
			if p.Type == "episode" && !found {
				return moving
			}
			return nil
		}
		if _, err := newTestScanner(svc).processShowHierarchy(misfiledScan(map[string]uuid.UUID{path: moving.ID}), uuid.New(), path, []string{root}, nil); err != nil {
			t.Fatal(err)
		}
		if got := svc.hierarchyCalls[2].FormerItem; got == nil || *got != moving.ID {
			t.Errorf("looked up on %v, want %v", got, moving.ID)
		}
		if _, err := os.Stat(thumb); os.IsNotExist(err) == found {
			t.Errorf("the picture is gone = %v, want %v", os.IsNotExist(err), !found)
		}
	}
}

// Whether a show's file lies in the folder of a season is part of the lookup.
func TestProcessShowHierarchy_FolderShared(t *testing.T) {
	for path, want := range map[string]bool{"/tv/Show/Show S01E01.mkv": true, "/tv/Show/Season 1/Show S01E01.mkv": false, "/tv/Show/Specials/Show S00E01.mkv": false} {
		svc := newMockMediaService()
		if _, err := newTestScanner(svc).processShowHierarchy(context.Background(), uuid.New(), filepath.FromSlash(path), []string{filepath.FromSlash("/tv")}, nil); err != nil {
			t.Fatal(err)
		}
		if got := svc.hierarchyCalls[0].FolderShared; got != want {
			t.Errorf("%s: shared = %v, want %v", path, got, want)
		}
	}
}

// A home video that has moved, or got an entry of its own, leaves the event it was
// in. So does the one that it was mixed with.
func TestProcessFile_VideoLeavesItsEvent(t *testing.T) {
	root := t.TempDir()
	svc := newMockMediaService()
	path, row := missingFile(t, svc, root, "Beach.mp4", "home_video")
	delete(svc.fileByPath, path)
	was := row.MediaItemID
	row.FilePath, svc.missingByHash = filepath.Join(root, "Trip", "Beach.mp4"), map[string]*media.File{*row.FileHash: row}
	svc.filesByItem = map[uuid.UUID][]media.File{was: {{FilePath: filepath.Join(root, "Another trip", "Beach.mp4")}}}
	item, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), "home_video", path, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if item.ID == was {
		t.Fatal("the stand-in should have made a new item")
	}
	if got := svc.events[item.ID]; !slices.Equal(got, []string{""}) {
		t.Errorf("the video stays in %q, want none", got)
	}
	if got := svc.events[was]; !slices.Contains(got, "Another trip") || slices.Contains(got, "Trip") {
		t.Errorf("the one it was mixed with stays in %q, want its own event", got)
	}
}
