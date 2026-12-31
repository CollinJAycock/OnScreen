package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/domain/ratings"
	"github.com/onscreen/onscreen/internal/domain/watchevent"
	"github.com/onscreen/onscreen/internal/domain/watchlimit"
	"github.com/onscreen/onscreen/internal/ffsafe"
	"github.com/onscreen/onscreen/internal/intromarker"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/notification"
	"github.com/onscreen/onscreen/internal/observability"
	"github.com/onscreen/onscreen/internal/scanner"
	"github.com/onscreen/onscreen/internal/streaming"
	"github.com/onscreen/onscreen/internal/subtitles/ocr"
	"github.com/onscreen/onscreen/internal/transcode"
)

// ItemMediaService defines the media domain operations the items handler needs.
type ItemMediaService interface {
	GetItem(ctx context.Context, id uuid.UUID) (*media.Item, error)
	GetFile(ctx context.Context, id uuid.UUID) (*media.File, error)
	GetFiles(ctx context.Context, itemID uuid.UUID) ([]media.File, error)
	ListChildren(ctx context.Context, parentID uuid.UUID) ([]media.Item, error)
	GetPhotoMetadata(ctx context.Context, itemID uuid.UUID) (*media.PhotoMetadata, error)
	// EditItemMetadata applies an admin's metadata edit and its field locks.
	EditItemMetadata(ctx context.Context, p media.EditItemMetadataParams) (*media.Item, error)
	// RenameItemFile + TouchItemFileMtime are best-effort filesystem
	// reflections of the metadata editor: rename the file when the
	// title changes, set the mtime when taken_at changes. Single-file
	// items only (home_video, photo). The persistence-in-perpetuity
	// goal — edits survive a tool migration because they're written
	// to the file too, not just the DB.
	RenameItemFile(ctx context.Context, itemID uuid.UUID, newTitle string) (newPath string, renamed bool, err error)
	TouchItemFileMtime(ctx context.Context, itemID uuid.UUID, taken time.Time) error
}

// ItemEnricher re-runs metadata enrichment for a single item on demand.
type ItemEnricher interface {
	EnrichItem(ctx context.Context, itemID uuid.UUID) error
	MatchItem(ctx context.Context, itemID uuid.UUID, tmdbID int) error
}

// ItemPosterPicker drives the manual poster-picker workflow: list every
// poster TMDB has for a given show / movie, and download one to apply, or
// take one that was uploaded. Optional — when nil, the related routes return
// BadRequest.
type ItemPosterPicker interface {
	ListPosters(ctx context.Context, itemType string, tmdbID int) ([]metadata.PosterCandidate, error)
	SetItemPoster(ctx context.Context, itemID uuid.UUID, posterURL string) error
	ChooseItemPoster(ctx context.Context, itemID uuid.UUID, picture []byte) error
}

// ItemSubtreeDeleter soft-deletes a media item plus everything reachable
// via parent_id, and marks the matching files as deleted so a re-scan
// doesn't resurrect the row. Optional — when nil, DELETE returns 405.
type ItemSubtreeDeleter interface {
	SoftDeleteSubtree(ctx context.Context, itemID uuid.UUID) error
}

// ItemCreditsRefresher wipes the cached cast/crew for an item and
// re-fetches from the metadata agent. Called by ApplyMatch so the
// detail page shows the new match's cast instead of the previous
// wrong one. Optional — when nil, ApplyMatch skips the refresh and
// the next /credits view triggers the existing lazy-fetch path.
type ItemCreditsRefresher interface {
	RefreshCredits(ctx context.Context, itemID uuid.UUID, itemType string, tmdbID int) error
}

// ItemMatchSearcher searches for metadata candidates for manual matching.
type ItemMatchSearcher interface {
	SearchTVCandidates(ctx context.Context, query string, year int) ([]MatchCandidate, error)
	SearchMovieCandidates(ctx context.Context, query string, year int) ([]MatchCandidate, error)
}

// MatchCandidate is a TMDB search result shown to the user for manual selection.
type MatchCandidate struct {
	TMDBID    int     `json:"tmdb_id"`
	Title     string  `json:"title"`
	Year      int     `json:"year,omitempty"`
	Summary   string  `json:"summary,omitempty"`
	PosterURL string  `json:"poster_url,omitempty"`
	Rating    float64 `json:"rating,omitempty"`
}

// ItemWebhookDispatcher fires webhook events for media playback state changes.
type ItemWebhookDispatcher interface {
	Dispatch(eventType string, userID, mediaID uuid.UUID)
}

// ItemWatchService defines the watch event operations the items handler needs.
type ItemWatchService interface {
	GetState(ctx context.Context, userID, mediaID uuid.UUID) (watchevent.WatchState, error)
	GetStates(ctx context.Context, userID uuid.UUID, mediaIDs []uuid.UUID) (map[uuid.UUID]watchevent.WatchState, error)
	Record(ctx context.Context, p watchevent.RecordParams) error
}

// ItemSessionCleaner manages transcode sessions on behalf of the items handler.
type ItemSessionCleaner interface {
	UpdatePositionByMedia(ctx context.Context, userID, mediaItemID uuid.UUID, positionMS int64) error
	// DeleteByMedia returns the sessions it removed so the beacon-stop path can
	// release ABR per-rung locks — the one cleanup tearDown doesn't cover.
	DeleteByMedia(ctx context.Context, userID, mediaItemID uuid.UUID) ([]transcode.Session, error)
}

// ItemFavoriteChecker reports whether a media item is favorited by a given user.
type ItemFavoriteChecker interface {
	IsFavorite(ctx context.Context, userID, mediaID uuid.UUID) (bool, error)
}

// ItemMarkerService reads and writes intro/credits markers for an item.
// Only episodes carry markers; movies and containers return an empty list.
type ItemMarkerService interface {
	List(ctx context.Context, mediaItemID uuid.UUID) ([]intromarker.Marker, error)
	Upsert(ctx context.Context, mediaItemID uuid.UUID, kind string, startMS, endMS int64) (intromarker.Marker, error)
	Delete(ctx context.Context, mediaItemID uuid.UUID, kind string) error
}

// LibraryAccessChecker reports whether a user can access a given library.
// Kept as a small interface so handlers don't depend on the full library service.
type LibraryAccessChecker interface {
	CanAccessLibrary(ctx context.Context, userID, libraryID uuid.UUID, isAdmin bool) (bool, error)
	AllowedLibraryIDs(ctx context.Context, userID uuid.UUID, isAdmin bool) (map[uuid.UUID]struct{}, error)
}

// SessionSegmentTokenRevoker revokes ONE segment token, as opposed to
// SegmentTokenRevoker which revokes every token for a user. Satisfied by
// *transcode.SegmentTokenManager.
type SessionSegmentTokenRevoker interface {
	Revoke(ctx context.Context, token string) error
}

// ItemWatchLimit is the parental watch-limit surface the Progress handler uses
// to gate + account playback. Satisfied by *watchlimit.Store. nil = no limits
// enforced (the pre-feature behaviour).
type ItemWatchLimit interface {
	GetPolicy(ctx context.Context, userID uuid.UUID) (watchlimit.Policy, error)
	TodayUsageSeconds(ctx context.Context, userID uuid.UUID, day time.Time) (int, error)
	AddTick(ctx context.Context, userID uuid.UUID, day, now time.Time) (int, error)
}

// ItemRatingService stores per-user star ratings (0-10) and computes the
// community average. Optional on the handler (WithRatings); when nil the rating
// fields are omitted from the detail response and the rating endpoints 404.
type ItemRatingService interface {
	Get(ctx context.Context, userID, mediaID uuid.UUID) (float64, error)
	Set(ctx context.Context, userID, mediaID uuid.UUID, score float64) error
	Clear(ctx context.Context, userID, mediaID uuid.UUID) error
	CommunityAverage(ctx context.Context, mediaID uuid.UUID) (float64, int, error)
}

// ItemHandler handles /api/v1/items.
type ItemHandler struct {
	// linked describes the server a linked library comes from (WithLinked).
	linked      func(ctx context.Context, libraryID uuid.UUID) *LinkedInfo
	mainItem    func(ctx context.Context, id uuid.UUID) (uuid.UUID, bool)
	media       ItemMediaService
	watch       ItemWatchService
	sessions    ItemSessionCleaner
	enricher    ItemEnricher
	matcher     ItemMatchSearcher
	webhooks    ItemWebhookDispatcher
	favorites   ItemFavoriteChecker
	ratings     ItemRatingService // optional; per-user + community ratings (WithRatings)
	markers     ItemMarkerService
	commercials ItemCommercialLister // optional; DVR ad breaks per file (WithCommercials)
	access      LibraryAccessChecker
	watchLimit  ItemWatchLimit // optional; when set, Progress enforces parental limits + accrues usage
	usageAccrue *usageAccruer  // byte-serving accrual companion to watchLimit (see WithWatchLimit)
	// segTokens revokes the segment token belonging to a session this handler
	// deletes, so the progress-beacon stop path matches tearDown. Optional.
	segTokens SessionSegmentTokenRevoker
	// decisions attributes decision-less progress reports (WithPlayDecisions).
	// Optional; nil records them as unknown.
	decisions *PlayDecisionRecorder
	stops     *PlaybackStopGuard // optional; refuses a direct play an admin just stopped (WithPlaybackStops)
	subs      ExternalSubLister
	tracker   *streaming.Tracker
	// streamLimit enforces an admin-set concurrent-stream limit on direct
	// plays (StreamFile, StreamOptimized). Optional.
	streamLimit *StreamLimit
	// directGate refuses a direct stream of a video the play decision would
	// convert for this viewer (StreamFile). Optional.
	directGate *DirectPlayGate

	sync      *notification.Broker
	audit     *audit.Logger
	tokens    *auth.TokenMaker     // optional; when set, Get embeds a 24h stream token per file
	epDB      EpisodePosterDB      // optional; when set, episode rows get the show's poster substituted (per user pref)
	posters   ItemPosterPicker     // optional; when set, /posters and /poster routes are admin-served
	fromFiles ItemFilePictures     // optional; when set, DELETE /poster goes back to the picture in the files
	deleter   ItemSubtreeDeleter   // optional; when set, DELETE /items/{id} is admin-served
	credits   ItemCreditsRefresher // optional; when set, ApplyMatch refreshes cast/crew after the match
	dlGate    DownloadGate         // optional; when nil, downloads are allowed (test-friendly default — production wires the settings-backed gate)
	store     mediastore.Store     // optional; when nil, defaults to mediastore.Local (serve from the on-disk FilePath, as before)
	franchise ItemFranchiseDB      // optional; when set, movie details carry their franchise "collection" (items_collection.go)
	// optional; when set, movie and show details list their manual "collections" (items_collection.go)
	manualCollections ItemManualCollectionsDB
	// optional; when set, movie and show details carry their IMDb / Rotten
	// Tomatoes / Metacritic scores (items_external_ratings.go)
	externalRatings ItemExternalRatingsDB
	// optional; caches a metadata edit invalidates (items_metadata.go)
	caches ItemCacheInvalidator
	// optional; when set, PATCH /items/bulk is admin-served (items_bulk.go)
	bulk BulkMetadataEditor
	// optional; when set, PUT /items/{id}/episode-order is admin-served
	// (items_episode_order.go)
	episodeOrder ItemEpisodeOrderSetter
	// subtitleCacheDir, when set, is where ServeSubtitle caches extracted
	// embedded-subtitle VTTs (under <dir>/embedded/<fileID>/<idx>.vtt). Empty
	// disables caching (extract on every request — the old behaviour).
	subtitleCacheDir string
	// subtitleExtract collapses concurrent extractions of the same
	// (file, stream) into one ffmpeg run — a 4K remux subtitle takes tens of
	// seconds, and a player + its reverse-proxy retries would otherwise spawn
	// several duplicate ffmpegs over the same multi-GB file.
	subtitleExtract singleflight.Group
	// subtitleExtractSem bounds concurrent whole-file subtitle demuxes across
	// DISTINCT (file, stream) keys (singleflight only dedupes same-key). Sized
	// in WithSubtitleCache; nil disables caching/extraction-throttling.
	subtitleExtractSem chan struct{}
	// subtitleShiftSem bounds the requests holding a large track in memory
	// to shift it by an offset (holdShiftSlot). Sized in WithSubtitleCache;
	// nil = unbounded (no cache: the uncached path is tests / minimal setups).
	subtitleShiftSem chan struct{}
	logger           *slog.Logger
	labels           ItemLabelReader // admin-only labels on detail; nil = omitted
	// chapterThumbs reports which file's chapters have thumbnails next to
	// the item's trickplay sprites; nil = chapters carry no thumb_url.
	chapterThumbs ChapterThumbLookup
	// faststartMemo caches each MP4 file's faststart probe (faststart_cache.go).
	faststartMemo faststartCache
	// optimized lists and serves the item's optimized versions
	// (optimize.go); nil = detail carries none and /media/optimized 404s.
	optimized OptimizedLister
	// optional; movie and show details list their studios / networks
	// (items_studios.go)
	studios ItemStudioReader
	// optional; a metadata edit rewrites the item's NFO (items_studios.go)
	nfoWriter ItemNFOWriter
	// optional; embedded subtitle streams' server timing offsets, applied by
	// ServeSubtitle and listed on item details (items_subtitle_offsets.go)
	subOffsets SubtitleStreamOffsetReader

	remote Remote // see WithRemote
}

// ChapterThumbLookup returns the file whose chapters have thumbnails
// (/trickplay/{item}/chapter_NNN.jpg, generated with the seek-bar sprites)
// and how many; uuid.Nil / 0 when none. Satisfied by *trickplay.Service.
type ChapterThumbLookup interface {
	ChapterThumbs(ctx context.Context, itemID uuid.UUID) (uuid.UUID, int, error)
}

// WithChapterThumbs wires the chapter-thumbnail lookup behind each chapter's
// thumb_url in the item detail.
func (h *ItemHandler) WithChapterThumbs(l ChapterThumbLookup) *ItemHandler {
	h.chapterThumbs = l
	return h
}

// DownloadGate decides whether the /media/download/{id} endpoint is open
// to clients. Production wires settings.Service.WebDownloadsEnabled;
// tests can pass a stub. nil means "no gate" — backwards-compatible
// default that preserves the pre-toggle behaviour for any wiring that
// hasn't called WithDownloadGate yet.
type DownloadGate interface {
	WebDownloadsEnabled(ctx context.Context) bool
}

// ExternalSubLister returns the saved external subtitle rows for a media file.
// When nil on the handler, the Get response omits the field.
type ExternalSubLister interface {
	List(ctx context.Context, fileID uuid.UUID) ([]gen.ExternalSubtitle, error)
}

// NewItemHandler creates an ItemHandler.
func NewItemHandler(media ItemMediaService, watch ItemWatchService, sessions ItemSessionCleaner, enricher ItemEnricher, matcher ItemMatchSearcher, webhooks ItemWebhookDispatcher, favorites ItemFavoriteChecker, tracker *streaming.Tracker, logger *slog.Logger) *ItemHandler {
	return &ItemHandler{media: media, watch: watch, sessions: sessions, enricher: enricher, matcher: matcher, webhooks: webhooks, favorites: favorites, tracker: tracker, logger: logger}
}

// WithMarkers attaches the intro/credits marker service. When nil, the Get
// response omits markers and the Markers endpoints are not served.
func (h *ItemHandler) WithMarkers(m ItemMarkerService) *ItemHandler {
	h.markers = m
	return h
}

// WithCommercials attaches the DVR commercial-break lister. When nil the
// files in the Get response carry no commercials.
func (h *ItemHandler) WithCommercials(c ItemCommercialLister) *ItemHandler {
	h.commercials = c
	return h
}

