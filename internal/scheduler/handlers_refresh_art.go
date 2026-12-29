package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// MissingArtLister returns the backfill's pool of top-level items (movies +
// shows) with no poster, and records each enrichment attempt. We lean on
// the media service surface here so handlers don't drag in db/gen.
type MissingArtLister interface {
	// ListItemsMissingArtDue returns poster-less items not attempted within
	// retryAfter, least recently attempted first, capped to limit.
	ListItemsMissingArtDue(ctx context.Context, limit int32, retryAfter time.Duration) ([]media.ArtBackfillItem, error)
	// TouchEnrichAttempt stamps last_enrich_attempted_at.
	TouchEnrichAttempt(ctx context.Context, id uuid.UUID) error
}

// MissingArtEnricher is the enricher surface the backfill uses. Mirrors
// the v1 package's ItemEnricher but kept local so the scheduler doesn't
// import the API layer.
type MissingArtEnricher interface {
	// EnrichItem is the forced refresh (seasons and episodes re-run too):
	// used for items whose art the sweep just cleared as dangling.
	EnrichItem(ctx context.Context, itemID uuid.UUID) error
	// BackfillItem enriches the item without forcing that cascade: the
	// automatic retry of a poster-less item.
	BackfillItem(ctx context.Context, itemID uuid.UUID) error
}

// SharedArtFixer gives titles that have one picture between them their own. A few
// at a time: for a library whose films all lie in one folder, that is a lookup and two
// pictures for each. It returns how many are settled, how many couldn't be looked up,
// and how many are left for other runs. Satisfied by *scanner.Enricher.
type SharedArtFixer interface {
	GiveOwnPictures(ctx context.Context, limit int, retryAfter time.Duration) (settled, failed, left int, err error)
}

// defaultArtRetryAfter is how long a poster-less item rests after an
// enrichment attempt before the scheduled backfill retries it. The task
// runs every 2 h; without a rest the same newest 200 titles were re-run 12
// times a day while older ones never got a turn. A day still recovers a
// library within a day of the operator fixing an API key or an outage
// ending (the scanner's own retry gate waits a week).
const defaultArtRetryAfter = 24 * time.Hour

// ArtVerifierStore is the slice of the media service the dangling-artwork
// verification sweep needs: walk every art-claiming movie/show row, and
// clear the paths whose files are confirmed gone. Separate from
// MissingArtLister so verification stays optional (the handler runs
// list-only when it isn't wired).
type ArtVerifierStore interface {
	ListItemsWithArt(ctx context.Context, afterID uuid.UUID, limit int32) ([]media.ArtPathsItem, error)
	ClearItemArtPaths(ctx context.Context, id uuid.UUID, clearPoster, clearFanart bool) error
}

// RefreshArtConfig is the optional JSON payload for the
// refresh_missing_art task. Limit caps how many items the run will
// touch; defaults to 200 when unset, matches the maintenance
// endpoint's default. Operator can crank it up via the Tasks UI for
// a one-off catch-up sweep on a freshly imported library.
//
// RetryAfterHours is how long an item rests after an attempt before the
// backfill retries it (default 24, max 720). 0 retries every poster-less
// item regardless, for a one-off catch-up right after fixing an API key.
type RefreshArtConfig struct {
	Limit           int32  `json:"limit"`
	RetryAfterHours *int32 `json:"retry_after_hours,omitempty"`
}

// artVerifyBatchSize is the keyset page size for the dangling-artwork
// sweep. Bounds per-query memory; the sweep itself always walks the
// full art-bearing set (a stat per claimed path is cheap next to the
// TMDB round-trips the enrich loop below makes).
const artVerifyBatchSize = 500

// artPresence classifies one stored artwork path against the filesystem
// (or object store) it is supposed to live in.
type artPresence int

const (
	// artPresent: the file exists under at least one library root.
	artPresent artPresence = iota
	// artDangling: the file is gone but its parent directory exists under
	// some root — the media folder is reachable and the image inside it
	// was deleted (release upgrade rewrote the folder contents, operator
	// removed poster.jpg, sync tool dropped it). Safe to clear + re-enrich.
	artDangling
	// artUnverifiable: neither the file nor its parent directory resolves
	// under any root. That's what an unmounted volume, a renamed folder, or
	// a fully deleted release looks like — the scan-side orphan handling
	// owns those lifecycles, and clearing art on a temporarily missing
	// mount would trigger a pointless refetch storm when it returns. Leave
	// untouched. (Object-storage backends, where directory keys don't
	// exist, could only ever land here, so the sweep doesn't run there.)
	artUnverifiable
)

