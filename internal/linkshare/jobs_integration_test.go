//go:build integration

package linkshare

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// Everything that looks for titles or files to work on finds them on the server
// that has the files, and leaves its copy on the other one alone.
func TestBackgroundJobsLeaveLinkedTitlesAlone(t *testing.T) {
	r := newRig(t, "movie")
	shows, music := r.library(r.b, "show"), r.library(r.b, "music")
	bare := r.add(r.b, r.lib, "movie", "No picture, no ids", nil, 0, "")
	r.add(r.b, r.lib, "movie", "Has a picture", nil, 0, `poster_path = 'heat/poster.jpg', tmdb_id = 949, imdb_id = 'tt0113277'`)
	show := r.add(r.b, shows, "show", "Show", nil, 0, "")
	season := r.add(r.b, shows, "season", "S1", &show, 1, "")
	r.add(r.b, shows, "episode", "E1", &season, 1, "")
	r.add(r.b, shows, "episode", "E2", &season, 2, "")
	artist := r.add(r.b, music, "artist", "Artist", nil, 0, "")
	album := r.add(r.b, music, "album", "Album", &artist, 0, "")
	r.add(r.b, music, "track", "Track", &album, 1, "")
	r.exec(r.b, `UPDATE media_files SET chapters = '[{"start_ms":0,"end_ms":1000,"title":"One"}]' WHERE media_item_id = $1`, bare)
	r.share("")
	r.adopt()
	r.want("Album, Artist, E1, E2, Has a picture, No picture, no ids, S1, Show, Track")

	for _, p := range []*pgxpool.Pool{r.a, r.b} {
		// The leftovers of work done before, which other jobs look for.
		r.exec(p, `INSERT INTO trickplay_status (item_id, file_id, status) SELECT mi.id, mf.id, 'done' FROM media_items mi JOIN media_files mf ON mf.media_item_id = mi.id WHERE mi.title = 'No picture, no ids'`)
		r.exec(p, `UPDATE media_files mf SET integrity_status = 'damaged' FROM media_items mi WHERE mi.id = mf.media_item_id AND mi.title = 'Has a picture'`)
		r.exec(p, `UPDATE media_files SET file_hash = 'abc'`)
		r.exec(p, `UPDATE media_items SET fanart_path = 'same/fanart.jpg' WHERE type = 'movie'`)
		r.exec(p, `UPDATE libraries SET trickplay_enabled = true, scan_interval = '1 hour', metadata_refresh_interval = '1 hour'`)
	}

	library := func(ctx context.Context, p *pgxpool.Pool, kind string) uuid.UUID {
		return query[uuid.UUID](t, p, `SELECT id FROM libraries WHERE type = $1 AND deleted_at IS NULL`, kind)
	}
	all := pgtype.UUID{}
	jobs := []struct {
		name string
		find func(ctx context.Context, q *gen.Queries, p *pgxpool.Pool) (int, error)
	}{
		{"scan", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListLibrariesDueForScan(ctx)
			return len(v), err
		}},
		{"metadata refresh", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListLibrariesDueForMetadataRefresh(ctx)
			return len(v), err
		}},
		{"missing artwork", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListMediaItemsMissingArt(ctx, 50)
			return len(v), err
		}},
		{"missing artwork, due", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListMediaItemsMissingArtDue(ctx, gen.ListMediaItemsMissingArtDueParams{RetryAfterHours: 1, BatchLimit: 50})
			return len(v), err
		}},
		{"count missing artwork", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountMediaItemsMissingArt(ctx)
			return int(n), err
		}},
		{"pictures that several titles share", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListSharedArt(ctx)
			return len(v), err
		}},
		{"music without pictures or texts", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListMusicToLookUp(ctx, gen.ListMusicToLookUpParams{RetryAfterHours: 1, BatchLimit: 50})
			return len(v), err
		}},
		{"artwork check", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListTopLevelItemsWithArt(ctx, gen.ListTopLevelItemsWithArtParams{BatchLimit: 50})
			return len(v), err
		}},
		{"unmatched titles", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListUnmatchedTopLevelItems(ctx, gen.ListUnmatchedTopLevelItemsParams{ResultLimit: 50})
			return len(v), err
		}},
		{"count unmatched titles", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountUnmatchedTopLevelItems(ctx)
			return int(n), err
		}},
		{"library's files", func(ctx context.Context, q *gen.Queries, p *pgxpool.Pool) (int, error) {
			v, err := q.ListActiveFilesForLibrary(ctx, library(ctx, p, "movie"))
			return len(v), err
		}},
		{"integrity check", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListFilesForIntegrityCheck(ctx, gen.ListFilesForIntegrityCheckParams{LibraryID: all, Lim: 50})
			return len(v), err
		}},
		{"count integrity check", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountFilesForIntegrityCheck(ctx, all)
			return int(n), err
		}},
		{"damaged files", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListDamagedMediaFiles(ctx, gen.ListDamagedMediaFilesParams{Lim: 50})
			return len(v), err
		}},
		{"count damaged files", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountDamagedMediaFiles(ctx)
			return int(n), err
		}},
		{"loudness", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListAlbumsNeedingLoudness(ctx, gen.ListAlbumsNeedingLoudnessParams{LibraryID: all, Lim: 50})
			return len(v), err
		}},
		{"count loudness", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountAlbumsNeedingLoudness(ctx, gen.CountAlbumsNeedingLoudnessParams{LibraryID: all})
			return int(n), err
		}},
		{"chapter thumbnails", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListChapterThumbCandidates(ctx, 50)
			return len(v), err
		}},
		{"seek previews", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListTrickplayCandidates(ctx, gen.ListTrickplayCandidatesParams{LibraryID: all, OnlyEnabled: true, Lim: 50})
			return len(v), err
		}},
		{"count seek previews", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountTrickplayCandidates(ctx, gen.CountTrickplayCandidatesParams{LibraryID: all, OnlyEnabled: true})
			return int(n), err
		}},
		{"intro detection", func(ctx context.Context, q *gen.Queries, p *pgxpool.Pool) (int, error) {
			v, err := q.ListSeasonsNeedingIntroDetection(ctx, gen.ListSeasonsNeedingIntroDetectionParams{Force: true, LibraryID: library(ctx, p, "show")})
			return len(v), err
		}},
		{"subtitle downloads", func(ctx context.Context, q *gen.Queries, p *pgxpool.Pool) (int, error) {
			v, err := q.ListSubtitleAutoCandidates(ctx, gen.ListSubtitleAutoCandidatesParams{
				LibraryIds: []uuid.UUID{library(ctx, p, "movie"), library(ctx, p, "show")}, Languages: []string{"en"}, ResultLimit: 50})
			return len(v), err
		}},
		{"scores", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListExternalRatingCandidates(ctx, gen.ListExternalRatingCandidatesParams{MaxIds: 50})
			return len(v), err
		}},
		{"count scores", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountExternalRatingCandidates(ctx)
			return int(n.WithImdbID), err
		}},
		{"film series", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			v, err := q.ListMoviesNeedingTMDBCollectionCheck(ctx, 50)
			return len(v), err
		}},
		{"count film series", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.CountMoviesNeedingTMDBCollectionCheck(ctx)
			return int(n), err
		}},
		{"add to a film series", func(ctx context.Context, q *gen.Queries, p *pgxpool.Pool) (int, error) {
			err := q.LinkMoviesToTMDBCollection(ctx, gen.LinkMoviesToTMDBCollectionParams{TmdbCollectionID: 1, PartTmdbIds: []int32{949}})
			return query[int](t, p, `SELECT count(*) FROM media_item_tmdb_collections`), err
		}},
		// Last: it changes the rows the others look at.
		{"probe files again", func(ctx context.Context, q *gen.Queries, _ *pgxpool.Pool) (int, error) {
			n, err := q.ClearActiveFileHashesForReprobe(ctx, all)
			return int(n), err
		}},
	}
	for _, j := range jobs {
		t.Run(j.name, func(t *testing.T) {
			owner, err := j.find(t.Context(), gen.New(r.b), r.b)
			if err != nil {
				t.Fatal(err)
			}
			if owner == 0 {
				t.Fatal("nothing to do on the server with the files: this test proves nothing")
			}
			if n, err := j.find(t.Context(), gen.New(r.a), r.a); err != nil || n != 0 {
				t.Errorf("found %d linked ones to work on (%v), want none", n, err)
			}
			// Nor on an outpost, that has the files on its own disk.
			r.exec(r.a, `UPDATE media_files SET file_path = replace(file_path, 'link://', '/kept/')`)
			if n, err := j.find(t.Context(), gen.New(r.a), r.a); err != nil || n != 0 {
				t.Errorf("found %d kept ones to work on (%v), want none", n, err)
			}
			r.exec(r.a, `UPDATE media_files SET file_path = replace(file_path, '/kept/', 'link://')`)
		})
	}
}
