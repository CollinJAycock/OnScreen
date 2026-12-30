// Package media contains pure business logic for media item and file management.
package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"github.com/onscreen/onscreen/internal/itemlabel"
)

// newDiacriticStripper returns a transformer that folds characters to their
// NFD form and removes the combining marks, so "Beyoncé" and "Beyonce"
// normalize to the same key. A new transformer is returned per call because
// transform.Chain keeps internal buffers that aren't safe for concurrent
// use. Kept in sync with the SQL unaccent() extension used by dedupe queries.
func newDiacriticStripper() transform.Transformer {
	return transform.Chain(
		norm.NFD,
		runes.Remove(runes.In(unicode.Mn)),
		norm.NFC,
	)
}

var (
	ErrNotFound = errors.New("media not found")
	ErrConflict = errors.New("media already exists")
)

// Item is the domain model for a media item (movie, show, season, episode, etc.)
type Item struct {
	ID             uuid.UUID
	LibraryID      uuid.UUID
	Type           string
	Title          string
	SortTitle      string
	OriginalTitle  *string
	Year           *int
	Summary        *string
	Tagline        *string
	Rating         *float64
	AudienceRating *float64
	ContentRating  *string
	DurationMS     *int64
	Genres         []string
	Tags           []string

	// External IDs. MusicBrainzID is the "primary" MBID for the row's type:
	// recording MBID on tracks, release MBID on albums, artist MBID on
	// artists. The more specific cross-reference MBIDs below fill in the
	// context a track needs (which release / release group / album-artist
	// this track came from).
	TMDBID                    *int
	TVDBID                    *int
	IMDBID                    *string
	MusicBrainzID             *uuid.UUID
	MusicBrainzReleaseID      *uuid.UUID
	MusicBrainzReleaseGroupID *uuid.UUID
	MusicBrainzArtistID       *uuid.UUID
	MusicBrainzAlbumArtistID  *uuid.UUID

	// Hierarchy. DiscNumber is set on tracks only: with Index it is the
	// track's position in its album. nil reads as disc 1 (see TrackDisc).
	ParentID   *uuid.UUID
	Index      *int
	DiscNumber *int
	// IndexEnd is set on an episode whose file holds several episodes:
	// "S01E01-E02" is one item with Index 1, IndexEnd 2. nil for a single
	// episode and every other type.
	IndexEnd *int
	// EpisodeOrder is a show's own episode order (EpisodeOrderAired /
	// EpisodeOrderDVD / EpisodeOrderAbsolute); nil follows the library.
	// Read by GetMediaItem only.
	EpisodeOrder *string

	// Artwork (paths relative to the media file)
	PosterPath *string
	FanartPath *string
	ThumbPath  *string
	// Extra artwork (migration 00049): a transparent clear logo, a wide
	// banner and disc / CD art. Read by GetMediaItem only.
	LogoPath    *string
	BannerPath  *string
	DiscArtPath *string

	// Music-specific. DiscTotal/TrackTotal describe the containing album;
	// OriginalYear is the work's first-release year distinct from Year (the
	// reissue year); Compilation flags various-artists albums; ReleaseType
	// is the MusicBrainz vocabulary (album/single/ep/live/soundtrack/…).
	DiscTotal    *int
	TrackTotal   *int
	OriginalYear *int
	Compilation  bool
	ReleaseType  *string

	// Anime-native external IDs and per-row subtype.
	//
	// AniListID / MalID identify the row on AniList and MyAnimeList. The
	// scanner records them when the show / movie was matched via the
	// AniList agent (anime libraries) so the read side can deep-link back
	// to either tracker without a second lookup.
	//
	// Kind is the per-row subtype within `episode` — one of `episode`,
	// `ova`, `ona`, `special`, `movie`. Anime conventions use Specials
	// folders + filename markers (e.g. `S00E01`, `OVA1`, `[Special]`)
	// that the scanner detects via DetectEpisodeKind. UI surfaces this
	// as a badge on episode lists. Nil = ordinary episode.
	AniListID *int
	MalID     *int
	Kind      *string

	// FranchiseID groups anime cours that share an AniList relations
	// component (PREQUEL / SEQUEL / PARENT edges, TV / TV_SHORT only).
	// Set by the show enricher to the smallest AniList ID in the
	// connected subgraph as a stable franchise key. Read-side surfaces
	// it as an optional "Group by franchise" UI affordance — collapsing
	// is the user's choice rather than mandatory, since whether
	// `Sailor Moon SuperS` should fold into `Sailor Moon` is taste.
	FranchiseID *int

	// ReadingDirection: "ltr" | "rtl" | "ttb". Manga / book reader
	// page-flip direction. Populated by the manga enricher from
	// AniList countryOfOrigin; nil falls back to the reader's
	// library-type default (manga → rtl, everything else → ltr).
	ReadingDirection *string

	// LockedFields names the metadata fields an admin set by hand
	// (media_items.locked_fields, see LockableFields): automatic metadata
	// writes leave them as they are. Filled by GetItem and EditItemMetadata;
	// nil from the narrower list queries.
	LockedFields []string

	OriginallyAvailableAt *time.Time
	CreatedAt             time.Time
	UpdatedAt             time.Time
	DeletedAt             *time.Time
}

// Integrity verdict values for File.IntegrityStatus, mirroring the
// media_files_integrity_status_check constraint (migration 00018). Written
// by the integrity probe (scanner.CheckIntegrity via the integrity_probe
// scheduler task), read by the play-decision path.
const (
	IntegrityUnchecked = "unchecked"
	IntegrityOK        = "ok"
	IntegrityDamaged   = "damaged"
)

// File represents one physical media file attached to an Item.
// An Item may have multiple Files (multi-version, ADR-031).
type File struct {
	ID          uuid.UUID
	MediaItemID uuid.UUID
	FilePath    string
	FileSize    int64
	Container   *string
	VideoCodec  *string
	AudioCodec  *string
	ResolutionW *int
	ResolutionH *int
	Bitrate     *int64
	// HDRType is the dynamic range a player has to handle: "hdr10", "hlg",
	// "dolby_vision" (profile 5 only — no base layer anything else can show)
	// or nil for SDR. A Dolby Vision file with a compatible base layer reads
	// as that base layer; DVProfile records the Dolby Vision side.
	HDRType *string
	// DVProfile is the profile from the file's Dolby Vision configuration
	// record (5, 7, 8, ...), nil when it has none. It comes from the
	// container and can claim Dolby Vision the video doesn't carry.
	DVProfile *int
	FrameRate *float64
	// Edition is the label the file's name gives it ("Director's Cut",
	// "Extended", Jellyfin's "1080p" version suffix), nil when it gives none.
	// A label only — files still group into items by title and year.
	Edition *string
	// PartIndex is the 1-based part number of a stacked rip ("cd1",
	// "part2", "-b"), nil for an ordinary file. Whether a file actually plays
	// as part of a multi-part sequence is decided by Stack, which needs at
	// least two parts; a lone "cd1" plays like any other file.
	PartIndex       *int
	AudioStreams    []byte // JSONB
	SubtitleStreams []byte // JSONB
	Chapters        []byte // JSONB
	FileHash        *string
	DurationMS      *int64
	// Audiophile fields. Populated for music (and present on the first audio
	// stream of video files as well). Lossless is a scanner-derived flag
	// covering the FLAC/ALAC/WAV/DSD/etc. family; clients gate silent
	// transcoding on it.
	BitDepth *int
	// VideoBitDepth is the primary video stream's bit depth (8/10/12), derived
	// from pix_fmt at scan time. Distinct from BitDepth (audio). Drives the
	// 10-bit play decision (HEVC Main 10 / H.264 Hi10P).
	VideoBitDepth *int
	// VideoProfile / VideoLevel are the primary video stream's codec profile
	// ("High", "Main 10") and raw level number as ffprobe reports them (H.264
	// 41 = 4.1, HEVC 153 = 5.1, AV1 seq_level_idx 13 = 5.1; see
	// transcode.VideoLevelTenths). nil until the file is (re)probed, and for a
	// profile or level ffprobe doesn't know. Drives the profile/level check of
	// the play decision (h264Profile / hevcLevel / … capability keys).
	VideoProfile        *string
	VideoLevel          *int
	SampleRate          *int
	ChannelLayout       *string
	Lossless            *bool
	ReplayGainTrackGain *float64
	ReplayGainTrackPeak *float64
	ReplayGainAlbumGain *float64
	ReplayGainAlbumPeak *float64
	// ReplayGainSource says where the ReplayGain values came from:
	// ReplayGainFromTags (the file's own tags) or ReplayGainAnalyzed (the
	// loudness_analysis task's EBU R128 measurement); nil when the file has
	// none. Tag values are never overwritten by an analysis.
	ReplayGainSource *string
	Status           string // "active" | "missing" | "deleted"
	MissingSince     *time.Time
	ScannedAt        time.Time
	CreatedAt        time.Time
	// IntegrityStatus is the verdict of the opt-in deep-decode probe (the
	// "integrity_probe" scheduler task): "unchecked" until the probe runs,
	// then "ok" or "damaged". Damaged makes Decide return DecisionDamaged and
	// transcode-start refuse with FILE_DAMAGED. The scanner resets it to
	// "unchecked" whenever it re-writes technical metadata (file content
	// changed on disk), so a replaced release gets re-verified.
	IntegrityStatus string
	// IntegrityCheckedAt is when the probe last ran; nil while unchecked.
	IntegrityCheckedAt *time.Time
	// IntegrityDetail is the human-readable failure summary behind a
	// "damaged" verdict (offset, frames decoded, first decoder error);
	// nil otherwise. Admin-facing.
	IntegrityDetail *string
}

// FileScanSnapshot is the narrow slice of a media_files row the scanner's
// unchanged-file decision reads (ListFileScanSnapshots): enough for the
// mtime + size skip, the hash fast path and the heal checks, without the
// JSONB stream columns. AsFile turns it into a File carrying only these
// fields, for the code paths that take a *File.
type FileScanSnapshot struct {
	ID          uuid.UUID
	MediaItemID uuid.UUID
	FilePath    string
	FileSize    int64
	FileHash    *string
	Status      string
	ScannedAt   time.Time
	DurationMS  *int64
	HDRType     *string
	DVProfile   *int
	Edition     *string
	PartIndex   *int
	// CreditsScanned reports whether the file's featured-artist credits
	// have been read (track_credit_scans).
	CreditsScanned bool
	// Probed reports whether the scan's probe recorded a stream or picture
	// size (video_codec, audio_codec or resolution_w). A file whose probe
	// failed was stored with minimal metadata and has none.
	Probed bool
}

// AsFile returns a File holding the snapshot's fields; every other field is
// zero. The File is a new value, so a heal that records what it wrote by
// reassigning a field changes the File, not the snapshot.
func (s FileScanSnapshot) AsFile() *File {
	return &File{
		ID:          s.ID,
		MediaItemID: s.MediaItemID,
		FilePath:    s.FilePath,
		FileSize:    s.FileSize,
		FileHash:    s.FileHash,
		Status:      s.Status,
		ScannedAt:   s.ScannedAt,
		DurationMS:  s.DurationMS,
		HDRType:     s.HDRType,
		DVProfile:   s.DVProfile,
		Edition:     s.Edition,
		PartIndex:   s.PartIndex,
	}
}

// FileRef identifies an active file for orphan detection
// (ListActiveFileRefs).
type FileRef struct {
	ID          uuid.UUID
	MediaItemID uuid.UUID
	FilePath    string
}

// FilterParams holds optional filter/sort parameters for listing items.
type FilterParams struct {
	Genre         *string
	YearMin       *int
	YearMax       *int
	RatingMin     *float64
	MaxRatingRank *int             // content_rating_rank() ceiling for parental filtering
	Labels        itemlabel.Filter // viewer's label restriction; zero = none
	Sort          string           // title, year, rating, created_at, taken_at, artist (the parent's title)
	SortAsc       bool
	// Watch narrows to the caller's watch bucket — "unwatched",
	// "in_progress" or "watched" (see media_watch_bucket, migration 00023);
	// empty = no watch filter. WatchUserID is whose watch state is read and
	// is required whenever Watch is set.
	Watch       string
	WatchUserID uuid.UUID
}

// DuplicatePair identifies a duplicate top-level item that should be merged
// into a survivor. Both IDs are media_item ids.
type DuplicatePair struct {
	LoserID    uuid.UUID
	SurvivorID uuid.UUID
}

// GenreCount is one row of a genre-browse aggregation: a genre name plus the
// number of root-type items (movies, shows, artists) that carry it.
type GenreCount struct {
	Genre string
	Count int64
}

// YearCount is one row of a year-browse aggregation.
type YearCount struct {
	Year  int32
	Count int64
}

// LetterIndex is one letter of a title-sorted listing's A-Z jump index:
// the items whose sort title starts with Letter ("#" for anything but
// A-Z) and the 0-based rows of the listing where they start and end.
type LetterIndex struct {
	Letter   string
	FirstRow int64
	LastRow  int64
	Count    int64
}

// ListPosition is an item's 0-based row in a library listing and the
// listing's total, for a client to load the page around the item.
type ListPosition struct {
	Offset int64
	Total  int64
}

// ArtPathsItem is the narrow projection the dangling-artwork verification
// sweep walks: just enough to resolve each claimed artwork path on disk.
// Deliberately not a full Item — the sweep touches every art-bearing
// movie/show row and only ever stats paths.
type ArtPathsItem struct {
	ID uuid.UUID
	// LibraryID picks the roots the stored (library-relative) paths
	// resolve against.
	LibraryID  uuid.UUID
	Type       string
	PosterPath *string
	FanartPath *string
}

// ArtBackfillItem is one entry in the scheduled missing-art backfill's pool.
type ArtBackfillItem struct {
	ID    uuid.UUID
	Title string
}

