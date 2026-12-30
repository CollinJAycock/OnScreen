package scanner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dhowden/tag"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// ── mock MediaService ────────────────────────────────────────────────────────

type mockMediaService struct {
	items      map[uuid.UUID]*media.Item
	files      map[uuid.UUID]*media.File
	fileByPath map[string]*media.File

	// Track calls to FindOrCreateHierarchyItem.
	hierarchyCalls []media.CreateItemParams
	// namesakes are the audiobooks of one title, and spreadBooks the files of those in several folders.
	// mergedBooks and restoredBooks are what was done about them, unless there is a noBooksErr.
	namesakes     []media.ShelvedBook
	noNamesakes   error
	spreadBooks   []media.AudiobookFile
	mergedBooks   []media.DuplicatePair
	restoredBooks [][]uuid.UUID
	noBooksErr    error
	// retitledBooks are those that an admin has given another title.
	retitledBooks []media.RetitledBook
	retitledErr   error
	// repairCalls counts RepairMergedAudiobooks calls.
	repairCalls int
	// ownItemCalls has, for each GiveRecordingsOwnItems call, how many files
	// had been stored before it.
	ownItemCalls []int
	// recordings is the DVR's list, by file. recordingCalls are AddRecording's.
	recordings     map[string]media.Recording
	recordingCalls []media.Recording
	// hierarchyFind, when set, lets FindOrCreateHierarchyItem return an
	// existing item (non-nil result) instead of always creating one.
	hierarchyFind func(p media.CreateItemParams) *media.Item
	// Track calls to FillTrackPosition; fillErr, when set, fails a call
	// (the unique-position index refusing it) by returning non-nil.
	fillCalls []fillCall
	fillErr   func(index, disc *int) error
	// Track calls to FindOrCreateItem.
	flatCalls []media.CreateItemParams
	// Track calls to CreateOrUpdateFile (which item the file was pointed at).
	fileCalls []media.CreateFileParams
	// Count calls to GetItem (the orphan-heal gate must run once per file).
	getItemCalls int
	// ListFoldedTrackItemIDs' result per library, and the titles
	// UpdateItemTitle was called with.
	foldedTracks map[uuid.UUID][]uuid.UUID
	titleCalls   []string

	// Dedupe stub: records calls and returns dedupeResult/dedupeErr.
	dedupeCalls  []dedupeCall
	dedupeResult media.DedupeResult
	dedupeErr    error

	// Cleanup calls: library-wide (cleanupCalls) and scoped (the scope of
	// each CleanupEmptyItemsIn call).
	cleanupCalls      int
	scopedCleanupArgs [][]uuid.UUID

	// Enrichment-attempt tracking for shouldEnrich tests.
	enrichAttempts        map[uuid.UUID]time.Time
	touchedEnrichAttempts []uuid.UUID

	// SetFileDynamicRange calls, in order; dynamicRangeErr fails them.
	dynamicRangeCalls []dynamicRangeCall
	dynamicRangeErr   error
	// clearedStreams are the files that ClearFileStreams was called with.
	clearedStreams []media.File

	// SetEpisodeIndexEnd calls, in order.
	indexEndCalls []indexEndCall
	// filesByItem, when set, is what GetFiles returns per item (nil
	// otherwise, as before).
	filesByItem map[uuid.UUID][]media.File
	// SetFileNaming calls, in order.
	namingCalls []namingCall
	// SetFileSize calls, in order, and how often MarkFileActive was called (an
	// active file the mtime fast skip passes over never reaches it).
	sizeCalls       []sizeCall
	markActiveCalls int
	// RecheckFile calls, in order.
	recheckCalls []uuid.UUID

	// Per-scan reads: GetFileByPath / ListFileScanSnapshots /
	// ListActiveFileRefs call counts, what ListActiveFileRefs returns, and
	// each file's credits-read flag as the snapshot reports it.
	getFileByPathCalls int
	snapshotCalls      int
	snapshotErr        error
	activeRefsCalls    int
	activeRefs         []media.FileRef
	activeRefsErr      error
	creditsScanned     map[uuid.UUID]bool
	// DeleteFile, MarkMissing, SoftDeleteItemIfEmpty and RestoreItemAncestry
	// calls, in order.
	deletedFiles, missingFiles, hiddenItems, restoredItems []uuid.UUID
	// restoreErr fails RestoreItemAncestry: something has the item's place.
	restoreErr   error
	versions     []media.FileRef   // ListVersions' result
	severalFiles []media.ItemFiles // ListItemsWithSeveralFiles' result
	showFiles    []media.ShowFiles // ListShowFiles' result
	mixedErr     error             // of both
	// unevenAlbums, albumSongs and datedLikeAnother are the results of the queries of
	// that name, and trackMoves the songs that MoveTrack was called with, and their albums.
	unevenAlbums     []uuid.UUID
	albumSongs       []media.AlbumTrack
	datedLikeAnother []media.AlbumPair
	trackMoves       [][2]uuid.UUID
	remeasured       []string // RemeasureAlbumsOf's files
	moveErr          error
	listeningMoves   [][2]uuid.UUID // that MoveListening was called with
	// takenTitles are the ones that UpdateItemTitle refuses: another item has them.
	takenTitles []string
	// corrected are the songs that CorrectSong was called with, as "Tonight: 1976 Rock", and
	// redated is its result.
	corrected  []string
	redated    *media.Item
	correctErr error
	// tagged has the values that SetTagValues and SetArtistMusicBrainzID were called with.
	tagged map[uuid.UUID]media.TagValues
	tagErr error
	// events are the event folders that LeaveEventCollections left an item in.
	events map[uuid.UUID][]string
	// replacedPictures are the ones that PicturesReplaced was called with.
	replacedPictures []media.ReplacedPicture
	replacedErr      error
	// titlesIn is what ListTitlesInFolder returns, by folder.
	titlesIn map[string][]media.FolderTitle
	// missingByHash are the missing files that MoveMissingFile can find.
	missingByHash map[string]*media.File
}

type namingCall struct {
	id        uuid.UUID
	edition   *string
	partIndex *int
}

type sizeCall struct {
	id   uuid.UUID
	size int64
}

type dynamicRangeCall struct {
	id        uuid.UUID
	hdrType   *string
	dvProfile *int
}

type dedupeCall struct {
	itemType  string
	libraryID uuid.UUID
	// scope is the item set of a scoped (directory-scan) call; nil for a
	// library-wide one.
	scope []uuid.UUID
}

type fillCall struct {
	id          uuid.UUID
	index, disc *int
}

func newMockMediaService() *mockMediaService {
	return &mockMediaService{
		items:      make(map[uuid.UUID]*media.Item),
		files:      make(map[uuid.UUID]*media.File),
		fileByPath: make(map[string]*media.File),
		tagged:     make(map[uuid.UUID]media.TagValues),
	}
}

