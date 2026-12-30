package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
)

// showPosters answers for a user who wants the show's poster on episodes.
type showPosters struct {
	poster    string
	updatedAt time.Time
}

func (s showPosters) GetUserPreferences(context.Context, uuid.UUID) (gen.GetUserPreferencesRow, error) {
	return gen.GetUserPreferencesRow{EpisodeUseShowPoster: true}, nil
}

func (s showPosters) GetShowPostersForEpisodes(_ context.Context, ids []uuid.UUID) ([]gen.GetShowPostersForEpisodesRow, error) {
	return []gen.GetShowPostersForEpisodesRow{{EpisodeID: ids[0], ShowPosterPath: &s.poster, ShowUpdatedAt: pgtype.Timestamptz{Time: s.updatedAt, Valid: true}}}, nil
}

// The page of an episode that has its show's poster gives the version of that, too: with its
// own, a client would keep the old poster once the show has another.
func TestItemGet_ShowPosterVersion(t *testing.T) {
	early := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	late := early.Add(24 * time.Hour)
	for name, c := range map[string]struct {
		itemType      string
		episode, show time.Time
		poster        string
		want          time.Time
	}{
		"the show changed last":    {"episode", early, late, "show.jpg", late},
		"the episode changed last": {"episode", late, early, "show.jpg", late},
		"a film":                   {"movie", early, late, "own.jpg", early},
	} {
		t.Run(name, func(t *testing.T) {
			own := "own.jpg"
			item := &media.Item{ID: uuid.New(), Title: "It", Type: c.itemType, PosterPath: &own, UpdatedAt: c.episode}
			h := newItemHandler(&mockItemMedia{item: item}).WithEpisodePoster(showPosters{"show.jpg", c.show})
			rec := httptest.NewRecorder()
			h.Get(rec, withItemParam(httptest.NewRequest(http.MethodGet, "/", nil), "id", item.ID.String()))
			var answer struct {
				Data ItemDetailResponse `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil || answer.Data.PosterPath == nil {
				t.Fatalf("status %d: %s (%v)", rec.Code, rec.Body, err)
			}
			if *answer.Data.PosterPath != c.poster || answer.Data.UpdatedAt != c.want.UnixMilli() {
				t.Errorf("%s with the version %d, want %s with %d", *answer.Data.PosterPath, answer.Data.UpdatedAt, c.poster, c.want.UnixMilli())
			}
		})
	}
}
