package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// tagShelf is an album with its songs. A value is "1976 Rock+Pop", with "-" for none and "!"
// after what an admin has entered.
type tagShelf struct {
	*mockQuerier
	mu            sync.Mutex
	album         uuid.UUID
	songs         []uuid.UUID
	albumWrites   int
	err           error
	song, get, ls bool // where err comes up, if not when the album is written
}

func newTagShelf(album string, songs ...string) *tagShelf {
	q := &tagShelf{mockQuerier: newMockQuerier(), album: uuid.New()}
	q.items[q.album] = taggedItem(q.album, "album", nil, album)
	for _, song := range songs {
		id := uuid.New()
		q.songs, q.items[id] = append(q.songs, id), taggedItem(id, "track", &q.album, song)
	}
	return q
}

func taggedItem(id uuid.UUID, kind string, parent *uuid.UUID, value string) Item {
	item := Item{ID: id, Type: kind, ParentID: parent}
	year, genres, _ := strings.Cut(value, " ")
	if strings.HasSuffix(year, "!") {
		item.LockedFields = append(item.LockedFields, FieldYear)
	}
	if strings.HasSuffix(genres, "!") {
		item.LockedFields = append(item.LockedFields, FieldGenres)
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(year, "!")); err == nil {
		item.Year = &n
	}
	if genres != "-" {
		item.Genres = strings.Split(strings.TrimSuffix(genres, "!"), "+")
	}
	return item
}

func (q *tagShelf) value(id uuid.UUID) string {
	item := q.items[id]
	year, genres := "-", "-"
	if item.Year != nil {
		year = strconv.Itoa(*item.Year)
	}
	if len(item.Genres) > 0 {
		genres = strings.Join(item.Genres, "+")
	}
	return year + " " + genres
}

func (q *tagShelf) GetMediaItem(ctx context.Context, id uuid.UUID) (Item, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.get {
		return Item{}, q.err
	}
	return q.mockQuerier.GetMediaItem(ctx, id)
}

func (q *tagShelf) ListMediaItemChildren(context.Context, uuid.UUID) (songs []Item, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ls {
		return nil, q.err
	}
	for _, id := range q.songs {
		songs = append(songs, q.items[id])
	}
	return songs, nil
}

func (q *tagShelf) SetYearAndGenres(_ context.Context, id uuid.UUID, year *int, genres []string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil && !q.get && !q.ls && q.song == (id != q.album) {
		return q.err
	}
	item := q.items[id]
	if year != nil {
		item.Year = year
	}
	if genres != nil {
		item.Genres = genres
	}
	q.items[id] = item
	if id == q.album {
		q.albumWrites++
	}
	return nil
}

// correct gives a song other values, where "-" is for what stays, and says whether the album has
// another year now.
func (q *tagShelf) correct(svc *Service, song int, value string) (redated *Item, err error) {
	to := taggedItem(uuid.Nil, "track", nil, value)
	q.mu.Lock()
	was := q.items[q.songs[song]]
	q.mu.Unlock()
	return svc.CorrectSong(context.Background(), &was, to.Year, to.Genres)
}

// An album has the year and genres of its songs, and keeps what it has from somewhere else.
func TestCorrectSong(t *testing.T) {
	const old, now = "2014 Pop", "1976 Rock"
	for _, tc := range []struct {
		name, album string
		songs, to   []string // to: one song after the other, "" for one that isn't corrected
		want        string   // the album's
		redated     bool
		writes      int // of the album
	}{
		{"all songs", old, []string{old, old, old}, []string{now, now, now}, now, true, 1},
		{"not all songs", old, []string{old, old, old}, []string{now, "", now}, old, false, 0},
		{"another year only", old, []string{old, old}, []string{"1976 -", "1976 -"}, "1976 Pop", true, 1},
		{"other genres only", old, []string{old, old}, []string{"- Rock+Soul", "- Rock+Soul"}, "2014 Rock+Soul", false, 1},
		{"each had its own", old, []string{old, "1999 Disco", "1998 Funk"}, []string{now, now, now}, now, true, 2},
		{"a year for each", old, []string{old, old, old}, []string{"1974 -", "1975 -", "1976 -"}, old, false, 0},
		{"genres for each", old, []string{old, old, old}, []string{"- Rock+Soul", "- Rock", "- Rock"}, "2014 Rock", false, 1},
		{"other genres for each", old, []string{old, old, old}, []string{"- Rock", "- Soul", "- Funk"}, "2014 Rock", false, 1},
		{"genres for each, and one has the old ones", old, []string{old, old, old}, []string{"- Rock", "- Rock", ""}, old, false, 0},
		{"it has none", "- -", []string{"- -", "- -"}, []string{now, now}, now, true, 1},
		{"it has none, and the songs had some", "- -", []string{old, old}, []string{now, now}, now, true, 2},
		{"it has them already", now, []string{old, old}, []string{now, now}, now, false, 0},
		{"it has others", "1977 Art Rock", []string{old, old}, []string{now, now}, "1977 Art Rock", false, 0},
		{"it has another year", "1977 Pop", []string{old, old}, []string{now, now}, "1977 Rock", false, 1},
		{"its year is edited", "2014! Pop", []string{old, old}, []string{now, now}, "2014 Rock", false, 1},
		{"its genres are edited", "2014 Pop!", []string{old, old}, []string{now, now}, "1976 Pop", true, 1},
		{"a song is edited", old, []string{old, "1999! Mine!", old}, []string{now, "", now}, now, true, 1},
		{"a song is edited, and has the old ones", old, []string{old, "2014! Pop!", old}, []string{now, "", now}, now, true, 1},
		{"a song has none", old, []string{old, "- -"}, []string{now, ""}, now, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := newTagShelf(tc.album, tc.songs...)
			svc := NewService(q, q, slog.New(slog.DiscardHandler))
			var redated *Item
			for i, value := range tc.to {
				if value == "" {
					continue
				}
				was, err := q.correct(svc, i, value)
				if err != nil {
					t.Fatal(err)
				}
				if was != nil {
					if redated != nil {
						t.Error("the album had to get its year twice")
					}
					redated = was
				}
				if year, genres, _ := strings.Cut(value, " "); year != "-" && !strings.HasPrefix(q.value(q.songs[i]), year+" ") || genres != "-" && !strings.HasSuffix(q.value(q.songs[i]), " "+genres) {
					t.Errorf("song %d has %q, want %q", i+1, q.value(q.songs[i]), value)
				}
			}
			if got := q.value(q.album); got != tc.want {
				t.Errorf("the album has %q, want %q", got, tc.want)
			}
			if (redated != nil) != tc.redated || redated != nil && valueOr(redated.Year, 0) == *q.items[q.album].Year {
				t.Errorf("the album was %+v, want one with its old year: %v", redated, tc.redated)
			}
			if q.albumWrites != tc.writes {
				t.Errorf("the album was written %d times, want %d", q.albumWrites, tc.writes)
			}
		})
	}
}

