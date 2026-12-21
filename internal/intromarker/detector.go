package intromarker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
)

// introFingerprintSeconds — how much of each episode we fingerprint when
// searching for a shared intro. Netflix-style intros top out around 90s, but
// we also want enough signal to align noisy tails and cold opens.
const introFingerprintSeconds = 600

// creditsTailSeconds — we only scan the last N seconds of a file for black
// frames. Running blackdetect on a 90-minute file is wasteful and can be
// fooled by mid-show fades.
const creditsTailSeconds = 360

// Detector runs intro/credits detection on seasons and episodes. It is safe
// to call concurrently; each DetectSeason / DetectCredits call shells out to
// external binaries independently and only writes to the markers table.
type Detector struct {
	pool        *pgxpool.Pool
	mediaSvc    *media.Service
	logger      *slog.Logger
	fingerprint FingerprintFunc
	blackdetect BlackdetectFunc
	// toolCheck reports whether the external tools can run at all (nil:
	// don't check, the WithTools fakes need no binaries).
	toolCheck func() error
}

// requireTools checks that the binaries detection shells out to are on
// PATH: ffmpeg (decode, blackdetect) and fpcalc (fingerprint).
func requireTools() error {
	for _, bin := range []string{"ffmpeg", "fpcalc"} {
		if _, err := exec.LookPath(bin); err != nil {
			return err
		}
	}
	return nil
}

// errToolMissing marks a detection pass stopped because ffmpeg or fpcalc
// isn't there: every other episode would fail the same way.
var errToolMissing = errors.New("intro detection: ffmpeg or fpcalc not found")

// FingerprintFunc returns the raw chromaprint frames of durationSec seconds of
// path's audio from startSec (fpcalc through ffmpeg in production).
type FingerprintFunc func(ctx context.Context, path string, startSec, durationSec int) ([]uint32, error)

// BlackdetectFunc returns the start (ms) of the earliest sustained black
// region in the last tailSec seconds of path, 0 when none (ffmpeg in
// production).
type BlackdetectFunc func(ctx context.Context, path string, fileDurationSec, tailSec int) (int64, error)

// New returns a Detector wired to the given DB and media service.
func New(pool *pgxpool.Pool, mediaSvc *media.Service, logger *slog.Logger) *Detector {
	return &Detector{pool: pool, mediaSvc: mediaSvc, logger: logger,
		fingerprint: fingerprint, blackdetect: blackdetect, toolCheck: requireTools}
}

// WithTools replaces the external tools (tests: no ffmpeg or fpcalc, and a
// count of what each pass decodes). The PATH check for the real binaries
// goes with them.
func (d *Detector) WithTools(fp FingerprintFunc, bd BlackdetectFunc) *Detector {
	d.fingerprint, d.blackdetect, d.toolCheck = fp, bd, nil
	return d
}

// alignNeighbours is how many nearby episodes (by position in the season)
// each episode's fingerprint is aligned against. Aligning against every other
// episode cost N(N-1) alignments of ~23M operations each — about 90k for a
// 300-episode anime season — for a vote that a handful of neighbours already
// settles: an intro sits at the same offset of an episode whichever episode
// it is matched with.
const alignNeighbours = 6

// DetectSeason fingerprints every episode under seasonID, aligns each with its
// neighbours to locate the shared intro, and upserts an 'intro' marker per
// episode. It also runs blackdetect on each episode to find the credits start.
// Unconditional (the admin re-run): it ignores what earlier passes tried, and
// records this attempt so the automatic pass doesn't repeat it.
//
// Episodes with an existing manual marker are skipped — manual always wins.
// Errors on individual episodes are logged and skipped; the method returns
// an error only for failures that block the whole season (e.g. the season
// isn't found, or ffmpeg or fpcalc is missing).
func (d *Detector) DetectSeason(ctx context.Context, seasonID uuid.UUID) error {
	fileSet, err := gen.New(d.pool).GetIntroSeasonFileSet(ctx, seasonID)
	if err != nil {
		d.logger.WarnContext(ctx, "intro detection: read season file set", "season_id", seasonID, "err", err)
		fileSet = "" // run anyway; just don't record the attempt
	}
	return d.detectSeason(ctx, seasonID, fileSet, true)
}