// Querier defines the DB operations this service needs.
type Querier interface {
	GetMediaItem(ctx context.Context, id uuid.UUID) (Item, error)
	GetMediaItemByTMDBID(ctx context.Context, libraryID uuid.UUID, tmdbID int) (Item, error)
	ListMediaItems(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32) ([]Item, error)
	ListMediaItemsMissingArt(ctx context.Context, limit int32) ([]Item, error)
	// ListMediaItemsMissingArtDue is the scheduled backfill's pool: no
	// poster, last enrichment attempt older than retryAfter (or never),
	// least recently attempted first.
	ListMediaItemsMissingArtDue(ctx context.Context, limit int32, retryAfter time.Duration) ([]ArtBackfillItem, error)
	// ListMusicToLookUp is the pool of the scheduled lookup of albums and artists, and
	// how many are in it over the limit.
	ListMusicToLookUp(ctx context.Context, limit int32, retryAfter time.Duration) (ids []uuid.UUID, all int, err error)
	CountMediaItemsMissingArt(ctx context.Context) (int32, error)
	ListTopLevelItemsWithArt(ctx context.Context, afterID uuid.UUID, limit int32) ([]ArtPathsItem, error)
	ClearMediaItemArtPaths(ctx context.Context, id uuid.UUID, clearPoster, clearFanart bool) error
	MoveMediaItemArt(ctx context.Context, id uuid.UUID, to ArtPaths) error
	TouchItemsWithArt(ctx context.Context, libraryID uuid.UUID, pictures []ReplacedPicture) (int64, error)
	CountUnmatchedTopLevelItems(ctx context.Context) (int32, error)
	ListMediaItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32, f FilterParams) ([]Item, error)
	ListMediaItemChildren(ctx context.Context, parentID uuid.UUID) ([]Item, error)
	CreateMediaItem(ctx context.Context, p CreateItemParams) (Item, error)
	UpdateMediaItemMetadata(ctx context.Context, p UpdateItemMetadataParams) (Item, error)
	// EditMediaItemMetadata is an admin's manual edit: it writes the named
	// fields, locks them, and drops the unlocked names from the lock set.
	EditMediaItemMetadata(ctx context.Context, p EditItemMetadataParams) (Item, error)
	UpdateMediaItemLyrics(ctx context.Context, id uuid.UUID, plain, synced *string) error
	// FillTrackPosition sets a track's index / disc_number, or a multi-file
	// audiobook chapter's index, where they are NULL, leaving stored values
	// alone. Reports whether the row changed.
	FillTrackPosition(ctx context.Context, id uuid.UUID, index, disc *int) (bool, error)
	SetTrackNumber(ctx context.Context, id uuid.UUID, number, disc *int) error
	SetYearAndGenres(ctx context.Context, id uuid.UUID, year *int, genres []string) error
	SetTagValues(ctx context.Context, id uuid.UUID, v TagValues) error
	SetArtistMusicBrainzID(ctx context.Context, id, mbid uuid.UUID) (bool, error)
	// ListFoldedTrackItemIDs lists the tracks in a library that hold two or
	// more active files.
	ListFoldedTrackItemIDs(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
	// UpdateMediaItemTitle rewrites only an item's title and sort title,
	// leaving the fields UpdateMediaItemMetadata would overwrite alone.
	UpdateMediaItemTitle(ctx context.Context, id uuid.UUID, title, sortTitle string) error
	// UpdateMediaItemDuration and UpdateMediaItemPosterPath set one column
	// each, for the same reason.
	UpdateMediaItemDuration(ctx context.Context, id uuid.UUID, durationMS int64) error
	UpdateMediaItemPosterPath(ctx context.Context, id uuid.UUID, posterPath string) error
	UpdateMediaItemTakenAt(ctx context.Context, id uuid.UUID, takenAt time.Time) error
	// GetTrackDiscNumber reads a track's stored disc (nil: none stored).
	GetTrackDiscNumber(ctx context.Context, id uuid.UUID) (*int, error)
	SetMediaItemKind(ctx context.Context, id uuid.UUID, kind string) error
	// SetEpisodeIndexEnd records the last episode of a multi-episode file
	// (nil: a single episode). Reports whether the row changed.
	SetEpisodeIndexEnd(ctx context.Context, id uuid.UUID, indexEnd *int) (bool, error)
	// SetShowEpisodeOrder sets or (nil) clears a show's own episode order.
	// Reports whether a live show was updated.
	SetShowEpisodeOrder(ctx context.Context, id uuid.UUID, order *string) (bool, error)
	// ListShowsFollowingLibraryEpisodeOrder lists a library's shows with no
	// episode order of their own.
	ListShowsFollowingLibraryEpisodeOrder(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
	SoftDeleteMediaItem(ctx context.Context, id uuid.UUID) error
	SoftDeleteMediaItemIfAllFilesDeleted(ctx context.Context, id uuid.UUID) error
	// PurgeExpiredMissingFiles atomically hard-deletes fileIDs and soft-deletes
	// any of itemIDs left with no surviving files, in one statement. Returns the
	// number of files deleted.
	PurgeExpiredMissingFiles(ctx context.Context, fileIDs, itemIDs []uuid.UUID) (int64, error)
	RestoreMediaItemAncestry(ctx context.Context, id uuid.UUID) error
	CountMediaItems(ctx context.Context, libraryID uuid.UUID, itemType string) (int64, error)
	CountMediaItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, f FilterParams) (int64, error)
	ListMediaItemLetters(ctx context.Context, libraryID uuid.UUID, itemType string, f FilterParams) ([]LetterIndex, error)
	// MediaItemPosition / MediaItemPositionFiltered are itemID's row in
	// ListMediaItems / ListMediaItemsFiltered with the same arguments, and
	// that listing's total. ErrNotFound when the item is not in it.
	MediaItemPosition(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID) (ListPosition, error)
	MediaItemPositionFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID, f FilterParams) (ListPosition, error)
	ListDistinctGenres(ctx context.Context, libraryID uuid.UUID) ([]string, error)
	ListGenresWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]GenreCount, error)
	ListYearsWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]YearCount, error)
	SearchMediaItems(ctx context.Context, libraryID uuid.UUID, query string, limit int32) ([]Item, error)
	FindTopLevelItemByTitleYear(ctx context.Context, libraryID uuid.UUID, itemType, title string, year *int) (*Item, error)
	FindTopLevelItemsByTitleFlexible(ctx context.Context, libraryID uuid.UUID, itemType, title string) ([]Item, error)
	// ListShowsInFolder returns the live shows that have active files below a
	// folder, with these files, the show with the oldest one first.
	ListShowsInFolder(ctx context.Context, libraryID uuid.UUID, folderPrefix string) ([]ShowFiles, error)
	ListDuplicateTopLevelItems(ctx context.Context, itemType string, libraryID *uuid.UUID) ([]DuplicatePair, error)
	ListDuplicateChildItems(ctx context.Context, itemType string, parentID *uuid.UUID) ([]DuplicatePair, error)
	ListLibraryAudiobookDuplicates(ctx context.Context, libraryID uuid.UUID) ([]DuplicatePair, error)
	ListPhantomAudiobooks(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
	// RestoreMergedAudiobooks restores books the old author-name dedupe
	// merged away, returning each restored book's author.
	RestoreMergedAudiobooks(ctx context.Context, libraryID uuid.UUID) ([]string, error)
	// ForceReimportAudiobookFiles makes the next scan re-import the files of
	// these authors' live audiobooks; returns how many files.
	ForceReimportAudiobookFiles(ctx context.Context, libraryID uuid.UUID, authors []string) (int64, error)
	ListEmptyBookAuthors(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
	ListCollabArtistMerges(ctx context.Context, libraryID *uuid.UUID) ([]DuplicatePair, error)
	ReparentMediaItem(ctx context.Context, id uuid.UUID, newParent *uuid.UUID) error
	ReparentMediaFilesByItem(ctx context.Context, fromItemID, toItemID uuid.UUID) error

	GetMediaFile(ctx context.Context, id uuid.UUID) (File, error)
	GetMediaFileByPath(ctx context.Context, path string) (File, error)
	// ListFilesWithHash returns the files of a library with this content; of
	// each only the ID, MediaItemID, FilePath and Status. Those whose path ends
	// with pathEnd come first.
	ListFilesWithHash(ctx context.Context, libraryID uuid.UUID, hash, pathEnd string) ([]File, error)
	MoveMissingFile(ctx context.Context, id uuid.UUID, oldPath, newPath string) (File, error)
	ListRememberedItems(ctx context.Context, libraryID uuid.UUID) ([]RememberedItem, error)
	ListVersionsOfItems(ctx context.Context, itemIDs []uuid.UUID) ([]FileRef, error)
	ListShowFiles(ctx context.Context, libraryID uuid.UUID) ([]ShowFiles, error)
	ListItemsWithSeveralFiles(ctx context.Context, libraryID uuid.UUID) ([]ItemFiles, error)
	ListAlbumSongs(ctx context.Context, albums []uuid.UUID) ([]AlbumTrack, error)
	// ListAlbumsWithSongs returns the live albums that have songs with these titles, and
	// those of the artist, without their Songs.
	ListAlbumsWithSongs(ctx context.Context, libraryID uuid.UUID, artist, title string, titles []string) ([]KnownAlbum, error)
	// ListKnownFiles returns those of the files that are known. The value says whether the
	// item had another file before that is missing now.
	ListKnownFiles(ctx context.Context, paths []string) (map[string]bool, error)
	ListUnevenAlbums(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error)
	ListAlbumsDatedLikeAnother(ctx context.Context, libraryID uuid.UUID) ([]AlbumPair, error)
	RemeasureAlbumsOf(ctx context.Context, paths []string) error
	LeaveEventCollections(ctx context.Context, itemID uuid.UUID, events []string) error
	// MoveEpisode puts an episode in a season of another show, without the
	// metadata it had from the old one.
	MoveEpisode(ctx context.Context, id, seasonID uuid.UUID, title string) error
	// RefileMusicItem gives a song or an album the title, the place and the MusicBrainz IDs
	// of p. RenameArtist does it for an artist, without what was looked up for the old
	// name; false if it isn't the artist's to give.
	RefileMusicItem(ctx context.Context, id uuid.UUID, p CreateItemParams) error
	RenameArtist(ctx context.Context, id uuid.UUID, p CreateItemParams) (bool, error)
	// RefileBookItem does it for an audiobook, one of its chapters, its series or its
	// author. A chapter gets the number of p in another book.
	RefileBookItem(ctx context.Context, id uuid.UUID, p CreateItemParams) error
	// IsBookRenamed reports whether a newer audiobook, author or series is only there
	// because the files of an older one get another place one after the other.
	IsBookRenamed(ctx context.Context, older, newer uuid.UUID) (bool, error)
	// MoveListening moves what the users have heard of an item, and their bookmarks in it,
	// to another one.
	MoveListening(ctx context.Context, from, to uuid.UUID) error
	// ListFilePathsBelow lists the active files of an item and of those below it.
	ListFilePathsBelow(ctx context.Context, itemID uuid.UUID) ([]string, error)
	// IsArtistRenamed reports whether a newer artist is only there because the songs of an
	// older one got that name one after the other.
	IsArtistRenamed(ctx context.Context, older, newer uuid.UUID) (bool, error)
	ListRetitledArtists(ctx context.Context, libraryID uuid.UUID) ([]RetitledArtist, error)
	// ListTitlesInFolder returns the live films, shows and books with active files
	// below a folder. ListSharedArt returns the titles that have a picture in common.
	ListTitlesInFolder(ctx context.Context, libraryID uuid.UUID, folderPrefix string) ([]FolderTitle, error)
	ListSharedArt(ctx context.Context) ([]SharedArt, error)
	// ListItemFilePaths returns the live items of one type at the top of a
	// library; of each only the ID, Type, TMDBID and FilePaths.
	ListItemFilePaths(ctx context.Context, libraryID uuid.UUID, itemType string) ([]RememberedItem, error)
	ListMediaFilesForItem(ctx context.Context, itemID uuid.UUID) ([]File, error)
	CreateMediaFile(ctx context.Context, p CreateFileParams) (File, error)
	UpdateMediaFilePath(ctx context.Context, id uuid.UUID, newPath string) error
	MarkMediaFileMissing(ctx context.Context, id uuid.UUID) error
	MarkMediaFileActive(ctx context.Context, id uuid.UUID) error
	ClearMediaFileScannedAt(ctx context.Context, id uuid.UUID) error
	HardDeleteMediaFile(ctx context.Context, id uuid.UUID) (int64, error)
	UpdateMediaFileItemID(ctx context.Context, id uuid.UUID, itemID uuid.UUID) error
	// UpdateMediaFileTechnicalMetadata stores what a scan read from the file:
	// its size, content hash (p.FileHash as given, nil clears it) and streams.
	UpdateMediaFileTechnicalMetadata(ctx context.Context, id uuid.UUID, p CreateFileParams) error
	UpdateMediaFileSize(ctx context.Context, id uuid.UUID, size int64) error
	UpdateMediaFileDynamicRange(ctx context.Context, id uuid.UUID, hdrType *string, dvProfile *int) error
	UpdateMediaFileNaming(ctx context.Context, id uuid.UUID, edition *string, partIndex *int) error
	UpdateMediaFileReplayGain(ctx context.Context, id uuid.UUID, rg ReplayGain) error
	UpdateMediaFileIntegrity(ctx context.Context, id uuid.UUID, status string, detail *string) error
	ListFilesForIntegrityCheck(ctx context.Context, libraryID *uuid.UUID, limit int32) ([]File, error)
	CountFilesForIntegrityCheck(ctx context.Context, libraryID *uuid.UUID) (int64, error)
	ListMissingFilesOlderThan(ctx context.Context, libraryID uuid.UUID, before time.Time) ([]File, error)
	ListActiveFilesForLibrary(ctx context.Context, libraryID uuid.UUID) ([]File, error)
	ListFileScanSnapshotsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]FileScanSnapshot, error)
	ListActiveFileRefsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]FileRef, error)
	GetMediaItemEnrichAttemptedAt(ctx context.Context, id uuid.UUID) (*time.Time, error)
	TouchMediaItemEnrichAttempt(ctx context.Context, id uuid.UUID) error
	ClearMediaItemEnrichAttempt(ctx context.Context, id uuid.UUID) error
	SoftDeleteItemsWithNoActiveFiles(ctx context.Context, libraryID uuid.UUID) error
	SoftDeleteEmptyContainerItems(ctx context.Context, libraryID uuid.UUID) error
	// The *In variants limit a pass to a scope: the given items and their
	// ancestors (what a directory scan touched).
	SoftDeleteItemsWithNoActiveFilesIn(ctx context.Context, libraryID uuid.UUID, itemIDs []uuid.UUID) error
	SoftDeleteEmptyContainerItemsIn(ctx context.Context, libraryID uuid.UUID, itemIDs []uuid.UUID) error
	ListDuplicateTopLevelItemsIn(ctx context.Context, itemType string, libraryID uuid.UUID, itemIDs []uuid.UUID) ([]DuplicatePair, error)
	ListScopeAncestors(ctx context.Context, libraryID uuid.UUID, itemType string, itemIDs []uuid.UUID) ([]uuid.UUID, error)

	// Event-folder collections — auto-created by the home_video scanner
	// when files live under a non-root folder. UpsertEventCollection is
	// keyed on (library_id, name) per the partial unique index from
	// migration 00071. AddItemToCollection is idempotent (ON CONFLICT
	// DO NOTHING in the underlying query — re-scans don't dupe).
	UpsertEventCollection(ctx context.Context, libraryID uuid.UUID, name string) (uuid.UUID, error)
	AddItemToCollection(ctx context.Context, collectionID, mediaItemID uuid.UUID) error
	ListEventCollectionsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]EventCollection, error)

	UpsertPhotoMetadata(ctx context.Context, p PhotoMetadataParams) error
	GetPhotoMetadata(ctx context.Context, itemID uuid.UUID) (*PhotoMetadata, error)
	ListPhotosByLibrary(ctx context.Context, p ListPhotosParams) ([]PhotoListItem, error)
	CountPhotosByLibrary(ctx context.Context, p ListPhotosParams) (int64, error)
	ListPhotoTimelineBuckets(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) ([]PhotoTimelineBucket, error)
	ListPhotoMapPoints(ctx context.Context, p ListPhotoMapPointsParams) ([]PhotoMapPoint, error)
	CountPhotoMapPoints(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) (int64, error)

	// DVR recordings, and the library items they are filed under (see Recording).
	GetRecordingByFile(ctx context.Context, path string) (Recording, error)
	ListRecordingFiles(ctx context.Context, libraryID uuid.UUID) ([]RecordingFile, error)
	MoveRecordingFile(ctx context.Context, fileID, itemID uuid.UUID) error
	RenameRecordingItem(ctx context.Context, itemID uuid.UUID, itemType, title string, airedOn time.Time) error
	SetRecordingItem(ctx context.Context, recordingID, itemID uuid.UUID) error
}

// EventCollection is a thin domain view of one event_folder collection
// row scoped to a library. The home_video library page renders an
// "Events" shelf from the result of ListEventCollectionsForLibrary;
// PosterPath is best-effort (NULL until something downstream populates
// it — there's no scanner-side art lookup for event folders today).
type EventCollection struct {
	ID         uuid.UUID
	LibraryID  uuid.UUID
	Name       string
	PosterPath *string
}

// ListPhotosParams filters and paginates a photo-list query. From/To
// constrain by COALESCE(taken_at, created_at); a nil bound means "open."
type ListPhotosParams struct {
	LibraryID     uuid.UUID
	From          *time.Time
	To            *time.Time
	Limit         int32
	Offset        int32
	MaxRatingRank *int // content_rating_rank() ceiling; nil = unrestricted
	// Labels is the viewer's label restriction; zero = none.
	Labels itemlabel.Filter
}

// PhotoListItem is the join of media_items + photo_metadata returned to
// browse endpoints. Most EXIF columns are intentionally omitted — clients
// hit /items/{id}/exif when they need the full block.
type PhotoListItem struct {
	ID          uuid.UUID
	LibraryID   uuid.UUID
	Title       string
	PosterPath  *string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	TakenAt     *time.Time
	CameraMake  *string
	CameraModel *string
	Width       *int32
	Height      *int32
	Orientation *int32
}

