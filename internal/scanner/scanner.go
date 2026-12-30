// Package scanner implements the recursive filesystem scanner and fsnotify watcher.
// It produces file metadata records and drives the TMDB metadata agent.
// ADR-011: file identity is SHA-256 hash. ADR-024: bounded concurrency.
package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/observability"
	"github.com/onscreen/onscreen/internal/rawpreview"
)

var tracer = otel.Tracer("onscreen/scanner")

// validExtensions is the set of container formats the scanner recognises.
var validExtensions = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true,
	".mov": true, ".wmv": true, ".ts": true, ".m2ts": true,
	// Lossy / common music + audiobooks (m4b is the standard
	// chaptered audiobook container)
	".mp3": true, ".m4a": true, ".m4b": true, ".aac": true, ".ogg": true, ".opus": true,
	// Lossless PCM (CD-quality + hi-res)
	".flac": true, ".wav": true, ".aif": true, ".aiff": true, ".alac": true,
	// Lossless compressed (non-FLAC)
	".wv": true, ".ape": true, ".tak": true,
	// DSD (direct stream digital — SACD rips, hi-res audiophile masters)
	".dsf": true, ".dff": true,
}

// imageExtensions is the set of image formats recognised for photo libraries.
var imageExtensions = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true,
	".webp": true, ".bmp": true, ".tiff": true, ".tif": true,
	".heic": true, ".avif": true,
	// Camera RAW (see internal/rawpreview): shown from the embedded
	// camera-rendered JPEG, paired with a same-named JPEG when present.
	".cr2": true, ".cr3": true, ".nef": true, ".arw": true, ".dng": true,
	".raf": true, ".orf": true, ".rw2": true, ".pef": true,
}

// bookExtensions: comic archives (CBZ + CBR) and reflowable EPUB.
// CBZ uses the stdlib archive/zip; CBR uses nwaples/rardecode/v2
// (pure-Go RAR reader, no cgo); EPUB is parsed for cover + spine
// count server-side and rendered client-side via epub.js.
// Kept separate from validExtensions so it can grow without polluting
// the movie/music detection paths.
var bookExtensions = map[string]bool{
	".cbz":  true,
	".cbr":  true,
	".epub": true,
}

// yearRE matches a 4-digit year preceded by a dot/space/hyphen, optionally
// wrapped in parens or square brackets. The `-` separator catches the
// "Altered Carbon-2018" variant — folder names that hyphen-attach the
// year with no surrounding whitespace, common output of one-off
// rippers/renamers and what Plex / Jellyfin both handle.
var yearRE = regexp.MustCompile(`[\.\s\-][\(\[]?(\d{4})[\)\]]?`)

// parenYearRE matches a 4-digit year explicitly wrapped in parens or square
// brackets (e.g. ".(2017)", " [2024]"). Tried first by cleanTitle so
// "Blade Runner 2049 (2017)" yields year=2017 — the parenthesised year
// is an unambiguous signal, while the bare 2049 is title text. Without
// this preference cleanTitle takes the first match (.2049) and strips
// "(2017)" along with everything after it, leaving title="Blade Runner"
// and year=2049 — the real bug operator hit on QA where TMDB then
// searched "Blade Runner" with year=2049 and returned no result.
var parenYearRE = regexp.MustCompile(`[\.\s\-][\(\[](\d{4})[\)\]]`)

// bracketPrefixRE matches a leading release-group prefix in square brackets
// like `[ToonsHub] My Hero Academia`, `[QWERTY] 8 Out Of 10 Cats`, or
// `[DKB] Sentai Daishikkaku`. The bracketed token is never part of the
// actual show title, but it gets pulled into the parsed title from the
// folder/filename and then poisons the TMDB search query (TMDB returns no
// match because it's looking for the literal `[ToonsHub] My Hero Academia`).
// Strip mirrors the existing pattern in `ListDuplicateTopLevelItems` /
// `MergeTopLevelDuplicates` SQL so the enrichment search and the dedup
// normalization agree on what counts as the canonical title.
var bracketPrefixRE = regexp.MustCompile(`(?i)^\s*\[[^\]]+\]\s*`)

// MetadataAgent is called for newly discovered files to fetch external metadata.
type MetadataAgent interface {
	Enrich(ctx context.Context, item *media.Item, file *media.File) error
}

