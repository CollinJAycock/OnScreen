//go:build integration

// A tagging program adds MusicBrainz IDs to music that is in the library, against a real Postgres,
// through the production adapters, media service, scanner and enricher: songs, albums and artists
// get what all of their files say, and nothing else changes.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_TagValues
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

// mbNames has the names that mb has made IDs for.
var mbNames = map[string]string{}

// mb is a MusicBrainz ID for a name.
func mb(name string) string {
	id := uuid.NewSHA1(uuid.Nil, []byte(name)).String()
	titlesMu.Lock()
	defer titlesMu.Unlock()
	mbNames[id] = name
	return id
}

// pressing are the tags of a song from a release. Two with one letter are pressings of one album.
func pressing(release, song, by string) []string {
	return []string{"MUSICBRAINZ_TRACKID=" + mb(song), "MUSICBRAINZ_ALBUMID=" + mb(release), "MUSICBRAINZ_RELEASEGROUPID=" + mb("group "+release[:1]),
		"MUSICBRAINZ_ARTISTID=" + mb(by), "MUSICBRAINZ_ALBUMARTISTID=" + mb(by)}
}

// putWith writes a song, "Blue Moves/01 Tonight", with more tags. Its size is another one each time.
func (f *missingFixture) putWith(song string, more ...string) string {
	f.t.Helper()
	f.tagged++
	album, name := filepath.Split(song)
	tags := []string{"ARTIST=Elton John", "ALBUM=" + strings.TrimSuffix(album, "/"), "TRACKNUMBER=" + name[:2], "TITLE=" + name[3:], "NOTE=" + strings.Repeat("x", f.tagged)}
	for _, tag := range more {
		key, _, _ := strings.Cut(tag, "=")
		tags = slices.DeleteFunc(tags, func(t string) bool { return strings.HasPrefix(t, key+"=") && !strings.HasPrefix(key, "MUSICBRAINZ") })
		tags = append(tags, tag)
	}
	return f.put(song+".flac", tags...)
}

