package media

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"golang.org/x/text/unicode/norm"
)

// Recording is what is known about a DVR recording: what the DVR has in its
// list, which comes from the programme guide, or only what its file's name says.
// Its library item is made from that.
//
// Every recording has an item of its own, so that Watch on the Recordings page,
// the watch progress and the DVR library's page are about that recording. The
// items stand alone, with no show above them, and two of one type can't have the
// same title and year. So the title says as much as it has to:
//
//	Evening Show · S02E05 · The Big Day   numbered, with a subtitle
//	Casablanca                            nothing but a title
//	News · 2026-12-27                     a title that another recording has
//
// With nothing but a title it is a "movie", which TMDB is asked about. All others
// are episodes: TMDB would only match them by mistake, and rename them.
type Recording struct {
	ID        uuid.UUID // Nil for one that isn't in the DVR's list
	LibraryID uuid.UUID
	Title     string
	Subtitle  string
	// Season and Episode are nil for a programme without numbers.
	Season, Episode *int
	StartsAt        time.Time
	Status          string // livetv.RecordingStatus; "" with a Nil ID
}

// The statuses of a recording that matter to its library item.
const (
	recordingRunning   = "recording" // being captured, or waiting for its import
	recordingCompleted = "completed"
)

// Running reports that the DVR worker isn't done with the recording. Its file
// can't be played yet, and the worker adds it to the library itself.
func (r Recording) Running() bool { return r.Status == recordingRunning }

// recordingItemTypes are the types a recording's item can have.
var recordingItemTypes = []string{"movie", "episode"}

// maxRecordingNames bounds the titles tried for one recording. The third has the
// time in it, so it takes several people recording the same broadcast to need
// more.
const maxRecordingNames = 50

// name returns the n-th title to try for the recording's item, and the item type
// that goes with it.
func (r Recording) name(n int) (itemType, title string) {
	start := r.StartsAt.Local()
	title, subtitle := strings.TrimSpace(r.Title), strings.TrimSpace(r.Subtitle)
	if title == "" {
		title = start.Format("2006-01-02 15:04")
	}
	parts := []string{title}
	if r.Season != nil && r.Episode != nil {
		parts = append(parts, fmt.Sprintf("S%02dE%02d", *r.Season, *r.Episode))
	}
	if subtitle != "" && !strings.EqualFold(subtitle, title) {
		parts = append(parts, subtitle)
	}
	itemType = "episode"
	switch n {
	case 0:
		if len(parts) == 1 {
			itemType = "movie"
		}
	case 1:
		parts = append(parts, start.Format("2006-01-02"))
	case 2:
		parts = append(parts, start.Format("2006-01-02 15:04"))
	default:
		parts = append(parts, fmt.Sprintf("%s (%d)", start.Format("2006-01-02 15:04"), n-1))
	}
	return itemType, strings.Join(parts, " · ")
}

// madeTitle reports whether an item's title was made from the recording's title
// alone, by the import of a release up to 3.2.1 or by a scan from the file's name
// ("Evening Show -"), with or without the start.
func (r Recording) madeTitle(title string) bool {
	rest, ok := strings.CutPrefix(lettersAndDigits(title), lettersAndDigits(r.Title))
	return ok && (rest == "" || strings.HasPrefix(rest, r.StartsAt.Local().Format("20060102")))
}

// lettersAndDigits is s in lower case without accents, spaces and punctuation: a
// file's name has other characters where a title has ones it can't.
func lettersAndDigits(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsLetter(c) || unicode.IsDigit(c) {
			return unicode.ToLower(c)
		}
		return -1
	}, norm.NFKD.String(s))
}

// captureNameRE is how the DVR worker names a capture: the title, the start in
// UTC, and since v2.5 the first digits of the recording's ID. Post-processing
// adds a number if there is such a file already.
var captureNameRE = regexp.MustCompile(`^(.+) - (\d{4}-\d{2}-\d{2} \d{4})(?: \[[0-9a-f]{8}\])?(?: \(\d+\))?$`)

