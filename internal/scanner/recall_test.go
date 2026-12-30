package scanner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/metadata"
)

func TestFileTitle(t *testing.T) {
	for _, tc := range []struct {
		itemType, path, title string
		year                  int
	}{
		{"movie", "/films/Film (2020) [1080p].mkv", "Film", 2020},
		{"movie", "/films/Film (2020)/Film.2020.2160p.WEB-DL.mkv", "Film", 2020},
		{"movie", "/films/Film (2020)/movie.mkv", "", 0},
		{"movie", "/films/Film.mkv", "", 0},
		{"show", "/tv/Show/Season 01/Show - S01E02.mkv", "Show", 0},
		{"show", "/tv/[Group] Mushishi-01 [BD].mkv", "Mushishi", 0},
		{"show", "/tv/Show/Season 01/extra.mkv", "", 0},
		{"book", "/books/Comic 01.cbz", "Comic 01", 0},
		{"book", "/books/Batman/01.cbz", "Batman 01", 0},
		{"book", "/books/Book.epub", "", 0},
		{"home_video", "/home/2024-05-01 Beach.mkv", "Beach", 0},
		{"episode", "/tv/Show/Season 01/Show - S01E02.mkv", "", 0},
	} {
		title, year := fileTitle(tc.itemType, tc.path, []string{"/books", "/home"})
		if got := year; title != tc.title || (got == nil) != (tc.year == 0) || got != nil && *got != tc.year {
			t.Errorf("%s %s: %q, %v; want %q, %d", tc.itemType, tc.path, title, got, tc.title, tc.year)
		}
	}
}

// artMedia records whose picture paths were cleared.
type artMedia struct {
	*mockMediaService
	cleared map[uuid.UUID][2]bool // poster, fanart
	err     error
}

func (m *artMedia) ClearItemArtPaths(_ context.Context, id uuid.UUID, poster, fanart bool) error {
	if m.err == nil {
		m.cleared[id] = [2]bool{poster, fanart}
	}
	return m.err
}

// forgetful is a metadata agent that is told to look things up again.
type forgetful struct{ forgot []uuid.UUID }

func (*forgetful) Enrich(context.Context, *media.Item, *media.File) error { return nil }
func (f *forgetful) Forget(_ context.Context, item *media.Item)           { f.forgot = append(f.forgot, item.ID) }