// RefreshMissingArtHandler re-enriches items missing artwork on a cron,
// so a partially-enriched library self-heals without the operator
// hitting a button (Settings > Tasks > Run now triggers it on demand;
// v3 removed the separate maintenance endpoint). This handler is the safety net
// so users don't have to know it exists.
//
// When WithArtVerification is wired it additionally sweeps items that
// CLAIM artwork and verifies the files still exist: a poster_path can
// outlive its file, and until it is cleared every client renders a 404
// tile while both the missing-art query (poster IS NULL) and the
// scanner's enrich gate (poster set + well-shaped ⇒ enriched) look the
// other way. Confirmed-dangling paths are cleared and the items fed
// through the same enrich loop, so the poster is refetched when the
// provider still has one and the row falls back to a clean titled
// placeholder when it doesn't.
type RefreshMissingArtHandler struct {
	media    MissingArtLister
	enricher MissingArtEnricher
	logger   *slog.Logger

	// Dangling-artwork verification deps — set via WithArtVerification,
	// all nil otherwise (verification skipped).
	artStore ArtVerifierStore
	roots    func() map[uuid.UUID][]string
	stat     ArtStatFunc
	// statDirs reports whether the stat backend has real directories
	// (local disk, NFS). Object stores don't: a directory key never exists,
	// so a missing file can never be shown dangling there and the sweep is
	// skipped rather than spend a HEAD request per stored path for nothing.
	statDirs func() bool
	// batchSize overrides artVerifyBatchSize in tests.
	batchSize int32

	// shared is set via WithSharedArt; nil leaves shared pictures alone.
	shared SharedArtFixer
}

// NewRefreshMissingArtHandler constructs the handler.
func NewRefreshMissingArtHandler(media MissingArtLister, enricher MissingArtEnricher, logger *slog.Logger) *RefreshMissingArtHandler {
	return &RefreshMissingArtHandler{media: media, enricher: enricher, logger: logger, batchSize: artVerifyBatchSize}
}

// ArtStatFunc stats an absolute path through the artwork media store:
// mediastore.Store.Stat, which reports a directory as FileInfo.IsDir.
type ArtStatFunc func(ctx context.Context, absPath string) (mediastore.FileInfo, error)

// WithArtVerification enables the dangling-artwork sweep. roots returns
// each library's scan paths keyed by library ID: an item's stored
// (library-relative) art path is resolved against its own library's roots
// only. stat is the artwork media store's Stat, so object-storage installs
// don't see every file as missing; it must answer for a directory (IsDir)
// as well as a file, because the dangling verdict rests on seeing the
// poster's folder. statDirs reports whether that store has real directories;
// on object storage (false) there is no folder to see, so the sweep is
// skipped for the run. Returns the handler for chaining.
func (h *RefreshMissingArtHandler) WithArtVerification(
	store ArtVerifierStore,
	roots func() map[uuid.UUID][]string,
	stat ArtStatFunc,
	statDirs func() bool,
) *RefreshMissingArtHandler {
	h.artStore = store
	h.roots = roots
	h.stat = stat
	h.statDirs = statDirs
	return h
}

// WithSharedArt has each run also give titles that share a picture their own, as far
// as the run's limit has room for them. Returns the handler for chaining.
func (h *RefreshMissingArtHandler) WithSharedArt(fixer SharedArtFixer) *RefreshMissingArtHandler {
	h.shared = fixer
	return h
}

// giveOwnPictures is the last step of a run that has looked up as many items as used.
// It returns what to add to the task's result line.
func (h *RefreshMissingArtHandler) giveOwnPictures(ctx context.Context, limit, used int, retryAfter time.Duration) string {
	if h.shared == nil || used >= limit || ctx.Err() != nil {
		return ""
	}
	settled, failed, left, err := h.shared.GiveOwnPictures(ctx, limit-used, retryAfter)
	if err != nil {
		h.logger.WarnContext(ctx, "refresh_missing_art: give titles their own pictures", "err", err)
	}
	if settled+failed+left == 0 {
		return ""
	}
	return fmt.Sprintf("; own_pictures=%d failed=%d left=%d", settled, failed, left)
}

func (h *RefreshMissingArtHandler) verificationWired() bool {
	return h.artStore != nil && h.roots != nil && h.stat != nil && h.statDirs != nil
}

