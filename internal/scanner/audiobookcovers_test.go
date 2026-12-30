package scanner

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
)

// openLibrary stands in for the servers that are asked for a cover, or for the portrait of an
// author. It has none if colour is empty.
type openLibrary struct {
	t      *testing.T
	colour string
	asked  int
}

func (o *openLibrary) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := http.StatusNotFound, []byte(nil)
	switch {
	case r.URL.Host == "openlibrary.org":
		o.asked++
		status, body = http.StatusOK, []byte(`{"docs":[]}`)
		if o.colour != "" {
			body = []byte(`{"docs":[{"cover_i":7}]}`)
		}
	case strings.HasPrefix(r.URL.Host, "covers."):
		colour := map[string]color.RGBA{"red": {R: 255, A: 255}, "green": {G: 255, A: 255}, "blue": {B: 255, A: 255}}[o.colour]
		img := image.NewRGBA(image.Rect(0, 0, 300, 300)) // a small one passes for an error
		draw.Draw(img, img.Bounds(), image.NewUniform(colour), image.Point{}, draw.Src)
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, nil); err != nil {
			o.t.Error(err)
		}
		status, body = http.StatusOK, b.Bytes()
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

// newBookLibrary is a coverLibrary with audiobooks.
func newBookLibrary(t *testing.T) (*coverLibrary, *openLibrary) {
	online, was := &openLibrary{t: t}, externalArtHTTPClient
	externalArtHTTPClient = &http.Client{Transport: online}
	t.Cleanup(func() { externalArtHTTPClient = was })
	l := newCoverLibrary(t)
	l.kind = "audiobook"
	return l, online
}

// isMade reports whether an item has a picture that a scan has made or looked up. An admin's isn't.
func (l *coverLibrary) isMade(item *media.Item) bool {
	path, _ := l.posterOf(item)
	_, made := l.s.madeFrom(context.Background(), path, item.ID)
	return made
}

