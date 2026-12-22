//go:build integration

package v1

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

// ListVisibleEventCollectionIDs against a real Postgres: an event folder is
// visible to a restricted viewer only when it holds a live clip that passes
// their rating ceiling and label restriction. Home videos are usually
// unrated, the most restrictive rank, so a ceiling hides those folders.
func TestListVisibleEventCollectionIDs_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	l, err := q.CreateLibrary(ctx, gen.CreateLibraryParams{
		Name: "ev-home-" + uuid.NewString()[:8], Type: "home_video", ScanPaths: []string{"/tmp/ev"},
		Agent: "none", Language: "en", ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	lib := pgtype.UUID{Bytes: l.ID, Valid: true}
	clip := func(title string, rating *string, labels ...string) uuid.UUID {
		row, err := q.CreateMediaItem(ctx, gen.CreateMediaItemParams{
			LibraryID: l.ID, Type: "home_video", Title: title, SortTitle: strings.ToLower(title),
			ContentRating: rating, Genres: []string{}, Tags: []string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(labels) > 0 {
			if _, err := q.SetMediaItemLabels(ctx, gen.SetMediaItemLabelsParams{ID: row.ID, Labels: labels}); err != nil {
				t.Fatal(err)
			}
		}
		return row.ID
	}
	folder := func(name string, members ...uuid.UUID) uuid.UUID {
		c, err := q.UpsertEventCollection(ctx, gen.UpsertEventCollectionParams{LibraryID: lib, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if _, err := q.AddCollectionItem(ctx, gen.AddCollectionItemParams{CollectionID: c.ID, MediaItemID: m}); err != nil {
				t.Fatal(err)
			}
		}
		return c.ID
	}
	g := "G"
	private := clip("Surgery day", nil, "private") // unrated + labelled
	beach := clip("Sandcastle", &g)
	gone := clip("Deleted clip", &g)
	if err := q.SoftDeleteMediaItem(ctx, gone); err != nil {
		t.Fatal(err)
	}
	surgery := folder("2024-03 Mom surgery", private)
	beachDay := folder("2024-07 Beach", beach)
	_ = folder("2023 Old", gone)

	list := func(arg gen.ListVisibleEventCollectionIDsParams) []uuid.UUID {
		t.Helper()
		ids, err := q.ListVisibleEventCollectionIDs(ctx, arg)
		if err != nil {
			t.Fatal(err)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
		return ids
	}
	want := func(name string, got []uuid.UUID, ids ...uuid.UUID) {
		t.Helper()
		sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
		if len(got) != len(ids) {
			t.Fatalf("%s: got %v, want %v", name, got, ids)
		}
		for i := range ids {
			if got[i] != ids[i] {
				t.Fatalf("%s: got %v, want %v", name, got, ids)
			}
		}
	}

	want("no restriction", list(gen.ListVisibleEventCollectionIDsParams{LibraryID: lib}), surgery, beachDay)
	want("PG ceiling (unrated clip hidden)",
		list(gen.ListVisibleEventCollectionIDsParams{LibraryID: lib, MaxRatingRank: maxRatingRankFromClaims("PG")}), beachDay)
	want("blocked private",
		list(gen.ListVisibleEventCollectionIDsParams{LibraryID: lib, BlockedLabels: []string{"private"}}), beachDay)
	want("allowed private",
		list(gen.ListVisibleEventCollectionIDsParams{LibraryID: lib, AllowedLabels: []string{"private"}}), surgery)
	want("another library",
		list(gen.ListVisibleEventCollectionIDsParams{LibraryID: pgtype.UUID{Bytes: uuid.New(), Valid: true}}))
	want("every library", list(gen.ListVisibleEventCollectionIDsParams{BlockedLabels: []string{"private"}}), beachDay)
}