// ItemLabelReader reads an item's own admin labels for the detail response.
// Satisfied by *gen.Queries.
type ItemLabelReader interface {
	GetMediaItemLabels(ctx context.Context, id uuid.UUID) ([]string, error)
}

// WithLabels adds the admin-only labels field to item detail.
func (h *ItemHandler) WithLabels(l ItemLabelReader) *ItemHandler {
	h.labels = l
	return h
}

// WithLibraryAccess attaches the library-access checker. When nil, all items
// pass — this matches the pre-ACL behavior. Wire it in to enforce per-library
// grants on item endpoints.
func (h *ItemHandler) WithLibraryAccess(a LibraryAccessChecker) *ItemHandler {
	h.access = a
	return h
}

// LibraryAccessWired reports whether the library-ACL checker is wired (a nil
// checker fails open; see api.Handlers.ValidateLibraryAccess).
func (h *ItemHandler) LibraryAccessWired() bool { return h.access != nil }

// WithExternalSubtitles attaches the external subtitle lister so the Get
// response includes user-fetched subtitles (e.g. from OpenSubtitles)
// alongside the embedded streams.
func (h *ItemHandler) WithExternalSubtitles(s ExternalSubLister) *ItemHandler {
	h.subs = s
	return h
}

// WithSubtitleCache sets the directory under which ServeSubtitle caches
// extracted embedded-subtitle VTTs. Without it, every request re-runs ffmpeg
// over the whole source file — fine for small files, but a 4K UHD remux takes
// 25–60s to demux and times out behind a reverse proxy.
func (h *ItemHandler) WithSubtitleCache(dir string) *ItemHandler {
	h.subtitleCacheDir = dir
	// Cap concurrent extractions at the CPU count (each is disk-bound demux +
	// light CPU). Min 2 so a single-core host still makes progress.
	n := runtime.NumCPU()
	if n < 2 {
		n = 2
	}
	h.subtitleExtractSem = make(chan struct{}, n)
	h.subtitleShiftSem = make(chan struct{}, subtitleShiftSlots)
	return h
}

// WithWatchLimit attaches the parental watch-limit store. When set, the
// Progress handler blocks playing-state reports that fall outside the user's
// allowed hours or past their daily cap (403 PARENTAL_LIMIT) and accrues active
// watch time. nil = no enforcement.
// The store is wrapped in a short-TTL read memo: the byte-serving gates run on
// every request (see StreamFile), and without it each range read would be a DB
// round trip.
func (h *ItemHandler) WithWatchLimit(wl ItemWatchLimit) *ItemHandler {
	h.watchLimit = newWatchLimitMemo(wl)
	// Byte-serving accrual for direct play. The progress beacon also accrues,
	// but it is client-driven — a client that withholds it streamed direct-play
	// bytes with zero usage recorded, making the daily budget decorative for
	// exactly the clients configured to dodge it. The serving path is the one
	// signal the server always sees. Delta-based AddTick makes the two sources
	// safely additive.
	h.usageAccrue = newUsageAccruer(h.watchLimit)
	return h
}

// WithSegmentTokenRevoker wires the per-token revoker so the progress-beacon
// stop path can retire the segment token of each session it deletes, matching
// what the Stop route's tearDown already does. Returns the handler for
// chaining. nil leaves the tokens to age out on their idle TTL.
func (h *ItemHandler) WithSegmentTokenRevoker(r SessionSegmentTokenRevoker) *ItemHandler {
	h.segTokens = r
	return h
}

// WithRatings attaches the per-user/community rating service. When nil, the
// detail response omits the rating fields and the rating endpoints 404.
func (h *ItemHandler) WithRatings(rs ItemRatingService) *ItemHandler {
	h.ratings = rs
	return h
}

// WithSyncBroker attaches the cross-device sync broker. The Progress
// handler publishes a `progress.updated` event to the user's other
// connected SSE subscribers after a successful record so devices
// B/C/D refresh their resume position when device A reports new
// progress on the same item. When nil, sync is a no-op (the data
// still lands in the DB; devices just won't see it until they
// refetch the item).
func (h *ItemHandler) WithSyncBroker(b *notification.Broker) *ItemHandler {
	h.sync = b
	return h
}

// WithAudit attaches the audit logger. When nil, mutating operations skip
// audit emission (still functional, just unobserved).
func (h *ItemHandler) WithAudit(a *audit.Logger) *ItemHandler {
	h.audit = a
	return h
}

// WithPosterPicker wires the manual poster-picker (TMDB image variants
// + apply-by-URL). When unset, the corresponding routes return
// BadRequest. Admin-only at the route layer.
func (h *ItemHandler) WithPosterPicker(p ItemPosterPicker) *ItemHandler {
	h.posters = p
	return h
}

// WithSubtreeDeleter wires the admin "Remove from library" action.
// When unset, DELETE /api/v1/items/{id} returns 405.
func (h *ItemHandler) WithSubtreeDeleter(d ItemSubtreeDeleter) *ItemHandler {
	h.deleter = d
	return h
}

// WithDownloadGate wires the admin toggle for the browser "Download"
// button on the watch page. When the gate reports false the
// /media/download/{id} endpoint returns 403 and the public capabilities
// flag goes off so the client hides the button. Production wires
// settings.Service.WebDownloadsEnabled. Default (no gate) lets every
// download through — preserves test ergonomics and pre-toggle behaviour
// when production wiring hasn't run yet.
func (h *ItemHandler) WithDownloadGate(g DownloadGate) *ItemHandler {
	h.dlGate = g
	return h
}

// WithCreditsRefresher wires the cast/crew wipe-and-refetch path
// triggered after a manual Fix Match completes. Without this, the
// detail page would still show the previous match's cast until the
// user manually clears the cache (or hits a /credits view that
// somehow ended up empty).
func (h *ItemHandler) WithCreditsRefresher(c ItemCreditsRefresher) *ItemHandler {
	h.credits = c
	return h
}

// WithEpisodePoster wires the episode → show poster substitution.
// Honours the per-user episode_use_show_poster preference; affects
// the single-item ItemDetailResponse for episodes and the
// children-of-a-show response (so seasons → posters look like the
// show, not a frame grab from the first episode). The
// children-of-a-season list intentionally skips substitution so
// individual episodes inside a season stay distinguishable.
func (h *ItemHandler) WithEpisodePoster(db EpisodePosterDB) *ItemHandler {
	h.epDB = db
	return h
}

// WithStreamTokenMaker attaches the PASETO maker used to mint per-file
// stream tokens on Get. Optional — without it the response omits
// stream_token and clients fall back to the standard access token,
// which is the pre-existing behaviour.
func (h *ItemHandler) WithStreamTokenMaker(m *auth.TokenMaker) *ItemHandler {
	h.tokens = m
	return h
}

// WithStreamLimit attaches the concurrent-stream limit the direct stream
// routes enforce (see StreamLimit).
func (h *ItemHandler) WithStreamLimit(l *StreamLimit) *ItemHandler {
	h.streamLimit = l
	return h
}

// WithDirectPlayGate attaches the check that holds StreamFile to the play
// decision (see DirectPlayGate).
func (h *ItemHandler) WithDirectPlayGate(g *DirectPlayGate) *ItemHandler {
	h.directGate = g
	return h
}

// WithMediaStore attaches the media-byte backend used by StreamFile and Download
// (HA roadmap §3). When nil, mediaStore() falls back to mediastore.Local, which
// serves from the on-disk FilePath exactly as before — so wiring this is opt-in
// and non-breaking. An object-storage backend can offload to a presigned bucket
// URL (mediastore.ClientURL); never to a CDN base, which is unauthenticated.
func (h *ItemHandler) WithMediaStore(s mediastore.Store) *ItemHandler {
	h.store = s
	return h
}

// mediaStore returns the configured backend, defaulting to local-filesystem
// serving when none is wired.
func (h *ItemHandler) mediaStore() mediastore.Store {
	if h.store == nil {
		return mediastore.Local{}
	}
	return h.store
}

// faststart reports whether an MP4-family file is faststart, reading it through
// the media store so the hint is correct for sources in object storage (a player
// uses it to decide whether progressive playback will stall). Non-MP4 or
// unreadable inputs return true ("assume ok"), matching scanner.IsFaststart.
func (h *ItemHandler) faststart(ctx context.Context, path string) bool {
	fast, _ := h.probeFaststart(ctx, path)
	return fast
}

// probeFaststart is faststart plus whether the answer came from reading the
// file (read=false: not an MP4, or it could not be opened), which is what
// fileFaststart may memoize.
func (h *ItemHandler) probeFaststart(ctx context.Context, path string) (fast, read bool) {
	if !scanner.IsMP4Container(path) {
		return true, false
	}
	f, err := h.mediaStore().Open(ctx, path)
	if err != nil {
		return true, false
	}
	defer f.Close()
	return scanner.IsFaststartReader(f), true
}

// fileFaststart is faststart for a media file row, memoized per file (see
// faststartCache): item detail asks for every version of the title on every
// GET, and the answer only changes when the file does. An open failure is
// not memoized, so a briefly unreachable store is asked again next time.
func (h *ItemHandler) fileFaststart(ctx context.Context, f media.File) bool {
	if !scanner.IsMP4Container(f.FilePath) {
		return true
	}
	if fast, ok := h.faststartMemo.get(f); ok {
		return fast
	}
	fast, read := h.probeFaststart(ctx, f.FilePath)
	if read {
		h.faststartMemo.put(f, fast)
	}
	return fast
}

// checkLibraryAccess returns true if the caller is allowed to see items in the
// given library. Returns false + writes NotFound when denied. Returns false +
// writes InternalError on lookup failure. When the handler has no access
// checker wired (dev setups pre-migration), returns true to avoid lockouts.
func (h *ItemHandler) checkLibraryAccess(w http.ResponseWriter, r *http.Request, libraryID uuid.UUID) bool {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return false
	}
	return libraryVisible(w, r, claims, h.access, h.logger, libraryID)
}

// AudioStreamJSON is the API representation of an audio stream.
type AudioStreamJSON struct {
	Index    int    `json:"index"`
	Codec    string `json:"codec"`
	Channels int    `json:"channels"`
	Language string `json:"language"`
	Title    string `json:"title"`
	// Profile is ffprobe's codec profile ("DTS-HD MA", "Dolby TrueHD +
	// Dolby Atmos", "Dolby Digital Plus + Dolby Atmos", "LC"), which tells
	// the lossless and object-audio variants apart from their core codec.
	// Absent for files scanned before it was stored, until a re-probe.
	Profile string `json:"profile,omitempty"`
}

// SubtitleStreamJSON is the API representation of a subtitle stream.
//
// Index is the ABSOLUTE ffprobe stream index (e.g. stream 2 in a
// video+audio+subtitle file), matching what /media/subtitles/{file}/{index}
// expects (it maps `0:%d`). NOTE this differs from the transcode builder's
// SubtitleStreams, which uses the RELATIVE subtitle-stream index (`0:s:N`)
// — convert if ever wiring the two together.
type SubtitleStreamJSON struct {
	Index    int    `json:"index"`
	Codec    string `json:"codec"`
	Language string `json:"language"`
	Title    string `json:"title"`
	Forced   bool   `json:"forced"`
	SDH      bool   `json:"sdh"`
	// Default: the file marks this track default (ffprobe disposition).
	// False on files probed before the field; a metadata reprobe fills it.
	Default bool `json:"default"`
	// OffsetMS is the server-wide timing correction (positive = later)
	// /media/subtitles/{file}/{index} already applies to the cues.
	OffsetMS int32 `json:"offset_ms"`
	// ImageBased: a picture subtitle (PGS, VobSub, DVB, XSUB) the player
	// can't render as text. It plays through its OCR'd text version
	// (TextVersionID) or burned into the picture by a transcode
	// (burn_subtitle_stream_index).
	ImageBased bool `json:"image_based"`
	// TextVersionID is the id of this stream's OCR'd text version among the
	// file's external_subtitles (source "ocr", source_id "stream_<index>"),
	// when one has been made.
	TextVersionID string `json:"text_version_id,omitempty"`
}

// ItemFileResponse is the API representation of a media file.
type ItemFileResponse struct {
	ID        string `json:"id"`
	StreamURL string `json:"stream_url"`
	// StreamToken is a 24 h PASETO bound to the requesting user,
	// scoped to /media/stream and /media/subtitles via the asset-route
	// middleware (RequiredAllowQueryToken accepts any valid token).
	// Native players (ExoPlayer, AVPlay, …) embed this in the URL's
	// `?token=…` carrier so a long viewing session doesn't fail with
	// HTTP 401 when the standard 1 h access token expires mid-stream
	// — they can't refresh on 401 because they bypass the OkHttp /
	// fetch token-authenticator paths the other clients run on.
	// Falls back to the access token client-side when this field is
	// empty (older server build).
	StreamToken string  `json:"stream_token,omitempty"`
	Container   *string `json:"container,omitempty"`
	VideoCodec  *string `json:"video_codec,omitempty"`
	AudioCodec  *string `json:"audio_codec,omitempty"`
	ResolutionW *int    `json:"resolution_w,omitempty"`
	ResolutionH *int    `json:"resolution_h,omitempty"`
	Bitrate     *int64  `json:"bitrate,omitempty"`
	HDRType     *string `json:"hdr_type,omitempty"`
	// DVProfile is the file's Dolby Vision profile (5, 7, 8, ...). hdr_type
	// still names what a player without Dolby Vision gets — the base layer,
	// or "dolby_vision" for profile 5, which has none.
	DVProfile  *int     `json:"dv_profile,omitempty"`
	FrameRate  *float64 `json:"frame_rate,omitempty"` // as probed; TV clients match the display's refresh rate to it
	DurationMS *int64   `json:"duration_ms,omitempty"`
	// Edition is the label the file's name gives it ("Director's Cut",
	// "Extended", "1080p"); absent when it gives none. Clients show it in
	// the version picker in place of the resolution/codec description.
	Edition *string `json:"edition,omitempty"`
	// PartIndex is the file's 1-based part number when it is one part of a
	// stacked movie ("cd1" + "cd2"); absent for every other file, including
	// a lone "cd1". duration_ms stays the part's own length; the item's
	// duration_ms is the whole movie's. A transcode started with any part's
	// file_id streams all the parts as one continuous movie.
	PartIndex           *int     `json:"part_index,omitempty"`
	Faststart           bool     `json:"faststart"`
	BitDepth            *int     `json:"bit_depth,omitempty"`
	VideoBitDepth       *int     `json:"video_bit_depth,omitempty"`
	SampleRate          *int     `json:"sample_rate,omitempty"`
	ChannelLayout       *string  `json:"channel_layout,omitempty"`
	Lossless            *bool    `json:"lossless,omitempty"`
	ReplayGainTrackGain *float64 `json:"replaygain_track_gain,omitempty"`
	ReplayGainTrackPeak *float64 `json:"replaygain_track_peak,omitempty"`
	ReplayGainAlbumGain *float64 `json:"replaygain_album_gain,omitempty"`
	ReplayGainAlbumPeak *float64 `json:"replaygain_album_peak,omitempty"`
	// ReplayGainSource says where the replaygain_* values came from: "tags"
	// (the file's own tags) or "analyzed" (measured by the server's
	// loudness_analysis task, EBU R128 → ReplayGain 2.0). Omitted when the
	// file has none (additive, v2.6).
	ReplayGainSource *string `json:"replaygain_source,omitempty"`
	// IntegrityStatus is the opt-in deep-decode probe's verdict:
	// "unchecked" | "ok" | "damaged" (migration 00018). Clients badge
	// damaged files and pre-empt playback with a clear message instead of
	// letting users retry an unplayable title.
	IntegrityStatus string `json:"integrity_status,omitempty"`
	// IntegrityDetail is the failure summary behind a damaged verdict
	// (offsets, frames decoded, first decoder error). Admin-only: users get
	// the badge, admins get the forensics.
	IntegrityDetail   *string                `json:"integrity_detail,omitempty"`
	AudioStreams      []AudioStreamJSON      `json:"audio_streams"`
	SubtitleStreams   []SubtitleStreamJSON   `json:"subtitle_streams"`
	ExternalSubtitles []ExternalSubtitleJSON `json:"external_subtitles,omitempty"`
	Chapters          []ChapterJSON          `json:"chapters"`
	// Commercials are the ad breaks DVR commercial detection found in this
	// file (migration 00052); absent when none were stored. A separate field
	// rather than item markers: first-party clients show every entry of
	// markers as Skip intro / Skip credits without checking its kind.
	Commercials []CommercialMarkerJSON `json:"commercials,omitempty"`
}

