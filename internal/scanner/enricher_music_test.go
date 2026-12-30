package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

// musicShelf is a small music library, with the provider that is asked about it, Cover Art
// Archive, and the pictures that were stored.
type musicShelf struct {
	*mockUpdater
	mockArtwork
	order  []uuid.UUID
	looked map[uuid.UUID]time.Time
	log    bytes.Buffer

	asked    []string // what the provider was asked about
	artists  map[string]*metadata.ArtistResult
	albums   map[string][]metadata.AlbumResult
	down     error            // what the provider returns for anything
	fails    map[string]error // and what for these
	archive  string           // the cover that Cover Art Archive has for any album
	away     error            // Cover Art Archive's
	archived int              // how often it was asked
	pictures map[uuid.UUID]string
	chosen   map[string]bool  // where the ones of an admin are, and the others (false)
	broken   map[string]error // pictures that can't be loaded
	written  int              // how often an item was stored
}

func newMusicShelf() *musicShelf {
	return &musicShelf{
		mockUpdater: newMockUpdater(), looked: map[uuid.UUID]time.Time{}, pictures: map[uuid.UUID]string{},
		artists: map[string]*metadata.ArtistResult{}, albums: map[string][]metadata.AlbumResult{},
		fails: map[string]error{}, broken: map[string]error{}, chosen: map[string]bool{},
	}
}

// server is an enricher as it is after a start. It has no key for TMDB.
func (m *musicShelf) server() *Enricher {
	e := NewEnricher(func() metadata.Agent { return nil }, m, m, func() []string { return []string{"/music"} },
		slog.New(slog.NewTextHandler(&m.log, nil)))
	e.SetMusicAgentFn(func() metadata.MusicAgent { return m })
	e.SetAlbumCoverByMBIDFn(func() AlbumCoverByMBIDAgent { return m })
	return e
}

// add puts an artist on the shelf, or one of an artist's albums, with a track.
func (m *musicShelf) add(item media.Item, artist *media.Item) *media.Item {
	item.ID, item.Type = uuid.New(), "artist"
	if artist != nil {
		item.Type, item.ParentID = "album", &artist.ID
		track := media.Item{ID: uuid.New(), Type: "track", Title: "Song", ParentID: &item.ID}
		file := media.File{ID: uuid.New(), MediaItemID: track.ID, Status: "active", FilePath: "/music/" + artist.Title + "/" + item.Title + "/01.flac"}
		m.children[artist.ID] = append(m.children[artist.ID], item)
		m.children[item.ID] = []media.Item{track}
		m.items[track.ID], m.files[track.ID] = &track, []media.File{file}
	}
	m.items[item.ID] = &item
	m.order = append(m.order, item.ID)
	return &item
}

// scan has a scan find an album's track.
func (m *musicShelf) scan(t *testing.T, e *Enricher, album *media.Item) {
	t.Helper()
	track := m.children[album.ID][0]
	if err := e.Enrich(context.Background(), &track, &m.files[track.ID][0]); err != nil {
		t.Fatal(err)
	}
}

func (m *musicShelf) GetItem(_ context.Context, id uuid.UUID) (*media.Item, error) {
	if item, ok := m.items[id]; ok {
		item := *item
		return &item, nil
	}
	return nil, media.ErrNotFound
}

func (m *musicShelf) UpdateItemMetadata(_ context.Context, p media.UpdateItemMetadataParams) (*media.Item, error) {
	m.written++
	item := m.items[p.ID]
	item.Title, item.SortTitle, item.Summary, item.Year, item.Genres, item.Tags = p.Title, p.SortTitle, p.Summary, p.Year, p.Genres, p.Tags
	if p.PosterPath != nil {
		item.PosterPath = p.PosterPath
	}
	if p.FanartPath != nil {
		item.FanartPath = p.FanartPath
	}
	return item, nil
}