func TestAudiobookCovers(t *testing.T) {
	const (
		dir  = "Jane Austen/Emma"
		keep = "as it is" // for a file that isn't written
	)
	chapters := []string{"01 Volume One", "02 Volume Two", "03 Volume Three"}
	type step func(l *coverLibrary, online *openLibrary, book *media.Item)
	in := func(colours ...string) step { // the pictures in the three files, or one for all
		return func(l *coverLibrary, _ *openLibrary, _ *media.Item) {
			for i, chapter := range chapters {
				if colour := colours[i%len(colours)]; colour != keep {
					l.song(dir+"/"+chapter, "Emma", colour)
				}
			}
		}
	}
	beside := func(colour string) step {
		return func(l *coverLibrary, _ *openLibrary, _ *media.Item) { l.picture(dir+"/cover.jpg", colour) }
	}
	without := func(l *coverLibrary, _ *openLibrary, _ *media.Item) {
		if err := os.Remove(l.path(dir + "/cover.jpg")); err != nil {
			l.t.Fatal(err)
		}
	}
	lock := func(name string) step {
		return func(l *coverLibrary, _ *openLibrary, _ *media.Item) { l.moveAway().bars = name }
	}
	other := func(name, colour string) step {
		return func(l *coverLibrary, _ *openLibrary, _ *media.Item) { l.picture(dir+"/"+name, colour) }
	}
	online := func(colour string) step {
		return func(_ *coverLibrary, o *openLibrary, _ *media.Item) { o.colour = colour }
	}
	again := func(l *coverLibrary, _ *openLibrary, _ *media.Item) { l.reprobe() }
	restart := func(l *coverLibrary, _ *openLibrary, _ *media.Item) { l.restart() }
	choose := func(colour string) step {
		return func(l *coverLibrary, _ *openLibrary, book *media.Item) { l.choose(book, dir, colour) }
	}
	older := func(colour string) step { // an older version has made the cover, or has looked it up
		return func(l *coverLibrary, _ *openLibrary, book *media.Item) {
			path, _ := l.posterOf(book)
			l.write(path, coloured(l.t, colour, 90))
		}
	}
	all := func(steps ...step) step {
		return func(l *coverLibrary, o *openLibrary, book *media.Item) {
			for _, s := range steps {
				s(l, o, book)
			}
		}
	}
	redBeside := all(in(""), beside("red"))
	for _, tc := range []struct {
		name  string
		steps []step   // each followed by a scan; the first one adds the book
		want  []string // the cover after each
	}{
		{"beside the files", []step{redBeside, beside("blue"), beside("green")}, []string{"red", "blue", "green"}},
		{"beside the files, and they are read again", []step{redBeside, all(beside("blue"), again), again}, []string{"red", "blue", "blue"}},
		{"beside the files, under a name that goes first", []step{all(in(""), other("Folder.JPG", "red")), beside("blue"), other("Folder.JPG", "green")}, []string{"red", "blue", "blue"}},
		{"beside the files, under a name that is for albums", []step{all(in(""), other("front.jpg", "red")), other("album.jpg", "blue"), again}, []string{"none", "none", "none"}},
		{"in all files", []step{in("red"), in("blue"), in("green")}, []string{"red", "blue", "green"}},
		{"in one file after the other", []step{in("red"), in("blue", keep, keep), in(keep, "blue", keep), in(keep, keep, "blue")}, []string{"red", "red", "red", "blue"}},
		{"one for each file", []step{in("red", "green", "blue"), in("red", "green", "blue"), again}, []string{"red", "red", "red"}},
		{"one for each file now", []step{in("red"), in("green", "blue", "blue"), again}, []string{"red", "green", "green"}},
		{"the one beside goes first", []step{all(in("green"), beside("red")), in("blue"), beside("blue"), all(beside("green"), again)}, []string{"red", "red", "blue", "green"}},
		{"there is one beside the files now", []step{in("red"), beside("blue"), in("green")}, []string{"red", "blue", "blue"}},
		{"there is the same one beside the files now", []step{in("red"), all(beside("red"), again), beside("blue")}, []string{"red", "red", "blue"}},
		{"there is none beside the files now", []step{all(in("green"), beside("red")), without, again, in("blue")}, []string{"red", "green", "green", "blue"}},
		{"there is none at all now", []step{redBeside, all(without, again), again}, []string{"red", "red", "red"}},
		{"there is none in the files now", []step{in("red"), in(""), again}, []string{"red", "red", "red"}},
		{"there wasn't any", []step{in(""), beside("blue")}, []string{"none", "blue"}},
		{"there wasn't any, and the files get it", []step{in(""), in("blue")}, []string{"none", "blue"}},
		{"one that can't be read", []step{redBeside, beside("broken"), again, beside("blue")}, []string{"red", "red", "red", "blue"}},
		{"a file can't be read", []step{in("red"), all(lock("02 Volume"), in("blue", keep, "blue")), all(lock(""), in(keep, "blue", keep))}, []string{"red", "red", "blue"}},

		{"an admin has chosen one", []step{redBeside, choose("green"), beside("blue"), in("blue"), again}, []string{"red", "green", "green", "green", "green"}},
		{"there wasn't any, and an admin has chosen one", []step{in(""), choose("green"), all(in("blue"), beside("blue")), again}, []string{"none", "green", "green", "green"}},
		{"one was looked up", []step{all(in(""), online("green")), online("red"), again}, []string{"green", "green", "green"}},
		{"one was looked up, and there is one beside the files now", []step{all(in(""), online("green")), beside("red"), beside("blue")}, []string{"green", "red", "blue"}},
		{"one was looked up, and there is one in a file now", []step{all(in(""), online("green")), in(keep, "red", keep), again}, []string{"green", "red", "red"}},

		{"an older version made it, from the one beside", []step{redBeside, older("red"), beside("blue")}, []string{"red", "red", "blue"}},
		{"an older version made it, from the one beside, and they are read again", []step{redBeside, all(older("red"), again), all(beside("blue"), again)}, []string{"red", "red", "blue"}},
		{"an older version made it, from the one in the files", []step{in("red"), all(older("red"), again), in("blue")}, []string{"red", "red", "blue"}},
		{"an older version made it, and nothing else is there", []step{in("red"), all(older("red"), again)}, []string{"red", "red"}},
		{"an older version made it, and there is a new one beside the files while one can't be read", []step{redBeside, all(older("red"), lock("02 Volume"), beside("blue")), lock("")}, []string{"red", "red", "blue"}},
		{"an older version made it, from another file's", []step{in("green", "red", "red"), all(older("red"), again), again, in("green")}, []string{"green", "red", "red", "green"}},
		{"an older version kept it", []step{all(in(""), beside("blue")), all(older("red"), again)}, []string{"blue", "blue"}},
		{"an older version looked it up", []step{all(in(""), online("green")), all(older("green"), again), again, beside("blue")}, []string{"green", "green", "green", "blue"}},

		{"a new one is older than the cover, after a restart", []step{redBeside, all(restart, beside("blue")), all(restart, again)}, []string{"red", "red", "blue"}},
		{"a new one is newer than the cover, after a restart", []step{redBeside, all(restart, beside("blue"), func(l *coverLibrary, _ *openLibrary, _ *media.Item) {
			l.date(l.path(dir+"/cover.jpg"), time.Now().Add(time.Minute))
		})}, []string{"red", "blue"}},
	} {
		for i := range 4 {
			watched, remote := i%2 == 1, i/2 == 1
			t.Run(fmt.Sprintf("%s/watched=%v,remote=%v", tc.name, watched, remote), func(t *testing.T) {
				l, online := newBookLibrary(t)
				if remote {
					l.moveAway()
				}
				var book, author *media.Item
				shown := func(item *media.Item) string {
					if item == nil {
						return " none"
					}
					path, colour := l.posterOf(item)
					return path + " " + colour
				}
				for i, step := range tc.steps {
					step(l, online, book)
					stored, was := l.set, [2]string{shown(book), shown(author)}
					folder := ""
					if watched && i > 0 {
						folder = dir
					}
					l.scan(folder)
					book, author = l.item("audiobook", "Emma"), l.item("book_author", "Jane Austen")
					path, got := l.posterOf(book)
					if got != tc.want[i] {
						t.Fatalf("after step %d, the cover is %s, want %s", i+1, got, tc.want[i])
					}
					// The author has the cover of the first book, unless an admin has just set that.
					if shared, colour := l.posterOf(author); (shared != "" || l.isMade(book)) && (shared != path || colour != got) {
						t.Errorf("after step %d, the author has %s at %s, the book %s at %s", i+1, colour, shared, got, path)
					}
					// Clients load a cover again if its path is stored.
					want := 0
					for i, item := range []*media.Item{book, author} {
						if shown(item) != was[i] {
							want++
						}
					}
					if l.set-stored != want {
						t.Errorf("after step %d, paths were stored %d times, want %d; the covers were %q, and are %q and %q", i+1, l.set-stored, want, was, shown(book), shown(author))
					}
				}
				if online.asked > 0 && tc.want[0] != "none" && !strings.Contains(tc.name, "looked") {
					t.Errorf("OpenLibrary was asked %d times about a book that had a cover from the start", online.asked)
				}
				// Nothing is left to do.
				written := func() (at time.Time) {
					if path, _ := l.posterOf(book); path != "" {
						info, err := os.Stat(path)
						if err != nil {
							t.Fatal(err)
						}
						at = info.ModTime()
					}
					return at
				}
				before, asked := written(), online.asked
				l.scan("")
				if _, got := l.posterOf(book); got != tc.want[len(tc.want)-1] || !written().Equal(before) || online.asked != asked {
					t.Errorf("one more scan makes the cover %s, writes it again: %v, and asks online %d times", got, !written().Equal(before), online.asked-asked)
				}
				if path, _ := l.posterOf(book); path != "" && l.isMade(book) {
					if made, _ := l.s.madeFrom(context.Background(), path, book.ID); made.Of != book.ID || made.Picture == "" {
						t.Errorf("the cover doesn't say what it was made from: %+v", made)
					}
				}
			})
		}
	}
}

