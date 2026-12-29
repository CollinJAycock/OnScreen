package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

// artLibrary is a library in memory with its files on disk. The provider has a picture
// for every title, and each picture says whose it is.
type artLibrary struct {
	t        *testing.T
	root     string
	items    map[uuid.UUID]media.Item
	files    map[uuid.UUID][]media.File
	order    []uuid.UUID
	attempts map[uuid.UUID]time.Time
	logos    map[uuid.UUID][3]string
	inFolder int // ListTitlesInFolder calls
	reads    int // GetItem calls
	fail     map[string]error

	provider *artProvider
	e        *Enricher
}

func newArtLibrary(t *testing.T) *artLibrary {
	l := &artLibrary{t: t, root: t.TempDir(), items: map[uuid.UUID]media.Item{}, files: map[uuid.UUID][]media.File{},
		attempts: map[uuid.UUID]time.Time{}, logos: map[uuid.UUID][3]string{}, fail: map[string]error{}, provider: &artProvider{titles: map[int]string{}, fail: map[string]error{}, without: map[string]bool{}}}
	pictures := artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: l.provider})
	l.e = NewEnricher(func() metadata.Agent { return l.provider }, pictures, l, func() []string { return []string{l.root} }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return l
}

// artProvider knows titles by their id, and has pictures called like them.
type artProvider struct {
	metadata.Agent
	titles    map[int]string
	fail      map[string]error // by title, or by picture
	without   map[string]bool  // has no such picture
	lookups   []string
	downloads []string
}

func (p *artProvider) url(name string) string {
	if p.without[name] {
		return ""
	}
	return "http://pictures/" + name
}

func (p *artProvider) look(title string) error {
	p.lookups = append(p.lookups, title)
	return p.fail[title]
}

func (p *artProvider) RefreshMovie(_ context.Context, id int) (*metadata.MovieResult, error) {
	title, ok := p.titles[id]
	if !ok {
		return nil, fmt.Errorf("movie %d: 404", id)
	}
	if err := p.look(title); err != nil {
		return nil, err
	}
	return &metadata.MovieResult{TMDBID: id, Title: title, Summary: "about " + title, PosterURL: p.url(title + " poster"), FanartURL: p.url(title + " fanart")}, nil
}

func (p *artProvider) RefreshTV(_ context.Context, id int) (*metadata.TVShowResult, error) {
	title, ok := p.titles[id]
	if !ok {
		return nil, fmt.Errorf("show %d: 404", id)
	}
	if err := p.look(title); err != nil {
		return nil, err
	}
	return &metadata.TVShowResult{TMDBID: id, Title: title, PosterURL: p.url(title + " poster"), FanartURL: p.url(title + " fanart")}, nil
}

func (p *artProvider) SearchMovie(ctx context.Context, title string, _ int) (*metadata.MovieResult, error) {
	for id, t := range p.titles {
		if t == title {
			return p.RefreshMovie(ctx, id)
		}
	}
	return nil, p.look(title)
}

func (p *artProvider) SearchTV(ctx context.Context, title string, _ int) (*metadata.TVShowResult, error) {
	for id, t := range p.titles {
		if t == title {
			return p.RefreshTV(ctx, id)
		}
	}
	return nil, p.look(title)
}

func (p *artProvider) GetSeason(_ context.Context, id, season int) (*metadata.SeasonResult, error) {
	name := fmt.Sprintf("%s %d", p.titles[id], season)
	if err := p.look(name); err != nil {
		return nil, err
	}
	return &metadata.SeasonResult{Number: season, Name: fmt.Sprintf("Season %d", season), PosterURL: p.url(name + " poster")}, nil
}

func (p *artProvider) GetEpisode(_ context.Context, id, season, episode int) (*metadata.EpisodeResult, error) {
	name := fmt.Sprintf("%s %dx%d", p.titles[id], season, episode)
	return &metadata.EpisodeResult{SeasonNum: season, EpisodeNum: episode, Title: name, Summary: "s", ThumbURL: p.url(name)}, nil
}