// MediaService is the subset of media.Service used by the scanner.
type MediaService interface {
	FindOrCreateItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error)
	FindOrCreateHierarchyItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error)
	CreateOrUpdateFile(ctx context.Context, p media.CreateFileParams) (*media.File, bool, error)
	GetFileByPath(ctx context.Context, path string) (*media.File, error)
	GetItem(ctx context.Context, id uuid.UUID) (*media.Item, error)
	UpdateItemMetadata(ctx context.Context, p media.UpdateItemMetadataParams) (*media.Item, error)
	UpdateItemLyrics(ctx context.Context, id uuid.UUID, plain, synced *string) error
	FillTrackPosition(ctx context.Context, id uuid.UUID, index, disc *int) (bool, error)
	ListFoldedTrackItemIDs(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
	UpdateItemTitle(ctx context.Context, id uuid.UUID, title, sortTitle string) error
	UpdateItemDuration(ctx context.Context, id uuid.UUID, durationMS int64) error
	UpdateItemPosterPath(ctx context.Context, id uuid.UUID, posterPath string) error
	ClearItemArtPaths(ctx context.Context, id uuid.UUID, clearPoster, clearFanart bool) error
	MoveItemArt(ctx context.Context, id uuid.UUID, to media.ArtPaths) error
	PicturesReplaced(ctx context.Context, libraryID uuid.UUID, pictures []media.ReplacedPicture) (int64, error)
	ListTitlesInFolder(ctx context.Context, libraryID uuid.UUID, folder string) ([]media.FolderTitle, error)
	UpdateItemTakenAt(ctx context.Context, id uuid.UUID, takenAt time.Time) error
	StoredTrackDisc(ctx context.Context, id uuid.UUID) (*int, error)
	SetItemKind(ctx context.Context, id uuid.UUID, kind string) error
	SetEpisodeIndexEnd(ctx context.Context, id uuid.UUID, indexEnd *int) (bool, error)
	MarkFileActive(ctx context.Context, id uuid.UUID) error
	RecheckFile(ctx context.Context, id uuid.UUID) error
	SetFileSize(ctx context.Context, id uuid.UUID, size int64) error
	SetFileDynamicRange(ctx context.Context, id uuid.UUID, hdrType *string, dvProfile *int) error
	ClearFileStreams(ctx context.Context, f *media.File) error
	SetFileNaming(ctx context.Context, id uuid.UUID, edition *string, partIndex *int) error
	MarkMissing(ctx context.Context, id uuid.UUID) error
	MoveMissingFile(ctx context.Context, libraryID uuid.UUID, hash, path string) (file *media.File, from string, err error)
	LoadRemembered(ctx context.Context, libraryID uuid.UUID) error
	ListVersions(ctx context.Context, itemIDs []uuid.UUID) ([]media.FileRef, error)
	ListShowFiles(ctx context.Context, libraryID uuid.UUID) ([]media.ShowFiles, error)
	ListItemsWithSeveralFiles(ctx context.Context, libraryID uuid.UUID) ([]media.ItemFiles, error)
	ListAlbumSongs(ctx context.Context, albums []uuid.UUID) ([]media.AlbumTrack, error)
	ListAlbumsWithSongs(ctx context.Context, libraryID uuid.UUID, artist, title string, songs []media.AlbumSong) ([]media.KnownAlbum, error)
	ScannedSongs(ctx context.Context, songs []media.AlbumSong) ([]media.ScannedSong, error)
	RecallSong(ctx context.Context, song media.AlbumTrack) (bool, error)
	ListUnevenAlbums(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
	MoveTrack(ctx context.Context, id, albumID uuid.UUID) error
	RenumberTracks(ctx context.Context, albumID uuid.UUID, numbers []media.TrackNumber) error
	ListFilePathsBelow(ctx context.Context, itemID uuid.UUID) ([]string, error)
	TakePlace(ctx context.Context, olderID, newerID uuid.UUID) (bool, error)
	MoveListening(ctx context.Context, from, to uuid.UUID) error
	CorrectSong(ctx context.Context, song *media.Item, year *int, genres []string) (redated *media.Item, err error)
	SetTagValues(ctx context.Context, id uuid.UUID, v media.TagValues) error
	SetArtistMusicBrainzID(ctx context.Context, id, mbid uuid.UUID) (bool, error)
	ListChildren(ctx context.Context, parentID uuid.UUID) ([]media.Item, error)
	ListRetitledArtists(ctx context.Context, libraryID uuid.UUID) ([]media.RetitledArtist, error)
	ListAlbumsDatedLikeAnother(ctx context.Context, libraryID uuid.UUID) ([]media.AlbumPair, error)
	RemeasureAlbumsOf(ctx context.Context, paths []string) error
	LeaveEventCollections(ctx context.Context, itemID uuid.UUID, events []string) error
	DeleteFile(ctx context.Context, id uuid.UUID) error
	SoftDeleteItemIfEmpty(ctx context.Context, id uuid.UUID) error
	RestoreItemAncestry(ctx context.Context, id uuid.UUID) error
	GetFiles(ctx context.Context, itemID uuid.UUID) ([]media.File, error)
	ListFileScanSnapshots(ctx context.Context, libraryID uuid.UUID) ([]media.FileScanSnapshot, error)
	ListActiveFileRefs(ctx context.Context, libraryID uuid.UUID) ([]media.FileRef, error)
	PromoteExpiredMissing(ctx context.Context, libraryID uuid.UUID, gracePeriod time.Duration) (int, error)
	CleanupEmptyItems(ctx context.Context, libraryID uuid.UUID) error
	// CleanupEmptyItemsIn is CleanupEmptyItems limited to the given items
	// and their ancestors (a directory scan's touched items).
	CleanupEmptyItemsIn(ctx context.Context, libraryID uuid.UUID, itemIDs []uuid.UUID) error
	GetEnrichAttemptedAt(ctx context.Context, id uuid.UUID) (*time.Time, error)
	TouchEnrichAttempt(ctx context.Context, id uuid.UUID) error
	UpsertPhotoMetadata(ctx context.Context, p media.PhotoMetadataParams) error
	DedupeTopLevelItems(ctx context.Context, itemType string, libraryID *uuid.UUID) (media.DedupeResult, error)
	DedupeChildItems(ctx context.Context, itemType string, parentID *uuid.UUID) (media.DedupeResult, error)
	// DedupeTopLevelItemsIn and ScopeAncestors serve a directory scan's
	// scoped dedupe (dedupeScope).
	DedupeTopLevelItemsIn(ctx context.Context, itemType string, libraryID uuid.UUID, itemIDs []uuid.UUID) (media.DedupeResult, error)
	ScopeAncestors(ctx context.Context, libraryID uuid.UUID, itemType string, itemIDs []uuid.UUID) ([]uuid.UUID, error)
	MergeCollabArtists(ctx context.Context, libraryID *uuid.UUID) (media.DedupeResult, error)
	ListAudiobooksOfOneTitle(ctx context.Context, libraryID uuid.UUID) ([]media.ShelvedBook, error)
	MergeAudiobooks(ctx context.Context, pairs []media.DuplicatePair) (media.DedupeResult, error)
	MergeAudiobooksOfOneFolder(ctx context.Context, libraryID uuid.UUID) (media.DedupeResult, error)
	ListSpreadAudiobooks(ctx context.Context, libraryID uuid.UUID) ([]media.AudiobookFile, error)
	ListAudiobookNamesakes(ctx context.Context, libraryID uuid.UUID, titles []string) ([]media.ShelvedBook, error)
	RestoreAudiobook(ctx context.Context, id uuid.UUID, going []uuid.UUID) error
	ListRetitledBooks(ctx context.Context, libraryID uuid.UUID) ([]media.RetitledBook, error)
	PrunePhantomAudiobooks(ctx context.Context, libraryID uuid.UUID) (int, error)
	RepairMergedAudiobooks(ctx context.Context, libraryID uuid.UUID) (int, int64, error)
	// FindRecording says which DVR recording a file is, AddRecording files it
	// under an item of its own, and GiveRecordingsOwnItems splits up those that
	// share one.
	FindRecording(ctx context.Context, libraryID uuid.UUID, path string) (media.Recording, bool, error)
	AddRecording(ctx context.Context, r media.Recording, p media.CreateFileParams) (*media.File, bool, error)
	GiveRecordingsOwnItems(ctx context.Context, libraryID uuid.UUID) (int, error)
	PruneEmptyBookAuthors(ctx context.Context, libraryID uuid.UUID) (int, error)
	UpsertEventCollection(ctx context.Context, libraryID uuid.UUID, name string) (uuid.UUID, error)
	AddItemToCollection(ctx context.Context, collectionID, mediaItemID uuid.UUID) error
	ListItems(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32) ([]media.Item, error)
	FindTopLevelItem(ctx context.Context, libraryID uuid.UUID, itemType, title string) (*media.Item, error)
}

// ConcurrencyProvider lets the scanner read current concurrency limits from
// the hot-reloadable config (ADR-024).
type ConcurrencyProvider interface {
	ScanFileConcurrency() int
	ScanLibraryConcurrency() int
}

// Scanner performs recursive directory scans and maintains the media_files table.
// probeURLTTL bounds the signed source URL handed to ffprobe when probing media
// in object storage. ffprobe reads it immediately (capped further by its own 30s
// timeout); an hour is ample headroom for a slow first byte.
const probeURLTTL = time.Hour

// defaultMissingFileGrace is the grace a status=missing file gets before a full
// scan hard-deletes it, when WithMissingFileGrace wasn't called. Mirrors the
// MISSING_FILE_GRACE_PERIOD default (config.MissingFileGracePeriod).
const defaultMissingFileGrace = 30 * 24 * time.Hour

type Scanner struct {
	media   MediaService
	agent   MetadataAgent
	conc    ConcurrencyProvider
	logger  *slog.Logger
	store   mediastore.Store // optional; nil → mediastore.Local (read media from disk)
	metrics *observability.Metrics
	grace   func() time.Duration // optional; nil → defaultMissingFileGrace
	// podcasts names podcast items from their RSS feed (WithPodcastFeeds);
	// nil scans podcast libraries by folder and file name only.
	podcasts PodcastFeeds

	// unnumberedTracks holds the IDs of unchanged music files, and
	// audiobook chapter files, that couldn't be given a number (see
	// healUnchangedTrack / healUnchangedChapter), so later scans in this
	// process don't re-read them. A file that changes takes the slow path
	// instead, which reads its tags anyway. Keyed by media_files.id; values
	// are unused.
	unnumberedTracks sync.Map
	// fusedDiscChecked holds the IDs of unchanged music files whose fused
	// name healUnchangedTrackDisc has weighed this process, so a name that
	// gives no disc isn't listed against its folder every scan.
	fusedDiscChecked sync.Map

	// foldedTracks holds, per music library, the tracks that held more than
	// one active file when the library's running scan started (see
	// loadFoldedTracks). Keyed by library ID; values are *trackSet.
	foldedTracks sync.Map
	// foldChecked holds the IDs of unchanged music files already sent down
	// the slow path because their track held other files too, so a genuine
	// second copy (the same song as FLAC and as MP3) pays for that once per
	// process, not on every scan. Keyed by media_files.id; values are unused.
	foldChecked sync.Map
	// dynamicRangeChecked holds the IDs of unchanged files healDynamicRange
	// has tried this process, so one that can't be probed isn't retried on
	// every scan. Keyed by media_files.id; values are unused.
	dynamicRangeChecked sync.Map

	// credits stores featured-artist credits (WithArtistCredits); nil
	// stores none.
	credits ArtistCreditStore
	// creditsChecked holds the IDs of unchanged music files healTrackCredits
	// has looked at this process, so the credits-read lookup runs once per
	// file per process. Keyed by media_files.id; values are unused.
	creditsChecked sync.Map

	// photos resolves photo items by file and reads the photo options
	// (WithPhotoStore); nil keeps title-keyed photo items.
	photos PhotoStore
	// photoLocks serialise item resolution per RAW + JPEG pair key.
	photoLocks [photoLockStripes]sync.Mutex
	// pairingCache holds each photo library's pairing option, read at the
	// start of its scan. Keyed by library ID; values are bool.
	pairingCache sync.Map
	// photoChecked holds unchanged photo files photoNeedsRegroup has
	// checked this process, keyed by file ID and pairing setting.
	photoChecked sync.Map
	// refiled holds the IDs of files that were on the wrong item and have been
	// read again for that (isMisfiled), so that it is tried once in this process.
	refiled sync.Map
	// albumsRead holds, by ID, a sum of the files of the albums that a full scan has
	// looked at to see whether they are two (albumChanged).
	albumsRead sync.Map

	// artSeen holds sums of the pictures beside music and audiobooks that the last scan has seen
	// (isNewArt), by artFor: an album, an artist or a book, and a folder.
	artSeen sync.Map
	// titleArt has what the scans have seen of the pictures beside films, shows and others, by library
	// (showReplacedArt). Values are *seenArt.
	titleArt sync.Map
	// pictureLocks are for the pictures of albums and artists (lockPicture).
	pictureLocks [32]sync.Mutex

	// pagesCounted holds the IDs of the files that healPageCount has looked into.
	pagesCounted sync.Map

	// probeFile replaces ProbeFile; tests set it. nil uses ProbeFile.
	probeFile func(ctx context.Context, path string) (*ProbeResult, error)
}

// ffprobe is ProbeFile, or what a test has put in its place.
func (s *Scanner) ffprobe(ctx context.Context, path string) (*ProbeResult, error) {
	if s.probeFile != nil {
		return s.probeFile(ctx, path)
	}
	return ProbeFile(ctx, path)
}

// trackSet is a snapshot of track item IDs. Held by pointer so a scan can
// remove its own snapshot without removing a newer one.
type trackSet struct {
	ids map[uuid.UUID]struct{}
}

// New creates a Scanner.
func New(mediaSvc MediaService, agent MetadataAgent, conc ConcurrencyProvider,
	logger *slog.Logger) *Scanner {
	return &Scanner{
		media:  mediaSvc,
		agent:  agent,
		conc:   conc,
		logger: logger,
	}
}

// WithMetrics enables Prometheus instrumentation (files scanned per library).
// nil is a no-op.
func (s *Scanner) WithMetrics(m *observability.Metrics) *Scanner {
	s.metrics = m
	return s
}

// WithMediaStore sets the backend the scanner reads media through (discovery,
// stat, hash, and the ffprobe source). When unset, the scanner reads from the
// local filesystem exactly as before. Returns the Scanner for chaining.
func (s *Scanner) WithMediaStore(store mediastore.Store) *Scanner {
	s.store = store
	return s
}

// WithMissingFileGrace sets how long a file marked missing (ADR-011) is kept,
// hidden but able to self-heal if it comes back, before a full scan
// hard-deletes it. fn is read on every full scan, so a changed setting applies
// without a restart. Returns the Scanner for chaining.
func (s *Scanner) WithMissingFileGrace(fn func() time.Duration) *Scanner {
	s.grace = fn
	return s
}

// missingFileGrace returns the configured grace, defaulting to
// defaultMissingFileGrace.
func (s *Scanner) missingFileGrace() time.Duration {
	if s.grace == nil {
		return defaultMissingFileGrace
	}
	return s.grace()
}

// mediaStore returns the configured backend, defaulting to the local filesystem.
func (s *Scanner) mediaStore() mediastore.Store {
	if s.store == nil {
		return mediastore.Local{}
	}
	return s.store
}

// readEmbeddedArt reads embedded cover art from a media file through the store
// (so audiobook/music covers extract from object storage too).
func (s *Scanner) readEmbeddedArt(ctx context.Context, filePath string) ([]byte, error) {
	f, err := s.mediaStore().Open(ctx, filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m, err := readTagFrom(f)
	if err != nil {
		return nil, err
	}
	pic := m.Picture()
	if pic == nil {
		return nil, nil
	}
	return pic.Data, nil
}

// findArt locates folder/cover art among candidate filenames in dir, through the
// store. A local backend uses the fast os.ReadDir scan; a remote backend lists
// the dir's immediate children via store.Walk.
func (s *Scanner) findArt(ctx context.Context, dir string, candidates, roots []string) ([]byte, bool) {
	if mediastore.IsLocal(s.mediaStore()) {
		return findArtOnDisk(dir, candidates, roots)
	}
	return findArtViaStore(ctx, s.mediaStore(), dir, candidates)
}

// posterExists reports whether a poster file already exists in the store —
// the idempotent-rescan short-circuit (was os.Stat). A directory there is
// not a poster.
func (s *Scanner) posterExists(ctx context.Context, key string) bool {
	_, err := mediastore.StatFile(ctx, s.mediaStore(), key)
	return err == nil
}

// writePoster writes extracted art back through the store. Returns an error when
// the backend is read-only (no Putter), so the caller logs and skips rather than
// silently dropping the art.
func (s *Scanner) writePoster(ctx context.Context, key string, data []byte) error {
	pt, ok := s.mediaStore().(mediastore.Putter)
	if !ok {
		return fmt.Errorf("media store is read-only; cannot write %s", key)
	}
	return pt.Put(ctx, key, data)
}

// findArtViaStore lists dir's immediate children via the store and returns the
// bytes of the highest-priority candidate filename (case-insensitive), matching
// findArtOnDisk's semantics for a remote backend.
func findArtViaStore(ctx context.Context, store mediastore.Store, dir string, candidates []string) ([]byte, bool) {
	lister, ok := store.(mediastore.Lister)
	if !ok {
		return nil, false
	}
	priority := make(map[string]int, len(candidates))
	for i, c := range candidates {
		priority[strings.ToLower(c)] = i
	}
	dirSlash := strings.TrimRight(filepath.ToSlash(dir), "/")
	bestKey, bestPri := "", len(candidates)
	_ = lister.Walk(ctx, dir, func(o mediastore.ObjectInfo) error {
		if strings.TrimRight(filepath.ToSlash(filepath.Dir(o.Key)), "/") != dirSlash {
			return nil // immediate children only — art in a subdir isn't this dir's
		}
		if p, ok := priority[strings.ToLower(filepath.Base(o.Key))]; ok && p < bestPri {
			bestPri, bestKey = p, o.Key
		}
		return nil
	})
	if bestKey == "" {
		return nil, false
	}
	f, err := store.Open(ctx, bestKey)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := readCapped(f, maxSidecarArtBytes)
	if err != nil {
		if errors.Is(err, errSidecarTooLarge) {
			slog.Warn("scanner: skipping oversized folder art", "key", bestKey, "limit", maxSidecarArtBytes)
		}
		return nil, false
	}
	return data, true
}

// ScanResult summarises a completed scan pass.
type ScanResult struct {
	LibraryID uuid.UUID
	Found     int
	New       int
	Missing   int
	Duration  time.Duration
}

// ScanLibrary performs a full recursive scan of all scan_paths for a library.
// libraryType is the media type ("movie", "show", "music", "photo") and is
// used when creating placeholder media_item records for newly discovered files.
// It respects the configured file concurrency limit (ADR-024).
func (s *Scanner) ScanLibrary(ctx context.Context, libraryID uuid.UUID, libraryType string, paths []string) (*ScanResult, error) {
	return s.scan(ctx, libraryID, libraryType, paths, paths, true /* full library scan */)
}

// ScanDirectory walks a single directory under a library (typically triggered
// by fsnotify on a content drop or a *arr post-import webhook) but parses each
// file's hierarchy against the library's *configured* scan_paths, not the
// changed dir. Why both: parseAudiobookPath and parseMusicPath bucket files
// into <root>/<author>/<book>/<file> based on which ancestor matches a
// configured root. If we passed [dirPath] as both the walk root *and* the
// parsing roots (the prior behavior), a watcher event on
// `<lib>/<author>/<book>/` re-parsed each m4b as a "loose at root" file with
// no author folder above it — different shape from the manual scan, fresh
// audiobook rows, race against the existing tree. Splitting the two inputs
// keeps directory scans and full scans producing identical hierarchies.
func (s *Scanner) ScanDirectory(ctx context.Context, libraryID uuid.UUID, libraryType, dirPath string, libraryRoots []string) (*ScanResult, error) {
	return s.ScanDirectories(ctx, libraryID, libraryType, []string{dirPath}, libraryRoots)
}

// ScanDirectories is ScanDirectory over several directories of one library
// in a single pass, so a burst of watcher or arr triggers (a discography
// import lands one folder per album) pays for one cleanup and one dedupe
// instead of one each. A directory inside another one of the list is walked
// once, through its outermost ancestor.
func (s *Scanner) ScanDirectories(ctx context.Context, libraryID uuid.UUID, libraryType string, dirPaths, libraryRoots []string) (*ScanResult, error) {
	return s.scan(ctx, libraryID, libraryType, outermostDirs(dirPaths), libraryRoots, false /* directory scope only */)
}

// outermostDirs drops duplicates and every directory nested inside another
// one of dirs (on either separator: object-store keys use "/"), keeping the
// first-seen order of the rest. Walking a directory and its parent both
// would process the same files twice, concurrently.
func outermostDirs(dirs []string) []string {
	clean := func(d string) string { return strings.TrimRight(d, `/\`) }
	within := func(child, parent string) bool {
		return strings.HasPrefix(child, parent+"/") || strings.HasPrefix(child, parent+string(filepath.Separator))
	}
	out := make([]string, 0, len(dirs))
	for i, d := range dirs {
		cd := clean(d)
		keep := true
		for j, o := range dirs {
			co := clean(o)
			if i != j && (within(cd, co) || (cd == co && j < i)) {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, d)
		}
	}
	return out
}

// walkLibraryFiles enumerates the media files under walkPaths, applying the
// shared media-file / allowed-path filters. `paths` are the library's parsing
// roots, used for the allowed-path check. It is the single source of truth for
// "what files does this library contain on disk" — used both by the main scan
// and by the orphan-detection re-walk, so their counts are directly comparable.
func (s *Scanner) walkLibraryFiles(ctx context.Context, walkPaths, paths []string, libraryType string) ([]string, error) {
	var filePaths []string
	// The first walk of a scan sees what pictures lie beside music and audiobooks, too
	// (noticeArt, noticeBookArt).
	isArt := func(string) bool { return false }
	st := scanStateFrom(ctx)
	if st != nil && st.art == nil && (libraryType == "music" || libraryType == "audiobook") {
		st.art = map[artFolder]folderArt{}
		isArt = func(path string) bool { return isArtOf(albumArtFilenames, path) || isArtOf(artistArtFilenames, path) }
	}
	var titleArt *artWalk
	if st != nil {
		titleArt = st.titleArt // those of films, shows and others
	}
	// collect applies the shared media-file filters and records keepers. Used by
	// both walk modes so local and remote discovery yield the same set.
	collect := func(path string) {
		if !isMediaFile(path) {
			return
		}
		// Image files are only valid in photo libraries; skip them elsewhere
		// to avoid treating downloaded artwork (poster.jpg, fanart.jpg) as items.
		if isImageFile(path) && libraryType != "photo" {
			return
		}
		if !s.isAllowedPath(path, paths) {
			s.logger.WarnContext(ctx, "path outside library root, skipping", "path", path)
			return
		}
		filePaths = append(filePaths, path)
	}

	// Remote backends (object storage) have no walkable local tree, so enumerate
	// via the media store; local deployments keep the optimised WalkDir with
	// subtree pruning (SkipDir), which is both faster and the long-tested path.
	remote := !mediastore.IsLocal(s.mediaStore())
	for _, root := range walkPaths {
		if remote {
			lister, ok := s.mediaStore().(mediastore.Lister)
			if !ok {
				return nil, fmt.Errorf("scan walk %s: media store does not support listing", root)
			}
			if err := lister.Walk(ctx, root, func(o mediastore.ObjectInfo) error {
				// No directory entries from a flat listing, so prune trash /
				// .artwork dirs (see below) by inspecting the key's segments.
				if pathHasSkippedDir(o.Key, root) {
					return nil
				}
				if isArt(o.Key) {
					noteArt(st.art, o.Key, o.Size, o.ModTime)
				}
				if titleArt != nil && isTitleArt(filepath.Base(o.Key)) {
					titleArt.see(o.Key, o.Size, o.ModTime, paths)
				}
				collect(o.Key)
				return nil
			}); err != nil {
				return nil, fmt.Errorf("scan walk %s: %w", root, err)
			}
			continue
		}
		if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				s.logger.WarnContext(ctx, "scan walk error", "path", path, "err", err)
				return nil // continue
			}
			if d.IsDir() {
				// Skip OnScreen's own .artwork tree + every filesystem-trash
				// pattern (Samba recycle, Windows $RECYCLE.BIN, freedesktop
				// .Trash-*, Synology @eaDir, etc.). Scanning these creates
				// zombie media rows that the dedupe pass can't reconcile
				// against the live tree because the file_path differs.
				if shouldSkipDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if isArt(path) {
				if fi, serr := os.Stat(path); serr == nil && fi.Mode().IsRegular() {
					noteArt(st.art, path, fi.Size(), fi.ModTime())
				}
			}
			if titleArt != nil && isTitleArt(d.Name()) {
				fi, serr := d.Info()
				if d.Type()&fs.ModeSymlink != 0 {
					fi, serr = os.Stat(path)
				}
				if serr == nil && fi.Mode().IsRegular() {
					titleArt.see(path, fi.Size(), fi.ModTime(), paths)
				}
			}
			// Only regular files are media. A symbolic link is followed only
			// to a regular file: debrid / rclone libraries link out of the
			// library root, but a planted link to a directory, device or FIFO
			// is never media (and a FIFO's open would block the scan). A
			// dangling link is still collected, as before, so a mount that is
			// briefly offline doesn't read as a library of deleted files.
			if t := d.Type(); !t.IsRegular() {
				if t&fs.ModeSymlink == 0 {
					return nil // device, FIFO, socket
				}
				if fi, serr := os.Stat(path); serr == nil && !fi.Mode().IsRegular() {
					s.logger.WarnContext(ctx, "scan: skipping link to a non-regular file", "path", path)
					return nil
				}
			}
			collect(path)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("scan walk %s: %w", root, err)
		}
	}
	return filePaths, nil
}

func (s *Scanner) scan(ctx context.Context, libraryID uuid.UUID, libraryType string, walkPaths, parsingRoots []string, fullScan bool) (*ScanResult, error) {
	ctx, span := tracer.Start(ctx, "scanner.library", trace.WithAttributes(
		attribute.String("library.id", libraryID.String()),
		attribute.String("library.type", libraryType),
		attribute.Int("library.path_count", len(walkPaths)),
	))
	defer span.End()

	// One item cache per scan run: every episode of a show resolves the same
	// show and season, every track the same artist and album, and the cache
	// turns those repeat lookups into one primary-key read each (see
	// media.ScanCache). Scoped to this run, so nothing outlives the scan.
	itemCache := media.NewScanCache(media.DefaultScanCacheSize)
	// It also has what the library remembers of missing files, for a new file
	// that is another copy of one.
	itemCache.FileTitle = func(itemType, path string) (string, *int) { return fileTitle(itemType, path, parsingRoots) }
	itemCache.FileKey = func(itemType, path string) string { return fileKey(itemType, path, parsingRoots) }
	itemCache.FileGone = func(ctx context.Context, path string) bool { return s.fileGone(ctx, path, parsingRoots) }
	itemCache.OnRecall = func(ctx context.Context, item *media.Item) {
		s.logger.InfoContext(ctx, "a new file replaces one that is gone; it goes to the same item",
			"library_id", libraryID, "item_id", item.ID, "type", item.Type, "title", item.Title)
		s.replaceLostArt(ctx, item, parsingRoots)
	}
	ctx = media.WithScanCache(ctx, itemCache)
	// And one scanState: the file-row snapshot (loaded below, full scans
	// only) and the parent cache, so an unchanged file costs one query
	// instead of four or five (see scanState).
	state := &scanState{titleArt: s.walkArt(libraryID, libraryType)}
	ctx = withScanState(ctx, state)

	// All path-shape parsing inside the scan body uses parsingRoots. The
	// walkPaths are only used to enumerate the files to process.
	paths := parsingRoots

	start := time.Now()
	result := &ScanResult{LibraryID: libraryID}

	s.logger.InfoContext(ctx, "scan starting",
		"library_id", libraryID,
		"library_type", libraryType,
		"walk_paths", walkPaths,
		"parsing_roots", parsingRoots,
	)

	// Enumerate the files on disk. walkLibraryFiles is the single source of
	// truth for "what does this library contain"; the orphan-detection pass
	// below re-walks through it so the two counts are directly comparable.
	filePaths, err := s.walkLibraryFiles(ctx, walkPaths, paths, libraryType)
	if err != nil {
		return nil, err
	}

	s.logger.InfoContext(ctx, "scan walk complete", "library_id", libraryID, "files_found", len(filePaths))

	if len(filePaths) == 0 {
		result.Duration = time.Since(start)
		return result, nil
	}

	// Before the file pass: put back any books the old author-name dedupe
	// merged away and mark their authors' files for re-import, so this pass
	// files each under its own book. Full scans only — a directory scan
	// wouldn't reach every file it marks, and its cleanup would drop the
	// restored books again.
	if fullScan && libraryType == "audiobook" {
		if restored, reimport, err := s.media.RepairMergedAudiobooks(ctx, libraryID); err != nil {
			s.logger.WarnContext(ctx, "audiobook merge repair failed", "library_id", libraryID, "err", err)
		} else if restored > 0 {
			s.logger.InfoContext(ctx, "audiobook merge repair: restored books merged by the old dedupe",
				"library_id", libraryID, "books", restored, "files_to_reimport", reimport)
		}
	}

	// DVR: recordings that releases up to 3.2.1 filed under one item get one
	// each, and those a scan has moved are linked to the item they're on.
	// Before the file pass, so that it sees the items as they are then, and
	// TMDB isn't asked about a title that an item no longer has.
	if libraryType == "dvr" {
		if moved, err := s.media.GiveRecordingsOwnItems(ctx, libraryID); err != nil {
			s.logger.WarnContext(ctx, "give recordings their own items", "library_id", libraryID, "err", err)
		} else if moved > 0 {
			s.logger.InfoContext(ctx, "recordings that shared a library item have their own now",
				"library_id", libraryID, "recordings", moved)
		}
	}

	// Music: note the tracks holding several files before the file pass, so
	// their unchanged files are read again rather than skipped and a track
	// an older scanner folded from two discs is split (resolveUnchangedFile).
	// Full scans only: a directory scan (the watcher's, running alongside)
	// replaced the running full scan's snapshot with its own and removed
	// that when it finished, so the full scan's later files went without
	// one. A directory scan still reads a full scan's snapshot while one runs.
	if fullScan && libraryType == "music" {
		if folded := s.loadFoldedTracks(ctx, libraryID); folded != nil {
			defer s.foldedTracks.CompareAndDelete(libraryID, folded)
		}
	}

	// Photos: read the RAW + JPEG pairing option once for this scan.
	if libraryType == "photo" && s.photos != nil {
		if on, err := s.photos.RawJPEGPairing(ctx, libraryID); err == nil {
			s.pairingCache.Store(libraryID, on)
		} else {
			s.pairingCache.Delete(libraryID)
		}
	}

	// Every file row of the library in one narrow read, so the file pass
	// decides unchanged files without a lookup each. Full scans only: a
	// directory scan touches one folder, where reading the whole library's
	// rows would cost more than the handful of lookups it saves. Read-only
	// from here until the file pass ends, so the goroutines share it freely.
	if fullScan {
		state.files = s.loadFileSnapshots(ctx, libraryID)
		state.misfiled = s.findMisfiled(ctx, libraryID, libraryType, parsingRoots)
		itemCache.Misfiled = state.hasMisfiled
	}
	// Now, as the file pass brings back some of what is remembered, and gives the
	// files the names they have now.
	if err := s.media.LoadRemembered(ctx, libraryID); err != nil {
		s.logger.WarnContext(ctx, "list the items of missing files failed; trying again with the first new file",
			"library_id", libraryID, "err", err)
	}
	if libraryType == "music" {
		state.filesGone = !fullScan || state.lacks(filePaths)
	}
	if fullScan && libraryType == "music" {
		s.takeAlbumsApart(ctx, libraryID, state, parsingRoots)
	}
	if libraryType == "audiobook" {
		if fullScan {
			s.takeBooksApart(ctx, libraryID, state, parsingRoots)
		}
		s.loadRetitledBooks(ctx, libraryID, state, parsingRoots)
	}

	// Process files concurrently using a semaphore (ADR-024).
	// We use sync.WaitGroup instead of errgroup so that one file's error
	// cannot cancel the context for all other files.
	fileConcurrency := s.conc.ScanFileConcurrency()
	if fileConcurrency <= 0 {
		fileConcurrency = 4
	}

	type enrichWork struct {
		item *media.Item
		file *media.File
	}

	var (
		wg          sync.WaitGroup
		sem         = make(chan struct{}, fileConcurrency)
		found       atomic.Int64
		newCount    atomic.Int64
		enrichMu    sync.Mutex
		enrichQueue []enrichWork
	)

	for _, path := range filePaths {
		path := path
		wg.Add(1)
		sem <- struct{}{} // acquire slot
		go func() {
			defer wg.Done()
			defer func() { <-sem }() // release slot
			defer func() {
				if r := recover(); r != nil {
					s.logger.ErrorContext(ctx, "scan goroutine panic",
						"path", path, "panic", r)
				}
			}()

			if ctx.Err() != nil {
				s.logger.WarnContext(ctx, "scan context cancelled, stopping")
				return
			}

			item, file, isNew, err := s.processFile(ctx, libraryID, libraryType, path, paths)
			if item != nil {
				state.touch(item.ID)
			}
			if file != nil {
				state.touch(file.MediaItemID)
			}
			if err != nil {
				s.logger.WarnContext(ctx, "file scan error", "path", path, "err", err)
				return
			}
			found.Add(1)
			if isNew {
				newCount.Add(1)
			}
			if item != nil && file != nil {
				if s.agent != nil && s.shouldEnrich(ctx, item, isNew) {
					enrichMu.Lock()
					enrichQueue = append(enrichQueue, enrichWork{item, file})
					enrichMu.Unlock()
				}
			}
		}()
	}

	// Wait for all file I/O and DB work to finish before starting enrichment.
	// This decouples the fast scan phase (hash + probe + DB) from the slow
	// network phase (TMDB search + artwork download) so the scan "completes"
	// promptly even when metadata fetching is slow.
	wg.Wait()
	// The snapshot only describes the library as the file pass found it;
	// drop it so a long enrichment phase doesn't hold a row per file. (Every
	// reader was a file goroutine, and wg.Wait has seen them all finish.)
	state.files = nil
	s.renumberSongs(ctx, state)
	s.keepRenamedBooks(ctx, state, parsingRoots)
	s.showReplacedArt(ctx, libraryID, state)
	if len(state.apart) > 0 {
		if err := s.media.RemeasureAlbumsOf(ctx, state.apart); err != nil {
			s.logger.WarnContext(ctx, "have albums measured again failed", "library_id", libraryID, "err", err)
		}
	}

	// Post-scan stale-file detection: any file the DB thinks is active but
	// wasn't encountered on disk gets marked missing so the frontend stops
	// serving broken stream URLs. It is only deleted when a later scan, after
	// the grace period, doesn't find it either (ADR-011).
	//
	// Two safeguards layered:
	//
	//  1. Only run orphan detection on a *full* library scan.
	//     ScanDirectory walks one folder for an fsnotify event; the
	//     unwalked rest of the library is invisible to that pass and
	//     would always be flagged as orphaned. (Real bug from QA: a
	//     2-file library with one EPUB + one CBZ — opening the EPUB
	//     triggered a directory scan of that EPUB's folder, the CBZ
	//     in a different folder got marked orphan and soft-deleted.)
	//
	//  2. Within a full scan, require the walk to find at least 50%
	//     of known active files. Prevents mass-marking files missing
	//     when the media volume is briefly unmounted (e.g. during
	//     container restarts).
	//
	// The DB side is one narrow read (id, item, path) that serves both the
	// size check and the sweep. It used to be two full-row reads of every
	// active file (39 columns, three of them JSONB) — the first only for
	// len(), and even on directory scans, which never use it. A read error
	// now skips the sweep: before, it read as "no active files", which
	// bypassed safeguard 2 if the sweep's own re-read then succeeded.
	var (
		activeFiles []media.FileRef
		activeErr   error
	)
	if fullScan {
		activeFiles, activeErr = s.media.ListActiveFileRefs(ctx, libraryID)
	}
	walked := filePaths
	// A full scan whose walk came back with far fewer files than the DB knows
	// about suggests a transient empty/partial mount view (e.g. the media bind
	// mount during a container restart). Before deciding, pause briefly and
	// re-walk once: a transient clears and orphan detection runs against an
	// accurate list; a genuinely unmounted volume stays empty and we still
	// skip — so a mount blip can never turn into a false mass-delete. (Earlier
	// "observed mount blips" here were actually scoped watcher scans hitting
	// the warn branch below — see the fullScan gating in the switch.)
	if fullScan && activeErr == nil && len(activeFiles) > 0 && len(walked) < len(activeFiles)/2 {
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
		if rewalked, rerr := s.walkLibraryFiles(ctx, walkPaths, paths, libraryType); rerr == nil && len(rewalked) > len(walked) {
			s.logger.InfoContext(ctx, "orphan walk came back short; re-walked before orphan check",
				"library_id", libraryID, "first_walk", len(walked), "rewalk", len(rewalked), "db_active", len(activeFiles))
			walked = rewalked
		}
	}
	switch {
	case fullScan && activeErr != nil:
		s.logger.WarnContext(ctx, "skipping orphan detection — active files could not be listed",
			"library_id", libraryID, "err", activeErr)
	case fullScan && (len(activeFiles) == 0 || len(walked) >= len(activeFiles)/2):
		s.markOrphanedFiles(ctx, walked, activeFiles, paths)
		// The file pass has brought back every missing file that is there again
		// (see restoreItem). So this scan is the second one, at least, that
		// didn't find what is still missing, and past the grace period those files
		// are deleted. Only this library's: for the others nothing has looked.
		if _, err := s.media.PromoteExpiredMissing(ctx, libraryID, s.missingFileGrace()); err != nil {
			s.logger.WarnContext(ctx, "purge expired missing files failed", "library_id", libraryID, "err", err)
		}
	case fullScan:
		s.logger.WarnContext(ctx, "skipping orphan detection — walk found far fewer files than expected (possible mount issue)",
			"library_id", libraryID, "walked", len(walked), "db_active", len(activeFiles))
	default:
		// Scoped (watcher-triggered) directory scans skip orphan detection
		// by design — safeguard 1 above. Don't log the mount-issue warning
		// here: it compares one folder's file count against the whole
		// library and reads as a false alarm. (A sonarr import burst once
		// produced 38 of these in two minutes and sent us hunting for a
		// phantom mount problem; the "walked 4 of 48435" sightings were the
		// same thing — a 4-file folder event in the 48k-track Music library.)
		s.logger.DebugContext(ctx, "scoped scan — orphan detection skipped",
			"library_id", libraryID, "walked", len(walked))
		s.markReplacedFiles(ctx, walked, state.scopeIDs(), paths)
	}

	// A directory scan cleans up only what it touched (each processed file's
	// owner before and after, and their ancestors): the library-wide pass
	// anti-joins every file of the library, and a burst of watcher or arr
	// scans ran it once per folder. Anything left empty elsewhere is the next
	// full scan's.
	var cleanupErr error
	if fullScan {
		cleanupErr = s.media.CleanupEmptyItems(ctx, libraryID)
	} else {
		cleanupErr = s.media.CleanupEmptyItemsIn(ctx, libraryID, state.scopeIDs())
	}
	if cleanupErr != nil {
		s.logger.WarnContext(ctx, "cleanup empty items failed", "library_id", libraryID, "err", cleanupErr)
	}

	if s.agent != nil && len(enrichQueue) > 0 {
		ctx := withFolderMemo(ctx) // the scan adds no more files
		enrichConc := fileConcurrency
		if enrichConc > 4 {
			enrichConc = 4
		}
		enrichSem := make(chan struct{}, enrichConc)
		var enrichWg sync.WaitGroup
		for _, work := range enrichQueue {
			work := work
			enrichWg.Add(1)
			enrichSem <- struct{}{}
			go func() {
				defer enrichWg.Done()
				defer func() { <-enrichSem }()
				if err := s.agent.Enrich(ctx, work.item, work.file); err != nil {
					s.logger.WarnContext(ctx, "metadata enrich failed",
						"item_id", work.item.ID, "err", err)
				}
				if err := s.media.TouchEnrichAttempt(ctx, work.item.ID); err != nil {
					s.logger.WarnContext(ctx, "touch enrich attempt failed",
						"item_id", work.item.ID, "err", err)
				}
			}()
		}
		enrichWg.Wait()
	}

	// Same scoping for dedupe: a directory scan merges the duplicates its own
	// files belong to (so an arr import still collapses promptly) without
	// regrouping the whole library.
	if fullScan {
		if libraryType == "audiobook" {
			s.joinRetitledBooks(ctx, libraryID, state, parsingRoots)
		}
		s.dedupeLibrary(ctx, libraryID, libraryType)
		if libraryType == "music" {
			s.giveOwnMetadata(ctx, libraryID, parsingRoots)
		}
	} else {
		s.dedupeScope(ctx, libraryID, libraryType, state.scopeIDs())
	}

	result.Found = int(found.Load())
	result.New = int(newCount.Load())
	result.Duration = time.Since(start)
	span.SetAttributes(
		attribute.Int("scan.files_found", result.Found),
		attribute.Int("scan.files_new", result.New),
	)
	cacheStats := itemCache.Stats()
	s.logger.InfoContext(ctx, "scan completed",
		"library_id", libraryID,
		"found", result.Found,
		"new", result.New,
		"duration_ms", result.Duration.Milliseconds(),
		"item_cache_hits", cacheStats.Hits,
		"item_cache_misses", cacheStats.Misses,
	)
	if s.metrics != nil && result.Found > 0 {
		s.metrics.ScannerFilesTotal.WithLabelValues(libraryID.String()).Add(float64(result.Found))
	}
	return result, nil
}

// dedupeLibrary collapses duplicates for the scanned library. For show and
// movie libraries it merges top-level items. For music it merges artists,
// then walks each artist and merges duplicate albums within it (music tags
// are often inconsistent across a single release's tracks, producing variant
// album rows with names like "Abbey Road" vs "Abbey Road (Remastered)").
// Photos are flat so there's nothing to dedupe. Errors are logged and
// swallowed so a dedupe failure never fails the scan.
func (s *Scanner) dedupeLibrary(ctx context.Context, libraryID uuid.UUID, libraryType string) {
	s.dedupe(ctx, libraryID, libraryType, nil)
}

// dedupeScope is dedupeLibrary limited to the items a directory scan
// touched and their ancestors: the duplicate groups of the shows, movies,
// artists or authors among them, and the albums or books under those
// artists or authors. Nothing touched, nothing to do.
func (s *Scanner) dedupeScope(ctx context.Context, libraryID uuid.UUID, libraryType string, scope []uuid.UUID) {
	if len(scope) == 0 {
		return
	}
	s.dedupe(ctx, libraryID, libraryType, scope)
}

// dedupeTopLevel merges duplicate top-level items: the whole library with a
// nil scope, else only the groups the scope reaches.
func (s *Scanner) dedupeTopLevel(ctx context.Context, itemType string, libraryID uuid.UUID, scope []uuid.UUID) (media.DedupeResult, error) {
	if scope == nil {
		return s.media.DedupeTopLevelItems(ctx, itemType, &libraryID)
	}
	return s.media.DedupeTopLevelItemsIn(ctx, itemType, libraryID, scope)
}

// forEachParent calls fn with each live item of parentType in the library
// (paged) or, with a scope, each one among the scope's ancestors — read
// after the top-level merges, so a child that moved to a survivor is found
// under it.
func (s *Scanner) forEachParent(ctx context.Context, libraryID uuid.UUID, parentType string, scope []uuid.UUID, fn func(id uuid.UUID)) error {
	if scope != nil {
		ids, err := s.media.ScopeAncestors(ctx, libraryID, parentType, scope)
		if err != nil {
			return err
		}
		for _, id := range ids {
			fn(id)
		}
		return nil
	}
	const pageSize int32 = 500
	for offset := int32(0); ; offset += pageSize {
		parents, err := s.media.ListItems(ctx, libraryID, parentType, pageSize, offset)
		if err != nil {
			return err
		}
		for i := range parents {
			fn(parents[i].ID)
		}
		if int32(len(parents)) < pageSize {
			return nil
		}
	}
}

// dedupe is dedupeLibrary (scope nil) or dedupeScope.
func (s *Scanner) dedupe(ctx context.Context, libraryID uuid.UUID, libraryType string, scope []uuid.UUID) {
	switch libraryType {
	case "show", "movie", "anime", "cartoons":
		// Anime and cartoons libraries dedupe through the show path —
		// same hierarchy (show → season → episode), same merge behaviour.
		// Their top-level items are stored as type "show", so canonicalize
		// to that; movie/show pass straight through.
		canonicalType := libraryType
		if libraryType == "anime" || libraryType == "cartoons" {
			canonicalType = "show"
		}
		dedup, err := s.dedupeTopLevel(ctx, canonicalType, libraryID, scope)
		if err != nil {
			s.logger.WarnContext(ctx, "post-scan dedupe failed", "library_id", libraryID, "err", err)
			return
		}
		if dedup.MergedItems > 0 || dedup.ReparentedRows > 0 {
			s.logger.InfoContext(ctx, "post-scan dedupe merged duplicates",
				"library_id", libraryID,
				"merged_items", dedup.MergedItems,
				"merged_seasons", dedup.MergedSeasons,
				"merged_episodes", dedup.MergedEpisodes,
				"reparented_rows", dedup.ReparentedRows,
			)
		}
	case "music":
		s.dedupeMusicLibrary(ctx, libraryID, scope)
	case "audiobook":
		s.dedupeAudiobookLibrary(ctx, libraryID, scope)
	}
}

// dedupeAudiobookLibrary collapses duplicate book_author rows at the top
// level, then walks each surviving author and merges duplicate
// audiobooks (and book_series) under it. Mirrors dedupeMusicLibrary's
// shape — both libraries share the artist/album-style hierarchy where
// children scan-order can produce variant rows. Common dupes the dedup
// pass collapses:
//
//   - Two book_author rows from inconsistent AlbumArtist tags across
//     files of the same book (the multi-file-book case the
//     processAudiobook tag-author carve-out now prevents at scan time;
//     this dedup pass cleans up rows that pre-date the fix).
//   - Two audiobook rows under the same author from
//     "Foo & Bar" vs "Foo and Bar" tag-title variants.
//   - book_series rows with normalized-equivalent names ("Mistborn"
//     vs "Mistborn Saga") under the same author.
//
// With a scope (a directory scan) the author merge and the per-author walk
// cover only the authors the scan touched; the library-wide single-query
// passes below (cross-parent merge by title, phantom and empty-author prunes)
// run either way.
func (s *Scanner) dedupeAudiobookLibrary(ctx context.Context, libraryID uuid.UUID, scope []uuid.UUID) {
	// Top-level: book_author rows.
	authorDedup, err := s.dedupeTopLevel(ctx, "book_author", libraryID, scope)
	if err != nil {
		s.logger.WarnContext(ctx, "book_author dedupe failed", "library_id", libraryID, "err", err)
	} else if authorDedup.MergedItems > 0 || authorDedup.ReparentedRows > 0 {
		s.logger.InfoContext(ctx, "book_author dedupe merged duplicates",
			"library_id", libraryID,
			"merged_items", authorDedup.MergedItems,
			"reparented_rows", authorDedup.ReparentedRows,
		)
	}

	// Per-author children: audiobook rows directly under the author
	// (single-file or no-series layouts) plus any book_series rows.
	// forEachParent walks surviving authors in pages so a library with
	// thousands of authors doesn't run out of memory.
	var totalBookMerged, totalSeriesMerged, totalReparented int
	if err := s.forEachParent(ctx, libraryID, "book_author", scope, func(authorID uuid.UUID) {
		bookDedup, berr := s.media.DedupeChildItems(ctx, "audiobook", &authorID)
		if berr != nil {
			s.logger.WarnContext(ctx, "audiobook dedupe failed",
				"author_id", authorID, "err", berr)
		} else {
			totalBookMerged += bookDedup.MergedItems
			totalReparented += bookDedup.ReparentedRows
		}
		seriesDedup, serr := s.media.DedupeChildItems(ctx, "book_series", &authorID)
		if serr != nil {
			s.logger.WarnContext(ctx, "book_series dedupe failed",
				"author_id", authorID, "err", serr)
		} else {
			totalSeriesMerged += seriesDedup.MergedItems
			totalReparented += seriesDedup.ReparentedRows
		}
	}); err != nil {
		s.logger.WarnContext(ctx, "list book_authors for child dedupe failed",
			"library_id", libraryID, "err", err)
	}
	if totalBookMerged > 0 || totalSeriesMerged > 0 || totalReparented > 0 {
		s.logger.InfoContext(ctx, "audiobook child dedupe merged duplicates",
			"library_id", libraryID,
			"merged_books", totalBookMerged,
			"merged_series", totalSeriesMerged,
			"reparented_rows", totalReparented,
		)
	}

	// Cross-parent audiobook merge: collapses dupes that the same-parent
	// pass can't see: the books of an author with two folders and, on a full
	// scan, those whose chapters lie in one folder. The loser's chapters
	// reparent into the survivor before the loser is soft-deleted.
	crossDedup, err := s.mergeAudiobooks(ctx, libraryID)
	if err == nil && scope == nil {
		var inOneFolder media.DedupeResult
		inOneFolder, err = s.media.MergeAudiobooksOfOneFolder(ctx, libraryID)
		crossDedup.MergedItems += inOneFolder.MergedItems
		crossDedup.ReparentedRows += inOneFolder.ReparentedRows
	}
	if err != nil {
		s.logger.WarnContext(ctx, "cross-parent audiobook merge failed", "library_id", libraryID, "err", err)
	} else if crossDedup.MergedItems > 0 || crossDedup.ReparentedRows > 0 {
		s.logger.InfoContext(ctx, "cross-parent audiobook merge collapsed duplicates",
			"library_id", libraryID,
			"merged_items", crossDedup.MergedItems,
			"reparented_rows", crossDedup.ReparentedRows,
		)
	}

	// Prune phantom audiobook rows (no files, no chapters). These
	// render as "No playable file found" tiles and are byproducts of
	// misaligned scan passes.
	phantoms, err := s.media.PrunePhantomAudiobooks(ctx, libraryID)
	if err != nil {
		s.logger.WarnContext(ctx, "phantom audiobook prune failed", "library_id", libraryID, "err", err)
	} else if phantoms > 0 {
		s.logger.InfoContext(ctx, "phantom audiobooks pruned", "library_id", libraryID, "count", phantoms)
	}

	// Empty-author cleanup: book_author rows whose audiobooks all
	// reparented away during the cross-parent merge are now orphans.
	// Run last so the previous passes have a chance to drain them.
	emptyAuthors, err := s.media.PruneEmptyBookAuthors(ctx, libraryID)
	if err != nil {
		s.logger.WarnContext(ctx, "empty book_author prune failed", "library_id", libraryID, "err", err)
	} else if emptyAuthors > 0 {
		s.logger.InfoContext(ctx, "empty book_authors pruned", "library_id", libraryID, "count", emptyAuthors)
	}
}

// dedupeMusicLibrary merges duplicate artists at the top level, then merges
// duplicate albums under each surviving artist. Collab merge runs first so
// scan-order doesn't matter: "Elton John & Bonnie Raitt" scanned before
// "Elton John" still collapses into the canonical artist once both exist.
// Album dedupe runs last so album rows that reparent during artist merges
// are seen under the correct artist before their own dedupe pass.
//
// With a scope (a directory scan) the artist merge and the album walk cover
// only the artists the scan touched — one album query per touched artist
// instead of one per artist in the library. The collab merge stays
// library-wide (one hash-joined query): a new "Elton John" row must still
// absorb an existing "Elton John & Bonnie Raitt".
func (s *Scanner) dedupeMusicLibrary(ctx context.Context, libraryID uuid.UUID, scope []uuid.UUID) {
	collabDedup, err := s.media.MergeCollabArtists(ctx, &libraryID)
	if err != nil {
		s.logger.WarnContext(ctx, "collab artist merge failed", "library_id", libraryID, "err", err)
	} else if collabDedup.MergedItems > 0 || collabDedup.ReparentedRows > 0 {
		s.logger.InfoContext(ctx, "collab artist merge collapsed rows",
			"library_id", libraryID,
			"merged_items", collabDedup.MergedItems,
			"reparented_rows", collabDedup.ReparentedRows,
		)
	}

	artistDedup, err := s.dedupeTopLevel(ctx, "artist", libraryID, scope)
	if err != nil {
		s.logger.WarnContext(ctx, "artist dedupe failed", "library_id", libraryID, "err", err)
	} else if artistDedup.MergedItems > 0 || artistDedup.ReparentedRows > 0 {
		s.logger.InfoContext(ctx, "artist dedupe merged duplicates",
			"library_id", libraryID,
			"merged_items", artistDedup.MergedItems,
			"reparented_rows", artistDedup.ReparentedRows,
		)
	}

	var totalAlbumMerged, totalAlbumReparented int
	if err := s.forEachParent(ctx, libraryID, "artist", scope, func(artistID uuid.UUID) {
		albumDedup, err := s.media.DedupeChildItems(ctx, "album", &artistID)
		if err != nil {
			s.logger.WarnContext(ctx, "album dedupe failed",
				"artist_id", artistID, "err", err)
			return
		}
		totalAlbumMerged += albumDedup.MergedItems
		totalAlbumReparented += albumDedup.ReparentedRows
	}); err != nil {
		s.logger.WarnContext(ctx, "list artists for album dedupe failed",
			"library_id", libraryID, "err", err)
	}
	if totalAlbumMerged > 0 || totalAlbumReparented > 0 {
		s.logger.InfoContext(ctx, "album dedupe merged duplicates",
			"library_id", libraryID,
			"merged_items", totalAlbumMerged,
			"reparented_rows", totalAlbumReparented,
		)
	}
}

// processFile probes a single file and upserts its media_files record.
// Returns the item, file, whether the file is newly discovered, and any error.
// Enrichment is NOT run here — callers collect the returned item+file and
// run enrichment after all file I/O is done (see ScanLibrary).
func (s *Scanner) processFile(ctx context.Context, libraryID uuid.UUID, libraryType string, path string, roots []string) (*media.Item, *media.File, bool, error) {
	// Only a regular file is media: a directory (a link to one the walk
	// collected) is refused like a device or FIFO, before any read.
	info, err := mediastore.StatFile(ctx, s.mediaStore(), path)
	if err != nil {
		return nil, nil, false, fmt.Errorf("stat %s: %w", path, err)
	}

	// Look up the existing file row once. Used two ways below: (1) the
	// mtime+size fast skip (avoids hash + ffprobe entirely for unchanged
	// files), (2) the hash-based fast path further down — and both of
	// those hand the row to resolveUnchangedFile, whose orphan-heal gate
	// is the one reason an unchanged file still takes the slow path.
	// Lifting it here means at most one DB lookup per processed file
	// instead of two on every slow-path call — and none during a full scan,
	// which read every row of the library up front (existingFile).
	existing, fromSnapshot, existingErr := s.existingFile(ctx, path)
	haveExisting := existingErr == nil

	// A file that had gone missing is back, and its item with it: right away,
	// as whatever looks for an item by name below would make a new one. If
	// something else has the item's place by now, the file is filed there like
	// a new one (displaced).
	wasMissing, displaced := haveExisting && existing.Status != "active", false
	if wasMissing {
		if displaced, err = s.restoreItem(ctx, path, existing); err != nil {
			return nil, nil, false, err
		}
	}

	// A new file in a DVR library is a recording, unless somebody has put it
	// there. One that is still running is left to the DVR worker, which adds it
	// when it has finished, and asks for a scan then. Until then it can't be
	// played, and in a watched library this scan runs seconds after the
	// recording has started.
	var (
		recording media.Recording
		recorded  bool // and not in the library yet
	)
	if libraryType == "dvr" && (!haveExisting || displaced) {
		if recording, recorded, err = s.media.FindRecording(ctx, libraryID, path); err != nil {
			return nil, nil, false, err
		}
		if recorded && recording.Running() {
			return nil, nil, false, nil
		}
	}

	// (Sticky-tombstone gate removed when "delete = hard delete"
	// landed. status='deleted' rows can't exist anymore — a deletion
	// is a real DELETE, so a known path always reflects an active or
	// missing-but-soon-to-recover row. The previous gate guarded
	// against admin-deleted files reappearing on rescan; that path
	// no longer exists since we don't keep tombstones to consult.)

	// Fast skip: if the file on disk is unchanged since the last scan
	// (size matches AND mtime predates ScannedAt), skip hash + ffprobe
	// + DB upsert entirely. Cheap stat-only check; saves nearly all of
	// the per-file scan cost on write-once libraries (music, audiobook,
	// home video) where periodic re-scans would otherwise re-hash
	// gigabytes of unchanged audio every cycle. Applies to ALL library
	// types — the per-type carve-outs in the hash fast path below exist
	// because that path skips ffprobe-derived fields without re-running
	// per-type processors; here we skip everything because nothing has
	// changed at all, so no processor needs to re-run.
	//
	// Mtime is compared against the previous ScannedAt. Both UPSERT
	// (CreateMediaFile / UpdateMediaFileTechnicalMetadata) and
	// MarkMediaFileActive set scanned_at = NOW(), so the timestamp
	// always reflects the most recent successful processing of this row,
	// except where that may have caught the file half-way through a copy:
	// confirmLater clears it then, so that the next scan doesn't stop here.
	//
	// healing records that this skip stood down for an orphan episode
	// whose filename now parses. Such a file is byte-identical to last
	// scan, so its content hash still matches the stored one and the
	// hash fast path below would otherwise run the same gate a second
	// time — a duplicate Info line, a second GetItem and a redundant
	// MarkFileActive per healed file — before falling through again.
	//
	// A linked file or a recording without probe data is the exception
	// (see awaitsProbe): it is probed again rather than skipped. So is a
	// link made or re-pointed since the row was last processed: the
	// target's mtime and size say nothing about which file the link now
	// leads to, and a scanned file replaced by a link to an older file of
	// the same size would otherwise keep the old file's probe data for good.
	healing := false
	if haveExisting && !displaced &&
		existing.FileHash != nil &&
		existing.FileSize == info.Size &&
		info.ModTime.Before(existing.ScannedAt) &&
		!s.awaitsProbe(ctx, libraryType, path, existing, fromSnapshot) &&
		!mediastore.LinkChangedSince(s.mediaStore(), path, existing.ScannedAt) {
		if wasMissing {
			if err := s.media.MarkFileActive(ctx, existing.ID); err != nil {
				s.logger.WarnContext(ctx, "mark file active failed", "path", path, "err", err)
			}
		}
		// Even though the file is unchanged, the parent item may still
		// need enrichment — e.g. the show was scanned before a TMDB key
		// was configured, or a prior attempt missed and the cooldown has
		// since elapsed. Without this check, a rescan of a static
		// library was a no-op for enrichment, which is exactly the QA
		// experience this session: posters never filled in even after
		// the operator added the API key, because every file looked
		// "unchanged" and the bail-out short-circuited before
		// shouldEnrich could run. Mirrors the hash-match path below.
		//
		// Same shape of bug, one layer down: the item may be an orphan
		// episode whose filename only parses since a parser fix. That is
		// the single case where "unchanged on disk" must not mean
		// "nothing to do" — resolveUnchangedFile falls through to the
		// slow path for it instead of skipping.
		if item, file, skip := s.resolveUnchangedFile(ctx, libraryID, libraryType, path, existing, roots); skip {
			return item, s.enrichFile(ctx, path, file, fromSnapshot), false, nil
		}
		healing = true
	}

	hash, err := HashFileStore(ctx, s.mediaStore(), path, info.Size, info.ModTime)
	if err != nil {
		s.logger.WarnContext(ctx, "hash failed, proceeding without", "path", path, "err", err)
	}

	// Or it is back under another name. Its row moves along, and it is filed by
	// the new name: usually that is the item it had, which is back for that. But
	// the name may have been corrected.
	renamedFrom := ""
	if !haveExisting && hash != nil {
		if moved, from, err := s.media.MoveMissingFile(ctx, libraryID, *hash, path); err == nil {
			existing, haveExisting, wasMissing, healing, renamedFrom = moved, true, true, true, from
			if displaced, err = s.restoreItem(ctx, path, existing); err != nil {
				return nil, nil, false, err
			}
			recorded = recorded && displaced
			s.replaceLostArtAbove(ctx, existing.MediaItemID, from, path, roots)
		} else if !errors.Is(err, media.ErrNotFound) {
			s.logger.WarnContext(ctx, "look for a moved file failed", "path", path, "err", err)
		}
	}

	// Hash-based fast path: when mtime advanced (file was touched / synced)
	// but the cryptographic content is identical to what we already have,
	// we can still skip ffprobe and item creation. Catches restore-from-
	// backup and rsync-without-times patterns.
	// Photos, music, audiobook, book, home_video skip this path:
	// photos need per-file items, music needs album art + track duration
	// propagated, and audiobook / book / home_video need cover extraction
	// (the {id}-poster.jpg lookup is idempotent so a re-scan of an
	// unchanged file still self-heals missing poster_path; without this
	// carve-out, every home_video scanned before extractHomeVideoArt
	// landed would stay artless forever because the fast path skipped
	// processHomeVideo, same shape as the prior audiobook bug).
	// A heal decided by the mtime skip above goes straight to the slow
	// path: this block would only re-run the same gate.
	//
	// A file that the last scan left to be confirmed (confirmLater) comes
	// here in every library: that scan did all the rest, and only its content
	// is in question. Not in an audiobook library, where a cleared scanned_at
	// can also ask for a new import (ForceReimportAudiobookFiles).
	confirming := haveExisting && existing.ScannedAt.Unix() == 0 && libraryType != "audiobook"
	if hash != nil && !healing && !displaced && (confirming || (libraryType != "photo" && libraryType != "music" &&
		libraryType != "audiobook" && libraryType != "book" &&
		libraryType != "manga" && libraryType != "home_video")) {
		if haveExisting &&
			existing.FileHash != nil && *existing.FileHash == *hash &&
			(existing.DurationMS != nil || isImageFile(path)) {
			if err := s.media.MarkFileActive(ctx, existing.ID); err != nil {
				s.logger.WarnContext(ctx, "mark file active failed", "path", path, "err", err)
			}
			s.confirmLater(ctx, existing.ID, path, info, false)
			// The hash covers the size, so a row with another size is wrong
			// about the size alone: up to v3.2.1 a file replaced under its
			// path kept its old one. Nothing past this point would put it
			// right, and until it is, the mtime fast skip never applies and
			// the stream route refuses the file if it is a link.
			if existing.FileSize != info.Size {
				if err := s.media.SetFileSize(ctx, existing.ID, info.Size); err != nil {
					s.logger.WarnContext(ctx, "set file size failed", "path", path, "file_id", existing.ID, "err", err)
				} else {
					existing.FileSize = info.Size
				}
			}
			// Same unchanged-file decision as the mtime fast skip above,
			// orphan-heal gate included: an orphan episode that now
			// parses has identical content to last scan, so it lands
			// here too and must fall through for the same reason.
			if item, file, skip := s.resolveUnchangedFile(ctx, libraryID, libraryType, path, existing, roots); skip {
				return item, s.enrichFile(ctx, path, file, fromSnapshot), false, nil
			}
		}
	}

	var probe *ProbeResult
	if rawpreview.IsRAW(path) {
		probe = s.probeRAW(ctx, path)
	} else if isImageFile(path) {
		if f, oerr := s.mediaStore().Open(ctx, path); oerr == nil {
			probe = ProbeImageReader(f, path)
			_ = f.Close()
		} else {
			probe = &ProbeResult{}
		}
	} else {
		// ffprobe accepts an http(s) URL as -i just like a path, so when the
		// source lives in object storage hand it a short-lived signed URL;
		// otherwise probe the local path. Local FS returns "" → path is used.
		// SourceURL reads the object first and refuses a manifest: ffprobe
		// runs an http input with the network stack on, so a manifest object
		// would have it fetch every URL it names before the format check below.
		probeSource := path
		u, uerr := mediastore.SourceURL(ctx, s.mediaStore(), path, probeURLTTL)
		if uerr == nil && u != "" {
			probeSource = u
		}
		var probeErr error
		if errors.Is(uerr, mediastore.ErrReferenceObject) {
			probeErr = fmt.Errorf("%w: %w", ErrUnsafeContainer, uerr)
		} else if isBookFile(path) {
			// A book has no streams, and ffprobe takes the pages of an
			// uncompressed comic for a video. What it is, its extension says, and
			// processBook counts the pages.
			if probe = (&ProbeResult{}); looksLikeReferenceContainer(path) {
				probeErr = ErrUnsafeContainer
			}
		} else {
			probe, probeErr = s.ffprobe(ctx, probeSource)
		}
		if errors.Is(probeErr, ErrUnsafeContainer) {
			// A playlist/reference file wearing a media extension. Unlike an
			// ordinary probe failure (indexed with minimal metadata so a
			// transiently unreadable file still appears), this must never be
			// indexed: every later ffmpeg pass (transcode, subtitle extraction,
			// trickplay) would follow the references it names.
			//
			// If the path was already indexed — real media that has since been
			// replaced in place by a playlist — refusing to re-index isn't
			// enough: the old row would stay active with its old container and
			// codec metadata, and playback would trust it. Take the row out of
			// service with the ADR-011 missing state: hidden from item file
			// lists, self-healing if the real file comes back, and hard-deleted
			// by a full scan once the missing-file grace period has passed.
			if haveExisting {
				s.logger.WarnContext(ctx, "indexed file is now a playlist/reference container; marking it missing",
					"path", path, "file_id", existing.ID)
				if err := s.media.MarkMissing(ctx, existing.ID); err != nil {
					s.logger.WarnContext(ctx, "mark missing failed", "path", path, "file_id", existing.ID, "err", err)
				} else if err := s.media.SoftDeleteItemIfEmpty(ctx, existing.MediaItemID); err != nil {
					s.logger.WarnContext(ctx, "hide item failed", "path", path, "item_id", existing.MediaItemID, "err", err)
				}
			}
			return nil, nil, false, fmt.Errorf("refusing to index %s: %w", path, probeErr)
		}
		if probeErr != nil {
			s.logger.WarnContext(ctx, "ffprobe failed, storing minimal metadata",
				"path", path, "err", probeErr)
			probe = &ProbeResult{}
		}
		if isMusicFile(path) {
			lossless := isLosslessAudio(path, probe.AudioCodec)
			probe.Lossless = &lossless
		}
	}

	// Resolve or create the owning media item.
	// Music libraries use a hierarchy (artist -> album -> track) derived
	// from audio tags; TV show libraries use a hierarchy (show -> season ->
	// episode) derived from filename parsing; all other libraries use the
	// flat filename parser.
	var item *media.Item
	var musicTags *MusicTags
	// prevPhotoItem is the item an indexed photo file was on before this
	// scan, so the item it leaves can show its remaining file.
	var prevPhotoItem uuid.UUID
	// former is the item the file is on, for what is looked up by it. So is own,
	// but only while the file has the name that it was filed there by (ownItem).
	var former, own *uuid.UUID
	if haveExisting && !displaced {
		former = formerItem(ctx, path, existing)
		if renamedFrom == "" {
			own = former
		}
	}
	// naming is the edition label and stacked-part number a movie file's
	// name carries (migration 00045); zero for every other kind of file.
	var naming MovieNaming
	if libraryType == "music" && isMusicFile(path) {
		var musicErr error
		var entry *uuid.UUID
		if haveExisting && !displaced {
			entry = &existing.MediaItemID
		}
		item, musicTags, musicErr = s.processMusicHierarchy(ctx, libraryID, path, roots, entry)
		if musicErr != nil {
			return nil, nil, false, fmt.Errorf("music hierarchy for %s: %w", path, musicErr)
		}
	} else if libraryType == "music" && isVideoFile(path) {
		// Music videos share the music library with audio tracks.
		// Routed to a dedicated hierarchy so they hang off the artist
		// (no album), and the existing video transcode + player
		// pipeline handles playback.
		var mvErr error
		item, mvErr = s.processMusicVideo(ctx, libraryID, path, roots, own)
		if mvErr != nil {
			return nil, nil, false, fmt.Errorf("music video for %s: %w", path, mvErr)
		}
	} else if libraryType == "audiobook" && isAudiobookFile(path) {
		// Audiobooks: one file = one item (flat model for v2.0). The
		// m4b container's embedded chapter markers come through via
		// ffprobe at playback time; a richer author/series hierarchy
		// is planned for v2.1.
		var abErr error
		if former == nil && haveExisting && !displaced {
			former = movingItem(ctx, path)
		}
		item, abErr = s.processAudiobook(ctx, libraryID, path, roots, former, renamedFrom)
		if abErr != nil {
			return nil, nil, false, fmt.Errorf("audiobook for %s: %w", path, abErr)
		}
	} else if libraryType == "podcast" && isAudiobookFile(path) {
		// Podcasts: same audio file detection as audiobooks (mp3 + m4a
		// + others). Folder = show, file = episode; a file a feed
		// subscription downloaded is named from the feed.
		var pcErr error
		item, pcErr = s.processPodcast(ctx, libraryID, path, roots, own)
		if pcErr != nil {
			return nil, nil, false, fmt.Errorf("podcast for %s: %w", path, pcErr)
		}
	} else if libraryType == "home_video" && isVideoFile(path) {
		// Home videos: personal footage with no external metadata
		// agent. Date taken comes from file mtime → populates
		// originally_available_at so the library page can sort by
		// recording date (not scan date).
		var hvErr error
		item, hvErr = s.processHomeVideo(ctx, libraryID, path, roots, info.ModTime, probe.DurationMs, former, hash)
		if hvErr != nil {
			return nil, nil, false, fmt.Errorf("home video for %s: %w", path, hvErr)
		}
	} else if (libraryType == "book" || libraryType == "manga") && isBookFile(path) {
		// Books / manga: same scanner path. CBZ / CBR / EPUB → one
		// file = one row, page count probed via archive/zip and
		// stashed on duration_ms ("duration" for a book = pages).
		// Manga libraries differ from book libraries only at
		// enrichment time (AniList primary instead of OpenLibrary)
		// and at reader time (RTL / spread / vertical-scroll modes
		// pre-selected from countryOfOrigin).
		if former != nil { // so that it is found by the name it has now
			if book, err := s.media.GetItem(ctx, *former); err == nil && s.nameNumberedBook(ctx, book, path, roots) {
				own = nil // it belongs to the item that has the name
			}
		}
		var bkErr error
		item, bkErr = s.processBook(ctx, libraryID, path, roots, own)
		if bkErr != nil {
			return nil, nil, false, fmt.Errorf("book for %s: %w", path, bkErr)
		}
	} else if isShowLikeLibrary(libraryType) {
		// Anime libraries share the show → season → episode hierarchy
		// with `show` libraries; the library type only flips which
		// metadata agent the enricher prefers (AniList primary), not
		// the scanner's content shape. processShowHierarchy already
		// falls through to ParseAnimeAbsoluteFilename for fansub-style
		// "Title - NN" files when the S##E## pattern misses.
		var showErr error
		item, showErr = s.processShowHierarchy(ctx, libraryID, path, roots, own)
		if showErr != nil {
			return nil, nil, false, fmt.Errorf("show hierarchy for %s: %w", path, showErr)
		}
	} else if libraryType == "photo" && s.photos != nil {
		// Photos: each file is its own item, except a RAW and the JPEG it
		// was shot with, which pair (see photoItemFor). The lock is held
		// until the file row is written so the pair's other file sees it.
		mu := s.photoLock(path)
		mu.Lock()
		defer mu.Unlock()
		var ex *media.File
		if haveExisting {
			ex = existing
			prevPhotoItem = existing.MediaItemID
		}
		var resolveErr error
		item, resolveErr = s.resolvePhotoItem(ctx, libraryID, path, ex)
		if resolveErr != nil {
			return nil, nil, false, fmt.Errorf("photo item for %s: %w", path, resolveErr)
		}
	} else if libraryType == "photo" {
		// Photos without a PhotoStore: each file is its own item. Use the
		// raw filename stem (no year extraction) to avoid title-based
		// deduplication collapsing IMG_2024.jpg and IMG_2025.jpg into the
		// same item.
		stem := filepath.Base(path)
		stem = stem[:len(stem)-len(filepath.Ext(stem))]
		title := strings.ReplaceAll(strings.ReplaceAll(stem, "_", " "), ".", " ")
		if title == "" {
			title = "Photo"
		}
		var createErr error
		item, createErr = s.media.FindOrCreateItem(ctx, media.CreateItemParams{
			LibraryID: libraryID,
			Type:      "photo",
			Title:     title,
			SortTitle: stem, // keep original stem for natural sort order
		})
		if createErr != nil {
			return nil, nil, false, fmt.Errorf("find or create item for %s: %w", path, createErr)
		}
	} else if item = s.recordingItem(ctx, libraryType, existing, haveExisting && !displaced); item != nil {
		if item.Type == "movie" {
			_, _, naming = parseMovieFilename(path)
		}
	} else if !recorded { // AddRecording below has the item for one
		title, year := parseFilename(path)
		itemType := fileTypeForLibrary(libraryType)
		if itemType == "movie" {
			// Same title and year, plus the edition / part the name
			// carries; see parseMovieFilename for the two yearless cases
			// where a stacking marker comes off the title.
			title, year, naming = parseMovieFilename(path)
		}
		// Movies: Radarr's recommended layout is
		// `{Movie CleanTitle} ({Release Year})/file.mkv`, with optional
		// `{tmdb-NNN}` / `[imdb-tt...]` suffix on the folder. Parsing
		// those markers lets the same row collapse onto an existing
		// canonical match by id even when title parsing differs.
		movieParams := media.CreateItemParams{
			LibraryID: libraryID,
			Type:      itemType,
			Title:     title,
			SortTitle: title,
			Year:      year,
			FilePath:  path,
		}
		if itemType == "movie" {
			folderIDs := ParseFolderIDs(filepath.Base(filepath.Dir(path)))
			if folderIDs.TMDBID > 0 {
				t := folderIDs.TMDBID
				movieParams.TMDBID = &t
			}
			if folderIDs.IMDBID != "" {
				i := folderIDs.IMDBID
				movieParams.IMDBID = &i
			}
			if folderIDs.AniListID > 0 {
				a := folderIDs.AniListID
				movieParams.AniListID = &a
			}
		}
		if item = s.ownItem(ctx, libraryID, own, itemType); item == nil || !goesBy(item, title) {
			var createErr error
			item, createErr = s.media.FindOrCreateItem(ctx, movieParams)
			if createErr != nil {
				return nil, nil, false, fmt.Errorf("find or create item for %s: %w", path, createErr)
			}
		}
	}

	p := media.CreateFileParams{
		KeepItem:        libraryType == "dvr" && !displaced,
		FilePath:        path,
		FileSize:        info.Size,
		Container:       probe.Container,
		VideoCodec:      probe.VideoCodec,
		AudioCodec:      probe.AudioCodec,
		ResolutionW:     probe.ResolutionW,
		ResolutionH:     probe.ResolutionH,
		Bitrate:         probe.Bitrate,
		HDRType:         probe.HDRType,
		DVProfile:       probe.DVProfile,
		FrameRate:       probe.FrameRate,
		Edition:         naming.EditionPtr(),
		PartIndex:       naming.PartIndexPtr(),
		AudioStreams:    probe.AudioStreams,
		SubtitleStreams: probe.SubtitleStreams,
		Chapters:        probe.Chapters,
		FileHash:        hash,
		DurationMS:      probe.DurationMs,
		BitDepth:        probe.BitDepth,
		VideoBitDepth:   probe.VideoBitDepth,
		VideoProfile:    probe.VideoProfile,
		VideoLevel:      probe.VideoLevel,
		SampleRate:      probe.SampleRate,
		ChannelLayout:   probe.ChannelLayout,
		Lossless:        probe.Lossless,
	}
	if musicTags != nil {
		p.ReplayGainTrackGain = musicTags.ReplayGainTrackGain
		p.ReplayGainTrackPeak = musicTags.ReplayGainTrackPeak
		p.ReplayGainAlbumGain = musicTags.ReplayGainAlbumGain
		p.ReplayGainAlbumPeak = musicTags.ReplayGainAlbumPeak
		// Only a real tag read says the file has no ReplayGain tags; a
		// path-only fallback must not clear stored values.
		p.ReplayGainKnown = musicTags.TagsRead
	}

	var (
		file  *media.File
		isNew bool
	)
	if recorded {
		// The DVR worker didn't add it: the recording failed, or there was no
		// DVR library then.
		file, isNew, err = s.media.AddRecording(ctx, recording, p)
	} else {
		p.MediaItemID = item.ID
		file, isNew, err = s.media.CreateOrUpdateFile(ctx, p)
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("upsert file: %w", err)
	}
	// AddRecording has picked the item. And a known recording can have been
	// filed under one of its own meanwhile, by the DVR worker or another scan.
	if item == nil || (p.KeepItem && file.MediaItemID != item.ID) {
		if item, err = s.media.GetItem(ctx, file.MediaItemID); err != nil {
			return nil, nil, false, fmt.Errorf("item of %s: %w", path, err)
		}
	}
	if haveExisting && item != nil && file.MediaItemID != existing.MediaItemID && scanStateFrom(ctx).hasMisfiled(path) {
		s.redrawAfter(ctx, existing.MediaItemID, item, roots)
	}
	if haveExisting && item != nil && libraryType == "home_video" && (renamedFrom != "" || file.MediaItemID != existing.MediaItemID) {
		s.leaveOtherEvents(ctx, item.ID, path, roots)
		if item.ID != existing.MediaItemID {
			s.leaveOtherEvents(ctx, existing.MediaItemID, "", roots)
		}
	}
	if renamedFrom != "" && file.MediaItemID == existing.MediaItemID {
		s.followRename(ctx, libraryType, item, renamedFrom, path, roots)
	}
	// A file that is back can turn out to belong elsewhere, by its new name or
	// tags. The item that came back for it is hidden again then. That of an
	// audiobook only when the scan cleans up: it can still take the place of the
	// new one (keepRenamedBooks).
	if wasMissing && !displaced && file.MediaItemID != existing.MediaItemID {
		if libraryType == "audiobook" {
			scanStateFrom(ctx).touch(existing.MediaItemID)
		} else if err := s.media.SoftDeleteItemIfEmpty(ctx, existing.MediaItemID); err != nil {
			s.logger.WarnContext(ctx, "hide item failed", "path", path, "item_id", existing.MediaItemID, "err", err)
		}
	}
	// The DVR worker adds a recording unread. To what waits for a scan to find
	// something new (seek-bar thumbnails, the message about new content), it is
	// new when it is first read.
	if libraryType == "dvr" && haveExisting && existing.FileHash == nil &&
		s.awaitsProbe(ctx, libraryType, path, existing, fromSnapshot) {
		isNew = true
	}
	replaced := haveExisting && existing.FileHash != nil && hash != nil && *existing.FileHash != *hash
	s.confirmLater(ctx, file.ID, path, info, replaced)
	// The track's artist credits were stored from this read of its tags;
	// remember that so an unchanged file isn't read again for them.
	if musicTags != nil && musicTags.creditsStored && musicTags.TagsRead && s.credits != nil {
		if err := s.credits.MarkCreditsScanned(ctx, file.ID); err != nil {
			s.logger.WarnContext(ctx, "mark track credits read failed", "file_id", file.ID, "err", err)
		}
	}

	// Item-level duration_ms is set by TMDB enrichment or the progress endpoint.
	// File-level duration_ms (set above via CreateOrUpdateFile) is the authoritative
	// source for the player — no need to copy it to the item here.

	// Tracks and podcast episodes: copy duration from the probe result to the
	// item so the children API can return it without joining against
	// media_files. Only the duration: UpdateItemMetadata would also blank the
	// track's year, genres and artist, and a split fold rewrites many
	// durations. An episode's probed length replaces its feed's
	// itunes:duration, which leaves out the ads inserted when it's served.
	if probe.DurationMs != nil && (item.DurationMS == nil || *item.DurationMS != *probe.DurationMs) &&
		((libraryType == "music" && item.Type == "track") ||
			(libraryType == "podcast" && item.Type == "podcast_episode")) {
		if err := s.media.UpdateItemDuration(ctx, item.ID, *probe.DurationMs); err != nil {
			s.logger.WarnContext(ctx, "update item duration failed", "item_id", item.ID, "err", err)
		}
	}

	// Photos with a PhotoStore: the item shows its display file (the JPEG
	// of a RAW + JPEG pair) as the poster and takes EXIF from it; an item a
	// file just left is pointed at what remains.
	if libraryType == "photo" && s.photos != nil {
		s.refreshPhotoDisplay(ctx, item.ID, roots, path)
		if prevPhotoItem != uuid.Nil && prevPhotoItem != item.ID {
			s.refreshPhotoDisplay(ctx, prevPhotoItem, roots, "")
		}
		return item, file, isNew, nil
	}

	// Photos use the file itself as the poster. Set poster_path to the
	// relative path from the library root so /artwork/* can resolve it.
	if libraryType == "photo" && item.PosterPath == nil {
		for _, root := range roots {
			if rel, relErr := filepath.Rel(root, path); relErr == nil && !strings.HasPrefix(rel, "..") {
				relSlash := filepath.ToSlash(rel)
				// Only the poster: UpdateItemMetadata would also blank the
				// photo's taken date and the rest.
				if err := s.media.UpdateItemPosterPath(ctx, item.ID, relSlash); err != nil {
					s.logger.WarnContext(ctx, "update photo poster failed", "item_id", item.ID, "err", err)
				}
				break
			}
		}
	}

	// Persist EXIF for photos. Done after the item exists so the row keys onto
	// item.ID. Failures are non-fatal — a missing EXIF block is normal for
	// PNG/screenshots and shouldn't fail the scan.
	if libraryType == "photo" && isImageFile(path) {
		s.persistPhotoEXIF(ctx, item, path)
	}

	return item, file, isNew, nil
}

// copySettleTime is how long ago a file must have been written for one read of
// it to count (see confirmLater). It allows for a copy that stalls.
const copySettleTime = 10 * time.Minute

// confirmLater has the next scan read a file again if this one may have caught
// it half-way through a copy: it was written only minutes ago, or it replaces
// the file that was at its path. The finished copy can look like the file that
// was read here, because some programs reserve the full size before they write
// the content, and set the original's old date at the end (Windows does). The
// mtime fast skip would then keep the hash and streams of the half-written
// file for good.
func (s *Scanner) confirmLater(ctx context.Context, fileID uuid.UUID, path string, info mediastore.FileInfo, replaced bool) {
	if !replaced && time.Since(info.ModTime) >= copySettleTime {
		return
	}
	if err := s.media.RecheckFile(ctx, fileID); err != nil {
		s.logger.WarnContext(ctx, "recheck file failed", "path", path, "file_id", fileID, "err", err)
	}
}

// resolveUnchangedFile decides what processFile does with a file that
// one of its two short-circuits (mtime+size fast skip, hash fast path)
// considers unchanged. skip=true means return (item, file) as-is: the
// item and its row when the owning item still needs enrichment, nil/nil
// when there is nothing to do at all. skip=false means run the slow
// path anyway — the row's item is an orphan episode whose filename now
// parses, or a track holding other files too (see rereadFoldedTrack), and
// only the slow path can re-parent it: processShowHierarchy or
// processMusicHierarchy resolves the real owner, CreateOrUpdateFile
// re-points media_files.media_item_id at it, and CleanupEmptyItems at
// scan end drops a vacated leaf.
//
// Both short-circuits call this so the decision can't drift between
// them. A GetItem failure keeps today's behaviour: fast-skip.
func (s *Scanner) resolveUnchangedFile(ctx context.Context, libraryID uuid.UUID, libraryType, path string, existing *media.File, roots []string) (*media.Item, *media.File, bool) {
	item, err := s.media.GetItem(ctx, existing.MediaItemID)
	if err != nil {
		return nil, nil, true
	}
	if s.isMisfiled(ctx, path, existing.ID) {
		s.logger.InfoContext(ctx, "file shares an entry with something else — filing it anew",
			"path", path, "item_id", item.ID, "title", item.Title)
		return nil, nil, false
	}
	if s.nameNumberedBook(ctx, item, path, roots) {
		return nil, nil, false
	}
	if s.orphanEpisodeNowParses(libraryType, item, path) {
		s.logger.InfoContext(ctx, "orphan episode now parses — re-parenting",
			"path", path, "orphan_item_id", item.ID)
		return nil, nil, false
	}
	if libraryType == "photo" && s.photoNeedsRegroup(ctx, libraryID, path, existing) {
		s.logger.DebugContext(ctx, "photo file belongs on another item — re-reading to regroup",
			"path", path, "item_id", item.ID)
		return nil, nil, false
	}
	if libraryType == "music" && s.rereadFoldedTrack(libraryID, item, existing) {
		s.logger.DebugContext(ctx, "track holds other files too — re-reading to split a fold",
			"path", path, "track_id", item.ID)
		return nil, nil, false
	}
	// A track imported without a track number gets one here. Unlike the
	// orphan heal this needs no slow path — nothing is re-parented, the
	// row just gains its position — so the file stays skipped.
	if libraryType == "music" {
		s.healUnchangedTrack(ctx, item, existing, path)
		// And one scanned before featured-artist credits were stored
		// gains them (one tag read per file, ever).
		s.healTrackCredits(ctx, libraryID, item, existing, path)
		// And its album and artist gain a new picture that lies beside it.
		s.noticeArt(ctx, item, path, roots)
	}
	// Likewise a multi-file audiobook chapter imported before chapters were
	// numbered.
	if libraryType == "audiobook" {
		s.healUnchangedChapter(ctx, item, existing, path)
		s.nameUnchangedChapter(ctx, item, path)
		// And its book gains a new cover that lies beside it.
		s.noticeBookArt(ctx, item, path, roots)
	}
	// And an EPUB scanned before the OPF's title and author were read
	// gains them (one read per file, ever).
	s.healUnchangedBook(ctx, libraryType, item, path)
	// And one whose cover was saved as raw SVG (an advanced EPUB) gets
	// the image the SVG embeds.
	s.healBookPoster(ctx, libraryType, item, path)
	// And one that ffprobe was asked about loses what it has made of the pages,
	// and one without a page count gets it.
	s.healBookStreams(ctx, existing, path)
	s.healPageCount(ctx, item, existing, path, roots)
	// And an episode filed before multi-episode names were read gains its
	// range ("S01E01-E02" → index_end 2).
	s.healUnchangedEpisode(ctx, libraryType, item, path)
	// A file an older scan tagged Dolby Vision is re-read once; most of them
	// have a base layer every client can play (see healDynamicRange).
	s.healDynamicRange(ctx, existing, path)
	// A movie file scanned before editions and stacked parts were read
	// (migration 00045) gets them from its name; nothing is re-read.
	if item.Type == "movie" {
		s.healFileNaming(ctx, existing, path)
	}
	if s.shouldEnrich(ctx, item, false) {
		return item, existing, true
	}
	return nil, nil, true
}

// orphanEpisodeNowParses reports whether the item owning an unchanged
// file is a parentless "episode" in a show-like library whose filename
// now resolves through the TV parser chain — i.e. whether this scan
// should heal it instead of fast-skipping the file.
//
// A parentless "episode" is exactly the shape processShowHierarchy's
// "No parser matched" fallback leaves behind: a flat item titled by
// the movie parser with no season above it. Before the unspaced-dash
// rule landed, every "[Moozzi2] Dungeon Meshi-13 [BD …].mkv" became
// one, and a rescan never healed it because processFile short-circuits
// unchanged files before it ever re-parses the name. The parse check is
// what stops a genuinely unparseable orphan from paying hash + ffprobe
// on every scan — it stays fast-skipped like any other unchanged file.
// Once re-parented the item has a parent, so this is false again and
// the fast skip resumes: the heal costs one slow-path pass per file.
func (s *Scanner) orphanEpisodeNowParses(libraryType string, item *media.Item, path string) bool {
	if !isShowLikeLibrary(libraryType) || item == nil {
		return false
	}
	if item.Type != "episode" || item.ParentID != nil {
		return false
	}
	_, ok := parseEpisodeIdentity(path)
	return ok
}

// onlyFileOf returns id if the item has one file at most, else nil: which of
// several files it was made for isn't known then.
func (s *Scanner) onlyFileOf(ctx context.Context, id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	if files, err := s.media.GetFiles(ctx, *id); err != nil || len(files) > 1 {
		return nil
	}
	return id
}

// loadFoldedTracks snapshots the tracks in libraryID that hold more than one
// active file, for rereadFoldedTrack, and returns the snapshot (nil when it
// can't be read: the scan then skips unchanged files as it always did).
func (s *Scanner) loadFoldedTracks(ctx context.Context, libraryID uuid.UUID) *trackSet {
	ids, err := s.media.ListFoldedTrackItemIDs(ctx, libraryID)
	if err != nil {
		s.foldedTracks.Delete(libraryID)
		s.logger.WarnContext(ctx, "list tracks holding several files failed", "library_id", libraryID, "err", err)
		return nil
	}
	set := &trackSet{ids: make(map[uuid.UUID]struct{}, len(ids))}
	for _, id := range ids {
		set.ids[id] = struct{}{}
	}
	s.foldedTracks.Store(libraryID, set)
	if len(ids) > 0 {
		s.logger.InfoContext(ctx, "tracks holding several files; re-reading their files once",
			"library_id", libraryID, "tracks", len(ids))
	}
	return set
}

// wasFoldedTrack reports whether trackID held more than one active file when
// the library's running scan started (loadFoldedTracks).
func (s *Scanner) wasFoldedTrack(libraryID, trackID uuid.UUID) bool {
	v, ok := s.foldedTracks.Load(libraryID)
	if !ok {
		return false
	}
	_, folded := v.(*trackSet).ids[trackID]
	return folded
}

// rereadFoldedTrack reports whether an unchanged music file must take the
// slow path because its track held other files when this scan started.
//
// That is how an older scanner left a multi-disc album: it matched disc 2's
// track 1 to disc 1's by number alone and hung both files on one row (The
// Beatles' "The Beatles" came out as 17 tracks, each of disc 2's played
// under a disc 1 title). Numbers now match per disc, but an unchanged file
// is skipped before its tags are read, so the fold would never split. The
// slow path reads the tags, resolves the file's own (disc, track), and
// CreateOrUpdateFile moves the file to it.
//
// A track can also rightly hold two files, the same song as FLAC and as MP3.
// Its files resolve back to it, so each file is sent down the slow path once
// per process (foldChecked), not on every scan.
func (s *Scanner) rereadFoldedTrack(libraryID uuid.UUID, item *media.Item, file *media.File) bool {
	v, ok := s.foldedTracks.Load(libraryID)
	if !ok {
		return false
	}
	if _, folded := v.(*trackSet).ids[item.ID]; !folded {
		return false
	}
	_, done := s.foldChecked.LoadOrStore(file.ID, struct{}{})
	return !done
}

// persistPhotoEXIF extracts EXIF tags from an image and writes them to
// photo_metadata. Also bumps the parent item's originally_available_at when
// EXIF carries a DateTimeOriginal — that field already drives date sorting on
// other media types, so photos slot in for free.
func (s *Scanner) persistPhotoEXIF(ctx context.Context, item *media.Item, path string) {
	f, oerr := s.mediaStore().Open(ctx, path)
	if oerr != nil {
		s.logger.WarnContext(ctx, "exif open failed", "path", path, "err", oerr)
		return
	}
	var ex *PhotoEXIF
	var err error
	if rawpreview.IsRAW(path) {
		ex, err = ExtractRAWEXIF(f)
	} else {
		ex, err = ExtractEXIFReader(f)
	}
	_ = f.Close()
	if err != nil {
		s.logger.WarnContext(ctx, "exif extract failed", "path", path, "err", err)
		return
	}
	if ex == nil {
		return // no EXIF block — common for PNG/GIF
	}

	var rawJSON []byte
	if ex.Raw != nil {
		if b, mErr := json.Marshal(ex.Raw); mErr == nil {
			rawJSON = b
		}
	}

	if err := s.media.UpsertPhotoMetadata(ctx, media.PhotoMetadataParams{
		ItemID:        item.ID,
		TakenAt:       ex.TakenAt,
		CameraMake:    ex.CameraMake,
		CameraModel:   ex.CameraModel,
		LensModel:     ex.LensModel,
		FocalLengthMM: ex.FocalLengthMM,
		Aperture:      ex.Aperture,
		ShutterSpeed:  ex.ShutterSpeed,
		ISO:           ex.ISO,
		Flash:         ex.Flash,
		Orientation:   ex.Orientation,
		Width:         ex.Width,
		Height:        ex.Height,
		GPSLat:        ex.GPSLat,
		GPSLon:        ex.GPSLon,
		GPSAlt:        ex.GPSAlt,
		RawEXIF:       rawJSON,
	}); err != nil {
		s.logger.WarnContext(ctx, "exif upsert failed", "path", path, "err", err)
		return
	}

	// Mirror DateTimeOriginal onto the item so the existing date-sort path
	// works for photos.
	if ex.TakenAt != nil && (item.OriginallyAvailableAt == nil || !item.OriginallyAvailableAt.Equal(*ex.TakenAt)) {
		// Only the date: UpdateItemMetadata would also blank the photo's
		// caption (summary) and tags.
		if err := s.media.UpdateItemTakenAt(ctx, item.ID, *ex.TakenAt); err != nil {
			s.logger.WarnContext(ctx, "update photo taken date failed", "item_id", item.ID, "err", err)
		}
	}
}

// processShowHierarchy builds the show->season->episode hierarchy for a TV file.
// It resolves the file's identity through parseEpisodeIdentity (the one
// parser chain, shared with processFile's orphan-heal gate), then finds or
// creates each level of the hierarchy. roots are the library's scan
// roots; a file sitting directly in one gets no folder hint (see
// showFolderHint).
// If no parser matches, it falls back to creating a flat episode item. own is
// for that one (ownItem): the others are found by their number.
func (s *Scanner) processShowHierarchy(ctx context.Context, libraryID uuid.UUID, path string, roots []string, own *uuid.UUID) (*media.Item, error) {
	identity, ok := parseEpisodeIdentity(path)
	if !ok {
		// No parser matched — fall back to flat episode. This parentless
		// "episode" is the shape orphanEpisodeNowParses looks for on a
		// rescan: once a parser change makes the name resolve, the heal
		// gate routes the file back through here to be re-parented.
		title, year := parseFilename(path)
		if episode := s.ownItem(ctx, libraryID, own, "episode"); episode != nil && episode.ParentID == nil && goesBy(episode, title) {
			return episode, nil
		}
		return s.media.FindOrCreateItem(ctx, media.CreateItemParams{
			LibraryID: libraryID,
			Type:      "episode",
			Title:     title,
			SortTitle: title,
			Year:      year,
		})
	}
	showTitle, seasonNum, episodeNum := identity.showTitle, identity.season, identity.episode
	// episodeTitle stays empty for numbered episodes (the "Episode N"
	// default applies below); date-based episodes carry the air date,
	// which is their identity.
	episodeTitle := identity.episodeTitle

	// 1. Find or create the "show" item (parent_id=null). When the
	//    show's root folder carries a TRaSH/Sonarr-style id marker
	//    (`{tmdb-NNN}`, `{tvdb-NNN}`, `[tvdbid-NNN]`, `{imdb-tt...}`),
	//    pass those IDs into FindOrCreateHierarchyItem so:
	//      - the find side can match an existing row by tmdb_id even
	//        if the parsed title differs (the same show ingested
	//        twice as `[ToonsHub] My Hero Academia` and then later
	//        renamed to `My Hero Academia {tmdb-65930}` collapses
	//        onto a single row);
	//      - a fresh insert starts with the IDs already set. The
	//        enricher reads the folder's name as well (inFolderName)
	//        and looks the show up by its TMDB or AniList ID, instead
	//        of a fuzzy title search that may miss.
	showDir := showDirFromFile(path)
	folderIDs := ParseFolderIDs(filepath.Base(showDir))
	inSeasonFolder := filepath.Clean(showDir) != filepath.Clean(filepath.Dir(path))
	createParams := media.CreateItemParams{
		LibraryID: libraryID,
		Type:      "show",
		Title:     showTitle,
		SortTitle: showTitle,
		// Folder hint: lets the find side resolve this show through files
		// already attached under the same folder when every title key
		// misses (Fix Match renamed the row to TMDB's canonical title) —
		// otherwise each newly imported episode re-creates an unmatched
		// duplicate show from the folder title. Empty for a file that
		// sits directly in a library root.
		FolderPath:   showFolderHint(showDir, roots),
		FolderShared: !inSeasonFolder,
	}
	if folderIDs.TMDBID > 0 {
		t := folderIDs.TMDBID
		createParams.TMDBID = &t
	}
	if folderIDs.TVDBID > 0 {
		t := folderIDs.TVDBID
		createParams.TVDBID = &t
	}
	if folderIDs.IMDBID != "" {
		i := folderIDs.IMDBID
		createParams.IMDBID = &i
	}
	if folderIDs.AniListID > 0 {
		a := folderIDs.AniListID
		createParams.AniListID = &a
	}
	show, err := s.media.FindOrCreateHierarchyItem(ctx, createParams)
	if err != nil {
		return nil, fmt.Errorf("find or create show %q: %w", showTitle, err)
	}

	// 2. Find or create the "season" item (parent_id=show.ID, index=seasonNum).
	seasonTitle := fmt.Sprintf("Season %d", seasonNum)
	season, err := s.media.FindOrCreateHierarchyItem(ctx, media.CreateItemParams{
		LibraryID: libraryID,
		Type:      "season",
		Title:     seasonTitle,
		SortTitle: seasonTitle,
		ParentID:  &show.ID,
		Index:     &seasonNum,
	})
	if err != nil {
		return nil, fmt.Errorf("find or create season %d for show %q: %w", seasonNum, showTitle, err)
	}

	// 3. Find or create the "episode" item (parent_id=season.ID, index=episodeNum).
	//    A multi-episode file ("S01E01-E02") is one item keyed by its first
	//    episode; applyEpisodeRange records the last one on it below, so no
	//    separate E02 item is ever created for the file.
	if episodeTitle == "" {
		episodeTitle = defaultEpisodeTitle(episodeNum, identity.episodeEnd)
	}
	moving := movingItem(ctx, path)
	episode, err := s.media.FindOrCreateHierarchyItem(ctx, media.CreateItemParams{
		LibraryID:  libraryID,
		Type:       "episode",
		Title:      episodeTitle,
		SortTitle:  episodeTitle,
		ParentID:   &season.ID,
		Index:      &episodeNum,
		FormerItem: moving,
	})
	if err != nil {
		return nil, fmt.Errorf("find or create episode %d for season %d of %q: %w",
			episodeNum, seasonNum, showTitle, err)
	}
	if moving != nil && *moving == episode.ID {
		s.dropEpisodeThumb(ctx, episode.ID, path)
	}
	s.applyEpisodeRange(ctx, episode, identity, path)

	// 4. Detect OVA / ONA / special / etc. subtype from the
	// filename + folder + season-0 convention. Set the row's `kind`
	// column. Empty kind clears (the SetItemKind impl maps "" to
	// SQL NULL). Best-effort: any failure here doesn't block the
	// scan — the episode row is already in a usable state.
	if kind := DetectEpisodeKind(path, seasonNum); kind != "" {
		if err := s.media.SetItemKind(ctx, episode.ID, kind); err != nil {
			s.logger.WarnContext(ctx, "set episode kind failed",
				"episode_id", episode.ID, "kind", kind, "err", err)
		}
	}

	return episode, nil
}

// defaultEpisodeTitle is the title an episode gets before enrichment:
// "Episode 3", or "Episodes 1–2" for a multi-episode file (end > n).
func defaultEpisodeTitle(n, end int) string {
	if end > n {
		return fmt.Sprintf("Episodes %d–%d", n, end)
	}
	return fmt.Sprintf("Episode %d", n)
}

// hasRangeDefaultTitle reports whether a multi-episode item still carries
// the scanner's default range title ("Episodes 1–2"): it has not been
// enriched for its range yet.
func hasRangeDefaultTitle(item *media.Item) bool {
	return item.Type == "episode" && item.Index != nil && item.IndexEnd != nil &&
		item.Title == defaultEpisodeTitle(*item.Index, *item.IndexEnd)
}

// applyEpisodeRange records on an episode item the last episode its file
// covers (media_items.index_end): "S01E01-E02" is one item, index 1,
// index_end 2. It runs for every file processShowHierarchy files and, via
// healUnchangedEpisode, for unchanged files on a rescan — which is what
// converts an E01 item filed before multi-episode names were read.
//
// An item can hold several versions of the episode. Dropping a range is
// only done when none of the item's other active files names one either,
// so a single-episode version can't undo the multi-episode one beside it.
//
// When the range changes and the item still carries the scanner's default
// title, or gains a range, it is retitled to the new default ("Episodes
// 1–2"): itemNeedsEnrich reads that title as "not enriched for this range"
// so the episode is re-enriched and gets its joined title ("Pilot / Part
// 2"). Best-effort: a failure is logged and the scan goes on.
func (s *Scanner) applyEpisodeRange(ctx context.Context, ep *media.Item, identity episodeIdentity, path string) {
	if ep == nil || ep.Type != "episode" || ep.Index == nil || identity.episode != *ep.Index {
		return
	}
	n := *ep.Index
	want := identity.episodeEnd
	if want <= n {
		want = 0
	}
	have := 0
	if ep.IndexEnd != nil {
		have = *ep.IndexEnd
	}
	if want == have {
		return
	}
	if want < have {
		if files, err := s.media.GetFiles(ctx, ep.ID); err == nil {
			for _, f := range files {
				if f.Status != "active" || f.FilePath == path {
					continue
				}
				if other, ok := parseEpisodeIdentity(f.FilePath); ok && other.episode == n && other.episodeEnd > want {
					want = other.episodeEnd
				}
			}
		}
		if want == have {
			return
		}
	}
	var end *int
	if want > 0 {
		end = &want
	}
	if _, err := s.media.SetEpisodeIndexEnd(ctx, ep.ID, end); err != nil {
		s.logger.WarnContext(ctx, "set episode range failed", "episode_id", ep.ID, "path", path, "err", err)
		return
	}
	s.logger.InfoContext(ctx, "episode range updated", "episode_id", ep.ID, "path", path,
		"episode", n, "index_end", want)
	ep.IndexEnd = end
	if want > 0 || ep.Title == defaultEpisodeTitle(n, have) {
		title := defaultEpisodeTitle(n, want)
		if err := s.media.UpdateItemTitle(ctx, ep.ID, title, title); err != nil {
			s.logger.WarnContext(ctx, "retitle episode for its range failed", "episode_id", ep.ID, "err", err)
			return
		}
		ep.Title, ep.SortTitle = title, title
	}
}

// healUnchangedEpisode re-reads the episode range of an unchanged file's
// episode in a show-like library (see applyEpisodeRange). Like
// healUnchangedTrack it needs no slow path: nothing is re-parented, the
// row just gains (or loses) its range end.
func (s *Scanner) healUnchangedEpisode(ctx context.Context, libraryType string, item *media.Item, path string) {
	if !isShowLikeLibrary(libraryType) || item == nil || item.Type != "episode" || item.ParentID == nil {
		return
	}
	identity, ok := parseEpisodeIdentity(path)
	if !ok {
		return
	}
	s.applyEpisodeRange(ctx, item, identity, path)
}

// showFolderHint returns the FolderPath hint processShowHierarchy hands
// FindOrCreateHierarchyItem for a show — showDir (from showDirFromFile)
// with a trailing separator — or "" when showDir is one of the library
// roots. A library root is never a show folder: for a file sitting
// directly in the root (a flat fansub layout, "/anime/[Moozzi2]
// Mushishi-01 [BD].mkv") the hint would be the root itself, and
// ListShowsInFolder with that prefix matches every chained file in
// the library and returns an arbitrary show. Every title key misses for
// a show none of whose files has ever parsed — exactly the all-orphan
// set the heal gate routes through here in one scan — so without this
// the whole set would attach itself to whichever show came first.
func showFolderHint(showDir string, roots []string) string {
	clean := filepath.Clean(showDir)
	for _, root := range roots {
		if clean == filepath.Clean(root) {
			return ""
		}
	}
	return showDir + string(filepath.Separator)
}

// fileGone reports whether a library no longer has a file: it isn't there any
// more, or it lies outside the library's folders, as these were changed.
func (s *Scanner) fileGone(ctx context.Context, path string, roots []string) bool {
	if !s.isAllowedPath(path, roots) {
		return true
	}
	_, err := mediastore.StatFile(ctx, s.mediaStore(), path)
	return errors.Is(err, mediastore.ErrNotFound)
}

// isAllowedPath validates that a path is under one of the library roots.
// Prevents path traversal (OWASP A01).
func (s *Scanner) isAllowedPath(path string, roots []string) bool {
	clean := filepath.Clean(path)
	for _, root := range roots {
		cleanRoot := filepath.Clean(root) + string(os.PathSeparator)
		if strings.HasPrefix(clean, cleanRoot) || clean == filepath.Clean(root) {
			return true
		}
	}
	return false
}

// recordingItem returns the item that a known file of a DVR library is on, and
// nil for a new file or in another library. The DVR worker names a recording's
// item from the programme guide and links the recording to it. The file's name
// has only the title and the time, so for an episode an item found by that name
// is another one: it would take the file, and the recording would lead to an
// item that is empty and then deleted.
func (s *Scanner) recordingItem(ctx context.Context, libraryType string, existing *media.File, known bool) *media.Item {
	if libraryType != "dvr" || !known {
		return nil
	}
	item, err := s.media.GetItem(ctx, existing.MediaItemID)
	if err != nil {
		// Deleted while the file was away. It is back, so the item is too.
		if err := s.media.RestoreItemAncestry(ctx, existing.MediaItemID); err != nil {
			s.logger.WarnContext(ctx, "restore ancestry failed", "path", existing.FilePath, "err", err)
		}
		if item, err = s.media.GetItem(ctx, existing.MediaItemID); err != nil {
			return nil
		}
	}
	return item
}

// awaitsProbe reports whether f, the indexed row for path, has nothing from a
// probe (no stream, no picture size: the minimal-metadata row a failed ffprobe
// leaves) and is a file that mustn't be left that way by the mtime fast skip.
// processFile probes it again instead.
//
// One is a file reached through a symbolic link. The stream and download
// routes refuse such a linked file (a planted link to a non-media file looks
// exactly like it), so for a debrid / rclone mount that was briefly unreadable
// at scan time a real title would stay unplayable for good. The other is a DVR
// recording: up to v3.2.1, importing one that a scan had just read cleared its
// codecs and duration. Any other file stays skipped, so that a corrupt one
// isn't probed on every scan.
//
// Only ffprobe's kinds of file count (images and books are judged another
// way), and the link check, an lstat, runs only for an unprobed row.
func (s *Scanner) awaitsProbe(ctx context.Context, libraryType, path string, f *media.File, fromSnapshot bool) bool {
	if f == nil || !validExtensions[strings.ToLower(filepath.Ext(path))] {
		return false
	}
	probed := f.VideoCodec != nil || f.AudioCodec != nil || f.ResolutionW != nil
	if fromSnapshot {
		if p, known := snapshotProbed(ctx, path, f.ID); known {
			probed = p
		}
	}
	return !probed && (libraryType == "dvr" || mediastore.IsSymlink(s.mediaStore(), path))
}

// numericNameRE matches filenames that are purely digits (e.g. Blu-ray stream "00000").
var numericNameRE = regexp.MustCompile(`^\d+$`)

// parseFilename extracts a human-readable title and optional year from a media
// file path. It handles common Kodi/Sonarr/scene naming conventions:
//   - "Movie Title (2008).mkv"
//   - "Movie.Title.2008.mkv"
//   - "Movie_Title_2008_1080p_BluRay.mkv"  (scene/torrent names)
//
// For Blu-ray rips where the filename is purely numeric (e.g. "00000.m2ts"),
// it falls back to the parent directory name (e.g. "War Machine (2026)").
func parseFilename(path string) (string, *int) {
	// Normalize backslashes so Windows-style paths parse correctly on any host.
	path = strings.ReplaceAll(filepath.ToSlash(path), `\`, `/`)
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	stem := base[:len(base)-len(ext)]

	// If the filename is purely numeric (Blu-ray stream index), use the parent dir.
	if numericNameRE.MatchString(stem) {
		dir := filepath.Base(filepath.Dir(path))
		if dir != "" && dir != "." && dir != string(os.PathSeparator) {
			return cleanTitle(StripFolderIDMarkers(dir))
		}
	}

	// Strip TRaSH/Sonarr/Radarr id markers (`{tmdb-NNN}`, `{tvdb-NNN}`,
	// `[tvdbid-NNN]`, `{imdb-tt...}`) before title parsing — the
	// markers are extracted separately by ParseFolderIDs and would
	// otherwise leak into the human-readable title.
	return cleanTitle(StripFolderIDMarkers(stem))
}

// cleanTitle normalises a raw media name (filename stem or stored title) into
// a human-readable title and optional year. It handles dot-separated,
// underscore-separated, and mixed naming, and strips everything after the year
// (resolution tags, source tags, group names, etc.).
func cleanTitle(name string) (title string, year *int) {
	// Strip a leading [release-group] prefix before any other normalization.
	// "[ToonsHub] My Hero Academia" → "My Hero Academia". Done first so the
	// bracket contents don't leak into the year regex or the search query
	// passed to TMDB. Same regex shape the SQL dedup queries use, kept in
	// sync so library scan-time matching and post-hoc dedup agree.
	name = bracketPrefixRE.ReplaceAllString(name, "")

	// Normalise all common separators to dots so the year regex and
	// dot→space replacement work uniformly.
	name = strings.ReplaceAll(name, "_", ".")
	name = strings.ReplaceAll(name, " ", ".")

	// Prefer an explicitly-bracketed year over a bare 4-digit number anywhere
	// in the name. "Blade.Runner.2049.(2017)" must yield year=2017, not 2049
	// — the parenthesised form is an unambiguous tag, while 2049 is title
	// text. Falls back to the loose match (any leading separator) when no
	// bracketed year exists.
	m := parenYearRE.FindStringSubmatchIndex(name)
	if m == nil {
		m = yearRE.FindStringSubmatchIndex(name)
	}
	if m != nil {
		yearStr := name[m[2]:m[3]]
		if y, err := strconv.Atoi(yearStr); err == nil && y >= 1888 && y <= 2100 {
			yr := y
			year = &yr
			name = name[:m[0]] // drop year + everything after (quality tags, group, etc.)
		}
	}

	title = strings.ReplaceAll(name, ".", " ")
	// Some release tools HTML-escape the title in the filename (e.g. "Mike.&amp;.Nick…"),
	// which breaks TMDB matching. Unescape once so the search term looks natural.
	title = html.UnescapeString(title)
	title = strings.TrimSpace(title)
	if title == "" {
		title = "Unknown"
	}
	return title, year
}

// isShowLikeLibrary reports whether a library type is scanned as the
// show → season → episode hierarchy. Anime and cartoons share the shape
// with `show`; the library type only flips which metadata agent the
// enricher prefers (AniList primary for anime), not what the scanner
// builds. Used at the processFile routing site and by the orphan-heal
// gate so the two can't disagree about which libraries hold episodes.
func isShowLikeLibrary(libraryType string) bool {
	return libraryType == "show" || libraryType == "anime" || libraryType == "cartoons"
}

// fileTypeForLibrary maps library type to the media_item type used for top-level items.
func fileTypeForLibrary(libraryType string) string {
	switch libraryType {
	case "show", "anime", "cartoons":
		// Anime and cartoons are shows with episodes — same media-item
		// hierarchy as `show`. The library type only flips which agent
		// the enricher prefers (anime → AniList; cartoons → TMDB, same
		// as show), not the content shape.
		return "episode"
	case "music":
		return "track"
	case "photo":
		return "photo"
	case "audiobook":
		return "audiobook"
	case "podcast":
		return "podcast_episode"
	case "book", "manga":
		// Both routed through processBook → "book" type. Manga
		// inherits the same row shape; the library type alone is
		// what enables the manga-specific enrichment + reader
		// modes downstream.
		return "book"
	default:
		return "movie"
	}
}

// musicExtensions is the set of file extensions that are audio-only. Kept in
// sync with the audio subset of validExtensions. Lossless-vs-lossy is encoded
// separately in losslessExtensions so scanner/probe can flag the media_files
// row without re-inferring from the codec string.
var musicExtensions = map[string]bool{
	".mp3": true, ".m4a": true, ".aac": true, ".ogg": true, ".opus": true,
	".flac": true, ".wav": true, ".aif": true, ".aiff": true, ".alac": true,
	".wv": true, ".ape": true, ".tak": true,
	".dsf": true, ".dff": true,
}

// audiobookExtensions are audio containers that typically hold a whole
// book (m4b chaptered MP4) or episodic audio. The scanner routes
// these through processAudiobook when the library type is
// "audiobook" — outside that library they're just regular music
// files.
var audiobookExtensions = map[string]bool{
	".m4b": true, ".m4a": true, ".mp3": true, ".aac": true,
	".ogg": true, ".opus": true, ".flac": true,
}

func isAudiobookFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return audiobookExtensions[ext]
}

// losslessExtensions flags audio containers that are bit-perfect end-to-end.
// ALAC is usually inside .m4a, so the extension alone can't distinguish it —
// the probe step has to look at the codec field for .m4a files. Everything
// here is unambiguous by extension.
var losslessExtensions = map[string]bool{
	".flac": true, ".wav": true, ".aif": true, ".aiff": true, ".alac": true,
	".wv": true, ".ape": true, ".tak": true,
	".dsf": true, ".dff": true,
}

func isMediaFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return validExtensions[ext] || imageExtensions[ext] || bookExtensions[ext]
}

// isBookFile flags container formats handled by the book scanner. v2.1
// Stage 1 is CBZ-only; CBR + EPUB land once their parsers are picked.
func isBookFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return bookExtensions[ext]
}

func isImageFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return imageExtensions[ext]
}

func isMusicFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return musicExtensions[ext]
}

// shouldSkipDir returns true for directory names the scanner must not
// descend into. Two classes:
//
//   - OnScreen's own conventions: `.artwork` is the artwork storage tree
//     written by the artwork manager; not user media. `.dvr-originals` holds
//     DVR captures kept after post-processing — scanning it would file each
//     one as a second copy of its recording.
//   - OS / filesystem trash patterns: Samba's vfs_recycle puts SMB-deleted
//     content into `.recycle/<original>/` (and variants `#recycle`,
//     `.recycle.bin`); Windows SMB clients use `$RECYCLE.BIN`; the
//     freedesktop.org trash spec puts deleted-via-file-manager content
//     into `.Trash/`, `.Trash-1000/`, `.Trash-1000-1/`; Synology DSM
//     writes `@eaDir/` next to user files for thumb caches; Syncthing
//     versions go to `.stversions`; macOS-over-network uses
//     `.AppleDouble`; `lost+found` is ext4 fsck recovery space.
//
// All of these can contain what look like complete media trees (Samba
// recycle in particular preserves the full folder shape) and create
// zombie DB rows that bypass the dedupe pass because their file_path
// differs from the live tree. None should ever be scanned.
func shouldSkipDir(name string) bool {
	switch name {
	case ".artwork", ".dvr-originals",
		".recycle", "#recycle", ".recycle.bin",
		"$RECYCLE.BIN",
		"lost+found",
		".stversions",
		"@eaDir",
		".AppleDouble":
		return true
	}
	// Freedesktop trash spec: `.Trash`, `.Trash-NNN`, `.Trash-NNN-N`.
	return strings.HasPrefix(name, ".Trash")
}

// pathHasSkippedDir reports whether any ancestor directory of key (below root)
// is a skipped dir. A flat object listing has no directory entries to prune via
// SkipDir, so the remote walk applies the same trash/.artwork exclusions by
// inspecting each path segment between root and the filename.
func pathHasSkippedDir(key, root string) bool {
	rel := strings.TrimPrefix(filepath.ToSlash(key), strings.TrimRight(filepath.ToSlash(root), "/")+"/")
	segs := strings.Split(rel, "/")
	for _, seg := range segs[:max(0, len(segs)-1)] { // exclude the filename
		if seg != "" && shouldSkipDir(seg) {
			return true
		}
	}
	return false
}

// videoExtensions are the container formats routed through the video
// transcode pipeline — a proper subset of validExtensions. Kept
// separate from isMediaFile so the music-library scanner can ask
// "is this file a video?" without rejecting the audio branch.
var videoExtensions = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true,
	".mov": true, ".wmv": true, ".ts": true, ".m2ts": true,
	".webm": true,
}

func isVideoFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return videoExtensions[ext]
}

// isLosslessAudio classifies a music file as lossless or lossy. The extension
// alone is authoritative for most formats; .m4a is the one container that can
// hold either ALAC (lossless) or AAC (lossy), so the codec from ffprobe is the
// tiebreaker there. Codec passed in may be nil when ffprobe failed — in that
// case we fall back to the extension and conservatively call .m4a lossy.
func isLosslessAudio(path string, codec *string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	if losslessExtensions[ext] {
		return true
	}
	if ext == ".m4a" && codec != nil {
		c := strings.ToLower(*codec)
		return c == "alac"
	}
	return false
}

// badPosterPath reports whether a stored poster_path is stale and must be
// re-fetched. A path is stale if it is absolute, contains ".." traversal,
// or uses the legacy .artwork/ directory prefix.
func badPosterPath(p string) bool {
	slashed := filepath.ToSlash(p)
	// Windows drive-letter absolute (e.g. C:\...) — caught explicitly because
	// filepath.IsAbs on Linux won't flag it.
	if len(p) >= 3 && p[1] == ':' && (p[2] == '/' || p[2] == '\\') {
		return true
	}
	if filepath.IsAbs(p) || strings.HasPrefix(slashed, "/") || strings.HasPrefix(slashed, "../") {
		return true
	}
	// Legacy paths that used the .artwork/ directory need re-download.
	if strings.HasPrefix(slashed, ".artwork/") {
		return true
	}
	return false
}

// enrichCooldown gates TMDB retries for items whose previous lookup came up
// empty. Items with a recent attempt (less than this ago) are skipped so a
// junk release title or a truly obscure item can't burn API quota on every
// scan. 7 days is long enough to meaningfully reduce traffic and short enough
// that a title fix or TMDB data addition is picked up within a week.
const enrichCooldown = 7 * 24 * time.Hour

// shouldEnrich decides whether to queue an item for metadata enrichment.
// New items always go through. Existing items are only re-queued when a field
// the enricher should fill is still missing (itemNeedsEnrich) AND the last
// attempt was either never made or happened more than enrichCooldown ago.
func (s *Scanner) shouldEnrich(ctx context.Context, item *media.Item, isNew bool) bool {
	if isNew {
		return true
	}
	if !itemNeedsEnrich(item) && !s.parentNeedsEnrich(ctx, item) {
		return false
	}
	attempted, err := s.media.GetEnrichAttemptedAt(ctx, item.ID)
	if err != nil || attempted == nil {
		return true
	}
	return time.Since(*attempted) >= enrichCooldown
}

// itemNeedsEnrich reports whether a media item still needs metadata enrichment.
// Episodes use ThumbPath (not PosterPath), so checking only PosterPath would
// cause episodes to be re-enriched on every scan.
func itemNeedsEnrich(item *media.Item) bool {
	switch item.Type {
	case "photo":
		return false
	case "episode":
		// A multi-episode item still titled with the scanner's default
		// ("Episodes 1–2") has not been enriched for its range yet — a
		// rescan just found the range on an item enriched as a single
		// episode (see applyEpisodeRange).
		if hasRangeDefaultTitle(item) {
			return true
		}
		if item.ThumbPath != nil {
			return badPosterPath(*item.ThumbPath)
		}
		// No thumb yet — but if the item already has a summary it was enriched
		// successfully (just no artwork available). Don't re-enrich.
		return item.Summary == nil
	default:
		if item.PosterPath == nil {
			return true
		}
		if badPosterPath(*item.PosterPath) {
			return true
		}
		// Once the item has a poster, consider it enriched. Content rating is
		// nice-to-have for parental filters, but TMDB legitimately has no rating
		// for some titles; retriggering enrichment every scan just to hunt for
		// a rating burns quota and can trip rate limits. A separate backfill
		// pass can be added later if content ratings become mandatory.
		return false
	}
}

// parentNeedsEnrich walks up the parent chain and returns true if any ancestor
// is missing a poster. This ensures episodes trigger re-enrichment of their
// parent show/season when artwork is absent. The parents are read through the
// scan's parent cache (parentItem): every file under one show or album asks
// about the same two rows.
func (s *Scanner) parentNeedsEnrich(ctx context.Context, item *media.Item) bool {
	switch item.Type {
	case "episode":
		if item.ParentID == nil {
			return false
		}
		// Check season.
		season, err := s.parentItem(ctx, *item.ParentID)
		if err != nil || season == nil {
			return false
		}
		if season.PosterPath == nil {
			return true
		}
		// Check show.
		if season.ParentID == nil {
			return false
		}
		show, err := s.parentItem(ctx, *season.ParentID)
		if err != nil || show == nil {
			return false
		}
		return show.PosterPath == nil

	case "track":
		if item.ParentID == nil {
			return false
		}
		// Check album.
		album, err := s.parentItem(ctx, *item.ParentID)
		if err != nil || album == nil {
			return false
		}
		if album.PosterPath == nil {
			return true
		}
		// Check artist.
		if album.ParentID == nil {
			return false
		}
		artist, err := s.parentItem(ctx, *album.ParentID)
		if err != nil || artist == nil {
			return false
		}
		return artist.PosterPath == nil
	}
	return false
}

// restoreItem brings back the item of a file that had gone missing, with the
// items above it. displaced: something else has its place by now, a new item of
// the same title or a new episode of the same number, and there can't be two. On
// an error the file stays missing, for the next scan.
func (s *Scanner) restoreItem(ctx context.Context, path string, f *media.File) (displaced bool, err error) {
	err = s.media.RestoreItemAncestry(ctx, f.MediaItemID)
	if errors.Is(err, media.ErrConflict) {
		s.logger.InfoContext(ctx, "a file is back, but something else has the place of its item; filing it by its name",
			"path", path, "item_id", f.MediaItemID, "err", err)
		return true, nil
	}
	return false, err
}

// markReplacedFiles is what a directory scan does about files that are gone: of
// the items it has touched, it looks for versions that aren't there any more. That
// is the old file when a better copy of a film has come. It would still be offered
// otherwise, and perhaps be the one to play, until the next full scan.
func (s *Scanner) markReplacedFiles(ctx context.Context, seenPaths []string, items []uuid.UUID, roots []string) {
	versions, err := s.media.ListVersions(ctx, items)
	if err != nil {
		s.logger.WarnContext(ctx, "look for replaced files failed", "err", err)
		return
	}
	seen := make(map[string]struct{}, len(seenPaths))
	for _, p := range seenPaths {
		seen[p] = struct{}{}
	}
	for _, f := range versions {
		if _, ok := seen[f.FilePath]; ok || !s.fileGone(ctx, f.FilePath, roots) {
			continue
		}
		if err := s.media.MarkMissing(ctx, f.ID); err != nil {
			s.logger.WarnContext(ctx, "mark replaced file missing failed", "file_id", f.ID, "path", f.FilePath, "err", err)
			continue
		}
		s.logger.InfoContext(ctx, "a version of an item is gone; marked it missing",
			"file_id", f.ID, "path", f.FilePath, "item_id", f.MediaItemID)
	}
}

// markOrphanedFiles takes the library's DB-active files (active, as listed
// once the file pass finished) that were not seen during the current scan
// pass out of the library, and hides the items that have no other file.
//
// A file that should be in the library's folders is missing. It may only be
// away, with its drive or mount, so its row stays for the grace period
// (PromoteExpiredMissing), and when it is found again, its item is back with
// the watch progress and all edits. A file outside the folders is one because
// they were changed. It is deleted: the row would keep the file from another
// library that has the folder now.
func (s *Scanner) markOrphanedFiles(ctx context.Context, seenPaths []string, active []media.FileRef, roots []string) {
	seen := make(map[string]struct{}, len(seenPaths))
	for _, p := range seenPaths {
		seen[p] = struct{}{}
	}

	affected := map[uuid.UUID]struct{}{}
	for _, f := range active {
		if _, ok := seen[f.FilePath]; !ok {
			missing, retire := s.isAllowedPath(f.FilePath, roots), s.media.DeleteFile
			if missing {
				retire = s.media.MarkMissing
			}
			if err := retire(ctx, f.ID); err != nil {
				s.logger.WarnContext(ctx, "take orphaned file out of the library",
					"file_id", f.ID, "path", f.FilePath, "missing", missing, "err", err)
			} else {
				s.logger.InfoContext(ctx, "took orphaned file out of the library",
					"file_id", f.ID, "path", f.FilePath, "missing", missing)
				affected[f.MediaItemID] = struct{}{}
			}
		}
	}

	// Cascade: soft-delete parent items with no file left that is there.
	for itemID := range affected {
		if err := s.media.SoftDeleteItemIfEmpty(ctx, itemID); err != nil {
			s.logger.WarnContext(ctx, "soft-delete empty item after orphan removal",
				"item_id", itemID, "err", err)
		}
	}
}