func (m *musicShelf) ListMusicToLookUp(_ context.Context, limit int32, retryAfter time.Duration) (ids []uuid.UUID, all int, err error) {
	for _, id := range m.order {
		item, ok := m.items[id]
		if at, looked := m.looked[id]; ok && (item.PosterPath != nil && (item.Type == "artist" || item.Summary != nil) || looked && time.Since(at) < retryAfter) {
			continue
		}
		if all++; len(ids) < int(limit) {
			ids = append(ids, id)
		}
	}
	return ids, all, nil
}

func (m *musicShelf) GetEnrichAttemptedAt(_ context.Context, id uuid.UUID) (*time.Time, error) {
	if at, ok := m.looked[id]; ok {
		return &at, nil
	}
	return nil, nil
}

func (m *musicShelf) TouchEnrichAttempt(_ context.Context, id uuid.UUID) error {
	m.looked[id] = time.Now()
	return nil
}

func (m *musicShelf) ForgetEnrichAttempt(_ context.Context, id uuid.UUID) error {
	delete(m.looked, id)
	return nil
}

func (m *musicShelf) ask(what string) error {
	m.asked = append(m.asked, what)
	if err := m.fails[what]; err != nil {
		return err
	}
	return m.down
}

func (m *musicShelf) SearchArtist(_ context.Context, name string) (*metadata.ArtistResult, error) {
	if err := m.ask(name); err != nil {
		return nil, err
	}
	return m.artists[name], nil
}

func (m *musicShelf) SearchAlbums(_ context.Context, _, title string) ([]metadata.AlbumResult, error) {
	if err := m.ask(title); err != nil {
		return nil, err
	}
	return m.albums[title], nil
}

func (m *musicShelf) FrontCoverURL(context.Context, uuid.UUID, uuid.UUID) (string, error) {
	m.archived++
	return m.archive, m.away
}

func (m *musicShelf) ReplacePoster(_ context.Context, id uuid.UUID, url, dir string) (string, error) {
	if err := m.broken[url]; err != nil {
		return "", err
	}
	path := filepath.Join(dir, id.String()+"-poster.jpg")
	m.pictures[id], m.chosen[path] = url, false
	return path, nil
}

func (m *musicShelf) DownloadArtistPoster(ctx context.Context, id uuid.UUID, url, dir string) (string, error) {
	return m.ReplacePoster(ctx, id, url, dir)
}

func (m *musicShelf) ChoosePoster(_ context.Context, id uuid.UUID, picture []byte, dir string) (string, error) {
	path := filepath.Join(dir, id.String()+"-poster.jpg")
	m.pictures[id], m.chosen[path] = string(picture), true
	return path, nil
}

func (m *musicShelf) IsChosen(_ context.Context, path string) bool { return m.chosen[path] }

func (m *musicShelf) ArtFileExists(_ context.Context, path string) bool {
	_, ok := m.chosen[path]
	return ok
}

func (m *musicShelf) DownloadArtFile(_ context.Context, _, path string, _ bool) (string, error) {
	return path, nil
}

var _ MusicStore = (*musicShelf)(nil)