// The album had the year of its songs, and somebody has looked it up since. That is the one that
// counts, until the songs get another year.
func TestCorrectSong_LookedUpSince(t *testing.T) {
	q := newTagShelf("2014 Pop", "2014 Pop")
	svc := NewService(q, q, slog.New(slog.DiscardHandler))
	want := func(after, album string) {
		t.Helper()
		if _, err := q.correct(svc, 0, after); err != nil {
			t.Fatal(err)
		}
		if got := q.value(q.album); got != album {
			t.Errorf("after %q, the album has %q, want %q", after, got, album)
		}
	}
	want("1976 Rock", "1976 Rock")
	q.items[q.album] = taggedItem(q.album, "album", nil, "2014 Pop")
	want("- Soul", "2014 Soul")
	want("1977 -", "1977 Soul")
}

// Somebody corrects a song, and takes that back. The album was right all the time.
func TestCorrectSong_ThereAndBack(t *testing.T) {
	q := newTagShelf("2014 Pop", "2014 Pop", "2014 Pop")
	svc := NewService(q, q, slog.New(slog.DiscardHandler))
	for _, value := range []string{"1976 Rock", "2014 Pop"} {
		if redated, err := q.correct(svc, 0, value); redated != nil || err != nil {
			t.Errorf("%s: got %v, %v", value, redated, err)
		}
	}
	if got := q.value(q.album); got != "2014 Pop" || q.albumWrites > 0 {
		t.Errorf("the album has %q, and was written %d times", got, q.albumWrites)
	}
}

// The files of an album are read side by side.
func TestCorrectSong_AtOnce(t *testing.T) {
	for range 50 {
		q := newTagShelf("2014 Pop", slices.Repeat([]string{"2014 Pop", "1999 Disco"}, 8)...)
		svc := NewService(q, q, slog.New(slog.DiscardHandler))
		var wg sync.WaitGroup
		for i := range q.songs {
			wg.Go(func() {
				if _, err := q.correct(svc, i, "1976 Rock"); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if got := q.value(q.album); got != "1976 Rock" {
			t.Fatalf("the album has %q", got)
		}
	}
}

func TestCorrectSong_DatabaseIsAway(t *testing.T) {
	for name, at := range map[string]func(q *tagShelf){
		"the song": func(q *tagShelf) { q.song = true }, "the album": func(*tagShelf) {},
		"read": func(q *tagShelf) { q.get = true }, "list": func(q *tagShelf) { q.ls = true },
	} {
		t.Run(name, func(t *testing.T) {
			q := newTagShelf("2014 Pop", "2014 Pop")
			q.err = errors.New("connection lost")
			at(q)
			if was, err := q.correct(NewService(q, q, slog.New(slog.DiscardHandler)), 0, "1976 Rock"); !errors.Is(err, q.err) || was != nil {
				t.Errorf("got %v, %v, want the error", was, err)
			}
			if got := q.value(q.album); got != "2014 Pop" {
				t.Errorf("the album has %q", got)
			}
		})
	}
	// A song without an album is only corrected.
	q := newTagShelf("2014 Pop", "2014 Pop")
	song := taggedItem(q.songs[0], "track", nil, "2014 Pop")
	year := 1976
	if was, err := NewService(q, q, nil).CorrectSong(context.Background(), &song, &year, nil); was != nil || err != nil {
		t.Error(was, err)
	}
	if got := fmt.Sprint(q.value(q.songs[0]), ", ", q.value(q.album)); got != "1976 Pop, 2014 Pop" {
		t.Errorf("got %q", got)
	}
}