// Run is the scheduler entry point.
func (h *RefreshMissingArtHandler) Run(ctx context.Context, rawCfg json.RawMessage) (string, error) {
	cfg := RefreshArtConfig{Limit: 200}
	if len(rawCfg) > 0 {
		if err := json.Unmarshal(rawCfg, &cfg); err != nil {
			return "", fmt.Errorf("parse config: %w", err)
		}
	}
	if cfg.Limit <= 0 {
		cfg.Limit = 200
	}
	if cfg.Limit > 1000 {
		cfg.Limit = 1000
	}
	retryAfter := defaultArtRetryAfter
	if cfg.RetryAfterHours != nil {
		hours := min(max(*cfg.RetryAfterHours, 0), 720)
		retryAfter = time.Duration(hours) * time.Hour
	}

	// Phase 1 (optional): verify claimed artwork, clear confirmed-dangling
	// paths. Runs before the missing-art listing so a cleared poster lands
	// in this run's pool instead of waiting for the next tick.
	stats, healIDs := h.verifyArtPaths(ctx)
	verifySummary := ""
	if stats.objectStore {
		verifySummary = "art_check=skipped (object storage); "
	} else if h.verificationWired() {
		verifySummary = fmt.Sprintf("art_checked=%d dangling_cleared=%d", stats.checked, stats.cleared)
		if stats.unverifiable > 0 {
			// Surfaced because a LARGE count is an operator signal: a
			// scan-path volume that isn't mounted looks exactly like this.
			verifySummary += fmt.Sprintf(" unverifiable=%d", stats.unverifiable)
		}
		verifySummary += "; "
	}

	items, err := h.media.ListItemsMissingArtDue(ctx, cfg.Limit, retryAfter)
	if err != nil {
		return "", fmt.Errorf("list items missing art: %w", err)
	}

	// Candidates = the missing-art pool plus any just-cleared item the pool
	// query didn't return: a fanart-only clear leaves poster_path set, on
	// an over-cap backlog the capped listing can crowd cleared items out,
	// and a recent attempt keeps an item out of the pool. Dedupe so nothing
	// is enriched twice in one run.
	//
	// Only just-cleared items get the forced refresh (seasons and episodes
	// re-run too): their art was there and is gone, so it all needs
	// refetching. The automatic retry of a poster-less item runs as a scan
	// would, leaving children that already have their metadata alone.
	type candidate struct {
		id    uuid.UUID
		title string
		force bool
	}
	heal := make(map[uuid.UUID]bool, len(healIDs))
	for _, id := range healIDs {
		heal[id] = true
	}
	seen := make(map[uuid.UUID]bool, len(items)+len(healIDs))
	cands := make([]candidate, 0, len(items)+len(healIDs))
	for _, it := range items {
		if seen[it.ID] {
			continue
		}
		seen[it.ID] = true
		cands = append(cands, candidate{id: it.ID, title: it.Title, force: heal[it.ID]})
	}
	for _, id := range healIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		cands = append(cands, candidate{id: id, force: true})
	}

	if len(cands) == 0 {
		return verifySummary + "no items missing art" + h.giveOwnPictures(ctx, int(cfg.Limit), 0, retryAfter), nil
	}

	var refreshed, failed int
	for _, c := range cands {
		if ctx.Err() != nil {
			break
		}
		var err error
		if c.force {
			err = h.enricher.EnrichItem(ctx, c.id)
		} else {
			err = h.enricher.BackfillItem(ctx, c.id)
		}
		// Every attempt counts, found or not (as on a scan), so the item
		// rests for retryAfter and the rest of the backlog gets a turn. Not
		// when the run was cancelled: that attempt didn't really happen.
		if ctx.Err() == nil {
			if terr := h.media.TouchEnrichAttempt(ctx, c.id); terr != nil {
				h.logger.WarnContext(ctx, "refresh_missing_art: touch enrich attempt",
					"item_id", c.id, "err", terr)
			}
		}
		if err != nil {
			h.logger.WarnContext(ctx, "refresh_missing_art: item failed",
				"item_id", c.id, "title", c.title, "err", err)
			failed++
			continue
		}
		refreshed++
	}

	return fmt.Sprintf("%scandidates=%d refreshed=%d failed=%d", verifySummary, len(cands), refreshed, failed) +
		h.giveOwnPictures(ctx, int(cfg.Limit), len(cands), retryAfter), nil
}

// artVerifyStats aggregates one verification sweep for the task's result line.
type artVerifyStats struct {
	checked      int // items whose claimed paths were probed
	cleared      int // items that had at least one dangling path cleared
	unverifiable int // items with a missing path that couldn't be safely classified
	// objectStore: the sweep was skipped because the artwork store has no
	// directories to tell a deleted poster from an unreachable folder.
	objectStore bool
}