// PhotoTimelineBucket is one (year, month, count) row used to render the
// sticky-section timeline sidebar in the photo grid.
type PhotoTimelineBucket struct {
	Year  int32
	Month int32
	Count int64
}

// ListPhotoMapPointsParams filters geotagged photos by an optional bounding
// box. Each min/max pair is independent — passing nil for any side means
// "no bound on that edge." Limit caps the rows returned so a million-point
// library doesn't melt the wire; callers are expected to zoom in to narrow
// the bbox if they hit the cap.
type ListPhotoMapPointsParams struct {
	LibraryID     uuid.UUID
	MinLat        *float64
	MaxLat        *float64
	MinLon        *float64
	MaxLon        *float64
	Limit         int32
	MaxRatingRank *int // content_rating_rank() ceiling; nil = unrestricted
	// Labels is the viewer's label restriction; zero = none.
	Labels itemlabel.Filter
}

// PhotoMapPoint is one geotagged photo as plotted on a map. PosterPath is
// included so the client can render a thumbnail preview on marker hover/
// click without a second round-trip.
type PhotoMapPoint struct {
	ID         uuid.UUID
	LibraryID  uuid.UUID
	Title      string
	PosterPath *string
	Lat        float64
	Lon        float64
	TakenAt    *time.Time
	CreatedAt  time.Time
}

// PhotoMetadataParams carries the parsed EXIF data for one photo. All fields
// other than ItemID are optional — absent EXIF tags simply remain nil.
type PhotoMetadataParams struct {
	ItemID        uuid.UUID
	TakenAt       *time.Time
	CameraMake    *string
	CameraModel   *string
	LensModel     *string
	FocalLengthMM *float64
	Aperture      *float64
	ShutterSpeed  *string
	ISO           *int32
	Flash         *bool
	Orientation   *int32
	Width         *int32
	Height        *int32
	GPSLat        *float64
	GPSLon        *float64
	GPSAlt        *float64
	RawEXIF       []byte
}

// CreateItemParams holds the input for creating a media item.
type CreateItemParams struct {
	LibraryID      uuid.UUID
	Type           string
	Title          string
	SortTitle      string
	OriginalTitle  *string
	Year           *int
	Summary        *string
	Tagline        *string
	Rating         *float64
	AudienceRating *float64
	ContentRating  *string
	DurationMS     *int64
	Genres         []string
	Tags           []string
	TMDBID         *int
	TVDBID         *int
	IMDBID         *string
	// AniListID lets the scanner pre-set the canonical AniList row
	// when the user has embedded `[anilist-NNN]` in the folder name —
	// the same operator escape hatch Plex+Hama and Jellyfin+Shoko
	// users rely on to force the right anime match without depending
	// on title parsing. The enricher then short-circuits the title
	// search and calls GetAnimeByID directly.
	AniListID     *int
	MusicBrainzID *uuid.UUID
	// FolderPath is a scanner-only resolution hint (not persisted): the
	// on-disk folder this item's files live under, trailing separator
	// included. When the title lookups miss — typically because Fix Match
	// renamed the row to TMDB's canonical title while the folder kept the
	// parsed name ("The Floor US" folder vs "The Floor" row) — the find
	// side falls back to resolving the show through existing files under
	// the same folder instead of creating a duplicate unmatched row.
	FolderPath string
	// FolderShared says that the show's file lies in FolderPath itself, and not in
	// the folder of a season below it. The folder may be one for anything then
	// (findShowByFolder).
	FolderShared bool
	// FilePath is another such hint: the file that the item is looked up for, if
	// it is the item's own (a film's, not a show's). A missing one of that name,
	// but for the extension, in the same folder was the same thing (recall).
	FilePath string
	// FileKey is what a home video is known by instead of its title, which says
	// too little: every year has its "Christmas". Files with one key are one video
	// (ScanCache.FileKey), and so are copies of one file (FileHash).
	FileKey  string
	FileHash *string
	// Number is the number of an audiobook chapter, which isn't in Index: too many
	// are wrong (every file tagged as track 1) for finding one by it. But with
	// another number, it is another chapter of that title.
	Number *int
	// FormerItem is the item that the file is on, if it is one the library knows.
	// A home video stays on it. So does a song or chapter with its title, whatever
	// the number: the tags were corrected. Or a song without a number, whatever the
	// title. And an episode that is found on another show takes it along
	// (moveOrCreate). For an album, it is the one that the song is on.
	FormerItem *uuid.UUID
	// Corrected returns the song, album or artist that the new one would be under another
	// title or in another place, or nil. It is asked before a new item is made: if somebody
	// has corrected the tags of its files, that one gets the title and the place that they
	// have now (moveOrCreate). So it is with a chapter, or a book of one file, that has been
	// moved. It can be nil.
	Corrected func() *Item
	// OtherTitles are the titles to try for a new item if another one has Title
	// already, which can't be there twice at the top of a library.
	OtherTitles []string
	// Album is another hint, for an album: the file that it is looked up for. An
	// artist can have several albums of one title. Without it, any of them will do.
	Album                     *AlbumFile
	MusicBrainzReleaseID      *uuid.UUID
	MusicBrainzReleaseGroupID *uuid.UUID
	MusicBrainzArtistID       *uuid.UUID
	MusicBrainzAlbumArtistID  *uuid.UUID
	ParentID                  *uuid.UUID
	Index                     *int
	DiscNumber                *int
	PosterPath                *string
	FanartPath                *string
	ThumbPath                 *string
	OriginallyAvailableAt     *time.Time
	DiscTotal                 *int
	TrackTotal                *int
	OriginalYear              *int
	Compilation               bool
	ReleaseType               string
}

// UpdateItemMetadataParams holds the fields updated by the metadata agent.
type UpdateItemMetadataParams struct {
	ID                    uuid.UUID
	Title                 string
	SortTitle             string
	OriginalTitle         *string
	Year                  *int
	Summary               *string
	Tagline               *string
	Rating                *float64
	AudienceRating        *float64
	ContentRating         *string
	DurationMS            *int64
	Genres                []string
	Tags                  []string
	PosterPath            *string
	FanartPath            *string
	ThumbPath             *string
	OriginallyAvailableAt *time.Time
	TMDBID                *int // optional; when non-nil, updates tmdb_id on the item
	TVDBID                *int // optional; when non-nil, updates tvdb_id on the item
	// AniListID and MALID are anime cross-references populated by the
	// AniList agent in the show-enrichment fallback chain. nil for
	// non-anime items (TMDB and TVDB don't supply these), so the
	// COALESCE in the SQL preserves any prior value.
	AniListID *int
	MALID     *int
	// FranchiseID groups anime cours that share an AniList franchise
	// relations component. Computed by walking PREQUEL/SEQUEL/PARENT
	// edges and taking the smallest AniList ID in the connected
	// subgraph as the stable franchise key. nil for non-anime rows
	// or when the walk hasn't run yet — COALESCE preserves any
	// prior value.
	FranchiseID *int
	// ReadingDirection: "ltr" | "rtl" | "ttb" — manga / book reader
	// page-flip direction. Set by the manga enricher from AniList's
	// countryOfOrigin (JP→rtl, KR/CN→ttb, otherwise ltr); operator
	// can override via the metadata editor. Nil leaves the existing
	// value alone (COALESCE in SQL).
	ReadingDirection *string
}

// CreateFileParams holds the input for creating a media file record.
type CreateFileParams struct {
	MediaItemID uuid.UUID
	// KeepItem leaves a file that is known already on the item it is on;
	// MediaItemID is then for a new file only. A scan of a DVR library sets it,
	// because the DVR worker can file a recording under its own item while the
	// scan is reading it.
	KeepItem        bool
	FilePath        string
	FileSize        int64
	Container       *string
	VideoCodec      *string
	AudioCodec      *string
	ResolutionW     *int
	ResolutionH     *int
	Bitrate         *int64
	HDRType         *string
	DVProfile       *int
	FrameRate       *float64
	Edition         *string // see File.Edition
	PartIndex       *int    // see File.PartIndex
	AudioStreams    []byte
	SubtitleStreams []byte
	Chapters        []byte
	FileHash        *string
	DurationMS      *int64
	BitDepth        *int
	// VideoBitDepth is the primary video stream's bit depth (8/10/12), derived
	// from pix_fmt at scan time. Distinct from BitDepth (audio). Drives the
	// 10-bit play decision (HEVC Main 10 / H.264 Hi10P).
	VideoBitDepth *int
	// VideoProfile / VideoLevel: see File.VideoProfile.
	VideoProfile        *string
	VideoLevel          *int
	SampleRate          *int
	ChannelLayout       *string
	Lossless            *bool
	ReplayGainTrackGain *float64
	ReplayGainTrackPeak *float64
	ReplayGainAlbumGain *float64
	ReplayGainAlbumPeak *float64
	// ReplayGainKnown is set by a caller that read the file's tags: the
	// ReplayGain fields above are then authoritative, nil meaning "no such
	// tag". A re-scan of a file whose tags lost their ReplayGain clears the
	// stored values only then — a failed tag read must not wipe them.
	ReplayGainKnown bool
	// ReplayGainSource is filled in by CreateOrUpdateFile for a new file
	// (ReplayGainFromTags when any value is set); callers leave it nil.
	ReplayGainSource *string
}

// Values of File.ReplayGainSource (media_files.replaygain_source, migration
// 00048).
const (
	ReplayGainFromTags = "tags"
	ReplayGainAnalyzed = "analyzed"
)

// Service implements media business logic with rw/ro querier split (ADR-021).
type Service struct {
	rw     Querier
	ro     Querier
	logger *slog.Logger

	// createMu serializes FindOrCreate* calls for the same (library, title, year)
	// to prevent duplicate items from concurrent scan goroutines.
	createMu keyedMutex
	// formerTags has the *formerTags of albums, by their IDs (CorrectSong).
	formerTags sync.Map
}

// keyedMutex is a mutex per key that exists only while someone holds or waits
// for it. A sync.Map of mutexes (the previous implementation) kept one entry
// for every title ever scanned, for the life of the process. Distinct keys
// never share a lock, so a FindOrCreate nested inside another (a parent
// created while a child's key is held) can't deadlock the way striped locks
// keyed by a hash could.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*refMutex
}

type refMutex struct {
	mu   sync.Mutex
	refs int // holders + waiters; guarded by keyedMutex.mu
}

// Lock blocks until key is free, and returns the function that releases it.
func (k *keyedMutex) Lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*refMutex)
	}
	m := k.locks[key]
	if m == nil {
		m = &refMutex{}
		k.locks[key] = m
	}
	m.refs++
	k.mu.Unlock()

	m.mu.Lock()
	return func() {
		m.mu.Unlock()
		k.mu.Lock()
		m.refs--
		if m.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

// size is the number of keys currently held or waited on (for tests).
func (k *keyedMutex) size() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.locks)
}

// NewService constructs a MediaService.
// Pass the same querier for rw and ro on single-node deployments.
func NewService(rw, ro Querier, logger *slog.Logger) *Service {
	return &Service{rw: rw, ro: ro, logger: logger}
}

// GetItem returns a media item by ID.
func (s *Service) GetItem(ctx context.Context, id uuid.UUID) (*Item, error) {
	item, err := s.ro.GetMediaItem(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get media item %s: %w", id, mapNotFound(err))
	}
	return &item, nil
}

// ListItems returns media items in a library with pagination.
func (s *Service) ListItems(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32) ([]Item, error) {
	if itemType == RecordingType {
		return s.listRecordingsPage(ctx, libraryID, limit, offset, FilterParams{Sort: "title", SortAsc: true})
	}
	items, err := s.ro.ListMediaItems(ctx, libraryID, itemType, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list media items: %w", err)
	}
	return items, nil
}

// ListItemsMissingArt returns top-level items (movies + shows) with no poster.
// Used by the maintenance backfill to re-enrich items that failed TMDB matching
// before a TVDB key was configured.
func (s *Service) ListItemsMissingArt(ctx context.Context, limit int32) ([]Item, error) {
	items, err := s.ro.ListMediaItemsMissingArt(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("list media items missing art: %w", err)
	}
	return items, nil
}

// ListItemsMissingArtDue returns the scheduled refresh_missing_art pool:
// poster-less movies and shows whose last enrichment attempt is older than
// retryAfter (or was never made), least recently attempted first, capped
// to limit.
func (s *Service) ListItemsMissingArtDue(ctx context.Context, limit int32, retryAfter time.Duration) ([]ArtBackfillItem, error) {
	items, err := s.ro.ListMediaItemsMissingArtDue(ctx, limit, retryAfter)
	if err != nil {
		return nil, fmt.Errorf("list media items missing art (due): %w", err)
	}
	return items, nil
}

// ListMusicToLookUp returns the albums without a cover or description and the artists without
// a picture that weren't looked up within retryAfter, up to limit, and how many there are in
// all.
func (s *Service) ListMusicToLookUp(ctx context.Context, limit int32, retryAfter time.Duration) (ids []uuid.UUID, all int, err error) {
	if ids, all, err = s.ro.ListMusicToLookUp(ctx, limit, retryAfter); err != nil {
		return nil, 0, fmt.Errorf("list albums and artists to look up: %w", err)
	}
	return ids, all, nil
}

// ListItemsWithArt returns one keyset page of top-level items (movies +
// shows) that have a poster_path or fanart_path set, ordered by id, starting
// strictly after afterID (uuid.Nil for the first page). The scheduled
// artwork-verification sweep walks these pages and stats each claimed path —
// a stored path can outlive its file (release upgrades replacing a folder's
// contents, manual deletion) and the missing-art queries can't see that.
func (s *Service) ListItemsWithArt(ctx context.Context, afterID uuid.UUID, limit int32) ([]ArtPathsItem, error) {
	items, err := s.ro.ListTopLevelItemsWithArt(ctx, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list media items with art: %w", err)
	}
	return items, nil
}

// FolderTitle is a film, show or book, and one of the files that it has below a folder.
type FolderTitle struct {
	ID            uuid.UUID
	Title         string
	OriginalTitle *string
	Year          *int
	FilePath      string
}