func (p *artProvider) RoundTrip(r *http.Request) (*http.Response, error) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	p.downloads = append(p.downloads, name)
	if err := p.fail[name]; err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(name)), Request: r}, nil
}

// add puts an item with files into the library. Its title is known to the provider if id
// isn't 0.
func (l *artLibrary) add(kind, title string, id int, parent *uuid.UUID, files ...string) uuid.UUID {
	l.t.Helper()
	it := media.Item{ID: uuid.New(), Type: kind, Title: title, ParentID: parent}
	if id != 0 {
		it.TMDBID, l.provider.titles[id] = &id, title
	}
	l.items[it.ID], l.order = it, append(l.order, it.ID)
	for _, name := range files {
		path := filepath.Join(l.root, filepath.FromSlash(name))
		touchFile(l.t, path)
		l.files[it.ID] = append(l.files[it.ID], media.File{ID: uuid.New(), MediaItemID: it.ID, FilePath: path, Status: "active"})
	}
	return it.ID
}

// show adds a show with an episode in each season, given by its file, and returns the
// show and its seasons.
func (l *artLibrary) show(title string, id int, seasons map[int]string) (show uuid.UUID, ids map[int]uuid.UUID) {
	l.t.Helper()
	show, ids = l.add("show", title, id, nil), map[int]uuid.UUID{}
	for _, n := range slices.Sorted(maps.Keys(seasons)) {
		ids[n] = l.add("season", fmt.Sprintf("Season %d", n), 0, &show)
		season := l.items[ids[n]]
		season.Index = &n
		l.items[ids[n]] = season
		one := 1
		episode := l.items[l.add("episode", fmt.Sprintf("Episode %d", n), 0, ptr(ids[n]), seasons[n])]
		episode.Index = &one
		l.items[episode.ID] = episode
	}
	return show, ids
}

func ptr[T any](v T) *T { return &v }

// share gives titles one picture, whose content says whose it is.
func (l *artLibrary) share(kind, path, content string, ids ...uuid.UUID) {
	l.t.Helper()
	abs := filepath.Join(l.root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		l.t.Fatal(err)
	}
	for _, id := range ids {
		it := l.items[id]
		switch kind {
		case "poster":
			it.PosterPath = &path
		case "fanart":
			it.FanartPath = &path
		default:
			art := l.logos[id]
			art[slices.Index([]string{"logo", "banner", "disc"}, kind)] = path
			l.logos[id] = art
		}
		l.items[id] = it
	}
}

// want checks which picture an item shows, "" for none.
func (l *artLibrary) want(what string, id uuid.UUID, kind, content string) {
	l.t.Helper()
	it := l.items[id]
	path := derefStr(it.PosterPath)
	if kind == "fanart" {
		path = derefStr(it.FanartPath)
	} else if i := slices.Index([]string{"logo", "banner", "disc"}, kind); i >= 0 {
		path = l.logos[id][i]
	}
	got := ""
	if path != "" {
		b, err := os.ReadFile(filepath.Join(l.root, filepath.FromSlash(path)))
		if err != nil {
			l.t.Errorf("%s: %v", what, err)
		}
		got = string(b)
	}
	if got != content {
		l.t.Errorf("%s shows %q (%s), want %q", what, got, path, content)
	}
}

func (l *artLibrary) run(limit int, wantSettled, wantFailed, wantLeft int) {
	l.t.Helper()
	settled, failed, left, err := l.e.GiveOwnPictures(context.Background(), limit, 24*time.Hour)
	if err != nil || settled != wantSettled || failed != wantFailed || left != wantLeft {
		l.t.Errorf("%d settled, %d failed, %d left (%v); want %d, %d, %d", settled, failed, left, err, wantSettled, wantFailed, wantLeft)
	}
}

// The media service, as the enricher sees it.

