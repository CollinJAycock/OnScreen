package media

import (
	"context"
	"log/slog"
	"path"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestShowNames(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"Show A", "show.a", true},
		{"Show A", "Show B", false},
		{"The Office", "The Office US", true},
		{"The Office (US) (2005)", "Office", true},
		{"One Piece", "One Piece (Dub)", true},
		{"One Piece", "One Piece Remastered 1080p", false},
		{"Marvel's Loki", "Marvels Loki", true},
		{"Law & Order", "Law and Order", true},
		{"Law & Order", "Law and Order Special Victims Unit", false},
		{"Pokémon", "Pokemon", true},
		{"東京", "東京", true},
		{"東京", "Кино", false},
		{"1923", "1883", false}, // all that there is of the name
		{"24", "24 UK", true},
		{"The", "A", false},
		{"!!!", "???", false},
		{"", "", false},
	} {
		if SameShow(tc.a, tc.b) != tc.same || SameShow(tc.b, tc.a) != tc.same {
			t.Errorf("SameShow(%q, %q) isn't %v", tc.a, tc.b, tc.same)
		}
	}
	for _, tc := range []struct {
		name, of string
		want     bool
	}{
		{"Star Trek The Next Generation", "Star Trek", true},
		{"Naruto Shippuden", "NARUTO", true},
		{"Star Trek", "Star Trek The Next Generation", false},
		{"The Office US", "The Office", false},
		{"Stargate Atlantis", "Stargate SG-1", false},
		{"Startrek", "Star", false},
		{"Show", "", false},
		{"Show", "!!!", false},
	} {
		if got := IsSpinOff(tc.name, []string{"Else", tc.of}); got != tc.want {
			t.Errorf("IsSpinOff(%q, %q) = %v", tc.name, tc.of, got)
		}
	}
	for _, tc := range []struct {
		folder, name string
		want         bool
	}{
		{"[Group] Mushishi [BD 1080p]", "Mushishi", true},
		{"The.Office.US.S01.1080p", "The Office", true},
		{"Star Trek", "Star Trek The Next Generation", false},
		{"incoming", "Show", false},
		{"Showtime", "Show", false},
		{"incoming", "", false},
	} {
		if got := NamedAfter(tc.folder, []string{"Else", tc.name}); got != tc.want {
			t.Errorf("NamedAfter(%q, %q) = %v", tc.folder, tc.name, got)
		}
	}
}

// A folder can hold more than one show. The file belongs to one with files of that
// name there, or else to the one that the folder is named after.
func TestShowInFolder(t *testing.T) {
	str := func(s string) *string { return &s }
	incoming := []ShowFiles{
		{Title: "Renamed", FilePaths: []string{"/incoming/Show A - S01E01.mkv"}},
		{Title: "Show B", FilePaths: []string{"/incoming/Show B - S01E01.mkv", "/incoming/notes.mkv"}},
	}
	trek := []ShowFiles{{Title: "Star Trek", FilePaths: []string{"/Star Trek/Star Trek - S01E01.mkv"}}}
	titan := []ShowFiles{{Title: "Shingeki no Kyojin", OriginalTitle: str("進撃の巨人"), FilePaths: []string{"/Attack on Titan/Attack on Titan - S01E01.mkv"}}}
	const none = -1
	for _, tc := range []struct {
		name     string
		shows    []ShowFiles
		folder   string
		title    string
		shared   bool
		misfiled string
		want     int // index into shows
	}{
		{"a show with files of that name", incoming, "/incoming/", "Show A", true, "", 0},
		{"the second one", incoming, "/incoming/", "show b us", true, "", 1},
		{"none with that name", incoming, "/incoming/", "Show C", true, "", none},
		{"none with that name, in a season's folder", incoming, "/incoming/", "Show C", false, "", 0},
		{"that name is on a file that doesn't belong there", incoming, "/incoming/", "Show A", true, "/incoming/Show A - S01E01.mkv", none},
		{"the first show has nothing of its own there", incoming, "/incoming/", "Show C", false, "/incoming/Show A - S01E01.mkv", 1},
		{"another name in the show's folder", titan, "/Attack on Titan/", "SnK", true, "", 0},
		{"the folder has the title from the metadata", titan, "/Shingeki no Kyojin [BD]/", "SnK", true, "", 0},
		{"the folder has the original title", titan, "/進撃の巨人/", "SnK", true, "", 0},
		{"a file with the original title", append(titan[:1:1], incoming...), "/incoming/", "進撃の巨人", true, "", 0},
		{"a spin-off in the show's folder", trek, "/Star Trek/", "Star Trek The Next Generation", true, "", none},
		{"a spin-off in the folder of its season", trek, "/Star Trek/", "Star Trek The Next Generation", false, "", 0},
		{"the folder is named after the second one", append(incoming[:1:1], trek...), "/Star Trek/", "ST", false, "", 1},
		{"files without a name", []ShowFiles{{Title: "Show", FilePaths: []string{"/Show/1.mkv"}}}, "/Show/", "Something", true, "", 0},
		{"no show there", nil, "/incoming/", "Show A", false, "", none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := range tc.shows {
				tc.shows[i].ID = uuid.New()
			}
			q := newMockQuerier()
			q.showsInFolder = tc.shows
			for _, show := range tc.shows {
				q.items[show.ID] = Item{ID: show.ID, Type: "show", Title: show.Title}
			}
			cache := NewScanCache(0)
			cache.FileTitle = func(_, file string) (string, *int) {
				title, _, ok := strings.Cut(path.Base(file), " - ")
				if !ok {
					return "", nil
				}
				return title, nil
			}
			cache.Misfiled = func(path string) bool { return path == tc.misfiled }
			got := NewService(q, q, slog.Default()).findShowByFolder(WithScanCache(context.Background(), cache),
				CreateItemParams{Type: "show", Title: tc.title, FolderPath: tc.folder, FolderShared: tc.shared})
			at := none
			for i, show := range tc.shows {
				if got != nil && got.ID == show.ID {
					at = i
				}
			}
			if at != tc.want {
				t.Errorf("got show %d, want %d", at, tc.want)
			}
		})
	}
	t.Run("in the folder, after one in the folder of a season", func(t *testing.T) {
		q := newMockQuerier()
		show := uuid.New()
		q.items[show] = Item{ID: show, Type: "show", Title: "Show A"}
		q.showsInFolder = []ShowFiles{{ID: show, Title: "Show A", FilePaths: []string{"/incoming/Show A.mkv"}}}
		cache := NewScanCache(0)
		cache.FileTitle = func(string, string) (string, *int) { return "Show A", nil }
		ctx, svc := WithScanCache(context.Background(), cache), NewService(q, q, slog.Default())
		for _, shared := range []bool{false, true} {
			got, err := svc.FindOrCreateHierarchyItem(ctx, CreateItemParams{Type: "show", Title: "Show B", FolderPath: "/incoming/", FolderShared: shared})
			if err != nil || (got.ID == show) == shared {
				t.Errorf("shared %v: got %+v, %v", shared, got, err)
			}
		}
	})
	t.Run("deleted meanwhile", func(t *testing.T) {
		q := newMockQuerier()
		q.showsInFolder = []ShowFiles{{ID: uuid.New(), Title: "Show"}}
		if got := NewService(q, q, slog.Default()).findShowByFolder(context.Background(), CreateItemParams{Type: "show", Title: "Show", FolderPath: "/Show/"}); got != nil {
			t.Errorf("got %v, want none", got)
		}
	})
}
