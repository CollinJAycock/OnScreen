package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// An admin has set a picture, and wants the one from the files back.
func TestPosterFromFiles(t *testing.T) {
	const blueMoves = "Elton John/Blue Moves"
	type library func(l *coverLibrary)
	song := func(name, picture string) library {
		return func(l *coverLibrary) { l.song(name, "Blue Moves", picture) }
	}
	picture := func(name, colour string) library {
		return func(l *coverLibrary) { l.picture(name, colour) }
	}
	in := func(parts ...library) library {
		return func(l *coverLibrary) {
			for _, put := range parts {
				put(l)
			}
		}
	}
	for _, tc := range []struct {
		name   string
		of     string // "album", or "artist"
		files  library
		chosen string // the folder that the chosen one lies in
		want   string // the picture from the files, "" if there is none
		folder string // that it goes into
	}{
		{"in the songs", "album", in(song(blueMoves+"/01 Tonight", "red"), song(blueMoves+"/02 Cage", "red")), blueMoves, "red", blueMoves},
		{"beside them", "album", in(song(blueMoves+"/01 Tonight", ""), picture(blueMoves+"/folder.jpg", "red")), blueMoves, "red", blueMoves},
		{"in the second song", "album", in(song(blueMoves+"/01 Tonight", ""), song(blueMoves+"/02 Cage", "red")), blueMoves, "red", blueMoves},
		{"in the song, and another one beside it", "album", in(song(blueMoves+"/01 Tonight", "red"), picture(blueMoves+"/cover.jpg", "blue")), blueMoves, "red", blueMoves},
		{"beside the first song, and another one in the second", "album", in(song(blueMoves+"/01 Tonight", ""), song(blueMoves+"/02 Cage", "blue"), picture(blueMoves+"/cover.jpg", "red")), blueMoves, "red", blueMoves},
		{"one that can't be read, and another one", "album", in(song(blueMoves+"/01 Tonight", "broken"), song(blueMoves+"/02 Cage", "red")), blueMoves, "red", blueMoves},
		{"with the second disc", "album", in(song(blueMoves+"/CD1/01 Tonight", ""), song(blueMoves+"/CD2/02 Cage", ""), picture(blueMoves+"/CD2/cover.jpg", "red")), blueMoves + "/CD1", "red", blueMoves + "/CD1"},
		{"one that can't be read", "album", song(blueMoves+"/01 Tonight", "broken"), blueMoves, "", blueMoves},
		{"none", "album", in(song(blueMoves+"/01 Tonight", ""), picture("Elton John/artist.jpg", "red")), blueMoves, "", blueMoves},

		{"in the artist's folder", "artist", in(song(blueMoves+"/01 Tonight", "blue"), picture("Elton John/artist.jpg", "red")), "Elton John", "red", "Elton John"},
		{"in the artist's folder, and the old one with an album", "artist", in(song(blueMoves+"/01 Tonight", ""), picture("Elton John/artist.jpg", "red")), blueMoves, "red", "Elton John"},
		{"in the artist's second folder", "artist", in(song(blueMoves+"/01 Tonight", ""), song("John, Elton/Rock/01 Daniel", ""), picture("John, Elton/artist.jpg", "red")), "Elton John", "red", "John, Elton"},
		{"none of the artist", "artist", in(song(blueMoves+"/01 Tonight", "blue"), picture(blueMoves+"/cover.jpg", "blue")), "Elton John", "", "Elton John"},
		{"one beside the folders of all artists", "artist", in(song("Elton John/01 Tonight", ""), picture("artist.jpg", "blue")), "Elton John", "", "Elton John"},
	} {
		t.Run(tc.of+", "+tc.name, func(t *testing.T) {
			l := newCoverLibrary(t)
			tc.files(l)
			l.scan("")
			var item *media.Item
			for _, i := range l.items {
				if i.Type == tc.of {
					item = i
				}
			}
			l.pick(item, tc.chosen, "green")
			old, _ := l.posterOf(item)

			stored := l.set
			err := l.s.PosterFromFiles(context.Background(), item, []string{l.root})
			path, got := l.posterOf(item)
			if tc.want == "" {
				if !errors.Is(err, ErrNoPictureInFiles) || got != "green" || path != old || l.set != stored {
					t.Errorf("%v, and the picture is %s in %s; its path was stored %d times", err, got, path, l.set-stored)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want || filepath.Dir(path) != l.path(tc.folder) || l.set != stored+1 {
				t.Errorf("the picture is %s in %s; its path was stored %d times", got, path, l.set-stored)
			}
			if _, err := os.Stat(old); path != old && err == nil {
				t.Error("the old one is still there")
			}
			// A second time is no harm, and a scan keeps it: it is as if there had never been another one.
			if err := l.s.PosterFromFiles(context.Background(), item, []string{l.root}); err != nil {
				t.Error(err)
			}
			if made, ok := l.s.madeFrom(context.Background(), path, item.ID); !ok || made.Of != item.ID || made.Picture == "" {
				t.Errorf("it doesn't say what it was made from: %+v", made)
			}
			l.reprobe()
			l.scan("")
			if again, got := l.posterOf(item); got != tc.want || again != path {
				t.Errorf("a scan makes it %s in %s", got, again)
			}
		})
	}
}

// Up to v1.1.2, all albums in a folder had its poster.jpg. That isn't only this one's, and can be the
// user's own file.
func TestPosterFromFiles_LeavesOthers(t *testing.T) {
	l := newCoverLibrary(t)
	l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "red")
	l.scan("")
	album, shared := l.item("album", "Blue Moves"), "Elton John/Blue Moves/poster.jpg"
	l.picture(shared, "green")
	album.PosterPath = &shared
	if err := l.s.PosterFromFiles(context.Background(), album, []string{l.root}); err != nil {
		t.Fatal(err)
	}
	if path, got := l.posterOf(album); got != "red" || filepath.Base(path) != album.ID.String()+"-poster.jpg" {
		t.Errorf("the cover is %s in %s", got, path)
	}
	if _, err := os.Stat(l.path(shared)); err != nil {
		t.Errorf("the old one: %v", err)
	}
}

// From then on, a scan takes over a new one again.
func TestPosterFromFiles_FollowsThemAgain(t *testing.T) {
	l := newCoverLibrary(t)
	put := func(colour string) {
		l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", colour)
		l.picture("Elton John/artist.jpg", colour)
	}
	put("red")
	l.scan("")
	for _, item := range []*media.Item{l.item("album", "Blue Moves"), l.item("artist", "Elton John")} {
		l.pick(item, map[string]string{"album": "Elton John/Blue Moves", "artist": "Elton John"}[item.Type], "green")
		put("red")
		l.scan("")
		if _, got := l.posterOf(item); got != "green" {
			t.Fatalf("the picture of the %s is %s", item.Type, got)
		}
		if err := l.s.PosterFromFiles(context.Background(), item, []string{l.root}); err != nil {
			t.Fatal(err)
		}
		for _, colour := range []string{"blue", "red"} {
			put(colour)
			l.scan("")
			if _, got := l.posterOf(item); got != colour {
				t.Errorf("the picture of the %s is %s, want %s", item.Type, got, colour)
			}
		}
	}
}

// What goes wrong is no reason to say that there is no picture, or to drop the old one.
func TestPosterFromFiles_Fails(t *testing.T) {
	for name, breaks := range map[string]func(l *coverLibrary){
		"the disk is full":          func(l *coverLibrary) { l.full = true },
		"the database is gone":      func(l *coverLibrary) { l.lost = true },
		"the songs can't be listed": func(l *coverLibrary) { l.mixedErr = errors.New("connection lost") },
		"a song can't be read":      func(l *coverLibrary) { l.bars = "01 Tonight" },
	} {
		t.Run(name, func(t *testing.T) {
			l := newCoverLibrary(t).moveAway()
			l.song("Elton John/Blue Moves/01 Tonight", "Blue Moves", "red")
			l.scan("")
			album := l.item("album", "Blue Moves")
			l.pick(album, "Elton John/Blue Moves", "green")
			breaks(l)
			err := l.s.PosterFromFiles(context.Background(), album, []string{l.root})
			if err == nil || errors.Is(err, ErrNoPictureInFiles) {
				t.Errorf("got %v", err)
			}
			if _, got := l.posterOf(album); got != "green" && name != "the database is gone" {
				t.Errorf("the cover is %s", got)
			}
		})
	}
}
