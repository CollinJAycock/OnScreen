//go:build integration

// The scoped dedupe and cleanup queries a directory scan runs (instead of
// the library-wide passes), and the hash-joinable collab-artist query,
// against a real Postgres through the production media adapter.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_DirScanScope
package main

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/testdb"
)

type scopeFixture struct {
	t    *testing.T
	pool *pgxpool.Pool
	lib  uuid.UUID
}

func newScopeFixture(t *testing.T, pool *pgxpool.Pool, typ string) *scopeFixture {
	t.Helper()
	lib, err := gen.New(pool).CreateLibrary(context.Background(), gen.CreateLibraryParams{
		Name: typ + "-" + uuid.NewString()[:6], Type: typ, ScanPaths: []string{"/media/" + typ},
		Agent: "tmdb", Language: "en", ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("create library: %v", err)
	}
	return &scopeFixture{t: t, pool: pool, lib: lib.ID}
}

// item inserts a live item; tmdb > 0 marks it enriched.
func (f *scopeFixture) item(typ, title string, parent *uuid.UUID, tmdb int) uuid.UUID {
	f.t.Helper()
	var tm *int
	if tmdb > 0 {
		tm = &tmdb
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `
		INSERT INTO media_items (library_id, type, title, sort_title, parent_id, tmdb_id)
		VALUES ($1, $2, $3, $3, $4, $5) RETURNING id`, f.lib, typ, title, parent, tm).Scan(&id); err != nil {
		f.t.Fatalf("insert %s %q: %v", typ, title, err)
	}
	return id
}

func (f *scopeFixture) file(itemID uuid.UUID) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `
		INSERT INTO media_files (media_item_id, file_path, file_size) VALUES ($1, $2, 1)`,
		itemID, "/media/"+uuid.NewString()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *scopeFixture) live(id uuid.UUID) bool {
	f.t.Helper()
	var deleted bool
	if err := f.pool.QueryRow(context.Background(),
		`SELECT deleted_at IS NOT NULL FROM media_items WHERE id = $1`, id).Scan(&deleted); err != nil {
		f.t.Fatal(err)
	}
	return !deleted
}