func (m *mockMediaService) FindOrCreateItem(_ context.Context, p media.CreateItemParams) (*media.Item, error) {
	m.flatCalls = append(m.flatCalls, p)
	it := &media.Item{
		ID:        uuid.New(),
		LibraryID: p.LibraryID,
		Type:      p.Type,
		Title:     p.Title,
		SortTitle: p.SortTitle,
		Year:      p.Year,
		ParentID:  p.ParentID,
		Index:     p.Index,
	}
	m.items[it.ID] = it
	return it, nil
}

func (m *mockMediaService) FindOrCreateHierarchyItem(_ context.Context, p media.CreateItemParams) (*media.Item, error) {
	m.hierarchyCalls = append(m.hierarchyCalls, p)
	if m.hierarchyFind != nil {
		if found := m.hierarchyFind(p); found != nil {
			return found, nil
		}
	}
	it := &media.Item{
		ID:         uuid.New(),
		LibraryID:  p.LibraryID,
		Type:       p.Type,
		Title:      p.Title,
		SortTitle:  p.SortTitle,
		Year:       p.Year,
		ParentID:   p.ParentID,
		Index:      p.Index,
		DiscNumber: p.DiscNumber,
	}
	m.items[it.ID] = it
	return it, nil
}

func (m *mockMediaService) CreateOrUpdateFile(_ context.Context, p media.CreateFileParams) (*media.File, bool, error) {
	m.fileCalls = append(m.fileCalls, p)
	f := &media.File{
		ID:          uuid.New(),
		MediaItemID: p.MediaItemID,
		FilePath:    p.FilePath,
		FileSize:    p.FileSize,
		Edition:     p.Edition,
		PartIndex:   p.PartIndex,
		Status:      "active",
	}
	m.files[f.ID] = f
	m.fileByPath[p.FilePath] = f
	return f, true, nil
}

func (m *mockMediaService) GetFileByPath(_ context.Context, path string) (*media.File, error) {
	m.getFileByPathCalls++
	if f, ok := m.fileByPath[path]; ok {
		return f, nil
	}
	return nil, errors.New("not found")
}

func (m *mockMediaService) GetItem(_ context.Context, id uuid.UUID) (*media.Item, error) {
	m.getItemCalls++
	if it, ok := m.items[id]; ok {
		return it, nil
	}
	return nil, errors.New("not found")
}

func (m *mockMediaService) UpdateItemMetadata(_ context.Context, p media.UpdateItemMetadataParams) (*media.Item, error) {
	if it, ok := m.items[p.ID]; ok {
		it.Title = p.Title
		it.SortTitle = p.SortTitle
		it.OriginalTitle = p.OriginalTitle
		it.Summary = p.Summary
		it.Year = p.Year
		it.OriginallyAvailableAt = p.OriginallyAvailableAt
		it.DurationMS = p.DurationMS
		if p.PosterPath != nil {
			it.PosterPath = p.PosterPath
		}
		if p.FanartPath != nil {
			it.FanartPath = p.FanartPath
		}
		return it, nil
	}
	return nil, errors.New("not found")
}

func (m *mockMediaService) UpdateItemDuration(_ context.Context, id uuid.UUID, durationMS int64) error {
	if it, ok := m.items[id]; ok {
		it.DurationMS = &durationMS
	}
	return nil
}

func (m *mockMediaService) ClearItemArtPaths(_ context.Context, id uuid.UUID, clearPoster, _ bool) error {
	if it, ok := m.items[id]; ok && clearPoster {
		it.PosterPath = nil
	}
	return nil
}

// MoveItemArt stores the paths, as the SQL does.
func (m *mockMediaService) MoveItemArt(_ context.Context, id uuid.UUID, to media.ArtPaths) error {
	if m.moveErr != nil {
		return m.moveErr
	}
	item := m.items[id]
	for path, now := range map[**string]*string{&item.PosterPath: to.Poster, &item.FanartPath: to.Fanart, &item.ThumbPath: to.Thumb, &item.LogoPath: to.Logo, &item.BannerPath: to.Banner, &item.DiscArtPath: to.DiscArt} {
		if now != nil {
			*path = now
		}
	}
	return nil
}
func (m *mockMediaService) PicturesReplaced(_ context.Context, _ uuid.UUID, pictures []media.ReplacedPicture) (int64, error) {
	m.replacedPictures = append(m.replacedPictures, pictures...)
	return int64(len(pictures)), m.replacedErr
}
func (m *mockMediaService) ListTitlesInFolder(_ context.Context, _ uuid.UUID, folder string) ([]media.FolderTitle, error) {
	return m.titlesIn[folder], m.mixedErr
}
func (m *mockMediaService) LoadRemembered(context.Context, uuid.UUID) error { return nil }
func (m *mockMediaService) ListVersions(context.Context, []uuid.UUID) ([]media.FileRef, error) {
	return m.versions, nil
}
func (m *mockMediaService) UpdateItemPosterPath(_ context.Context, id uuid.UUID, posterPath string) error {
	if it, ok := m.items[id]; ok {
		it.PosterPath = &posterPath
	}
	return nil
}

func (m *mockMediaService) UpdateItemTakenAt(_ context.Context, id uuid.UUID, takenAt time.Time) error {
	if it, ok := m.items[id]; ok {
		it.OriginallyAvailableAt = &takenAt
	}
	return nil
}

func (m *mockMediaService) StoredTrackDisc(_ context.Context, id uuid.UUID) (*int, error) {
	if it, ok := m.items[id]; ok {
		return it.DiscNumber, nil
	}
	return nil, errors.New("not found")
}

func (m *mockMediaService) UpdateItemLyrics(_ context.Context, _ uuid.UUID, _, _ *string) error {
	return nil
}

// FillTrackPosition records the call and applies it fill-only, like the SQL.
func (m *mockMediaService) FillTrackPosition(_ context.Context, id uuid.UUID, index, disc *int) (bool, error) {
	m.fillCalls = append(m.fillCalls, fillCall{id: id, index: index, disc: disc})
	if m.fillErr != nil {
		if err := m.fillErr(index, disc); err != nil {
			return false, err
		}
	}
	it, ok := m.items[id]
	if !ok || (it.Type != "track" && it.Type != "audiobook_chapter") {
		return false, nil
	}
	changed := false
	if it.Index == nil && index != nil {
		v := *index
		it.Index, changed = &v, true
	}
	if it.DiscNumber == nil && disc != nil {
		v := *disc
		it.DiscNumber, changed = &v, true
	}
	return changed, nil
}
func (m *mockMediaService) ListFoldedTrackItemIDs(_ context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	return m.foldedTracks[libraryID], nil
}
func (m *mockMediaService) UpdateItemTitle(_ context.Context, id uuid.UUID, title, sortTitle string) error {
	m.titleCalls = append(m.titleCalls, title)
	if slices.Contains(m.takenTitles, title) {
		return media.ErrConflict
	}
	if it, ok := m.items[id]; ok {
		it.Title, it.SortTitle = title, sortTitle
	}
	return nil
}

