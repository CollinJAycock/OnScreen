package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
)

// renamedBooks is a library of audiobooks whose files get other names. It knows them again by their content,
// a chapter goes along with its file, and an entry that a scan has made can make way for an older one, as
// with the database.
type renamedBooks struct {
	*coverLibrary
	was       map[uuid.UUID]string // what the entries were called at first
	made      map[uuid.UUID]bool   // since then
	slowly    bool                 // there is a scan after each move
	unlisted  bool                 // ListFilePathsBelow fails
	unmovable bool                 // TakePlace fails
}

// newRenamedBooks reads files such as "Jane Austen/Emma/01 Volume One", with their titles in the tags, but for those
// with a "!" at the end. They are FLAC files, or have an extension. Each folder with files has a cover, or a scan
// would look for one online.
func newRenamedBooks(t *testing.T, files ...string) *renamedBooks {
	l := &renamedBooks{coverLibrary: newCoverLibrary(t), was: map[uuid.UUID]string{}, made: map[uuid.UUID]bool{}}
	l.kind = "audiobook"
	l.s = New(l, nil, serialConc{}, slog.New(slog.DiscardHandler))
	l.s.probeFile = func(context.Context, string) (*ProbeResult, error) { return &ProbeResult{}, nil }
	for i, file := range files {
		file, untitled := strings.CutSuffix(file, "!")
		if path.Ext(file) == "" {
			file += ".flac"
		}
		name, title := l.path(file), strings.TrimSuffix(path.Base(file), path.Ext(file))
		if _, after, ok := strings.Cut(title, " "); ok && title[0] <= '9' {
			title = after
		}
		if title = "TITLE=" + title; untitled {
			title = "TITLE="
		}
		tags := []string{title, "COMMENT=" + strings.Repeat(".", i)}
		if path.Dir(file) == "." { // at the top of the library
			tags = append(tags, "ARTIST=Jane Austen")
		}
		writeTaggedFLAC(t, name, tags...)
		l.date(name, time.Now().Add(-time.Hour))
		l.picture(path.Dir(file)+"/cover.jpg", "red")
	}
	l.scan("")
	for id, item := range l.items {
		l.was[id] = item.Title
	}
	clear(l.made)
	return l
}

func (l *renamedBooks) MoveMissingFile(_ context.Context, _ uuid.UUID, hash, to string) (*media.File, string, error) {
	for i, from := range l.rows {
		file := l.fileByPath[from]
		if _, err := os.Stat(from); err == nil || file.FileHash == nil || *file.FileHash != hash {
			continue
		}
		delete(l.fileByPath, from)
		file.FilePath, file.Status = to, "missing"
		l.fileByPath[to], l.rows[i] = file, to
		moved := *file
		return &moved, from, nil
	}
	return nil, "", media.ErrNotFound
}

func (l *renamedBooks) FindOrCreateItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	return l.FindOrCreateHierarchyItem(ctx, p)
}

func (l *renamedBooks) FindOrCreateHierarchyItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	for _, item := range l.items {
		if item.Type == p.Type && media.SameTitle(item.Title, p.Title) && derefUUID(item.ParentID) == derefUUID(p.ParentID) {
			return l.GetItem(ctx, item.ID)
		}
	}
	if p.Corrected != nil {
		if known := p.Corrected(); known != nil {
			item := l.items[known.ID]
			if derefUUID(item.ParentID) != derefUUID(p.ParentID) {
				item.Index = p.Number
			}
			l.refile(item, p.ParentID, p.Title)
			return l.GetItem(ctx, item.ID)
		}
	}
	item, err := l.mockMediaService.FindOrCreateHierarchyItem(ctx, p)
	l.made[item.ID] = true
	if err != nil {
		return nil, err
	}
	return l.GetItem(ctx, item.ID)
}

func (l *renamedBooks) refile(item *media.Item, parent *uuid.UUID, title string) {
	if item.ParentID = parent; !slices.Contains(item.LockedFields, media.FieldTitle) {
		item.Title = title
	}
}

func (l *renamedBooks) ListFilePathsBelow(ctx context.Context, item uuid.UUID) ([]string, error) {
	if l.unlisted {
		return nil, errors.New("connection lost")
	}
	paths, err := l.coverLibrary.ListFilePathsBelow(ctx, item)
	return slices.DeleteFunc(paths, func(path string) bool { return l.fileByPath[path].Status != "active" }), err
}

