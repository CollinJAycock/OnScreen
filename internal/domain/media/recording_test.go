package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// dvrLibrary is a DVR library in memory: its items, its files, and the DVR's
// list of recordings by file. Like the database, it refuses a second stand-alone
// item of a type with the same title and year.
type dvrLibrary struct {
	*mockQuerier
	id     uuid.UUID
	mu     sync.Mutex
	items  []*Item
	files  []*File
	list   map[string]*Recording
	linked map[uuid.UUID]uuid.UUID // recording -> item
	fail   func(op, what string) error
	// cleanup deletes a new item right away, as a scan that ends just then does.
	cleanup bool
}

func newDVRLibrary() (*Service, *dvrLibrary) {
	d := &dvrLibrary{mockQuerier: newMockQuerier(), id: uuid.New(), list: map[string]*Recording{}, linked: map[uuid.UUID]uuid.UUID{},
		fail: func(string, string) error { return nil }}
	return NewService(d, d, slog.New(slog.DiscardHandler)), d
}

func (d *dvrLibrary) item(id uuid.UUID) *Item {
	return d.items[slices.IndexFunc(d.items, func(it *Item) bool { return it.ID == id })]
}
func (d *dvrLibrary) file(match func(*File) bool) *File {
	if i := slices.IndexFunc(d.files, match); i >= 0 {
		return d.files[i]
	}
	return nil
}
func (d *dvrLibrary) taken(typ, title string, year *int) bool {
	return slices.ContainsFunc(d.items, func(it *Item) bool {
		return it.DeletedAt == nil && it.Type == typ && it.Title == title && it.Year != nil && *it.Year == *year
	})
}
func (d *dvrLibrary) FindTopLevelItemsByTitleFlexible(_ context.Context, lib uuid.UUID, typ, title string) ([]Item, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []Item
	for _, it := range d.items {
		if it.LibraryID == lib && it.Type == typ && it.ParentID == nil && it.DeletedAt == nil &&
			(strings.EqualFold(it.Title, title) || it.OriginalTitle != nil && strings.EqualFold(*it.OriginalTitle, title)) {
			out = append(out, *it)
		}
	}
	return out, d.fail("find", title)
}

