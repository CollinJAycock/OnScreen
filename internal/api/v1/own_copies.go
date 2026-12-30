package v1

import (
	"bytes"
	"cmp"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// copiesByTMDB groups titles by their TMDB id. Of the copies of one, this server's
// own come first, and then the lowest id, so a link leads to the same one each time.
// A linked server says itself which TMDB id its titles have.
func copiesByTMDB(rows []gen.ListMediaItemsByTMDBIDsRow) map[int32][]uuid.UUID {
	rows = slices.Clone(rows)
	rank := map[bool]int{false: 0, true: 1}
	slices.SortFunc(rows, func(a, b gen.ListMediaItemsByTMDBIDsRow) int {
		return cmp.Or(cmp.Compare(rank[a.Linked], rank[b.Linked]), bytes.Compare(a.ID[:], b.ID[:]))
	})
	out := make(map[int32][]uuid.UUID, len(rows))
	for _, r := range rows {
		if r.TmdbID != nil {
			out[*r.TmdbID] = append(out[*r.TmdbID], r.ID)
		}
	}
	return out
}