// tagValues lists the artists, albums and songs with what only tags have: "album Blue Moves: A1 A1 group A elton".
func (f *missingFixture) tagValues() (out []string) {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT concat_ws(' ', type, title || ':', musicbrainz_id, musicbrainz_release_id, musicbrainz_release_group_id, musicbrainz_artist_id, musicbrainz_album_artist_id,
		                 original_year, release_type, CASE WHEN compilation THEN 'compilation' END, disc_total || ' discs', track_total || ' songs')
		FROM media_items WHERE library_id = $1 AND deleted_at IS NULL ORDER BY type, title, created_at, id`, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if out, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		f.t.Fatal(err)
	}
	titlesMu.Lock()
	defer titlesMu.Unlock()
	for i := range out {
		for id, name := range mbNames {
			out[i] = strings.ReplaceAll(out[i], id, name)
		}
	}
	return out
}

func (f *missingFixture) wantValues(when string, want ...string) {
	f.t.Helper()
	if got := f.tagValues(); !slices.Equal(got, want) {
		f.t.Errorf("%s: got\n  %s\nwant\n  %s", when, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestIntegration_TagValues(t *testing.T) {
	const tonight, cage = "Blue Moves/01 Tonight", "Blue Moves/02 Cage"
	type step func(f *missingFixture)
	put := func(song string, more ...string) step { return func(f *missingFixture) { f.putWith(song, more...) } }
	from := func(release string, more ...string) step { // both songs are from this release
		return func(f *missingFixture) {
			f.putWith(tonight, append(pressing(release, "tonight", "elton"), more...)...)
			f.putWith(cage, append(pressing(release, "cage", "elton"), more...)...)
		}
	}
	bare := func(f *missingFixture) { f.putWith(tonight); f.putWith(cage) }
	all := func(release string) []string {
		return []string{"album Blue Moves: " + release + " " + release + " group " + release[:1] + " elton", "artist Elton John: elton elton",
			"track Cage: cage " + release + " group " + release[:1] + " elton elton", "track Tonight: tonight " + release + " group " + release[:1] + " elton elton"}
	}
	for _, tc := range []struct {
		name  string
		steps []step // each followed by a scan; the first one adds the album
		want  []string
	}{
		{"added", []step{bare, from("A1")}, all("A1")},
		{"added, and the files get other names", []step{bare, func(f *missingFixture) {
			if err := os.RemoveAll(filepath.Join(f.root, "Blue Moves")); err != nil {
				f.t.Fatal(err)
			}
			f.move(f.putWith(tonight, pressing("A1", "tonight", "elton")...), filepath.Join(f.root, "Blue Moves", "Elton John - Tonight.flac"))
			f.move(f.putWith(cage, pressing("A1", "cage", "elton")...), filepath.Join(f.root, "Blue Moves", "Elton John - Cage.flac"))
		}}, all("A1")},
		{"added to one song after the other", []step{bare, put(tonight, pressing("A1", "tonight", "elton")...), put(cage, pressing("A1", "cage", "elton")...)}, all("A1")},
		{"added to one song", []step{bare, put(cage, pressing("A1", "cage", "elton")...)},
			[]string{"album Blue Moves: A1 A1 group A elton", "artist Elton John: elton elton", "track Cage: cage A1 group A elton elton", "track Tonight:"}},
		{"of another release", []step{from("A1"), from("A2")}, all("A2")},
		{"of another release, one song after the other", []step{from("A1"), put(tonight, pressing("A2", "tonight", "elton")...), put(cage, pressing("A2", "cage", "elton")...)}, all("A2")},
		{"of another release, for one song", []step{from("A1"), put(tonight, pressing("A2", "tonight", "elton")...)},
			[]string{"album Blue Moves: A1 A1 group A elton", "artist Elton John: elton elton", "track Cage: cage A1 group A elton elton", "track Tonight: tonight A2 group A elton elton"}},
		{"of two releases", []step{bare, func(f *missingFixture) {
			f.putWith(tonight, pressing("A1", "tonight", "elton")...)
			f.putWith(cage, pressing("A2", "cage", "elton")...)
		}}, []string{"album Blue Moves: group A elton", "artist Elton John: elton elton", "track Cage: cage A2 group A elton elton", "track Tonight: tonight A1 group A elton elton"}},
		{"they are gone", []step{from("A1"), bare}, all("A1")},
		{"with more about the album", []step{bare, from("A1", "ORIGINALDATE=1976-10-22", "RELEASETYPE=album", "COMPILATION=1", "DISCTOTAL=2", "TRACKTOTAL=9")},
			slices.Replace(all("A1"), 0, 1, "album Blue Moves: A1 A1 group A elton 1976 album compilation 2 discs 9 songs")},
		{"with other things about the album", []step{from("A1", "ORIGINALDATE=2014", "RELEASETYPE=ep", "DISCTOTAL=1", "TRACKTOTAL=2"), from("A1", "ORIGINALDATE=1976", "RELEASETYPE=album", "DISCTOTAL=2", "TRACKTOTAL=9")},
			slices.Replace(all("A1"), 0, 1, "album Blue Moves: A1 A1 group A elton 1976 album 2 discs 9 songs")},
		{"with a number of songs for each disc", []step{bare, func(f *missingFixture) {
			f.putWith(tonight, "TRACKTOTAL=9", "ORIGINALDATE=1976")
			f.putWith(cage, "TRACKTOTAL=8", "ORIGINALDATE=1976")
		}}, []string{"album Blue Moves: 1976", "artist Elton John:", "track Cage:", "track Tonight:"}},
		{"one song is from another album now", []step{bare, func(f *missingFixture) {
			f.putWith(tonight, pressing("A1", "tonight", "elton")...)
			f.putWith(cage, append(pressing("B1", "cage", "elton"), "ALBUM=Madman")...)
		}}, []string{"album Blue Moves: A1 A1 group A elton", "album Madman: B1 B1 group B elton", "artist Elton John: elton elton",
			"track Cage: cage B1 group B elton elton", "track Tonight: tonight A1 group A elton elton"}},
		{"a song in two files", []step{func(f *missingFixture) {
			f.putWith(tonight)
			f.putWith("Blue Moves/copy/01 Tonight", "ALBUM=Blue Moves")
		}, func(f *missingFixture) {
			f.putWith(tonight, pressing("A1", "tonight", "elton")...)
			f.putWith("Blue Moves/copy/01 Tonight", append(pressing("A1", "tonight (live)", "elton"), "ALBUM=Blue Moves")...)
		}}, []string{"album Blue Moves: A1 A1 group A elton", "artist Elton John: elton elton", "track Tonight: A1 group A elton elton"}},
		{"the artist has a duet too", []step{put(tonight), put("Duets/01 Cold Heart", "ARTIST=Elton John & Dua Lipa"), func(f *missingFixture) {
			f.putWith("Duets/01 Cold Heart", append(pressing("D1", "cold heart", "dua"), "ARTIST=Elton John & Dua Lipa")...)
			f.putWith(tonight, pressing("A1", "tonight", "elton")...)
		}}, []string{"album Blue Moves: A1 A1 group A elton", "album Duets: D1 D1 group D dua", "artist Elton John: elton elton",
			"track Cold Heart: cold heart D1 group D dua dua", "track Tonight: tonight A1 group A elton elton"}},
		{"there are two artists with the name", []step{func(f *missingFixture) { f.putWith(tonight); f.putWith("Other/01 Song") }, func(f *missingFixture) {
			f.putWith(tonight, pressing("A1", "tonight", "elton")...)
			f.putWith("Other/01 Song", pressing("O1", "song", "another elton")...)
		}}, []string{"album Blue Moves: A1 A1 group A elton", "album Other: O1 O1 group O another elton", "artist Elton John:",
			"track Song: song O1 group O another elton another elton", "track Tonight: tonight A1 group A elton elton"}},
		{"another artist has the ID", []step{func(f *missingFixture) {
			f.putWith(tonight)
			f.putWith("Other/01 Song", append(pressing("O1", "song", "elton"), "ARTIST=Sir Elton")...)
		}, put(tonight, pressing("A1", "tonight", "elton")...)}, []string{"album Blue Moves: A1 A1 group A elton", "album Other: O1 O1 group O elton", "artist Elton John:", "artist Sir Elton: elton elton",
			"track Song: song O1 group O elton elton", "track Tonight: tonight A1 group A elton elton"}},
		{"the album is renamed in OnScreen", []step{bare, func(f *missingFixture) {
			f.exec(`UPDATE media_items SET title = 'The blue one', locked_fields = '{title}' WHERE library_id = $1 AND type = 'album'`, f.lib.ID)
			from("A1")(f)
		}}, slices.Replace(all("A1"), 0, 1, "album The blue one: A1 A1 group A elton")},
		{"the artist is renamed in OnScreen", []step{bare, func(f *missingFixture) {
			f.exec(`UPDATE media_items SET title = 'Rocket Man', locked_fields = '{title}' WHERE library_id = $1 AND type = 'artist'`, f.lib.ID)
			from("A1")(f)
		}}, slices.Replace(all("A1"), 1, 2, "artist Rocket Man: elton elton")},
	} {
		for _, folders := range []bool{false, true} {
			name := tc.name
			if folders {
				name += ", in a watched library"
			}
			t.Run(name, func(t *testing.T) {
				f := newMissingFixture(t, "music")
				var entries []uuid.UUID
				for i, step := range tc.steps {
					step(f)
					if folders && i > 0 {
						for _, dir := range []string{"Blue Moves", "Duets", "Other"} {
							if _, err := os.Stat(filepath.Join(f.root, dir)); err == nil {
								f.scanFolder(filepath.Join(f.root, dir, "any"))
							}
						}
					} else {
						f.scan()
					}
					if i == 0 {
						entries = f.allEntries()
						f.use(entries[0])
					}
				}
				f.wantValues("after the scans", tc.want...)
				if now := f.allEntries(); !slices.Equal(now[:min(len(now), len(entries))], entries) {
					t.Errorf("the entries are %v, want %v", now, entries)
				}
				f.scan()
				f.wantValues("after one more", tc.want...)
				f.wantUsed("at the end", entries[0])
			})
		}
	}
}

// allEntries lists the library's songs, albums and artists, the oldest first.
func (f *missingFixture) allEntries() (ids []uuid.UUID) {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT id FROM media_items WHERE library_id = $1 AND deleted_at IS NULL ORDER BY created_at, id`, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if ids, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
		f.t.Fatal(err)
	}
	return ids
}