// A file in the folder of an author is a book. If there are several, a picture beside them is only for
// those that have no cover: it can be the author's portrait. If there is one, it is that one's.
func TestAudiobookCovers_LooseFiles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		has   string // the picture in its file
		found string // what OpenLibrary has for it
		alone bool
		want  [6]string
	}{
		{"alone", "red", "", true, [6]string{"red", "blue", "green", "green", "green", "green"}},
		{"alone, and looked up", "", "red", true, [6]string{"red", "blue", "green", "green", "green", "green"}},
		{"with one of its own", "red", "", false, [6]string{"red", "red", "red", "blue", "blue", "blue"}},
		{"with none", "", "", false, [6]string{"none", "blue", "green", "green", "green", "green"}},
		{"looked up", "", "red", false, [6]string{"red", "red", "red", "blue", "blue", "blue"}},
		{"from an older version, with one of its own", "red", "older", false, [6]string{"red", "red", "red", "blue", "blue", "blue"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, online := newBookLibrary(t)
			if online.colour = tc.found; tc.found == "older" {
				online.colour = ""
			}
			if !tc.alone {
				l.song("Jane Austen/02 Persuasion", "", "green")
			}
			const book = "Jane Austen/01 Emma"
			for i, step := range []func(){
				func() { l.song(book, "", tc.has) },
				func() { l.picture("Jane Austen/folder.jpg", "blue") },
				func() { l.picture("Jane Austen/folder.jpg", "green") },
				func() { l.song(book, "", "blue") },
				func() { l.reprobe() },
				func() { l.song(book, "", "") },
			} {
				step()
				l.scan("")
				path, got := l.posterOf(l.item("audiobook", "Emma"))
				if got != tc.want[i] {
					t.Errorf("after step %d, the cover is %s, want %s", i+1, got, tc.want[i])
				}
				if i == 0 && tc.found == "older" {
					l.write(path, coloured(t, "red", 90))
				}
			}
		})
	}
}