func (l *renamedBooks) TakePlace(_ context.Context, olderID, newerID uuid.UUID) (bool, error) {
	older, newer := l.items[olderID], l.items[newerID]
	if l.unmovable {
		return false, errors.New("connection lost")
	}
	if older == nil || newer == nil || !l.made[newerID] {
		return false, nil
	}
	for _, item := range l.items {
		if derefUUID(item.ParentID) != newerID {
			continue
		}
		for _, left := range l.items { // which has no file any more
			if derefUUID(left.ParentID) == olderID && left.Index != nil && item.Index != nil && *left.Index == *item.Index {
				left.Index = nil
			}
		}
		item.ParentID = &older.ID
	}
	for _, file := range l.fileByPath {
		if file.MediaItemID == newerID {
			file.MediaItemID = olderID
		}
	}
	delete(l.items, newerID)
	if derefUUID(older.ParentID) != derefUUID(newer.ParentID) {
		older.Index = newer.Index
	}
	l.refile(older, newer.ParentID, newer.Title)
	return true, nil
}

func (l *renamedBooks) RenumberTracks(_ context.Context, _ uuid.UUID, numbers []media.TrackNumber) error {
	for _, number := range numbers {
		l.items[number.ID].Index = &number.Number
	}
	return nil
}

// move gives a file or a folder another name.
func (l *renamedBooks) move(from, to string) {
	l.t.Helper()
	if err := os.MkdirAll(filepath.Dir(l.path(to)), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.Rename(l.path(from), l.path(to)); err != nil {
		l.t.Fatal(err)
	}
	if path.Ext(to) != "" {
		l.picture(path.Dir(to)+"/cover.jpg", "red")
	}
}

// books lists the files with their entries: "Jane Austen / Emma (1815) <Emma> / 1 Volume One" is a chapter of a
// book that was called "Emma" at first. One that wasn't there is "<new>".
func (l *renamedBooks) books() (out []string) {
	for path, file := range l.fileByPath {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		var line []string
		for id := &file.MediaItemID; id != nil; {
			item := l.items[*id]
			title := item.Title
			if item.Index != nil {
				title = fmt.Sprint(*item.Index, " ", title)
			}
			if was, known := l.was[item.ID]; !known {
				title += " <new>"
			} else if was != item.Title {
				title += " <" + was + ">"
			}
			line, id = append([]string{title}, line...), item.ParentID
		}
		out = append(out, strings.Join(line, " / "))
	}
	slices.Sort(out)
	return out
}

func (l *renamedBooks) wantBooks(when string, want ...string) {
	l.t.Helper()
	slices.Sort(want)
	if got := l.books(); !slices.Equal(got, want) {
		l.t.Errorf("%s, the library has\n  %s, want\n  %s", when, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func (l *renamedBooks) edit(title, to string) {
	for _, item := range l.items {
		if item.Title == title {
			item.Title, item.LockedFields = to, []string{media.FieldTitle}
		}
	}
}

// The folder of an audiobook gets another name, or that of its author or series, or the book is moved. It is
// still the same entry, and so are its chapters.
func TestRenamedAudiobooks(t *testing.T) {
	slowly := func(l *renamedBooks) { l.slowly = true }
	emma := []string{"Jane Austen/Emma/01 Volume One", "Jane Austen/Emma/02 Volume Two"}
	foundation := []string{"Isaac Asimov/Foundation/Foundation/01 The Mayors", "Isaac Asimov/Foundation/Second Foundation/01 The Mule"}
	for _, tc := range []struct {
		name  string
		files []string
		as    func(l *renamedBooks)
		moves [][2]string
		want  []string
	}{
		{"the book", emma, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}},
			[]string{"Jane Austen / Emma (1815) <Emma> / 1 Volume One", "Jane Austen / Emma (1815) <Emma> / 2 Volume Two"}},
		{"the author", append([]string{"Jane Austen/Persuasion"}, emma...), nil, [][2]string{{"Jane Austen", "Austen, Jane"}},
			[]string{"Austen, Jane <Jane Austen> / Emma / 1 Volume One", "Austen, Jane <Jane Austen> / Emma / 2 Volume Two", "Austen, Jane <Jane Austen> / Persuasion"}},
		{"the series", foundation, nil, [][2]string{{"Isaac Asimov/Foundation", "Isaac Asimov/The Foundation Series"}},
			[]string{"Isaac Asimov / The Foundation Series <Foundation> / Foundation / 1 The Mayors", "Isaac Asimov / The Foundation Series <Foundation> / Second Foundation / 1 The Mule"}},
		{"into a series", emma, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Novels/Emma"}},
			[]string{"Jane Austen / Novels <new> / Emma / 1 Volume One", "Jane Austen / Novels <new> / Emma / 2 Volume Two"}},
		{"out of a series", foundation, nil, [][2]string{{"Isaac Asimov/Foundation/Second Foundation", "Isaac Asimov/Second Foundation"}},
			[]string{"Isaac Asimov / Foundation / Foundation / 1 The Mayors", "Isaac Asimov / Second Foundation / 1 The Mule"}},
		{"to another author", append([]string{"Anne Bronte/Agnes Grey", "Jane Austen/Persuasion"}, emma...), nil, [][2]string{{"Jane Austen/Emma", "Anne Bronte/Emma"}},
			[]string{"Anne Bronte / Agnes Grey", "Anne Bronte / Emma / 1 Volume One", "Anne Bronte / Emma / 2 Volume Two", "Jane Austen / Persuasion"}},
		{"with an edited title", emma, func(l *renamedBooks) { l.edit("Emma", "Our Emma") }, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}},
			[]string{"Jane Austen / Our Emma <Emma> / 1 Volume One", "Jane Austen / Our Emma <Emma> / 2 Volume Two"}},
		{"by an author with an edited name", emma, func(l *renamedBooks) { l.edit("Jane Austen", "J. A.") }, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}},
			[]string{"J. A. <Jane Austen> / Emma (1815) <Emma> / 1 Volume One", "J. A. <Jane Austen> / Emma (1815) <Emma> / 2 Volume Two"}},
		{"to another author, from one with an edited name", append([]string{"Anne Bronte/Agnes Grey"}, emma...), func(l *renamedBooks) { l.edit("Jane Austen", "J. A.") }, [][2]string{{"Jane Austen/Emma", "Anne Bronte/Emma"}},
			[]string{"Anne Bronte / Agnes Grey", "Anne Bronte / Emma / 1 Volume One", "Anne Bronte / Emma / 2 Volume Two"}},
		{"in one file", []string{"Jane Austen/Emma"}, nil, [][2]string{{"Jane Austen/Emma.flac", "Austen/Emma.flac"}}, []string{"Austen <Jane Austen> / Emma"}},

		{"the files, one by one", emma, slowly, [][2]string{{"Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma (1815)/01 Volume One.flac"}, {"Jane Austen/Emma/02 Volume Two.flac", "Jane Austen/Emma (1815)/02 Volume Two.flac"}},
			[]string{"Jane Austen / Emma (1815) <Emma> / 1 Volume One", "Jane Austen / Emma (1815) <Emma> / 2 Volume Two"}},
		{"the files, one by one, in two formats", []string{"Jane Austen/Emma/01 Volume One", "Jane Austen/Emma/01 Volume One.m4b"}, slowly,
			[][2]string{{"Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma (1815)/01 Volume One.flac"}, {"Jane Austen/Emma/01 Volume One.m4b", "Jane Austen/Emma (1815)/01 Volume One.m4b"}},
			[]string{"Jane Austen / Emma (1815) <Emma> / 1 Volume One", "Jane Austen / Emma (1815) <Emma> / 1 Volume One"}},

		{"the files, one by one, in two formats, by an author with an edited name", []string{"Jane Austen/Emma/01 Volume One", "Jane Austen/Emma/01 Volume One.m4b"},
			func(l *renamedBooks) { l.slowly = true; l.edit("Jane Austen", "J. A.") },
			[][2]string{{"Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma (1815)/01 Volume One.flac"}, {"Jane Austen/Emma/01 Volume One.m4b", "Jane Austen/Emma (1815)/01 Volume One.m4b"}},
			[]string{"J. A. <Jane Austen> / Emma (1815) <Emma> / 1 Volume One", "J. A. <Jane Austen> / Emma (1815) <Emma> / 1 Volume One"}},

		{"to the name of another book", []string{"Jane Austen/Emma!", "Jane Austen/Persuasion.m4b!"}, nil, [][2]string{{"Jane Austen/Emma.flac", "Jane Austen/Persuasion.flac"}},
			[]string{"Jane Austen / Persuasion", "Jane Austen / Persuasion"}},

		{"whose files are all called like it", []string{"Jane Austen/Emma/01 Emma", "Jane Austen/Emma/02 Emma"}, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}},
			[]string{"Jane Austen / Emma (1815) <Emma> / 1 01 Emma", "Jane Austen / Emma (1815) <Emma> / 2 02 Emma"}},
		{"at the top of the library, by an author with an edited name", []string{"Emma!", "Persuasion!"}, func(l *renamedBooks) { l.edit("Jane Austen", "J. A.") }, [][2]string{{"Emma.flac", "Emma (1815).flac"}},
			[]string{"J. A. <Jane Austen> / Emma (1815) <Emma>", "J. A. <Jane Austen> / Persuasion"}},
		{"one format of a chapter, which gets another number", []string{"Jane Austen/Emma/01 Volume One", "Jane Austen/Emma/01 Volume One.m4b"}, nil, [][2]string{{"Jane Austen/Emma/01 Volume One.m4b", "Jane Austen/Emma/05 Volume One.m4b"}},
			[]string{"Jane Austen / Emma / 1 Volume One", "Jane Austen / Emma / 1 Volume One"}},

		{"some of the files", emma, nil, [][2]string{{"Jane Austen/Emma/02 Volume Two.flac", "Jane Austen/The End/02 Volume Two.flac"}},
			[]string{"Jane Austen / Emma / 1 Volume One", "Jane Austen / The End <new> / 2 Volume Two"}},
		{"to a folder for each half, the second of which is longer", emma, func(l *renamedBooks) {}, [][2]string{{"Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma A/01 Volume One.flac"}, {"Jane Austen/Emma/02 Volume Two.flac", "Jane Austen/Emma B/02 Volume Two.flac"}},
			[]string{"Jane Austen / Emma A <new> / 1 Volume One", "Jane Austen / Emma B <Emma> / 2 Volume Two"}},
		{"what is left of it", emma, func(l *renamedBooks) {
			if err := os.Remove(l.path("Jane Austen/Emma/01 Volume One.flac")); err != nil {
				l.t.Fatal(err)
			}
		}, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, []string{"Jane Austen / Emma (1815) <Emma> / 2 Volume Two"}},
		// The clean-up of a scan in between has put the two halves together again, as they have one title.
		{"the rest of it", append([]string{"Anne Bronte/Agnes Grey"}, emma...), func(l *renamedBooks) {
			from, to := l.path("Jane Austen/Emma/01 Volume One.flac"), l.path("Anne Bronte/Emma/01 Volume One.flac")
			l.move("Jane Austen/Emma/01 Volume One.flac", "Anne Bronte/Emma/01 Volume One.flac")
			file := l.fileByPath[from]
			delete(l.fileByPath, from)
			file.FilePath, l.fileByPath[to], l.rows[slices.Index(l.rows, from)] = to, file, to
		}, [][2]string{{"Jane Austen/Emma/02 Volume Two.flac", "Anne Bronte/Emma/02 Volume Two.flac"}},
			[]string{"Anne Bronte / Agnes Grey", "Anne Bronte / Emma / 1 Volume One", "Anne Bronte / Emma / 2 Volume Two"}},
		{"to a book that is there", append([]string{"Jane Austen/Emma (1815)/03 Volume Three"}, emma...), nil,
			[][2]string{{"Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma (1815)/01 Volume One.flac"}, {"Jane Austen/Emma/02 Volume Two.flac", "Jane Austen/Emma (1815)/02 Volume Two.flac"}},
			[]string{"Jane Austen / Emma (1815) / 1 Volume One", "Jane Austen / Emma (1815) / 2 Volume Two", "Jane Austen / Emma (1815) / 3 Volume Three"}},
		{"the files, which get other numbers", emma, nil,
			[][2]string{{"Jane Austen/Emma/02 Volume Two.flac", "Jane Austen/Emma/03 Volume Two.flac"}, {"Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma/02 Volume One.flac"}},
			[]string{"Jane Austen / Emma / 2 Volume One", "Jane Austen / Emma / 3 Volume Two"}},

		// The folder of this one has the name that it had. A clean-up has put it below another author.
		{"nothing, but the author is another one", emma, func(l *renamedBooks) {
			l.edit("Jane Austen", "Graphic Audio")
			l.item("book_author", "Graphic Audio").LockedFields = nil
			l.reprobe()
		}, nil, []string{"Jane Austen <new> / Emma <new> / 1 Volume One", "Jane Austen <new> / Emma <new> / 2 Volume Two"}},
		// An older version has put both files on one chapter.
		{"nothing, but a chapter has two files", emma, func(l *renamedBooks) {
			for _, file := range l.fileByPath {
				file.MediaItemID = l.item("audiobook_chapter", "Volume One").ID
			}
			delete(l.items, l.item("audiobook_chapter", "Volume Two").ID)
			l.reprobe()
		}, nil, []string{"Jane Austen / Emma / 1 Volume One", "Jane Austen / Emma / 2 Volume Two <new>"}},
		// An older version has mixed two books up. That the title of the one is edited says nothing about the other.
		{"nothing, but two books are on one chapter", []string{"Jane Austen/Emma/01 Volume One", "Jane Austen/Persuasion/01 Chapter One"}, func(l *renamedBooks) {
			for _, file := range l.fileByPath {
				file.MediaItemID = l.item("audiobook_chapter", "Volume One").ID
			}
			l.item("audiobook", "Emma").LockedFields = []string{media.FieldTitle}
			l.reprobe()
		}, nil, []string{"Jane Austen / Emma / 1 Volume One", "Jane Austen / Persuasion / 1 Chapter One"}},
		{"the files can't be listed", emma, func(l *renamedBooks) { l.unlisted = true }, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}},
			[]string{"Jane Austen / Emma (1815) <new> / 1 Volume One <new>", "Jane Austen / Emma (1815) <new> / 2 Volume Two <new>"}},
		{"the database is away at the end", emma, func(l *renamedBooks) { l.unmovable = true }, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}},
			[]string{"Jane Austen / Emma (1815) <new> / 1 Volume One", "Jane Austen / Emma (1815) <new> / 2 Volume Two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedBooks(t, tc.files...)
			if tc.as != nil {
				tc.as(l)
			}
			for _, m := range tc.moves {
				if l.move(m[0], m[1]); l.slowly {
					l.scan("")
				}
			}
			if !l.slowly {
				l.scan("")
			}
			l.wantBooks("after the scan", tc.want...)
			l.scan("")
			l.wantBooks("after another one", tc.want...)
		})
	}
}