// Files are read again, and say what they said before. Nobody has to hear of that.
func TestIntegration_TagValues_NothingNew(t *testing.T) {
	f := newMissingFixture(t, "music")
	put := func() {
		for i, song := range []string{"Blue Moves/01 Tonight", "Blue Moves/02 Cage"} {
			f.putWith(song, append(pressing("A1", song, "elton"), "ORIGINALDATE=1976", "RELEASETYPE=album", "COMPILATION=1", "DISCTOTAL=2", fmt.Sprint("TRACKTOTAL=", 9+i))...)
		}
	}
	changed := func() (at string) {
		f.one(&at, `SELECT string_agg(updated_at::text, ', ' ORDER BY id) FROM media_items WHERE library_id = $1`, f.lib.ID)
		return at
	}
	put()
	f.scan()
	before := changed()
	put()
	f.scan()
	if after := changed(); after != before {
		t.Errorf("an entry was written:\n%s\n%s", before, after)
	}
}

// Two release groups are two albums. A tagger can give the songs of an album another one, and
// scans come in between.
func TestIntegration_TagValues_AnotherReleaseGroup(t *testing.T) {
	songs := []string{"01 Tonight", "02 Cage", "03 Chameleon", "04 Pilgrim"}
	for _, full := range []bool{true, false} {
		t.Run(fmt.Sprintf("full scans %v", full), func(t *testing.T) {
			f := newMissingFixture(t, "music")
			var paths []string
			for _, song := range songs {
				paths = append(paths, f.putWith("Blue Moves/"+song, pressing("A1", song, "elton")...))
			}
			f.scan()
			entries := f.entriesOf(paths)
			album := f.above(entries[0])[0]
			f.use(entries[0])
			f.favourite(album)
			for _, song := range songs {
				path := f.putWith("Blue Moves/"+song, pressing("B1", song, "elton")...)
				if full {
					f.scan()
				} else {
					f.scanFolder(path)
				}
			}
			f.scan()
			f.scan()
			f.wantMusic("at the end", "Elton John / Blue Moves: "+strings.Join(songs, ", "))
			f.wantEntriesOf("at the end", paths, entries)
			f.wantUsed("at the end", entries[0])
			if now := f.above(entries[0])[0]; now != album || !f.isFavourite(album) {
				t.Error("the album has another entry")
			}
			f.wantValues("at the end", "album Blue Moves: B1 B1 group B elton", "artist Elton John: elton elton", "track Cage: 02 Cage B1 group B elton elton",
				"track Chameleon: 03 Chameleon B1 group B elton elton", "track Pilgrim: 04 Pilgrim B1 group B elton elton", "track Tonight: 01 Tonight B1 group B elton elton")
		})
	}
}

