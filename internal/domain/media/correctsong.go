package media

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// A song has the year and the genres of its tags. An album has those of its songs, or what was
// looked up for it, or what an admin has entered. When somebody corrects the tags, only the
// first of these changes with them.

// formerTags are the years and genres that the songs of an album had before their tags were
// corrected. An album that has them too has them from its songs.
type formerTags struct {
	mu     sync.Mutex
	years  map[int]bool    // with 0 for none
	genres map[string]bool // by genreKey, with "" for none
}

func genreKey(genres []string) string { return strings.Join(genres, "\x00") }

// CorrectSong gives a song the year and the genres that are in its tags now. nil is for what
// stays. If its album had them from its songs, it follows: it gets the year once all of them have
// the same, as they can have several, and the genres of most of them once none has the old ones.
// If the album has another year now, it is returned as it was.
//
// The songs of an album can be corrected in several scans. So the service keeps what they had,
// until the server ends.
func (s *Service) CorrectSong(ctx context.Context, song *Item, year *int, genres []string) (redated *Item, err error) {
	if err := s.rw.SetYearAndGenres(ctx, song.ID, year, genres); err != nil {
		return nil, fmt.Errorf("correct song %s: %w", song.ID, err)
	}
	if song.ParentID == nil {
		return nil, nil
	}
	v, _ := s.formerTags.LoadOrStore(*song.ParentID, &formerTags{years: map[int]bool{0: true}, genres: map[string]bool{"": true}})
	had := v.(*formerTags)
	had.mu.Lock() // the last song has to see that the others are corrected
	defer had.mu.Unlock()

	album, err := s.rw.GetMediaItem(ctx, *song.ParentID)
	if err != nil {
		return nil, fmt.Errorf("get the album of song %s: %w", song.ID, mapNotFound(err))
	}
	if year != nil {
		had.years[valueOr(song.Year, 0)] = true
		if !had.years[valueOr(album.Year, 0)] || slices.Contains(album.LockedFields, FieldYear) {
			year = nil
		}
	}
	if genres != nil {
		had.genres[genreKey(song.Genres)] = true
		if !had.genres[genreKey(album.Genres)] || slices.Contains(album.LockedFields, FieldGenres) {
			genres = nil
		}
	}
	if year == nil && genres == nil {
		return nil, nil
	}
	songs, err := s.rw.ListMediaItemChildren(ctx, album.ID)
	if err != nil {
		return nil, fmt.Errorf("list the songs of album %s: %w", album.ID, err)
	}
	if year != nil {
		if year = yearOfAll(songs); year != nil && album.Year != nil && *year == *album.Year {
			year = nil
		}
	}
	if genres != nil {
		genres = genresInstead(songs, album.Genres)
	}
	if year == nil && genres == nil {
		return nil, nil
	}
	if err := s.rw.SetYearAndGenres(ctx, album.ID, year, genres); err != nil {
		return nil, fmt.Errorf("correct album %s: %w", album.ID, err)
	}
	s.logger.InfoContext(ctx, "the tags of an album's songs were corrected; it has their year or genres now", "album_id", album.ID,
		"title", album.Title, "had_year", valueOr(album.Year, 0), "year", valueOr(year, 0), "had_genres", album.Genres, "genres", genres)
	if year == nil {
		return nil, nil
	}
	return &album, nil
}

// yearOfAll returns the year that all these songs have, or nil. What an admin has entered isn't
// from the tags, and a song without a year says nothing.
func yearOfAll(songs []Item) (year *int) {
	for i := range songs {
		switch song := &songs[i]; {
		case song.Year == nil || slices.Contains(song.LockedFields, FieldYear):
		case year != nil && *year != *song.Year:
			return nil
		default:
			year = song.Year
		}
	}
	return year
}

// genresInstead returns the genres that most of these songs have, or nil if one of them still has
// the old ones.
func genresInstead(songs []Item, old []string) (genres []string) {
	count := map[string]int{}
	for i := range songs {
		song := &songs[i]
		if len(song.Genres) == 0 || slices.Contains(song.LockedFields, FieldGenres) {
			continue
		}
		if slices.Equal(song.Genres, old) {
			return nil
		}
		key := genreKey(song.Genres)
		if count[key]++; count[key] > count[genreKey(genres)] {
			genres = song.Genres
		}
	}
	return genres
}