func (l *artLibrary) GetItem(_ context.Context, id uuid.UUID) (*media.Item, error) {
	l.reads++
	it, ok := l.items[id]
	if !ok {
		return nil, media.ErrNotFound
	}
	return &it, nil
}
func (l *artLibrary) GetFiles(_ context.Context, id uuid.UUID) ([]media.File, error) {
	return l.files[id], nil
}
func (l *artLibrary) ListChildren(_ context.Context, parent uuid.UUID) (out []media.Item, err error) {
	for _, id := range l.order {
		if it := l.items[id]; it.ParentID != nil && *it.ParentID == parent {
			out = append(out, it)
		}
	}
	return out, nil
}
func (l *artLibrary) GetItemByTMDBID(_ context.Context, _ uuid.UUID, id int) (*media.Item, error) {
	for _, other := range l.order {
		if it := l.items[other]; it.TMDBID != nil && *it.TMDBID == id {
			return &it, nil
		}
	}
	return nil, media.ErrNotFound
}
func (l *artLibrary) FindTopLevelItemByTitleYear(context.Context, uuid.UUID, string, string, *int) (*media.Item, error) {
	return nil, media.ErrNotFound
}
func (l *artLibrary) MergeIntoTopLevel(context.Context, uuid.UUID, uuid.UUID, string) error {
	return errors.New("not in these tests")
}
func (l *artLibrary) UpdateItemMetadata(_ context.Context, p media.UpdateItemMetadataParams) (*media.Item, error) {
	if err := l.fail["update "+p.Title]; err != nil {
		return nil, err
	}
	it := l.items[p.ID]
	it.Title, it.OriginalTitle, it.Year, it.Summary = p.Title, p.OriginalTitle, p.Year, p.Summary
	for dest, v := range map[**string]*string{&it.PosterPath: p.PosterPath, &it.FanartPath: p.FanartPath, &it.ThumbPath: p.ThumbPath} {
		if v != nil {
			*dest = v
		}
	}
	if p.TMDBID != nil {
		it.TMDBID = p.TMDBID
	}
	l.items[p.ID] = it
	return &it, nil
}
func (l *artLibrary) ClearItemArtPaths(_ context.Context, id uuid.UUID, poster, fanart bool) error {
	it := l.items[id]
	if poster {
		it.PosterPath = nil
	}
	if fanart {
		it.FanartPath = nil
	}
	l.items[id] = it
	return nil
}
func (l *artLibrary) TouchEnrichAttempt(_ context.Context, id uuid.UUID) error {
	l.attempts[id] = time.Now()
	return nil
}
func (l *artLibrary) ListTitlesInFolder(_ context.Context, _ uuid.UUID, folder string) (out []media.FolderTitle, err error) {
	l.inFolder++
	if err := l.fail["folder"]; err != nil {
		return nil, err
	}
	for _, id := range l.order {
		for _, f := range l.files[id] {
			top := l.items[id]
			for top.ParentID != nil {
				top = l.items[*top.ParentID]
			}
			if strings.HasPrefix(f.FilePath, folder+string(filepath.Separator)) && !slices.ContainsFunc(out, func(o media.FolderTitle) bool { return o.ID == top.ID }) {
				out = append(out, media.FolderTitle{ID: top.ID, Title: top.Title, OriginalTitle: top.OriginalTitle, Year: top.Year, FilePath: f.FilePath})
			}
		}
	}
	return out, nil
}
func (l *artLibrary) ListSharedArt(context.Context) (out []media.SharedArt, err error) {
	type picture struct{ path, kind string }
	titles := map[picture][]uuid.UUID{}
	for _, id := range l.order {
		it := l.items[id]
		for kind, path := range map[string]string{"poster": derefStr(it.PosterPath), "fanart": derefStr(it.FanartPath), "logo": l.logos[id][0], "banner": l.logos[id][1], "disc": l.logos[id][2]} {
			if path != "" && it.Type != "episode" {
				titles[picture{path, kind}] = append(titles[picture{path, kind}], id)
			}
		}
	}
	for _, p := range slices.SortedFunc(maps.Keys(titles), func(a, b picture) int { return strings.Compare(a.path+a.kind, b.path+b.kind) }) {
		for _, id := range titles[p] {
			if len(titles[p]) > 1 {
				var at *time.Time
				if t, ok := l.attempts[id]; ok {
					at = &t
				}
				out = append(out, media.SharedArt{ItemID: id, Kind: p.kind, Path: p.path, AttemptedAt: at})
			}
		}
	}
	return out, l.fail["list"]
}