// seasonEpisode is one episode as a detection pass sees it.
type seasonEpisode struct {
	item    *media.Item
	file    *media.File // the episode's first active file; nil = none
	path    string      // file's path when it exists on disk
	changed bool        // file differs from the one last examined (or never examined)
	// replaced: examined before, with a different file. Its auto-detected
	// markers were found in that old file, so they don't count: the episode
	// is detected again, and a stale marker nothing replaces is dropped
	// (staleIntro, staleCredits). Manual and chapter markers still count.
	replaced bool
	intro    bool // has an intro marker that counts (see replaced)
	credits  bool // has a credits marker that counts (see replaced)
	// staleIntro, staleCredits: replaced, with an auto marker of that kind.
	staleIntro, staleCredits bool
}

// detectSeason runs one season. full re-examines every episode (DetectSeason);
// otherwise only episodes whose file changed since their last attempt are
// fingerprinted (plus their neighbours, to align against) and blackdetected,
// and credits detection skips episodes that already have a credits marker.
// An episode whose file was replaced since it was examined doesn't count its
// auto-detected markers (they describe the old file): it is detected again,
// and a stale marker the new file doesn't show is dropped. Manual and
// chapter markers always count. fileSet is the season's file set to record
// as attempted ("" = don't).
func (d *Detector) detectSeason(ctx context.Context, seasonID uuid.UUID, fileSet string, full bool) error {
	episodes, err := d.mediaSvc.ListChildren(ctx, seasonID)
	if err != nil {
		return fmt.Errorf("list episodes for season %s: %w", seasonID, err)
	}
	q := gen.New(d.pool)
	seasonParam := pgtype.UUID{Bytes: seasonID, Valid: true}
	markers, err := q.ListIntroMarkersBySeason(ctx, seasonParam)
	if err != nil {
		return fmt.Errorf("list markers for season %s: %w", seasonID, err)
	}
	attempts, err := q.ListIntroEpisodeAttemptsBySeason(ctx, seasonParam)
	if err != nil {
		return fmt.Errorf("list detection attempts for season %s: %w", seasonID, err)
	}
	type fileKey struct {
		id   uuid.UUID
		size int64
		hash string
	}
	tried := make(map[uuid.UUID]fileKey, len(attempts))
	for _, a := range attempts {
		tried[a.EpisodeID] = fileKey{a.FileID, a.FileSize, a.FileHash}
	}
	keyOf := func(f *media.File) fileKey {
		k := fileKey{id: f.ID, size: f.FileSize}
		if f.FileHash != nil {
			k.hash = *f.FileHash
		}
		return k
	}

	// retry marks a failure that isn't the file's fault (a missing tool, a
	// file the disk can't currently see, shutdown): the affected episodes and
	// the season stay unrecorded so the next pass tries again.
	retry := false
	eps := make([]seasonEpisode, len(episodes))
	for i := range episodes {
		ep := &eps[i]
		ep.item = &episodes[i]
		files, ferr := d.mediaSvc.GetFiles(ctx, ep.item.ID)
		if ferr == nil && len(files) > 0 {
			ep.file = &files[0]
			k, examined := tried[ep.item.ID]
			ep.changed = !examined || k != keyOf(ep.file)
			// Only an episode examined before with another file is known
			// to carry that file's markers. One never examined (markers
			// from before the attempt records existed) keeps them, or
			// every returning season would be re-detected in full once.
			ep.replaced = examined && ep.changed
		}
		for _, m := range markers {
			if m.MediaItemID != ep.item.ID {
				continue
			}
			stale := ep.replaced && m.Source == "auto"
			switch m.Kind {
			case "intro":
				ep.intro = ep.intro || !stale
				ep.staleIntro = ep.staleIntro || stale
			case "credits":
				ep.credits = ep.credits || !stale
				ep.staleCredits = ep.staleCredits || stale
			}
		}
		if ferr != nil {
			retry = true
			continue
		}
		if ep.file == nil {
			continue
		}
		if !full && !ep.changed {
			continue // nothing to do for it, unless a target needs it as a neighbour (below)
		}
		if _, serr := os.Stat(ep.file.FilePath); serr != nil {
			d.logger.WarnContext(ctx, "episode file missing on disk",
				"episode_id", ep.item.ID, "path", ep.file.FilePath)
			retry = true
			continue
		}
		ep.path = ep.file.FilePath
	}

	// The intro work: every episode lacking an intro (full) or the changed
	// ones lacking one, and their neighbours to align against. A target
	// whose file isn't on disk (path still "" after the stat pass) can't be
	// fingerprinted, so it is left out: keeping it fingerprinted up to
	// alignNeighbours neighbours (10 minutes of audio each) for nothing, on
	// every pass while the file stays missing.
	hasFile := func(j int) bool { return eps[j].file != nil }
	var targets []int
	for i := range eps {
		if eps[i].file == nil || eps[i].path == "" {
			continue
		}
		if full || (eps[i].changed && !eps[i].intro) {
			targets = append(targets, i)
		}
	}
	toPrint := make(map[int]bool)
	for _, i := range targets {
		toPrint[i] = true
		for _, j := range nearest(i, len(eps), alignNeighbours, hasFile) {
			toPrint[j] = true
		}
	}
	d.logger.InfoContext(ctx, "detect season",
		"season_id", seasonID, "episodes", len(episodes), "full", full,
		"targets", len(targets), "fingerprinting", len(toPrint))

	fps := make([][]uint32, len(eps))
	// fpRetry marks the episodes whose fingerprint failed for a retryable
	// reason; a failure that is the file's own (undecodable audio) still
	// counts as attempted, so a broken file isn't re-decoded every pass.
	fpRetry := make(map[int]bool)
	var fingerprinted int
	if len(targets) > 0 && countTrue(hasFile, len(eps)) >= 2 {
		for i := range eps {
			if !toPrint[i] {
				continue
			}
			ep := &eps[i]
			if ep.path == "" {
				if _, serr := os.Stat(ep.file.FilePath); serr != nil {
					retry = true
					continue
				}
				ep.path = ep.file.FilePath
			}
			fp, ferr := d.fingerprint(ctx, ep.path, 0, introFingerprintSeconds)
			if ferr != nil {
				if errors.Is(ferr, exec.ErrNotFound) {
					// fpcalc or ffmpeg isn't there: every other episode
					// would decode its audio and then fail the same way.
					// Nothing is recorded; the next pass tries again.
					return fmt.Errorf("%w: %w", errToolMissing, ferr)
				}
				d.logger.WarnContext(ctx, "fingerprint failed",
					"episode_id", ep.item.ID, "path", ep.path, "err", ferr)
				if retryable(ctx, ferr) {
					retry = true
					fpRetry[i] = true
				}
				continue
			}
			fps[i] = fp
			fingerprinted++
		}
	}

	// Evaluate every fingerprinted episode still lacking an intro: the
	// targets, and any unmarked neighbour that now has someone to match.
	var eval []int
	for i := range eps {
		if fps[i] != nil && (full || !eps[i].intro) {
			eval = append(eval, i)
		}
	}
	intros := detectIntrosFor(fps, eval, alignNeighbours)
	hasFP := func(j int) bool { return len(fps[j]) > 0 }
	var intrWritten int
	for _, i := range eval {
		intro := intros[i]
		if intro.lengthFrames < minIntroFrames {
			// A replaced file's old auto intro that the new file doesn't
			// show is dropped, as long as there was something to compare
			// it with: with no fingerprinted neighbour nothing was learnt.
			if eps[i].staleIntro && len(nearest(i, len(fps), 1, hasFP)) > 0 {
				d.dropStaleMarker(ctx, q, eps[i].item.ID, "intro")
			}
			continue
		}
		startMs := framesToMs(intro.startFrame)
		endMs := framesToMs(intro.startFrame + intro.lengthFrames)
		if err := d.upsertAutoMarker(ctx, q, eps[i].item.ID, "intro", startMs, endMs); err != nil {
			d.logger.WarnContext(ctx, "upsert intro marker",
				"episode_id", eps[i].item.ID, "err", err)
			continue
		}
		intrWritten++
	}

	// Credits, then the attempt records: an episode is recorded once its work
	// is done (or failed for a reason that is the file's own).
	var recorded int
	for i := range eps {
		ep := &eps[i]
		if ep.file == nil || ep.path == "" || (!full && !ep.changed) {
			continue
		}
		done := !fpRetry[i]
		if full || !ep.credits {
			if cerr := d.detectCreditsForItem(ctx, ep.item, ep.path, ep.staleCredits); cerr != nil {
				if errors.Is(cerr, exec.ErrNotFound) {
					return fmt.Errorf("%w: %w", errToolMissing, cerr)
				}
				if retryable(ctx, cerr) {
					retry = true
					done = false
				}
			}
		}
		if !done {
			continue
		}
		k := keyOf(ep.file)
		if err := q.UpsertIntroEpisodeAttempt(ctx, gen.UpsertIntroEpisodeAttemptParams{
			EpisodeID: ep.item.ID, FileID: k.id, FileSize: k.size, FileHash: k.hash,
		}); err != nil {
			d.logger.WarnContext(ctx, "record intro detection attempt", "episode_id", ep.item.ID, "err", err)
			retry = true
			continue
		}
		recorded++
	}
	if !retry && fileSet != "" && ctx.Err() == nil {
		if err := q.UpsertIntroSeasonAttempt(ctx, gen.UpsertIntroSeasonAttemptParams{SeasonID: seasonID, FileSet: fileSet}); err != nil {
			d.logger.WarnContext(ctx, "record season detection attempt", "season_id", seasonID, "err", err)
		}
	}
	d.logger.InfoContext(ctx, "season done",
		"season_id", seasonID,
		"episodes", len(episodes),
		"fingerprinted", fingerprinted,
		"intros_written", intrWritten,
		"episodes_recorded", recorded,
		"retry_next_pass", retry)
	return nil
}

