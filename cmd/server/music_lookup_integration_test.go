//go:build integration

// Albums and artists that were scanned while TheAudioDB refused the key, against a real
// Postgres, through the production adapters, media service, scanner and enricher.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_MusicLookup
package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

// audioDB knows everything, once it takes the key.
type audioDB struct{ refuses *bool }

func (a audioDB) SearchArtist(_ context.Context, name string) (*metadata.ArtistResult, error) {
	if *a.refuses {
		return nil, metadata.ErrKeyRefused
	}
	return &metadata.ArtistResult{Name: name, ThumbURL: "http://pictures/" + name, Biography: "about " + name}, nil
}

func (a audioDB) SearchAlbums(_ context.Context, _, title string) ([]metadata.AlbumResult, error) {
	if *a.refuses {
		return nil, metadata.ErrKeyRefused
	}
	return []metadata.AlbumResult{{Name: title, ThumbURL: "http://pictures/" + title, Description: "about " + title}}, nil
}

// coverArchive has a cover for every release.
type coverArchive struct{}

func (coverArchive) FrontCoverURL(context.Context, uuid.UUID, uuid.UUID) (string, error) {
	return "http://pictures/from the archive", nil
}

func TestIntegration_MusicLookup(t *testing.T) {
	f := newMissingFixture(t, "music")
	refuses := true
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
	var enricher *scanner.Enricher
	restart := func() {
		enricher = scanner.NewEnricher(func() metadata.Agent { return nil }, // no key for TMDB
			artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: named{}}), svc, func() []string { return []string{f.root} }, logger)
		enricher.SetMusicAgentFn(func() metadata.MusicAgent { return audioDB{&refuses} })
		enricher.SetAlbumCoverByMBIDFn(func() scanner.AlbumCoverByMBIDAgent { return coverArchive{} })
		f.sc = scanner.New(svc, enricher, manyReaders{}, logger)
	}
	want := func(when string, want ...string) {
		t.Helper()
		rows, err := f.pool.Query(context.Background(), `
			SELECT type || ' ' || title || ': ' || COALESCE(summary, 'nothing'), COALESCE(poster_path, '')
			FROM media_items WHERE library_id = $1 AND type <> 'track' AND deleted_at IS NULL ORDER BY 1`, f.lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var item, poster string
			if err := rows.Scan(&item, &poster); err != nil {
				t.Fatal(err)
			}
			if poster != "" {
				picture, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(poster)))
				if err != nil {
					t.Error(err)
				}
				item += ", picture " + string(picture)
			}
			got = append(got, item)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", when, got, want)
		}
	}
	lookUp := func(want string) {
		t.Helper()
		if got, err := enricher.LookUpMusic(context.Background()); err != nil || got != want {
			t.Errorf("got %q, %v, want %q", got, err, want)
		}
	}

	f.put("Abba/Arrival/01 Dancing Queen.flac", "ARTIST=Abba", "ALBUM=Arrival", "TITLE=Dancing Queen", "TRACKNUMBER=1")
	f.put("Abba/Arrival/02 Money.flac", "ARTIST=Abba", "ALBUM=Arrival", "TITLE=Money", "TRACKNUMBER=2")
	f.put("Abba/Waterloo/01 Honey.flac", "ARTIST=Abba", "ALBUM=Waterloo", "TITLE=Honey", "TRACKNUMBER=1", "MUSICBRAINZ_ALBUMID="+uuid.NewString())
	restart()
	f.scan()
	want("the key is refused", "album Arrival: nothing", "album Waterloo: nothing, picture from the archive", "artist Abba: nothing")

	refuses = false
	restart()
	lookUp("looked_up=3 new=3 failed=0 left=0")
	all := []string{"album Arrival: about Arrival, picture Arrival", "album Waterloo: about Waterloo, picture Waterloo", "artist Abba: about Abba, picture Abba"}
	want("after an update", all...)
	lookUp("looked_up=0 new=0 failed=0 left=0")

	f.put("Abba/Ring Ring/01 Ring Ring.flac", "ARTIST=Abba", "ALBUM=Ring Ring", "TITLE=Ring Ring", "TRACKNUMBER=1")
	f.scan()
	want("a new album", slices.Insert(all, 1, "album Ring Ring: about Ring Ring, picture Ring Ring")...)

	// The artist gets another name in the tags. The picture was that of the old one.
	for _, album := range []string{"Arrival/01 Dancing Queen", "Arrival/02 Money", "Waterloo/01 Honey", "Ring Ring/01 Ring Ring"} {
		title, song, _ := strings.Cut(album, "/")
		f.put("Abba/"+album+".flac", "ARTIST=Abba Teens", "ALBUM="+title, "TITLE="+song[3:], "TRACKNUMBER="+song[1:2])
	}
	f.scan()
	lookUp("looked_up=1 new=1 failed=0 left=0")
	all[len(all)-1] = "artist Abba Teens: about Abba Teens, picture Abba Teens"
	want("another artist", slices.Insert(all, 1, "album Ring Ring: about Ring Ring, picture Ring Ring")...)
}