// A chapter that has lost its file to another one, in a book that is there, is left to the clean-up of the scan.
func TestRenamedAudiobooks_LeftOver(t *testing.T) {
	l := newRenamedBooks(t, "Jane Austen/Emma/01 Volume One", "Jane Austen/Emma (1815)/01 Volume One.m4b")
	was := l.fileByPath[l.path("Jane Austen/Emma/01 Volume One.flac")].MediaItemID
	l.move("Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma (1815)/01 Volume One.flac")
	l.scan("Jane Austen/Emma (1815)")
	l.wantBooks("after the scan", "Jane Austen / Emma (1815) / 1 Volume One", "Jane Austen / Emma (1815) / 1 Volume One")
	if len(l.hiddenItems) > 0 || len(l.scopedCleanupArgs) != 1 || !slices.Contains(l.scopedCleanupArgs[0], was) {
		t.Errorf("hidden: %v, and cleaned up: %v, want %v there", l.hiddenItems, l.scopedCleanupArgs, was)
	}
}

// A corrected number in the tags is taken over, unless the name has one.
func TestAudiobook_CorrectedNumber(t *testing.T) {
	l := newRenamedBooks(t, "Jane Austen/Emma/Volume One", "Jane Austen/Emma/02 Volume Two")
	for i, file := range []string{"Volume One", "02 Volume Two"} {
		for _, number := range []string{"1", "7"} {
			writeTaggedFLAC(t, l.path("Jane Austen/Emma/"+file+".flac"), "TITLE="+[]string{"Volume One", "Volume Two"}[i], "TRACKNUMBER="+number)
			l.scan("")
		}
	}
	l.wantBooks("after the correction", "Jane Austen / Emma / 7 Volume One", "Jane Austen / Emma / 2 Volume Two")
}