// retryable reports whether a tool failure is no fault of the file — the
// binary is missing, or the pass is shutting down — so the episode is tried
// again next pass rather than recorded as attempted.
func retryable(ctx context.Context, err error) bool {
	return ctx.Err() != nil || (err != nil && errors.Is(err, exec.ErrNotFound))
}

func countTrue(ok func(int) bool, n int) int {
	c := 0
	for i := 0; i < n; i++ {
		if ok(i) {
			c++
		}
	}
	return c
}

// DetectLibrary runs intro + credits detection for seasons in a show library
// that still have unmarked episodes and whose episode files changed since the
// last attempt (the automatic pass after a scan). Errors on individual
// seasons are logged and skipped; this is a best-effort background pass, not
// a transactional operation. Besides a failed season listing, the error
// returned is a missing ffmpeg or fpcalc (checked on PATH before any season
// is listed, and on the first exec.ErrNotFound from either), which stops the
// pass with nothing more recorded.
//
// Scoping to seasons-needing-work matters: this fires after every full
// library scan (periodic, or arr-webhook-triggered), and an unconditional
// pass re-fingerprinted every episode in the library each time — days of
// pegged CPU on a 50k-episode library, restarting from zero on the next
// scan. With the filter the backfill is also resumable: marked seasons drop
// out, so an interrupted pass picks up where it left off. Seasons where
// detection found no intro (Season 0, specials, shows without an opening)
// drop out too, until their files change; and within a season that comes
// back only the new or changed episodes are examined.
func (d *Detector) DetectLibrary(ctx context.Context, libraryID uuid.UUID) error {
	return d.detectLibrary(ctx, libraryID, false)
}