// Logos, banners and discs.
func (l *artLibrary) SetItemExtraArt(_ context.Context, id uuid.UUID, logo, banner, disc *string) error {
	art := l.logos[id]
	for i, v := range []*string{logo, banner, disc} {
		if v != nil {
			art[i] = *v
		}
	}
	l.logos[id] = art
	return nil
}
func (l *artLibrary) SetItemStudios(context.Context, uuid.UUID, string, []metadata.Studio) error {
	return nil
}
func (l *artLibrary) ItemStudioNames(context.Context, uuid.UUID) ([]string, error) { return nil, nil }
func (l *artLibrary) LibraryNFOOptions(context.Context, uuid.UUID) (bool, string, error) {
	return false, "", nil
}

func TestGiveOwnPictures_FilmsInOneFolder(t *testing.T) {
	for _, folder := range []string{"", "Box/"} {
		t.Run("folder "+folder, func(t *testing.T) {
			l := newArtLibrary(t)
			a, b, c := l.add("movie", "Alpha", 1, nil, folder+"Alpha (2020).mkv"), l.add("movie", "Bravo", 2, nil, folder+"Bravo (2020).mkv"), l.add("movie", "Charlie", 3, nil, folder+"Charlie (2020).mkv")
			own := l.add("movie", "Delta", 4, nil, "Delta (2020)/Delta (2020).mkv")
			l.share("poster", folder+"poster.jpg", "Alpha poster", a, b, c)
			l.share("fanart", folder+"fanart.jpg", "Alpha fanart", a, b, c)
			l.share("poster", "Delta (2020)/poster.jpg", "by hand", own)
			summary := "edited"
			bravo := l.items[b]
			bravo.Title, bravo.Summary = "Our favourite", &summary
			l.items[b] = bravo

			l.run(200, 3, 0, 0)
			for id, title := range map[uuid.UUID]string{a: "Alpha", b: "Bravo", c: "Charlie"} {
				l.want(title, id, "poster", title+" poster")
				l.want(title, id, "fanart", title+" fanart")
			}
			l.want("a film with its own folder", own, "poster", "by hand")
			if it := l.items[b]; it.Title != "Our favourite" || *it.Summary != "edited" {
				t.Errorf("the film has other details now: %q, %q", it.Title, *it.Summary)
			}
			if len(l.provider.lookups) != 3 || len(l.provider.downloads) != 6 {
				t.Errorf("%d lookups and %d downloads, want one and two for each film: %q", len(l.provider.lookups), len(l.provider.downloads), l.provider.downloads)
			}
			if folder != "" && l.inFolder > 2 { // the films' folder, and none that is called like its film
				t.Errorf("asked %d times who is in the folder", l.inFolder)
			}
			l.run(200, 0, 0, 0)
			if len(l.provider.lookups) != 3 {
				t.Error("looked them up again")
			}
		})
	}
}