func TestReplaceLostArt(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(second, "Film"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "Film", "poster.jpg"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	str := func(s string) *string { return &s }
	there, gone, empty := str("Film/poster.jpg"), str("Film/gone.jpg"), str("")
	for _, tc := range []struct {
		name           string
		poster, fanart *string
		cleared        [2]bool
	}{
		{"both there", there, there, [2]bool{}},
		{"none", nil, nil, [2]bool{}},
		{"an empty path", empty, empty, [2]bool{}},
		{"the poster is gone", gone, there, [2]bool{true, false}},
		{"the backdrop is gone", there, gone, [2]bool{false, true}},
		{"both are gone", gone, gone, [2]bool{true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, agent := &artMedia{mockMediaService: newMockMediaService(), cleared: map[uuid.UUID][2]bool{}}, &forgetful{}
			s := New(svc, agent, nil, slog.Default())
			item := &media.Item{ID: uuid.New(), PosterPath: tc.poster, FanartPath: tc.fanart}
			s.replaceLostArt(context.Background(), item, "", "", []string{first, second})
			if svc.cleared[item.ID] != tc.cleared {
				t.Errorf("cleared %v, want %v", svc.cleared[item.ID], tc.cleared)
			}
			any := tc.cleared[0] || tc.cleared[1]
			if (item.PosterPath != tc.poster) != tc.cleared[0] || (item.FanartPath != tc.fanart) != tc.cleared[1] {
				t.Errorf("the item has %v and %v, want what the database has", item.PosterPath, item.FanartPath)
			}
			if (len(agent.forgot) == 1) != any {
				t.Errorf("told the agent %d times", len(agent.forgot))
			}

			svc.err = errors.New("connection lost")
			item = &media.Item{ID: uuid.New(), PosterPath: tc.poster, FanartPath: tc.fanart}
			s.replaceLostArt(context.Background(), item, "", "", []string{first, second})
			if item.PosterPath != tc.poster || item.FanartPath != tc.fanart {
				t.Error("the item has other paths than the database")
			}
		})
	}
}

// countingMusicAgent counts the lookups of albums as well.
type countingMusicAgent struct{ mockMusicAgent }

func (a *countingMusicAgent) SearchAlbums(ctx context.Context, _, _ string) ([]metadata.AlbumResult, error) {
	_, err := a.SearchArtist(ctx, "")
	return nil, err
}

// An album or artist is looked up once while the server runs, and once more when
// it has lost its picture.
func TestEnrichMusic_AgainWhenThePictureIsGone(t *testing.T) {
	str := func(s string) *string { return &s }
	agent, updater := &countingMusicAgent{}, newMockUpdater()
	e := newTestEnricher(&mockAgent{}, updater, nil)
	e.SetMusicAgentFn(func() metadata.MusicAgent { return agent })
	artist := media.Item{ID: uuid.New(), Type: "artist", Title: "Artist"}
	album := media.Item{ID: uuid.New(), Type: "album", Title: "Album", ParentID: &artist.ID, Summary: str("s"), PosterPath: str("album.jpg")}
	track := media.Item{ID: uuid.New(), Type: "track", Title: "Track", ParentID: &album.ID}
	updater.items[artist.ID], updater.items[album.ID] = &artist, &album
	enrich := func(when string, want int) {
		t.Helper()
		if err := e.Enrich(context.Background(), &track, &media.File{FilePath: "/music/Artist/Album/1.flac"}); err != nil {
			t.Fatal(err)
		}
		if got := agent.calls(); got != want {
			t.Errorf("%s: %d lookups, want %d", when, got, want)
		}
	}
	enrich("the first track", 1)
	enrich("the next track", 1)
	e.Forget(context.Background(), &artist)
	enrich("the artist's picture is gone", 2)
	album.PosterPath = nil
	enrich("the album's picture is gone", 3)
	enrich("the next track", 3)
}

// An item is looked up with its own file, the items above it without: then a
// missing file of the same name says which one it was.
func TestProcessFile_LooksItemsUpWithTheirFile(t *testing.T) {
	prev := externalArtHTTPClient
	externalArtHTTPClient = &http.Client{Transport: &missArtTransport{hits: map[string]int{}}}
	t.Cleanup(func() { externalArtHTTPClient = prev })
	for _, tc := range []struct{ library, file, itemType string }{
		{"movie", "Film (2020)/Film (2020).mkv", "movie"},
		{"home_video", "2024-05-01 Birthday.mp4", "home_video"},
		{"book", "Comic 01.cbz", "book"},
		{"music", "Artist/Album/01 Track.mp3", "track"},
		{"music", "Artist/Artist - Video.mp4", "music_video"},
		{"audiobook", "Author/Book.m4b", "audiobook"},
		{"audiobook", "Author/Book/01.mp3", "audiobook_chapter"},
		{"podcast", "Cast/2024-05-01 Episode.mp3", "podcast_episode"},
		{"show", "Show/Season 01/Show - S01E01.mkv", ""}, // its number says which one it is
	} {
		t.Run(tc.library+" "+filepath.Ext(tc.file), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, filepath.FromSlash(tc.file))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("not a real one"), 0o644); err != nil {
				t.Fatal(err)
			}
			svc := newMockMediaService()
			s := New(svc, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if _, _, _, err := s.processFile(context.Background(), uuid.New(), tc.library, path, []string{root}); err != nil {
				t.Fatal(err)
			}
			with := 0
			for _, p := range append(svc.flatCalls, svc.hierarchyCalls...) {
				if want := p.Type == tc.itemType; want != (p.FilePath == path) || !want && p.FilePath != "" {
					t.Errorf("the %s is looked up with the file %q", p.Type, p.FilePath)
				} else if want {
					with++
				}
			}
			if want := tc.itemType != ""; (with == 1) != want {
				t.Errorf("%d items are looked up with the file: %+v", with, append(svc.flatCalls, svc.hierarchyCalls...))
			}
		})
	}
}

// hangingStore can't say whether there is a file at one path.
type hangingStore struct {
	mediastore.Local
	hangs string
}

func (s hangingStore) Stat(ctx context.Context, key string) (mediastore.FileInfo, error) {
	if key == s.hangs {
		return mediastore.FileInfo{}, errors.New("input/output error")
	}
	return s.Local.Stat(ctx, key)
}

// A folder scan looks at the other versions of what it has touched. One that is
// gone, or lies outside the library's folders, isn't offered any more.
func TestMarkReplacedFiles(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	ref := func(dir, name string, there bool) media.FileRef {
		path := filepath.Join(dir, name)
		if there {
			if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return media.FileRef{ID: uuid.New(), MediaItemID: uuid.New(), FilePath: path}
	}
	fresh, there := ref(root, "new.mkv", true), ref(root, "there.mkv", true)
	gone, elsewhere := ref(root, "gone.mkv", false), ref(outside, "elsewhere.mkv", true)
	seen := ref(root, "seen, but gone by now.mkv", false) // the next scan will notice
	unknown := ref(root, "on a drive that hangs.mkv", false)
	svc := newMockMediaService()
	svc.versions = []media.FileRef{fresh, there, gone, elsewhere, seen, unknown}
	s := New(svc, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).WithMediaStore(hangingStore{hangs: unknown.FilePath})
	s.markReplacedFiles(context.Background(), []string{fresh.FilePath, seen.FilePath}, []uuid.UUID{uuid.New()}, []string{root})
	if !slices.Equal(svc.missingFiles, []uuid.UUID{gone.ID, elsewhere.ID}) {
		t.Errorf("marked %v missing, want %v (gone) and %v (elsewhere)", svc.missingFiles, gone.ID, elsewhere.ID)
	}
}