// verifyArtPaths walks every art-claiming top-level item in keyset pages,
// stats each claimed path against its library's roots, and clears the ones
// confirmed dangling. Returns the sweep stats plus the IDs whose art was
// cleared so the caller can re-enrich them this run. Best-effort: any
// error degrades to "verify less", never blocks the classic missing-art
// phase. No-op when WithArtVerification wasn't called, and on object
// storage.
func (h *RefreshMissingArtHandler) verifyArtPaths(ctx context.Context) (artVerifyStats, []uuid.UUID) {
	var stats artVerifyStats
	if !h.verificationWired() {
		return stats, nil
	}
	// Read once per run: the backend only changes on an operator's storage
	// switch. Without directories a missing file can only ever classify as
	// unverifiable (see classifyArtPath), so walking every stored poster and
	// fanart would be one HEAD request each, tens of thousands every 2 h,
	// that can never clear anything.
	if !h.statDirs() {
		stats.objectStore = true
		h.logger.InfoContext(ctx, "refresh_missing_art: dangling-artwork verification is not supported on object storage; skipped")
		return stats, nil
	}
	libRoots := h.roots()
	if len(libRoots) == 0 {
		// No libraries (or the lookup failed) — nothing is resolvable, and
		// clearing on a guess is exactly what the unverifiable guard forbids.
		return stats, nil
	}

	batchSize := h.batchSize
	if batchSize <= 0 {
		batchSize = artVerifyBatchSize
	}

	var healIDs []uuid.UUID
	after := uuid.Nil
	for {
		batch, err := h.artStore.ListItemsWithArt(ctx, after, batchSize)
		if err != nil {
			h.logger.WarnContext(ctx, "refresh_missing_art: list items with art", "err", err)
			return stats, healIDs
		}
		if len(batch) == 0 {
			return stats, healIDs
		}
		for i := range batch {
			it := &batch[i]
			after = it.ID
			if ctx.Err() != nil {
				return stats, healIDs
			}
			stats.checked++
			// Only the item's own library: a path is relative to one of its
			// roots, and probing every other library's roots cost a stat (a
			// HEAD on object storage) per root per file. An unknown library
			// leaves roots empty, which classifies as unverifiable.
			roots := libRoots[it.LibraryID]
			sawUnverifiable := false
			clearPoster := false
			if it.PosterPath != nil {
				switch h.classifyArtPath(ctx, roots, *it.PosterPath) {
				case artPresent:
					// File is where the DB says it is — nothing to do.
				case artDangling:
					clearPoster = true
				case artUnverifiable:
					sawUnverifiable = true
				}
			}
			clearFanart := false
			if it.FanartPath != nil {
				switch h.classifyArtPath(ctx, roots, *it.FanartPath) {
				case artPresent:
					// File is where the DB says it is — nothing to do.
				case artDangling:
					clearFanart = true
				case artUnverifiable:
					sawUnverifiable = true
				}
			}
			if sawUnverifiable {
				stats.unverifiable++
			}
			if !clearPoster && !clearFanart {
				continue
			}
			if err := h.artStore.ClearItemArtPaths(ctx, it.ID, clearPoster, clearFanart); err != nil {
				h.logger.WarnContext(ctx, "refresh_missing_art: clear dangling art paths",
					"item_id", it.ID, "err", err)
				continue
			}
			stats.cleared++
			healIDs = append(healIDs, it.ID)
			h.logger.InfoContext(ctx, "refresh_missing_art: cleared dangling artwork reference",
				"item_id", it.ID, "type", it.Type,
				"cleared_poster", clearPoster, "cleared_fanart", clearFanart)
		}
		if int32(len(batch)) < batchSize {
			return stats, healIDs
		}
	}
}

// classifyArtPath resolves one stored library-relative artwork path against
// the item's library roots, mirroring how the /artwork/* route serves it. The
// dangling verdict requires positive evidence the file (and not its whole
// folder) is what's missing — see the artPresence constants. That evidence
// is a stat of the folder, so this needs a store with real directories
// (verifyArtPaths doesn't call it on object storage).
func (h *RefreshMissingArtHandler) classifyArtPath(ctx context.Context, roots []string, rel string) artPresence {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) ||
		(len(clean) >= 2 && clean[1] == ':') {
		// Legacy-bad shapes (absolute paths, traversal, .artwork/ era
		// leftovers) are the scanner's badPosterPath territory — it already
		// forces re-enrichment for those. Not ours to clear.
		return artUnverifiable
	}
	// The art must be a file and its folder a directory: a directory where
	// poster.jpg should be serves nothing (the artwork route refuses it),
	// and a file where the folder should be is no evidence of a folder.
	dirSeen := false
	for _, root := range roots {
		abs := filepath.Join(root, clean)
		if info, err := h.stat(ctx, abs); err == nil && !info.IsDir {
			return artPresent
		}
		if !dirSeen {
			if info, err := h.stat(ctx, filepath.Dir(abs)); err == nil && info.IsDir {
				dirSeen = true
			}
		}
	}
	if dirSeen {
		return artDangling
	}
	return artUnverifiable
}