// The folder is called like one of the films: its poster.jpg stays, if it isn't the
// other one's.
func TestGiveOwnPictures_FolderOfOneFilm(t *testing.T) {
	for shared, want := range map[string]string{"Alpha poster": "Alpha poster", "Making of poster": "Alpha poster", "by hand": "by hand"} {
		t.Run(shared, func(t *testing.T) {
			l := newArtLibrary(t)
			making, a := l.add("movie", "Making of", 2, nil, "Alpha (2020)/Making of.mkv"), l.add("movie", "Alpha", 1, nil, "Alpha (2020)/Alpha (2020).mkv")
			l.share("poster", "Alpha (2020)/poster.jpg", shared, making, a)
			settled := 1
			if shared != want {
				settled = 2
			}
			l.run(200, settled, 0, 0)
			l.want("the film", a, "poster", want)
			l.want("the other one", making, "poster", "Making of poster")
			if got := *l.items[a].PosterPath; got != "Alpha (2020)/poster.jpg" {
				t.Errorf("the film's picture is called %s", got)
			}
		})
	}
	t.Run("and it can't be looked up", func(t *testing.T) {
		l := newArtLibrary(t)
		making, a := l.add("movie", "Making of", 2, nil, "Alpha (2020)/Making of.mkv"), l.add("movie", "Alpha", 1, nil, "Alpha (2020)/Alpha (2020).mkv")
		l.share("poster", "Alpha (2020)/poster.jpg", "Making of poster", making, a)
		l.provider.fail["Alpha"] = errors.New("no such film")
		l.run(200, 1, 1, 0)
		l.want("the film", a, "poster", "")
		l.want("the other one", making, "poster", "Making of poster")
	})
}

// The folder is called like both shows.
func TestGiveOwnPictures_FolderOfTwoShows(t *testing.T) {
	l := newArtLibrary(t)
	old, _ := l.show("Galactica (1978)", 1, map[int]string{1: "Galactica/Season 1/Galactica (1978) - S01E01.mkv"})
	remake, _ := l.show("Galactica (2003)", 2, map[int]string{2: "Galactica/Season 2/Galactica (2003) - S02E01.mkv"})
	l.share("poster", "Galactica/poster.jpg", "Galactica (1978) poster", old, remake)
	l.run(200, 2, 0, 0)
	l.want("the old one", old, "poster", "Galactica (1978) poster")
	l.want("the remake", remake, "poster", "Galactica (2003) poster")
	l.run(200, 0, 0, 0)
}

// The seasons of a new show all went by one episode's file.
func TestGiveOwnPictures_Seasons(t *testing.T) {
	l := newArtLibrary(t)
	show, seasons := l.show("Show", 1, map[int]string{0: "Show/Specials/Show - S00E01.mkv", 1: "Show/Season 01/Show - S01E01.mkv", 2: "Show/Season 02/Show - S02E01.mkv", 3: "Show/Season 03/Show - S03E01.mkv"})
	flat, one := l.show("Flat", 2, map[int]string{1: "Flat/Flat - S01E01.mkv"})
	l.share("poster", "Show/poster.jpg", "Show poster", show)
	l.share("poster", "Show/Season 01/poster.jpg", "Show 0 poster", seasons[0], seasons[1], seasons[2], seasons[3])
	l.share("poster", "Show/Season 03/poster.jpg", "by hand")
	l.share("poster", "Flat/poster.jpg", "Flat poster", flat, one[1])
	l.run(200, 5, 0, 0)
	l.want("the specials", seasons[0], "poster", "Show 0 poster")
	l.want("season 1", seasons[1], "poster", "Show 1 poster")
	l.want("season 2", seasons[2], "poster", "Show 2 poster")
	l.want("season 3, with a picture in its folder", seasons[3], "poster", "by hand")
	l.want("the show", show, "poster", "Show poster")
	l.want("a show without season folders", flat, "poster", "Flat poster")
	l.want("its season", one[1], "poster", "Flat 1 poster")
	for n, folder := range map[int]string{0: "Specials", 1: "Season 01", 2: "Season 02", 3: "Season 03"} {
		if got := *l.items[seasons[n]].PosterPath; got != "Show/"+folder+"/poster.jpg" {
			t.Errorf("season %d has its picture in %s", n, got)
		}
	}
}