// Two files in the folder of an author can be one book, one of them as .mp3, say.
func TestAudiobookCovers_TwoFiles(t *testing.T) {
	l, _ := newBookLibrary(t)
	l.song("Jane Austen/01 Emma", "", "red")
	l.song("Jane Austen/02 Emma", "", "blue")
	l.scan("")
	book := l.item("audiobook", "Emma")
	if files, _ := l.GetFiles(context.Background(), book.ID); len(files) != 2 {
		t.Fatalf("the book has %d files", len(files))
	}
	for i, again := range []func(){func() {}, l.reprobe, func() { l.song("Jane Austen/02 Emma", "", "green") }} {
		again()
		l.scan("")
		if _, got := l.posterOf(book); got != "red" {
			t.Errorf("after %d, the cover is %s, and the first file still has a red one", i+1, got)
		}
	}
	l.song("Jane Austen/01 Emma", "", "green")
	l.scan("")
	if _, got := l.posterOf(book); got != "green" {
		t.Errorf("the cover is %s, and both files have a green one", got)
	}
}

// The files of a new book are read at the same time, and aren't in the database before that. It has
// one cover, also if they are in two folders.
func TestAudiobookCovers_NewBook(t *testing.T) {
	l, _ := newBookLibrary(t)
	l.moveAway()
	author := &media.Item{ID: uuid.New(), LibraryID: l.id, Type: "book_author", Title: "Jane Austen"}
	book := &media.Item{ID: uuid.New(), LibraryID: l.id, Type: "audiobook", Title: "Emma", ParentID: &author.ID}
	l.items[author.ID], l.items[book.ID] = author, book
	ctx, start := withScanState(context.Background(), &scanState{}), make(chan struct{})
	var files sync.WaitGroup
	for i := range 8 {
		path := l.song(fmt.Sprintf("Jane Austen/Emma vol %d/%02d Chapter", i%2+1, i+1), "Emma", "red")
		readBook, readAuthor := *book, *author // before they have a cover
		files.Add(1)
		go func() {
			defer files.Done()
			<-start
			l.s.extractAudiobookArt(ctx, &readBook, &readAuthor, path, []string{l.root})
		}()
	}
	close(start)
	files.Wait()
	for _, item := range []*media.Item{book, author} {
		if _, got := l.posterOf(l.items[item.ID]); got != "red" {
			t.Errorf("the %s has %s", item.Type, got)
		}
	}
	if l.puts != 1 || l.set != 2 {
		t.Errorf("the cover was written %d times, and its path %d times", l.puts, l.set)
	}
}