// ListMediaFilesForItem lists the best file first, and one without a picture
// size before all others (NULLS FIRST).
func (d *dvrLibrary) ListMediaFilesForItem(_ context.Context, id uuid.UUID) ([]File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []File
	for _, f := range d.files {
		if f.MediaItemID == id && f.Status == "active" {
			out = append(out, *f)
		}
	}
	height := func(f File) int {
		if f.ResolutionH == nil {
			return 1 << 30
		}
		return *f.ResolutionH
	}
	slices.SortStableFunc(out, func(a, b File) int { return height(b) - height(a) })
	return out, nil
}
func (d *dvrLibrary) CreateMediaItem(_ context.Context, p CreateItemParams) (Item, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.fail("create", p.Title); err != nil {
		return Item{}, err
	}
	if d.taken(p.Type, p.Title, p.Year) {
		return Item{}, fmt.Errorf("duplicate key: %s", p.Title)
	}
	it := &Item{ID: uuid.New(), LibraryID: p.LibraryID, Type: p.Type, Title: p.Title, SortTitle: p.SortTitle, Year: p.Year,
		OriginallyAvailableAt: p.OriginallyAvailableAt, CreatedAt: time.Now()}
	if now := time.Now(); d.cleanup {
		it.DeletedAt = &now
	}
	d.items = append(d.items, it)
	return *it, nil
}
func (d *dvrLibrary) GetMediaFileByPath(_ context.Context, path string) (File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.file(func(f *File) bool { return f.FilePath == path }); f != nil {
		return *f, nil
	}
	return File{}, pgx.ErrNoRows
}
func (d *dvrLibrary) GetMediaFileByHash(_ context.Context, hash string) (File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if f := d.file(func(f *File) bool { return f.Status == "missing" && f.FileHash != nil && *f.FileHash == hash }); f != nil {
		return *f, nil
	}
	return File{}, pgx.ErrNoRows
}
func (d *dvrLibrary) CreateMediaFile(_ context.Context, p CreateFileParams) (File, error) {
	time.Sleep(time.Millisecond) // for others to see the item without its file
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.fail("file", p.FilePath); err != nil {
		return File{}, err
	}
	f := &File{ID: uuid.New(), MediaItemID: p.MediaItemID, FilePath: p.FilePath, FileSize: p.FileSize, FileHash: p.FileHash, Status: "active"}
	d.files = append(d.files, f)
	return *f, nil
}
func (d *dvrLibrary) change(id uuid.UUID, set func(*File)) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	set(d.file(func(f *File) bool { return f.ID == id }))
	return nil
}
func (d *dvrLibrary) MarkMediaFileActive(_ context.Context, id uuid.UUID) error {
	return d.change(id, func(f *File) { f.Status = "active" })
}
func (d *dvrLibrary) UpdateMediaFilePath(_ context.Context, id uuid.UUID, path string) error {
	return d.change(id, func(f *File) { f.FilePath, f.Status = path, "active" })
}
func (d *dvrLibrary) UpdateMediaFileTechnicalMetadata(_ context.Context, id uuid.UUID, p CreateFileParams) error {
	return d.change(id, func(f *File) { f.FileSize, f.FileHash, f.VideoCodec = p.FileSize, p.FileHash, p.VideoCodec })
}
func (d *dvrLibrary) UpdateMediaFileItemID(_ context.Context, id, item uuid.UUID) error {
	return d.change(id, func(f *File) { f.MediaItemID = item })
}
func (d *dvrLibrary) MoveRecordingFile(ctx context.Context, id, item uuid.UUID) error {
	if err := d.fail("move", filepath.Base(d.file(func(f *File) bool { return f.ID == id }).FilePath)); err != nil {
		return err
	}
	return d.UpdateMediaFileItemID(ctx, id, item)
}
func (d *dvrLibrary) RestoreMediaItemAncestry(_ context.Context, id uuid.UUID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	it := d.item(id)
	if it.DeletedAt != nil && d.taken(it.Type, it.Title, it.Year) {
		return fmt.Errorf("duplicate key: %s", it.Title)
	}
	it.DeletedAt = nil
	return nil
}
func (d *dvrLibrary) SoftDeleteMediaItemIfAllFilesDeleted(_ context.Context, id uuid.UUID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if now := time.Now(); d.file(func(f *File) bool { return f.MediaItemID == id }) == nil {
		d.item(id).DeletedAt = &now
	}
	return nil
}
func (d *dvrLibrary) GetRecordingByFile(_ context.Context, path string) (Recording, error) {
	if r, ok := d.list[path]; ok {
		return *r, nil
	}
	return Recording{}, errors.Join(pgx.ErrNoRows, d.fail("get recording", path))
}
func (d *dvrLibrary) ListRecordingFiles(context.Context, uuid.UUID) ([]RecordingFile, error) {
	var out []RecordingFile
	for _, f := range d.files {
		it := d.item(f.MediaItemID)
		if f.Status != "active" {
			continue
		}
		r := RecordingFile{FileID: f.ID, FilePath: f.FilePath, ItemID: it.ID, ItemType: it.Type, ItemTitle: it.Title,
			ItemNamed: it.TMDBID != nil || slices.Contains(it.LockedFields, "title"), ItemDeleted: it.DeletedAt != nil}
		for _, o := range d.files {
			if o.MediaItemID == it.ID && o.Status == "active" {
				r.ItemFiles++
			}
		}
		if rec, ok := d.list[f.FilePath]; ok {
			r.Recording, r.LinkedItem = *rec, d.linked[rec.ID]
		}
		out = append(out, r)
	}
	return out, d.fail("list", "")
}
func (d *dvrLibrary) RenameRecordingItem(_ context.Context, id uuid.UUID, typ, title string, _ time.Time) error {
	it := d.item(id)
	it.Type, it.Title = typ, title
	return nil
}
func (d *dvrLibrary) SetRecordingItem(_ context.Context, id, item uuid.UUID) error {
	d.linked[id] = item
	return nil
}

// add puts files on a new item, as a release up to 3.2.1 did. They get worse
// from one to the next.
func (d *dvrLibrary) add(typ, title string, names ...string) *Item {
	year := 2026
	it := &Item{ID: uuid.New(), LibraryID: d.id, Type: typ, Title: title, Year: &year}
	d.items = append(d.items, it)
	for i, name := range names {
		height, hash, codec := 1080-i, name, "h264"
		d.files = append(d.files, &File{ID: uuid.New(), MediaItemID: it.ID, FilePath: dvrPath(name), FileSize: 200, FileHash: &hash,
			VideoCodec: &codec, ResolutionH: &height, Status: "active"})
	}
	return it
}