func TestGiveOwnPictures_ShowsInOneFolder(t *testing.T) {
	l := newArtLibrary(t)
	a, as := l.show("Alpha", 1, map[int]string{1: "in/Alpha - S01E01.mkv"})
	b, bs := l.show("Bravo", 2, map[int]string{1: "in/Bravo - S01E01.mkv", 2: "in/Bravo - S02E01.mkv"})
	l.share("poster", "in/poster.jpg", "Alpha poster", a, as[1], b, bs[1], bs[2])
	l.share("fanart", "in/fanart.jpg", "Alpha fanart", a, b)
	l.provider.without["Bravo 2 poster"] = true
	l.run(200, 5, 0, 0)
	l.want("the first show", a, "poster", "Alpha poster")
	l.want("its season", as[1], "poster", "Alpha 1 poster")
	l.want("the second show", b, "poster", "Bravo poster")
	l.want("the second show", b, "fanart", "Bravo fanart")
	l.want("its first season", bs[1], "poster", "Bravo 1 poster")
	l.want("a season without a picture", bs[2], "poster", "")
}

// Each run does a part, and none is left behind.
func TestGiveOwnPictures_InParts(t *testing.T) {
	l := newArtLibrary(t)
	var films []uuid.UUID
	for i := range 7 {
		films = append(films, l.add("movie", fmt.Sprintf("Film %d", i), i+1, nil, fmt.Sprintf("Film %d.mkv", i)))
	}
	l.share("poster", "poster.jpg", "Film 0 poster", films...)
	l.attempts[films[1]] = time.Now().Add(-time.Hour) // a scan has just looked it up
	l.run(2, 2, 0, 5)
	l.run(2, 2, 0, 3)
	l.want("a film that has to wait", films[1], "poster", "Film 0 poster")
	l.run(2, 3, 0, 0) // the last one would be alone with the picture
	for i, id := range films {
		l.want(fmt.Sprintf("film %d", i), id, "poster", fmt.Sprintf("Film %d poster", i))
	}
	if len(l.provider.lookups) != 7 {
		t.Errorf("%d lookups for 7 films: %q", len(l.provider.lookups), l.provider.lookups)
	}
}

// A run only reads the titles that it gets to: a folder can have thousands.
func TestGiveOwnPictures_ReadsNoMoreThanItNeeds(t *testing.T) {
	l := newArtLibrary(t)
	var films []uuid.UUID
	for i := range 40 {
		films = append(films, l.add("movie", fmt.Sprintf("Film %d", i), i+1, nil, fmt.Sprintf("Box/Film %d.mkv", i)))
	}
	l.share("poster", "Box/poster.jpg", "Film 0 poster", films...)
	l.reads = 0
	l.run(3, 3, 0, 37)
	if l.reads > 3*3 {
		t.Errorf("read %d items for 3 films", l.reads)
	}
	if l.inFolder != 1 {
		t.Errorf("asked %d times who is in the folder", l.inFolder)
	}
}