// RedetectLibrary is the admin re-run: every season with an unmarked episode,
// whatever earlier passes tried, each through the unconditional DetectSeason.
func (d *Detector) RedetectLibrary(ctx context.Context, libraryID uuid.UUID) error {
	return d.detectLibrary(ctx, libraryID, true)
}

func (d *Detector) detectLibrary(ctx context.Context, libraryID uuid.UUID, force bool) error {
	// Without ffmpeg or fpcalc every episode would decode 10 minutes of
	// audio (or fail to) and then fail: check once, before any season is
	// listed, and stop with one error for the caller to log.
	if d.toolCheck != nil {
		if err := d.toolCheck(); err != nil {
			return fmt.Errorf("%w: %w", errToolMissing, err)
		}
	}
	seasons, err := gen.New(d.pool).ListSeasonsNeedingIntroDetection(ctx, gen.ListSeasonsNeedingIntroDetectionParams{
		LibraryID: libraryID, Force: force,
	})
	if err != nil {
		return fmt.Errorf("list seasons needing detection for library %s: %w", libraryID, err)
	}
	if len(seasons) == 0 {
		d.logger.InfoContext(ctx, "intro detection: nothing to do",
			"library_id", libraryID)
		return nil
	}
	d.logger.InfoContext(ctx, "intro detection starting",
		"library_id", libraryID, "seasons", len(seasons), "force", force)
	for _, s := range seasons {
		if ctx.Err() != nil {
			break
		}
		if err := d.detectSeason(ctx, s.ID, s.FileSet, force); err != nil {
			if errors.Is(err, errToolMissing) {
				// A tool went missing mid-pass: the rest of the seasons
				// would fail the same way.
				return err
			}
			d.logger.WarnContext(ctx, "detect season",
				"season_id", s.ID, "err", err)
		}
	}
	d.logger.InfoContext(ctx, "intro detection finished",
		"library_id", libraryID)
	return nil
}