// An album that was made of two with one title gets IDs, and these say so.
func TestIntegration_TagValues_TakenApart(t *testing.T) {
	f := newMissingFixture(t, "music")
	blue, green := []string{"01 My Name Is Jonas", "02 No One Else"}, []string{"03 Photograph", "04 Hash Pipe"}
	put := func(ids bool) (paths []string) {
		for i, songs := range [][]string{blue, green} {
			for _, song := range songs {
				var more []string
				if ids {
					more = pressing([]string{"B1", "G1"}[i], song, "weezer")
				}
				paths = append(paths, f.putWith("Weezer/"+song, append(more, "ARTIST=Weezer")...))
			}
		}
		return paths
	}
	paths := put(false)
	f.scan()
	f.wantMusic("without IDs", "Weezer / Weezer: 01 My Name Is Jonas, 02 No One Else, 03 Photograph, 04 Hash Pipe")
	entries := f.entriesOf(paths)
	f.use(entries[3])
	put(true)
	f.scan()
	f.scan()
	f.wantMusic("with IDs", "Weezer / Weezer: 01 My Name Is Jonas, 02 No One Else", "Weezer / Weezer: 03 Photograph, 04 Hash Pipe")
	f.wantEntriesOf("with IDs", paths, entries)
	f.wantUsed("with IDs", entries[3])
	f.wantValues("with IDs", "album Weezer: B1 B1 group B weezer", "album Weezer: G1 G1 group G weezer", "artist Weezer: weezer weezer",
		"track Hash Pipe: 04 Hash Pipe G1 group G weezer weezer", "track My Name Is Jonas: 01 My Name Is Jonas B1 group B weezer weezer",
		"track No One Else: 02 No One Else B1 group B weezer weezer", "track Photograph: 03 Photograph G1 group G weezer weezer")
}

// knowsNothing is a provider that has never heard of any music.
type knowsNothing struct{ provider }

func (knowsNothing) SearchArtist(context.Context, string) (*metadata.ArtistResult, error) {
	return nil, nil
}
func (knowsNothing) SearchAlbums(context.Context, string, string) ([]metadata.AlbumResult, error) {
	return nil, nil
}

// Cover Art Archive has covers by the IDs. An album without one is looked up when it gets them, and
// one that has a cover keeps it.
func TestIntegration_TagValues_Cover(t *testing.T) {
	for own, want := range map[string]string{"": "from the archive", "its own cover": "its own cover"} {
		t.Run(want, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
			enricher := scanner.NewEnricher(func() metadata.Agent { return nil },
				artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: named{}}), svc, func() []string { return []string{f.root} }, logger)
			enricher.SetMusicAgentFn(func() metadata.MusicAgent { return knowsNothing{} })
			enricher.SetAlbumCoverByMBIDFn(func() scanner.AlbumCoverByMBIDAgent { return coverArchive{} })
			f.sc = scanner.New(svc, enricher, manyReaders{}, logger)
			if own != "" {
				writeOld(t, filepath.Join(f.root, "Blue Moves", "cover.jpg"), []byte(own))
			}
			path := f.putWith("Blue Moves/01 Tonight")
			f.scan()
			f.putWith("Blue Moves/01 Tonight", pressing("A1", "tonight", "elton")...)
			f.scan()
			if _, err := enricher.LookUpMusic(context.Background()); err != nil {
				t.Fatal(err)
			}
			var poster string
			f.one(&poster, `SELECT COALESCE(poster_path, '') FROM media_items WHERE id = $1`, f.above(f.row(path).MediaItemID)[0])
			cover, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(poster)))
			if err != nil || string(cover) != want {
				t.Errorf("the cover is %q, %v, want %q", cover, err, want)
			}
		})
	}
}
