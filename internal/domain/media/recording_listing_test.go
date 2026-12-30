package media

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/itemlabel"
)

// listedItems answers the listing queries of one library: like them, for one
// item type at a time and no more rows than asked for.
type listedItems struct {
	*mockQuerier
	library uuid.UUID
	items   []Item
	asked   []string       // item types, in order
	filters []FilterParams // of the filtered queries
	err     error
}

func (l *listedItems) of(library uuid.UUID, itemType string) []Item {
	l.asked = append(l.asked, itemType)
	var out []Item
	for _, it := range l.items {
		if library == l.library && it.Type == itemType {
			out = append(out, it)
		}
	}
	return out
}
func (l *listedItems) ListMediaItems(_ context.Context, library uuid.UUID, itemType string, limit, offset int32) ([]Item, error) {
	items := l.of(library, itemType)
	items = items[min(int(offset), len(items)):]
	return items[:min(int(limit), len(items))], l.err
}
func (l *listedItems) ListMediaItemsFiltered(ctx context.Context, library uuid.UUID, itemType string, limit, offset int32, f FilterParams) ([]Item, error) {
	l.filters = append(l.filters, f)
	return l.ListMediaItems(ctx, library, itemType, limit, offset)
}
func (l *listedItems) CountMediaItems(_ context.Context, library uuid.UUID, itemType string) (int64, error) {
	return int64(len(l.of(library, itemType))), l.err
}
func (l *listedItems) CountMediaItemsFiltered(ctx context.Context, library uuid.UUID, itemType string, f FilterParams) (int64, error) {
	l.filters = append(l.filters, f)
	return l.CountMediaItems(ctx, library, itemType)
}
func (l *listedItems) ListGenresWithCounts(_ context.Context, library uuid.UUID, itemType string, _ *int, _ itemlabel.Filter) ([]GenreCount, error) {
	if len(l.of(library, itemType)) == 0 {
		return nil, l.err
	}
	return map[string][]GenreCount{"movie": {{"Drama", 2}, {"Western", 1}}, "episode": {{"Comedy", 4}, {"Drama", 3}}}[itemType], l.err
}
func (l *listedItems) ListYearsWithCounts(_ context.Context, library uuid.UUID, itemType string, _ *int, _ itemlabel.Filter) ([]YearCount, error) {
	if len(l.of(library, itemType)) == 0 {
		return nil, l.err
	}
	return map[string][]YearCount{"movie": {{2026, 2}, {1942, 1}}, "episode": {{2026, 3}, {2025, 1}}}[itemType], l.err
}

