package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

// A title has the pictures of a folder that it has to itself, or that is called like it.
func TestArtPlace(t *testing.T) {
	year := func(y int) *int { return &y }
	original := "Das Leben der Anderen"
	for _, tc := range []struct {
		name   string
		kind   string
		file   string
		title  string
		year   *int
		change func(it *media.Item)
		others []string // the files of other titles, called like these
		own    bool
	}{
		{name: "film in its own folder", kind: "movie", file: "Alpha (2020)/Alpha (2020).mkv", title: "Alpha", year: year(2020), own: true},
		{name: "film in the library's folder", kind: "movie", file: "Alpha (2020).mkv", title: "Alpha", year: year(2020)},
		{name: "film in the library's folder, with others", kind: "movie", file: "Alpha (2020).mkv", title: "Alpha", others: []string{"Bravo (2020).mkv"}},
		{name: "two films in a folder", kind: "movie", file: "Box/Alpha (2020).mkv", title: "Alpha", others: []string{"Box/Bravo (2020).mkv"}},
		{name: "alone in a folder with another name", kind: "movie", file: "Box/Alpha (2020).mkv", title: "Alpha", own: true},
		{name: "with another film in a folder below", kind: "movie", file: "Box/Alpha (2020).mkv", title: "Alpha", others: []string{"Box/Bravo (2020)/Bravo.mkv"}},
		{name: "with an extra", kind: "movie", file: "Alpha (2020)/Alpha (2020).mkv", title: "Alpha", others: []string{"Alpha (2020)/Making of.mkv"}, own: true},
		{name: "an extra in a film's folder", kind: "movie", file: "Alpha (2020)/Making of.mkv", title: "Making of", others: []string{"Alpha (2020)/Alpha (2020).mkv"}},
		{name: "with an extra, in a folder without a year", kind: "movie", file: "Alpha/Alpha (2020).mkv", title: "Alpha", others: []string{"Alpha/Making of.mkv"}, own: true},
		{name: "two films of one name, in a folder without a year", kind: "movie", file: "Hero/Hero (2002).mkv", title: "Hero", year: year(2002), others: []string{"Hero/Hero (2018).mkv"}},
		{name: "two films of one name, in the folder of the other", kind: "movie", file: "Hero (2002)/Hero (2018).mkv", title: "Hero", year: year(2018), others: []string{"Hero (2002)/Hero (2002).mkv"}},
		{name: "with another title in the metadata", kind: "movie", file: "Das Leben der Anderen (2006)/Das.Leben.der.Anderen.2006.mkv", title: "The Lives of Others", others: []string{"Das Leben der Anderen (2006)/Trailer.mkv"}, own: true},
		{name: "in a folder with its original title", kind: "movie", file: "Das Leben der Anderen/film.mkv", title: "The Lives of Others", change: func(it *media.Item) { it.OriginalTitle = &original }, others: []string{"Das Leben der Anderen/Trailer.mkv"}, own: true},
		{name: "with another year in the metadata", kind: "movie", file: "Alpha (2020)/Alpha.mkv", title: "Alpha", year: year(2021), others: []string{"Alpha (2020)/x.mkv"}, own: true},
		{name: "with an id in the folder's name", kind: "movie", file: "Alpha (2020) {tmdb-1}/a.mkv", title: "Alpha", year: year(2020), others: []string{"Alpha (2020) {tmdb-1}/x.mkv"}, own: true},
		{name: "a release's folder", kind: "movie", file: "Alpha.2020.1080p.BluRay.x264-GRP/alpha.mkv", title: "Alpha", year: year(2020), others: []string{"Alpha.2020.1080p.BluRay.x264-GRP/sample.mkv"}, own: true},

		{name: "show with folders for its seasons", kind: "show", file: "Show/Season 01/Show - S01E01.mkv", title: "Show", own: true},
		{name: "show with its year in the folder", kind: "show", file: "Show (2019) {tvdb-1}/Season 01/x.S01E01.mkv", title: "Show", others: []string{"Show (2019) {tvdb-1}/Extras/Other - S01E01.mkv"}, own: true},
		{name: "show in the library's folder", kind: "show", file: "Show - S01E01.mkv", title: "Show"},
		{name: "two shows in a folder", kind: "show", file: "in/Alpha - S01E01.mkv", title: "Alpha", others: []string{"in/Bravo - S01E01.mkv"}},
		{name: "a show and its sequel, in the show's folder", kind: "show", file: "Star Trek/Star Trek - S01E01.mkv", title: "Star Trek", others: []string{"Star Trek/Star Trek Picard - S01E01.mkv"}, own: true},
		{name: "the sequel, in the show's folder", kind: "show", file: "Star Trek/Star Trek Picard - S01E01.mkv", title: "Star Trek Picard", others: []string{"Star Trek/Star Trek - S01E01.mkv"}},
		{name: "a release's folder", kind: "show", file: "[G] Mushishi [BD]/[G] Mushishi - 01.mkv", title: "Mushishi", others: []string{"[G] Mushishi [BD]/Extra - 01.mkv"}, own: true},
		{name: "two shows in a folder that has both names", kind: "show", file: "Alpha and Bravo/Alpha - S01E01.mkv", title: "Alpha", others: []string{"Alpha and Bravo/Bravo - S01E01.mkv"}},
		{name: "alone in a folder with another name", kind: "show", file: "in/Alpha - S01E01.mkv", title: "Alpha", own: true},

		{name: "comic in the series' folder", kind: "book", file: "Naruto/Naruto v01.cbz", title: "Naruto", others: []string{"Naruto/Naruto v02.cbz"}},
		{name: "comic with its own folder", kind: "book", file: "Naruto v01/Naruto v01.cbz", title: "Naruto", own: true},
		{name: "comic in the library's folder", kind: "book", file: "Naruto v01.cbz", title: "Naruto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newArtLibrary(t)
			place := func() (artPlace, uuid.UUID) {
				for _, other := range tc.others {
					l.add(tc.kind, fileStem(other), 0, nil, other)
				}
				id := l.add(tc.kind, tc.title, 0, nil, tc.file)
				it := l.items[id]
				if it.Year = tc.year; tc.change != nil {
					tc.change(&it)
				}
				file := &l.files[id][0]
				switch tc.kind {
				case "movie":
					return l.e.filmPlace(context.Background(), &it, file), id
				case "show":
					return l.e.showPlace(context.Background(), &it, file), id
				}
				return l.e.mangaPlace(context.Background(), &it, file), id
			}
			got, _ := place()
			if got.own != tc.own {
				t.Errorf("it has the folder to itself: %v, want %v", got.own, tc.own)
			}
			if l.inFolder > 1 {
				t.Errorf("asked %d times who is in the folder", l.inFolder)
			}
		})
	}
	t.Run("it isn't known who is in the folder", func(t *testing.T) {
		l := newArtLibrary(t)
		l.fail["folder"] = errors.New("connection lost")
		id := l.add("movie", "Alpha", 0, nil, "Box/Alpha.mkv")
		it := l.items[id]
		if l.e.filmPlace(context.Background(), &it, &l.files[id][0]).own {
			t.Error("a picture could be another film's")
		}
	})
}