// An error of TheAudioDB doesn't keep an album from the cover that Cover Art Archive has. It
// isn't an answer: the album is looked up again.
func TestEnrichAlbum_ProviderFails(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		album    media.Item
		away     error // Cover Art Archive's
		cover    string
		archived int
	}{
		{"it is away", errors.New("audiodb: HTTP 500"), media.Item{MusicBrainzReleaseGroupID: ptr(uuid.New())}, nil, "archive.jpg", 1},
		{"its key is refused", metadata.ErrKeyRefused, media.Item{MusicBrainzReleaseID: ptr(uuid.New())}, nil, "archive.jpg", 1},
		{"its limit is used up", metadata.ErrBusy, media.Item{MusicBrainzReleaseID: ptr(uuid.New())}, nil, "archive.jpg", 1},
		{"both are away", errors.New("audiodb: HTTP 500"), media.Item{MusicBrainzReleaseID: ptr(uuid.New())}, errors.New("CAA HEAD"), "", 1},
		{"no IDs in the tags", errors.New("audiodb: HTTP 500"), media.Item{}, nil, "", 0},
		{"a cover from the files", errors.New("audiodb: HTTP 500"), media.Item{MusicBrainzReleaseID: ptr(uuid.New()), PosterPath: ptr("own.jpg")}, nil, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMusicShelf()
				m.down, m.archive, m.away = tc.err, "archive.jpg", tc.away
				artist := m.add(media.Item{Title: "Artist", PosterPath: ptr("artist.jpg")}, nil)
				tc.album.Title, tc.album.Genres, tc.album.Year = "Album", []string{"Rock"}, ptr(1994)
				tc.album.Summary = ptr("a description")
				if tc.album.PosterPath != nil {
					tc.album.Summary = nil // or there would be nothing to look up
				}
				album := m.add(tc.album, artist)
				e := m.server()
				m.scan(t, e, album)
				if m.pictures[album.ID] != tc.cover || m.archived != tc.archived {
					t.Errorf("cover %q, Cover Art Archive was asked %d times; want %q and %d", m.pictures[album.ID], m.archived, tc.cover, tc.archived)
				}
				if (album.PosterPath != nil) != (tc.cover != "" || tc.album.PosterPath != nil) {
					t.Errorf("the album has the picture %v", album.PosterPath)
				}
				if (album.Summary == nil) != (tc.album.Summary == nil) || len(album.Genres) != 1 || album.Year == nil {
					t.Errorf("it has lost something that it had: %+v", album)
				}

				// Once there is an answer, that is it.
				m.down, m.away = nil, nil
				m.albums["Album"] = []metadata.AlbumResult{{Name: "Album", Year: 1994, Description: "from there", ThumbURL: "found.jpg"}}
				album.Summary = nil
				time.Sleep(musicTryAgain)
				m.scan(t, e, album)
				if m.pictures[album.ID] != "found.jpg" || album.Summary == nil || *album.Summary != "from there" {
					t.Errorf("it isn't looked up again: cover %q, %+v", m.pictures[album.ID], album)
				}
			})
		})
	}
}

// The tracks of an album don't all ask about it. An answer counts for a month, also after a
// restart and if it was that nothing is known; an error for a minute.
func TestEnrichMusic_HowLongAnAnswerCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMusicShelf()
		album := m.add(media.Item{Title: "Album"}, m.add(media.Item{Title: "Artist"}, nil))
		e := m.server()
		scan := func(when string, want int) {
			t.Helper()
			before := len(m.asked)
			m.scan(t, e, album)
			if got := len(m.asked) - before; got != want {
				t.Errorf("%s: %d lookups, want %d", when, got, want)
			}
		}
		m.down = errors.New("audiodb: HTTP 500")
		scan("the first track", 2)
		scan("the next track", 0)
		time.Sleep(musicTryAgain)
		m.down = metadata.ErrBusy
		scan("after the error", 2)
		time.Sleep(musicTryAgain)
		m.down = nil
		scan("after it was busy", 2)
		time.Sleep(musicTryAgain)
		scan("it knows neither", 0)
		time.Sleep(29 * 24 * time.Hour)
		scan("a month hasn't passed", 0)
		e = m.server()
		scan("after a restart", 0)
		time.Sleep(24 * time.Hour)
		scan("a month later", 2)
		scan("the next track", 0)
		e.Forget(context.Background(), album)
		scan("the album is to be looked up again", 1)
		e.Forget(context.Background(), album)
		e = m.server()
		scan("so it is after a restart", 1)
	})
}