// RecordingFromFileName returns what the name of a capture says about its
// recording: the title and the start. ok is false for a file that isn't named
// like one.
func RecordingFromFileName(path string) (r Recording, ok bool) {
	base := filepath.Base(path)
	m := captureNameRE.FindStringSubmatch(strings.TrimSuffix(base, filepath.Ext(base)))
	if m == nil {
		return Recording{}, false
	}
	start, err := time.Parse("2006-01-02 1504", m[2])
	if err != nil {
		return Recording{}, false
	}
	return Recording{Title: m[1], StartsAt: start}, true
}

// FindRecording returns the recording whose file is at path. ok is false for a
// file that isn't one's.
func (s *Service) FindRecording(ctx context.Context, libraryID uuid.UUID, path string) (r Recording, ok bool, err error) {
	r, err = s.rw.GetRecordingByFile(ctx, path)
	switch err = mapNotFound(err); {
	case err == nil:
		ok = true
	case errors.Is(err, ErrNotFound):
		r, ok = RecordingFromFileName(path)
	default:
		return Recording{}, false, fmt.Errorf("find recording of %s: %w", path, err)
	}
	r.LibraryID = libraryID
	return r, ok, nil
}

// lockRecordings serializes what files recordings under items of their own.
// Between the choice of an item and the file's move to it, the item looks free.
func (s *Service) lockRecordings(libraryID uuid.UUID) (unlock func()) {
	return s.createMu.Lock("recordings\x00" + libraryID.String())
}

// recordingItem returns the library item for the recording whose file is at
// path. That is a new one, unless there is one by the recording's name with that
// file or with none: an import that failed half-way leaves such an item. The
// caller holds lockRecordings.
func (s *Service) recordingItem(ctx context.Context, r Recording, path string) (*Item, error) {
	createErr := errors.New("no free title")
	for n, failed := 0, 0; n < maxRecordingNames && failed < 3; n++ {
		itemType, title := r.name(n)
		free, taken, err := s.itemsTitled(ctx, r.LibraryID, title, path)
		if err != nil {
			return nil, err
		}
		if taken {
			continue
		}
		if i := slices.IndexFunc(free, func(it Item) bool { return it.Type == itemType }); i >= 0 {
			return &free[i], nil
		}
		start := r.StartsAt.Local()
		year := start.Year()
		item, err := s.rw.CreateMediaItem(ctx, CreateItemParams{
			LibraryID: r.LibraryID, Type: itemType, Title: title, SortTitle: title,
			Year: &year, OriginallyAvailableAt: &start,
		})
		if err == nil {
			return &item, nil
		}
		// Most likely another server took the title just now.
		createErr = err
		failed++
	}
	return nil, fmt.Errorf("create item for recording %q: %w", r.Title, createErr)
}

// itemsTitled looks for stand-alone items with the title, of either type that a
// recording can have. taken reports that one of them has another file than the
// one at path; free are the items if none has.
func (s *Service) itemsTitled(ctx context.Context, libraryID uuid.UUID, title, path string) (free []Item, taken bool, err error) {
	for _, itemType := range recordingItemTypes {
		items, err := s.rw.FindTopLevelItemsByTitleFlexible(ctx, libraryID, itemType, title)
		if err != nil {
			return nil, false, fmt.Errorf("find items titled %q: %w", title, err)
		}
		for _, it := range items {
			files, err := s.rw.ListMediaFilesForItem(ctx, it.ID)
			if err != nil {
				return nil, false, fmt.Errorf("list files for item %s: %w", it.ID, err)
			}
			if slices.ContainsFunc(files, func(f File) bool { return f.FilePath != path }) {
				return nil, true, nil
			}
			free = append(free, it)
		}
	}
	return free, false, nil
}