func TestSeasonPlace(t *testing.T) {
	n := func(i int) *int { return &i }
	for _, tc := range []struct {
		file   string
		season *int
		own    bool
	}{
		{"Show/Season 01/Show - S01E01.mkv", n(1), true},
		{"Show/season 1 (1080p)/Show - S01E01.mkv", n(1), true},
		{"Show/Season 2019/Show - S2019E01.mkv", n(2019), true},
		{"Show/Season 00/Show - S00E01.mkv", n(0), true},
		{"Show/Specials/Show - S00E01.mkv", n(0), true},
		{"Show/Season 01/Show - S02E01.mkv", n(2), false}, // in the other one's folder
		{"Show/Specials/Show - S01E01.mkv", n(1), false},
		{"Show/Seasons/Show - S01E01.mkv", n(1), false},
		{"Show/Show - S01E01.mkv", n(1), false},
		{"in/Season 01/Alpha - S01E01.mkv", n(1), false}, // two shows' first seasons
		{"Show/Season 01/Show - S01E01.mkv", nil, false},
	} {
		l := newArtLibrary(t)
		l.add("show", "Bravo", 0, nil, "in/Season 01/Bravo - S01E01.mkv")
		show := media.Item{ID: uuid.New(), Type: "show", Title: "Show"}
		if filepath.Dir(filepath.Dir(tc.file)) == "in" {
			show.Title = "Alpha"
		}
		place := l.e.seasonPlace(context.Background(), &show, &media.Item{Index: tc.season}, &media.File{FilePath: filepath.Join(l.root, filepath.FromSlash(tc.file))})
		if place.own != tc.own || place.dir != filepath.Dir(filepath.Join(l.root, filepath.FromSlash(tc.file))) {
			t.Errorf("%s: its own folder %v, %s; want %v", tc.file, place.own, place.dir, tc.own)
		}
	}
}