// A cover from the provider goes in the place of the one from the files the first time. Later,
// it is only used if there is none: somebody can have chosen the one that is there.
func TestEnrichAlbum_WhichCoverStays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMusicShelf()
		m.archive = "archive.jpg"
		album := m.add(media.Item{Title: "Album", PosterPath: ptr("files.jpg"), MusicBrainzReleaseID: ptr(uuid.New())},
			m.add(media.Item{Title: "Artist", PosterPath: ptr("artist.jpg")}, nil))
		e := m.server()
		m.scan(t, e, album)
		if m.pictures[album.ID] != "archive.jpg" || *album.PosterPath == "files.jpg" {
			t.Errorf("the album has the cover %q", *album.PosterPath)
		}
		album.PosterPath = ptr("chosen.jpg")
		m.albums["Album"] = []metadata.AlbumResult{{Name: "Album", Description: "from there", ThumbURL: "found.jpg"}}
		time.Sleep(musicRetryAfter)
		m.scan(t, e, album)
		if *album.PosterPath != "chosen.jpg" || album.Summary == nil || m.archived != 1 {
			t.Errorf("after a month: %+v, Cover Art Archive was asked %d times", album, m.archived)
		}
		if err := e.EnrichItem(context.Background(), album.ID); err != nil {
			t.Fatal(err)
		}
		if m.pictures[album.ID] != "found.jpg" || *album.PosterPath == "chosen.jpg" {
			t.Errorf("a refresh by hand left the cover %q", *album.PosterPath)
		}
	})
}

// What an admin has chosen stays: also if the album is only looked up later, as new ones can be for
// hours, and if somebody refreshes the metadata by hand. The rest of what is found is taken.
func TestChooseItemPoster_Stays(t *testing.T) {
	for _, looked := range []bool{false, true} {
		t.Run(fmt.Sprintf("looked up before: %v", looked), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMusicShelf()
				m.albums["Album"] = []metadata.AlbumResult{{Name: "Album", Description: "about the album", ThumbURL: "found.jpg"}}
				m.artists["Artist"] = &metadata.ArtistResult{Name: "Artist", Biography: "about the artist", ThumbURL: "found.jpg"}
				artist := m.add(media.Item{Title: "Artist"}, nil)
				album := m.add(media.Item{Title: "Album", PosterPath: ptr("files.jpg")}, artist)
				e, both := m.server(), []*media.Item{album, artist}
				if looked {
					m.scan(t, e, album)
				}
				for _, item := range both {
					if err := e.ChooseItemPoster(context.Background(), item.ID, []byte("chosen")); err != nil {
						t.Fatal(err)
					}
				}
				check := func(when string) {
					t.Helper()
					for _, item := range both {
						if m.pictures[item.ID] != "chosen" || !strings.HasSuffix(*item.PosterPath, item.ID.String()+"-poster.jpg") {
							t.Errorf("%s, the %s has the picture %q at %s", when, item.Type, m.pictures[item.ID], *item.PosterPath)
						}
					}
				}
				check("at first")
				m.scan(t, e, album)
				if _, err := e.LookUpMusic(context.Background()); err != nil {
					t.Fatal(err)
				}
				check("after a lookup")
				time.Sleep(musicRetryAfter)
				m.scan(t, m.server(), album)
				check("after a month and a restart")
				for _, item := range both {
					item.Summary = nil
					if err := e.EnrichItem(context.Background(), item.ID); err != nil {
						t.Fatal(err)
					}
					if want := "about the " + item.Type; derefStr(item.Summary) != want {
						t.Errorf("a refresh gives the %s the summary %q, want %q", item.Type, derefStr(item.Summary), want)
					}
				}
				check("after a refresh by hand")
			})
		})
	}
}