// DetectCredits locates the credits start for a single episode and upserts
// the marker. Intended for one-off calls (e.g. an admin re-running detection
// after replacing a file). Manual markers are preserved.
func (d *Detector) DetectCredits(ctx context.Context, episodeID uuid.UUID) error {
	item, err := d.mediaSvc.GetItem(ctx, episodeID)
	if err != nil {
		return fmt.Errorf("get episode %s: %w", episodeID, err)
	}
	path, ok := d.firstFilePath(ctx, item.ID)
	if !ok {
		return nil
	}
	_ = d.detectCreditsForItem(ctx, item, path, false)
	return nil
}

// detectCreditsForItem blackdetects the tail of path and writes the credits
// marker. The error is blackdetect's (already logged), for the caller's
// retry decision; nil when it ran, whether or not credits were found.
// dropStale removes an auto credits marker when blackdetect ran and found no
// credits: the marker came from a file the episode no longer has.
func (d *Detector) detectCreditsForItem(ctx context.Context, ep *media.Item, path string, dropStale bool) error {
	if ep.DurationMS == nil || *ep.DurationMS <= 0 {
		return nil
	}
	durationSec := int(*ep.DurationMS / 1000)
	creditStartMs, err := d.blackdetect(ctx, path, durationSec, creditsTailSeconds)
	if err != nil {
		d.logger.WarnContext(ctx, "blackdetect failed",
			"episode_id", ep.ID, "path", path, "err", err)
		return err
	}
	q := gen.New(d.pool)
	// Require the detected black region to be within the last N seconds —
	// otherwise it's a mid-show fade, not the credits roll.
	endMs := *ep.DurationMS
	if creditStartMs <= 0 || creditStartMs >= endMs || endMs-creditStartMs > int64(creditsTailSeconds)*1000 {
		if dropStale {
			d.dropStaleMarker(ctx, q, ep.ID, "credits")
		}
		return nil
	}
	if err := d.upsertAutoMarker(ctx, q, ep.ID, "credits", creditStartMs, endMs); err != nil {
		d.logger.WarnContext(ctx, "upsert credits marker",
			"episode_id", ep.ID, "err", err)
	}
	return nil
}

// dropStaleMarker deletes the episode's auto-detected marker of kind: one
// found in a file the episode no longer has, which detection on the new file
// didn't find again. Manual and chapter markers are left alone (the query
// only deletes source 'auto'). Not on a cancelled pass: that detection
// didn't really finish.
func (d *Detector) dropStaleMarker(ctx context.Context, q *gen.Queries, episodeID uuid.UUID, kind string) {
	if ctx.Err() != nil {
		return
	}
	if err := q.DeleteAutoIntroMarker(ctx, gen.DeleteAutoIntroMarkerParams{MediaItemID: episodeID, Kind: kind}); err != nil {
		d.logger.WarnContext(ctx, "drop stale marker", "episode_id", episodeID, "kind", kind, "err", err)
		return
	}
	d.logger.InfoContext(ctx, "dropped stale auto marker of a replaced file",
		"episode_id", episodeID, "kind", kind)
}

// upsertAutoMarker writes an auto-sourced marker unless a manual marker of
// the same kind already exists for this episode. Chapter-sourced markers
// are also preserved (they came from the container's own chapter track).
func (d *Detector) upsertAutoMarker(ctx context.Context, q *gen.Queries, episodeID uuid.UUID, kind string, startMs, endMs int64) error {
	src, err := q.GetIntroMarkerSource(ctx, gen.GetIntroMarkerSourceParams{
		MediaItemID: episodeID,
		Kind:        kind,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if src == "manual" || src == "chapter" {
		return nil
	}
	_, err = q.UpsertIntroMarker(ctx, gen.UpsertIntroMarkerParams{
		MediaItemID: episodeID,
		Kind:        kind,
		StartMs:     startMs,
		EndMs:       endMs,
		Source:      "auto",
	})
	return err
}

// firstFilePath returns the filesystem path of the first active file
// attached to itemID, or ("", false) if the episode has no file, or if the
// file is missing on disk (stale DB row from a folder rename or manual delete).
func (d *Detector) firstFilePath(ctx context.Context, itemID uuid.UUID) (string, bool) {
	files, err := d.mediaSvc.GetFiles(ctx, itemID)
	if err != nil || len(files) == 0 {
		return "", false
	}
	path := files[0].FilePath
	if _, err := os.Stat(path); err != nil {
		d.logger.WarnContext(ctx, "episode file missing on disk",
			"episode_id", itemID, "path", path)
		return "", false
	}
	return path, true
}