// CommercialMarkerJSON is one detected ad break in a recording's file.
// source is "comskip" or "heuristic".
type CommercialMarkerJSON struct {
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Source  string `json:"source"`
}

// ItemCommercialLister returns an item's stored commercial breaks grouped by
// media file id.
type ItemCommercialLister interface {
	ListCommercialsByItem(ctx context.Context, itemID uuid.UUID) (map[uuid.UUID][]CommercialMarkerJSON, error)
}

// ChapterJSON is the API representation of a chapter marker.
type ChapterJSON struct {
	Title   string `json:"title"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	// ThumbURL is the chapter's thumbnail (/trickplay/{item_id}/chapter_NNN.jpg),
	// present once the item's seek-bar sprites — which generate chapter
	// thumbnails with them — exist. Same auth as the sprites: cookie, Bearer
	// or an asset ?token=.
	ThumbURL string `json:"thumb_url,omitempty"`
}

// MarkerJSON is the API representation of an intro/credits marker.
// kind is one of: "intro", "credits". source is one of: "auto", "manual", "chapter".
type MarkerJSON struct {
	Kind    string `json:"kind"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Source  string `json:"source"`
}

// ItemDetailResponse is the full JSON response for a media item.
type ItemDetailResponse struct {
	ID        string `json:"id"`
	LibraryID string `json:"library_id"`
	Title     string `json:"title"`
	Type      string `json:"type"`
	// OriginalTitle: foreign-language title for movies, author name
	// for audiobooks (re-purposed by the audiobook scanner). The detail
	// page uses it as a byline fallback when the parent author lookup
	// fails — same field surfaced on the grid response in libraries.go.
	OriginalTitle  *string  `json:"original_title,omitempty"`
	Year           *int     `json:"year,omitempty"`
	Summary        *string  `json:"summary,omitempty"`
	Rating         *float64 `json:"rating,omitempty"`          // external critic score (provider)
	AudienceRating *float64 `json:"audience_rating,omitempty"` // external audience score (provider)
	// UserRating is the caller's own 0-10 rating (nil = unrated). CommunityRating
	// is the mean of all OnScreen users' ratings; RatingCount is how many. Both
	// omitted when nobody has rated the item yet.
	UserRating      *float64 `json:"user_rating,omitempty"`
	CommunityRating *float64 `json:"community_rating,omitempty"`
	RatingCount     int      `json:"rating_count,omitempty"`
	// ExternalRatings: a movie's or show's IMDb, Rotten Tomatoes and
	// Metacritic scores, when the server has an OMDb key and has fetched
	// them. Omitted otherwise.
	ExternalRatings *ExternalRatingsResponse `json:"external_ratings,omitempty"`
	DurationMS      *int64                   `json:"duration_ms,omitempty"`
	PosterPath      *string                  `json:"poster_path,omitempty"`
	FanartPath      *string                  `json:"fanart_path,omitempty"`
	// LogoPath, BannerPath and DiscArtPath are extra artwork, served like
	// poster_path through /artwork/: a transparent clear logo (PNG — fetch
	// it without ?w=/?h=, which re-encode as JPEG), a wide banner, and disc
	// / CD art. Each omitted when the item has none (additive, v2.6).
	LogoPath      *string  `json:"logo_path,omitempty"`
	BannerPath    *string  `json:"banner_path,omitempty"`
	DiscArtPath   *string  `json:"disc_art_path,omitempty"`
	ContentRating *string  `json:"content_rating,omitempty"`
	Genres        []string `json:"genres"`
	// Studios are a movie's production companies or a show's networks, in
	// the provider's order (additive, v2.6; omitted when none).
	Studios  []ItemStudioRef `json:"studios,omitempty"`
	ParentID *string         `json:"parent_id,omitempty"`
	// GrandparentID is the parent of the parent — for an episode it's the
	// show id (episode → season → show), letting the back button on the
	// player jump straight to the show page instead of replaying browser
	// history (which would land on the previously-played episode).
	GrandparentID *string `json:"grandparent_id,omitempty"`
	Index         *int    `json:"index,omitempty"`
	// IndexEnd is the last episode a multi-episode file covers: an
	// "S01E01-E02" episode has index 1, index_end 2. Omitted for a single
	// episode and every other type (additive, v2.6).
	IndexEnd *int `json:"index_end,omitempty"`
	// EpisodeOrder is a show's own episode order — "aired", "dvd" or
	// "absolute". Omitted when the show follows its library's
	// (libraries.episode_order). Shows only (additive, v2.6).
	EpisodeOrder *string `json:"episode_order,omitempty"`
	ViewOffsetMS int64   `json:"view_offset_ms"`
	// WatchState is the caller's state for a playable video — "watched",
	// "in_progress" or "unwatched" (user_watch_state, manual marks
	// included). Omitted for other types; shows and seasons roll up
	// through the library listing's leaf_count / unwatched_count instead.
	WatchState string `json:"watch_state,omitempty"`
	IsFavorite bool   `json:"is_favorite"`
	UpdatedAt  int64  `json:"updated_at"`
	// TakenAt mirrors media_items.originally_available_at — for photos
	// it's EXIF DateTimeOriginal, for home videos it's file mtime, for
	// movies/episodes it's the TMDB release date. Surfaced so the
	// metadata editor can pre-populate the date field without a second
	// round-trip.
	TakenAt *time.Time         `json:"taken_at,omitempty"`
	Files   []ItemFileResponse `json:"files"`
	Markers []MarkerJSON       `json:"markers,omitempty"`
	// OptimizedVersions are the item's pre-made MP4 copies (Optimize…,
	// migration 00056), highest bitrate first — extra versions a client may
	// play from their stream_url. Never part of files, so a client that
	// plays files[0] keeps playing the source. Omitted when there are none
	// (additive, v2.6).
	OptimizedVersions []OptimizedVersionJSON `json:"optimized_versions,omitempty"`

	// External IDs surfaced for the manual poster-picker UI: when
	// tmdb_id is set, the picker can skip the "search TMDB for the
	// right show/movie" step and drop straight into the poster
	// variants list. Omitempty keeps payloads small for items that
	// haven't been enriched yet.
	TMDBID    *int `json:"tmdb_id,omitempty"`
	TVDBID    *int `json:"tvdb_id,omitempty"`
	AniListID *int `json:"anilist_id,omitempty"`
	MalID     *int `json:"mal_id,omitempty"`
	// Kind is the per-row subtype within `episode` — `episode` (default,
	// nil), `ova`, `ona`, `special`, or `movie`. Anime libraries surface
	// non-default kinds as a badge on the episode list.
	Kind *string `json:"kind,omitempty"`
	// ReadingDirection: `ltr` | `rtl` | `ttb`. Manga / book reader uses
	// it to flip page-flip orientation. Nil leaves the reader to pick
	// based on library type (manga → rtl, everything else → ltr).
	ReadingDirection *string `json:"reading_direction,omitempty"`

	// Music-specific fields. Empty/nil for non-music items.
	MusicBrainzID             *string `json:"musicbrainz_id,omitempty"`
	MusicBrainzReleaseID      *string `json:"musicbrainz_release_id,omitempty"`
	MusicBrainzReleaseGroupID *string `json:"musicbrainz_release_group_id,omitempty"`
	MusicBrainzArtistID       *string `json:"musicbrainz_artist_id,omitempty"`
	MusicBrainzAlbumArtistID  *string `json:"musicbrainz_album_artist_id,omitempty"`
	DiscTotal                 *int    `json:"disc_total,omitempty"`
	TrackTotal                *int    `json:"track_total,omitempty"`
	OriginalYear              *int    `json:"original_year,omitempty"`
	Compilation               bool    `json:"compilation,omitempty"`
	ReleaseType               *string `json:"release_type,omitempty"`

	// Collection is the TMDB franchise collection a movie belongs to
	// (additive; movies only, omitted when none). See items_collection.go.
	Collection *ItemCollectionRef `json:"collection,omitempty"`
	// Collections are the manual (admin-curated) collections a movie or
	// show belongs to (additive; omitted when none).
	Collections []ItemManualCollectionRef `json:"collections,omitempty"`

	// SortTitle and Tagline pre-fill the admin metadata editor (additive).
	SortTitle string  `json:"sort_title,omitempty"`
	Tagline   *string `json:"tagline,omitempty"`
	// LockedFields names the metadata fields an admin edited by hand, which
	// refreshes leave alone (additive; [] when none). Names are
	// media.LockableFields; "originally_available_at" is taken_at here.
	LockedFields []string `json:"locked_fields"`
	// Labels are the item's own admin labels (not inherited ones), which
	// per-user label restrictions match. Admin only, as on Plex: a label
	// names a restriction policy, which is the admin's business. Omitted
	// for everyone else and when the item has none.
	Labels []string `json:"labels,omitempty"`
	// LinkedFrom is set on a title that a linked server shares (additive,
	// v3.3). While that server is offline the title can't be played, and its
	// details can't be changed here.
	LinkedFrom *LinkedInfo `json:"linked_from,omitempty"`
	// MainItemID is set on an outpost only: the title's id on the main server,
	// where a phone at home gets a download from (additive, v3.3).
	MainItemID string `json:"main_item_id,omitempty"`
}