// AddRecording files a DVR recording under a library item of its own, p being
// what is known about the file (without the item). The DVR worker adds a finished
// recording without reading it: whatever it doesn't know is for the next scan. If
// a scan has read the file already, the row keeps that, and only the item
// changes. A row of another size is from a scan during the recording, and starts
// over. Returns the file, and whether it wasn't known before.
func (s *Service) AddRecording(ctx context.Context, r Recording, p CreateFileParams) (*File, bool, error) {
	defer s.lockRecordings(r.LibraryID)()
	known, err := s.rw.GetMediaFileByPath(ctx, p.FilePath)
	if err != nil && p.FileHash != nil {
		if moved, err := s.rw.GetMediaFileByHash(ctx, *p.FileHash); err == nil {
			// It has only been renamed, or its folder has. CreateOrUpdateFile sees
			// that too, and the file stays on its item. A new one would have the
			// title that this item gets back.
			p.MediaItemID = moved.MediaItemID
			return s.CreateOrUpdateFile(ctx, p)
		}
	}
	item, itemErr := s.recordingItem(ctx, r, p.FilePath)
	if itemErr != nil {
		return nil, false, itemErr
	}
	p.MediaItemID = item.ID
	var (
		file  *File
		isNew bool
		was   = known.MediaItemID
	)
	if err == nil && !p.KeepItem && p.FileHash == nil && known.Status == "active" && known.FileSize == p.FileSize {
		if err := s.rw.UpdateMediaFileItemID(ctx, known.ID, item.ID); err != nil {
			return nil, false, fmt.Errorf("file recording %s under item %s: %w", known.ID, item.ID, err)
		}
		file = &known
		file.MediaItemID = item.ID
	} else if file, isNew, err = s.CreateOrUpdateFile(ctx, p); err != nil {
		return nil, false, err
	}
	// A new item is empty until here, and a scan that ends just then deletes
	// empty items.
	if err := s.rw.RestoreMediaItemAncestry(ctx, file.MediaItemID); err != nil {
		return nil, false, fmt.Errorf("restore ancestry for %s: %w", file.MediaItemID, err)
	}
	// An item that a scan named after the file has lost it now. Or, if the DVR
	// worker has added the file during a scan (KeepItem), this one isn't needed.
	for _, left := range []uuid.UUID{was, item.ID} {
		if left == uuid.Nil || left == file.MediaItemID {
			continue
		}
		if err := s.rw.SoftDeleteMediaItemIfAllFilesDeleted(ctx, left); err != nil {
			return nil, false, fmt.Errorf("delete empty item %s: %w", left, err)
		}
	}
	if r.Status == recordingCompleted {
		if err := s.rw.SetRecordingItem(ctx, r.ID, file.MediaItemID); err != nil {
			return nil, false, fmt.Errorf("link recording %s to item %s: %w", r.ID, file.MediaItemID, err)
		}
	}
	return file, isNew, nil
}

// RecordingFile is an active file of a DVR library, with its item, and with its
// recording if the DVR has it in its list. Otherwise the ID is Nil.
type RecordingFile struct {
	Recording
	LinkedItem uuid.UUID // what Watch on the Recordings page opens; Nil for nothing
	FileID     uuid.UUID
	FilePath   string
	ItemID     uuid.UUID
	ItemType   string
	ItemTitle  string
	// ItemNamed says that the item's title is TMDB's or an admin's.
	ItemNamed   bool
	ItemDeleted bool
	// ItemFiles counts the active files on the item, this one included.
	ItemFiles int
}