// SetEpisodeIndexEnd records the call and applies it to episode rows only,
// leaving an unchanged row alone, like the SQL.
func (m *mockMediaService) SetEpisodeIndexEnd(_ context.Context, id uuid.UUID, indexEnd *int) (bool, error) {
	m.indexEndCalls = append(m.indexEndCalls, indexEndCall{id: id, end: indexEnd})
	it, ok := m.items[id]
	if !ok || it.Type != "episode" {
		return false, nil
	}
	if (it.IndexEnd == nil) == (indexEnd == nil) && (indexEnd == nil || *it.IndexEnd == *indexEnd) {
		return false, nil
	}
	if indexEnd == nil {
		it.IndexEnd = nil
	} else {
		v := *indexEnd
		it.IndexEnd = &v
	}
	return true, nil
}

type indexEndCall struct {
	id  uuid.UUID
	end *int
}

func (m *mockMediaService) SetItemKind(_ context.Context, _ uuid.UUID, _ string) error {
	return nil
}
func (m *mockMediaService) MarkFileActive(_ context.Context, _ uuid.UUID) error {
	m.markActiveCalls++
	return nil
}

func (m *mockMediaService) RecheckFile(_ context.Context, id uuid.UUID) error {
	m.recheckCalls = append(m.recheckCalls, id)
	return nil
}

// SetFileSize records the call and applies it to the row, like the SQL.
func (m *mockMediaService) SetFileSize(_ context.Context, id uuid.UUID, size int64) error {
	m.sizeCalls = append(m.sizeCalls, sizeCall{id: id, size: size})
	for _, f := range m.fileByPath {
		if f.ID == id {
			f.FileSize = size
		}
	}
	return nil
}
func (m *mockMediaService) ClearFileStreams(_ context.Context, f *media.File) error {
	m.clearedStreams = append(m.clearedStreams, *f)
	return nil
}

func (m *mockMediaService) SetFileDynamicRange(_ context.Context, id uuid.UUID, hdrType *string, dvProfile *int) error {
	m.dynamicRangeCalls = append(m.dynamicRangeCalls, dynamicRangeCall{id: id, hdrType: hdrType, dvProfile: dvProfile})
	return m.dynamicRangeErr
}
func (m *mockMediaService) SetFileNaming(_ context.Context, id uuid.UUID, edition *string, partIndex *int) error {
	m.namingCalls = append(m.namingCalls, namingCall{id: id, edition: edition, partIndex: partIndex})
	if f, ok := m.files[id]; ok {
		f.Edition, f.PartIndex = edition, partIndex
	}
	return nil
}
func (m *mockMediaService) MarkMissing(_ context.Context, id uuid.UUID) error {
	m.missingFiles = append(m.missingFiles, id)
	return nil
}

// MoveMissingFile finds the file by missingByHash.
func (m *mockMediaService) MoveMissingFile(_ context.Context, _ uuid.UUID, hash, path string) (*media.File, string, error) {
	f, ok := m.missingByHash[hash]
	if !ok {
		return nil, "", media.ErrNotFound
	}
	delete(m.missingByHash, hash)
	from := f.FilePath
	f.FilePath = path
	return f, from, nil
}
func (m *mockMediaService) ListShowFiles(context.Context, uuid.UUID) ([]media.ShowFiles, error) {
	return m.showFiles, m.mixedErr
}
func (m *mockMediaService) ListAlbumSongs(_ context.Context, albums []uuid.UUID) (songs []media.AlbumTrack, err error) {
	for _, song := range m.albumSongs {
		if slices.Contains(albums, song.AlbumID) {
			songs = append(songs, song)
		}
	}
	return songs, m.mixedErr
}
func (m *mockMediaService) ListAlbumsWithSongs(context.Context, uuid.UUID, string, string, []media.AlbumSong) ([]media.KnownAlbum, error) {
	return nil, m.mixedErr
}
func (m *mockMediaService) ScannedSongs(context.Context, []media.AlbumSong) ([]media.ScannedSong, error) {
	return nil, m.mixedErr
}
func (m *mockMediaService) RenumberTracks(context.Context, uuid.UUID, []media.TrackNumber) error {
	return nil
}
func (m *mockMediaService) ListFilePathsBelow(context.Context, uuid.UUID) ([]string, error) {
	return nil, nil
}
func (m *mockMediaService) TakePlace(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return false, nil
}
func (m *mockMediaService) MoveListening(_ context.Context, from, to uuid.UUID) error {
	m.listeningMoves = append(m.listeningMoves, [2]uuid.UUID{from, to})
	return m.moveErr
}
func (m *mockMediaService) CorrectSong(_ context.Context, song *media.Item, year *int, genres []string) (*media.Item, error) {
	value := song.Title + ":"
	if year != nil {
		value += fmt.Sprint(" ", *year)
	}
	m.corrected = append(m.corrected, strings.Join(append([]string{value}, genres...), " "))
	return m.redated, m.correctErr
}
func (m *mockMediaService) SetTagValues(_ context.Context, id uuid.UUID, v media.TagValues) error {
	if m.tagErr == nil {
		m.tagged[id] = v
	}
	return m.tagErr
}
func (m *mockMediaService) SetArtistMusicBrainzID(ctx context.Context, id, mbid uuid.UUID) (bool, error) {
	return m.tagErr == nil, m.SetTagValues(ctx, id, media.TagValues{ID: mbid})
}
func (m *mockMediaService) RecallSong(context.Context, media.AlbumTrack) (bool, error) {
	return true, nil
}
func (m *mockMediaService) ListUnevenAlbums(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	return m.unevenAlbums, m.mixedErr
}
func (m *mockMediaService) ListRetitledArtists(context.Context, uuid.UUID) ([]media.RetitledArtist, error) {
	return nil, nil
}
func (m *mockMediaService) ListChildren(_ context.Context, parentID uuid.UUID) (children []media.Item, err error) {
	for _, item := range m.items {
		if item.ParentID != nil && *item.ParentID == parentID {
			children = append(children, *item)
		}
	}
	return children, nil
}
func (m *mockMediaService) MoveTrack(_ context.Context, id, albumID uuid.UUID) error {
	m.trackMoves = append(m.trackMoves, [2]uuid.UUID{id, albumID})
	for i := range m.albumSongs {
		if m.albumSongs[i].TrackID == id && m.moveErr == nil {
			m.albumSongs[i].AlbumID = albumID
		}
	}
	return m.moveErr
}
func (m *mockMediaService) RemeasureAlbumsOf(_ context.Context, paths []string) error {
	m.remeasured = append(m.remeasured, paths...)
	return m.mixedErr
}
func (m *mockMediaService) ListAlbumsDatedLikeAnother(context.Context, uuid.UUID) ([]media.AlbumPair, error) {
	return m.datedLikeAnother, m.mixedErr
}
func (m *mockMediaService) ListItemsWithSeveralFiles(context.Context, uuid.UUID) ([]media.ItemFiles, error) {
	return m.severalFiles, m.mixedErr
}
func (m *mockMediaService) LeaveEventCollections(_ context.Context, id uuid.UUID, events []string) error {
	if m.events == nil {
		m.events = map[uuid.UUID][]string{}
	}
	m.events[id] = events
	return nil
}
func (m *mockMediaService) DeleteFile(_ context.Context, id uuid.UUID) error {
	m.deletedFiles = append(m.deletedFiles, id)
	return nil
}
func (m *mockMediaService) SoftDeleteItemIfEmpty(_ context.Context, id uuid.UUID) error {
	m.hiddenItems = append(m.hiddenItems, id)
	return nil
}
func (m *mockMediaService) RestoreItemAncestry(_ context.Context, id uuid.UUID) error {
	m.restoredItems = append(m.restoredItems, id)
	return m.restoreErr
}
func (m *mockMediaService) GetFiles(_ context.Context, itemID uuid.UUID) ([]media.File, error) {
	if m.filesByItem != nil {
		return m.filesByItem[itemID], nil
	}
	return nil, nil
}
func (m *mockMediaService) ListActiveFilesForLibrary(_ context.Context, _ uuid.UUID) ([]media.File, error) {
	return nil, nil
}