func (l *artLibrary) enrich(id uuid.UUID, file string) {
	l.t.Helper()
	it := l.items[id]
	if err := l.e.Enrich(context.Background(), &it, &media.File{FilePath: filepath.Join(l.root, filepath.FromSlash(file)), Status: "active"}); err != nil {
		l.t.Fatal(err)
	}
}

// New titles get their own pictures, whatever else is in their folder.
func TestEnrich_PicturesInOneFolder(t *testing.T) {
	l := newArtLibrary(t)
	files := map[string]string{"Alpha": "Box/Alpha.mkv", "Bravo": "Box/Bravo.mkv", "Charlie": "Charlie (2020)/Charlie (2020).mkv", "Delta": "Delta.mkv"}
	ids := map[string]uuid.UUID{}
	for i, title := range []string{"Alpha", "Bravo", "Charlie", "Delta"} {
		l.provider.titles[i+1] = title
		ids[title] = l.add("movie", title, 0, nil, files[title])
	}
	l.share("poster", "Charlie (2020)/poster.jpg", "by hand")
	for title, id := range ids {
		l.enrich(id, files[title])
	}
	for _, title := range []string{"Alpha", "Bravo", "Delta"} {
		l.want(title, ids[title], "poster", title+" poster")
		l.want(title, ids[title], "fanart", title+" fanart")
	}
	l.want("Charlie", ids["Charlie"], "poster", "by hand")
	if got := *l.items[ids["Charlie"]].FanartPath; got != "Charlie (2020)/fanart.jpg" {
		t.Errorf("a film in its own folder has %s", got)
	}

	// Fix Match on one of them leaves the others alone.
	l.provider.titles[9] = "Echo"
	if err := l.e.MatchItem(context.Background(), ids["Bravo"], 9); err != nil {
		t.Fatal(err)
	}
	l.want("the film that was matched anew", ids["Bravo"], "poster", "Echo poster")
	l.want("the film that was matched anew", ids["Bravo"], "fanart", "Echo fanart")
	l.want("the other film in the folder", ids["Alpha"], "poster", "Alpha poster")
	if err := l.e.MatchItem(context.Background(), ids["Charlie"], 9); err == nil {
		t.Fatal("two films of one id")
	}
	l.provider.titles[10] = "Foxtrot"
	if err := l.e.MatchItem(context.Background(), ids["Charlie"], 10); err != nil {
		t.Fatal(err)
	}
	l.want("a film in its own folder that was matched anew", ids["Charlie"], "poster", "Foxtrot poster")
	if got := *l.items[ids["Charlie"]].PosterPath; got != "Charlie (2020)/poster.jpg" {
		t.Errorf("a film in its own folder has %s after Fix Match", got)
	}
}