func TestGiveOwnPictures_Failures(t *testing.T) {
	setUp := func(t *testing.T, n int) (*artLibrary, []uuid.UUID) {
		l := newArtLibrary(t)
		var films []uuid.UUID
		for i := range n {
			films = append(films, l.add("movie", fmt.Sprintf("Film %d", i), i+1, nil, fmt.Sprintf("Film %d.mkv", i)))
		}
		l.share("poster", "poster.jpg", "Film 0 poster", films...)
		return l, films
	}
	t.Run("two can't be looked up, and are tried again later", func(t *testing.T) {
		l, films := setUp(t, 4)
		l.provider.fail["Film 1"], l.provider.fail["Film 2"] = errors.New("busy"), errors.New("busy")
		l.run(200, 2, 2, 0)
		l.want("film 0", films[0], "poster", "Film 0 poster")
		l.want("film 1", films[1], "poster", "Film 0 poster")
		l.provider.fail = map[string]error{}
		l.run(200, 0, 0, 2) // they rest for a day
		clear(l.attempts)
		l.run(200, 2, 0, 0)
		l.want("film 1, later", films[1], "poster", "Film 1 poster")
		l.want("film 2, later", films[2], "poster", "Film 2 poster")
	})
	t.Run("the last one can't be looked up, and has another film's", func(t *testing.T) {
		l, films := setUp(t, 3)
		l.provider.fail["Film 2"] = errors.New("busy")
		l.run(200, 2, 1, 0)
		l.want("film 2", films[2], "poster", "")
	})
	t.Run("the last one can't be looked up, and may have its own", func(t *testing.T) {
		l, films := setUp(t, 3)
		l.provider.fail["Film 0"] = errors.New("busy")
		l.run(200, 2, 1, 0)
		l.want("film 0", films[0], "poster", "Film 0 poster")
	})
	t.Run("a picture can't be downloaded", func(t *testing.T) {
		l, films := setUp(t, 3)
		l.provider.fail["Film 1 poster"] = errors.New("timeout")
		l.run(200, 2, 1, 0)
		l.want("film 1", films[1], "poster", "")
		l.want("film 2", films[2], "poster", "Film 2 poster")
	})
	t.Run("the provider is away", func(t *testing.T) {
		l, films := setUp(t, 9)
		for i := range films {
			l.provider.fail[fmt.Sprintf("Film %d", i)] = errors.New("no route")
		}
		l.run(200, 0, maxFailedInARow, 9-maxFailedInARow)
		if len(l.provider.lookups) != maxFailedInARow {
			t.Errorf("asked %d times", len(l.provider.lookups))
		}
		l.want("film 1", films[1], "poster", "Film 0 poster")
	})
	t.Run("the list can't be read", func(t *testing.T) {
		l, _ := setUp(t, 3)
		l.fail["list"] = errors.New("connection lost")
		if _, _, _, err := l.e.GiveOwnPictures(context.Background(), 5, 0); err == nil {
			t.Error("no error")
		}
	})
	t.Run("the server is stopping", func(t *testing.T) {
		l, films := setUp(t, 3)
		ctx, stop := context.WithCancel(context.Background())
		stop()
		if _, _, left, err := l.e.GiveOwnPictures(ctx, 5, 0); err == nil || left != 3 {
			t.Errorf("%d left, %v", left, err)
		}
		l.want("film 1", films[1], "poster", "Film 0 poster")
	})
	t.Run("without a provider", func(t *testing.T) {
		l, films := setUp(t, 3)
		l.e.agentFn = func() metadata.Agent { return nil }
		l.run(200, 0, 0, 0)
		l.want("film 1", films[1], "poster", "Film 0 poster")
	})
}

// A film that has no id was matched by an old version, or never.
func TestGiveOwnPictures_WithoutAnID(t *testing.T) {
	l := newArtLibrary(t)
	a, found, unknown := l.add("movie", "Alpha", 1, nil, "Alpha.mkv"), l.add("movie", "Bravo", 0, nil, "Bravo.mkv"), l.add("movie", "Holiday", 0, nil, "Holiday.mkv")
	show, seasons := l.show("Show", 0, map[int]string{1: "Show/Season 1/Show - S01E01.mkv"})
	l.provider.titles[2] = "Bravo"
	l.share("poster", "poster.jpg", "Alpha poster", a, found, unknown)
	l.share("poster", "Show/poster.jpg", "by hand", show, seasons[1])
	l.run(200, 4, 0, 0)
	l.want("the film with an id", a, "poster", "Alpha poster")
	l.want("a film that is found by its title", found, "poster", "Bravo poster")
	l.want("one that isn't", unknown, "poster", "")
	l.want("a season of a show without an id", seasons[1], "poster", "")
	l.want("its show", show, "poster", "by hand")
}