// Where a picture goes that an admin has chosen. An artist's isn't left with one of the albums, whose
// folder can get another name. An album in two folders has one, not two.
func TestChooseItemPoster_Place(t *testing.T) {
	id := uuid.New()
	own := id.String() + "-poster.jpg"
	for _, tc := range []struct {
		name, kind, file string
		has              string // the picture that the item has
		want             string // the folder
	}{
		{"an album", "album", "Elton John/Blue Moves/01.flac", "", "Elton John/Blue Moves"},
		{"an album in two folders", "album", "Elton John/Blue Moves/CD2/01.flac", "Elton John/Blue Moves/CD1/" + own, "Elton John/Blue Moves/CD1"},
		{"an album whose picture is lost", "album", "Elton John/Blue Moves/CD2/01.flac", "Elton John/Blue Moves/CD3/" + own, "Elton John/Blue Moves/CD2"},
		{"an album with a picture that isn't only its own", "album", "Elton John/Blue Moves/01.flac", "Elton John/poster.jpg", "Elton John/Blue Moves"},
		{"an audiobook in two folders", "audiobook", "Jane Austen/Emma vol 2/01.mp3", "Jane Austen/Emma vol 1/" + own, "Jane Austen/Emma vol 1"},
		{"an artist", "artist", "Elton John/Blue Moves/01.flac", "", "Elton John"},
		{"an artist whose picture lies with an album", "artist", "Elton John/Blue Moves/01.flac", "Elton John/Blue Moves/" + own, "Elton John"},
		{"an artist without folders for the albums", "artist", "Elton John/01.flac", "", "Elton John"},
		{"an artist without any folder", "artist", "01.flac", "", "."},
		{"a show", "show", "Dark (2017)/Season 01/S01E01.mkv", "Dark (2017)/poster.jpg", "Dark (2017)"},
		{"a film", "movie", "Alien (1979)/Alien.mkv", "Alien (1979)/poster.jpg", "Alien (1979)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, root := newMusicShelf(), filepath.FromSlash("/music")
			item := &media.Item{ID: id, Type: tc.kind, Title: tc.name}
			if tc.has != "" {
				item.PosterPath = &tc.has
				if !strings.Contains(tc.name, "lost") {
					m.chosen[filepath.Join(root, filepath.FromSlash(tc.has))] = false
				}
			}
			m.items[id], m.files[id] = item, []media.File{
				{ID: uuid.New(), MediaItemID: id, FilePath: filepath.Join(root, "gone.flac"), Status: "missing"},
				{ID: uuid.New(), MediaItemID: id, FilePath: filepath.Join(root, filepath.FromSlash(tc.file)), Status: "active"},
			}
			if err := m.server().ChooseItemPoster(context.Background(), id, []byte("chosen")); err != nil {
				t.Fatal(err)
			}
			if want := path.Join(tc.want, own); *item.PosterPath != want {
				t.Errorf("it is stored as %s, want %s", *item.PosterPath, want)
			}
		})
	}
}

// A page that has asked for a refresh sees by the album that there was an answer, also if that is
// nothing new, or another picture under the name of the old one.
func TestEnrichAlbum_RefreshIsSeen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		found   []metadata.AlbumResult
		archive string
		want    int // for a refresh by hand
	}{
		{"what is there already", []metadata.AlbumResult{{Name: "Album", Description: "from there"}}, "", 1},
		{"a cover from Cover Art Archive", nil, "archive.jpg", 1},
		{"no answer", nil, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMusicShelf()
			m.albums["Album"], m.archive = tc.found, tc.archive
			album := m.add(media.Item{Title: "Album", Summary: ptr("from there"), MusicBrainzReleaseID: ptr(uuid.New())}, m.add(media.Item{Title: "Artist"}, nil))
			e := m.server()
			for range 2 { // the first time it gets what there is
				m.written = 0
				if err := e.BackfillItem(context.Background(), album.ID); err != nil {
					t.Fatal(err)
				}
			}
			if m.written != 0 {
				t.Errorf("a task has stored the album %d times", m.written)
			}
			if err := e.EnrichItem(context.Background(), album.ID); err != nil || m.written != tc.want {
				t.Errorf("a refresh has stored the album %d times, %v, want %d", m.written, err, tc.want)
			}
		})
	}
}

// What an album or artist has stays if the answer doesn't have it: a plugin may have filled it.
func TestEnrichMusic_KeepsWhatTheAnswerLacks(t *testing.T) {
	m := newMusicShelf()
	has := media.Item{Summary: ptr("s"), Genres: []string{"Rock"}, Tags: []string{"live"}, Year: ptr(1994)}
	artist := has
	artist.Title = "Artist"
	album := has
	album.Title = "Album"
	of := m.add(artist, nil)
	on := m.add(album, of)
	m.artists["Artist"], m.albums["Album"] = &metadata.ArtistResult{Name: "Artist"}, []metadata.AlbumResult{{Name: "Album"}}
	m.scan(t, m.server(), on)
	if len(m.asked) != 2 {
		t.Fatalf("asked about %q", m.asked)
	}
	for _, item := range []*media.Item{of, on} {
		if item.Summary == nil || len(item.Genres) != 1 || len(item.Tags) != 1 || item.Year == nil {
			t.Errorf("the %s has lost something: %+v", item.Type, item)
		}
	}
}