// Everything of a show is looked up with its first episode: each season's poster and
// each episode's thumbnail go beside its own files, and each episode by its own NFO.
func TestEnrich_ShowGoesByItsOwnFiles(t *testing.T) {
	l := newArtLibrary(t)
	files := map[int]string{0: "Show/Specials/Show - S00E01.mkv", 1: "Show/Season 01/Show - S01E01.mkv", 2: "Show/Season 02/Show - S02E01.mkv"}
	show, seasons := l.show("Show", 1, files)
	for n, file := range files {
		if n > 0 {
			nfo := filepath.Join(l.root, filepath.FromSlash(file[:len(file)-len(".mkv")]+".nfo"))
			if err := os.WriteFile(nfo, []byte("<episodedetails><title>NFO "+fileStem(file)+"</title></episodedetails>"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	var episode uuid.UUID
	for _, id := range l.order {
		if it := l.items[id]; it.Type == "episode" && *it.ParentID == seasons[1] {
			episode = id
		}
	}
	l.enrich(episode, files[1])
	l.want("the show", show, "poster", "Show poster")
	for n, folder := range map[int]string{0: "Specials", 1: "Season 01", 2: "Season 02"} {
		l.want("season "+folder, seasons[n], "poster", map[int]string{0: "Show 0 poster", 1: "Show 1 poster", 2: "Show 2 poster"}[n])
		episodes, _ := l.ListChildren(context.Background(), seasons[n])
		ep := episodes[0]
		if ep.ThumbPath == nil || *ep.ThumbPath != "Show/"+folder+"/"+ep.ID.String()+".jpg" {
			t.Errorf("the thumbnail of the episode in %s is %v", folder, derefStr(ep.ThumbPath))
		}
		if want := map[int]string{0: "Show 0x1", 1: "NFO Show - S01E01", 2: "NFO Show - S02E01"}[n]; ep.Title != want {
			t.Errorf("the episode in %s is called %q, want %q", folder, ep.Title, want)
		}
	}
	if len(l.provider.downloads) != 2+3+3 {
		t.Errorf("%d downloads: %q", len(l.provider.downloads), l.provider.downloads)
	}
}

// A manga's cover from AniList takes the place of its first page. The other volumes of
// the series, which can't have the same title, keep theirs.
func TestEnrichManga_Cover(t *testing.T) {
	l := newArtLibrary(t)
	l.e.SetAniListFn(func() AniListAgent { return mangaOnly{} })
	l.e.SetLibraryAnimeCheckerFn(func() LibraryAnimeChecker { return mangaLibrary{} })
	first, second := l.add("book", "Naruto v01", 0, nil, "Naruto/Naruto v01.cbz"), l.add("book", "Naruto v02", 0, nil, "Naruto/Naruto v02.cbz")
	alone := l.add("book", "Naruto v03", 0, nil, "Naruto v03/Naruto v03.cbz")
	for _, id := range []uuid.UUID{first, second} {
		l.share("poster", "Naruto/"+id.String()+"-poster.jpg", "first page", id)
	}
	l.enrich(first, "Naruto/Naruto v01.cbz")
	l.want("the first volume", first, "poster", "Naruto cover")
	l.share("poster", "Naruto v03/"+alone.String()+"-poster.jpg", "first page", alone)
	l.enrich(alone, "Naruto v03/Naruto v03.cbz")
	if got := *l.items[alone].PosterPath; got != "Naruto v03/poster.jpg" {
		t.Errorf("a volume in its own folder has %s", got)
	}

	l.fail["update Naruto"] = errors.New("duplicate key value")
	it := l.items[second]
	if err := l.e.Enrich(context.Background(), &it, &l.files[second][0]); err == nil {
		t.Fatal("the title was taken twice")
	}
	l.want("the second volume", second, "poster", "first page")
}

type mangaOnly struct{ AniListAgent }

func (mangaOnly) SearchManga(context.Context, string, int) (*metadata.MangaResult, error) {
	return &metadata.MangaResult{AniListID: 1, Title: "Naruto", PosterURL: "http://pictures/Naruto cover"}, nil
}

type mangaLibrary struct{ LibraryAnimeChecker }

func (mangaLibrary) IsLibraryAnime(context.Context, uuid.UUID) (bool, error) { return false, nil }
func (mangaLibrary) IsLibraryManga(context.Context, uuid.UUID) (bool, error) { return true, nil }

// The folder memo holds for one phase of a scan, and each folder is asked about once.
func TestOthersIn_Memo(t *testing.T) {
	l := newArtLibrary(t)
	var ids []uuid.UUID
	for _, name := range []string{"Alpha", "Bravo", "Charlie"} {
		ids = append(ids, l.add("movie", name, 0, nil, "Box/"+name+".mkv"))
	}
	dir := filepath.Join(l.root, "Box")
	for _, ctx := range []context.Context{withFolderMemo(context.Background()), context.Background()} {
		l.inFolder = 0
		for _, id := range ids {
			it := l.items[id]
			others, ok := l.e.othersIn(ctx, &it, dir)
			if !ok || len(others) != 2 || slices.ContainsFunc(others, func(o media.FolderTitle) bool { return o.ID == id }) {
				t.Errorf("%s has %d others, %v", it.Title, len(others), ok)
			}
		}
		if want := map[bool]int{true: 1, false: 3}[ctx.Value(folderMemoKey{}) != nil]; l.inFolder != want {
			t.Errorf("asked %d times, want %d", l.inFolder, want)
		}
	}
}