// records puts a recording in the DVR's list.
func (d *dvrLibrary) records(name, status string, r Recording) *Recording {
	r.ID, r.Status = uuid.New(), status
	d.list[dvrPath(name)] = &r
	return &r
}

func dvrPath(name string) string { return "/dvr/" + name + ".mp4" }

// layout lists the live items with their files.
func (d *dvrLibrary) layout() []string {
	out := []string{}
	for _, it := range d.items {
		if it.DeletedAt != nil {
			continue
		}
		var names []string
		for _, f := range d.files {
			if f.MediaItemID == it.ID && f.Status == "active" {
				names = append(names, strings.TrimSuffix(filepath.Base(f.FilePath), ".mp4"))
			}
		}
		out = append(out, fmt.Sprintf("%s %q: %s", it.Type, it.Title, strings.Join(names, ", ")))
	}
	slices.Sort(out)
	return out
}

func (d *dvrLibrary) wantLayout(t *testing.T, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := d.layout(); !slices.Equal(got, want) {
		t.Errorf("the library has\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// aired is a day in December 2026, at 20:00 here.
func aired(day int) time.Time { return time.Date(2026, 12, day, 20, 0, 0, 0, time.Local) }

func episode(title, subtitle string, season, number, day int) Recording {
	return Recording{Title: title, Subtitle: subtitle, Season: &season, Episode: &number, StartsAt: aired(day)}
}

func oneOff(title string, day int) Recording { return Recording{Title: title, StartsAt: aired(day)} }

func TestRecordingNames(t *testing.T) {
	seven := 7
	for _, tc := range []struct {
		name     string
		r        Recording
		wantType string // of the first title; all others are episodes
		want     []string
	}{
		{"film", oneOff("Casablanca", 26), "movie",
			[]string{"Casablanca", "Casablanca · 2026-12-26", "Casablanca · 2026-12-26 20:00", "Casablanca · 2026-12-26 20:00 (2)", "Casablanca · 2026-12-26 20:00 (3)"}},
		{"episode", episode("Evening Show", "The Big Day", 2, 5, 26), "episode",
			[]string{"Evening Show · S02E05 · The Big Day", "Evening Show · S02E05 · The Big Day · 2026-12-26"}},
		{"episode without a subtitle", episode("Evening Show", "", 2, 5, 26), "episode",
			[]string{"Evening Show · S02E05", "Evening Show · S02E05 · 2026-12-26"}},
		{"year for a season", episode("News", "", 2026, 360, 26), "episode", []string{"News · S2026E360"}},
		{"subtitle only", Recording{Title: "Match Day", Subtitle: "North v South", StartsAt: aired(26)}, "episode", []string{"Match Day · North v South"}},
		{"subtitle repeats the title", Recording{Title: "Match Day ", Subtitle: "match day", StartsAt: aired(26)}, "movie",
			[]string{"Match Day", "Match Day · 2026-12-26"}},
		{"episode number without a season", Recording{Title: "Quiz", Episode: &seven, StartsAt: aired(26)}, "movie", []string{"Quiz"}},
		{"no title", Recording{StartsAt: aired(26)}, "movie", []string{"2026-12-26 20:00"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for n, want := range tc.want {
				wantType := "episode"
				if n == 0 {
					wantType = tc.wantType
				}
				if gotType, got := tc.r.name(n); got != want || gotType != wantType {
					t.Errorf("name(%d) = %s %q, want %s %q", n, gotType, got, wantType, want)
				}
			}
		})
	}
}

func TestRecordingFromFileName(t *testing.T) {
	start := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	for name, title := range map[string]string{
		"Evening Show - 2026-12-26 2000 [abcd1234].mp4":        "Evening Show",
		"Evening Show - 2026-12-26 2000 [abcd1234].mkv":        "Evening Show",
		"Evening Show - 2026-12-26 2000 [abcd1234] (2).mkv":    "Evening Show",
		"Evening Show - 2026-12-26 2000.mp4":                   "Evening Show", // up to v2.4
		"CSI- Miami - Part 2 - 2026-12-26 2000 [0123abcd].mp4": "CSI- Miami - Part 2",
		"1917 - 2026-12-26 2000 [abcd1234].mp4":                "1917",
		"Evening Show (2026).mkv":                              "",
		"Evening Show - 2026-12-26.mp4":                        "",
		"Evening Show - 2026-13-26 2000 [abcd1234].mp4":        "",
		"Evening Show - 2026-12-26 2000 [abcd1234] sample.mp4": "",
		"2026-12-26 2000 [abcd1234].mp4":                       "",
	} {
		r, ok := RecordingFromFileName(filepath.Join("dvr", name))
		if ok != (title != "") || r.Title != title || ok && !r.StartsAt.Equal(start) {
			t.Errorf("%s: %+v, %v; want %q", name, r, ok, title)
		}
	}
}

func TestFindRecording(t *testing.T) {
	ctx := context.Background()
	svc, d := newDVRLibrary()
	const capture = "Evening Show - 2026-12-26 2000 [abcd1234]"
	r, ok, err := svc.FindRecording(ctx, d.id, dvrPath(capture))
	if err != nil || !ok || r.Title != "Evening Show" || r.LibraryID != d.id || r.ID != uuid.Nil || r.Running() {
		t.Errorf("one that isn't in the list = %+v, %v, %v; want what its name says", r, ok, err)
	}
	listed := d.records(capture, "recording", episode("Evening Show", "The Big Day", 2, 5, 26))
	r, ok, err = svc.FindRecording(ctx, d.id, dvrPath(capture))
	if err != nil || !ok || r.ID != listed.ID || r.Subtitle != "The Big Day" || r.LibraryID != d.id || !r.Running() {
		t.Errorf("one in the list = %+v, %v, %v; want what the list says", r, ok, err)
	}
	if _, ok, err = svc.FindRecording(ctx, d.id, dvrPath("Holiday Film (2026)")); ok || err != nil {
		t.Errorf("another file = %v, %v; want none", ok, err)
	}
	d.list = nil
	svc.rw = failingRecordings{d}
	if _, ok, err = svc.FindRecording(ctx, d.id, dvrPath(capture)); ok || err == nil {
		t.Errorf("with the database down = %v, %v; want the error", ok, err)
	}
}

type failingRecordings struct{ *dvrLibrary }

func (failingRecordings) GetRecordingByFile(context.Context, string) (Recording, error) {
	return Recording{}, errors.New("db down")
}

func TestAddRecording(t *testing.T) {
	ctx := context.Background()
	// add imports a recording as the DVR worker does.
	add := func(t *testing.T, svc *Service, d *dvrLibrary, name string, r Recording) (*File, bool) {
		t.Helper()
		r.LibraryID = d.id
		f, isNew, err := svc.AddRecording(ctx, r, CreateFileParams{FilePath: dvrPath(name), FileSize: 200})
		if err != nil {
			t.Fatal(err)
		}
		if on := d.file(func(o *File) bool { return o.ID == f.ID }); on.MediaItemID != f.MediaItemID || on.FilePath != dvrPath(name) {
			t.Errorf("returned %+v for %+v", f, on)
		}
		return f, isNew
	}

	t.Run("each has its own item", func(t *testing.T) {
		svc, d := newDVRLibrary()
		for _, r := range []struct {
			name string
			r    Recording
		}{
			{"s5", episode("Evening Show", "The Big Day", 2, 5, 26)}, {"s6", episode("Evening Show", "The Storm", 2, 6, 27)},
			{"n1", oneOff("News", 26)}, {"n2", oneOff("News", 27)}, {"n3", oneOff("NEWS", 27)}, {"n4", oneOff("News", 27)},
		} {
			if _, isNew := add(t, svc, d, r.name, r.r); !isNew {
				t.Errorf("%s isn't new", r.name)
			}
		}
		d.wantLayout(t, `episode "Evening Show · S02E05 · The Big Day": s5`, `episode "Evening Show · S02E06 · The Storm": s6`,
			`movie "News": n1`, `episode "News · 2026-12-27": n2`, `episode "NEWS · 2026-12-27 20:00": n3`, `episode "News · 2026-12-27 20:00 (2)": n4`)
	})
	t.Run("many at the same time", func(t *testing.T) {
		svc, d := newDVRLibrary()
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				r := oneOff("News", 26)
				r.LibraryID = d.id
				if _, _, err := svc.AddRecording(ctx, r, CreateFileParams{FilePath: dvrPath(fmt.Sprint(i)), FileSize: 200}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if got := d.layout(); len(got) != 20 || slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, ", ") }) {
			t.Errorf("20 recordings of one title are on\n  %s", strings.Join(got, "\n  "))
		}
	})
	t.Run("a film that TMDB has renamed", func(t *testing.T) {
		svc, d := newDVRLibrary()
		film := d.item(func() uuid.UUID { f, _ := add(t, svc, d, "w1", oneOff("Die Welle", 26)); return f.MediaItemID }())
		id, year, original := 7735, 2008, "Die Welle"
		film.Title, film.OriginalTitle, film.Year, film.TMDBID = "The Wave", &original, &year, &id
		add(t, svc, d, "w2", oneOff("Die Welle", 28))
		d.wantLayout(t, `movie "The Wave": w1`, `episode "Die Welle · 2026-12-28": w2`)
	})
	t.Run("tried again", func(t *testing.T) {
		for want, r := range map[string]Recording{
			`movie "News": r1`: oneOff("News", 26), `episode "Evening Show · S02E05": r1`: episode("Evening Show", "", 2, 5, 26),
		} {
			svc, d := newDVRLibrary()
			d.fail = func(op, _ string) error {
				if op == "file" {
					return errors.New("refused")
				}
				return nil
			}
			r.LibraryID = d.id
			if _, _, err := svc.AddRecording(ctx, r, CreateFileParams{FilePath: dvrPath("r1"), FileSize: 200}); err == nil {
				t.Fatal("no error although the file wasn't stored")
			}
			d.fail = func(string, string) error { return nil }
			first, _ := add(t, svc, d, "r1", r)
			if again, isNew := add(t, svc, d, "r1", r); again.MediaItemID != first.MediaItemID || isNew {
				t.Errorf("the second import made another item or file (new: %v)", isNew)
			}
			d.wantLayout(t, want)
		}
	})
	t.Run("read by a scan before", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.add("movie", "Evening Show -", "s5")
		_, isNew := add(t, svc, d, "s5", episode("Evening Show", "", 2, 5, 26))
		if f := d.files[0]; isNew || f.FileHash == nil || *f.FileHash != "s5" || f.VideoCodec == nil {
			t.Errorf("file = %+v (new: %v), want what the scan read", f, isNew)
		}
		d.wantLayout(t, `episode "Evening Show · S02E05": s5`)
	})
	t.Run("read by a scan during the recording", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.add("movie", "Evening Show -", "s5")
		d.files[0].FileSize = 90
		add(t, svc, d, "s5", episode("Evening Show", "", 2, 5, 26))
		if f := d.files[0]; f.FileSize != 200 || f.FileHash != nil {
			t.Errorf("file = %+v; want the new size and no hash, for the next scan to read it", f)
		}
		d.wantLayout(t, `episode "Evening Show · S02E05": s5`)
	})
	t.Run("while a scan deletes empty items", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.add("movie", "Evening Show -", "s5")
		d.cleanup = true
		add(t, svc, d, "s5", episode("Evening Show", "", 2, 5, 26))
		add(t, svc, d, "s6", episode("Evening Show", "", 2, 6, 27))
		d.wantLayout(t, `episode "Evening Show · S02E05": s5`, `episode "Evening Show · S02E06": s6`)
	})
	t.Run("found under another name", func(t *testing.T) {
		svc, d := newDVRLibrary()
		item, now := d.add("movie", "News", "old"), time.Now()
		d.files[0].Status, item.DeletedAt = "missing", &now
		hash := "old"
		f, isNew, err := svc.AddRecording(ctx, Recording{LibraryID: d.id, Title: "News", StartsAt: aired(26)},
			CreateFileParams{FilePath: dvrPath("new"), FileSize: 200, FileHash: &hash, KeepItem: true})
		if err != nil || isNew || f.MediaItemID != item.ID {
			t.Errorf("file = %+v (new: %v, %v), want it on the item it had", f, isNew, err)
		}
		d.wantLayout(t, `movie "News": new`)
	})
	t.Run("added by the DVR worker during a scan", func(t *testing.T) {
		codec, hash := "h264", "h"
		for _, read := range []*string{&hash, nil} { // nil: the scan got no hash
			svc, d := newDVRLibrary()
			own := d.add("episode", "Evening Show · S02E05", "s5")
			f, isNew, err := svc.AddRecording(ctx, Recording{LibraryID: d.id, Title: "Evening Show", StartsAt: aired(26)},
				CreateFileParams{FilePath: dvrPath("s5"), FileSize: 200, FileHash: read, VideoCodec: &codec, KeepItem: true})
			if err != nil || isNew || f.MediaItemID != own.ID || d.files[0].VideoCodec == nil {
				t.Errorf("file = %+v (new: %v, %v), want it read, and on the DVR worker's item", f, isNew, err)
			}
			d.wantLayout(t, `episode "Evening Show · S02E05": s5`)
		}
	})
	t.Run("in the DVR's list", func(t *testing.T) {
		for status, want := range map[string]bool{"completed": true, "failed": false} {
			svc, d := newDVRLibrary()
			r := d.records("n1", status, oneOff("News", 26))
			f, _ := add(t, svc, d, "n1", *r)
			if got := d.linked[r.ID] == f.MediaItemID; got != want {
				t.Errorf("a %s recording is linked to its item = %v, want %v", status, got, want)
			}
		}
	})
	t.Run("title taken by another server meanwhile", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.fail = func(op, title string) error {
			if op == "create" && title == "News" {
				return errors.New("duplicate key")
			}
			return nil
		}
		add(t, svc, d, "n1", oneOff("News", 26))
		d.wantLayout(t, `episode "News · 2026-12-26": n1`)
	})
	t.Run("database down", func(t *testing.T) {
		for _, op := range []string{"create", "find"} {
			svc, d := newDVRLibrary()
			tries := 0
			d.fail = func(got, _ string) error {
				if got == op {
					tries++
					return errors.New("db down")
				}
				return nil
			}
			if _, _, err := svc.AddRecording(ctx, oneOff("News", 26), CreateFileParams{FilePath: dvrPath("n1")}); err == nil || tries > 3 {
				t.Errorf("%s: %v after %d tries, want an error after a few", op, err, tries)
			}
		}
	})
}

