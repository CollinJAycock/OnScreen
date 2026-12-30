package v1

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// A linked server can give its titles any TMDB id, and so an id that comes first.
// Links from Discover, Upcoming and film series still lead to this server's own.
func TestCopiesByTMDB_OwnFirst(t *testing.T) {
	id := func(b byte) uuid.UUID { return uuid.UUID{0: b} }
	film, other := int32(949), int32(1)
	rows := []gen.ListMediaItemsByTMDBIDsRow{
		{ID: id(1), TmdbID: &film, Linked: true}, {ID: id(9), TmdbID: &film}, {ID: id(5), TmdbID: &film}, {ID: id(2), TmdbID: &film, Linked: true},
		{ID: id(3), TmdbID: &other, Linked: true}, {ID: id(4)},
	}
	for range 2 {
		got := copiesByTMDB(rows)
		if want := []uuid.UUID{id(5), id(9), id(1), id(2)}; !slices.Equal(got[film], want) {
			t.Errorf("copies = %v, want %v", got[film], want)
		}
		if len(got) != 2 || len(got[other]) != 1 {
			t.Errorf("got %v, want the two films with an id", got)
		}
		slices.Reverse(rows) // the database gives them in any order
	}
}