// ChildItemResponse is the JSON representation of a child item (season/episode).
type ChildItemResponse struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Type       string   `json:"type"`
	Year       *int     `json:"year,omitempty"`
	Summary    *string  `json:"summary,omitempty"`
	Rating     *float64 `json:"rating,omitempty"`
	DurationMS *int64   `json:"duration_ms,omitempty"`
	PosterPath *string  `json:"poster_path,omitempty"`
	ThumbPath  *string  `json:"thumb_path,omitempty"`
	Index      *int     `json:"index,omitempty"`
	// IndexEnd is the last episode a multi-episode file covers (see
	// ItemDetailResponse.IndexEnd). Omitted when null.
	IndexEnd *int `json:"index_end,omitempty"`
	// DiscNumber is a track's disc within its album (with Index, its
	// position). Absent for non-tracks and for tracks with no disc tag,
	// which read as disc 1; children already arrive in (disc, track) order.
	DiscNumber *int `json:"disc_number,omitempty"`
	// Kind surfaces episode subtype (`ova`, `ona`, `special`, `movie`)
	// so the UI can show an OVA / Special badge on the episode list.
	// Nil for ordinary episodes; the web client treats absent + "episode"
	// the same.
	Kind *string `json:"kind,omitempty"`
	// OriginallyAvailableAt is the release date (YYYY-MM-DD) when known —
	// a podcast episode's publish date, which orders its show's episodes.
	OriginallyAvailableAt *string   `json:"originally_available_at,omitempty"`
	ViewOffsetMS          int64     `json:"view_offset_ms"`
	Watched               bool      `json:"watched"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             int64     `json:"updated_at"`
}

// WithLinked names the server a linked title comes from; info returns nil for
// this server's own libraries.
func (h *ItemHandler) WithLinked(info func(ctx context.Context, libraryID uuid.UUID) *LinkedInfo) *ItemHandler {
	h.linked = info
	return h
}

// WithMainItem says what a title is called on the main server; false when it
// isn't from there. For an outpost.
func (h *ItemHandler) WithMainItem(id func(ctx context.Context, id uuid.UUID) (uuid.UUID, bool)) *ItemHandler {
	h.mainItem = id
	return h
}

// Get handles GET /api/v1/items/{id}.
func (h *ItemHandler) Get(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}

	item, ok := loadVisibleItem403(w, r, h.media, h.access, h.logger, id) // 403: Android reads it as "outside your rating limit"
	if !ok {
		return
	}

	if h.remote.Prepare != nil {
		h.remote.Prepare(r.Context(), id)
	}
	files, err := h.media.GetFiles(r.Context(), id)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "get files for item", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	var viewOffsetMS int64
	var watchState string
	var isFavorite bool
	var userRating *float64
	if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
		state, _ := h.watch.GetState(r.Context(), claims.UserID, id)
		// Resumable, not Status: rewatching a watched title keeps its
		// sticky "watched" status but still has a resume point — the same
		// rule Continue Watching uses, so its tile and this page agree.
		if state.Status == "in_progress" || state.Resumable {
			viewOffsetMS = state.PositionMS
		}
		if isWatchLeafType(item.Type) {
			watchState = state.Status
		}
		if h.favorites != nil {
			if fav, err := h.favorites.IsFavorite(r.Context(), claims.UserID, id); err == nil {
				isFavorite = fav
			}
		}
		if h.ratings != nil {
			if score, rerr := h.ratings.Get(r.Context(), claims.UserID, id); rerr == nil {
				ur := score
				userRating = &ur
			}
		}
	}

	// Community rating (mean of all users' ratings) — independent of the caller.
	var communityRating *float64
	var ratingCount int
	if h.ratings != nil {
		if avg, count, cerr := h.ratings.CommunityAverage(r.Context(), id); cerr == nil && count > 0 {
			ca := avg
			communityRating = &ca
			ratingCount = count
		}
	}

	genres := item.Genres
	if genres == nil {
		genres = []string{}
	}

	out := ItemDetailResponse{
		ID:              item.ID.String(),
		LibraryID:       item.LibraryID.String(),
		Title:           item.Title,
		Type:            item.Type,
		OriginalTitle:   item.OriginalTitle,
		Year:            item.Year,
		Summary:         item.Summary,
		Rating:          item.Rating,
		AudienceRating:  item.AudienceRating,
		UserRating:      userRating,
		CommunityRating: communityRating,
		RatingCount:     ratingCount,
		ExternalRatings: h.externalRatingsFor(r.Context(), item),
		DurationMS:      item.DurationMS,
		PosterPath:      item.PosterPath,
		FanartPath:      item.FanartPath,
		LogoPath:        item.LogoPath,
		BannerPath:      item.BannerPath,
		DiscArtPath:     item.DiscArtPath,
		ContentRating:   item.ContentRating,
		Genres:          genres,
		Studios:         h.studiosFor(r.Context(), item.ID, item.Type),
		Index:           item.Index,
		IndexEnd:        item.IndexEnd,
		ViewOffsetMS:    viewOffsetMS,
		WatchState:      watchState,
		IsFavorite:      isFavorite,
		UpdatedAt:       item.UpdatedAt.UnixMilli(),
		TakenAt:         item.OriginallyAvailableAt,
		Files:           make([]ItemFileResponse, 0, len(files)),
		SortTitle:       item.SortTitle,
		Tagline:         item.Tagline,
		LockedFields:    item.LockedFields,
	}
	if out.LockedFields == nil {
		out.LockedFields = []string{}
	}
	if item.ParentID != nil {
		s := item.ParentID.String()
		out.ParentID = &s
		// Resolve grandparent (parent's parent) — for episodes this is the
		// show id. Best-effort: a missing parent or DB error just leaves
		// the field unset, the client falls back to history.back().
		if parent, perr := h.media.GetItem(r.Context(), *item.ParentID); perr == nil && parent.ParentID != nil {
			gp := parent.ParentID.String()
			out.GrandparentID = &gp
		}
	}
	if h.linked != nil {
		out.LinkedFrom = h.linked(r.Context(), item.LibraryID)
	}
	if h.mainItem != nil {
		if id, ok := h.mainItem(r.Context(), item.ID); ok {
			out.MainItemID = id.String()
		}
	}
	out.TMDBID = item.TMDBID
	out.TVDBID = item.TVDBID
	out.AniListID = item.AniListID
	out.MalID = item.MalID
	out.Kind = item.Kind
	out.ReadingDirection = item.ReadingDirection
	if item.Type == "show" {
		out.EpisodeOrder = item.EpisodeOrder
	}
	out.MusicBrainzID = uuidPtrToStringPtr(item.MusicBrainzID)
	out.MusicBrainzReleaseID = uuidPtrToStringPtr(item.MusicBrainzReleaseID)
	out.MusicBrainzReleaseGroupID = uuidPtrToStringPtr(item.MusicBrainzReleaseGroupID)
	out.MusicBrainzArtistID = uuidPtrToStringPtr(item.MusicBrainzArtistID)
	out.MusicBrainzAlbumArtistID = uuidPtrToStringPtr(item.MusicBrainzAlbumArtistID)
	out.DiscTotal = item.DiscTotal
	out.TrackTotal = item.TrackTotal
	out.OriginalYear = item.OriginalYear
	out.Compilation = item.Compilation
	out.ReleaseType = item.ReleaseType

	// Per-file stream token: 24 h PASETO bound to a single file_id,
	// flagged purpose=stream so the Bearer extraction path rejects
	// it. Different token per file because the file_id is part of
	// the claim — a leaked URL can't be repurposed across files.
	// Skipped silently when the handler wasn't wired with a
	// TokenMaker (older test setups); the client falls back to the
	// standard access token in that case.
	claims := middleware.ClaimsFromContext(r.Context())

	var commercials map[uuid.UUID][]CommercialMarkerJSON
	if h.commercials != nil {
		if c, err := h.commercials.ListCommercialsByItem(r.Context(), id); err == nil {
			commercials = c
		} else {
			h.logger.WarnContext(r.Context(), "list commercials", "item_id", id, "err", err)
		}
	}

	// Chapter thumbnails exist for one file — the one the trickplay sprites
	// were cut from — and are served beside the sprites with the same auth.
	var thumbFileID uuid.UUID
	var thumbCount int
	if h.chapterThumbs != nil && len(files) > 0 {
		if fid, n, err := h.chapterThumbs.ChapterThumbs(r.Context(), id); err != nil {
			h.logger.WarnContext(r.Context(), "chapter thumbs lookup", "item_id", id, "err", err)
		} else {
			thumbFileID, thumbCount = fid, n
		}
	}

	for _, f := range files {
		if f.Status != "active" {
			continue
		}
		streamToken := ""
		if h.tokens != nil && claims != nil {
			if tok, err := h.tokens.IssueStreamToken(*claims, f.ID); err == nil {
				streamToken = tok
			} else {
				h.logger.WarnContext(r.Context(), "issue stream token", "err", err, "user_id", claims.UserID, "file_id", f.ID)
			}
		}
		// A book's format is its file's extension: the web reader
		// uses this to dispatch to image-page mode (cbz/cbr) vs
		// epub.js (epub). Nothing is stored for it. Up to v3.2.1,
		// ffprobe was asked, and called some of them "mjpeg", by
		// their pages; the comic reader opened such an EPUB then.
		container := f.Container
		if item.Type == "book" {
			ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(f.FilePath), "."))
			if ext != "" {
				container = &ext
			}
		}
		fr := ItemFileResponse{
			ID:                  f.ID.String(),
			StreamURL:           "/media/stream/" + f.ID.String(),
			StreamToken:         streamToken,
			Container:           container,
			VideoCodec:          f.VideoCodec,
			AudioCodec:          f.AudioCodec,
			ResolutionW:         f.ResolutionW,
			ResolutionH:         f.ResolutionH,
			Bitrate:             f.Bitrate,
			HDRType:             f.HDRType,
			DVProfile:           f.DVProfile,
			FrameRate:           f.FrameRate,
			DurationMS:          f.DurationMS,
			Edition:             f.Edition,
			Faststart:           h.fileFaststart(r.Context(), f),
			BitDepth:            f.BitDepth,
			VideoBitDepth:       f.VideoBitDepth,
			SampleRate:          f.SampleRate,
			ChannelLayout:       f.ChannelLayout,
			Lossless:            f.Lossless,
			ReplayGainTrackGain: f.ReplayGainTrackGain,
			ReplayGainTrackPeak: f.ReplayGainTrackPeak,
			ReplayGainAlbumGain: f.ReplayGainAlbumGain,
			ReplayGainAlbumPeak: f.ReplayGainAlbumPeak,
			ReplayGainSource:    f.ReplayGainSource,
			IntegrityStatus:     f.IntegrityStatus,
			AudioStreams:        parseJSONBAudioStreams(f.AudioStreams),
			SubtitleStreams:     parseJSONBSubtitleStreams(f.SubtitleStreams),
			Chapters:            parseJSONBChapters(f.Chapters),
		}
		if thumbCount > 0 && f.ID == thumbFileID {
			for i := range fr.Chapters {
				if i >= thumbCount {
					break
				}
				fr.Chapters[i].ThumbURL = fmt.Sprintf("/trickplay/%s/chapter_%03d.jpg", id, i)
			}
		}
		if claims != nil && claims.IsAdmin {
			fr.IntegrityDetail = f.IntegrityDetail
		}
		if media.IsStacked(files, f) {
			fr.PartIndex = f.PartIndex
		}
		if c := commercials[f.ID]; len(c) > 0 {
			fr.Commercials = c
		}
		if h.subs != nil {
			if rows, err := h.subs.List(r.Context(), f.ID); err == nil && len(rows) > 0 {
				fr.ExternalSubtitles = make([]ExternalSubtitleJSON, 0, len(rows))
				for _, row := range rows {
					fr.ExternalSubtitles = append(fr.ExternalSubtitles, toExternalSubtitleJSON(row))
				}
				linkOCRTextVersions(fr.SubtitleStreams, fr.ExternalSubtitles)
			} else if err != nil {
				h.logger.WarnContext(r.Context(), "list external subs", "file_id", f.ID, "err", err)
			}
		}
		out.Files = append(out.Files, fr)
	}
	h.applySubtitleStreamOffsets(r.Context(), out.Files)

	// A stacked movie plays as one stream, so its running time is the sum of
	// its parts (the primary version's). The metadata runtime would do too,
	// but only the parts' lengths line up with the stream's timeline.
	if len(files) > 0 {
		if parts := media.Stack(files, files[0]); parts != nil {
			if total := media.StackDurationMS(parts); total != nil {
				out.DurationMS = total
			}
		}
	}

	// Audiobook resume: snap view_offset_ms to the start of the
	// chapter the saved position lands inside. Mid-chapter resume
	// drops the listener back into a partial sentence — chapters are
	// the natural boundary for narration the way scenes are for
	// video. Web client did this in `+page.svelte` already; moving
	// the snap server-side hands the same behavior to every native
	// client without each having to re-implement the walk.
	//
	// No-op when the file has no chapters (rare for audiobooks but
	// possible for plain mp3 rips), when there's no saved progress,
	// or when the saved position is before the first chapter start.
	if out.ViewOffsetMS > 0 && (out.Type == "audiobook" || out.Type == "audiobook_chapter") && len(out.Files) > 0 {
		out.ViewOffsetMS = snapToChapterStart(out.Files[0].Chapters, out.ViewOffsetMS)
	}

	// Markers are only meaningful for episodes; movies are excluded by policy.
	if h.markers != nil && item.Type == "episode" {
		if ms, err := h.markers.List(r.Context(), id); err == nil {
			out.Markers = make([]MarkerJSON, 0, len(ms))
			for _, m := range ms {
				out.Markers = append(out.Markers, MarkerJSON{
					Kind:    m.Kind,
					StartMS: m.StartMS,
					EndMS:   m.EndMS,
					Source:  m.Source,
				})
			}
		} else {
			h.logger.WarnContext(r.Context(), "list markers", "item_id", id, "err", err)
		}
	}

	out.OptimizedVersions = h.optimizedVersionsFor(r, claims, item)

	if item.Type == "movie" {
		out.Collection = h.franchiseRef(r.Context(), claims, id)
	}
	if item.Type == "movie" || item.Type == "show" {
		out.Collections = h.manualCollectionRefs(r.Context(), id)
	}
	if h.labels != nil && claims != nil && claims.IsAdmin {
		if labels, err := h.labels.GetMediaItemLabels(r.Context(), id); err == nil {
			out.Labels = labels
		} else {
			h.logger.WarnContext(r.Context(), "get item labels", "item_id", id, "err", err)
		}
	}

	// Episode-poster substitution. Single-item endpoint; only matters
	// for type=='episode'. Honours the per-user pref via the helper.
	if h.epDB != nil && out.Type == "episode" {
		if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
			if posters := resolveEpisodeShowPosters(r.Context(), h.epDB, claims.UserID, []uuid.UUID{id}); len(posters) > 0 {
				if p, ok := posters[id]; ok {
					out.PosterPath = &p.path
					out.UpdatedAt = max(out.UpdatedAt, p.updatedAt)
				}
			}
		}
	}

	respond.Success(w, r, out)
}

// updateMetadataRequest is the body for PATCH /api/v1/items/{id}.
// Each field is "set when present"; omitting a field leaves the stored
// value untouched. Strings: an empty string clears the column (title is
// non-null, so a blank title is a 400; a blank sort_title resets it to the
// title). Year and rating: null clears. Genres: the full list, [] clears.
// taken_at is the item's date (originally_available_at): a photo's capture
// date, a home video's recording date, a movie's or episode's release date.
//
// Every field the body sets is locked (media_items.locked_fields): scans,
// enrichment, refresh and Fix Match no longer overwrite it. unlock_fields
// releases locks by field name (media.LockableFields); the stored value
// stays until the next refresh rewrites it.
type updateMetadataRequest struct {
	Title   *string `json:"title,omitempty"`
	Summary *string `json:"summary,omitempty"`
	TakenAt *string `json:"taken_at,omitempty"` // RFC3339 ("2024-04-15T00:00:00Z") or YYYY-MM-DD

	SortTitle     *string           `json:"sort_title,omitempty"`
	OriginalTitle *string           `json:"original_title,omitempty"`
	Tagline       *string           `json:"tagline,omitempty"`
	Year          nullable[int]     `json:"year"`
	Rating        nullable[float64] `json:"rating"` // critic score, 0-10
	ContentRating *string           `json:"content_rating,omitempty"`
	Genres        *[]string         `json:"genres,omitempty"`
	UnlockFields  []string          `json:"unlock_fields,omitempty"`
}

// UpdateMetadata handles PATCH /api/v1/items/{id}.
//
// Admin-only metadata editor. Home videos and photos (no external metadata
// source) have always used it for title, summary and date; movies, shows,
// seasons and episodes use the same body for the fields enrichment fills
// (see updateMetadataRequest). Fields the body sets are locked so the next
// refresh keeps them. Cast, artwork, tags and provider IDs are not editable
// here: cast and IDs come from Fix Match, artwork from the poster picker.
func (h *ItemHandler) UpdateMetadata(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}

	var body updateMetadataRequest
	if r.Body != nil {
		// Reject unknown fields so callers (or tests) sending
		// unsupported fields like `tags` get an explicit 400 instead of
		// a silent 200 that "succeeded" but updated nothing. If a future
		// field belongs here it should be added to updateMetadataRequest
		// deliberately, not slipped in by accident.
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			respond.BadRequest(w, r, "invalid JSON body: "+err.Error())
			return
		}
	}

	existing, err := h.media.GetItem(r.Context(), id)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get item for metadata update", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	p, err := body.editParams(existing)
	if err != nil {
		badRequestErr(w, r, err)
		return
	}

	updated, err := h.media.EditItemMetadata(r.Context(), p)
	if err != nil {
		var pgErr *pgconn.PgError
		switch {
		case errors.Is(err, media.ErrNotFound):
			respond.NotFound(w, r)
		case errors.Is(err, media.ErrNotLockable):
			respond.BadRequest(w, r, err.Error())
		case errors.As(err, &pgErr) && pgErr.Code == "23505":
			// idx_media_items_library_type_title_year: top-level items of
			// one type are unique by title + year within a library.
			respond.Fail(w, r, http.StatusConflict, "CONFLICT", "error.metadata.titleYearTaken", nil)
		default:
			h.logger.ErrorContext(r.Context(), "update item metadata", "id", id, "err", err)
			respond.InternalError(w, r)
		}
		return
	}

	// Reflect the edit onto the file itself for home_video + photo —
	// the two types whose user-visible identity *is* the filename
	// (no external metadata source). Best-effort: any per-file error
	// is logged, the response still reports success because the DB
	// edit committed. Other types (movies, episodes, music) skip the
	// file-side write — their filenames carry season/episode markers
	// and external IDs we don't want to clobber.
	if updated.Type == "home_video" || updated.Type == "photo" {
		if body.Title != nil {
			if _, _, rerr := h.media.RenameItemFile(r.Context(), updated.ID, updated.Title); rerr != nil {
				h.logger.WarnContext(r.Context(), "rename file after metadata edit",
					"id", id, "err", rerr)
			}
		}
		if body.TakenAt != nil && updated.OriginallyAvailableAt != nil {
			if terr := h.media.TouchItemFileMtime(r.Context(), updated.ID, *updated.OriginallyAvailableAt); terr != nil {
				h.logger.WarnContext(r.Context(), "touch mtime after metadata edit",
					"id", id, "err", terr)
			}
		}
	}

	if h.caches != nil {
		h.caches.InvalidateItemCaches()
	}
	// Libraries that save NFO files get the edit written through.
	h.writeNFOAfterEdit(r.Context(), updated.ID)

	if h.audit != nil {
		actor := claims.UserID
		h.audit.Log(r.Context(), &actor, audit.ActionItemEnrich, id.String(),
			map[string]any{
				"action":          "manual_metadata_edit",
				"title_set":       body.Title != nil,
				"summary_set":     body.Summary != nil,
				"taken_set":       body.TakenAt != nil,
				"fields_set":      p.Set,
				"fields_locked":   p.Lock,
				"fields_unlocked": p.Unlock,
			}, audit.ClientIP(r))
	}

	lockedFields := updated.LockedFields
	if lockedFields == nil {
		lockedFields = []string{}
	}
	respond.Success(w, r, map[string]any{
		"id":                      updated.ID.String(),
		"title":                   updated.Title,
		"summary":                 updated.Summary,
		"originally_available_at": updated.OriginallyAvailableAt,
		"sort_title":              updated.SortTitle,
		"original_title":          updated.OriginalTitle,
		"tagline":                 updated.Tagline,
		"year":                    updated.Year,
		"rating":                  updated.Rating,
		"content_rating":          updated.ContentRating,
		"genres":                  updated.Genres,
		"locked_fields":           lockedFields,
	})
}

// parseTakenAt accepts either a full RFC3339 timestamp ("2024-04-15T00:00:00Z")
// from a datetime-local form, or a date-only "YYYY-MM-DD" the metadata
// editor's <input type="date"> emits. Date-only is normalised to
// midnight UTC — the date-grouped grid keys on (year, month) so the
// time-of-day component doesn't matter.
func parseTakenAt(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, errors.New("must be RFC3339 or YYYY-MM-DD")
}

// Children handles GET /api/v1/items/{id}/children.
func (h *ItemHandler) Children(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}

	// Content-rating ceiling. Mirror Get for the parent, and filter the children
	// by the caller's ceiling — every other listing (libraries.Items, hub,
	// search, collections) injects MaxRatingRank, so a restricted profile must
	// not be able to enumerate an over-ceiling parent's children here.
	// The label restriction is applied the same way: the parent through
	// loadVisibleItem, the children through one batched query (a child
	// carries its parent's labels by inheritance, but a label on one episode
	// hides that episode alone).
	if _, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, id); !ok {
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	maxRating := claims.MaxContentRating
	userID := claims.UserID

	children, err := h.media.ListChildren(r.Context(), id)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list item children", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	// Batch the watch-state lookup: one query for all children instead of one
	// per child (the previous N+1). Absent ids mean unwatched.
	var states map[uuid.UUID]watchevent.WatchState
	if userID != uuid.Nil {
		ids := make([]uuid.UUID, len(children))
		for i, c := range children {
			ids[i] = c.ID
		}
		states, _ = h.watch.GetStates(r.Context(), userID, ids)
	}

	var labelOK map[uuid.UUID]struct{}
	if claims.LabelFilter().Active() {
		ids := make([]uuid.UUID, len(children))
		for i, c := range children {
			ids[i] = c.ID
		}
		labelOK = labelPermittedSet(r.Context(), claims, ids)
	}

	out := make([]ChildItemResponse, 0, len(children))
	for _, c := range children {
		cr := ""
		if c.ContentRating != nil {
			cr = *c.ContentRating
		}
		if !contentrating.IsAllowed(cr, maxRating) || !inLabelSet(labelOK, c.ID) {
			continue
		}
		var viewOffsetMS int64
		var watched bool
		if state, ok := states[c.ID]; ok {
			watched = state.Status == "watched"
			if state.Status == "in_progress" || state.Resumable {
				viewOffsetMS = state.PositionMS
			}
		}
		out = append(out, ChildItemResponse{
			ID:                    c.ID.String(),
			Title:                 c.Title,
			Type:                  c.Type,
			Year:                  c.Year,
			Summary:               c.Summary,
			Rating:                c.Rating,
			DurationMS:            c.DurationMS,
			PosterPath:            c.PosterPath,
			ThumbPath:             c.ThumbPath,
			Index:                 c.Index,
			IndexEnd:              c.IndexEnd,
			DiscNumber:            c.DiscNumber,
			Kind:                  c.Kind,
			OriginallyAvailableAt: dateString(c.OriginallyAvailableAt),
			ViewOffsetMS:          viewOffsetMS,
			Watched:               watched,
			CreatedAt:             c.CreatedAt,
			UpdatedAt:             c.UpdatedAt.UnixMilli(),
		})
	}
	respond.List(w, r, out, int64(len(out)), "")
}

// PhotoEXIFResponse is the JSON shape returned by GET /items/{id}/exif. Every
// field is optional — missing EXIF tags simply remain nil.
type PhotoEXIFResponse struct {
	TakenAt       *time.Time `json:"taken_at,omitempty"`
	CameraMake    *string    `json:"camera_make,omitempty"`
	CameraModel   *string    `json:"camera_model,omitempty"`
	LensModel     *string    `json:"lens_model,omitempty"`
	FocalLengthMM *float64   `json:"focal_length_mm,omitempty"`
	Aperture      *float64   `json:"aperture,omitempty"`
	ShutterSpeed  *string    `json:"shutter_speed,omitempty"`
	ISO           *int32     `json:"iso,omitempty"`
	Flash         *bool      `json:"flash,omitempty"`
	Orientation   *int32     `json:"orientation,omitempty"`
	Width         *int32     `json:"width,omitempty"`
	Height        *int32     `json:"height,omitempty"`
	GPSLat        *float64   `json:"gps_lat,omitempty"`
	GPSLon        *float64   `json:"gps_lon,omitempty"`
	GPSAlt        *float64   `json:"gps_alt,omitempty"`
}

// ratingItemVisible loads the item behind a /items/{id}/rating call and applies
// the same per-library ACL and content-rating ceiling every other item path
// applies, returning false once a response has been written.
//
// The three rating handlers were written but never routed; 72d06ac registered
// them, which made them reachable for the first time — and they take the {id}
// path param straight to the ratings store without ever loading the item. So
// any authenticated caller could write, read back, and influence the community
// average for an item in a library it cannot see, or one above its ceiling.
// Reachability is what turned dormant handlers into a live hole, which is the
// hazard in routing code you did not also audit.
//
// Fails closed with 404 rather than 403 so this cannot be used to probe which
// item ids exist — the same posture as itemAddAllowed and the ACL check above.
func (h *ItemHandler) ratingItemVisible(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	_, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, id)
	return ok
}

// GetRating returns the authenticated user's own rating for the item.
// GET /items/{id}/rating → {"score": 8}. 404 when the user hasn't rated it.
func (h *ItemHandler) GetRating(w http.ResponseWriter, r *http.Request) {
	if h.ratings == nil {
		respond.NotFound(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	if !h.ratingItemVisible(w, r, id) {
		return
	}
	score, err := h.ratings.Get(r.Context(), claims.UserID, id)
	if err != nil {
		if errors.Is(err, ratings.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get rating", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, map[string]any{"score": score})
}

// SetRating creates or updates the user's rating. PUT /items/{id}/rating with
// {"score": 0-10}. Out-of-range scores get a 400.
func (h *ItemHandler) SetRating(w http.ResponseWriter, r *http.Request) {
	if h.ratings == nil {
		respond.NotFound(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	var body struct {
		Score float64 `json:"score"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid body")
		return
	}
	if !h.ratingItemVisible(w, r, id) {
		return
	}
	if err := h.ratings.Set(r.Context(), claims.UserID, id, body.Score); err != nil {
		// Only an out-of-range score is the client's fault (400); a failed
		// upsert is a server error and must not leak the DB message as a 400.
		if errors.Is(err, ratings.ErrInvalidScore) {
			respond.BadRequest(w, r, err.Error())
			return
		}
		h.logger.ErrorContext(r.Context(), "set rating", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, map[string]any{"score": body.Score})
}

