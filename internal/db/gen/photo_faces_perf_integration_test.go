//go:build integration

package gen

import (
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/testdb"
)

// oldListPhotoPersonSuggestions is the face-driven shape the anchor-driven
// ListPhotoPersonSuggestions replaced, verbatim, kept as the reference the
// rewrite must agree with.
const oldListPhotoPersonSuggestions = `-- name: ListPhotoPersonSuggestions :many
WITH anchors AS (
    SELECT COALESCE(pm.taken_at, mi.created_at) AS t
    FROM photo_faces pf
    JOIN media_items mi ON mi.id = pf.item_id
    LEFT JOIN photo_metadata pm ON pm.item_id = mi.id
    WHERE pf.person_id = $2::uuid AND mi.deleted_at IS NULL
    ORDER BY 1 DESC
    LIMIT 500
)
SELECT f.id, f.item_id, f.x, f.y, f.w, f.h, f.score,
       (SELECT COUNT(*) FROM photo_faces f2 WHERE f2.item_id = f.item_id)::bigint AS faces_on_photo
FROM photo_faces f
JOIN media_items mi ON mi.id = f.item_id
LEFT JOIN photo_metadata pm ON pm.item_id = mi.id
WHERE f.library_id = $1::uuid
  AND f.person_id IS NULL
  AND mi.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM photo_faces f3 WHERE f3.item_id = f.item_id AND f3.person_id = $2::uuid)
  AND EXISTS (
      SELECT 1 FROM anchors a
      WHERE COALESCE(pm.taken_at, mi.created_at) BETWEEN a.t - interval '12 hours' AND a.t + interval '12 hours'
  )
  AND ($3::int IS NULL
       OR content_rating_rank(mi.content_rating) <= $3::int)
  AND media_item_labels_permitted(mi.labels, mi.parent_id, $4::text[], $5::text[])
ORDER BY faces_on_photo ASC, f.w * f.h DESC, f.id
LIMIT $6::int
`

// TestPhotoFaceQueries_Integration: person suggestions start from the
// person's photo times (index range scans of the photo timeline) and return
// exactly what the face-driven query did, and the unnamed-faces strip reads
// idx_photo_faces_unnamed_area in order instead of sorting every unnamed
// face in the library.
func TestPhotoFaceQueries_Integration(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	q := New(pool)
	lib, err := q.CreateLibrary(ctx, CreateLibraryParams{
		Name: "Photos", Type: "photo", ScanPaths: []string{"/srv/photos"}, Agent: "tmdb", Language: "en",
		ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(7, 73))
	base := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	var people []uuid.UUID
	for _, name := range []string{"Alice", "Bob", "Cleo"} {
		p, err := q.FindOrCreatePhotoPerson(ctx, FindOrCreatePhotoPersonParams{LibraryID: lib.ID, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		people = append(people, p.ID)
	}
	ratings := []string{"", "G", "PG", "R"}
	for i := range 600 {
		title := fmt.Sprintf("IMG %04d", i)
		id, err := q.CreatePhotoItem(ctx, CreatePhotoItemParams{LibraryID: lib.ID, Title: title, SortTitle: title})
		if err != nil {
			t.Fatal(err)
		}
		if r := ratings[rng.IntN(len(ratings))]; r != "" {
			if _, err := pool.Exec(ctx, "UPDATE media_items SET content_rating = $2 WHERE id = $1", id, r); err != nil {
				t.Fatal(err)
			}
		}
		// Most photos dated over ~90 days in bursts; some undated (they fall
		// back to created_at, now); a few deleted.
		if rng.IntN(10) > 0 {
			taken := base.Add(time.Duration(rng.IntN(90*24)) * time.Hour).Add(time.Duration(rng.IntN(3600)) * time.Second)
			if err := q.UpsertPhotoMetadata(ctx, UpsertPhotoMetadataParams{ItemID: id, TakenAt: pgtype.Timestamptz{Time: taken, Valid: true}}); err != nil {
				t.Fatal(err)
			}
		}
		if rng.IntN(25) == 0 {
			if _, err := pool.Exec(ctx, "UPDATE media_items SET deleted_at = NOW() WHERE id = $1", id); err != nil {
				t.Fatal(err)
			}
		}
		for range rng.IntN(4) {
			w, h := 0.05+rng.Float32()*0.3, 0.05+rng.Float32()*0.3
			f, err := q.CreatePhotoFace(ctx, CreatePhotoFaceParams{
				ItemID: id, LibraryID: lib.ID, X: 0.1, Y: 0.1, W: w, H: h, Score: rng.Float32() * 10, Source: "auto",
			})
			if err != nil {
				t.Fatal(err)
			}
			if rng.IntN(8) == 0 {
				if err := q.SetPhotoFacePerson(ctx, SetPhotoFacePersonParams{
					ID: f.ID, PersonID: pgtype.UUID{Bytes: people[rng.IntN(len(people))], Valid: true},
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if _, err := pool.Exec(ctx, "ANALYZE media_items; ANALYZE photo_faces; ANALYZE photo_metadata"); err != nil {
		t.Fatal(err)
	}

	pg := int32(1)
	for _, person := range people {
		for _, cap := range []*int32{nil, &pg} {
			arg := ListPhotoPersonSuggestionsParams{LibraryID: lib.ID, PersonID: person, MaxRatingRank: cap, Lim: 1000}
			got, err := q.ListPhotoPersonSuggestions(ctx, arg)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := pool.Query(ctx, oldListPhotoPersonSuggestions,
				arg.LibraryID, arg.PersonID, arg.MaxRatingRank, arg.BlockedLabels, arg.AllowedLabels, arg.Lim)
			if err != nil {
				t.Fatal(err)
			}
			var want []ListPhotoPersonSuggestionsRow
			for rows.Next() {
				var r ListPhotoPersonSuggestionsRow
				if err := rows.Scan(&r.ID, &r.ItemID, &r.X, &r.Y, &r.W, &r.H, &r.Score, &r.FacesOnPhoto); err != nil {
					t.Fatal(err)
				}
				want = append(want, r)
			}
			rows.Close()
			if len(want) == 0 {
				t.Fatalf("person %v cap %v: the reference query found no suggestions; the fixture is too sparse", person, cap)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("person %v cap %v: rewrite returned %d suggestions, the reference %d (or a different order)",
					person, cap, len(got), len(want))
			}
		}
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	plan := explainPlans(t, conn.Conn(), listPhotoPersonSuggestions,
		lib.ID, people[0], nil, nil, nil, int32(50))
	if strings.Count(plan, "idx_media_items_photo_timeline") != 2 {
		t.Errorf("suggestions should range-scan the photo timeline per merged window; plans:\n%s", plan)
	}
	plan = explainPlans(t, conn.Conn(), listUnnamedPhotoFaces,
		lib.ID, int32(50), int32(0), nil, nil, nil)
	if strings.Count(plan, "idx_photo_faces_unnamed_area") != 2 || strings.Contains(plan, "Sort Key") {
		t.Errorf("the unnamed-faces strip should read idx_photo_faces_unnamed_area in order, unsorted; plans:\n%s", plan)
	}
}
