package scanner

import (
	"context"
	"sync"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// scanState is what one scan run reads once instead of once per file. It
// lives on the scan's context (withScanState) so it is scoped to that run:
// two libraries scanning at once, or a watcher's directory scan beside a
// full scan of the same library, each see only their own.
//
// Without it a rescan of an unchanged library paid four or five queries per
// file — the file row by path, the owning item, and for an episode or a
// track the two parents parentNeedsEnrich reads (plus, after a restart, the
// track's credits-read flag) — about a million round trips for a 200k-track
// library whose files had not changed at all.
type scanState struct {
	// files holds the library's file rows, by path, as they were when the
	// scan started (full scans only; nil otherwise, and once the file pass
	// is over). A path that isn't here is looked up as before, so a file
	// indexed after the snapshot, or under another library, is still found.
	files map[string]media.FileScanSnapshot

	// misfiled are the files that a full scan has found on the wrong item, by
	// path (findMisfiled). Read-only once the file pass has started.
	misfiled map[string]uuid.UUID

	// takenBooks are the audiobooks that such files are from, by path (Scanner.takeBooksApart).
	takenBooks map[string]*takenBook

	// retitledBooks are the authors, the series and the audiobooks that an admin has given another
	// title, by what their folders are called (Scanner.loadRetitledBooks). Read-only once the file
	// pass has started.
	retitledBooks map[bookKey]retitledBook

	// apart are the files of the albums that takeAlbumsApart has taken apart.
	apart []string

	// parents caches the parent items parentNeedsEnrich reads (a season and
	// its show, an album and its artist), by ID. Every episode of a show
	// asks about the same two rows, so each is read once per scan.
	//
	// Only a parent that HAS a poster is kept. That answer can't go stale in
	// a way that matters: the walk never clears a poster, and enrichment,
	// which is what gives a parent one, runs after the walk. A parent without
	// a poster is read again each time — those are the files that queue
	// enrichment anyway, so the extra read is noise next to the lookup that
	// follows. Values are *media.Item and are read-only.
	parents sync.Map

	// folderSongs and numberedOnce hold what this run has read of folders with music,
	// by their paths (Scanner.folderSongs, Scanner.numberedOnce).
	folderSongs, numberedOnce sync.Map

	// answers has what this run knows about corrected tags, by question
	// (Scanner.oncePerScan), and retitled the artists that an admin has given another
	// name (Scanner.retitledArtists).
	answers      sync.Map
	retitledOnce sync.Once
	retitled     []retitledArtist

	// filesGone is set in a music library if some of its files can be gone. Then a new file
	// may be one of them (Scanner.formerSong). former has what is known about that, by the
	// first file of each album in a folder, and successors the new files that have songs of
	// an album now.
	filesGone    bool
	former       sync.Map
	successorsMu sync.Mutex
	successors   map[uuid.UUID][]media.AlbumTrack

	// covers has what this run knows about the covers of albums, by ID (scanState.coverOf), and art
	// what pictures lie beside the music in a folder. That is read-only once the file pass has
	// started.
	covers sync.Map
	art    map[artFolder]folderArt

	// titleArt has what this run sees of the pictures beside films, shows and others, until it has
	// compared them with the last one (Scanner.showReplacedArt).
	titleArt *artWalk

	// numbers are those that songs have in their files now, if they had others
	// (Scanner.renumberSongs). Values are numberOn, by song. So it is with chapters of audiobooks.
	numbers sync.Map

	// movedBooks are the files of audiobooks that lie in something else than before
	// (Scanner.keepRenamedBooks).
	movedBooksMu sync.Mutex
	movedBooks   []movedBook

	// touched collects the items this run touched: each processed file's
	// owner before the scan (the row it was found on) and after it. A
	// directory scan limits its empty-item cleanup and its dedupe to these
	// items and their ancestors (scopeIDs) instead of the whole library.
	touched sync.Map // uuid.UUID -> struct{}

	// artLookups holds the books and authors (by item ID) whose external
	// art lookup — OpenLibrary cover, Wikipedia portrait — this scan has
	// already made or started. A multi-file book reaches that lookup once
	// per chapter file and an author once per book; without this, a book
	// with no cover asked OpenLibrary and Wikipedia again for every chapter
	// (40 chapters, 40 searches each, run in parallel by the scan workers).
	// A clean miss is remembered for the rest of the scan; a failed lookup
	// gives the claim back (releaseExternalArtLookup) so the next chapter
	// file tries again. The next scan asks again. Values are struct{}.
	artLookups sync.Map
}

// hasMisfiled reports whether the file at path is on the wrong item.
func (st *scanState) hasMisfiled(path string) bool {
	if st == nil {
		return false
	}
	_, ok := st.misfiled[path]
	return ok
}

// touch records ids as touched by this run; uuid.Nil is ignored.
func (st *scanState) touch(ids ...uuid.UUID) {
	if st == nil {
		return
	}
	for _, id := range ids {
		if id != uuid.Nil {
			st.touched.Store(id, struct{}{})
		}
	}
}

// scopeIDs returns the touched items, in no particular order.
func (st *scanState) scopeIDs() []uuid.UUID {
	var out []uuid.UUID
	st.touched.Range(func(k, _ any) bool {
		out = append(out, k.(uuid.UUID))
		return true
	})
	return out
}

// claimExternalArtLookup reports whether the caller should make the
// external art lookup for item id: true the first time in a scan, false
// after (LoadOrStore makes concurrent chapter workers agree on one).
// Outside a scan every call is true, as before.
func claimExternalArtLookup(ctx context.Context, id uuid.UUID) bool {
	st := scanStateFrom(ctx)
	if st == nil {
		return true
	}
	_, done := st.artLookups.LoadOrStore(id, struct{}{})
	return !done
}

// releaseExternalArtLookup gives up item id's claim after a lookup that
// failed (timeout, 5xx, rate limit) rather than came back empty, so a later
// file of the same scan tries again. Keeping it would leave the book or
// author without art until a new file lands: later scans skip the unchanged
// chapter files that reach the lookup. A no-op outside a scan.
func releaseExternalArtLookup(ctx context.Context, id uuid.UUID) {
	if st := scanStateFrom(ctx); st != nil {
		st.artLookups.Delete(id)
	}
}

type scanStateKey struct{}

// withScanState returns ctx carrying st.
func withScanState(ctx context.Context, st *scanState) context.Context {
	return context.WithValue(ctx, scanStateKey{}, st)
}

// scanStateFrom returns the scan run's state, or nil outside a scan (a test
// driving processFile directly): every lookup then goes to the database, as
// it did before the state existed.
func scanStateFrom(ctx context.Context) *scanState {
	st, _ := ctx.Value(scanStateKey{}).(*scanState)
	return st
}

// loadFileSnapshots reads the library's file rows for st.files in one
// query. On failure the scan goes on without them (one lookup per file, as
// before) — a slower scan, never a wrong one.
func (s *Scanner) loadFileSnapshots(ctx context.Context, libraryID uuid.UUID) map[string]media.FileScanSnapshot {
	snaps, err := s.media.ListFileScanSnapshots(ctx, libraryID)
	if err != nil {
		s.logger.WarnContext(ctx, "file snapshot read failed; looking files up one by one",
			"library_id", libraryID, "err", err)
		return nil
	}
	files := make(map[string]media.FileScanSnapshot, len(snaps))
	for _, f := range snaps {
		files[f.FilePath] = f
	}
	return files
}

// existingFile returns the indexed row for path: from the scan's snapshot
// when it has one (fromSnapshot=true; the File carries only the snapshot's
// fields, see media.FileScanSnapshot), otherwise from the database.
func (s *Scanner) existingFile(ctx context.Context, path string) (file *media.File, fromSnapshot bool, err error) {
	st := scanStateFrom(ctx)
	if st != nil && st.files != nil {
		if snap, ok := st.files[path]; ok {
			f := snap.AsFile()
			st.touch(f.MediaItemID)
			return f, true, nil
		}
	}
	f, err := s.media.GetFileByPath(ctx, path)
	if err == nil && f != nil {
		st.touch(f.MediaItemID)
	}
	return f, false, err
}

// enrichFile is the file processFile hands back with an item to enrich. A
// snapshot-built File carries only the snapshot's fields, so the full row is
// read for the enricher; that happens only for the items still needing
// enrichment, a small share of an unchanged library. If the read fails the
// snapshot File stands in: it carries the path and duration, which are what
// the enricher reads.
func (s *Scanner) enrichFile(ctx context.Context, path string, file *media.File, fromSnapshot bool) *media.File {
	if file == nil || !fromSnapshot {
		return file
	}
	if full, err := s.media.GetFileByPath(ctx, path); err == nil && full != nil && full.ID == file.ID {
		return full
	}
	return file
}

// snapshotProbed reports whether the scan's snapshot says fileID's probe
// recorded a stream or picture size (known=false when there is no snapshot
// row for it, and the caller reads the File's own fields).
func snapshotProbed(ctx context.Context, path string, fileID uuid.UUID) (probed, known bool) {
	st := scanStateFrom(ctx)
	if st == nil || st.files == nil {
		return false, false
	}
	snap, ok := st.files[path]
	if !ok || snap.ID != fileID {
		return false, false
	}
	return snap.Probed, true
}

// snapshotCreditsScanned reports whether the scan's snapshot already says
// fileID's credits were read (known=false when there is no snapshot row for
// it, and the caller asks the database).
func snapshotCreditsScanned(ctx context.Context, path string, fileID uuid.UUID) (done, known bool) {
	st := scanStateFrom(ctx)
	if st == nil || st.files == nil {
		return false, false
	}
	snap, ok := st.files[path]
	if !ok || snap.ID != fileID {
		return false, false
	}
	return snap.CreditsScanned, true
}

// parentItem reads a parent item for parentNeedsEnrich through the scan's
// parent cache (see scanState.parents).
func (s *Scanner) parentItem(ctx context.Context, id uuid.UUID) (*media.Item, error) {
	st := scanStateFrom(ctx)
	if st != nil {
		if v, ok := st.parents.Load(id); ok {
			return v.(*media.Item), nil
		}
	}
	it, err := s.media.GetItem(ctx, id)
	if err != nil || it == nil {
		return it, err
	}
	if st != nil && it.PosterPath != nil {
		st.parents.Store(id, it)
	}
	return it, nil
}