func TestRecordingListing(t *testing.T) {
	ctx := context.Background()
	day := func(d int) *time.Time { at := aired(d); return &at }
	year := func(y int) *int { return &y }
	rating := func(r float64) *float64 { return &r }
	l := &listedItems{mockQuerier: newMockQuerier(), library: uuid.New()}
	for i, it := range []Item{
		{Type: "movie", Title: "Élan", Year: year(2026), OriginallyAvailableAt: day(3)},
		{Type: "episode", Title: "evening show · S02E05", Year: year(2026), Rating: rating(7.5), OriginallyAvailableAt: day(5)},
		{Type: "movie", Title: "1 Question"},
		{Type: "episode", Title: "Zorro · S01E01", Year: year(1998), Rating: rating(6), OriginallyAvailableAt: day(4)},
		{Type: "movie", Title: "Casablanca", Year: year(1942), Rating: rating(8.5), OriginallyAvailableAt: day(1)},
		{Type: "season", Title: "Not a recording"},
	} {
		it.ID, it.SortTitle, it.CreatedAt = uuid.New(), it.Title, aired(i+1)
		l.items = append(l.items, it)
	}
	const elan, show, quiz, zorro, film = "Élan", "evening show · S02E05", "1 Question", "Zorro · S01E01", "Casablanca"
	svc := NewService(l, l, slog.New(slog.DiscardHandler))
	titles := func(items []Item, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, it := range items {
			out = append(out, it.Title)
		}
		return out
	}
	want := func(what string, got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}

	byTitle := []string{quiz, film, elan, show, zorro}
	want("unfiltered", titles(svc.ListItems(ctx, l.library, RecordingType, 50, 0)), byTitle...)
	for _, tc := range []struct {
		sort      string
		asc, desc []string
	}{
		{"title", byTitle, []string{zorro, show, elan, film, quiz}},
		{"year", []string{film, zorro, elan, show, quiz}, []string{elan, show, zorro, film, quiz}},
		{"rating", []string{zorro, show, film, quiz, elan}, []string{film, show, zorro, quiz, elan}},
		{"created_at", []string{elan, show, quiz, zorro, film}, []string{film, zorro, quiz, show, elan}},
		{"taken_at", []string{film, elan, zorro, show, quiz}, []string{show, zorro, elan, film, quiz}},
		{"artist", []string{film, zorro, elan, show, quiz}, []string{film, zorro, elan, show, quiz}},
	} {
		for _, asc := range []bool{true, false} {
			f, sorted := FilterParams{Sort: tc.sort, SortAsc: asc}, tc.desc
			if asc {
				sorted = tc.asc
			}
			want("by "+tc.sort, titles(svc.ListItemsFiltered(ctx, l.library, RecordingType, 50, 0, f)), sorted...)
			want("second page by "+tc.sort, titles(svc.ListItemsFiltered(ctx, l.library, RecordingType, 2, 2, f)), sorted[2:4]...)
			for i, title := range sorted {
				id := l.items[slices.IndexFunc(l.items, func(it Item) bool { return it.Title == title })].ID
				if p, err := svc.ItemPositionFiltered(ctx, l.library, RecordingType, id, f); err != nil || p != (ListPosition{int64(i), 5}) {
					t.Errorf("position of %q by %s (ascending %v) = %+v, %v; want %d of 5", title, tc.sort, asc, p, err, i)
				}
			}
		}
	}
	want("past the end", titles(svc.ListItems(ctx, l.library, RecordingType, 2, 9)))
	want("another library", titles(svc.ListItems(ctx, uuid.New(), RecordingType, 50, 0)))
	if p, err := svc.ItemPosition(ctx, l.library, RecordingType, l.items[0].ID); err != nil || p != (ListPosition{2, 5}) {
		t.Errorf("position of %q = %+v, %v; want 2 of 5", elan, p, err)
	}
	if _, err := svc.ItemPosition(ctx, l.library, RecordingType, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Errorf("position of an item that isn't listed: %v, want ErrNotFound", err)
	}

	letters, err := svc.ListItemLetters(ctx, l.library, RecordingType, FilterParams{Sort: "created_at"})
	if err != nil || !slices.Equal(letters, []LetterIndex{{"#", 0, 0, 1}, {"C", 1, 1, 1}, {"E", 2, 3, 2}, {"Z", 4, 4, 1}}) {
		t.Errorf("letters = %+v, %v", letters, err)
	}

	// The filters are the queries' own.
	l.filters = nil
	genre := "Drama"
	f := FilterParams{Genre: &genre, Watch: "unwatched", WatchUserID: uuid.New()}
	if n, err := svc.CountItemsFiltered(ctx, l.library, RecordingType, f); err != nil || n != 5 {
		t.Errorf("filtered count = %d, %v", n, err)
	}
	titles(svc.ListItemsFiltered(ctx, l.library, RecordingType, 1, 0, f))
	for _, got := range l.filters {
		if got.Genre != f.Genre || got.Watch != f.Watch || got.WatchUserID != f.WatchUserID {
			t.Errorf("a query was asked with %+v, want the filters %+v", got, f)
		}
	}
	if len(l.filters) != 4 {
		t.Errorf("%d queries, want one per type for the count and for the list", len(l.filters))
	}
	if n, err := svc.CountItems(ctx, l.library, RecordingType); err != nil || n != 5 {
		t.Errorf("count = %d, %v", n, err)
	}
	if g, err := svc.ListGenresWithCounts(ctx, l.library, RecordingType, nil, itemlabel.Filter{}); err != nil ||
		!slices.Equal(g, []GenreCount{{"Comedy", 4}, {"Drama", 5}, {"Western", 1}}) {
		t.Errorf("genres = %+v, %v", g, err)
	}
	if y, err := svc.ListYearsWithCounts(ctx, l.library, RecordingType, nil, itemlabel.Filter{}); err != nil ||
		!slices.Equal(y, []YearCount{{2026, 5}, {2025, 1}, {1942, 1}}) {
		t.Errorf("years = %+v, %v", y, err)
	}

	// Another library is asked for its own type.
	l.asked = nil
	want("films", titles(svc.ListItems(ctx, l.library, "movie", 50, 0)), elan, quiz, film)
	want("asked for", l.asked, "movie")

	l.err = errors.New("db down")
	for what, err := range map[string]error{
		"list":      second(svc.ListItems(ctx, l.library, RecordingType, 50, 0)),
		"filtered":  second(svc.ListItemsFiltered(ctx, l.library, RecordingType, 50, 0, f)),
		"count":     second(svc.CountItems(ctx, l.library, RecordingType)),
		"letters":   second(svc.ListItemLetters(ctx, l.library, RecordingType, f)),
		"position":  second(svc.ItemPosition(ctx, l.library, RecordingType, l.items[0].ID)),
		"genres":    second(svc.ListGenresWithCounts(ctx, l.library, RecordingType, nil, itemlabel.Filter{})),
		"years":     second(svc.ListYearsWithCounts(ctx, l.library, RecordingType, nil, itemlabel.Filter{})),
		"filtered#": second(svc.CountItemsFiltered(ctx, l.library, RecordingType, f)),
	} {
		if !errors.Is(err, l.err) {
			t.Errorf("%s with the database down: %v, want its error", what, err)
		}
	}
}

func second[T any](_ T, err error) error { return err }