// A picture that is named like the film's file is the film's.
func TestGiveOwnPictures_PictureNamedLikeTheFile(t *testing.T) {
	l := newArtLibrary(t)
	a, b := l.add("movie", "Alpha", 1, nil, "Alpha (2020).mkv"), l.add("movie", "Bravo", 2, nil, "Bravo (2020).mkv")
	l.share("poster", "poster.jpg", "Bravo poster", a, b)
	l.share("poster", "Alpha (2020)-poster.png", "by hand")
	l.run(200, 2, 0, 0)
	l.want("the film with one", a, "poster", "by hand")
	l.want("the other one", b, "poster", "Bravo poster")
	if !slices.Equal(l.provider.downloads, []string{"Bravo poster"}) {
		t.Errorf("downloaded %q", l.provider.downloads)
	}
}

// Two manga had the cover of the first one's series. Each has one of its own, which the
// scan has made of its first page.
func TestGiveOwnPictures_Comics(t *testing.T) {
	l := newArtLibrary(t)
	a, b := l.add("book", "Naruto", 0, nil, "Naruto v01.cbz"), l.add("book", "Bleach", 0, nil, "Bleach v01.cbz")
	l.share("poster", "poster.jpg", "Naruto cover", a, b)
	l.share("poster", a.String()+"-poster.jpg", "first page of Naruto")
	l.run(200, 2, 0, 0)
	l.want("the one with a cover", a, "poster", "first page of Naruto")
	l.want("the one without", b, "poster", "")
	if len(l.provider.lookups) > 0 {
		t.Errorf("looked up %q", l.provider.lookups)
	}
}

func TestGiveOwnPictures_Logos(t *testing.T) {
	for _, down := range []bool{false, true} {
		t.Run(fmt.Sprintf("fanart.tv is down: %v", down), func(t *testing.T) {
			l := newArtLibrary(t)
			a, b := l.add("movie", "Alpha", 1, nil, "Box/Alpha.mkv"), l.add("movie", "Bravo", 2, nil, "Box/Bravo.mkv")
			owner, extra := l.add("movie", "Delta", 3, nil, "Delta (2020)/Delta (2020).mkv"), l.add("movie", "Making of", 4, nil, "Delta (2020)/Making of.mkv")
			l.share("logo", "Box/clearlogo.png", "Alpha logo", a, b)
			l.share("logo", "Delta (2020)/logo.png", "by hand", owner, extra)
			l.e.SetItemExtras(l)
			l.e.SetExtraArtFn(func() metadata.ExtraArtAgent { return logosFor{l, down} })
			l.run(200, 3, 0, 0)
			if down {
				l.want("a film whose logo isn't known", b, "logo", "Alpha logo")
				return
			}
			l.want("the first film", a, "logo", "logo 1")
			l.want("a film without a logo", b, "logo", "")
			l.want("a film with its own folder", owner, "logo", "by hand")
			l.want("the other film there", extra, "logo", "logo 4")
		})
	}
}

// logosFor has a logo for all films but Bravo.
type logosFor struct {
	l    *artLibrary
	down bool
}

func (a logosFor) MovieArt(_ context.Context, id int, _, _ string) (metadata.ExtraArt, error) {
	if a.down {
		return metadata.ExtraArt{}, errors.New("503")
	}
	if id == 2 {
		return metadata.ExtraArt{}, nil
	}
	return metadata.ExtraArt{LogoURL: fmt.Sprintf("http://pictures/logo %d", id)}, nil
}
func (logosFor) ShowArt(context.Context, int, string) (metadata.ExtraArt, error) {
	return metadata.ExtraArt{}, nil
}
func (logosFor) ArtistArt(context.Context, uuid.UUID, string) (metadata.ExtraArt, error) {
	return metadata.ExtraArt{}, nil
}
func (logosFor) AlbumArt(context.Context, uuid.UUID, string) (metadata.ExtraArt, error) {
	return metadata.ExtraArt{}, nil
}
