//go:build integration

// The lists of the API give an updated_at with each picture. It is the version in the picture's
// address, so it has to change when the picture is replaced: also when that belongs to another
// item, as the poster of a show over its episode does.
//
// Run with: go test -tags=integration -run TestPictureVersions ./internal/api/v1/
package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/testdb"
)

// oneLibrary lists one library for the hub.
type oneLibrary struct{ lib library.Library }

func (l oneLibrary) List(context.Context) ([]library.Library, error) {
	return []library.Library{l.lib}, nil
}

// tilesWith collects the objects in an answer that show a picture.
func tilesWith(answer any, picture string) (tiles []map[string]any) {
	switch v := answer.(type) {
	case []any:
		for _, e := range v {
			tiles = append(tiles, tilesWith(e, picture)...)
		}
	case map[string]any:
		if v["poster_path"] == picture || v["thumb_path"] == picture {
			tiles = append(tiles, v)
		}
		for _, e := range v {
			tiles = append(tiles, tilesWith(e, picture)...)
		}
	}
	return tiles
}

func TestPictureVersions_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	u, err := q.CreateUser(ctx, gen.CreateUserParams{Username: "pv-" + uuid.NewString()[:8]})
	must(err)
	user := u.ID
	_, err = pool.Exec(ctx, `UPDATE users SET episode_use_show_poster = TRUE WHERE id = $1`, user)
	must(err)
	lib, err := q.CreateLibrary(ctx, gen.CreateLibraryParams{
		Name: "pv-" + uuid.NewString()[:8], Type: "show", ScanPaths: []string{"/tmp/pv"},
		Agent: "tmdb", Language: "en", ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	must(err)
	item := func(typ, title, poster string, parent uuid.UUID, index int32) uuid.UUID {
		t.Helper()
		p := gen.CreateMediaItemParams{LibraryID: lib.ID, Type: typ, Title: title, SortTitle: title, Genres: []string{"Drama"}, Tags: []string{}}
		if poster != "" {
			p.PosterPath = &poster
		}
		if parent != uuid.Nil {
			p.ParentID = pgtype.UUID{Bytes: parent, Valid: true}
		}
		if index != 0 {
			p.Index = &index
		}
		row, err := q.CreateMediaItem(ctx, p)
		must(err)
		return row.ID
	}
	movie := item("movie", "Alpha Movie", "movie.jpg", uuid.Nil, 0)
	begun := item("show", "Bravo Begun Show", "begun.jpg", uuid.Nil, 0)
	begunEpisode := item("episode", "Bravo Begun Episode", "", item("season", "Bravo Season", "", begun, 1), 1)
	next := item("show", "Charlie Next Show", "next.jpg", uuid.Nil, 0)
	nextSeason := item("season", "Charlie Season", "", next, 1)
	seenEpisode := item("episode", "Charlie Seen Episode", "", nextSeason, 1)
	item("episode", "Charlie Next Episode", "", nextSeason, 2)
	artist := item("artist", "Delta Artist", "artist.jpg", uuid.Nil, 0)
	album := item("album", "Delta Album", "album.jpg", artist, 0)
	track := item("track", "Delta Track", "", album, 1)

	now := time.Now()
	play := func(media uuid.UUID, position int64, ago time.Duration) {
		t.Helper()
		duration := int64(600_000)
		_, err := q.InsertWatchEvent(ctx, gen.InsertWatchEventParams{
			UserID: user, MediaID: media, EventType: "stop", PositionMs: position, DurationMs: &duration,
			OccurredAt: pgtype.Timestamptz{Time: now.Add(-ago), Valid: true},
		})
		must(err)
	}
	play(begunEpisode, 100_000, time.Hour)
	play(seenEpisode, 600_000, 2*time.Hour)
	play(track, 600_000, 3*time.Hour)
	play(movie, 600_000, 4*time.Hour)
	for _, id := range []uuid.UUID{movie, begunEpisode, track} {
		_, err := q.UpsertUserWatchStatus(ctx, gen.UpsertUserWatchStatusParams{UserID: user, MediaItemID: id, Status: "plan_to_watch"})
		must(err)
		must(q.AddFavorite(ctx, gen.AddFavoriteParams{UserID: user, MediaID: id}))
	}
	must(q.AddFavorite(ctx, gen.AddFavoriteParams{UserID: user, MediaID: begun}))
	collection, err := q.CreateManualCollection(ctx, gen.CreateManualCollectionParams{Name: "Echo Collection", ItemOrder: "custom"})
	must(err)
	must(q.SetCollectionPromoted(ctx, gen.SetCollectionPromotedParams{ID: collection.ID, Promoted: true}))
	var playlist, smart, genre uuid.UUID
	for _, list := range []struct {
		id                 *uuid.UUID
		typ, name, details string
	}{
		{&playlist, "playlist", "Echo Playlist", "NULL, NULL"},
		{&smart, "smart_playlist", "Echo Smart Playlist", `NULL, '{"types":["movie"]}'`},
		{&genre, "auto_genre", "Drama", "'Drama', NULL"},
	} {
		must(pool.QueryRow(ctx, `INSERT INTO collections (user_id, type, name, genre, rules) VALUES ($1, $2, $3, `+list.details+`) RETURNING id`,
			user, list.typ, list.name).Scan(list.id))
	}
	tmdb := int32(603)
	person, err := q.UpsertPersonByTMDB(ctx, gen.UpsertPersonByTMDBParams{TmdbID: &tmdb, Name: "Foxtrot Person"})
	must(err)
	must(q.InsertCredit(ctx, gen.InsertCreditParams{MediaItemID: movie, PersonID: person.ID, Role: "cast"}))
	for _, id := range []uuid.UUID{movie, begunEpisode, track} {
		for _, list := range []uuid.UUID{collection.ID, playlist} {
			_, err := q.AddCollectionItem(ctx, gen.AddCollectionItemParams{CollectionID: list, MediaItemID: id})
			must(err)
		}
	}

	access := rcAccess{granted: map[uuid.UUID]struct{}{lib.ID: {}}}
	hub := NewHubHandler(q, logger).WithLibraryAccess(access).WithEpisodePoster(q).WithWatchRows(q).WithCollections(q).
		WithTrendingCacheTTL(0).WithLibraries(oneLibrary{library.Library{ID: lib.ID, Name: lib.Name, Type: lib.Type}})
	plainHub := NewHubHandler(q, logger).WithLibraryAccess(access).WithWatchRows(q).WithCollections(q).WithTrendingCacheTTL(0)
	r := chi.NewRouter()
	r.Get("/hub", hub.Get)
	r.Get("/hub-without-the-preference", plainHub.Get)
	r.Get("/favorites", NewFavoritesHandler(q, logger).WithLibraryAccess(access).List)
	r.Get("/history", NewHistoryHandler(q, logger).WithLibraryAccess(access).WithEpisodePoster(q).List)
	r.Get("/history-without-the-preference", NewHistoryHandler(q, logger).WithLibraryAccess(access).List)
	r.Get("/search", NewSearchHandler(q, logger).WithLibraryAccess(access).WithEpisodePoster(q).Search)
	r.Get("/watchlist", NewWatchStatusHandler(nil, logger).WithItemGate(q, access).WithWatchlist(q).List)
	r.Get("/collections/{id}/items", NewCollectionHandler(q, logger).WithLibraryAccess(access).WithManual(q, nil).Items)
	r.Get("/playlists/{id}/items", NewPlaylistHandler(q, logger).WithLibraryAccess(access).Items)
	tiles := func(t *testing.T, path, picture string) []map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: user, Username: "pv"}))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		var answer any
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); rec.Code != http.StatusOK || err != nil {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
		}
		return tilesWith(answer, picture)
	}

	// changed sets when an item has last changed, and when all the others have.
	before, after := now.Add(-48*time.Hour).Truncate(time.Millisecond), now.Add(-time.Minute).Truncate(time.Millisecond)
	changed := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE media_items SET updated_at = CASE WHEN id = $1 THEN $2::timestamptz ELSE $3::timestamptz END`, id, after, before); err != nil {
			t.Fatal(err)
		}
	}
	lists := map[string]string{
		"home":                    "/hub",
		"home without preference": "/hub-without-the-preference",
		"favourites":              "/favorites",
		"history":                 "/history",
		"history without pref.":   "/history-without-the-preference",
		"search for the film":     "/search?q=Alpha",
		"search for the show":     "/search?q=Bravo",
		"search in the library":   "/search?q=Bravo&library_id=" + lib.ID.String(),
		"watchlist":               "/watchlist",
		"collection":              fmt.Sprintf("/collections/%s/items", collection.ID),
		"genre":                   fmt.Sprintf("/collections/%s/items", genre),
		"playlist":                fmt.Sprintf("/playlists/%s/items", playlist),
		"playlist with rules":     fmt.Sprintf("/playlists/%s/items", smart),
	}
	t.Run("filmography", func(t *testing.T) {
		changed(t, movie)
		films, err := q.ListFilmographyForPerson(ctx, person.ID)
		if err != nil || len(films) != 1 || !films[0].UpdatedAt.Time.Equal(after) {
			t.Errorf("%+v (%v), want the film as of %v", films, err, after)
		}
	})
	for _, c := range []struct {
		list, picture string
		of            uuid.UUID // whose picture it is
		least         int       // tiles that show it
	}{
		{"home", "movie.jpg", movie, 3}, // recently added, trending, collection
		{"home", "begun.jpg", begun, 5}, // also Continue Watching, and per library
		{"home", "next.jpg", next, 3},   // also Next Up
		{"home without preference", "begun.jpg", begun, 3},
		{"home without preference", "next.jpg", next, 3},
		{"favourites", "movie.jpg", movie, 1},
		{"favourites", "begun.jpg", begun, 1},
		{"history", "movie.jpg", movie, 1},
		{"history", "begun.jpg", begun, 1},
		{"history", "album.jpg", album, 1},
		{"history without pref.", "album.jpg", album, 1},
		{"search for the film", "movie.jpg", movie, 1},
		{"search for the show", "begun.jpg", begun, 2},
		{"search in the library", "begun.jpg", begun, 2},
		{"watchlist", "movie.jpg", movie, 1},
		{"watchlist", "begun.jpg", begun, 1},
		{"watchlist", "album.jpg", album, 1},
		{"collection", "movie.jpg", movie, 1},
		{"collection", "begun.jpg", begun, 1},
		{"collection", "artist.jpg", artist, 1},
		{"genre", "movie.jpg", movie, 1},
		{"playlist", "movie.jpg", movie, 1},
		{"playlist", "begun.jpg", begun, 1},
		{"playlist with rules", "movie.jpg", movie, 1},
	} {
		t.Run(c.list+", "+c.picture, func(t *testing.T) {
			for _, when := range []struct {
				changed uuid.UUID
				want    time.Time
			}{{uuid.Nil, before}, {c.of, after}} {
				changed(t, when.changed)
				got := tiles(t, lists[c.list], c.picture)
				if len(got) < c.least {
					t.Errorf("%d tiles with the picture, want %d: %v", len(got), c.least, got)
				}
				for _, tile := range got {
					if version, _ := tile["updated_at"].(float64); int64(version) != when.want.UnixMilli() {
						t.Errorf("%v has the version %d, want %d", tile["title"], int64(version), when.want.UnixMilli())
					}
				}
			}
		})
	}
}