// DeleteRating removes the user's rating ("un-rate"). DELETE /items/{id}/rating.
// Removing a non-existent rating is a no-op (still 204).
func (h *ItemHandler) DeleteRating(w http.ResponseWriter, r *http.Request) {
	if h.ratings == nil {
		respond.NotFound(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	if !h.ratingItemVisible(w, r, id) {
		return
	}
	if err := h.ratings.Clear(r.Context(), claims.UserID, id); err != nil {
		h.logger.ErrorContext(r.Context(), "clear rating", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.NoContent(w)
}

// GetEXIF handles GET /api/v1/items/{id}/exif. Returns 404 only when the
// item itself doesn't exist; an existing photo with no EXIF row (PNG with
// no EXIF block, scanner-skipped HEIC, etc.) returns 200 with empty fields
// — the photo is real, it just has no metadata, and the UI hides the
// missing rows via optional-chaining. Returning 404 here generated dev-
// console noise on every photo open.
func (h *ItemHandler) GetEXIF(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	// Content-rating ceiling, as on the photo bytes (/photos/{id}/image): EXIF
	// carries GPS coordinates, so a profile refused the image must not get the
	// location it was taken at either. 404 keeps denial indistinguishable from
	// absence.
	if _, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, id); !ok {
		return
	}
	pm, err := h.media.GetPhotoMetadata(r.Context(), id)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.Success(w, r, PhotoEXIFResponse{})
			return
		}
		h.logger.ErrorContext(r.Context(), "get photo metadata", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, PhotoEXIFResponse{
		TakenAt:       pm.TakenAt,
		CameraMake:    pm.CameraMake,
		CameraModel:   pm.CameraModel,
		LensModel:     pm.LensModel,
		FocalLengthMM: pm.FocalLengthMM,
		Aperture:      pm.Aperture,
		ShutterSpeed:  pm.ShutterSpeed,
		ISO:           pm.ISO,
		Flash:         pm.Flash,
		Orientation:   pm.Orientation,
		Width:         pm.Width,
		Height:        pm.Height,
		GPSLat:        pm.GPSLat,
		GPSLon:        pm.GPSLon,
		GPSAlt:        pm.GPSAlt,
	})
}

// ListMarkers handles GET /api/v1/items/{id}/markers. Returns an empty list
// for movies and containers so clients can call unconditionally.
func (h *ItemHandler) ListMarkers(w http.ResponseWriter, r *http.Request) {
	if h.markers == nil {
		respond.NotFound(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	// Content-rating ceiling, as on EXIF/lyrics: a profile that can't stream
	// the item gets 404, not its intro/credits timings (unrated = most
	// restrictive).
	item, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, id)
	if !ok {
		return
	}
	if item.Type != "episode" {
		respond.List(w, r, []MarkerJSON{}, 0, "")
		return
	}
	ms, err := h.markers.List(r.Context(), id)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list markers", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	out := make([]MarkerJSON, 0, len(ms))
	for _, m := range ms {
		out = append(out, MarkerJSON{
			Kind:    m.Kind,
			StartMS: m.StartMS,
			EndMS:   m.EndMS,
			Source:  m.Source,
		})
	}
	respond.List(w, r, out, int64(len(out)), "")
}

// UpsertMarker handles PUT /api/v1/items/{id}/markers/{kind}. Admin only.
// Body: { "start_ms": int, "end_ms": int }. Overwrites auto markers.
func (h *ItemHandler) UpsertMarker(w http.ResponseWriter, r *http.Request) {
	if h.markers == nil {
		respond.NotFound(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	kind := chi.URLParam(r, "kind")
	if kind != "intro" && kind != "credits" {
		respond.BadRequest(w, r, "kind must be intro or credits")
		return
	}
	item, err := h.media.GetItem(r.Context(), id)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		respond.ServerError(w, r, h.logger, err, "markers: get item")
		return
	}
	if item.Type != "episode" {
		respond.BadRequest(w, r, "markers are only supported on episodes")
		return
	}
	if !h.checkLibraryAccess(w, r, item.LibraryID) {
		return
	}
	var body struct {
		StartMS int64 `json:"start_ms"`
		EndMS   int64 `json:"end_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid body")
		return
	}
	m, err := h.markers.Upsert(r.Context(), id, kind, body.StartMS, body.EndMS)
	if err != nil {
		respond.BadRequest(w, r, err.Error())
		return
	}
	respond.Success(w, r, MarkerJSON{
		Kind:    m.Kind,
		StartMS: m.StartMS,
		EndMS:   m.EndMS,
		Source:  m.Source,
	})
}

// DeleteMarker handles DELETE /api/v1/items/{id}/markers/{kind}. Admin only.
func (h *ItemHandler) DeleteMarker(w http.ResponseWriter, r *http.Request) {
	if h.markers == nil {
		respond.NotFound(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	kind := chi.URLParam(r, "kind")
	if kind != "intro" && kind != "credits" {
		respond.BadRequest(w, r, "kind must be intro or credits")
		return
	}
	if _, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, id); !ok {
		return
	}
	if err := h.markers.Delete(r.Context(), id, kind); err != nil {
		h.logger.ErrorContext(r.Context(), "delete marker", "id", id, "kind", kind, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.NoContent(w)
}

// Progress handles PUT /api/v1/items/{id}/progress.
func (h *ItemHandler) Progress(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}

	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}

	// Library ACL and content-rating ceiling: a profile that can't stream the
	// item must not record a watch event against it either (unrated = most
	// restrictive). Kept for the duration fill below, which would otherwise
	// fetch it again.
	item, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, id)
	if !ok {
		return
	}

	var body struct {
		ViewOffsetMS int64  `json:"view_offset_ms"`
		DurationMS   int64  `json:"duration_ms"`
		State        string `json:"state"` // "playing"|"paused"|"stopped"
		// Optional client identifier the frontend supplies — drives
		// the per-device device picker on the cross-device transfer
		// flow and the "Resume from <Living Room TV>" UX. Empty
		// strings drop to nil so older clients (no field) and clients
		// that explicitly omit it (a browser on a private window
		// where the user hasn't named the device) both round-trip
		// the same way.
		ClientName string `json:"client_name,omitempty"`
		// Optional playback decision the client is currently using —
		// feeds the analytics direct-vs-transcode split. Clients that
		// predate the field simply omit it (recorded as NULL/unknown).
		Decision string `json:"decision,omitempty"`
		// Optional id of the file (version) being played. Only consulted to
		// fill a missing duration_ms; see progressDurationMS.
		FileID string `json:"file_id,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}

	eventType := itemStateToEventType(body.State)
	var clientNamePtr *string
	if body.ClientName != "" {
		// Cap at 64 chars so a deliberately-long client_name from a
		// misbehaving frontend doesn't bloat the watch_events row.
		// 64 covers "Living Room Samsung Q90R" and similar with room
		// to spare; anything longer gets truncated rather than rejected.
		if len(body.ClientName) > 64 {
			body.ClientName = body.ClientName[:64]
		}
		clientNamePtr = &body.ClientName
	}
	// Allowlist the decision: anything else (typos, junk from a hostile
	// client) is discarded rather than polluting the analytics dimension, and
	// the server attributes the heartbeat itself below.
	var decisionPtr *string
	if d := normalizePlayDecision(body.Decision); d != "" {
		decisionPtr = &d
	}

	// Parental watch-limit gate + accounting. Only 'playing' heartbeats are
	// gated and accrue usage; pause/stop reports always fall through to
	// Record so the resume position + scrobble still fire even once the cap
	// is hit. Fail-open on a store error — a transient DB hiccup shouldn't
	// break playback for everyone (the cap is best-effort, not a paywall).
	if h.watchLimit != nil && body.State == "playing" {
		now := watchLimitNow(r.Context(), h.watchLimit)
		v := checkWatchLimit(r.Context(), h.watchLimit, h.logger, claims.UserID, now)
		if !v.allowed {
			respond.Error(w, r, http.StatusForbidden, "PARENTAL_LIMIT", v.reason)
			return
		}
		if v.restricted {
			// Accrue this active-watching heartbeat (best-effort).
			if _, aerr := h.watchLimit.AddTick(r.Context(), claims.UserID, watchlimit.LocalDay(now), now); aerr != nil {
				h.logger.WarnContext(r.Context(), "watch-limit: add tick", "err", aerr)
			}
		}
	}

	// Admin stop: a 'playing' beat from the stopped (user, item, client) is
	// refused like the parental gate above, so a player still running off its
	// buffer learns it was stopped; pause/stop reports still record below.
	if body.State == "playing" && playbackStopBlocks(w, r, h.stops, claims.UserID, id) {
		return
	}

	// Many clients never report a decision (Android TV / Fire TV, the music
	// players, the TV web clients, older builds), but the server knows what it
	// served: a live session's decision, else the last one Start or StreamFile
	// recorded. A client-supplied decision still wins and costs no lookup.
	// Resolved here, after the watch-limit gate, so a blocked heartbeat doesn't
	// pay for it; before the stop path below deletes the session it reads.
	// The user's sessions for the item are listed once, on first use, for all
	// of this beat's lookups and writes (itemSessions).
	live := h.itemSessions(claims.UserID, id)
	if decisionPtr == nil {
		decisionPtr = h.inferPlayDecision(r.Context(), live)
	}

	// A report with no duration (omitted or 0 — a player that doesn't know the
	// whole length, such as an HLS one that sees only its playlist window) gets
	// one filled server-side when the server knows it. Resolved here for the
	// same reason as the decision: a refused heartbeat doesn't pay for it.
	durPtr := h.progressDurationMS(r.Context(), live, item, body.DurationMS, body.FileID)

	if err := h.watch.Record(r.Context(), watchevent.RecordParams{
		UserID:     claims.UserID,
		MediaID:    id,
		EventType:  eventType,
		PositionMS: body.ViewOffsetMS,
		DurationMS: durPtr,
		ClientName: clientNamePtr,
		Decision:   decisionPtr,
		OccurredAt: time.Now(),
	}); err != nil {
		h.logger.ErrorContext(r.Context(), "record progress", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	// Dispatch webhook for discrete state changes (pause/stop).
	// "playing" is skipped — it fires on every position update and would flood endpoints.
	if h.webhooks != nil && (body.State == "paused" || body.State == "stopped") {
		h.webhooks.Dispatch(eventType, claims.UserID, id)
	}

	if h.tracker != nil {
		h.tracker.SetItemState(id, body.ViewOffsetMS, body.DurationMS)
		// Keep direct-play streams in "Now Playing". A direct-play client (notably
		// a browser) streams straight from /media/files with no Valkey session, so
		// it only appears via the file-traffic tracker entry — which expires once
		// the client buffers ahead and stops fetching for entryTTL. The progress
		// beacon (~5s) is the reliable still-watching signal, so refresh a
		// heartbeat entry from it and drop it on stop. Transcode streams also beat
		// here but carry a Valkey session and are deduped out in the sessions API.
		clientIP := r.RemoteAddr
		if host, _, err := net.SplitHostPort(clientIP); err == nil {
			clientIP = host
		}
		// Attributed to the viewer (and the decision the client reported) so
		// Now Playing can name them and an admin stop can target the stream.
		clientIP = canonicalIP(clientIP)
		if body.State == "stopped" {
			h.tracker.RemoveHeartbeatUser(claims.UserID, clientIP, id)
		} else {
			h.tracker.HeartbeatUser(claims.UserID, clientIP, id, body.ClientName, normalizePlayDecision(body.Decision))
		}
	}

	if h.sessions != nil {
		if body.State == "stopped" {
			// Remove session immediately so it leaves "Now Playing" right away.
			// The worker's watchdog kills the ffmpeg and its session-aware wipe
			// reclaims the dirs, but the ABR per-rung locks are API-process
			// state only we can release — tearDown does it on the Stop route,
			// and this is the only other deletion path. Detached, as on the
			// Stop route: the "stopped" beacon is sent as the app exits,
			// and a hang-up must not leave the sessions in Now Playing.
			stopCtx, cancelStop := teardownContext(r.Context())
			defer cancelStop()
			deleted, err := h.stopSessions(stopCtx, live)
			if err != nil {
				h.logger.WarnContext(stopCtx, "delete sessions on stop", "id", id, "err", err)
			}
			for i := range deleted {
				if deleted[i].ABR {
					releaseABRChildLocks(&deleted[i])
				}
				if deleted[i].VODRemux {
					releaseVODRemuxLocks(&deleted[i])
				}
				// Revoke the segment token too, matching what tearDown does on
				// the Stop route. This path deleted the session but left its
				// token live, and Validate refreshes the token's TTL on every
				// use — so the orphan never aged out either. It authenticated
				// nothing useful (the session was gone), but it kept the
				// playlist handler's 60-second wait loop reachable, which is
				// the one handler that can pin a request for the full write
				// timeout. The comment above already claims this path
				// reconciles with tearDown; now it does.
				if h.segTokens != nil && deleted[i].SegToken != "" {
					if rerr := h.segTokens.Revoke(stopCtx, deleted[i].SegToken); rerr != nil {
						h.logger.WarnContext(stopCtx, "revoke segment token on stop",
							"session_id", deleted[i].ID, "err", rerr)
					}
				}
			}
		} else {
			// Keep position and last-activity timestamp fresh in Valkey.
			if err := h.updateSessionPosition(r.Context(), live, body.ViewOffsetMS); err != nil {
				h.logger.WarnContext(r.Context(), "update session position", "id", id, "err", err)
			}
		}
	}

	// Cross-device sync. Publish the new position to the user's
	// other connected SSE subscribers so devices B/C/D refresh
	// their resume position. The publishing device gets the event
	// too — frontend filters out events whose origin matches its
	// own session via a tab-scoped origin token. Best-effort: the
	// progress data is already committed to the DB, so a missed
	// publish just means other devices catch up on their next
	// item refetch.
	if h.sync != nil {
		idStr := id.String()
		data, err := json.Marshal(struct {
			ItemID     string `json:"item_id"`
			PositionMS int64  `json:"position_ms"`
			DurationMS int64  `json:"duration_ms"`
			State      string `json:"state"`
		}{
			ItemID:     idStr,
			PositionMS: body.ViewOffsetMS,
			DurationMS: body.DurationMS,
			State:      body.State,
		})
		if err == nil {
			h.sync.Publish(claims.UserID, notification.Event{
				Type:      "progress.updated",
				ItemID:    &idStr,
				CreatedAt: time.Now().UnixMilli(),
				Data:      data,
			})
		}
	}

	respond.NoContent(w)
}

// progressDurationMS is the duration a progress report records. A positive
// reported duration is the player's own measurement and is used unchanged.
// A missing or 0 one is filled from the first of:
//
//   - the file being played: fileID when it names one of the item's files,
//     else the file of the user's newest live transcode session for the item;
//   - the item's primary file (GetFiles lists the best version first, the one
//     players pick by default), but only when the version being played isn't
//     known: when it is and has no duration, another cut's length could mark
//     the item watched early (and scrobble it), so the fill skips to
//   - the item's own duration_ms, which for a movie or episode is the
//     metadata runtime (TMDB or NFO, in whole minutes), usually the
//     theatrical cut's. So when the version being played is known it stands
//     in only for the item's sole active file: beside other versions it may
//     be another cut's length, with the same early-watched risk.
//
// nil (NULL) when none is known; the watch_progress rollup then keeps the
// duration it already has (migration 00035) and the event completes nothing.
// That stored duration is deliberately not filled in here: it is whatever a
// client last reported, and the rollup judges completion against the event's
// own duration, so filling it would let a beat mark the item watched (and
// scrobble it) against a length the server never checked. item may be nil;
// it is then fetched here if needed. Every fill is the length of the whole
// content — the timeline of the content-absolute position clients report —
// so a filled beat reaches the 90% watched threshold no earlier than a
// reported one. live is the beat's view of the user's sessions for the item.
func (h *ItemHandler) progressDurationMS(ctx context.Context, live *itemSessions, item *media.Item, reportedMS int64, fileID string) *int64 {
	if reportedMS > 0 {
		return &reportedMS
	}
	itemID := live.itemID
	known := func(d *int64) *int64 {
		if d == nil || *d <= 0 {
			return nil
		}
		v := *d
		return &v
	}

	files, err := h.media.GetFiles(ctx, itemID)
	if err != nil {
		h.logger.WarnContext(ctx, "progress: get files for duration", "id", itemID, "err", err)
	}
	if len(files) > 0 {
		indexOf := func(id uuid.UUID) int {
			for i := range files {
				if id != uuid.Nil && files[i].ID == id {
					return i
				}
			}
			return -1
		}
		// A file_id that is malformed or names none of the item's files (a
		// stale one, say) identifies nothing; the live session may still.
		playing := -1
		if id, perr := uuid.Parse(fileID); perr == nil {
			playing = indexOf(id)
		}
		if playing < 0 {
			playing = indexOf(live.fileID(ctx))
		}
		if playing >= 0 {
			if d := known(playableDurationMS(files, files[playing])); d != nil {
				return d
			}
			// GetFiles lists only active files: more than one means other
			// versions, and the item's runtime may be one of theirs.
			if len(files) > 1 {
				return nil
			}
		} else if d := known(playableDurationMS(files, files[0])); d != nil {
			return d
		}
	}

	if item == nil {
		if it, gerr := h.media.GetItem(ctx, itemID); gerr == nil {
			item = it
		}
	}
	if item != nil {
		return known(item.DurationMS)
	}
	return nil
}

// playableDurationMS is the length of what playing f plays: the whole stack
// when f is one part of a stacked movie (the stream runs through every part,
// and clients report positions on that combined timeline), else f's own.
func playableDurationMS(files []media.File, f media.File) *int64 {
	if parts := media.Stack(files, f); parts != nil {
		return media.StackDurationMS(parts)
	}
	return f.DurationMS
}

// Enrich handles POST /api/v1/items/{id}/enrich.
// Re-runs the metadata enrichment pipeline for a single item on demand —
// useful when a scan ran without a TMDB key configured, or when artwork
// is missing due to a transient download failure.
func (h *ItemHandler) Enrich(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	if h.enricher == nil {
		respond.BadRequestT(w, r, "error.metadata.enrichmentUnavailable", nil)
		return
	}
	// Verify the item exists before kicking off background work so we can
	// return an accurate 404 and avoid spamming TMDB on guessed IDs.
	if _, err := h.media.GetItem(r.Context(), id); err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get item for enrich", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		actor := claims.UserID
		h.audit.Log(r.Context(), &actor, audit.ActionItemEnrich, id.String(), nil, audit.ClientIP(r))
	}
	// Run enrichment in the background so the request returns immediately.
	// Use WithoutCancel so the work continues after the HTTP request ends
	// but still inherits tracing/observability from the original context.
	bgCtx := context.WithoutCancel(r.Context())
	observability.SafeGo(h.logger, "items:on-demand-enrich", func() {
		if err := h.enricher.EnrichItem(bgCtx, id); err != nil {
			h.logger.WarnContext(bgCtx, "on-demand enrich failed", "id", id, "err", err)
		}
	})
	respond.NoContent(w)
}

// SearchMatch handles GET /api/v1/items/{id}/match/search?query=...
// Returns TMDB candidates so the user can pick the correct match.
// Admin-only: pairs with ApplyMatch as part of the manual-match workflow,
// and the per-query TMDB call costs against the operator's API quota.
func (h *ItemHandler) SearchMatch(w http.ResponseWriter, r *http.Request) {
	if claims := middleware.ClaimsFromContext(r.Context()); claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	if h.matcher == nil {
		respond.BadRequestT(w, r, "error.metadata.matchingUnavailable", nil)
		return
	}

	query := r.URL.Query().Get("query")
	if query == "" {
		respond.BadRequest(w, r, "query parameter required")
		return
	}
	// Optional release-year filter (TMDB primary_release_year /
	// first_air_date_year). Out-of-range or unparseable values are treated
	// as absent rather than erroring — the year box is a refinement, not a
	// required field.
	year := 0
	if raw := r.URL.Query().Get("year"); raw != "" {
		if y, perr := strconv.Atoi(raw); perr == nil && y >= 1870 && y <= 2100 {
			year = y
		}
	}

	// Determine item type to search the right TMDB endpoint.
	item, err := h.media.GetItem(r.Context(), id)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get item for match search", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	var candidates []MatchCandidate
	switch item.Type {
	case "show":
		candidates, err = h.matcher.SearchTVCandidates(r.Context(), query, year)
	case "movie":
		candidates, err = h.matcher.SearchMovieCandidates(r.Context(), query, year)
	default:
		respond.BadRequest(w, r, "match search only supports show and movie items")
		return
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "match search", "id", id, "query", query, "err", err)
		respond.InternalError(w, r)
		return
	}

	respond.Success(w, r, candidates)
}

// ApplyMatch handles POST /api/v1/items/{id}/match.
// Sets the TMDB ID for an item and re-enriches it from that specific match.
// Admin-only: this rewrites globally-visible metadata for the item.
func (h *ItemHandler) ApplyMatch(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	if h.enricher == nil {
		respond.BadRequestT(w, r, "error.metadata.enrichmentUnavailable", nil)
		return
	}
	if _, err := h.media.GetItem(r.Context(), id); err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get item for match", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	var body struct {
		TMDBID int `json:"tmdb_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TMDBID <= 0 {
		respond.BadRequest(w, r, "tmdb_id is required and must be positive")
		return
	}

	if h.audit != nil {
		actor := claims.UserID
		h.audit.Log(r.Context(), &actor, audit.ActionItemMatchApply, id.String(),
			map[string]any{"tmdb_id": body.TMDBID}, audit.ClientIP(r))
	}

	// Run in background so the request returns immediately. After
	// the metadata refresh succeeds, refresh cast/crew too — the
	// previous match's people are now stale and the user expects
	// the detail page to reflect the new title's cast.
	bgCtx := context.WithoutCancel(r.Context())
	observability.SafeGo(h.logger, "items:apply-match", func() {
		if err := h.enricher.MatchItem(bgCtx, id, body.TMDBID); err != nil {
			h.logger.WarnContext(bgCtx, "apply match failed", "id", id, "tmdb_id", body.TMDBID, "err", err)
			return
		}
		if h.credits != nil {
			item, err := h.media.GetItem(bgCtx, id)
			if err != nil {
				h.logger.WarnContext(bgCtx, "apply match: load item for credits refresh failed",
					"id", id, "err", err)
				return
			}
			if err := h.credits.RefreshCredits(bgCtx, id, item.Type, body.TMDBID); err != nil {
				h.logger.WarnContext(bgCtx, "apply match: credits refresh failed",
					"id", id, "tmdb_id", body.TMDBID, "err", err)
			}
		}
	})
	respond.NoContent(w)
}

// PosterCandidateResponse is one TMDB image variant in the picker UI.
// Mirrors metadata.PosterCandidate but with explicit JSON tags so the
// API surface doesn't drift if the metadata package's tags change.
type PosterCandidateResponse struct {
	URL      string  `json:"url"`
	Width    int     `json:"width"`
	Height   int     `json:"height"`
	Language *string `json:"language,omitempty"`
	Vote     float64 `json:"vote"`
}

// ListPosters handles GET /api/v1/items/{id}/posters?tmdb_id=N.
// Returns every poster variant TMDB has for the (show or movie) tmdbID
// supplied. Admin-only — TMDB calls cost the operator's API quota.
func (h *ItemHandler) ListPosters(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	if h.posters == nil {
		respond.BadRequestT(w, r, "error.metadata.posterPickerUnavailable", nil)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	tmdbStr := r.URL.Query().Get("tmdb_id")
	tmdbID, perr := strconv.Atoi(tmdbStr)
	if perr != nil || tmdbID <= 0 {
		respond.BadRequest(w, r, "tmdb_id query param required")
		return
	}
	item, err := h.media.GetItem(r.Context(), id)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get item for posters", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	candidates, err := h.posters.ListPosters(r.Context(), item.Type, tmdbID)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list posters", "id", id, "tmdb_id", tmdbID, "err", err)
		respond.InternalError(w, r)
		return
	}
	out := make([]PosterCandidateResponse, len(candidates))
	for i, c := range candidates {
		out[i] = PosterCandidateResponse{
			URL: c.URL, Width: c.Width, Height: c.Height,
			Language: c.Language, Vote: c.Vote,
		}
	}
	respond.Success(w, r, out)
}

// Delete handles DELETE /api/v1/items/{id}. Soft-deletes the item plus
// every descendant reachable via parent_id, and marks attached files
// as deleted so a re-scan doesn't resurrect the row. Admin-only —
// removes content visible to all users on the server.
//
// Use case: a duplicate / mismatched container row created by the
// scanner from misnamed files (e.g. an Israeli show "A Happy Place"
// that was created from files Sonarr placed in the US show's folder
// before renaming them). The user wants the ghost row gone without
// touching the actual on-disk files.
func (h *ItemHandler) Delete(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	if h.deleter == nil {
		respond.BadRequestT(w, r, "error.item.deleteUnavailable", nil)
		return
	}
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid item id")
		return
	}
	if _, err := h.media.GetItem(r.Context(), id); err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get item for delete", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		actor := claims.UserID
		h.audit.Log(r.Context(), &actor, audit.ActionItemDelete, id.String(),
			map[string]any{"mode": "soft_delete_subtree"}, audit.ClientIP(r))
	}
	if err := h.deleter.SoftDeleteSubtree(r.Context(), id); err != nil {
		h.logger.ErrorContext(r.Context(), "soft delete subtree", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	respond.NoContent(w)
}

// DownloadFile handles GET /media/download/{id}. Same auth + ACL + content-
// rating check as StreamFile, but adds a Content-Disposition: attachment
// header so the browser triggers save-as instead of inline playback. Used
// by the "Download" button on the item detail page so users can save a
// direct-play file for offline viewing on a flight or commute.
//
// V1 scope: serves the original file bytes only. Transcoded-for-download
// (re-encode to a smaller / device-specific format) is a separate feature
// — that path needs a quality picker, format selection, and a job queue
// because re-encoding hours of video is not a single round-trip operation.
//
// The download token / auth posture matches StreamFile: cookies for the
// browser path, `?token=<stream_token>` for clients that can't carry
// cookies (mobile webview download manager). The 24h stream token TTL is
// long enough for a slow phone download to finish without re-auth.
func (h *ItemHandler) DownloadFile(w http.ResponseWriter, r *http.Request) {
	// Admin toggle: when downloads are disabled at the server level
	// reject before any DB or filesystem work. The capabilities feed
	// already hides the UI button when this is off, so a 403 here is
	// only seen by a client that ignored the flag (or where the
	// capabilities response was stale across a toggle change).
	if h.dlGate != nil && !h.dlGate.WebDownloadsEnabled(r.Context()) {
		respond.Fail(w, r, http.StatusForbidden, "DOWNLOADS_DISABLED", "error.download.fileDisabled", nil)
		return
	}

	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid file id")
		return
	}

	file, err := h.media.GetFile(r.Context(), id)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get file for download", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
	if file.Status != "active" {
		respond.NotFound(w, r)
		return
	}

	item, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, file.MediaItemID)
	if !ok {
		return
	}
	// Same as StreamFile: never hand out a linked file with no probed media.
	if refuseUnprobedLink(w, r, h.mediaStore(), h.logger, file, item) {
		return
	}

	// Parental watch limit. A download hands over the whole file, so a
	// restricted profile outside its allowed hours could otherwise take the
	// bytes and watch them locally — a permanent bypass, not just a
	// time-shifted one. Unconditional here (no isPlaybackStart carve-out):
	// a download is a single request, so the policy lookup is not on a hot path.
	if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
		if watchLimitBlocks(w, r, h.watchLimit, h.logger, claims.UserID) {
			return
		}
		// Admin stop: this route serves the same bytes as StreamFile, with
		// Range support, so a stopped client must not be able to keep
		// streaming the item through it for the stop window.
		if playbackStopBlocks(w, r, h.stops, claims.UserID, file.MediaItemID) {
			return
		}
	}

	// Build a friendly filename from the item title — falls back to
	// the on-disk basename when the title is empty so the user always
	// gets a non-empty name. Sanitised so a malicious title can't
	// inject quote / CRLF into the header (RFC 6266 §4.3).
	remote := mediastore.IsRemote(file.FilePath)
	name := file.FilePath
	if remote {
		name = "title" + remoteEnding(file) // its path says nothing
	}
	dispositionFilename := downloadFilename(item.Title, name)

	// Content-Disposition with both `filename` (ASCII fallback) and
	// `filename*` (UTF-8) so titles with non-ASCII characters survive
	// the round-trip on every browser.
	w.Header().Set(
		"Content-Disposition",
		`attachment; filename="`+dispositionFilename+`"; filename*=UTF-8''`+url.PathEscape(dispositionFilename),
	)
	// A binary blob, not something to render inline (the disposition is
	// attachment). Book formats get their own type — an e-reader app
	// fetching an OPDS acquisition link files the download by it (EPUB,
	// PDF, CBZ, CBR…); anything else stays the opaque octet-stream.
	w.Header().Set("Content-Type", bookMIMEType(file.FilePath))

	// Same rolling deadline as StreamFile — large downloads shouldn't be
	// capped by the JSON-handler 60 s ceiling, nor held open forever by a
	// client that stopped reading.
	w = middleware.StreamIdleDeadline(w, streamIdleTimeout)

	// Content-Type is already set above, so ServeContent keeps it
	// (the basename is only a content-type hint and is ignored here). The local
	// store streams from disk; an object-storage backend 302s to a presigned
	// bucket URL, except for a viewer the gates above must see on every Range
	// request of a resumed download (see offloadTTL). A file opened through
	// a link must be the one the scan probed (see linkedFileCheck).
	ttl := offloadTTL(r.Context(), h.mediaStore(), middleware.ClaimsFromContext(r.Context()), h.watchLimit, h.streamLimit, file.DurationMS)
	if err := mediastore.ServeWithLinkCheck(w, r, h.mediaStore(), file.FilePath, filepath.Base(file.FilePath), ttl,
		linkedFileCheck(h.logger, file, item)); err != nil {
		// Nothing was written: the error is a JSON body, not an attachment.
		w.Header().Del("Content-Disposition")
		if remote {
			w.Header().Del("Content-Type")
			failRemote(w, r, h.logger, file, err)
			return
		}
		if errors.Is(err, mediastore.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "serve download", "file_id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
}

// downloadFilename builds an attachment filename. Prefers the item
// title (so "The Movie.mkv" beats "f1c93e.mkv"), strips characters
// that aren't safe in a Content-Disposition value, and appends the
// on-disk extension so the user's OS picks the right opener.
//
// Sanitisation rules:
//   - Strip CR / LF (header injection)
//   - Strip backslash and quote (would terminate the quoted-string)
//   - Collapse to printable ASCII for the `filename=` fallback; the
//     `filename*=UTF-8”<percent-encoded>` form carries the original.
//   - Cap length at 200 chars so we don't emit pathological headers.
func downloadFilename(title, sourcePath string) string {
	ext := filepath.Ext(sourcePath)
	base := strings.TrimSpace(title)
	if base == "" {
		base = strings.TrimSuffix(filepath.Base(sourcePath), ext)
	}
	// Reject characters that have meaning inside a quoted-string
	// header value or that produce ambiguous filenames on Windows /
	// macOS / Linux. `_` is the universal stand-in.
	cleaner := strings.NewReplacer(
		"\r", "", "\n", "",
		"\"", "", "\\", "",
		"/", "_", ":", "_",
		"*", "_", "?", "_", "<", "_", ">", "_", "|", "_",
	)
	base = cleaner.Replace(base)
	if len(base) > 200 {
		base = base[:200]
	}
	if base == "" {
		base = "download"
	}
	return base + ext
}

// streamIdleTimeout is how long a direct-play, download or optimized-version
// body may make no progress before its connection is closed (see
// middleware.StreamIdleDeadline). A var so tests can shorten it.
var streamIdleTimeout = middleware.DefaultStreamIdleTimeout

// StreamFile handles GET /media/stream/{id}.
// Looks up the file in the DB and serves it directly using the stored absolute
// path. Requires authentication — browser <video> elements send same-origin
// cookies, so the cookie auth path in the auth middleware applies here too.
// Enforces per-library ACL and content-rating restriction on the parent item.
func (h *ItemHandler) StreamFile(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	if err != nil {
		respond.BadRequest(w, r, "invalid file id")
		return
	}

	file, err := h.media.GetFile(r.Context(), id)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get file for stream", "id", id, "err", err)
		respond.InternalError(w, r)
		return
	}

	if file.Status != "active" {
		respond.NotFound(w, r)
		return
	}

	// Enforce per-library ACL and content rating restriction via the parent item.
	item, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, file.MediaItemID)
	if !ok {
		return
	}
	// A planted link to a non-media file (the server's .env, say) is indexed
	// with minimal metadata; never stream it (see refuseUnprobedLink).
	if refuseUnprobedLink(w, r, h.mediaStore(), h.logger, file, item) {
		return
	}

	// Parental watch limit. Direct play serves the same bytes a transcode
	// session would, so it needs the same gate — without it a restricted
	// profile just had to pick a direct-playable title to watch outside its
	// allowed hours indefinitely. Checked after the ACL/rating gates (cheapest
	// rejections first).
	//
	// EVERY request, not just byte-0 opens. This used to be gated on
	// isPlaybackStart(r), on the theory that a Range continuation belonged to a
	// session the first request already authorized. It doesn't hold: `Range:
	// bytes=1-` is trivially settable, never satisfies the predicate, and
	// streams the whole file ungated. The rationale also claimed the progress
	// heartbeat would catch the dodge — but the heartbeat is client-driven, and
	// "stop sending progress beacons" is listed in watchLimitBlocks' own doc as
	// one of the bypasses this gate exists to close. A control a client can
	// decline to trigger is not a control.
	//
	// The DB cost that motivated the carve-out is handled where it belongs, by
	// the short-TTL memo in front of the policy lookup (see watchLimitMemo), so
	// range-heavy playback costs a map read rather than a round trip.
	if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
		if watchLimitBlocks(w, r, h.watchLimit, h.logger, claims.UserID) {
			return
		}
		// Admin stop: refuse this (user, item, client) for the stop window so
		// a client that ignores the playback.stop event stops too.
		if playbackStopBlocks(w, r, h.stops, claims.UserID, file.MediaItemID) {
			return
		}
		// Admin-set concurrent-stream limit: a new direct play counts.
		if h.streamLimit.BlocksNewStream(w, r, streamRequest{
			user: claims.UserID, clientIP: canonicalIP(audit.ClientIP(r)), item: file.MediaItemID,
		}) {
			return
		}
		// The play decision: a video it would convert for this viewer isn't
		// served as-is (see DirectPlayGate).
		if h.directGate.Blocks(w, r, claims.UserID, file) {
			return
		}
		// Accrue usage from the serving path itself (throttled; restricted
		// users only). Direct play used to enforce the allowed-hours window
		// here but count NOTHING toward the daily budget unless the client
		// volunteered progress beacons.
		h.usageAccrue.Tick(r.Context(), h.logger, claims.UserID)
		// Remember this as a direct play so the item's progress reports are
		// attributed even when the client doesn't say so (see noteDirectPlay).
		h.noteDirectPlay(r, claims.UserID, file.MediaItemID)
	}

	if h.tracker != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		clientIP := r.RemoteAddr
		if host, _, err := net.SplitHostPort(clientIP); err == nil {
			clientIP = host
		}
		clientName := r.Header.Get("User-Agent")
		if idx := strings.IndexByte(clientName, '/'); idx > 0 {
			clientName = clientName[:idx]
		}
		if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
			// Attributed to the viewer + item so Now Playing can name them
			// and an admin stop can target exactly this stream.
			h.tracker.TouchFile(claims.UserID, canonicalIP(clientIP), file.MediaItemID, file.ID, file.FilePath, clientName)
		} else {
			h.tracker.Touch(clientIP, file.FilePath, clientName)
		}
	}

	// Replace the per-request WriteTimeout for streaming responses.
	// The API server sets a 60 s WriteTimeout to bound regular JSON
	// handlers, but a streamed media body legitimately holds the
	// response open for the duration of playback. Browsers don't
	// trip this — they download the whole body at LAN speed in
	// well under a second — but the desktop native engine reads
	// at decode rate (~600 KB/s for a 24/192 FLAC), so the server
	// would close the connection at 60 s mid-track. The deadline
	// used to be cleared outright, which let a client that stopped
	// reading hold the goroutine, file and socket forever; it now
	// rolls forward while the client makes progress and closes the
	// connection after streamIdleTimeout without any.
	w = middleware.StreamIdleDeadline(w, streamIdleTimeout)

	// Serve via the media store: the local backend streams from FilePath with
	// full Range support (as the previous http.ServeFile did); an object-storage
	// backend 302s the client to a presigned bucket URL, taking the bytes off
	// the app tier (HA roadmap §3). Not for a viewer the gates above must see on
	// every Range request: the bucket would serve the rest of the title without
	// them (see offloadTTL), so those bytes stream through here. A file
	// opened through a link must be the one the scan probed (see
	// linkedFileCheck).
	ttl := offloadTTL(r.Context(), h.mediaStore(), middleware.ClaimsFromContext(r.Context()), h.watchLimit, h.streamLimit, file.DurationMS)
	remote := mediastore.IsRemote(file.FilePath)
	if remote {
		// Its path says nothing, and what the other server sends doesn't get to say what
		// it is.
		w.Header().Set("Content-Type", remoteType(file))
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	if err := mediastore.ServeWithLinkCheck(w, r, h.mediaStore(), file.FilePath, filepath.Base(file.FilePath), ttl,
		linkedFileCheck(h.logger, file, item)); err != nil {
		if remote {
			w.Header().Del("Content-Type")
			failRemote(w, r, h.logger, file, err)
			return
		}
		if errors.Is(err, mediastore.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "serve stream", "file_id", id, "err", err)
		respond.InternalError(w, r)
		return
	}
}

func itemStateToEventType(state string) string {
	switch state {
	case "paused":
		return "pause"
	case "stopped":
		return "stop"
	default:
		return "play"
	}
}

func parseJSONBAudioStreams(data []byte) []AudioStreamJSON {
	if len(data) == 0 {
		return []AudioStreamJSON{}
	}
	var raw []map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return []AudioStreamJSON{}
	}
	out := make([]AudioStreamJSON, 0, len(raw))
	for _, s := range raw {
		out = append(out, AudioStreamJSON{
			Index:    int(asFloat64(s["index"])),
			Codec:    asString(s["codec"]),
			Channels: int(asFloat64(s["channels"])),
			Language: asString(s["language"]),
			Title:    asString(s["title"]),
			Profile:  asString(s["profile"]),
		})
	}
	return out
}

// snapToChapterStart walks the chapter list and returns the start_ms
// of the chapter that contains [positionMS]. When [positionMS] is
// before the first chapter or the chapters slice is empty, the
// position passes through unchanged — keeps the function safe to call
// unconditionally on items that may or may not have chapter metadata.
//
// Audiobook chapters are dense (~30 chapters in a typical novel);
// linear scan is well below the cost of the SQL roundtrip that
// produced the position itself, so binary-search would be premature.
func snapToChapterStart(chapters []ChapterJSON, positionMS int64) int64 {
	snapped := positionMS
	for _, c := range chapters {
		if c.StartMS <= positionMS {
			snapped = c.StartMS
		} else {
			break
		}
	}
	return snapped
}

func parseJSONBChapters(data []byte) []ChapterJSON {
	if len(data) == 0 {
		return []ChapterJSON{}
	}
	var raw []map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return []ChapterJSON{}
	}
	out := make([]ChapterJSON, 0, len(raw))
	for _, c := range raw {
		out = append(out, ChapterJSON{
			Title:   asString(c["title"]),
			StartMS: int64(asFloat64(c["start_ms"])),
			EndMS:   int64(asFloat64(c["end_ms"])),
		})
	}
	return out
}

func parseJSONBSubtitleStreams(data []byte) []SubtitleStreamJSON {
	if len(data) == 0 {
		return []SubtitleStreamJSON{}
	}
	var raw []map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return []SubtitleStreamJSON{}
	}
	out := make([]SubtitleStreamJSON, 0, len(raw))
	for _, s := range raw {
		out = append(out, SubtitleStreamJSON{
			Index:    int(asFloat64(s["index"])),
			Codec:    asString(s["codec"]),
			Language: asString(s["language"]),
			Title:    asString(s["title"]),
			Forced:   asBool(s["forced"]),
			SDH:      asBool(s["sdh"]),
			Default:  asBool(s["default"]),
			// From the codec, so rows scanned before the field have it too.
			ImageBased: ocr.IsImageBased(asString(s["codec"])),
		})
	}
	return out
}