// ListFileScanSnapshots mirrors the SQL: every file row whose item is in the
// library, narrowed to the snapshot's fields. Derived from fileByPath, so a
// full scan in any test decides unchanged files from the snapshot exactly
// where GetFileByPath would have found the row.
func (m *mockMediaService) ListFileScanSnapshots(_ context.Context, libraryID uuid.UUID) ([]media.FileScanSnapshot, error) {
	m.snapshotCalls++
	if m.snapshotErr != nil {
		return nil, m.snapshotErr
	}
	var out []media.FileScanSnapshot
	for path, f := range m.fileByPath {
		it, ok := m.items[f.MediaItemID]
		if !ok || it.LibraryID != libraryID {
			continue
		}
		out = append(out, media.FileScanSnapshot{
			ID: f.ID, MediaItemID: f.MediaItemID, FilePath: path, FileSize: f.FileSize,
			FileHash: f.FileHash, Status: f.Status, ScannedAt: f.ScannedAt, DurationMS: f.DurationMS,
			HDRType: f.HDRType, DVProfile: f.DVProfile, Edition: f.Edition, PartIndex: f.PartIndex,
			CreditsScanned: m.creditsScanned[f.ID],
			Probed:         f.VideoCodec != nil || f.AudioCodec != nil || f.ResolutionW != nil,
		})
	}
	return out, nil
}

// ListActiveFileRefs returns activeRefs (nil unless a test sets it, so
// existing scans see no orphan candidates, as before).
func (m *mockMediaService) ListActiveFileRefs(_ context.Context, _ uuid.UUID) ([]media.FileRef, error) {
	m.activeRefsCalls++
	return m.activeRefs, m.activeRefsErr
}
func (m *mockMediaService) PromoteExpiredMissing(_ context.Context, _ uuid.UUID, _ time.Duration) (int, error) {
	return 0, nil
}
func (m *mockMediaService) UpsertPhotoMetadata(_ context.Context, _ media.PhotoMetadataParams) error {
	return nil
}
func (m *mockMediaService) CleanupEmptyItems(_ context.Context, _ uuid.UUID) error {
	m.cleanupCalls++
	return nil
}
func (m *mockMediaService) CleanupEmptyItemsIn(_ context.Context, _ uuid.UUID, ids []uuid.UUID) error {
	m.scopedCleanupArgs = append(m.scopedCleanupArgs, append([]uuid.UUID(nil), ids...))
	return nil
}
func (m *mockMediaService) DedupeTopLevelItemsIn(_ context.Context, itemType string, libraryID uuid.UUID, ids []uuid.UUID) (media.DedupeResult, error) {
	m.dedupeCalls = append(m.dedupeCalls, dedupeCall{itemType: itemType, libraryID: libraryID, scope: append([]uuid.UUID{}, ids...)})
	return m.dedupeResult, m.dedupeErr
}