func TestGiveRecordingsOwnItems(t *testing.T) {
	ctx := context.Background()
	// give runs the repair twice and checks what it did and that the second
	// time finds nothing to do.
	give := func(t *testing.T, svc *Service, d *dvrLibrary, wantMoved int) {
		t.Helper()
		if n, err := svc.GiveRecordingsOwnItems(ctx, d.id); err != nil || n != wantMoved {
			t.Errorf("moved %d (%v), want %d", n, err, wantMoved)
		}
		for path, r := range d.list {
			f, item := d.file(func(f *File) bool { return f.FilePath == path }), d.linked[r.ID]
			if want := r.Status == "completed"; f != nil && (item == f.MediaItemID) != want {
				t.Errorf("%s (%s) is linked to its item = %v, want %v", path, r.Status, !want, want)
			}
		}
		before := d.layout()
		if n, err := svc.GiveRecordingsOwnItems(ctx, d.id); err != nil || n != 0 {
			t.Errorf("the second time moved %d (%v)", n, err)
		}
		if after := d.layout(); !slices.Equal(before, after) {
			t.Errorf("the second time changed\n  %s\nto\n  %s", strings.Join(before, "\n  "), strings.Join(after, "\n  "))
		}
	}
	const completed = "completed"

	t.Run("episodes of one show", func(t *testing.T) {
		svc, d := newDVRLibrary()
		shared := d.add("episode", "Evening Show", "s6", "s5", "s7")
		d.records("s5", completed, episode("Evening Show", "The Big Day", 2, 5, 26))
		s6 := d.records("s6", completed, episode("Evening Show", "The Storm", 2, 6, 27))
		d.records("s7", completed, episode("Evening Show", "", 2, 7, 28))
		give(t, svc, d, 2)
		d.wantLayout(t, `episode "Evening Show · S02E05 · The Big Day": s5`, `episode "Evening Show · S02E06 · The Storm": s6`,
			`episode "Evening Show · S02E07": s7`)
		if d.linked[s6.ID] != shared.ID {
			t.Error("the episode that Watch opened has left the item")
		}
	})
	t.Run("moved to an item named after the file", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.add("movie", "CSI- Miami -", "c1", "c2")
		d.records("c1", completed, oneOff("CSI: Miami", 26))
		d.records("c2", completed, oneOff("CSI: Miami", 27))
		give(t, svc, d, 1)
		d.wantLayout(t, `movie "CSI: Miami": c1`, `episode "CSI: Miami · 2026-12-27": c2`)
	})
	t.Run("named by TMDB or an admin", func(t *testing.T) {
		svc, d := newDVRLibrary()
		id := 289
		d.add("movie", "Casablanca", "f1", "f2").TMDBID = &id
		d.add("movie", "News", "n1", "n2").LockedFields = []string{"title"}
		d.add("movie", "Our Quiz", "q1") // renamed by an older release, which locked nothing
		d.records("f1", completed, Recording{Title: "Casablanca", Subtitle: "Restored", StartsAt: aired(26)})
		d.records("f2", completed, oneOff("Casablanca", 27))
		d.records("n1", completed, episode("News", "", 1, 1, 26))
		d.records("n2", completed, episode("News", "", 1, 2, 27))
		d.records("q1", completed, episode("Quiz", "", 1, 1, 26))
		give(t, svc, d, 2)
		d.wantLayout(t, `movie "Casablanca": f1`, `episode "Casablanca · 2026-12-27": f2`, `movie "News": n1`, `episode "News · S01E02": n2`,
			`movie "Our Quiz": q1`)
	})
	t.Run("not in the DVR's list", func(t *testing.T) {
		svc, d := newDVRLibrary()
		// Captures whose entries were deleted, one that failed, one that is
		// running, and a film in two versions.
		const day26, day27 = "News - 2026-12-26 1200", "News - 2026-12-27 1200 [abcd1234]"
		d.add("movie", "News -", day26, day27, "failed", "running")
		d.records("failed", "failed", episode("News", "", 1, 3, 28))
		d.records("running", "recording", episode("News", "", 1, 4, 29))
		d.add("movie", "Holiday Film", "Holiday Film (2026)", "Holiday Film (2026) 4K")
		give(t, svc, d, 2)
		d.wantLayout(t, `movie "News": `+day26+", running", `episode "News · 2026-12-27": `+day27, `episode "News · S01E03": failed`,
			`movie "Holiday Film": Holiday Film (2026), Holiday Film (2026) 4K`)
	})
	t.Run("linked to a deleted item", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.add("movie", "News", "n1")
		d.linked[d.records("n1", completed, oneOff("News", 26)).ID] = uuid.New()
		give(t, svc, d, 0)
		d.wantLayout(t, `movie "News": n1`)
	})
	t.Run("back after the item was deleted", func(t *testing.T) {
		svc, d := newDVRLibrary()
		now := time.Now()
		first, quiz := d.add("movie", "News", "n1"), d.add("movie", "Quiz", "q1")
		first.DeletedAt, quiz.DeletedAt = &now, &now
		d.add("movie", "News", "n2") // recorded meanwhile
		d.records("n1", completed, oneOff("News", 26))
		d.records("n2", completed, oneOff("News", 27))
		d.linked[d.records("q1", completed, oneOff("Quiz", 26)).ID] = quiz.ID
		give(t, svc, d, 1)
		d.wantLayout(t, `movie "News": n2`, `episode "News · 2026-12-26": n1`, `movie "Quiz": q1`)
	})
	t.Run("the long title stays when the short one is free again", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.add("episode", "News · 2026-12-27", "n2")
		d.records("n2", completed, oneOff("News", 27))
		give(t, svc, d, 0)
		d.wantLayout(t, `episode "News · 2026-12-27": n2`)
	})
	t.Run("one that fails", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.add("episode", "Evening Show", "s5", "s6", "s7")
		d.records("s5", completed, episode("Evening Show", "", 2, 5, 26))
		d.records("s6", completed, episode("Evening Show", "", 2, 6, 27))
		d.records("s7", completed, episode("Evening Show", "", 2, 7, 28))
		d.fail = func(op, what string) error {
			if op == "move" && what == "s6.mp4" {
				return errors.New("refused")
			}
			return nil
		}
		if n, err := svc.GiveRecordingsOwnItems(ctx, d.id); err != nil || n != 1 || len(d.linked) != 2 {
			t.Errorf("moved %d (%v) and linked %d, want the one after it moved and two linked", n, err, len(d.linked))
		}
		d.fail = func(string, string) error { return nil }
		give(t, svc, d, 1)
		d.wantLayout(t, `episode "Evening Show · S02E05": s5`, `episode "Evening Show · S02E06": s6`, `episode "Evening Show · S02E07": s7`)
	})
	t.Run("database down", func(t *testing.T) {
		svc, d := newDVRLibrary()
		d.fail = func(string, string) error { return errors.New("db down") }
		if _, err := svc.GiveRecordingsOwnItems(ctx, d.id); err == nil {
			t.Error("no error")
		}
	})
}