// What a file was filed under says nothing if it isn't an audiobook of this library, or if files of several books
// are on it.
func TestKnownBookOf(t *testing.T) {
	const file = "Jane Austen/Emma/01 Volume One"
	for _, tc := range []struct {
		name string
		as   func(l *renamedBooks, chapter *media.Item, other *media.File) // another file on the chapter
		want string
	}{
		{"with a file of the same book", func(_ *renamedBooks, _ *media.Item, other *media.File) {}, "Volume One, Emma, Jane Austen"},
		{"with one of another book", func(l *renamedBooks, _ *media.Item, other *media.File) {
			other.FilePath = l.path("Jane Austen/Persuasion/01 Volume One.flac")
			l.write(other.FilePath, []byte("x"))
		}, ""},
		{"which is gone", func(l *renamedBooks, _ *media.Item, other *media.File) {
			other.FilePath = l.path("Jane Austen/Persuasion/01 Volume One.flac")
		}, "Volume One, Emma, Jane Austen"},
		{"which is one in a single file", func(l *renamedBooks, _ *media.Item, other *media.File) {
			other.FilePath = l.path("Jane Austen/Persuasion.flac")
			l.write(other.FilePath, []byte("x"))
		}, ""},
		{"with one that has been moved already", func(l *renamedBooks, _ *media.Item, other *media.File) {
			other.FilePath = l.path("Jane Austen/Emma (1815)/01 Volume One.m4b")
			l.write(other.FilePath, []byte("x"))
		}, "Volume One, Emma, Jane Austen"},
		{"in another library", func(_ *renamedBooks, chapter *media.Item, _ *media.File) { chapter.LibraryID = uuid.New() }, ""},
		{"a song", func(_ *renamedBooks, chapter *media.Item, _ *media.File) { chapter.Type = "track" }, ""},
		{"without its book", func(l *renamedBooks, chapter *media.Item, _ *media.File) { delete(l.items, *chapter.ParentID) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedBooks(t, file, file+".m4b")
			chapter, path, roots := l.item("audiobook_chapter", "Volume One"), l.path("Jane Austen/Emma (1815)/01 Volume One.flac"), []string{l.root}
			tc.as(l, chapter, l.fileByPath[l.path(file+".m4b")])
			was := l.s.knownBookOf(context.Background(), l.id, &chapter.ID, path, roots, bookPlaceOf(l.path(file+".flac"), roots), bookPlaceOf(path, roots))
			var got string
			if was != nil {
				got = was.item.Title + ", " + was.at("audiobook").Title + ", " + was.at("book_author").Title
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	// Books of one file can lie beside others.
	l := newRenamedBooks(t, "Jane Austen/Emma", "Jane Austen/Emma.m4b", "Jane Austen/Persuasion")
	book, path := l.item("audiobook", "Emma"), l.path("Jane Austen/Emma.flac")
	place := bookPlaceOf(path, []string{l.root})
	if was := l.s.knownBookOf(context.Background(), l.id, &book.ID, path, []string{l.root}, place, place); was == nil || was.item.ID != book.ID {
		t.Errorf("a book in two formats: got %+v", was)
	}
	if was := l.s.knownBookOf(context.Background(), l.id, nil, path, []string{l.root}, place, place); was != nil {
		t.Errorf("a new file: got %+v", was)
	}
	other := l.fileByPath[l.path("Jane Austen/Emma.m4b")]
	for name, want := range map[string]bool{"Anne Bronte/Emma.m4b": false, "Emma.m4b": true} { // that is by nobody, as far as the path says
		other.FilePath = l.path(name)
		l.write(other.FilePath, []byte("x"))
		if was := l.s.knownBookOf(context.Background(), l.id, &book.ID, path, []string{l.root}, place, place); (was != nil) != want {
			t.Errorf("with %s: got %+v", name, was)
		}
	}
}

// A folder whose name is nothing but dots has no author.
func TestProcessAudiobook_SeriesWithoutAnAuthor(t *testing.T) {
	quietCovers(t)
	l := newRenamedBooks(t)
	book, err := l.s.processAudiobook(context.Background(), l.id, filepath.Join(l.root, "...", "Series", "Book", "01 One.mp3"), []string{l.root}, nil, "")
	if err != nil || book.Title != "01 One" {
		t.Errorf("got %+v, %v", book, err)
	}
}

// A book of one file gets a folder, or loses it. Then its file is on a chapter, or on the book itself, and what the
// users have heard has to go along.
func TestRenamedAudiobooks_Listening(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		as             func(l *renamedBooks)
		want           string // where that goes: from, and to
	}{
		{"into a folder", "Jane Austen/Emma.flac", "Jane Austen/Emma/Emma.flac", nil, "audiobook to audiobook_chapter"},
		{"out of it", "Jane Austen/Emma/Emma.flac", "Jane Austen/Emma.flac", nil, "audiobook_chapter to audiobook"},
		{"into another folder", "Jane Austen/Emma/Emma.flac", "Jane Austen/Emma (1815)/Emma.flac", nil, ""},
		{"another name", "Jane Austen/Emma.flac", "Jane Austen/Emma (1815).flac", nil, ""},
		{"there is another file on it", "Jane Austen/Emma.flac", "Jane Austen/Emma/Emma.flac", func(l *renamedBooks) {
			other := l.path("Jane Austen/Emma.m4b")
			l.write(other, []byte("x"))
			l.rows = append(l.rows, other)
			l.fileByPath[other] = &media.File{ID: uuid.New(), MediaItemID: l.item("audiobook", "Emma").ID, FilePath: other, Status: "active", FileSize: 1, FileHash: new(string), ScannedAt: time.Now()}
		}, ""},
		{"there was", "Jane Austen/Emma.flac", "Jane Austen/Emma/Emma.flac", func(l *renamedBooks) {
			other := l.path("Jane Austen/Emma.m4b")
			l.rows = append(l.rows, other)
			l.fileByPath[other] = &media.File{ID: uuid.New(), MediaItemID: l.item("audiobook", "Emma").ID, FilePath: other, Status: "active"}
		}, "audiobook to audiobook_chapter"},
		{"the database is away", "Jane Austen/Emma.flac", "Jane Austen/Emma/Emma.flac", func(l *renamedBooks) { l.moveErr = errors.New("connection lost") }, "audiobook to audiobook_chapter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedBooks(t, strings.TrimSuffix(tc.from, ".flac")+"!") // it is called like its file
			if tc.as != nil {
				tc.as(l)
			}
			l.move(tc.from, tc.to)
			l.scan("")
			var got string
			for _, ids := range l.listeningMoves {
				got += l.items[ids[0]].Type + " to " + l.items[ids[1]].Type
			}
			if got != tc.want {
				t.Errorf("what was heard goes from %q, want %q", got, tc.want)
			}
			if tc.name == "another name" && len(l.made) > 0 {
				t.Errorf("%d entries were made, although the book has gone along with its file", len(l.made))
			}
		})
	}
}

// The cover of a book goes along, whether it was made from its files or chosen, and what was made for the new name
// is gone again. An author who shares a cover, or whose picture lies in the folder of a book that is another
// one's now, still has one.
func TestRenamedAudiobooks_Covers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		portrait bool // the author has a picture of their own, a green one, and not that of the book
		moves    [][2]string
		want     string
	}{
		{"the book", false, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, "Agnes Grey red, Anne Bronte red, Emma (1815) blue, Jane Austen blue, Persuasion red"},
		{"file by file", false, [][2]string{{"Jane Austen/Emma/01 Volume One.flac", "Jane Austen/Emma (1815)/01 Volume One.flac"}, {"Jane Austen/Emma/02 Volume Two.flac", "Jane Austen/Emma (1815)/02 Volume Two.flac"}},
			"Agnes Grey red, Anne Bronte red, Emma (1815) blue, Jane Austen blue, Persuasion red"},
		{"to another author", false, [][2]string{{"Jane Austen/Emma", "Anne Bronte/Emma"}}, "Agnes Grey red, Anne Bronte red, Emma blue, Jane Austen red, Persuasion red"},
		{"to another author, file by file", false, [][2]string{{"Jane Austen/Emma/01 Volume One.flac", "Anne Bronte/Emma (1815)/01 Volume One.flac"}, {"Jane Austen/Emma/02 Volume Two.flac", "Anne Bronte/Emma (1815)/02 Volume Two.flac"}},
			"Agnes Grey red, Anne Bronte red, Emma (1815) blue, Jane Austen red, Persuasion red"},
		{"the author has their own", true, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, "Agnes Grey red, Anne Bronte red, Emma (1815) blue, Jane Austen green, Persuasion red"},
		{"to another author, from one who has their own", true, [][2]string{{"Jane Austen/Emma", "Anne Bronte/Emma"}}, "Agnes Grey red, Anne Bronte red, Emma blue, Jane Austen green, Persuasion red"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedBooks(t, "Jane Austen/Emma/01 Volume One", "Jane Austen/Emma/02 Volume Two", "Jane Austen/Novels/Persuasion/01 Chapter One", "Anne Bronte/Agnes Grey/01 The Parsonage")
			book, author := l.item("audiobook", "Emma"), l.item("book_author", "Jane Austen")
			l.pick(book, "Jane Austen/Emma", "blue")
			if author.PosterPath = book.PosterPath; tc.portrait {
				l.pick(author, "Jane Austen/Emma", "green")
			}
			l.set = 0
			for _, m := range tc.moves {
				l.move(m[0], m[1])
				l.scan("")
			}
			if tc.name == "the book" && l.set > 0 {
				t.Errorf("%d covers were made or moved, although all are in the folder", l.set)
			}
			for _, when := range []string{"after the scan", "after two more"} {
				var got []string
				for _, item := range l.items {
					if item.Type == "audiobook" || item.Type == "book_author" {
						if item.Type == "book_author" && !slices.ContainsFunc(l.rows, func(path string) bool { return isBelow(path, l.path(item.Title)) }) {
							continue // the clean-up would have hidden them
						}
						_, colour := l.posterOf(item)
						got = append(got, item.Title+" "+colour)
					}
				}
				slices.Sort(got)
				if got := strings.Join(got, ", "); got != tc.want {
					t.Errorf("%s, the covers are %s, want %s", when, got, tc.want)
				}
				if err := filepath.WalkDir(l.root, func(path string, _ os.DirEntry, _ error) error {
					if id, ok := strings.CutSuffix(filepath.Base(path), "-poster.jpg"); ok {
						if item := l.items[uuid.MustParse(id)]; item == nil || item.PosterPath == nil || l.path(*item.PosterPath) != path {
							t.Errorf("%s, nobody has the picture %s", when, path)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				l.scan("")
				l.reprobe()
				l.scan("")
			}
			if tc.portrait && filepath.Dir(filepath.Dir(l.path(*author.PosterPath))) != l.path("Jane Austen") && filepath.Dir(l.path(*author.PosterPath)) != l.path("Jane Austen/Novels/Persuasion") {
				t.Errorf("the author's picture lies in %s", *author.PosterPath)
			}
		})
	}
}

// The portrait of an author that was looked up by their old name goes with that, unless it is the same name
// the other way round. One that somebody has chosen stays, and so does that of an edited name.
func TestRenamedAudiobooks_Portraits(t *testing.T) {
	for _, tc := range []struct {
		name, to string
		as       func(l *renamedBooks, author *media.Item)
		want     string
	}{
		{"looked up", "George Eliot", nil, "red"}, // the cover of the book
		{"looked up, the other way round", "Evans, Mary Ann", nil, "blue"},
		{"looked up, for an edited name", "George Eliot", func(l *renamedBooks, _ *media.Item) { l.edit("Mary Ann Evans", "M. A. Evans") }, "blue"},
		{"chosen", "George Eliot", func(l *renamedBooks, author *media.Item) { l.pick(author, "Mary Ann Evans", "blue") }, "blue"},
		{"loaded", "George Eliot", func(l *renamedBooks, author *media.Item) { l.choose(author, "Mary Ann Evans", "blue") }, "blue"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedBooks(t, "Mary Ann Evans/Middlemarch/01 Miss Brooke")
			author := l.item("book_author", "Mary Ann Evans")
			portrait := l.path("Mary Ann Evans/" + author.ID.String() + "-poster.jpg")
			l.write(portrait, artwork.Made{Of: author.ID, LookedUp: true, Picture: "x"}.Mark(coloured(t, "blue", 90)))
			l.stored(author, portrait, nil)
			if tc.as != nil {
				tc.as(l, author)
			}
			l.move("Mary Ann Evans", tc.to)
			l.scan("")
			picture, got := l.posterOf(author)
			if got != tc.want || filepath.Dir(filepath.Dir(picture)) != l.path(tc.to) && filepath.Dir(picture) != l.path(tc.to) {
				t.Errorf("the author has %s in %s, want %s", got, picture, tc.want)
			}
			if _, err := os.Stat(l.path(tc.to + "/" + filepath.Base(portrait))); (err == nil) != (tc.want == "blue") {
				t.Errorf("the portrait: %v, want it there: %v", err, tc.want == "blue")
			}
		})
	}
}

func TestIsSameName(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Jane Austen", "Austen, Jane", true}, {"J R R Tolkien", "Tolkien, J.R.R.", true}, {"Émile Zola", "zola émile", true},
		{"George MacDonald", "George Mac Donald", true}, {"Jane Austen", "Jane Austin", false}, {"Jane Austen", "Austen", false}, {"Лев Толстой", "Толстой, Лев", true}, {"Лев Толстой", "Фёдор Достоевский", false},
	} {
		if got := isSameName(tc.a, tc.b); got != tc.want {
			t.Errorf("%q and %q: got %v", tc.a, tc.b, got)
		}
	}
}

// What has the most to hear in the new place goes there.
func TestRenamesOf(t *testing.T) {
	emma, persuasion, one, two := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	file := func(was, is uuid.UUID, size int64) movedBook {
		at := func(id uuid.UUID) map[string]uuid.UUID { return map[string]uuid.UUID{"audiobook": id} }
		return movedBook{size: size, before: bookPlace{title: was.String(), inFolder: true}, now: bookPlace{title: is.String(), inFolder: true}, was: at(was), is: at(is)}
	}
	files := []movedBook{file(persuasion, one, 1), file(emma, one, 50), file(emma, two, 1), file(persuasion, two, 40), file(emma, one, 5), file(uuid.Nil, one, 99), file(emma, uuid.Nil, 99), file(emma, emma, 99)}
	same := file(emma, two, 99)
	same.now = same.before
	files = append(files, same)
	var got [][2]uuid.UUID
	for _, r := range renamesOf(files, "audiobook") {
		got = append(got, [2]uuid.UUID{r.older, r.newer})
	}
	if want := [][2]uuid.UUID{{emma, one}, {persuasion, two}, {persuasion, one}, {emma, two}}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := renamesOf(files, "book_author"); len(got) > 0 {
		t.Errorf("got %v for the authors, who aren't known", got)
	}
}

func TestBookPlace(t *testing.T) {
	root := t.TempDir()
	place := func(name string) bookPlace {
		return bookPlaceOf(filepath.Join(root, filepath.FromSlash(name)), []string{root})
	}
	for name, want := range map[string]bookPlace{
		"Isaac Asimov/Foundation/Second Foundation/01.mp3": {"Isaac Asimov", "Foundation", "Second Foundation", true},
		"Isaac Asimov/Nemesis/01.mp3":                      {"Isaac Asimov", "", "Nemesis", true},
		"Isaac Asimov/Nemesis.m4b":                         {"Isaac Asimov", "", "Nemesis", false},
		"Nemesis.m4b":                                      {"", "", "Nemesis", false},
		"Isaac.Asimov/Nemesis.1-2.by.Isaac.Asimov/01.mp3":  {"Isaac Asimov", "", "Nemesis", true},
	} {
		if got := place(name); got != want {
			t.Errorf("%s: got %+v, want %+v", name, got, want)
		}
	}
	for _, tc := range []struct {
		a, b string
		want string // the levels that they have in common
	}{
		{"A/S/B/1.mp3", "A/S/B/2.mp3", "book_author book_series audiobook"},
		{"A/S/B/1.mp3", "A/S/C/1.mp3", "book_author book_series"},
		{"A/S/B/1.mp3", "A/T/B/1.mp3", "book_author"},
		{"A/S/B/1.mp3", "A/B/1.mp3", "book_author"},
		{"A/B/1.mp3", "A/B/2.mp3", "book_author audiobook"},
		{"A/B/1.mp3", "C/B/1.mp3", ""},
		{"A/B.m4b", "A/B/1.mp3", "book_author"},
		{"A/B.m4b", "A/B.m4b", "book_author"}, // which has no folder of its own
		{"B.m4b", "B.m4b", ""},
	} {
		var got []string
		for _, level := range bookLevels {
			if place(tc.a).isIn(level, place(tc.b)) {
				got = append(got, level)
			}
		}
		if got := strings.Join(got, " "); got != tc.want {
			t.Errorf("%s and %s: got %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}