// One file after the other can ask what the others have. They are only listed and read once for that,
// and not at all if each has the same picture as the cover.
func TestAudiobookCovers_Reads(t *testing.T) {
	const n = 30
	const own, older, chosen = "", "from an older version", "chosen"
	for _, tc := range []struct {
		name      string
		cover     string // where the book's is from
		lost      string
		last, now string // the pictures in the last file, and in the others
		want      string
		times     int // the files are read for their pictures; each reads its own one
		lists     int
	}{
		{"the same one", own, "", "red", "red", "red", 1, 0},
		{"another one", own, "", "blue", "blue", "blue", 2, 1},
		{"the last file has the old one", own, "", "red", "blue", "red", 2, 1},
		{"another one", older, "", "blue", "blue", "blue", 3, 1},
		{"another one, and a file can't be read", older, "29 Chapter", "blue", "blue", "red", 2, 1},
		{"another one", chosen, "", "blue", "blue", "green", 0, 0},
	} {
		t.Run(tc.name+", "+tc.cover, func(t *testing.T) {
			l, _ := newBookLibrary(t)
			put := func(last, others string) {
				for i := range n {
					colour := others
					if i == n-1 {
						colour = last
					}
					l.song(fmt.Sprintf("Jane Austen/Emma/%02d Chapter %d", i+1, i+1), "Emma", colour)
				}
			}
			put("red", "red")
			l.scan("")
			book := l.item("audiobook", "Emma")
			switch tc.cover {
			case chosen:
				l.choose(book, "Jane Austen/Emma", "green")
			case older:
				path, _ := l.posterOf(book)
				l.write(path, coloured(t, "red", 90))
			}
			put(tc.last, tc.now)
			count := &openedStore{coverLibrary: l}
			l.s.WithMediaStore(count)
			l.bars, l.list = tc.lost, 0
			l.scan("")
			if _, got := l.posterOf(book); got != tc.want {
				t.Errorf("the cover is %s, want %s", got, tc.want)
			}
			// A scan opens each file for its hash and its tags, too.
			if most := (2 + tc.times) * n; count.opened > most || l.list != tc.lists {
				t.Errorf("%d files were opened %d times, and listed %d times, want %d at most, and %d", n, count.opened, l.list, most, tc.lists)
			}
		})
	}
}

// A book without a cover, and without anything that could be one, isn't read again after a restart.
func TestAudiobookCovers_NoneAfterARestart(t *testing.T) {
	l, _ := newBookLibrary(t)
	l.song("Jane Austen/Emma/01 Volume One", "Emma", "")
	l.scan("")
	l.restart()
	count := &openedStore{coverLibrary: l}
	l.s.WithMediaStore(count)
	l.scan("")
	if count.opened != 0 {
		t.Errorf("its file was opened %d times", count.opened)
	}
}

// A book in a series has its author two levels up. When it gets another cover, so does the author,
// although no file has changed. Its files are in a folder of their own, so a picture there is for it,
// and goes before those in the files.
func TestAudiobookCovers_Series(t *testing.T) {
	l, _ := newBookLibrary(t)
	l.song("Isaac Asimov/Foundation/Second Foundation/01 Prologue", "Second Foundation", "red")
	l.song("Isaac Asimov/Foundation/Second Foundation/02 The Mule", "Second Foundation", "red")
	l.scan("")
	book, author := l.item("audiobook", "Second Foundation"), l.item("book_author", "Isaac Asimov")
	for _, colour := range []string{"blue", "green"} {
		l.picture("Isaac Asimov/Foundation/Second Foundation/cover.jpg", colour)
		stored := l.set
		l.scan("")
		for _, item := range []*media.Item{book, author} {
			if _, got := l.posterOf(item); got != colour {
				t.Errorf("the %s has %s, want %s", item.Type, got, colour)
			}
		}
		if l.set-stored != 2 {
			t.Errorf("%d paths were stored, want that of the book and that of the author", l.set-stored)
		}
	}
}