func pairLosers(ps []media.DuplicatePair) []uuid.UUID {
	out := make([]uuid.UUID, len(ps))
	for i, p := range ps {
		out[i] = p.LoserID
	}
	slices.SortFunc(out, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	return out
}

func TestIntegration_DirScanScope_TopLevelDedupe(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	a := &mediaAdapter{q: gen.New(pool)}
	f := newScopeFixture(t, pool, "show")

	office := f.item("show", "The Office", nil, 2316)
	officeDup := f.item("show", "Office", nil, 0)
	season := f.item("season", "Season 1", &officeDup, 0)
	episode := f.item("episode", "Pilot", &season, 0)
	lost := f.item("show", "Lost", nil, 4607)
	lostDup := f.item("show", "LOST", nil, 0)
	_ = office
	_ = lost

	all, err := a.ListDuplicateTopLevelItems(ctx, "show", &f.lib)
	if err != nil {
		t.Fatal(err)
	}
	if got := pairLosers(all); len(got) != 2 {
		t.Fatalf("library-wide pass found %v, want both duplicate groups", got)
	}

	// The scan touched an episode of the Office duplicate: only that group.
	scoped, err := a.ListDuplicateTopLevelItemsIn(ctx, "show", f.lib, []uuid.UUID{episode})
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || scoped[0].LoserID != officeDup || scoped[0].SurvivorID != office {
		t.Errorf("scoped pass = %+v, want only Office -> The Office", scoped)
	}
	// Touching the survivor side reaches its group too.
	scoped, err = a.ListDuplicateTopLevelItemsIn(ctx, "show", f.lib, []uuid.UUID{lost})
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || scoped[0].LoserID != lostDup {
		t.Errorf("scoped pass from the survivor = %+v, want LOST -> Lost", scoped)
	}
	// Another library's ids reach nothing here.
	if scoped, err = a.ListDuplicateTopLevelItemsIn(ctx, "show", f.lib, []uuid.UUID{uuid.New()}); err != nil || len(scoped) != 0 {
		t.Errorf("unknown scope = %+v, %v; want none", scoped, err)
	}

	// Through the service: the scoped merge collapses the touched group only.
	svc := media.NewService(a, a, slog.New(slog.NewTextHandler(io.Discard, nil)))
	res, err := svc.DedupeTopLevelItemsIn(ctx, "show", f.lib, []uuid.UUID{episode})
	if err != nil {
		t.Fatal(err)
	}
	if res.MergedItems != 1 || f.live(officeDup) || !f.live(lostDup) {
		t.Errorf("scoped merge: %+v, office dup live %v, lost dup live %v", res, f.live(officeDup), f.live(lostDup))
	}
}

// A title that only extends an enriched one is usually a different show (a
// spin-off), so dedupe leaves it alone even when it is unenriched and has no
// year, which is what a failed metadata lookup leaves behind. The removed
// "prefix" pass would have merged it; the enricher's mergeIsSafe refuses the
// same shape. Library-wide and scoped dedupe both keep it.
func TestIntegration_DedupeKeepsTitleExtensions(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	a := &mediaAdapter{q: gen.New(pool)}
	f := newScopeFixture(t, pool, "show")

	lawOrder := f.item("show", "Law & Order", nil, 549)
	svu := f.item("show", "Law & Order Special Victims Unit", nil, 0)
	svuSeason := f.item("season", "Season 1", &svu, 0)
	svuEpisode := f.item("episode", "Payback", &svuSeason, 0)
	adventure := f.item("show", "Adventure Time", nil, 15260)
	distantLands := f.item("show", "Adventure Time Distant Lands", nil, 0)

	svc := media.NewService(a, a, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if res, err := svc.DedupeTopLevelItemsIn(ctx, "show", f.lib, []uuid.UUID{svuEpisode, distantLands}); err != nil || res.MergedItems != 0 {
		t.Fatalf("scoped dedupe: %+v, %v; want nothing merged", res, err)
	}
	lib := f.lib
	if res, err := svc.DedupeTopLevelItems(ctx, "show", &lib); err != nil || res.MergedItems != 0 {
		t.Fatalf("library dedupe: %+v, %v; want nothing merged", res, err)
	}
	for name, id := range map[string]uuid.UUID{"Law & Order": lawOrder, "SVU": svu, "Adventure Time": adventure, "Distant Lands": distantLands} {
		if !f.live(id) {
			t.Errorf("%s was merged away", name)
		}
	}
}

func TestIntegration_DirScanScope_CleanupAndAncestors(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	a := &mediaAdapter{q: gen.New(pool)}
	f := newScopeFixture(t, pool, "music")

	artist := f.item("artist", "Artist", nil, 0)
	album := f.item("album", "Album", &artist, 0)
	gone := f.item("track", "Gone", &album, 0) // its file moved away: no file
	otherArtist := f.item("artist", "Other", nil, 0)
	otherAlbum := f.item("album", "Other Album", &otherArtist, 0)
	otherGone := f.item("track", "Also gone", &otherAlbum, 0)
	kept := f.item("track", "Kept", nil, 0)
	f.file(kept)

	ancestors, err := a.ListScopeAncestors(ctx, f.lib, "artist", []uuid.UUID{gone})
	if err != nil || len(ancestors) != 1 || ancestors[0] != artist {
		t.Fatalf("ListScopeAncestors = %v, %v; want [%s]", ancestors, err, artist)
	}

	svc := media.NewService(a, a, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := svc.CleanupEmptyItemsIn(ctx, f.lib, []uuid.UUID{gone, kept}); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]uuid.UUID{"track": gone, "album": album, "artist": artist} {
		if f.live(id) {
			t.Errorf("touched empty %s survived the scoped cleanup", name)
		}
	}
	if !f.live(kept) {
		t.Error("track with an active file was deleted")
	}
	// Outside the scope nothing changes, though it is just as empty.
	for name, id := range map[string]uuid.UUID{"track": otherGone, "album": otherAlbum, "artist": otherArtist} {
		if !f.live(id) {
			t.Errorf("untouched %s was cleaned up by a scoped pass", name)
		}
	}
	// The library-wide pass still gets it.
	if err := svc.CleanupEmptyItems(ctx, f.lib); err != nil {
		t.Fatal(err)
	}
	if f.live(otherArtist) {
		t.Error("library-wide cleanup missed the empty artist")
	}
}

// The collab query now matches through title_fold equality, one join per
// side; it must still prefer the left name, match accents, and leave
// collabs with no canonical row alone.
func TestIntegration_DirScanScope_CollabMergesHashJoin(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	a := &mediaAdapter{q: gen.New(pool)}
	f := newScopeFixture(t, pool, "music")

	elton := f.item("artist", "Elton John", nil, 0)
	bonnie := f.item("artist", "Bonnie Raitt", nil, 0)
	beyonce := f.item("artist", "Beyoncé", nil, 0)
	both := f.item("artist", "Elton John & Bonnie Raitt", nil, 0)
	rightOnly := f.item("artist", "Glen Campbell & Elton John", nil, 0)
	accent := f.item("artist", "Beyonce feat. Jay-Z", nil, 0)
	f.item("artist", "Simon & Garfunkel", nil, 0)
	_ = bonnie

	pairs, err := a.ListCollabArtistMerges(ctx, &f.lib)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]uuid.UUID{}
	for _, p := range pairs {
		got[p.LoserID] = p.SurvivorID
	}
	want := map[uuid.UUID]uuid.UUID{both: elton, rightOnly: elton, accent: beyonce}
	if len(got) != len(want) {
		t.Fatalf("collab merges = %v, want %v", got, want)
	}
	for loser, survivor := range want {
		if got[loser] != survivor {
			t.Errorf("collab %s merged into %s, want %s", loser, got[loser], survivor)
		}
	}
}