func TestEnrichMusic_Log(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string // the levels of the lines
	}{
		{"the key is refused", fmt.Errorf("audiodb: %w", metadata.ErrKeyRefused), "ERROR"},
		{"the limit is used up", metadata.ErrBusy, ""},
		{"it is away", errors.New("audiodb: HTTP 500"), "WARN WARN WARN WARN WARN WARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMusicShelf()
			m.down = tc.err
			e := m.server()
			for _, name := range []string{"One", "Two", "Three"} {
				m.scan(t, e, m.add(media.Item{Title: name + "'s album"}, m.add(media.Item{Title: name}, nil)))
			}
			var levels []string
			for line := range strings.Lines(m.log.String()) {
				levels = append(levels, strings.TrimPrefix(strings.Fields(line)[1], "level="))
			}
			if got := strings.Join(levels, " "); got != tc.want {
				t.Errorf("the log has the levels %q, want %q:\n%s", got, tc.want, &m.log)
			}
		})
	}
}

func TestLaterPicture(t *testing.T) {
	for _, tc := range []struct {
		err   error
		later bool
	}{
		{nil, false},
		{&artwork.DownloadHTTPError{StatusCode: 404}, false},
		{&artwork.DownloadHTTPError{StatusCode: 403}, false},
		{&artwork.DownloadHTTPError{StatusCode: 429}, true},
		{&artwork.DownloadHTTPError{StatusCode: 503}, true},
		{fmt.Errorf("artwork download: %w", &url.Error{Op: "Get", Err: errors.New("no such host")}), true},
		{fmt.Errorf("artwork read: %w", io.ErrUnexpectedEOF), true},
		{fmt.Errorf("artwork put: %w", fs.ErrPermission), false},
	} {
		if got := laterPicture(tc.err); errors.Is(got, errPictureLater) != tc.later || !tc.later && got != nil {
			t.Errorf("%v: got %v, want later: %v", tc.err, got, tc.later)
		}
	}
}

// The scheduled run asks about what a scan couldn't, and leaves the rest alone.
func TestLookUpMusic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMusicShelf()
		m.archive = "archive.jpg"
		known := m.add(media.Item{Title: "Known"}, nil)
		m.artists["Known"] = &metadata.ArtistResult{Name: "Known", ThumbURL: "known.jpg", Biography: "a biography"}
		complete := m.add(media.Item{Title: "Complete", PosterPath: ptr("p.jpg"), Summary: ptr("s")}, known)
		coverOnly := m.add(media.Item{Title: "Cover only", PosterPath: ptr("files.jpg")}, known)
		m.albums["Cover only"] = []metadata.AlbumResult{{Name: "Cover only", Description: "a description"}}
		tagged := m.add(media.Item{Title: "Tagged", MusicBrainzReleaseID: ptr(uuid.New())}, known)
		unknown := m.add(media.Item{Title: "Unknown"}, known)
		later := m.add(media.Item{Title: "Later"}, known)
		m.albums["Later"] = []metadata.AlbumResult{{Name: "Later", Description: "a description", ThumbURL: "away.jpg"}}
		m.broken["away.jpg"] = &artwork.DownloadHTTPError{StatusCode: 503}
		deleted := m.add(media.Item{Title: "Deleted"}, known)
		delete(m.items, deleted.ID)

		e := m.server()
		run := func(when, want string, asked ...string) {
			t.Helper()
			m.asked = nil
			got, err := e.LookUpMusic(context.Background())
			if err != nil || got != want {
				t.Errorf("%s: %q, %v, want %q", when, got, err, want)
			}
			if !slices.Equal(m.asked, asked) {
				t.Errorf("%s: asked about %q, want %q", when, m.asked, asked)
			}
		}
		run("the first run", "looked_up=5 new=3 failed=1 left=1", "Known", "Cover only", "Tagged", "Unknown", "Later")
		m.order = slices.DeleteFunc(m.order, func(id uuid.UUID) bool { return id == deleted.ID })
		if m.pictures[known.ID] != "known.jpg" || known.Summary == nil || m.pictures[tagged.ID] != "archive.jpg" || coverOnly.Summary == nil ||
			*coverOnly.PosterPath != "files.jpg" || unknown.PosterPath != nil || *complete.PosterPath != "p.jpg" {
			t.Errorf("not what was found: %v", m.pictures)
		}
		if later.Summary == nil || later.PosterPath != nil {
			t.Errorf("the album whose cover is away: %+v", later)
		}
		run("the next run", "looked_up=0 new=0 failed=1 left=1", "Later")
		delete(m.broken, "away.jpg")
		run("the cover is back", "looked_up=1 new=1 failed=0 left=0", "Later")
		run("nothing is left", "looked_up=0 new=0 failed=0 left=0")
		time.Sleep(musicRetryAfter)
		run("a month later", "looked_up=2 new=0 failed=0 left=0", "Tagged", "Unknown")
	})
}