// ListTitlesInFolder returns the films, shows and books of a library that have files
// below a folder. Read from the primary: a scan asks it about files that it has just
// added.
func (s *Service) ListTitlesInFolder(ctx context.Context, libraryID uuid.UUID, folder string) ([]FolderTitle, error) {
	titles, err := s.rw.ListTitlesInFolder(ctx, libraryID, strings.TrimRight(folder, `/\`)+string(filepath.Separator))
	if err != nil {
		return nil, fmt.Errorf("list the titles in %s: %w", folder, err)
	}
	return titles, nil
}

// SharedArt is a film, show, season or book, and a picture that it has together with
// another one.
type SharedArt struct {
	ItemID      uuid.UUID
	LibraryID   uuid.UUID
	Kind        string // "poster", "fanart", "logo", "banner" or "disc"
	Path        string
	AttemptedAt *time.Time // when the item was last looked up
}

// ListSharedArt returns the titles that have a picture in common, those of one
// picture together.
func (s *Service) ListSharedArt(ctx context.Context) ([]SharedArt, error) {
	shared, err := s.ro.ListSharedArt(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the titles that share pictures: %w", err)
	}
	return shared, nil
}

// ArtPaths are the paths of an item's pictures.
type ArtPaths struct{ Poster, Fanart, Thumb, Logo, Banner, DiscArt *string }

// MoveItemArt stores where an item's pictures are now. One that is nil stays as it is.
func (s *Service) MoveItemArt(ctx context.Context, id uuid.UUID, to ArtPaths) error {
	if err := s.rw.MoveMediaItemArt(ctx, id, to); err != nil {
		return fmt.Errorf("store where the pictures of %s are: %w", id, err)
	}
	return nil
}

// ReplacedPicture is a file that somebody has put in the place of another picture.
type ReplacedPicture struct {
	Path    string    // as items have it: relative to the folder of the library
	Written time.Time // an item that was changed after that knows it already
}

// PicturesReplaced has clients load these pictures again: the items that show them count as
// changed. It returns how many these are.
func (s *Service) PicturesReplaced(ctx context.Context, libraryID uuid.UUID, pictures []ReplacedPicture) (int64, error) {
	if len(pictures) == 0 {
		return 0, nil
	}
	items, err := s.rw.TouchItemsWithArt(ctx, libraryID, pictures)
	if err != nil {
		return 0, fmt.Errorf("find the items with replaced pictures: %w", err)
	}
	return items, nil
}

// ClearItemArtPaths NULLs the selected artwork paths on an item whose files
// were verified missing on disk. Clearing (rather than leaving the dangling
// reference) lets clients fall back to a titled placeholder instead of a 404
// tile, and moves the item into the missing-art pool so the scheduled
// backfill re-enriches it. UpdateItemMetadata can't do this: it COALESCEs
// art paths by design, so a nil there preserves the stale value.
func (s *Service) ClearItemArtPaths(ctx context.Context, id uuid.UUID, clearPoster, clearFanart bool) error {
	if !clearPoster && !clearFanart {
		return nil
	}
	if err := s.rw.ClearMediaItemArtPaths(ctx, id, clearPoster, clearFanart); err != nil {
		return fmt.Errorf("clear media item art paths %s: %w", id, err)
	}
	return nil
}

// CountItemsMissingArt returns a snapshot count of top-level movies/shows
// with no poster_path. Drives the /api/v1/jobs status surface so the
// frontend can display "N items still need artwork" without paging
// through the list.
func (s *Service) CountItemsMissingArt(ctx context.Context) (int, error) {
	n, err := s.ro.CountMediaItemsMissingArt(ctx)
	if err != nil {
		return 0, fmt.Errorf("count media items missing art: %w", err)
	}
	return int(n), nil
}

// CountUnmatchedItems returns a snapshot count of top-level movies/shows
// with no provider IDs (tmdb / tvdb / imdb all null). Drives the "needs
// manual Fix Match" surface on /api/v1/jobs. Operator-actionable signal.
func (s *Service) CountUnmatchedItems(ctx context.Context) (int, error) {
	n, err := s.ro.CountUnmatchedTopLevelItems(ctx)
	if err != nil {
		return 0, fmt.Errorf("count unmatched top-level items: %w", err)
	}
	return int(n), nil
}

// ListChildren returns children of a media item (seasons, episodes, tracks).
func (s *Service) ListChildren(ctx context.Context, parentID uuid.UUID) ([]Item, error) {
	items, err := s.ro.ListMediaItemChildren(ctx, parentID)
	if err != nil {
		return nil, fmt.Errorf("list children of %s: %w", parentID, err)
	}
	return items, nil
}

// CountItems returns the total number of items of a given type in a library.
func (s *Service) CountItems(ctx context.Context, libraryID uuid.UUID, itemType string) (int64, error) {
	if itemType == RecordingType {
		return countRecordings(func(t string) (int64, error) { return s.ro.CountMediaItems(ctx, libraryID, t) })
	}
	n, err := s.ro.CountMediaItems(ctx, libraryID, itemType)
	if err != nil {
		return 0, fmt.Errorf("count media items: %w", err)
	}
	return n, nil
}

// ListItemsFiltered returns media items with server-side filtering and sorting.
func (s *Service) ListItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, limit, offset int32, f FilterParams) ([]Item, error) {
	if itemType == RecordingType {
		return s.listRecordingsPage(ctx, libraryID, limit, offset, f)
	}
	items, err := s.ro.ListMediaItemsFiltered(ctx, libraryID, itemType, limit, offset, f)
	if err != nil {
		return nil, fmt.Errorf("list media items filtered: %w", err)
	}
	return items, nil
}

// CountItemsFiltered returns the count of items matching the given filters.
func (s *Service) CountItemsFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, f FilterParams) (int64, error) {
	if itemType == RecordingType {
		return countRecordings(func(t string) (int64, error) { return s.ro.CountMediaItemsFiltered(ctx, libraryID, t, f) })
	}
	n, err := s.ro.CountMediaItemsFiltered(ctx, libraryID, itemType, f)
	if err != nil {
		return 0, fmt.Errorf("count media items filtered: %w", err)
	}
	return n, nil
}

// ListItemLetters returns the A-Z jump index of a library's listing under
// the given filters, in title order (see LetterIndex).
func (s *Service) ListItemLetters(ctx context.Context, libraryID uuid.UUID, itemType string, f FilterParams) ([]LetterIndex, error) {
	if itemType == RecordingType {
		return s.recordingLetters(ctx, libraryID, f)
	}
	rows, err := s.ro.ListMediaItemLetters(ctx, libraryID, itemType, f)
	if err != nil {
		return nil, fmt.Errorf("list media item letters: %w", err)
	}
	return rows, nil
}

// ItemPosition is itemID's row in ListItems for the library and type, and
// the listing's total. ErrNotFound when the item is not in that listing.
func (s *Service) ItemPosition(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID) (ListPosition, error) {
	if itemType == RecordingType {
		return s.recordingPosition(ctx, libraryID, itemID, FilterParams{Sort: "title", SortAsc: true})
	}
	p, err := s.ro.MediaItemPosition(ctx, libraryID, itemType, itemID)
	if err != nil {
		return ListPosition{}, fmt.Errorf("media item position: %w", err)
	}
	return p, nil
}

// ItemPositionFiltered is itemID's row in ListItemsFiltered under the
// given filters and sort, and the listing's total. ErrNotFound when the
// item is not in that listing.
func (s *Service) ItemPositionFiltered(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID, f FilterParams) (ListPosition, error) {
	if itemType == RecordingType {
		return s.recordingPosition(ctx, libraryID, itemID, f)
	}
	p, err := s.ro.MediaItemPositionFiltered(ctx, libraryID, itemType, itemID, f)
	if err != nil {
		return ListPosition{}, fmt.Errorf("media item position filtered: %w", err)
	}
	return p, nil
}

// ListDistinctGenres returns unique genres for a library.
func (s *Service) ListDistinctGenres(ctx context.Context, libraryID uuid.UUID) ([]string, error) {
	genres, err := s.ro.ListDistinctGenres(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list genres: %w", err)
	}
	return genres, nil
}

// ListGenresWithCounts returns each genre and the number of root-type items
// carrying it, suitable for a browse page.
func (s *Service) ListGenresWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]GenreCount, error) {
	if itemType == RecordingType {
		return s.recordingGenres(ctx, libraryID, maxRatingRank, labels)
	}
	rows, err := s.ro.ListGenresWithCounts(ctx, libraryID, itemType, maxRatingRank, labels)
	if err != nil {
		return nil, fmt.Errorf("list genres with counts: %w", err)
	}
	return rows, nil
}

// ListYearsWithCounts returns each release year and item count for a library.
func (s *Service) ListYearsWithCounts(ctx context.Context, libraryID uuid.UUID, itemType string, maxRatingRank *int, labels itemlabel.Filter) ([]YearCount, error) {
	if itemType == RecordingType {
		return s.recordingYears(ctx, libraryID, maxRatingRank, labels)
	}
	rows, err := s.ro.ListYearsWithCounts(ctx, libraryID, itemType, maxRatingRank, labels)
	if err != nil {
		return nil, fmt.Errorf("list years with counts: %w", err)
	}
	return rows, nil
}

// SearchItems performs full-text search within a library.
func (s *Service) SearchItems(ctx context.Context, libraryID uuid.UUID, query string, limit int32) ([]Item, error) {
	items, err := s.ro.SearchMediaItems(ctx, libraryID, query, limit)
	if err != nil {
		return nil, fmt.Errorf("search media items: %w", err)
	}
	return items, nil
}

// GetFiles returns all files for a media item, sorted by quality descending.
//
// Best quality first (ADR-031), except that the parts of a stacked rip are
// kept together in part order at their best part's place (see OrderFiles): a
// client that plays files[0] then starts at part 1, and the stack reads as
// one version.
func (s *Service) GetFiles(ctx context.Context, itemID uuid.UUID) ([]File, error) {
	files, err := s.ro.ListMediaFilesForItem(ctx, itemID)
	if err != nil {
		return nil, fmt.Errorf("list files for item %s: %w", itemID, err)
	}
	return OrderFiles(files), nil
}

// GetFileByPath returns the media file record for a given filesystem path.
func (s *Service) GetFileByPath(ctx context.Context, path string) (*File, error) {
	f, err := s.rw.GetMediaFileByPath(ctx, path)
	if err != nil {
		return nil, mapNotFound(err)
	}
	return &f, nil
}

// MarkFileActive marks a media file as active (used by the scanner fast path).
func (s *Service) MarkFileActive(ctx context.Context, id uuid.UUID) error {
	return s.rw.MarkMediaFileActive(ctx, id)
}

// RecheckFile has the next scan read a file again, even if its size and date
// say that it hasn't changed.
func (s *Service) RecheckFile(ctx context.Context, id uuid.UUID) error {
	if err := s.rw.ClearMediaFileScannedAt(ctx, id); err != nil {
		return fmt.Errorf("recheck file %s: %w", id, err)
	}
	return nil
}

// SetFileSize corrects the stored size of a file whose content hash says its
// row is otherwise up to date, and nothing else.
func (s *Service) SetFileSize(ctx context.Context, id uuid.UUID, size int64) error {
	if err := s.rw.UpdateMediaFileSize(ctx, id, size); err != nil {
		return fmt.Errorf("set file size %s: %w", id, err)
	}
	return nil
}

// SetFileDynamicRange re-classifies a file's dynamic range (hdr_type and the
// Dolby Vision profile) and nothing else; see migration 00036.
func (s *Service) SetFileDynamicRange(ctx context.Context, id uuid.UUID, hdrType *string, dvProfile *int) error {
	if err := s.rw.UpdateMediaFileDynamicRange(ctx, id, hdrType, dvProfile); err != nil {
		return fmt.Errorf("set file dynamic range %s: %w", id, err)
	}
	return nil
}

// ClearFileStreams drops the streams that are stored for a file which has none. f is
// its row: its content is the same, so the size and the hash stay.
func (s *Service) ClearFileStreams(ctx context.Context, f *File) error {
	if err := s.rw.UpdateMediaFileTechnicalMetadata(ctx, f.ID, CreateFileParams{
		FileSize: f.FileSize, FileHash: f.FileHash, Edition: f.Edition, PartIndex: f.PartIndex,
	}); err != nil {
		return fmt.Errorf("clear file streams %s: %w", f.ID, err)
	}
	return nil
}

// SetFileNaming records what a file's name says about it (edition label,
// stacked-part number) and nothing else; see migration 00045.
func (s *Service) SetFileNaming(ctx context.Context, id uuid.UUID, edition *string, partIndex *int) error {
	if err := s.rw.UpdateMediaFileNaming(ctx, id, edition, partIndex); err != nil {
		return fmt.Errorf("set file naming %s: %w", id, err)
	}
	return nil
}

// SetFileIntegrity records the integrity-probe verdict ("ok" | "damaged")
// for a file. detail carries the failure summary for damaged verdicts.
func (s *Service) SetFileIntegrity(ctx context.Context, id uuid.UUID, status string, detail *string) error {
	if err := s.rw.UpdateMediaFileIntegrity(ctx, id, status, detail); err != nil {
		return fmt.Errorf("set file integrity %s: %w", id, err)
	}
	return nil
}

// ListFilesForIntegrityCheck returns active video files still awaiting an
// integrity verdict, newest first. A nil libraryID sweeps all libraries.
func (s *Service) ListFilesForIntegrityCheck(ctx context.Context, libraryID *uuid.UUID, limit int32) ([]File, error) {
	files, err := s.ro.ListFilesForIntegrityCheck(ctx, libraryID, limit)
	if err != nil {
		return nil, fmt.Errorf("list files for integrity check: %w", err)
	}
	return files, nil
}

// CountFilesForIntegrityCheck reports how many files still await an
// integrity verdict — backs the probe task's progress output.
func (s *Service) CountFilesForIntegrityCheck(ctx context.Context, libraryID *uuid.UUID) (int64, error) {
	n, err := s.ro.CountFilesForIntegrityCheck(ctx, libraryID)
	if err != nil {
		return 0, fmt.Errorf("count files for integrity check: %w", err)
	}
	return n, nil
}

// GetFile returns a single media file by its ID.
func (s *Service) GetFile(ctx context.Context, id uuid.UUID) (*File, error) {
	f, err := s.ro.GetMediaFile(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("get file %s: %w", id, mapNotFound(err))
	}
	return &f, nil
}

// MoveMissingFile looks for a file of the library that has this content and is no
// longer where it was, and moves its row to path, where the content has turned
// up. It went missing at an earlier scan, or it was only renamed since the last
// one. The row is missing until CreateOrUpdateFile stores the file. ErrNotFound
// when there is none. from is where the file was.
//
// Of several, it is the one whose path is the most like the new one: all books of
// an author can begin with the same file, and their folder get another name.
func (s *Service) MoveMissingFile(ctx context.Context, libraryID uuid.UUID, hash, path string) (file *File, from string, err error) {
	files, err := s.rw.ListFilesWithHash(ctx, libraryID, hash, strings.TrimPrefix(path, filepath.Dir(filepath.Dir(path))))
	if err != nil {
		return nil, "", fmt.Errorf("list files with the content of %s: %w", path, err)
	}
	slices.SortStableFunc(files, func(a, b File) int { return alike(b.FilePath, path) - alike(a.FilePath, path) })
	cache := scanCacheFrom(ctx)
	for _, f := range files {
		renamed := f.Status != "missing"
		if renamed && !cache.gone(ctx, f.FilePath) {
			continue // the new file is a copy
		}
		if !cache.claimFile(f.ID) {
			continue // it is another file's by now, and only missing until that is stored
		}
		moved, err := s.rw.MoveMissingFile(ctx, f.ID, f.FilePath, path)
		if errors.Is(mapNotFound(err), ErrNotFound) {
			continue // another copy was quicker
		}
		if err != nil {
			return nil, "", fmt.Errorf("move missing file to %s: %w", path, err)
		}
		if renamed {
			if err := s.rememberName(ctx, cache, libraryID, moved.MediaItemID, f.FilePath); err != nil {
				return nil, "", fmt.Errorf("items of %s: %w", f.FilePath, err)
			}
		}
		s.logger.InfoContext(ctx, "file move detected", "file_id", moved.ID, "old_path", f.FilePath, "new_path", path)
		return &moved, f.FilePath, nil
	}
	return nil, "", fmt.Errorf("move missing file to %s: %w", path, ErrNotFound)
}

// alike is how many names two paths have in common, at their beginning and at their end: three for
// "/books/Austen/Emma/01.mp3" and "/books/Jane Austen/Emma/01.mp3".
func alike(a, b string) (names int) {
	isSeparator := func(r rune) bool { return r == '/' || r == '\\' }
	one, other := strings.FieldsFunc(a, isSeparator), strings.FieldsFunc(b, isSeparator)
	for ; len(one) > 0 && len(other) > 0 && one[0] == other[0]; names++ {
		one, other = one[1:], other[1:]
	}
	for ; len(one) > 0 && len(other) > 0 && one[len(one)-1] == other[len(other)-1]; names++ {
		one, other = one[:len(one)-1], other[:len(other)-1]
	}
	return names
}

// CreateOrUpdateFile upserts a media file record during a scan pass.
// If the path already exists, it updates what the scan read from the file
// (size, hash, streams) and the scan time.
// Returns the file record and whether this was a newly discovered file.
func (s *Service) CreateOrUpdateFile(ctx context.Context, p CreateFileParams) (*File, bool, error) {
	// Check if path already known.
	existing, err := s.rw.GetMediaFileByPath(ctx, p.FilePath)
	if err == nil {
		// "delete = hard delete" means a deleted file is gone, not
		// tombstoned, so the only states we encounter on a known
		// path are 'active' and 'missing'. The latter is the
		// scanner's auto-cleanup grace window — flip it back to
		// active and the file is in good standing again.
		wasInactive := existing.Status != "active"
		// Path known — mark active, then store what this scan read from it.
		if err := s.rw.MarkMediaFileActive(ctx, existing.ID); err != nil {
			return nil, false, fmt.Errorf("mark file active %s: %w", existing.ID, err)
		}
		// Reassign to a different item if the scanner resolved a new owner
		// (e.g. photos that were previously collapsed by title dedup).
		if existing.MediaItemID != p.MediaItemID && !p.KeepItem {
			if err := s.rw.UpdateMediaFileItemID(ctx, existing.ID, p.MediaItemID); err != nil {
				return nil, false, fmt.Errorf("reassign file item %s: %w", existing.ID, err)
			}
			existing.MediaItemID = p.MediaItemID
		}
		// The hash covers the size, so when this scan has none (the read
		// failed, or a finished recording, which is added without one) the
		// stored hash stays only if the size does. Left beside a new size it
		// would pass for an unchanged file, which no later scan reads again.
		read := p
		if read.FileHash == nil && existing.FileSize == p.FileSize {
			read.FileHash = existing.FileHash
		}
		if err := s.rw.UpdateMediaFileTechnicalMetadata(ctx, existing.ID, read); err != nil {
			return nil, false, fmt.Errorf("update file metadata %s: %w", existing.ID, err)
		}
		if rg, write := ReplayGainOnRescan(existing, p); write {
			if err := s.rw.UpdateMediaFileReplayGain(ctx, existing.ID, rg); err != nil {
				return nil, false, fmt.Errorf("update file replaygain %s: %w", existing.ID, err)
			}
			existing.ReplayGainTrackGain, existing.ReplayGainTrackPeak = rg.TrackGain, rg.TrackPeak
			existing.ReplayGainAlbumGain, existing.ReplayGainAlbumPeak = rg.AlbumGain, rg.AlbumPeak
			existing.ReplayGainSource = rg.Source
		}
		// Not before ReplayGainOnRescan, which compares them with the new ones.
		existing.FileSize, existing.FileHash = read.FileSize, read.FileHash
		if wasInactive {
			if err := s.rw.RestoreMediaItemAncestry(ctx, existing.MediaItemID); err != nil {
				return nil, false, fmt.Errorf("restore ancestry for %s: %w", existing.MediaItemID, err)
			}
		}
		existing.Status = "active"
		return &existing, false, nil
	}

	// A new file. Any ReplayGain it arrives with came from its tags.
	p.ReplayGainSource = nil
	if p.ReplayGainTrackGain != nil || p.ReplayGainTrackPeak != nil ||
		p.ReplayGainAlbumGain != nil || p.ReplayGainAlbumPeak != nil {
		src := ReplayGainFromTags
		p.ReplayGainSource = &src
	}
	file, err := s.rw.CreateMediaFile(ctx, p)
	if err != nil {
		return nil, false, fmt.Errorf("create media file: %w", err)
	}
	if err := s.rw.RestoreMediaItemAncestry(ctx, file.MediaItemID); err != nil {
		return nil, false, fmt.Errorf("restore ancestry for %s: %w", file.MediaItemID, err)
	}
	return &file, true, nil
}

// MarkMissing marks a file as missing (first step of grace period, ADR-011): it
// isn't there, but may be back. SoftDeleteItemIfEmpty hides its item then.
func (s *Service) MarkMissing(ctx context.Context, id uuid.UUID) error {
	if err := s.rw.MarkMediaFileMissing(ctx, id); err != nil {
		return fmt.Errorf("mark missing %s: %w", id, err)
	}
	return nil
}

// DeleteFile hard-removes a file row immediately. FK CASCADE/SET NULL
// on the five referencing tables (watch_events, intro_markers,
// trickplay, trickplay_status, external_subtitles) clean up. Per
// the "delete = hard delete" rule there is no soft-delete tombstone
// — the row is gone. Skips the missing-grace-period entirely.
func (s *Service) DeleteFile(ctx context.Context, id uuid.UUID) error {
	if _, err := s.rw.HardDeleteMediaFile(ctx, id); err != nil {
		return fmt.Errorf("delete file %s: %w", id, err)
	}
	return nil
}

// SoftDeleteItemIfEmpty hides a media item if none of its files is
// there. Their rows can be: a missing file brings its item back
// (RestoreItemAncestry) when it is found again.
func (s *Service) SoftDeleteItemIfEmpty(ctx context.Context, id uuid.UUID) error {
	return s.rw.SoftDeleteMediaItemIfAllFilesDeleted(ctx, id)
}

// RestoreItemAncestry clears deleted_at on the item and all its soft-deleted
// ancestors. Called when a file re-appears so that a previously orphaned
// show/season/album is visible again instead of stuck in the soft-deleted
// graveyard. ErrConflict when something else has its place by now: a live item
// with the title of one of them, or the same episode or track.
func (s *Service) RestoreItemAncestry(ctx context.Context, id uuid.UUID) error {
	err := s.rw.RestoreMediaItemAncestry(ctx, id)
	if name, taken := takenBy(err); taken {
		return fmt.Errorf("restore item %s: %w (%s)", id, ErrConflict, name)
	}
	return err
}

// takenBy reports whether err says that another item has the place already, the
// title or the number, and which constraint has seen to it.
func takenBy(err error) (constraint string, taken bool) {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return pgErr.ConstraintName, true
	}
	return "", false
}

// ListActiveFilesForLibrary returns all active files whose parent item belongs
// to the given library. Used by the scanner to detect orphaned file records.
func (s *Service) ListActiveFilesForLibrary(ctx context.Context, libraryID uuid.UUID) ([]File, error) {
	return s.rw.ListActiveFilesForLibrary(ctx, libraryID)
}

// ListFileScanSnapshots returns the narrow scan view of every file row in the
// library (FileScanSnapshot), for a scan to decide unchanged files without a
// lookup each. Read from the primary, like GetFileByPath, so a scan never
// works from a lagging replica.
func (s *Service) ListFileScanSnapshots(ctx context.Context, libraryID uuid.UUID) ([]FileScanSnapshot, error) {
	snaps, err := s.rw.ListFileScanSnapshotsForLibrary(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list file scan snapshots for library %s: %w", libraryID, err)
	}
	return snaps, nil
}

// ListShowFiles returns the live shows of a library with all their active files.
func (s *Service) ListShowFiles(ctx context.Context, libraryID uuid.UUID) ([]ShowFiles, error) {
	shows, err := s.rw.ListShowFiles(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list the files of the shows of %s: %w", libraryID, err)
	}
	return shows, nil
}

// ItemFiles is an item with several active files, the oldest first.
type ItemFiles struct {
	ID         uuid.UUID
	Type       string
	Index      *int
	FilePaths  []string
	FileHashes []string // "" for a file that couldn't be read
}

// ListItemsWithSeveralFiles returns the live items of a library that have more
// than one active file.
func (s *Service) ListItemsWithSeveralFiles(ctx context.Context, libraryID uuid.UUID) ([]ItemFiles, error) {
	items, err := s.rw.ListItemsWithSeveralFiles(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list items with several files %s: %w", libraryID, err)
	}
	return items, nil
}

// LeaveEventCollections takes an item out of the event folders that aren't named
// like one of these.
func (s *Service) LeaveEventCollections(ctx context.Context, itemID uuid.UUID, events []string) error {
	if err := s.rw.LeaveEventCollections(ctx, itemID, events); err != nil {
		return fmt.Errorf("event collections of %s: %w", itemID, err)
	}
	return nil
}

// ListVersions returns the active files of those of the items that have several.
func (s *Service) ListVersions(ctx context.Context, itemIDs []uuid.UUID) ([]FileRef, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	files, err := s.rw.ListVersionsOfItems(ctx, itemIDs)
	if err != nil {
		return nil, fmt.Errorf("list versions: %w", err)
	}
	return files, nil
}

// ListActiveFileRefs returns the id, item and path of every active file in
// the library: what the scanner's orphan detection needs, without the rest
// of each row.
func (s *Service) ListActiveFileRefs(ctx context.Context, libraryID uuid.UUID) ([]FileRef, error) {
	refs, err := s.rw.ListActiveFileRefsForLibrary(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list active file refs for library %s: %w", libraryID, err)
	}
	return refs, nil
}

// GetEnrichAttemptedAt returns the timestamp of the last enrichment attempt
// for an item (TMDB/TVDB lookup + artwork fetch), or nil if never attempted.
func (s *Service) GetEnrichAttemptedAt(ctx context.Context, id uuid.UUID) (*time.Time, error) {
	return s.ro.GetMediaItemEnrichAttemptedAt(ctx, id)
}

// TouchEnrichAttempt records that an enrichment pass ran for this item,
// whether or not any data was found. Acts as a negative cache so the scanner
// doesn't re-query TMDB for titles it can't match on every subsequent scan.
func (s *Service) TouchEnrichAttempt(ctx context.Context, id uuid.UUID) error {
	return s.rw.TouchMediaItemEnrichAttempt(ctx, id)
}

// ForgetEnrichAttempt has an item looked up again as if it never had been.
func (s *Service) ForgetEnrichAttempt(ctx context.Context, id uuid.UUID) error {
	return s.rw.ClearMediaItemEnrichAttempt(ctx, id)
}

// RetitledArtist is an artist that an admin has given another name, with files of theirs: one
// of each album.
type RetitledArtist struct {
	ID        uuid.UUID
	FilePaths []string
}

// ListRetitledArtists returns the artists of a library that an admin has given another name.
func (s *Service) ListRetitledArtists(ctx context.Context, libraryID uuid.UUID) ([]RetitledArtist, error) {
	artists, err := s.rw.ListRetitledArtists(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list the artists with another name %s: %w", libraryID, err)
	}
	return artists, nil
}

// CleanupEmptyItems soft-deletes leaf items with no active files, then
// cascades soft-delete up through container items (season → show, album →
// artist) whose children just died. Two container passes are needed because
// each pass observes the previous pass's commits via separate snapshots.
func (s *Service) CleanupEmptyItems(ctx context.Context, libraryID uuid.UUID) error {
	if err := s.rw.SoftDeleteItemsWithNoActiveFiles(ctx, libraryID); err != nil {
		return err
	}
	if err := s.rw.SoftDeleteEmptyContainerItems(ctx, libraryID); err != nil {
		return err
	}
	return s.rw.SoftDeleteEmptyContainerItems(ctx, libraryID)
}

// CleanupEmptyItemsIn is CleanupEmptyItems limited to itemIDs and their
// ancestors: the leaf items among itemIDs with no active file, then the
// containers above them whose children are all gone. A directory scan
// passes the items it touched (each processed file's owner before and after
// the scan), so a watcher or arr import of one folder no longer anti-joins
// every file in the library; anything left empty elsewhere is the next full
// scan's to clean up. A no-op for an empty scope.
func (s *Service) CleanupEmptyItemsIn(ctx context.Context, libraryID uuid.UUID, itemIDs []uuid.UUID) error {
	if len(itemIDs) == 0 {
		return nil
	}
	if err := s.rw.SoftDeleteItemsWithNoActiveFilesIn(ctx, libraryID, itemIDs); err != nil {
		return err
	}
	if err := s.rw.SoftDeleteEmptyContainerItemsIn(ctx, libraryID, itemIDs); err != nil {
		return err
	}
	return s.rw.SoftDeleteEmptyContainerItemsIn(ctx, libraryID, itemIDs)
}

// PromoteExpiredMissing finds the library's files that have been
// missing longer than the grace period and hard-deletes them, then
// soft-deletes any media_items left without files. Returns the count
// of files removed. Per "delete = hard delete," missing-grace
// expiration goes straight to DELETE — no intermediate
// status='deleted' tombstone.
//
// For a full scan of the library, once it has looked for the files:
// nothing else notices when they are back.
func (s *Service) PromoteExpiredMissing(ctx context.Context, libraryID uuid.UUID, gracePeriod time.Duration) (int, error) {
	cutoff := time.Now().Add(-gracePeriod)
	files, err := s.rw.ListMissingFilesOlderThan(ctx, libraryID, cutoff)
	if err != nil {
		return 0, fmt.Errorf("list missing files: %w", err)
	}

	// Collect the file IDs and their distinct parent items, then do the hard-
	// delete and the parent soft-delete cascade as ONE atomic statement so a
	// crash can't hard-delete files yet leave orphaned zero-file items behind.
	ids := make([]uuid.UUID, len(files))
	affected := make([]uuid.UUID, 0, len(files))
	seen := make(map[uuid.UUID]struct{}, len(files))
	for i, f := range files {
		ids[i] = f.ID
		if _, ok := seen[f.MediaItemID]; !ok {
			seen[f.MediaItemID] = struct{}{}
			affected = append(affected, f.MediaItemID)
		}
	}

	deleted, err := s.rw.PurgeExpiredMissingFiles(ctx, ids, affected)
	if err != nil {
		return 0, fmt.Errorf("purge expired missing files: %w", err)
	}
	s.logger.InfoContext(ctx, "missing files hard-deleted past grace", "count", deleted)

	return int(deleted), nil
}

// UpdateItemMetadata updates the metadata fields of an existing media item.
// Called by the metadata enricher after a successful TMDB lookup.
func (s *Service) UpdateItemMetadata(ctx context.Context, p UpdateItemMetadataParams) (*Item, error) {
	item, err := s.rw.UpdateMediaItemMetadata(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("update item metadata %s: %w", p.ID, err)
	}
	return &item, nil
}

// RenameItemFile renames the on-disk file for an item to match a new
// title — the user-facing half of the metadata editor's "manage your
// collection in perpetuity" promise. The new filename is the
// sanitised title plus the original extension; collisions in the
// same directory get suffixed " (2)", " (3)", … so the rename never
// stomps an unrelated file. media_files.file_path is updated to the
// new path on success.
//
// Single-file types only (home_video, photo). Items with multiple
// files (audiobook chapters, etc.) are skipped — the title→filename
// mapping is ambiguous when N files share one item.
//
// Best-effort: on any failure the on-disk state is left as-is and
// the caller logs a warning. The DB-side title update has already
// committed by the time this runs, so the user sees their edit even
// if the rename couldn't proceed (read-only mount, permission denied,
// etc.).
//
// Returns the new path on success and (existingPath, true) when no
// rename was needed (filename already matches the title).
func (s *Service) RenameItemFile(ctx context.Context, itemID uuid.UUID, newTitle string) (newPath string, renamed bool, err error) {
	files, err := s.ro.ListMediaFilesForItem(ctx, itemID)
	if err != nil {
		return "", false, fmt.Errorf("list files for rename: %w", err)
	}
	if len(files) != 1 {
		// Multi-file: ambiguous which file to rename. Single-file
		// (home_video, photo) is the only supported case.
		return "", false, nil
	}
	f := files[0]
	if f.FilePath == "" {
		return "", false, nil
	}
	dir := filepath.Dir(f.FilePath)
	ext := filepath.Ext(f.FilePath)
	newStem := sanitizeFilenameStem(newTitle)
	target := filepath.Join(dir, newStem+ext)
	if target == f.FilePath {
		return f.FilePath, false, nil
	}
	target = uniqueRenamePath(dir, newStem, ext, func(p string) bool {
		_, statErr := os.Stat(p)
		return statErr == nil
	})
	if err := os.Rename(f.FilePath, target); err != nil {
		return "", false, fmt.Errorf("rename %s -> %s: %w", f.FilePath, target, err)
	}
	if err := s.rw.UpdateMediaFilePath(ctx, f.ID, target); err != nil {
		// Filesystem rename succeeded, DB update failed — try to roll
		// the rename back so the next scan doesn't see two ghosts.
		if rbErr := os.Rename(target, f.FilePath); rbErr != nil {
			s.logger.WarnContext(ctx, "rollback rename after DB update failure",
				"orig", f.FilePath, "target", target, "err", rbErr)
		}
		return "", false, fmt.Errorf("update file_path: %w", err)
	}
	return target, true, nil
}

// TouchItemFileMtime sets the on-disk mtime + atime of the item's
// file(s) to `taken`. Mirrors the date the user typed into the
// metadata editor onto the actual file so any other tool that sorts
// by file date (Finder, Photos.app, Plex's own scanner) sees the
// same value. No-op when the item has no files. Best-effort: per-
// file failures log but don't abort the whole batch.
func (s *Service) TouchItemFileMtime(ctx context.Context, itemID uuid.UUID, taken time.Time) error {
	files, err := s.ro.ListMediaFilesForItem(ctx, itemID)
	if err != nil {
		return fmt.Errorf("list files for mtime touch: %w", err)
	}
	for _, f := range files {
		if f.FilePath == "" {
			continue
		}
		if err := os.Chtimes(f.FilePath, taken, taken); err != nil {
			s.logger.WarnContext(ctx, "chtimes failed",
				"file", f.FilePath, "err", err)
		}
	}
	return nil
}

// UpdateItemLyrics stores tag- or sidecar-derived lyrics on a track.
// Called by the music scanner after reading embedded USLT frames or a
// .lrc sidecar file. Either arg may be nil; the query writes whatever
// combination is passed so a subsequent LRCLIB fallback can fill the
// missing form without clobbering the one we already have.
func (s *Service) UpdateItemLyrics(ctx context.Context, id uuid.UUID, plain, synced *string) error {
	if err := s.rw.UpdateMediaItemLyrics(ctx, id, plain, synced); err != nil {
		return fmt.Errorf("update item lyrics %s: %w", id, err)
	}
	return nil
}

// SetItemKind writes the row's subtype column. Used by the scanner
// to flag OVAs / ONAs / specials on episode rows. Pass an empty
// kind to clear the flag (NULL the column out — the underlying
// query handles "" → NULL via NULLIF).
func (s *Service) SetItemKind(ctx context.Context, id uuid.UUID, kind string) error {
	if err := s.rw.SetMediaItemKind(ctx, id, kind); err != nil {
		return fmt.Errorf("set item kind %s: %w", id, err)
	}
	return nil
}

// SetEpisodeIndexEnd records the last episode a multi-episode file covers
// on its episode row ("S01E01-E02" → 2), or clears it (nil) for a single
// episode. Reports whether the row changed: an unchanged row is not
// rewritten. Used by the scanner when it files or re-reads an episode.
func (s *Service) SetEpisodeIndexEnd(ctx context.Context, id uuid.UUID, indexEnd *int) (bool, error) {
	changed, err := s.rw.SetEpisodeIndexEnd(ctx, id, indexEnd)
	if err != nil {
		return false, fmt.Errorf("set episode index end %s: %w", id, err)
	}
	return changed, nil
}

// EpisodeOrder values: the order a show's episodes are numbered in. A show
// with none of its own follows its library's (libraries.episode_order).
const (
	EpisodeOrderAired    = "aired"
	EpisodeOrderDVD      = "dvd"
	EpisodeOrderAbsolute = "absolute"
)

// ValidEpisodeOrder reports whether s is an episode order.
func ValidEpisodeOrder(s string) bool {
	return s == EpisodeOrderAired || s == EpisodeOrderDVD || s == EpisodeOrderAbsolute
}

// SetShowEpisodeOrder sets a show's own episode order, or clears it (nil)
// so the show follows its library's default. ErrNotFound when id is not a
// live show.
func (s *Service) SetShowEpisodeOrder(ctx context.Context, id uuid.UUID, order *string) error {
	if order != nil && !ValidEpisodeOrder(*order) {
		return fmt.Errorf("invalid episode order %q", *order)
	}
	ok, err := s.rw.SetShowEpisodeOrder(ctx, id, order)
	if err != nil {
		return fmt.Errorf("set show episode order %s: %w", id, err)
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// ListShowsFollowingLibraryEpisodeOrder lists the shows of a library that
// have no episode order of their own — the ones a change to the library's
// default re-numbers.
func (s *Service) ListShowsFollowingLibraryEpisodeOrder(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	ids, err := s.rw.ListShowsFollowingLibraryEpisodeOrder(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list shows following library episode order %s: %w", libraryID, err)
	}
	return ids, nil
}

// UpsertPhotoMetadata writes the per-photo EXIF row, replacing any prior data
// for this item. Called by the scanner after extracting EXIF from an image.
func (s *Service) UpsertPhotoMetadata(ctx context.Context, p PhotoMetadataParams) error {
	if err := s.rw.UpsertPhotoMetadata(ctx, p); err != nil {
		return fmt.Errorf("upsert photo metadata %s: %w", p.ItemID, err)
	}
	return nil
}

// PhotoMetadata is the domain representation of a photo's EXIF data. Returned
// by GetPhotoMetadata for display in the photo viewer.
type PhotoMetadata struct {
	ItemID        uuid.UUID
	TakenAt       *time.Time
	CameraMake    *string
	CameraModel   *string
	LensModel     *string
	FocalLengthMM *float64
	Aperture      *float64
	ShutterSpeed  *string
	ISO           *int32
	Flash         *bool
	Orientation   *int32
	Width         *int32
	Height        *int32
	GPSLat        *float64
	GPSLon        *float64
	GPSAlt        *float64
}

// GetPhotoMetadata returns the EXIF row for a photo item. ErrNotFound when
// the item has no EXIF row (e.g. PNG without an EXIF block).
func (s *Service) GetPhotoMetadata(ctx context.Context, itemID uuid.UUID) (*PhotoMetadata, error) {
	pm, err := s.ro.GetPhotoMetadata(ctx, itemID)
	if err != nil {
		return nil, err
	}
	return pm, nil
}

// ListPhotos returns photo items for a library, joined with EXIF and ordered
// by taken_at desc (with created_at as fallback so EXIF-less files still
// appear). Date range filters by COALESCE(taken_at, created_at).
func (s *Service) ListPhotos(ctx context.Context, p ListPhotosParams) ([]PhotoListItem, error) {
	rows, err := s.ro.ListPhotosByLibrary(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list photos: %w", err)
	}
	return rows, nil
}

// CountPhotos returns the total photo count for a library after applying the
// same date filter as ListPhotos. Used to render pagination totals.
func (s *Service) CountPhotos(ctx context.Context, p ListPhotosParams) (int64, error) {
	n, err := s.ro.CountPhotosByLibrary(ctx, p)
	if err != nil {
		return 0, fmt.Errorf("count photos: %w", err)
	}
	return n, nil
}

// ListPhotoTimeline returns (year, month, count) buckets for the timeline
// sidebar. Always returns the full library — pagination would defeat the
// purpose of a sticky-section index.
func (s *Service) ListPhotoTimeline(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) ([]PhotoTimelineBucket, error) {
	rows, err := s.ro.ListPhotoTimelineBuckets(ctx, libraryID, maxRatingRank, labels)
	if err != nil {
		return nil, fmt.Errorf("list photo timeline: %w", err)
	}
	return rows, nil
}

// ListPhotoMapPoints returns geotagged photos for a library, optionally
// filtered to a bounding box. The result is naturally sparse (only photos
// with EXIF GPS appear); clients should compare the returned count against
// CountPhotoMapPoints to decide whether to show "showing N of M" UI.
func (s *Service) ListPhotoMapPoints(ctx context.Context, p ListPhotoMapPointsParams) ([]PhotoMapPoint, error) {
	rows, err := s.ro.ListPhotoMapPoints(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list photo map points: %w", err)
	}
	return rows, nil
}

// CountPhotoMapPoints returns the total number of geotagged photos in the
// library (ignoring any bbox). Used to surface "you have X mappable photos"
// even when the current view is empty.
func (s *Service) CountPhotoMapPoints(ctx context.Context, libraryID uuid.UUID, maxRatingRank *int, labels itemlabel.Filter) (int64, error) {
	n, err := s.ro.CountPhotoMapPoints(ctx, libraryID, maxRatingRank, labels)
	if err != nil {
		return 0, fmt.Errorf("count photo map points: %w", err)
	}
	return n, nil
}

// normalizeTitle folds a title to a canonical form for deduplication:
// lowercase, diacritics stripped, leading article stripped ("the"/"a"/"an"),
// "&" folded to "and", every non-alphanumeric character removed entirely.
// "The Beatles" and "beatles" both become "beatles"; "AC/DC" and "ACDC" both
// become "acdc"; "Rock & Roll" and "Rock and Roll" both become "rockandroll";
// "Beyoncé" and "Beyonce" both become "beyonce". Punctuation and whitespace
// differences never block a match. Year tokens survive because digits are
// preserved. Kept in sync with the SQL used by ListDuplicateTopLevelItems /
// ListDuplicateChildItems so that runtime find-or-create matches the
// post-scan dedupe pass.
func normalizeTitle(s string) string {
	if folded, _, err := transform.String(newDiacriticStripper(), s); err == nil {
		s = folded
	}
	s = strings.ToLower(s)
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "'", "")
	for _, article := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(s, article) {
			s = s[len(article):]
			break
		}
	}
	// Fold " & " / " and " to a single "and" token so either spelling matches.
	s = andWordRE.ReplaceAllString(s, "and")
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return -1
	}, s)
}

var andWordRE = regexp.MustCompile(`\s+(and|&)\s+`)

// SortTitle is what the scanner sorts an item by: its title in lower case, without a leading
// article.
func SortTitle(title string) string {
	lower := strings.ToLower(title)
	for _, article := range []string{"the ", "a ", "an "} {
		if strings.HasPrefix(lower, article) {
			return strings.TrimPrefix(lower, article)
		}
	}
	return lower
}

// SameTitle reports whether a and b are one title once folded the way
// normalizeTitle folds them: case, diacritics, a leading article,
// punctuation and "&" vs "and" don't count. normalizeTitle keeps only a-z
// and 0-9, so a title in another script ("東京", "Кино") folds to nothing,
// or to its digits alone; SameTitle compares those letters too, or every
// such title would be the same as every other.
func SameTitle(a, b string) bool {
	return titleKeyOf(a) == titleKeyOf(b)
}

// titleKey is a title as SameTitle compares it.
type titleKey struct{ latin, other string }

func titleKeyOf(s string) titleKey {
	return titleKey{latin: normalizeTitle(s), other: otherScriptLetters(s)}
}

// otherScriptLetters returns the letters of s that normalizeTitle drops for
// not being Latin, lowercased and without diacritics. Latin letters it drops
// ("ø", "ß") stay out, so for a Latin title SameTitle says exactly what
// normalizeTitle says.
func otherScriptLetters(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return ""
	}
	if folded, _, err := transform.String(newDiacriticStripper(), s); err == nil {
		s = folded
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// lockCreate takes the per-key lock that serializes FindOrCreate* calls for
// the same (library, type, title, year) tuple, preventing duplicate inserts,
// and returns its release. The songs of one album can have several years.
func (s *Service) lockCreate(p CreateItemParams) (unlock func()) {
	year := ""
	if p.Year != nil && p.Album == nil {
		year = fmt.Sprint(*p.Year)
	}
	key := fmt.Sprintf("%s:%s:%s:%s", p.LibraryID, p.Type, normalizeTitle(p.Title), year)
	return s.createMu.Lock(key)
}

// FindOrCreateItem looks up a media item by title (and year if provided) within
// a library. If none is found it creates one with the supplied params, unless
// the library remembers one whose files are missing: that is back then (recall).
// This is used by the local scanner to ensure every file has an owning item.
// Searches on rw (not ro) to avoid creating duplicates due to replication lag.
// Serialized per (library, type, title, year) to prevent concurrent duplicate inserts.
//
// Within a scan (WithScanCache) repeated lookups for the same params resolve
// through the scan's cache: one primary-key read instead of the title lookups.
func (s *Service) FindOrCreateItem(ctx context.Context, p CreateItemParams) (*Item, error) {
	defer s.lockCreate(p)()

	cache, key := s.scanCacheFor(ctx, scanKindItem, p)
	if cache != nil {
		if it := s.cachedItem(ctx, cache, scanKindItem, key, p); it != nil {
			return it, nil
		}
	}
	remember := func(it *Item) *Item {
		if cache != nil {
			cache.put(key, it.ID)
		}
		return it
	}

	found, err := s.findItem(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("find media item: %w", err)
	}
	if found != nil {
		return remember(found), nil
	}
	if back, err := s.recall(ctx, p); err != nil {
		return nil, fmt.Errorf("recall media item: %w", err)
	} else if back != nil {
		return remember(back), nil
	}
	item, err := s.createItem(ctx, p)
	if err != nil {
		// If a concurrent goroutine just created the same item, retry search.
		if found, ferr := s.findItem(ctx, p); ferr == nil && found != nil {
			return remember(found), nil
		}
		return nil, fmt.Errorf("create media item: %w", err)
	}
	return remember(&item), nil
}

// findItem looks an item up by its title, or a home video by its file.
func (s *Service) findItem(ctx context.Context, p CreateItemParams) (*Item, error) {
	if p.FileKey != "" {
		return s.findByFile(ctx, p)
	}
	return s.findItemByTitle(ctx, p), nil
}

// scanCacheFor returns the scan cache on ctx and p's key in it, or nil when
// there is no cache or p can't be cached (see cacheable).
func (s *Service) scanCacheFor(ctx context.Context, kind byte, p CreateItemParams) (*ScanCache, string) {
	cache := scanCacheFrom(ctx)
	if cache == nil || !cacheable(kind, p) {
		return nil, ""
	}
	return cache, scanCacheKey(kind, p)
}

func (s *Service) findItemByTitle(ctx context.Context, p CreateItemParams) *Item {
	if p.Title == "" {
		return nil
	}
	// External-ID match wins when the caller supplied one. A folder
	// like `My Hero Academia {tmdb-65930}/Season 1/...` carries the
	// authoritative TMDB id, and matching by id collapses onto the
	// canonical row even when the parsed title differs from what's
	// in the DB ("Frieren" folder → "Frieren: Beyond Journey's End"
	// canonical row from TMDB). Without this the title fallback
	// would create a fresh duplicate row instead.
	if p.TMDBID != nil && *p.TMDBID > 0 {
		if found, err := s.rw.GetMediaItemByTMDBID(ctx, p.LibraryID, *p.TMDBID); err == nil && found.Type == p.Type {
			return &found
		}
	}
	// Exact-match lookup aligned with the unique partial index. This avoids
	// the LIMIT 10 full-text search missing a show whose title is also present
	// in its episodes' filenames (which would otherwise crowd out the show row).
	if found, err := s.rw.FindTopLevelItemByTitleYear(ctx, p.LibraryID, p.Type, p.Title, p.Year); err == nil && found != nil {
		return found
	}
	// Flexible lookup: matches title or original_title case-insensitively, ignores year.
	// Catches the post-enrichment duplicate case where TMDB renamed the row or
	// added a year that wasn't present in the raw filename.
	if flex, err := s.rw.FindTopLevelItemsByTitleFlexible(ctx, p.LibraryID, p.Type, p.Title); err == nil && len(flex) > 0 {
		if found := pickFlexibleMatch(flex, p.Year); found != nil {
			return found
		}
	}
	results, err := s.rw.SearchMediaItems(ctx, p.LibraryID, p.Title, 10)
	if err != nil {
		return nil
	}
	normP := normalizeTitle(p.Title)
	for i := range results {
		r := &results[i]
		if r.Type != p.Type {
			continue
		}
		if normalizeTitle(r.Title) != normP {
			continue
		}
		if p.Year != nil && r.Year != nil && *r.Year != *p.Year {
			continue
		}
		return r
	}
	return nil
}

// pickFlexibleMatch chooses the best candidate from FindTopLevelItemsByTitleFlexible
// given the scanner-side year (which may be nil). Rules:
//   - If scanner has no year, return the first candidate (already ordered by
//     enrichment richness in SQL).
//   - If scanner has a year, prefer a candidate with the same year. If none
//     match and a candidate has no year, return that one (un-enriched row
//     waiting to be enriched). Otherwise return nil — different years means
//     different shows that happen to share a title.
func pickFlexibleMatch(candidates []Item, year *int) *Item {
	if len(candidates) == 0 {
		return nil
	}
	if year == nil {
		c := candidates[0]
		return &c
	}
	var noYear *Item
	for i := range candidates {
		c := &candidates[i]
		if c.Year != nil && *c.Year == *year {
			return c
		}
		if c.Year == nil && noYear == nil {
			noYear = c
		}
	}
	return noYear
}

// TrackDisc is the disc a track sorts and matches under: its disc number,
// or 1 when none is stored (a single-disc album, a file without a disc tag,
// or a row from before disc numbers were kept).
func TrackDisc(disc *int) int {
	if disc == nil {
		return 1
	}
	return *disc
}

// FillTrackPosition sets a track's track number and/or disc number where
// they are unset, or an audiobook chapter's number (chapters have no disc).
// Fill-only: nil arguments and values already stored are left alone, so a
// heal never rewrites a number the item already has. Reports whether
// anything was written.
func (s *Service) FillTrackPosition(ctx context.Context, id uuid.UUID, index, disc *int) (bool, error) {
	if index == nil && disc == nil {
		return false, nil
	}
	changed, err := s.rw.FillTrackPosition(ctx, id, index, disc)
	if err != nil {
		return false, fmt.Errorf("fill track position %s: %w", id, err)
	}
	return changed, nil
}

// ListFoldedTrackItemIDs returns the tracks in a library that hold two or
// more active files: a genuine second copy of one recording, or a fold an
// older scanner made by matching disc 2's track 1 to disc 1's. Read from rw
// because the scan acts on it straight away.
func (s *Service) ListFoldedTrackItemIDs(ctx context.Context, libraryID uuid.UUID) ([]uuid.UUID, error) {
	ids, err := s.rw.ListFoldedTrackItemIDs(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list folded tracks %s: %w", libraryID, err)
	}
	return ids, nil
}

// UpdateItemTitle sets an item's title and sort title and nothing else.
// UpdateItemMetadata would also rewrite year, genres, duration and the rest
// from its params, which a caller holding only a new title doesn't have.
// ErrConflict when another item has that title already (see createItem).
func (s *Service) UpdateItemTitle(ctx context.Context, id uuid.UUID, title, sortTitle string) error {
	err := s.rw.UpdateMediaItemTitle(ctx, id, title, sortTitle)
	if name, taken := takenBy(err); taken {
		return fmt.Errorf("update item title %s: %w (%s)", id, ErrConflict, name)
	}
	if err != nil {
		return fmt.Errorf("update item title %s: %w", id, err)
	}
	return nil
}

// UpdateItemDuration sets an item's duration and nothing else: the scanner's
// write when a probe finds a track's length changed. Through
// UpdateItemMetadata, with only a title and a duration to give, it blanked
// the track's year, genres, tags and artist.
func (s *Service) UpdateItemDuration(ctx context.Context, id uuid.UUID, durationMS int64) error {
	if err := s.rw.UpdateMediaItemDuration(ctx, id, durationMS); err != nil {
		return fmt.Errorf("update item duration %s: %w", id, err)
	}
	return nil
}

// UpdateItemPosterPath sets an item's poster path and nothing else: the
// scanner's write of a photo's own file, or a book's cover, as its poster.
// Same reason as UpdateItemDuration.
func (s *Service) UpdateItemPosterPath(ctx context.Context, id uuid.UUID, posterPath string) error {
	if err := s.rw.UpdateMediaItemPosterPath(ctx, id, posterPath); err != nil {
		return fmt.Errorf("update item poster %s: %w", id, err)
	}
	return nil
}

// UpdateItemTakenAt sets an item's originally_available_at and nothing else:
// a photo's EXIF capture date. Same reason as UpdateItemDuration.
func (s *Service) UpdateItemTakenAt(ctx context.Context, id uuid.UUID, takenAt time.Time) error {
	if err := s.rw.UpdateMediaItemTakenAt(ctx, id, takenAt); err != nil {
		return fmt.Errorf("update item taken date %s: %w", id, err)
	}
	return nil
}

// StoredTrackDisc reads a track's disc as stored now. Read from rw: the
// scanner checks it right after another file of the same fold may have
// filled it in, which a replica may not show yet.
func (s *Service) StoredTrackDisc(ctx context.Context, id uuid.UUID) (*int, error) {
	disc, err := s.rw.GetTrackDiscNumber(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read track disc %s: %w", id, err)
	}
	return disc, nil
}

// FindTopLevelItem looks up a top-level item (parent_id IS NULL) by
// library+type+title without creating one. Returns (nil, nil) if not found.
// Used by the music scanner to decide whether a collab tag like
// "Elton John & Bonnie Raitt" should be folded into an existing "Elton John".
func (s *Service) FindTopLevelItem(ctx context.Context, libraryID uuid.UUID, itemType, title string) (*Item, error) {
	if title == "" {
		return nil, nil
	}
	p := CreateItemParams{LibraryID: libraryID, Type: itemType, Title: title}
	if found := s.findItemByTitle(ctx, p); found != nil {
		return found, nil
	}
	return nil, nil
}

// FindOrCreateHierarchyItem finds an existing media item matching
// (library_id, type, title, parent_id), brings back a remembered one (recall),
// or creates one. This supports the artist->album->track hierarchy used by
// music libraries and the show->season->episode hierarchy used by TV libraries.
//
// Unlike FindOrCreateItem (which uses full-text search), this method uses
// ListMediaItemChildren for parented items and SearchMediaItems for top-level
// items, then filters by normalized title. This ensures hierarchical items
// (artists, albums, seasons) are matched precisely within their parent context.
//
// Within a scan (WithScanCache) repeated lookups for the same params resolve
// through the scan's cache, as for FindOrCreateItem.
func (s *Service) FindOrCreateHierarchyItem(ctx context.Context, p CreateItemParams) (*Item, error) {
	defer s.lockCreate(p)()

	cache, key := s.scanCacheFor(ctx, scanKindHierarchy, p)
	remember := func(it *Item) *Item {
		if cache != nil {
			cache.put(key, it.ID)
			if p.Album != nil {
				cache.addToAlbum(it.ID, p.Album)
			}
		}
		return it
	}
	if cache != nil {
		if it := s.cachedItem(ctx, cache, scanKindHierarchy, key, p); it != nil {
			return remember(it), nil
		}
	}

	if found := s.findHierarchyItem(ctx, p); found != nil {
		found, err := s.renamedArtist(ctx, found, p)
		if err != nil {
			return nil, fmt.Errorf("rename artist: %w", err)
		}
		return remember(found), nil
	}
	if back, err := s.recall(ctx, p); err != nil {
		return nil, fmt.Errorf("recall hierarchy item: %w", err)
	} else if back != nil {
		return remember(back), nil
	}
	item, err := s.moveOrCreate(ctx, p)
	if err != nil {
		// Concurrent insert race — retry search.
		if found := s.findHierarchyItem(ctx, p); found != nil {
			return remember(found), nil
		}
		return nil, fmt.Errorf("create hierarchy item: %w", err)
	}
	return remember(&item), nil
}

// findHierarchyItem searches for a matching item in the hierarchy.
// For parented items it lists children of the parent; for top-level items
// it uses the full-text search index.
// When Index is set on the params, parented items are matched by type+index
// (e.g. season 1, episode 3) which is more reliable than title matching for
// items whose title may change after enrichment.
//
// Tracks are numbered per disc, so for them the index match also requires
// the same disc (TrackDisc: nil reads as disc 1) — otherwise disc 2 track 1
// resolves to disc 1 track 1 and its file is folded into that item. A title
// match is refused only when the sibling's disc is known and differs: a
// sibling with no stored disc may be a row from before discs were stored,
// and must still be found by title so its disc can be filled in rather
// than a duplicate created. Other types carry no disc, so both guards are
// no-ops for them.
//
// A sibling matching on both index and title wins over one matching on
// either alone. Two siblings can share a number — a file whose name and
// tags disagree, an album whose numbers are being filled in by a rescan —
// and the first one in index order must not take a file that plainly
// belongs to the other.
//
// With one title and two numbers they are two items: an album can have two
// "Interlude"s, and an episode be called like its neighbour's number. Unless
// the file is on that one already, and its tags were corrected. Or another
// song has the number: then this one is from an edition of the album that has
// them in another order. A song without a number that isn't found by its title
// is still the one that its file is on, if that is on the album.
//
// Titles compare as SameTitle has them. normalizeTitle alone folds a title
// in another script ("東京", "Кино") to nothing, so each such sibling
// matched every other by title: every file of a Japanese album resolved to
// its first track, and every Japanese album of an artist to the first one.
func (s *Service) findHierarchyItem(ctx context.Context, p CreateItemParams) *Item {
	if p.ParentID != nil {
		// Parented item: search among siblings.
		children, err := s.rw.ListMediaItemChildren(ctx, *p.ParentID)
		if err != nil {
			return nil
		}
		if p.Album != nil {
			return s.findAlbum(ctx, p, children)
		}
		pKey := titleKeyOf(p.Title) // loop-invariant; hoist out (see findItemByTitle)
		pDisc := TrackDisc(p.DiscNumber)
		number := p.number()
		var partial, namesake *Item
		for i := range children {
			c := &children[i]
			if c.Type != p.Type {
				continue
			}
			byIndex, byTitle := siblingMatch(c, p, pKey, pDisc)
			switch {
			case byIndex && byTitle:
				return c
			case byTitle && number != nil && c.Index != nil && *c.Index != *number:
				if former := p.FormerItem != nil && *p.FormerItem == c.ID; former || namesake == nil {
					namesake = c
				}
			case partial == nil && (byIndex || byTitle):
				partial = c
			}
		}
		if namesake != nil && (p.FormerItem != nil && *p.FormerItem == namesake.ID ||
			p.Type == "track" && partial != nil && titleKeyOf(partial.Title) != pKey) {
			return namesake
		}
		if partial == nil && p.Type == "track" && number == nil && p.FormerItem != nil {
			if i := slices.IndexFunc(children, func(c Item) bool { return c.ID == *p.FormerItem }); i >= 0 {
				return &children[i]
			}
		}
		return partial
	}

	// Top-level item (e.g. show, artist): use full-text search.
	if p.Title == "" {
		return nil
	}
	if found := s.findItemByTitle(ctx, p); found != nil {
		return found
	}
	// Folder fallback for shows: every title key can miss after a Fix Match
	// rename, but the canonical row's existing episode files still live in
	// this folder — resolve through them rather than creating a duplicate.
	if p.Type == "show" && p.FolderPath != "" {
		return s.findShowByFolder(ctx, p)
	}
	return nil
}

// siblingMatch reports whether child c of p's parent matches p by index and/or
// by title (see findHierarchyItem). pKey and pDisc are titleKeyOf(p.Title) and
// TrackDisc(p.DiscNumber), hoisted by callers that loop.
func siblingMatch(c *Item, p CreateItemParams, pKey titleKey, pDisc int) (byIndex, byTitle bool) {
	// Index-based matching (seasons, episodes, tracks) is the more
	// reliable key: titles can change after enrichment.
	byIndex = p.Index != nil && c.Index != nil && *c.Index == *p.Index &&
		TrackDisc(c.DiscNumber) == pDisc
	// Title matching covers named items and unnumbered rows.
	byTitle = p.Title != "" && titleKeyOf(c.Title) == pKey &&
		(c.DiscNumber == nil || *c.DiscNumber == pDisc)
	return byIndex, byTitle
}

// number is the number that p has among its siblings, if it is known.
func (p *CreateItemParams) number() *int {
	if p.Index != nil {
		return p.Index
	}
	return p.Number
}

// moveOrCreate makes a new item. But an episode that was on another show by
// mistake, with nothing else on its item, moves that one: the watch progress is
// the episode's. So do songs, albums and artists whose tags were corrected, and
// chapters and books of one file that were moved.
func (s *Service) moveOrCreate(ctx context.Context, p CreateItemParams) (Item, error) {
	if p.Corrected != nil {
		if item := p.Corrected(); item != nil {
			moved, err := true, error(nil)
			switch {
			case p.Type == "audiobook" || p.Type == "audiobook_chapter":
				err = s.refileBook(ctx, item, p)
			case p.Type != "artist":
				err = s.rw.RefileMusicItem(ctx, item.ID, p)
			case slices.Contains(item.LockedFields, FieldTitle):
				return *item, nil // the name is an admin's
			default:
				moved, err = s.rw.RenameArtist(ctx, item.ID, p)
			}
			if err != nil {
				return Item{}, err
			}
			if moved {
				return s.rw.GetMediaItem(ctx, item.ID)
			}
		}
	}
	if p.Type == "episode" && p.FormerItem != nil && p.ParentID != nil {
		item, err := s.liveItem(ctx, *p.FormerItem)
		if err != nil {
			return Item{}, err
		}
		if item != nil && item.Type == p.Type && sameNumber(item.Index, p.Index) {
			if err := s.rw.MoveEpisode(ctx, item.ID, *p.ParentID, p.Title); err != nil {
				return Item{}, err
			}
			return s.rw.GetMediaItem(ctx, item.ID)
		}
	}
	return s.makeItem(ctx, p)
}

// makeItem stores a new item. If it is something of an audiobook, it notes that this scan has
// made it, for TakePlace.
func (s *Service) makeItem(ctx context.Context, p CreateItemParams) (Item, error) {
	item, err := s.rw.CreateMediaItem(ctx, p)
	if cache := scanCacheFrom(ctx); cache != nil && err == nil {
		switch p.Type {
		case "book_author", "book_series", "audiobook", "audiobook_chapter":
			cache.made.Store(item.ID, true)
		}
	}
	return item, err
}

// renamedArtist returns the artist whom the songs were by until now, instead of one who has
// been found by the name that all of them have now, if that one has only come with the first
// ones that had it (IsArtistRenamed). The older one gets the name and the albums.
func (s *Service) renamedArtist(ctx context.Context, found *Item, p CreateItemParams) (*Item, error) {
	if p.Type != "artist" || p.FormerItem == nil || *p.FormerItem == found.ID || p.Corrected == nil {
		return found, nil
	}
	if renamed, err := s.rw.IsArtistRenamed(ctx, *p.FormerItem, found.ID); err != nil || !renamed {
		return found, err
	}
	older := p.Corrected()
	if older == nil || older.ID != *p.FormerItem {
		return found, nil
	}
	if err := s.applyDedupePairs(ctx, []DuplicatePair{{LoserID: found.ID, SurvivorID: older.ID}}, p.Type, &DedupeResult{}); err != nil {
		return nil, err
	}
	if _, err := s.rw.RenameArtist(ctx, older.ID, p); err != nil {
		return nil, err
	}
	item, err := s.rw.GetMediaItem(ctx, older.ID)
	return &item, err
}

func mapNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// DedupeResult summarizes the outcome of DedupeTopLevelItems.
type DedupeResult struct {
	MergedItems    int `json:"merged_items"`    // top-level shows/movies soft-deleted
	MergedSeasons  int `json:"merged_seasons"`  // duplicate seasons collapsed
	MergedEpisodes int `json:"merged_episodes"` // duplicate episodes collapsed
	ReparentedRows int `json:"reparented_rows"` // children moved to a survivor
}

// DedupeTopLevelItems finds duplicate top-level items (movies, shows) in the
// given library — or every library if libraryID is nil — and merges each
// duplicate into the most-enriched survivor. For shows it walks seasons and
// episodes, merging by index (collisions cause file reparenting; new
// children are simply moved). After children are moved, losers are
// soft-deleted. Safe to run repeatedly.
//
// Only identical normalized titles merge. A title that merely extends
// another ("Adventure Time Distant Lands" beside "Adventure Time", "Law &
// Order Special Victims Unit" beside "Law & Order") is usually a different
// show, so it is never merged here: the enricher's mergeIsSafe refuses the
// same shape even when TMDB returns one id for both, and Fix Match is the
// way to fold a genuine one.
func (s *Service) DedupeTopLevelItems(ctx context.Context, itemType string, libraryID *uuid.UUID) (DedupeResult, error) {
	var res DedupeResult
	exactPairs, err := s.rw.ListDuplicateTopLevelItems(ctx, itemType, libraryID)
	if err != nil {
		return res, fmt.Errorf("list duplicate top-level items: %w", err)
	}
	if err := s.applyDedupePairs(ctx, exactPairs, itemType, &res); err != nil {
		return res, err
	}
	return res, nil
}

// DedupeTopLevelItemsIn is DedupeTopLevelItems for one library, limited to
// the duplicate groups that hold a top-level item of the scope (itemIDs and
// their ancestors). A directory scan passes the items it touched, so an arr
// import still collapses the duplicate it just created without regrouping
// every title of the library. A no-op for an empty scope.
func (s *Service) DedupeTopLevelItemsIn(ctx context.Context, itemType string, libraryID uuid.UUID, itemIDs []uuid.UUID) (DedupeResult, error) {
	var res DedupeResult
	if len(itemIDs) == 0 {
		return res, nil
	}
	exactPairs, err := s.rw.ListDuplicateTopLevelItemsIn(ctx, itemType, libraryID, itemIDs)
	if err != nil {
		return res, fmt.Errorf("list duplicate top-level items in scope: %w", err)
	}
	if err := s.applyDedupePairs(ctx, exactPairs, itemType, &res); err != nil {
		return res, err
	}
	return res, nil
}

// ScopeAncestors returns the live items of itemType in the library among
// itemIDs and their ancestors, read now: after a merge, an album that moved
// to a surviving artist is found under the survivor.
func (s *Service) ScopeAncestors(ctx context.Context, libraryID uuid.UUID, itemType string, itemIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(itemIDs) == 0 {
		return nil, nil
	}
	return s.rw.ListScopeAncestors(ctx, libraryID, itemType, itemIDs)
}

// GetItemByTMDBID looks up a top-level item in the given library by its
// TMDB id. Used by Fix Match's pre-flight check: if the chosen TMDB id is
// already attached to a different row, Fix Match merges into that row
// instead of trying to update the current row's title (which would clash
// with the survivor's on the unique-title constraint).
func (s *Service) GetItemByTMDBID(ctx context.Context, libraryID uuid.UUID, tmdbID int) (*Item, error) {
	item, err := s.rw.GetMediaItemByTMDBID(ctx, libraryID, tmdbID)
	if err != nil {
		return nil, mapNotFound(err)
	}
	return &item, nil
}

// FindTopLevelItemByTitleYear locates a top-level row matching the
// (library, type, title, year) tuple — the same key the
// idx_media_items_library_type_title_year unique partial index
// enforces. Used by Fix Match's title+year pre-flight: when the
// chosen TMDB id resolves to canonical metadata that an NFO-only
// sibling row already carries, redirect the UPDATE at that sibling
// (so it gets the TMDB id) and merge the current row into it.
func (s *Service) FindTopLevelItemByTitleYear(ctx context.Context, libraryID uuid.UUID, itemType, title string, year *int) (*Item, error) {
	return s.rw.FindTopLevelItemByTitleYear(ctx, libraryID, itemType, title, year)
}

// MergeIntoTopLevel merges a loser top-level item into a survivor in the
// same library: reparents seasons/episodes (collisions merge recursively),
// reparents files, soft-deletes the loser. Wraps the same applyDedupePairs
// path that DedupeTopLevelItems uses, but for an explicit known pair
// rather than a query-discovered one. Used by Fix Match when the chosen
// TMDB id is already attached to a different row in the same library.
// Safe to call when loser == survivor (no-op).
func (s *Service) MergeIntoTopLevel(ctx context.Context, loserID, survivorID uuid.UUID, itemType string) error {
	if loserID == survivorID {
		return nil
	}
	pairs := []DuplicatePair{{LoserID: loserID, SurvivorID: survivorID}}
	var res DedupeResult
	return s.applyDedupePairs(ctx, pairs, itemType, &res)
}

// MergeCollabArtists finds collaboration-style artist rows ("Elton John &
// Bonnie Raitt", "The Black Eyed Peas, CL") whose primary name already exists
// as a standalone artist in the same library, and merges the collab row into
// the primary. This catches collab tags scanned before the primary artist
// existed (scan-order dependent). Safe to run repeatedly.
func (s *Service) MergeCollabArtists(ctx context.Context, libraryID *uuid.UUID) (DedupeResult, error) {
	var res DedupeResult
	pairs, err := s.rw.ListCollabArtistMerges(ctx, libraryID)
	if err != nil {
		return res, fmt.Errorf("list collab artist merges: %w", err)
	}
	if err := s.applyDedupePairs(ctx, pairs, "artist", &res); err != nil {
		return res, err
	}
	return res, nil
}

// DedupeChildItems finds duplicate parented items of the given type under a
// specific parent — or every parent if parentID is nil — and merges each into
// the most-enriched survivor. Use case: collapse duplicate album rows under
// one artist caused by inconsistent tag spellings across a release's tracks.
// Two albums that only have the title in common stay two (sameAlbums).
// Safe to run repeatedly.
func (s *Service) DedupeChildItems(ctx context.Context, itemType string, parentID *uuid.UUID) (DedupeResult, error) {
	var res DedupeResult
	pairs, err := s.rw.ListDuplicateChildItems(ctx, itemType, parentID)
	if err != nil {
		return res, fmt.Errorf("list duplicate child items: %w", err)
	}
	if itemType == "album" {
		if pairs, err = s.sameAlbums(ctx, pairs); err != nil {
			return res, fmt.Errorf("tell albums of one title apart: %w", err)
		}
	}
	if err := s.applyDedupePairs(ctx, pairs, itemType, &res); err != nil {
		return res, err
	}
	return res, nil
}

// MergeCrossParentAudiobooks finds audiobook rows in a library whose
// normalized title collides regardless of which book_author / book_series
// they're parented under, and merges each duplicate into the survivor.
// The survivor is chosen as the row a user can actually play (has files
// or chapter children with files), tie-breaking by poster_path, tmdb_id,
// then created_at. Chapters and files reparent to the survivor; the
// loser audiobook is soft-deleted. Empty-author cleanup happens
// separately via PruneEmptyBookAuthors.
//
// Why this exists alongside DedupeChildItems: the existing dedup pass
// only collapses rows under the same parent. Multi-file audiobooks
// whose chapter files carry inconsistent AlbumArtist tags can land
// under two different authors, where same-parent dedup never sees
// them as duplicates. Safe to run repeatedly.
func (s *Service) MergeCrossParentAudiobooks(ctx context.Context, libraryID uuid.UUID) (DedupeResult, error) {
	var res DedupeResult
	pairs, err := s.rw.ListLibraryAudiobookDuplicates(ctx, libraryID)
	if err != nil {
		return res, fmt.Errorf("list cross-parent audiobook duplicates: %w", err)
	}
	if err := s.applyDedupePairs(ctx, pairs, "audiobook", &res); err != nil {
		return res, err
	}
	return res, nil
}

// RepairMergedAudiobooks undoes the damage the old post-scan dedupe did in
// one library. That dedupe compared audiobooks by original_title, which
// holds the author, so it folded every book by one author into one survivor:
// the others were soft-deleted and their files and chapters moved onto it.
// This restores those books (and their chapters) and marks the affected
// authors' files for re-import, so the scan that follows files each one
// under its own book again; the rows left empty are cleaned up at the end of
// that scan. Only books deleted before the repair cutoff count (migration
// 00033), so this acts once per library. Returns the books restored and the
// files marked. Must run before a full scan's file pass.
func (s *Service) RepairMergedAudiobooks(ctx context.Context, libraryID uuid.UUID) (restored int, reimport int64, err error) {
	authors, err := s.rw.RestoreMergedAudiobooks(ctx, libraryID)
	if err != nil {
		return 0, 0, fmt.Errorf("restore merged audiobooks: %w", err)
	}
	if len(authors) == 0 {
		return 0, 0, nil
	}
	seen := make(map[string]struct{}, len(authors))
	distinct := make([]string, 0, len(authors))
	for _, a := range authors {
		if _, dup := seen[a]; !dup {
			seen[a] = struct{}{}
			distinct = append(distinct, a)
		}
	}
	n, err := s.rw.ForceReimportAudiobookFiles(ctx, libraryID, distinct)
	if err != nil {
		return len(authors), 0, fmt.Errorf("mark merged audiobook files for re-import: %w", err)
	}
	return len(authors), n, nil
}

// PrunePhantomAudiobooks soft-deletes audiobook rows in the library that
// have neither active media_files of their own nor any audiobook_chapter
// children with files. These appear as broken tiles in the UI ("No
// playable file found" when clicked) and are scanner-byproducts of
// misaligned tag passes. Returns the number of rows soft-deleted. Safe
// to run repeatedly.
func (s *Service) PrunePhantomAudiobooks(ctx context.Context, libraryID uuid.UUID) (int, error) {
	ids, err := s.rw.ListPhantomAudiobooks(ctx, libraryID)
	if err != nil {
		return 0, fmt.Errorf("list phantom audiobooks: %w", err)
	}
	for _, id := range ids {
		if err := s.rw.SoftDeleteMediaItem(ctx, id); err != nil {
			return 0, fmt.Errorf("soft-delete phantom audiobook %s: %w", id, err)
		}
	}
	return len(ids), nil
}

// PruneEmptyBookAuthors soft-deletes book_author and book_series rows in
// the library that no book is left of.
// Run after MergeCrossParentAudiobooks so authors left empty by chapter
// reparenting collapse cleanly. Returns the number of rows soft-deleted.
// Safe to run repeatedly.
func (s *Service) PruneEmptyBookAuthors(ctx context.Context, libraryID uuid.UUID) (int, error) {
	ids, err := s.rw.ListEmptyBookAuthors(ctx, libraryID)
	if err != nil {
		return 0, fmt.Errorf("list empty book_authors: %w", err)
	}
	for _, id := range ids {
		if err := s.rw.SoftDeleteMediaItem(ctx, id); err != nil {
			return 0, fmt.Errorf("soft-delete empty author %s: %w", id, err)
		}
	}
	return len(ids), nil
}

// UpsertEventCollection finds-or-creates the event_folder collection
// for (libraryID, name). Used by the home_video scanner to attach
// every file under `<root>/<EventFolder>/...` to the same collection,
// so the library page can render an "Events" shelf without forcing the
// user to hand-build collections.
func (s *Service) UpsertEventCollection(ctx context.Context, libraryID uuid.UUID, name string) (uuid.UUID, error) {
	id, err := s.rw.UpsertEventCollection(ctx, libraryID, name)
	if err != nil {
		return uuid.Nil, fmt.Errorf("upsert event collection %s/%s: %w", libraryID, name, err)
	}
	return id, nil
}

// AddItemToCollection inserts the (collection, item) pair if absent.
// Idempotent — safe to call on every scan pass.
func (s *Service) AddItemToCollection(ctx context.Context, collectionID, mediaItemID uuid.UUID) error {
	if err := s.rw.AddItemToCollection(ctx, collectionID, mediaItemID); err != nil {
		return fmt.Errorf("add item %s to collection %s: %w", mediaItemID, collectionID, err)
	}
	return nil
}

// ListEventCollectionsForLibrary returns the auto-created event_folder
// collections under one library. Used by the home_video library page
// to render an "Events" shelf above the date-bucketed grid.
func (s *Service) ListEventCollectionsForLibrary(ctx context.Context, libraryID uuid.UUID) ([]EventCollection, error) {
	out, err := s.rw.ListEventCollectionsForLibrary(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("list event collections %s: %w", libraryID, err)
	}
	return out, nil
}

func (s *Service) applyDedupePairs(ctx context.Context, pairs []DuplicatePair, itemType string, res *DedupeResult) error {
	for _, pair := range pairs {
		mergedSeasons, mergedEps, reparented, err := s.mergeChildren(ctx, pair.LoserID, pair.SurvivorID, itemType)
		if err != nil {
			return fmt.Errorf("merge %s into %s: %w", pair.LoserID, pair.SurvivorID, err)
		}
		res.MergedSeasons += mergedSeasons
		res.MergedEpisodes += mergedEps
		res.ReparentedRows += reparented
		if err := s.rw.ReparentMediaFilesByItem(ctx, pair.LoserID, pair.SurvivorID); err != nil {
			return fmt.Errorf("reparent files for %s: %w", pair.LoserID, err)
		}
		if err := s.rw.SoftDeleteMediaItem(ctx, pair.LoserID); err != nil {
			return fmt.Errorf("soft-delete loser %s: %w", pair.LoserID, err)
		}
		res.MergedItems++
	}
	return nil
}

// mergeChildren merges loser's direct children into survivor. For each loser
// child it picks a matching survivor child by index (seasons) or by index
// (episodes); on collision it recursively merges and soft-deletes the loser
// child. Otherwise it reparents the loser child to survivor. Returns counts
// of merged seasons, merged episodes, and rows reparented (not merged).
func (s *Service) mergeChildren(ctx context.Context, loserID, survivorID uuid.UUID, parentType string) (mergedSeasons, mergedEps, reparented int, err error) {
	loserKids, err := s.rw.ListMediaItemChildren(ctx, loserID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("list loser children: %w", err)
	}
	if len(loserKids) == 0 {
		return 0, 0, 0, nil
	}
	survivorKids, err := s.rw.ListMediaItemChildren(ctx, survivorID)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("list survivor children: %w", err)
	}
	// Index survivor children by (type, disc, index) for O(1) collision
	// lookup. The disc keeps two albums' disc 1 track 3 and disc 2 track 3
	// apart; seasons and episodes have no disc, so it is constant for them.
	type key struct {
		t    string
		disc int
		idx  int
	}
	byKey := make(map[key]*Item, len(survivorKids))
	for i := range survivorKids {
		c := &survivorKids[i]
		if c.Index == nil {
			continue
		}
		byKey[key{c.Type, TrackDisc(c.DiscNumber), *c.Index}] = c
	}
	for i := range loserKids {
		lk := &loserKids[i]
		if lk.Index == nil {
			// No index — reparent unconditionally.
			if err := s.rw.ReparentMediaItem(ctx, lk.ID, &survivorID); err != nil {
				return 0, 0, 0, fmt.Errorf("reparent %s: %w", lk.ID, err)
			}
			reparented++
			continue
		}
		match, collide := byKey[key{lk.Type, TrackDisc(lk.DiscNumber), *lk.Index}]
		if !collide {
			if err := s.rw.ReparentMediaItem(ctx, lk.ID, &survivorID); err != nil {
				return 0, 0, 0, fmt.Errorf("reparent %s: %w", lk.ID, err)
			}
			reparented++
			continue
		}
		// Collision: recurse so episodes under a duplicate season get merged
		// into the survivor season's episodes (by episode index).
		ms, me, rp, err := s.mergeChildren(ctx, lk.ID, match.ID, lk.Type)
		if err != nil {
			return 0, 0, 0, err
		}
		mergedSeasons += ms
		mergedEps += me
		reparented += rp
		if err := s.rw.ReparentMediaFilesByItem(ctx, lk.ID, match.ID); err != nil {
			return 0, 0, 0, fmt.Errorf("reparent files for %s: %w", lk.ID, err)
		}
		if err := s.rw.SoftDeleteMediaItem(ctx, lk.ID); err != nil {
			return 0, 0, 0, fmt.Errorf("soft-delete %s: %w", lk.ID, err)
		}
		switch lk.Type {
		case "season":
			mergedSeasons++
		case "episode":
			mergedEps++
		}
	}
	_ = parentType
	return mergedSeasons, mergedEps, reparented, nil
}
