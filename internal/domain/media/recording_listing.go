package media

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"

	"github.com/onscreen/onscreen/internal/itemlabel"
)

// RecordingType is the item type that the listings of a DVR library are asked
// for. No item has it: recordings are movies and stand-alone episodes (see
// Recording), and the listing queries take one type. So a DVR library's listings
// are put together here, each from all of its recordings. Those are hundreds, or
// a few thousand, and not the hundreds of thousands of items that the queries are
// built for.
const RecordingType = "dvr"

// listRecordings returns every recording's item in the library that passes f's
// filters, in f's order.
func (s *Service) listRecordings(ctx context.Context, libraryID uuid.UUID, f FilterParams) ([]Item, error) {
	var out []Item
	for _, itemType := range recordingItemTypes {
		items, err := s.ro.ListMediaItemsFiltered(ctx, libraryID, itemType, math.MaxInt32, 0, f)
		if err != nil {
			return nil, fmt.Errorf("list recordings (%s): %w", itemType, err)
		}
		out = append(out, items...)
	}
	sortRecordings(out, f.Sort, f.SortAsc)
	return out, nil
}

// sortRecordings orders items as the listing queries (ListMediaItemsBy*) order
// theirs: a missing value comes last either way, and ties go by title and ID.
func sortRecordings(items []Item, by string, asc bool) {
	keys := make(map[uuid.UUID]string, len(items))
	for _, it := range items {
		keys[it.ID] = foldTitle(it.SortTitle)
	}
	dir := 1
	if !asc {
		dir = -1
	}
	slices.SortFunc(items, func(a, b Item) int {
		title := strings.Compare(keys[a.ID], keys[b.ID])
		var c int
		switch by {
		case "year":
			c = cmp.Or(comparePtr(a.Year, b.Year, dir, cmp.Compare[int]), title)
		case "rating":
			c = cmp.Or(comparePtr(a.Rating, b.Rating, dir, cmp.Compare[float64]), title)
		case "created_at":
			c = dir * a.CreatedAt.Compare(b.CreatedAt)
		case "taken_at":
			c = cmp.Or(comparePtr(a.OriginallyAvailableAt, b.OriginallyAvailableAt, dir, time.Time.Compare),
				dir*a.CreatedAt.Compare(b.CreatedAt))
		case "artist": // by the parent's title, and these have none
			c = cmp.Or(comparePtr(a.Year, b.Year, 1, cmp.Compare[int]), title)
		default:
			c = dir * title
		}
		return cmp.Or(c, slices.Compare(a.ID[:], b.ID[:]))
	})
}

// comparePtr compares two optional values in direction dir, nil last.
func comparePtr[T any](a, b *T, dir int, compare func(T, T) int) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return dir * compare(*a, *b)
}

// foldTitle is a title as it is sorted: in lower case and without accents.
func foldTitle(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.Is(unicode.Mn, c) {
			return -1
		}
		return unicode.ToLower(c)
	}, norm.NFD.String(s))
}

func (s *Service) listRecordingsPage(ctx context.Context, libraryID uuid.UUID, limit, offset int32, f FilterParams) ([]Item, error) {
	items, err := s.listRecordings(ctx, libraryID, f)
	if err != nil {
		return nil, err
	}
	from := min(max(int(offset), 0), len(items))
	return items[from:min(from+max(int(limit), 0), len(items))], nil
}

func (s *Service) recordingPosition(ctx context.Context, libraryID, itemID uuid.UUID, f FilterParams) (ListPosition, error) {
	items, err := s.listRecordings(ctx, libraryID, f)
	if err != nil {
		return ListPosition{}, err
	}
	i := slices.IndexFunc(items, func(it Item) bool { return it.ID == itemID })
	if i < 0 {
		return ListPosition{}, ErrNotFound
	}
	return ListPosition{Offset: int64(i), Total: int64(len(items))}, nil
}

// recordingLetters is the listing's A-Z index in title order (see LetterIndex).
func (s *Service) recordingLetters(ctx context.Context, libraryID uuid.UUID, f FilterParams) ([]LetterIndex, error) {
	f.Sort, f.SortAsc = "title", true
	items, err := s.listRecordings(ctx, libraryID, f)
	if err != nil {
		return nil, err
	}
	out := []LetterIndex{}
	for row, it := range items {
		letter := "#"
		if t := foldTitle(it.SortTitle); t != "" && t[0] >= 'a' && t[0] <= 'z' {
			letter = strings.ToUpper(t[:1])
		}
		i := slices.IndexFunc(out, func(l LetterIndex) bool { return l.Letter == letter })
		if i < 0 {
			i = len(out)
			out = append(out, LetterIndex{Letter: letter, FirstRow: int64(row)})
		}
		out[i].LastRow = int64(row)
		out[i].Count++
	}
	return out, nil
}

// countRecordings adds up a count over the types that recordings have.
func countRecordings(count func(itemType string) (int64, error)) (int64, error) {
	var total int64
	for _, itemType := range recordingItemTypes {
		n, err := count(itemType)
		if err != nil {
			return 0, fmt.Errorf("count recordings (%s): %w", itemType, err)
		}
		total += n
	}
	return total, nil
}

func (s *Service) recordingGenres(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) ([]GenreCount, error) {
	var out []GenreCount
	for _, itemType := range recordingItemTypes {
		rows, err := s.ro.ListGenresWithCounts(ctx, libraryID, itemType, maxRatingRank, labels)
		if err != nil {
			return nil, fmt.Errorf("list genres of recordings (%s): %w", itemType, err)
		}
		for _, row := range rows {
			if i := slices.IndexFunc(out, func(g GenreCount) bool { return g.Genre == row.Genre }); i >= 0 {
				out[i].Count += row.Count
			} else {
				out = append(out, row)
			}
		}
	}
	slices.SortFunc(out, func(a, b GenreCount) int { return strings.Compare(a.Genre, b.Genre) })
	return out, nil
}

func (s *Service) recordingYears(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) ([]YearCount, error) {
	var out []YearCount
	for _, itemType := range recordingItemTypes {
		rows, err := s.ro.ListYearsWithCounts(ctx, libraryID, itemType, maxRatingRank, labels)
		if err != nil {
			return nil, fmt.Errorf("list years of recordings (%s): %w", itemType, err)
		}
		for _, row := range rows {
			if i := slices.IndexFunc(out, func(y YearCount) bool { return y.Year == row.Year }); i >= 0 {
				out[i].Count += row.Count
			} else {
				out = append(out, row)
			}
		}
	}
	slices.SortFunc(out, func(a, b YearCount) int { return cmp.Compare(b.Year, a.Year) })
	return out, nil
}