// What can't be looked up doesn't keep the rest from it.
func TestLookUpMusic_WhenItFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMusicShelf()
		for i := range 10 {
			name := fmt.Sprint(i)
			m.add(media.Item{Title: name}, nil)
			if i < 4 {
				m.fails[name] = errors.New("audiodb: invalid character '<'")
			}
		}
		e := m.server()
		run := func(when, want string) {
			t.Helper()
			if got, err := e.LookUpMusic(context.Background()); err != nil || got != want {
				t.Errorf("%s: %q, %v, want %q", when, got, err, want)
			}
		}
		const why = "; stopped: audiodb search artist %q: audiodb: invalid character '<'"
		run("the first run", "looked_up=0 new=0 failed=3 left=10"+fmt.Sprintf(why, "2"))
		run("the next run", "looked_up=6 new=0 failed=4 left=4"+fmt.Sprintf(why, "2"))
		m.fails = nil
		run("they work again", "looked_up=4 new=0 failed=0 left=0")

		m.add(media.Item{Title: "New"}, nil)
		m.add(media.Item{Title: "Newer"}, nil)
		m.down = fmt.Errorf("audiodb: %w", metadata.ErrKeyRefused)
		m.log.Reset()
		run("the key is refused", `looked_up=0 new=0 failed=1 left=2; stopped: audiodb search artist "New": audiodb: the provider refuses the key`)
		run("it still is", `looked_up=0 new=0 failed=1 left=2; stopped: audiodb search artist "Newer": audiodb: the provider refuses the key`)
		if n := strings.Count(m.log.String(), "refuses the key"); n != 1 {
			t.Errorf("the log says so %d times:\n%s", n, &m.log)
		}
	})
}

// slowProvider takes its time, as TheAudioDB's limit has it.
type slowProvider struct {
	*musicShelf
	patient bool
}

func (p *slowProvider) SearchArtist(ctx context.Context, name string) (*metadata.ArtistResult, error) {
	p.patient = metadata.HasPatience(ctx)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(3 * time.Second):
	}
	return p.musicShelf.SearchArtist(ctx, name)
}

func TestLookUpMusic_StopsInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMusicShelf()
		for i := range 1200 {
			m.add(media.Item{Title: fmt.Sprint(i)}, nil)
		}
		e, slow := m.server(), &slowProvider{musicShelf: m}
		e.SetMusicAgentFn(func() metadata.MusicAgent { return slow })
		start := time.Now()
		if got, err := e.LookUpMusic(context.Background()); err != nil || got != "looked_up=500 new=0 failed=0 left=700" {
			t.Errorf("got %q, %v", got, err)
		}
		if took := time.Since(start); took != musicRunTime || !slow.patient {
			t.Errorf("it took %v, and has patience: %v", took, slow.patient)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if got, err := e.LookUpMusic(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the server stops: %q, %v", got, err)
		}
	})
}