// "Emma vol 1" and "Emma vol 2" are one book. It has one cover, and the second folder doesn't change
// that, whether the first one is the scan's or an admin's.
func TestAudiobookCovers_TwoFolders(t *testing.T) {
	const one, two = "Jane Austen/Emma vol 1", "Jane Austen/Emma vol 2"
	for _, chosen := range []string{"", one, two} {
		t.Run(chosen, func(t *testing.T) {
			l, _ := newBookLibrary(t)
			put := func(first, second string) {
				l.picture(one+"/cover.jpg", first)
				l.picture(two+"/cover.jpg", second)
				l.song(one+"/01 Volume One", "Emma", "")
				l.song(two+"/02 Volume Two", "Emma", "")
			}
			put("red", "green")
			l.scan("")
			book, want := l.item("audiobook", "Emma"), "red"
			if chosen != "" {
				l.choose(book, chosen, "blue")
				want = "blue"
			}
			at, _ := l.posterOf(book)
			for i, again := range []func(){
				func() { l.reprobe(); l.scan("") },
				func() { put("red", "green"); l.scan("") },
				func() { l.reprobe(); l.scan(two) },
				func() { l.picture(two+"/cover.jpg", "blue"); l.scan(two) },
			} {
				again()
				if path, got := l.posterOf(book); got != want || path != at {
					t.Fatalf("after %d, the cover is %s in %s, want %s in %s", i+1, got, path, want, at)
				}
			}
			if chosen == "" {
				want = "green"
			}
			put("green", "green")
			l.scan("")
			if _, got := l.posterOf(book); got != want {
				t.Errorf("with a new picture in both folders, the cover is %s, want %s", got, want)
			}
		})
	}
}

// The files of a book get another folder. The cover goes along, also for the author who has the same.
func TestAudiobookCovers_Moved(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		t.Run(fmt.Sprintf("chosen=%v", chosen), func(t *testing.T) {
			l, _ := newBookLibrary(t)
			from, to := l.song("Jane Austen/Emma vol 1/01 Volume One", "Emma", ""), l.path("Jane Austen/Emma/01 Volume One.flac")
			l.picture("Jane Austen/Emma vol 1/cover.jpg", "red")
			l.scan("")
			book, author, want := l.item("audiobook", "Emma"), l.item("book_author", "Jane Austen"), "red"
			if chosen {
				l.choose(book, "Jane Austen/Emma vol 1", "green")
				want = "green"
			}
			old, _ := l.posterOf(book)
			if err := os.Mkdir(l.path("Jane Austen/Emma"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(from, to); err != nil {
				t.Fatal(err)
			}
			l.scan("")
			path, got := l.posterOf(book)
			if got != want || path == old {
				t.Errorf("the cover is %s in %s, want %s in the new folder", got, path, want)
			}
			if shared, colour := l.posterOf(author); shared != path || colour != want {
				t.Errorf("the author has %s at %s, the book's is at %s", colour, shared, path)
			}
			if _, err := os.Stat(old); err == nil {
				t.Error("the old cover is still there")
			}
		})
	}
}

// An author who has a portrait keeps it, whatever covers the books get.
func TestAudiobookCovers_Portrait(t *testing.T) {
	l, _ := newBookLibrary(t)
	l.song("Jane Austen/Emma/01 Volume One", "Emma", "red")
	l.scan("")
	author := l.item("book_author", "Jane Austen")
	l.choose(author, "Jane Austen", "green")
	portrait := *author.PosterPath
	for _, colour := range []string{"blue", "red"} {
		l.picture("Jane Austen/Emma/cover.jpg", colour)
		l.scan("")
		if _, got := l.posterOf(l.item("audiobook", "Emma")); got != colour {
			t.Errorf("the cover is %s, want %s", got, colour)
		}
		if _, got := l.posterOf(author); got != "green" || *author.PosterPath != portrait {
			t.Errorf("the author has %s at %s", got, *author.PosterPath)
		}
	}
	// If it is lost, the book's cover takes its place.
	author.PosterPath = nil
	l.reprobe()
	l.scan("")
	if _, got := l.posterOf(author); got != "red" {
		t.Errorf("without the portrait, the author has %s", got)
	}
}

// What was looked up says so, and isn't taken for a cover from the files, or for an admin's. The author
// has it, too.
func TestAudiobookCovers_LookedUp(t *testing.T) {
	l, online := newBookLibrary(t)
	online.colour = "green"
	l.song("Jane Austen/Emma/01 Volume One", "Emma", "")
	l.scan("")
	book := l.item("audiobook", "Emma")
	path, _ := l.posterOf(book)
	if shared, got := l.posterOf(l.item("book_author", "Jane Austen")); shared != path || got != "green" {
		t.Errorf("the author has %s at %s", got, shared)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if made, ok := artwork.MadeFrom(data[:artwork.MadeHead]); !ok || !made.LookedUp || made.Of != book.ID || made.Picture == "" {
		t.Errorf("%+v, %v", made, ok)
	}
}