// linkOCRTextVersions points each image subtitle stream at its OCR'd text
// version among the file's external subtitles (TextVersionID).
func linkOCRTextVersions(streams []SubtitleStreamJSON, ext []ExternalSubtitleJSON) {
	for i := range streams {
		want := "stream_" + strconv.Itoa(streams[i].Index)
		for _, e := range ext {
			if e.Source == "ocr" && e.SourceID != nil && *e.SourceID == want {
				streams[i].TextVersionID = e.ID
				break
			}
		}
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asFloat64(v any) float64 {
	f, _ := v.(float64)
	return f
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func uuidPtrToStringPtr(u *uuid.UUID) *string {
	if u == nil {
		return nil
	}
	s := u.String()
	return &s
}

// ServeSubtitle handles GET /media/subtitles/{fileId}/{streamIndex}.
// Extracts a subtitle stream from the media file and returns it as WebVTT.
// Only text-based subtitle codecs (srt, ass, subrip, mov_text, webvtt) are supported.
func (h *ItemHandler) ServeSubtitle(w http.ResponseWriter, r *http.Request) {
	fileID, err := uuid.Parse(chi.URLParam(r, "fileId"))
	if err != nil {
		respond.BadRequest(w, r, "invalid file id")
		return
	}
	streamIdx, err := strconv.Atoi(chi.URLParam(r, "streamIndex"))
	if err != nil || streamIdx < 0 {
		respond.BadRequest(w, r, "invalid stream index")
		return
	}

	file, err := h.media.GetFile(r.Context(), fileID)
	if err != nil {
		if errors.Is(err, media.ErrNotFound) {
			respond.NotFound(w, r)
			return
		}
		h.logger.ErrorContext(r.Context(), "get file for subtitle", "id", fileID, "err", err)
		respond.InternalError(w, r)
		return
	}

	if file.Status != "active" {
		respond.NotFound(w, r)
		return
	}

	// Enforce per-library ACL and content rating via the parent item.
	if _, ok := loadVisibleItem(w, r, h.media, h.access, h.logger, file.MediaItemID); !ok {
		return
	}

	// Validate the requested index is an actual text-based subtitle stream
	// before shelling out. Without this, a request for an image-based track
	// (PGS/VOBSUB) ran `ffmpeg -map 0:N -f webvtt`, which fails the
	// unsupported conversion and returned an empty 200 — a silently-broken
	// track to any client. Image-based streams must go through OCR instead;
	// say so explicitly. (The web player already routes them to OCR, but a
	// direct/older-client request shouldn't get a misleading empty success.)
	var found *SubtitleStreamJSON
	for _, s := range parseJSONBSubtitleStreams(file.SubtitleStreams) {
		if s.Index == streamIdx {
			s := s
			found = &s
			break
		}
	}
	if found == nil {
		respond.NotFound(w, r)
		return
	}
	if ocr.IsImageBased(found.Codec) {
		respond.Fail(w, r, http.StatusUnsupportedMediaType, "IMAGE_SUBTITLE", "error.subtitle.imageBasedText", nil)
		return
	}

	// The admin's timing correction for this stream (0 = none). Applied to
	// the served cues only: the cache below holds the stream as extracted,
	// so an offset change takes effect on the next request without a
	// re-extraction, and serveVTT's ETag covers the shifted bytes.
	// ?start_ms= rebases the cues onto a player timeline that starts there
	// (a cast's mid-title HLS session; see subtitleRebaseMS).
	offset := h.subtitleStreamOffset(r.Context(), fileID, streamIdx) - subtitleRebaseMS(r)

	// Uncached fallback (no cache dir wired — tests / minimal deployments):
	// stream ffmpeg straight to the client, the original behaviour. With an
	// offset the output is buffered so the cues can be shifted. Both are
	// capped at maxEmbeddedSubtitleBytes, as the cached extraction is.
	if h.subtitleCacheDir == "" && offset != 0 {
		var buf bytes.Buffer
		capped := newSubtitleCapWriter(&buf)
		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			append(ffsafe.InputProtocolArgs(file.FilePath),
				"-i", file.FilePath, "-map", fmt.Sprintf("0:%d", streamIdx),
				"-f", "webvtt", "-v", "quiet", "pipe:1")...)
		cmd.Stdout = capped
		err := cmd.Run()
		if capped.exceeded {
			respondSubtitleTooLarge(w, r)
			return
		}
		if err != nil {
			h.logger.WarnContext(r.Context(), "subtitle extraction failed",
				"file_id", fileID, "stream", streamIdx, "err", err)
			respond.InternalError(w, r)
			return
		}
		serveVTT(w, r, buf.Bytes(), offset)
		return
	}
	if h.subtitleCacheDir == "" {
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		// `private`: embedded-subtitle extraction is ACL + rating gated per
		// request on a token-free same-origin URL, so a shared cache must not
		// serve one user's authorized cues to another. no-cache, as in
		// serveVTT, so a later offset change isn't hidden behind a max-age.
		w.Header().Set("Cache-Control", "private, no-cache")
		// -protocol_whitelist confines the demuxer to local protocols so a
		// crafted source file cannot turn this extraction (whose WebVTT output
		// is returned straight to the caller) into an SSRF or remote fetch. It
		// is an input option and must precede -i. See internal/ffsafe.
		cmd := exec.CommandContext(r.Context(), "ffmpeg",
			append(ffsafe.InputProtocolArgs(file.FilePath),
				"-i", file.FilePath, "-map", fmt.Sprintf("0:%d", streamIdx),
				"-f", "webvtt", "-v", "quiet", "pipe:1")...)
		// Headers are already out, so a track past the cap is cut short.
		capped := newSubtitleCapWriter(w)
		cmd.Stdout = capped
		if err := cmd.Run(); err != nil || capped.exceeded {
			h.logger.WarnContext(r.Context(), "subtitle extraction failed",
				"file_id", fileID, "stream", streamIdx, "err", err, "too_large", capped.exceeded)
		}
		return
	}

	// Extracted embedded subtitles are immutable per (file, stream), so cache
	// them. The extraction demuxes the whole source file — instant for a small
	// file, but 25–60s for a 4K UHD remux, which times out behind a reverse
	// proxy (Cloudflare 520) and gets the ffmpeg killed mid-run, caching
	// nothing so the next request starts over. Cache once → every later request
	// (and the proxy's own retry of a slow first one) is instant.
	cachePath := filepath.Join(h.subtitleCacheDir, "embedded", fileID.String(), strconv.Itoa(streamIdx)+".vtt")
	if h.serveCachedSubtitle(w, r, cachePath, offset) {
		return
	}

	// Miss: extract once. DoChan (not Do) so this request goroutine releases on
	// a client/proxy disconnect — the extraction runs detached and still caches
	// for the retry, instead of pinning the goroutine for up to the full 5-min
	// extraction timeout. The leader acquires a slot from subtitleExtractSem
	// before shelling ffmpeg, bounding concurrent whole-file demuxes (a 4K
	// remux is 25–60s of disk+CPU each) so a fan of distinct-file requests
	// can't saturate the box; deduped followers share the leader's result.
	ch := h.subtitleExtract.DoChan(cachePath, func() (any, error) {
		if mediastore.IsRemote(file.FilePath) {
			// Another server's work, and it can take as long as it likes: not in the way of
			// this one's own.
			return h.remoteText(context.WithoutCancel(r.Context()), file.FilePath, streamIdx, cachePath)
		}
		select {
		case h.subtitleExtractSem <- struct{}{}:
			defer func() { <-h.subtitleExtractSem }()
		case <-time.After(2 * time.Minute):
			return nil, fmt.Errorf("subtitle extraction queue saturated")
		}
		return extractEmbeddedSubtitleToCache(file.FilePath, streamIdx, cachePath)
	})
	select {
	case <-r.Context().Done():
		// Client/proxy gave up; the extraction continues and caches for the
		// inevitable retry. Don't write — the connection is gone.
		return
	case res := <-ch:
		if errors.Is(res.Err, errSubtitleTooLarge) {
			respondSubtitleTooLarge(w, r)
			return
		}
		if res.Err != nil {
			h.logger.WarnContext(r.Context(), "subtitle extraction failed",
				"file_id", fileID, "stream", streamIdx, "err", res.Err)
			respond.Fail(w, r, http.StatusInternalServerError, "SUBTITLE_PREPARING", "error.subtitle.preparing", nil)
			return
		}
		data := res.Val.([]byte)
		if offset != 0 {
			// Every waiter on this extraction shares data, but each shift
			// is its own copy: bound those as for a cached track.
			release, ok := h.holdShiftSlot(r, int64(len(data)))
			if !ok {
				return
			}
			defer release()
		}
		serveVTT(w, r, data, offset)
	}
}

// Remote is what a server needs for titles on linked servers (their files' paths are
// mediastore.IsRemote). The zero value is for one without links.
type Remote struct {
	// Prepare has the subtitles beside a title, and whether it has seek pictures, in the
	// database before its page is shown.
	Prepare func(ctx context.Context, item uuid.UUID)
	// Text reads a text subtitle stream out of a film, as WebVTT. The other server does it.
	Text func(ctx context.Context, path string, stream int) ([]byte, error)
}

// WithRemote plays those titles.
func (h *ItemHandler) WithRemote(r Remote) *ItemHandler {
	h.remote = r
	return h
}

// remoteText is extractEmbeddedSubtitleToCache for a film on a linked server.
func (h *ItemHandler) remoteText(ctx context.Context, path string, streamIdx int, cachePath string) ([]byte, error) {
	if h.remote.Text == nil {
		return nil, mediastore.ErrNotFound
	}
	data, err := h.remote.Text(ctx, path, streamIdx)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty subtitle output")
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir subtitle cache: %w", err)
	}
	if err := os.WriteFile(cachePath+".tmp", data, 0o600); err != nil {
		return nil, err
	}
	return data, os.Rename(cachePath+".tmp", cachePath)
}

// EmbeddedText reads a text subtitle stream out of one of this server's files, as WebVTT, for
// a linked server that plays it. Whether that may have it was checked. ErrNotFound when there
// is no such stream.
func (h *ItemHandler) EmbeddedText(ctx context.Context, fileID uuid.UUID, streamIdx int) ([]byte, error) {
	file, err := h.media.GetFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if file.Status != "active" || h.subtitleCacheDir == "" || mediastore.IsRemote(file.FilePath) ||
		!slices.ContainsFunc(parseJSONBSubtitleStreams(file.SubtitleStreams), func(s SubtitleStreamJSON) bool { return s.Index == streamIdx && !ocr.IsImageBased(s.Codec) }) {
		return nil, mediastore.ErrNotFound
	}
	cachePath := filepath.Join(h.subtitleCacheDir, "embedded", fileID.String(), strconv.Itoa(streamIdx)+".vtt")
	if data, err := os.ReadFile(cachePath); err == nil && int64(len(data)) <= maxEmbeddedSubtitleBytes {
		return data, nil
	}
	// The same work, and the same limits, as for a viewer here (ServeSubtitle).
	done := h.subtitleExtract.DoChan(cachePath, func() (any, error) {
		select {
		case h.subtitleExtractSem <- struct{}{}:
			defer func() { <-h.subtitleExtractSem }()
		case <-time.After(2 * time.Minute):
			return nil, errors.New("subtitle extraction queue saturated")
		}
		return extractEmbeddedSubtitleToCache(file.FilePath, streamIdx, cachePath)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err() // it goes on, and is there for the next time
	case res := <-done:
		if res.Err != nil {
			return nil, res.Err
		}
		data, _ := res.Val.([]byte)
		return data, nil
	}
}

// extractEmbeddedSubtitleToCache runs ffmpeg to convert one embedded subtitle
// stream to WebVTT and atomically writes it to cachePath, returning the bytes.
// The ffmpeg runs on a DETACHED context (not the HTTP request's) so a client
// or reverse-proxy timeout doesn't kill a long 4K demux mid-flight — it
// finishes and populates the cache for the retry. Bounded at 5 min so a
// pathological input can't pin a process forever, and at
// maxEmbeddedSubtitleBytes of output: a track past it leaves a too-large
// marker instead of a cache file and returns errSubtitleTooLarge.
func extractEmbeddedSubtitleToCache(srcPath string, streamIdx int, cachePath string) ([]byte, error) {
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir subtitle cache: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	tmp := cachePath + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return nil, err
	}
	// Confine the demuxer to local protocols (input option — must precede -i).
	// See internal/ffsafe.
	cmd := exec.CommandContext(ctx, "ffmpeg",
		append(ffsafe.InputProtocolArgs(srcPath),
			"-i", srcPath, "-map", fmt.Sprintf("0:%d", streamIdx),
			"-f", "webvtt", "-v", "quiet", "pipe:1")...)
	capped := newSubtitleCapWriter(out)
	cmd.Stdout = capped
	runErr := cmd.Run()
	_ = out.Close()
	if capped.exceeded {
		_ = os.Remove(tmp)
		// Remember it, so the next request doesn't demux the whole source
		// again only to hit the same cap.
		markSubtitleTooLarge(cachePath)
		return nil, errSubtitleTooLarge
	}
	if runErr != nil {
		_ = os.Remove(tmp)
		return nil, runErr
	}
	data, err := os.ReadFile(tmp) // at most maxEmbeddedSubtitleBytes: capped above
	if err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	if len(data) == 0 {
		// Don't cache an empty extraction — it would mask a later good run.
		_ = os.Remove(tmp)
		return nil, fmt.Errorf("empty subtitle output")
	}
	if err := os.Rename(tmp, cachePath); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	return data, nil
}

// watchLimitBlocks reports whether the caller is currently barred from
// starting playback by their parental watch policy, writing a
// 403 PARENTAL_LIMIT when so.
//
// Extracted so every playback ENTRY POINT shares one implementation. The
// policy used to be checked in exactly two places — transcode Start and the
// client-supplied progress heartbeat — so direct play, download and the
// static-ABR ladder served the same bytes with no gate at all. A restricted
// profile only had to pick a direct-playable title (or stop sending progress
// beacons) to watch indefinitely outside its allowed hours.
//
// Fail-open on a store error, matching Start: this is a household cap, not a
// paywall, and a DB blip must not stop the whole family watching.
func watchLimitBlocks(
	w http.ResponseWriter, r *http.Request,
	wl ItemWatchLimit, logger *slog.Logger, userID uuid.UUID,
) bool {
	if wl == nil {
		return false
	}
	if v := checkWatchLimit(r.Context(), wl, logger, userID, watchLimitNow(r.Context(), wl)); !v.allowed {
		respond.Error(w, r, http.StatusForbidden, "PARENTAL_LIMIT", v.reason)
		return true
	}
	return false
}

// watchLimitVerdict is checkWatchLimit's answer.
type watchLimitVerdict struct {
	// restricted: a limit applies to the user (false on a policy-store
	// error: fail open).
	restricted bool
	// allowed: the user may watch now; reason says why not.
	allowed bool
	reason  string
}

// checkWatchLimit is the one evaluation of the parental watch limit every
// gate shares (watchLimitBlocks, and the progress heartbeat, which also
// accrues usage when restricted). It used to be copied three times, and the
// copies disagreed on what a failed usage read meant. Fail-open on a store
// error: a household cap, not a paywall. A failed usage read is logged and
// counted as no usage yet, so allowed hours still hold.
func checkWatchLimit(ctx context.Context, wl ItemWatchLimit, logger *slog.Logger, userID uuid.UUID, now time.Time) watchLimitVerdict {
	if logger == nil {
		logger = slog.Default()
	}
	policy, err := wl.GetPolicy(ctx, userID)
	if err != nil {
		logger.WarnContext(ctx, "watch-limit: get policy", "err", err)
		return watchLimitVerdict{allowed: true}
	}
	if !policy.Restricted() {
		return watchLimitVerdict{allowed: true}
	}
	used, err := wl.TodayUsageSeconds(ctx, userID, watchlimit.LocalDay(now))
	if err != nil {
		logger.WarnContext(ctx, "watch-limit: today usage", "err", err)
		used = 0
	}
	allowed, reason := watchlimit.Evaluate(policy, used, now)
	return watchLimitVerdict{restricted: true, allowed: allowed, reason: reason}
}

// dateString formats a calendar date as YYYY-MM-DD; nil stays nil.
func dateString(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.Format("2006-01-02")
	return &s
}