// GiveRecordingsOwnItems puts right what releases up to 3.2.1 left in a DVR
// library: they filed recordings with the same title and year under one item, and
// a scan could move them to another without the DVR's list knowing. Of the files
// on one item, the one that Watch has been opening keeps it, with the watch
// progress and whatever an admin has changed. The other recordings get items of
// their own. Every recording in the list is then linked to the item its file is
// on. That also covers a file that is back after its item was deleted. Returns
// how many got a new item. One that can't be put right is logged, and left for
// the next scan.
func (s *Service) GiveRecordingsOwnItems(ctx context.Context, libraryID uuid.UUID) (int, error) {
	files, err := s.rw.ListRecordingFiles(ctx, libraryID)
	if err != nil {
		return 0, fmt.Errorf("list recordings of library %s: %w", libraryID, err)
	}
	moved := 0
	opens := map[uuid.UUID]uuid.UUID{} // item with several files -> the one Watch opens
	for _, f := range files {
		if ctx.Err() != nil {
			return moved, ctx.Err()
		}
		if f.ID == uuid.Nil {
			var ok bool
			if f.Recording, ok = RecordingFromFileName(f.FilePath); !ok {
				continue
			}
		}
		f.LibraryID = libraryID
		if f.Running() {
			continue
		}
		item, err := s.ownRecordingItem(ctx, f, opens)
		if err != nil {
			s.logger.WarnContext(ctx, "give recording its own item", "path", f.FilePath, "err", err)
			continue
		}
		if item != f.ItemID {
			moved++
		}
		if f.Status == recordingCompleted && f.LinkedItem != item {
			if err := s.rw.SetRecordingItem(ctx, f.ID, item); err != nil {
				s.logger.WarnContext(ctx, "link recording to its item", "recording_id", f.ID, "item_id", item, "err", err)
			}
		}
	}
	return moved, nil
}

// ownRecordingItem returns the item that f keeps, or a new one that f is moved
// to. opens caches which file of an item Watch opens, as it was before any left.
func (s *Service) ownRecordingItem(ctx context.Context, f RecordingFile, opens map[uuid.UUID]uuid.UUID) (uuid.UUID, error) {
	defer s.lockRecordings(f.LibraryID)()
	keeps := true
	if f.ItemFiles > 1 {
		if _, ok := opens[f.ItemID]; !ok {
			files, err := s.rw.ListMediaFilesForItem(ctx, f.ItemID)
			if err != nil {
				return uuid.Nil, fmt.Errorf("list files for item %s: %w", f.ItemID, err)
			}
			if files = OrderFiles(files); len(files) > 0 {
				opens[f.ItemID] = files[0].ID
			}
		}
		keeps = f.FileID == opens[f.ItemID]
	}
	if keeps && f.ItemDeleted {
		// This fails if another recording has the title by now.
		keeps = s.rw.RestoreMediaItemAncestry(ctx, f.ItemID) == nil
	}
	item := f.ItemID
	if !keeps {
		own, err := s.recordingItem(ctx, f.Recording, f.FilePath)
		if err != nil {
			return uuid.Nil, err
		}
		item = own.ID
	}
	if !keeps || f.ItemFiles > 1 {
		if err := s.rw.MoveRecordingFile(ctx, f.FileID, item); err != nil {
			return uuid.Nil, fmt.Errorf("file recording under item %s: %w", item, err)
		}
	}
	if keeps {
		if err := s.nameRecordingItem(ctx, f); err != nil {
			s.logger.WarnContext(ctx, "name recording's item", "item_id", f.ItemID, "err", err)
		}
	}
	return item, nil
}

// nameRecordingItem gives f's item the title that recordings have now, if it
// still has one that was made from the recording's title alone.
func (s *Service) nameRecordingItem(ctx context.Context, f RecordingFile) error {
	if f.ItemNamed || !f.madeTitle(f.ItemTitle) {
		return nil
	}
	for n := range maxRecordingNames {
		if itemType, title := f.name(n); itemType == f.ItemType && title == f.ItemTitle {
			return nil
		}
	}
	for n := range maxRecordingNames {
		itemType, title := f.name(n)
		_, taken, err := s.itemsTitled(ctx, f.LibraryID, title, f.FilePath)
		if err != nil {
			return err
		}
		if !taken {
			return s.rw.RenameRecordingItem(ctx, f.ItemID, itemType, title, f.StartsAt.Local())
		}
	}
	return nil
}