// ScopeAncestors walks the mock's parent links from each id, returning the
// live items of itemType in the library along the way.
func (m *mockMediaService) ScopeAncestors(_ context.Context, libraryID uuid.UUID, itemType string, ids []uuid.UUID) ([]uuid.UUID, error) {
	seen := map[uuid.UUID]bool{}
	var out []uuid.UUID
	for _, id := range ids {
		for cur := m.items[id]; cur != nil && !seen[cur.ID]; {
			seen[cur.ID] = true
			if cur.Type == itemType && cur.LibraryID == libraryID {
				out = append(out, cur.ID)
			}
			if cur.ParentID == nil {
				break
			}
			cur = m.items[*cur.ParentID]
		}
	}
	return out, nil
}
func (m *mockMediaService) GetEnrichAttemptedAt(_ context.Context, id uuid.UUID) (*time.Time, error) {
	if ts, ok := m.enrichAttempts[id]; ok {
		return &ts, nil
	}
	return nil, nil
}
func (m *mockMediaService) TouchEnrichAttempt(_ context.Context, id uuid.UUID) error {
	if m.enrichAttempts == nil {
		m.enrichAttempts = make(map[uuid.UUID]time.Time)
	}
	m.enrichAttempts[id] = time.Now()
	m.touchedEnrichAttempts = append(m.touchedEnrichAttempts, id)
	return nil
}
func (m *mockMediaService) DedupeTopLevelItems(_ context.Context, itemType string, libraryID *uuid.UUID) (media.DedupeResult, error) {
	call := dedupeCall{itemType: itemType}
	if libraryID != nil {
		call.libraryID = *libraryID
	}
	m.dedupeCalls = append(m.dedupeCalls, call)
	return m.dedupeResult, m.dedupeErr
}
func (m *mockMediaService) DedupeChildItems(_ context.Context, itemType string, parentID *uuid.UUID) (media.DedupeResult, error) {
	call := dedupeCall{itemType: itemType}
	if parentID != nil {
		call.libraryID = *parentID
	}
	m.dedupeCalls = append(m.dedupeCalls, call)
	return m.dedupeResult, m.dedupeErr
}
func (m *mockMediaService) MergeCollabArtists(_ context.Context, libraryID *uuid.UUID) (media.DedupeResult, error) {
	call := dedupeCall{itemType: "collab-artist"}
	if libraryID != nil {
		call.libraryID = *libraryID
	}
	m.dedupeCalls = append(m.dedupeCalls, call)
	return m.dedupeResult, m.dedupeErr
}
func (m *mockMediaService) ListAudiobooksOfOneTitle(_ context.Context, libraryID uuid.UUID) ([]media.ShelvedBook, error) {
	m.dedupeCalls = append(m.dedupeCalls, dedupeCall{itemType: "cross-parent-audiobook", libraryID: libraryID})
	return m.namesakes, m.dedupeErr
}
func (m *mockMediaService) MergeAudiobooks(_ context.Context, pairs []media.DuplicatePair) (media.DedupeResult, error) {
	m.mergedBooks = append(m.mergedBooks, pairs...)
	return media.DedupeResult{MergedItems: len(pairs)}, nil
}
func (m *mockMediaService) MergeAudiobooksOfOneFolder(_ context.Context, libraryID uuid.UUID) (media.DedupeResult, error) {
	m.dedupeCalls = append(m.dedupeCalls, dedupeCall{itemType: "audiobooks of one folder", libraryID: libraryID})
	return m.dedupeResult, m.dedupeErr
}
func (m *mockMediaService) ListSpreadAudiobooks(_ context.Context, _ uuid.UUID) ([]media.AudiobookFile, error) {
	return m.spreadBooks, nil
}
func (m *mockMediaService) ListAudiobookNamesakes(_ context.Context, _ uuid.UUID, _ []string) ([]media.ShelvedBook, error) {
	return m.namesakes, m.noNamesakes
}
func (m *mockMediaService) ListRetitledBooks(_ context.Context, _ uuid.UUID) ([]media.RetitledBook, error) {
	return m.retitledBooks, m.retitledErr
}
func (m *mockMediaService) RestoreAudiobook(_ context.Context, id uuid.UUID, going []uuid.UUID) error {
	if m.noBooksErr != nil {
		return m.noBooksErr
	}
	m.restoredBooks = append(m.restoredBooks, append([]uuid.UUID{id}, going...))
	return nil
}
func (m *mockMediaService) PrunePhantomAudiobooks(_ context.Context, _ uuid.UUID) (int, error) {
	return 0, nil
}
func (m *mockMediaService) FindRecording(_ context.Context, libraryID uuid.UUID, path string) (media.Recording, bool, error) {
	r, ok := m.recordings[path]
	if !ok {
		r, ok = media.RecordingFromFileName(path)
	}
	r.LibraryID = libraryID
	return r, ok, nil
}
func (m *mockMediaService) AddRecording(ctx context.Context, r media.Recording, p media.CreateFileParams) (*media.File, bool, error) {
	m.recordingCalls = append(m.recordingCalls, r)
	it := &media.Item{ID: uuid.New(), LibraryID: r.LibraryID, Type: "movie", Title: r.Title}
	m.items[it.ID] = it
	p.MediaItemID = it.ID
	return m.CreateOrUpdateFile(ctx, p)
}
func (m *mockMediaService) GiveRecordingsOwnItems(_ context.Context, _ uuid.UUID) (int, error) {
	m.ownItemCalls = append(m.ownItemCalls, len(m.fileCalls))
	return 0, nil
}
func (m *mockMediaService) RepairMergedAudiobooks(_ context.Context, _ uuid.UUID) (int, int64, error) {
	m.repairCalls++
	return 0, 0, nil
}
func (m *mockMediaService) PruneEmptyBookAuthors(_ context.Context, _ uuid.UUID) (int, error) {
	return 0, nil
}
func (m *mockMediaService) UpsertEventCollection(_ context.Context, _ uuid.UUID, _ string) (uuid.UUID, error) {
	return uuid.Nil, nil
}
func (m *mockMediaService) AddItemToCollection(_ context.Context, _, _ uuid.UUID) error {
	return nil
}
func (m *mockMediaService) ListItems(_ context.Context, libraryID uuid.UUID, itemType string, _, _ int32) ([]media.Item, error) {
	var out []media.Item
	for _, it := range m.items {
		if it.LibraryID == libraryID && it.Type == itemType && it.ParentID == nil {
			out = append(out, *it)
		}
	}
	return out, nil
}
func (m *mockMediaService) FindTopLevelItem(_ context.Context, libraryID uuid.UUID, itemType, title string) (*media.Item, error) {
	for _, it := range m.items {
		if it.LibraryID == libraryID && it.Type == itemType && it.ParentID == nil && it.Title == title {
			return it, nil
		}
	}
	return nil, nil
}

func newTestScanner(svc *mockMediaService) *Scanner {
	return New(svc, nil, nil, slog.Default())
}

// ── processShowHierarchy ─────────────────────────────────────────────────────

func TestProcessShowHierarchy_S01E03(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	episode, err := s.processShowHierarchy(context.Background(), libID, "/media/tv/Breaking.Bad.S01E03.mkv", []string{"/media/tv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if episode.Type != "episode" {
		t.Errorf("type: got %q, want %q", episode.Type, "episode")
	}
	if episode.Title != "Episode 3" {
		t.Errorf("title: got %q, want %q", episode.Title, "Episode 3")
	}
	if episode.Index == nil || *episode.Index != 3 {
		t.Errorf("index: got %v, want 3", episode.Index)
	}

	// Should have created 3 hierarchy items: show, season, episode.
	if len(svc.hierarchyCalls) != 3 {
		t.Fatalf("expected 3 hierarchy calls, got %d", len(svc.hierarchyCalls))
	}
	if svc.hierarchyCalls[0].Type != "show" {
		t.Errorf("call[0] type: got %q, want %q", svc.hierarchyCalls[0].Type, "show")
	}
	if svc.hierarchyCalls[0].Title != "Breaking Bad" {
		t.Errorf("call[0] title: got %q, want %q", svc.hierarchyCalls[0].Title, "Breaking Bad")
	}
	if svc.hierarchyCalls[1].Type != "season" {
		t.Errorf("call[1] type: got %q, want %q", svc.hierarchyCalls[1].Type, "season")
	}
	if svc.hierarchyCalls[2].Type != "episode" {
		t.Errorf("call[2] type: got %q, want %q", svc.hierarchyCalls[2].Type, "episode")
	}
}

func TestProcessShowHierarchy_FolderStructure(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	episode, err := s.processShowHierarchy(context.Background(), libID, "/media/tv/The Wire/Season 3/S03E07.mkv", []string{"/media/tv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if episode.Type != "episode" {
		t.Errorf("type: got %q, want %q", episode.Type, "episode")
	}
	// Verify the show was created with the correct title from folder structure.
	if svc.hierarchyCalls[0].Title != "The Wire" {
		t.Errorf("show title: got %q, want %q", svc.hierarchyCalls[0].Title, "The Wire")
	}
}

func TestProcessShowHierarchy_UnparseableFallsBack(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	// A filename without any S##E## or 1x03 pattern should fall back to flat episode.
	item, err := s.processShowHierarchy(context.Background(), libID, "/media/tv/Some.Random.Video.2020.mkv", []string{"/media/tv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if item.Type != "episode" {
		t.Errorf("type: got %q, want %q", item.Type, "episode")
	}
	// Should use FindOrCreateItem (flat), not FindOrCreateHierarchyItem.
	if len(svc.hierarchyCalls) != 0 {
		t.Errorf("expected 0 hierarchy calls for unparseable file, got %d", len(svc.hierarchyCalls))
	}
	if len(svc.flatCalls) != 1 {
		t.Errorf("expected 1 flat call for unparseable file, got %d", len(svc.flatCalls))
	}
}

func TestProcessShowHierarchy_1x03Pattern(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	episode, err := s.processShowHierarchy(context.Background(), libID, "/media/tv/Show Name 2x05.mkv", []string{"/media/tv"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if episode.Index == nil || *episode.Index != 5 {
		t.Errorf("episode index: got %v, want 5", episode.Index)
	}
	// Season should be 2.
	if svc.hierarchyCalls[1].Index == nil || *svc.hierarchyCalls[1].Index != 2 {
		t.Errorf("season index: got %v, want 2", svc.hierarchyCalls[1].Index)
	}
}

// TestProcessShowHierarchy_UnspacedDashAnime is the regression guard for
// the QA orphans: the Moozzi2 BD-rip name used to reach the "No parser
// matched" fallback and become a parentless flat episode titled
// "Dungeon Meshi-13 [BD" (year 1920, scraped from 1920x1080). It must now
// build the full show → season → episode chain, and the "-24 END" finale
// marker must not leak into the episode number or the title.
func TestProcessShowHierarchy_UnspacedDashAnime(t *testing.T) {
	const dir = "/anime/Delicious in Dungeon/Season 1/"
	tests := []struct {
		name        string
		path        string
		wantShow    string
		wantSeason  int
		wantEpisode int
		wantTitle   string
	}{
		{"unspaced dash", dir + "[Moozzi2] Dungeon Meshi-13 [BD 1920x1080 x265-10Bit 2Audio].mkv", "Dungeon Meshi", 1, 13, "Episode 13"},
		{"finale marker END", dir + "[Moozzi2] Dungeon Meshi-24 END [BD 1920x1080 x265-10Bit 2Audio].mkv", "Dungeon Meshi", 1, 24, "Episode 24"},
		// A sequel filed under "Season 2" takes that season, not the
		// synthetic 1: QA's Clannad After Story episodes sit beside
		// "Clannad.2007.S02E01…" and must land on the same season row
		// rather than on top of Clannad S1E20 (see seasonFromFolder).
		{"season folder wins over the synthetic season 1", "/anime/Clannad/Season 2/[Moozzi2] Clannad After Story-20 [BD 1920x1080 x.264 Flac].mkv", "Clannad After Story", 2, 20, "Episode 20"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newMockMediaService()
			s := newTestScanner(svc)
			libID := uuid.New()

			episode, err := s.processShowHierarchy(context.Background(), libID, tt.path, []string{"/anime"}, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if episode.Type != "episode" {
				t.Errorf("type: got %q, want %q", episode.Type, "episode")
			}
			if episode.Title != tt.wantTitle {
				t.Errorf("title: got %q, want %q", episode.Title, tt.wantTitle)
			}
			if episode.Index == nil || *episode.Index != tt.wantEpisode {
				t.Errorf("index: got %v, want %d", episode.Index, tt.wantEpisode)
			}
			if episode.ParentID == nil {
				t.Errorf("episode has no parent — the orphan shape this fix removes")
			}

			// Hierarchy, not the flat fallback: show, season, episode.
			if len(svc.flatCalls) != 0 {
				t.Errorf("expected 0 flat calls, got %d", len(svc.flatCalls))
			}
			if len(svc.hierarchyCalls) != 3 {
				t.Fatalf("expected 3 hierarchy calls, got %d", len(svc.hierarchyCalls))
			}
			if svc.hierarchyCalls[0].Type != "show" {
				t.Errorf("call[0] type: got %q, want %q", svc.hierarchyCalls[0].Type, "show")
			}
			if svc.hierarchyCalls[0].Title != tt.wantShow {
				t.Errorf("call[0] title: got %q, want %q", svc.hierarchyCalls[0].Title, tt.wantShow)
			}
			if svc.hierarchyCalls[1].Type != "season" {
				t.Errorf("call[1] type: got %q, want %q", svc.hierarchyCalls[1].Type, "season")
			}
			if svc.hierarchyCalls[1].Index == nil || *svc.hierarchyCalls[1].Index != tt.wantSeason {
				t.Errorf("call[1] season index: got %v, want %d", svc.hierarchyCalls[1].Index, tt.wantSeason)
			}
			if svc.hierarchyCalls[2].Type != "episode" {
				t.Errorf("call[2] type: got %q, want %q", svc.hierarchyCalls[2].Type, "episode")
			}
			if svc.hierarchyCalls[2].Index == nil || *svc.hierarchyCalls[2].Index != tt.wantEpisode {
				t.Errorf("call[2] episode index: got %v, want %d", svc.hierarchyCalls[2].Index, tt.wantEpisode)
			}
		})
	}
}

// TestProcessShowHierarchy_FolderPathHint pins the folder hint handed to
// FindOrCreateHierarchyItem for the show: the show folder (trailing
// separator included) for a file under "<root>/Show/…", and NOTHING for
// a file sitting directly in a library root. A library root is never a
// show folder, and ListShowsInFolder with the root as its prefix
// matches every chained file in the library and returns an arbitrary
// show — so an all-orphan flat-root set (every title key misses until
// its first file parses) healed in one scan would attach itself to
// whichever show came first. The heal is the first thing to route 100+
// previously flat files through here at once, which is why this matters.
func TestProcessShowHierarchy_FolderPathHint(t *testing.T) {
	root := filepath.Join("/anime")
	showDir := filepath.Join(root, "Mushishi")
	const file = "[Moozzi2] Mushishi-01 [BD 1920x1080 x264 FLAC].mkv"
	tests := []struct {
		name  string
		path  string
		roots []string
		want  string
	}{
		{"file directly in the library root", filepath.Join(root, file), []string{root}, ""},
		{"root given with a trailing separator", filepath.Join(root, file), []string{root + string(filepath.Separator)}, ""},
		{"file directly in the first of several roots", filepath.Join(root, file), []string{root, filepath.Join("/tv")}, ""},
		{"file directly in the second of several roots", filepath.Join(root, file), []string{filepath.Join("/tv"), root}, ""},
		{"season folder directly in the library root", filepath.Join(root, "Season 1", file), []string{root}, ""},
		{"file in a show folder", filepath.Join(showDir, file), []string{root}, showDir + string(filepath.Separator)},
		{"file in a season folder", filepath.Join(showDir, "Season 1", file), []string{root}, showDir + string(filepath.Separator)},
		{"file in a show folder, several roots", filepath.Join(showDir, file), []string{filepath.Join("/tv"), root}, showDir + string(filepath.Separator)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := newMockMediaService()
			s := newTestScanner(svc)

			if _, err := s.processShowHierarchy(context.Background(), uuid.New(), tt.path, tt.roots, nil); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(svc.hierarchyCalls) != 3 || svc.hierarchyCalls[0].Type != "show" {
				t.Fatalf("expected the show to be the first of 3 hierarchy calls, got %d calls", len(svc.hierarchyCalls))
			}
			if svc.hierarchyCalls[0].Title != "Mushishi" {
				t.Errorf("show title: got %q, want %q", svc.hierarchyCalls[0].Title, "Mushishi")
			}
			if got := svc.hierarchyCalls[0].FolderPath; got != tt.want {
				t.Errorf("show FolderPath: got %q, want %q", got, tt.want)
			}
		})
	}
}

// ── processMusicHierarchy ────────────────────────────────────────────────────

// stubTagReader replaces readTagFrom to inject fake tag data in tests.
type stubTagMetadata struct {
	artist  string
	album   string
	title   string
	trackN  int
	trackT  int
	year    int
	genre   string
	picture *tag.Picture
}

func (s *stubTagMetadata) Format() tag.Format          { return tag.UnknownFormat }
func (s *stubTagMetadata) FileType() tag.FileType      { return tag.UnknownFileType }
func (s *stubTagMetadata) Title() string               { return s.title }
func (s *stubTagMetadata) Album() string               { return s.album }
func (s *stubTagMetadata) Artist() string              { return s.artist }
func (s *stubTagMetadata) AlbumArtist() string         { return s.artist }
func (s *stubTagMetadata) Composer() string            { return "" }
func (s *stubTagMetadata) Genre() string               { return s.genre }
func (s *stubTagMetadata) Year() int                   { return s.year }
func (s *stubTagMetadata) Track() (int, int)           { return s.trackN, s.trackT }
func (s *stubTagMetadata) Disc() (int, int)            { return 0, 0 }
func (s *stubTagMetadata) Picture() *tag.Picture       { return s.picture }
func (s *stubTagMetadata) Lyrics() string              { return "" }
func (s *stubTagMetadata) Comment() string             { return "" }
func (s *stubTagMetadata) Raw() map[string]interface{} { return nil }

func TestProcessMusicHierarchy_WithTags(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	// Create a temp file and stub the tag reader.
	dir := t.TempDir()
	filePath := filepath.Join(dir, "song.flac")
	if err := os.WriteFile(filePath, []byte("fake audio"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := readTagFrom
	readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
		return &stubTagMetadata{
			artist: "Pink Floyd",
			album:  "Dark Side of the Moon",
			title:  "Time",
			trackN: 4,
			year:   1973,
			genre:  "Progressive Rock",
		}, nil
	}
	defer func() { readTagFrom = orig }()

	track, _, err := s.processMusicHierarchy(context.Background(), libID, filePath, []string{"/media/music"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if track.Type != "track" {
		t.Errorf("type: got %q, want %q", track.Type, "track")
	}

	// Should have created 3 hierarchy items: artist, album, track.
	if len(svc.hierarchyCalls) != 3 {
		t.Fatalf("expected 3 hierarchy calls, got %d", len(svc.hierarchyCalls))
	}
	if svc.hierarchyCalls[0].Type != "artist" {
		t.Errorf("call[0] type: got %q, want %q", svc.hierarchyCalls[0].Type, "artist")
	}
	if svc.hierarchyCalls[0].Title != "Pink Floyd" {
		t.Errorf("call[0] title: got %q, want %q", svc.hierarchyCalls[0].Title, "Pink Floyd")
	}
	if svc.hierarchyCalls[1].Type != "album" {
		t.Errorf("call[1] type: got %q, want %q", svc.hierarchyCalls[1].Type, "album")
	}
	if svc.hierarchyCalls[1].Title != "Dark Side of the Moon" {
		t.Errorf("call[1] title: got %q, want %q", svc.hierarchyCalls[1].Title, "Dark Side of the Moon")
	}
	if svc.hierarchyCalls[2].Type != "track" {
		t.Errorf("call[2] type: got %q, want %q", svc.hierarchyCalls[2].Type, "track")
	}
	if svc.hierarchyCalls[2].Title != "Time" {
		t.Errorf("call[2] title: got %q, want %q", svc.hierarchyCalls[2].Title, "Time")
	}
}

func TestProcessMusicHierarchy_FallbackToPath(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	// Create temp directory structure: Artist/Album/01 - Song.flac
	dir := t.TempDir()
	artistDir := filepath.Join(dir, "The Beatles")
	albumDir := filepath.Join(artistDir, "Abbey Road")
	if err := os.MkdirAll(albumDir, 0o755); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.Join(albumDir, "05 - Come Together.flac")
	if err := os.WriteFile(filePath, []byte("not real audio"), 0o644); err != nil {
		t.Fatal(err)
	}

	// readTagFrom will fail, forcing fallback to path parsing.
	orig := readTagFrom
	readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
		return nil, errors.New("not a valid audio file")
	}
	defer func() { readTagFrom = orig }()

	track, _, err := s.processMusicHierarchy(context.Background(), libID, filePath, []string{"/media/music"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if track.Type != "track" {
		t.Errorf("type: got %q, want %q", track.Type, "track")
	}

	if len(svc.hierarchyCalls) != 3 {
		t.Fatalf("expected 3 hierarchy calls, got %d", len(svc.hierarchyCalls))
	}
	if svc.hierarchyCalls[0].Title != "The Beatles" {
		t.Errorf("artist: got %q, want %q", svc.hierarchyCalls[0].Title, "The Beatles")
	}
	if svc.hierarchyCalls[1].Title != "Abbey Road" {
		t.Errorf("album: got %q, want %q", svc.hierarchyCalls[1].Title, "Abbey Road")
	}
	if svc.hierarchyCalls[2].Title != "Come Together" {
		t.Errorf("track: got %q, want %q", svc.hierarchyCalls[2].Title, "Come Together")
	}
}

func TestProcessMusicHierarchy_GenrePassedToTrack(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "song.mp3")
	if err := os.WriteFile(filePath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := readTagFrom
	readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
		return &stubTagMetadata{
			artist: "Radiohead",
			album:  "OK Computer",
			title:  "Paranoid Android",
			trackN: 2,
			genre:  "Alternative Rock",
		}, nil
	}
	defer func() { readTagFrom = orig }()

	_, _, err := s.processMusicHierarchy(context.Background(), libID, filePath, []string{"/media/music"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The track (3rd call) should have genre set.
	trackCall := svc.hierarchyCalls[2]
	if len(trackCall.Genres) != 1 || trackCall.Genres[0] != "Alternative Rock" {
		t.Errorf("genres: got %v, want [Alternative Rock]", trackCall.Genres)
	}
}

func TestProcessMusicHierarchy_YearOnAlbumAndTrack(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "song.flac")
	if err := os.WriteFile(filePath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := readTagFrom
	readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
		return &stubTagMetadata{
			artist: "Tool",
			album:  "Lateralus",
			title:  "Schism",
			trackN: 5,
			year:   2001,
		}, nil
	}
	defer func() { readTagFrom = orig }()

	_, _, err := s.processMusicHierarchy(context.Background(), libID, filePath, []string{"/media/music"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Album (2nd call) and track (3rd call) should have year set.
	albumCall := svc.hierarchyCalls[1]
	if albumCall.Year == nil || *albumCall.Year != 2001 {
		t.Errorf("album year: got %v, want 2001", albumCall.Year)
	}
	trackCall := svc.hierarchyCalls[2]
	if trackCall.Year == nil || *trackCall.Year != 2001 {
		t.Errorf("track year: got %v, want 2001", trackCall.Year)
	}
}

func TestProcessMusicHierarchy_SortTitleStripsArticle(t *testing.T) {
	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()

	dir := t.TempDir()
	filePath := filepath.Join(dir, "song.flac")
	if err := os.WriteFile(filePath, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := readTagFrom
	readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
		return &stubTagMetadata{
			artist: "The Beatles",
			album:  "Abbey Road",
			title:  "Come Together",
			trackN: 1,
		}, nil
	}
	defer func() { readTagFrom = orig }()

	_, _, err := s.processMusicHierarchy(context.Background(), libID, filePath, []string{"/media/music"}, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Artist sort title should strip "The ".
	artistCall := svc.hierarchyCalls[0]
	if artistCall.SortTitle != "beatles" {
		t.Errorf("artist sort_title: got %q, want %q", artistCall.SortTitle, "beatles")
	}
}

// TestProcessMusicHierarchy_FlatLayout_PostersDontCollide is the
// regression guard for "every album on an artist shows the same art".
// Two albums whose tracks share a directory (flat "/Music/Artist/*.flac"
// layouts are the common case) must end up with distinct poster files
// on disk AND distinct poster_path values in the DB. Before the fix,
// both albums wrote to "<dir>/poster.jpg" and the second clobbered the
// first.
func TestProcessMusicHierarchy_FlatLayout_PostersDontCollide(t *testing.T) {
	// makeJPEG produces a tiny valid JPEG the extractor can re-encode.
	makeJPEG := func(marker byte) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 2, 2))
		img.Pix[0] = marker
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
			t.Fatalf("encode jpeg: %v", err)
		}
		return buf.Bytes()
	}

	svc := newMockMediaService()
	s := newTestScanner(svc)
	libID := uuid.New()
	musicRoot := t.TempDir()
	artistDir := filepath.Join(musicRoot, "The Beatles")
	if err := os.MkdirAll(artistDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Two tracks, two different albums, SAME directory — the flat-layout
	// bug scenario.
	trackA := filepath.Join(artistDir, "abbey-road-track.flac")
	trackB := filepath.Join(artistDir, "let-it-be-track.flac")
	if err := os.WriteFile(trackA, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trackB, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := readTagFrom
	defer func() { readTagFrom = orig }()
	readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
		// Differentiate by whichever track the scanner is currently
		// reading — tag.ReadFrom is called on the opened file, and
		// file identity leaks via the os.File name. Easier: use the
		// file size stored in each file to pick which fixture to
		// return (both are "fake" here; distinguish by re-reading the
		// filename from the reader). In this test we serialise calls,
		// so a simple counter works.
		return nil, errors.New("unused")
	}

	// Run each track through separately with its own tag stub so we
	// get two distinct albums under one shared artistDir.
	runOne := func(trackPath string, album string, art []byte) *media.Item {
		readTagFrom = func(r io.ReadSeeker) (tag.Metadata, error) {
			return &stubTagMetadata{
				artist:  "The Beatles",
				album:   album,
				title:   "some track",
				trackN:  1,
				picture: &tag.Picture{MIMEType: "image/jpeg", Data: art},
			}, nil
		}
		track, _, err := s.processMusicHierarchy(context.Background(), libID, trackPath, []string{musicRoot}, nil)
		if err != nil {
			t.Fatalf("processMusicHierarchy %s: %v", trackPath, err)
		}
		// Find the album item (parent of the track).
		if track.ParentID == nil {
			t.Fatalf("track has no parent_id")
		}
		album_item, ok := svc.items[*track.ParentID]
		if !ok {
			t.Fatalf("album item %s missing from mock", *track.ParentID)
		}
		return album_item
	}

	albumA := runOne(trackA, "Abbey Road", makeJPEG(0xAA))
	albumB := runOne(trackB, "Let It Be", makeJPEG(0xBB))

	if albumA.ID == albumB.ID {
		t.Fatal("expected distinct album items")
	}
	if albumA.PosterPath == nil || albumB.PosterPath == nil {
		t.Fatalf("poster_path not set: A=%v B=%v", albumA.PosterPath, albumB.PosterPath)
	}
	if *albumA.PosterPath == *albumB.PosterPath {
		t.Fatalf("both albums share poster_path %q — collision regression", *albumA.PosterPath)
	}

	// Both posters must exist on disk at their ID-qualified filenames.
	for _, al := range []*media.Item{albumA, albumB} {
		want := filepath.Join(artistDir, al.ID.String()+"-poster.jpg")
		if _, err := os.Stat(want); err != nil {
			t.Errorf("album %q poster missing on disk at %s: %v", al.Title, want, err)
		}
	}
}
