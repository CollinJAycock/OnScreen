package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/scheduler"
)

// systemTask is one row to guarantee exists in scheduled_tasks at boot.
// Kept minimal — task_type is the match key (uniqueness enforced by the
// EnsureSystemTask query's WHERE NOT EXISTS clause, not a DB constraint).
type systemTask struct {
	name     string
	taskType string
	cronExpr string
	enabled  bool
}

// requiredSystemTasks lists the scheduler rows the server itself depends
// on. A missing row here isn't a user choice — the corresponding feature
// silently fails (DVR never matches schedules → never records; EPG goes
// stale → matcher has nothing to match against). Keep this list narrow:
// genuinely operator-discretion tasks (e.g. backup) stay out entirely —
// migration 00059 seeds a daily backup on FRESH installs only, once, so an
// admin who deletes it on an existing server never sees it come back. The
// one exception is OCR, seeded **disabled** below: a heavy sweep that must
// never run unprompted, but operators previously had to know it existed and
// hand-create it. A disabled, pre-configured (off-peak weekly) row makes it
// one-click discoverable in the Tasks UI without surprising anyone.
var requiredSystemTasks = []systemTask{
	{
		name:     "DVR matcher",
		taskType: "dvr_match",
		// Every minute: a user scheduling a one-off recording expects
		// it to land before the show starts, not up to 15 minutes late.
		cronExpr: "* * * * *",
		enabled:  true,
	},
	{
		name:     "EPG refresh",
		taskType: "epg_refresh",
		// Every 15 min: upstream XMLTV / Schedules Direct sources
		// publish hourly at best, so tighter polling just burns HTTP.
		cronExpr: "*/15 * * * *",
		enabled:  true,
	},
	{
		name:     "DVR retention purge",
		taskType: "dvr_retention",
		// Daily at 3:17am local — off-peak hours, slight prime-number
		// offset to avoid synchronizing with other hourly jobs if the
		// operator schedules custom backups later. Each run is a DB
		// read plus a file-system walk; runtime is negligible even for
		// hundreds of retained recordings.
		cronExpr: "17 3 * * *",
		enabled:  true,
	},
	{
		name:     "Refresh missing artwork",
		taskType: "refresh_missing_art",
		// Every 2 hours: covers the "scanned before the API key was
		// configured" case, transient TMDB outages, and any other
		// path that leaves a top-level item with no poster. The
		// enrich loop is scoped (only items with poster_path IS
		// NULL, each retried at most once a day, longest-waiting
		// first), so its cost is proportional to the actual gap. Each
		// run also verifies that claimed artwork still exists on
		// disk — one stat per stored poster/fanart path across the
		// library's movies + shows, cheap enough at this cadence —
		// and clears confirmed-dangling references so they re-enter
		// the missing-art pool instead of 404ing on every client.
		// What is left of a run's limit goes to titles that share a
		// picture, until each has its own (scanner.GiveOwnPictures).
		cronExpr: "23 */2 * * *",
		enabled:  true,
	},
	{
		name:     "Look up albums and artists",
		taskType: "music_metadata",
		// At :11 and :41: TheAudioDB may be asked 30 times a minute, so a scan
		// leaves most of a large music library to this. Each run asks for up
		// to 25 minutes about the albums and artists that lack a picture or
		// description, the ones without a picture first, and each of them at
		// most once a month (scanner.LookUpMusic). With none left it is one
		// query.
		cronExpr: "11,41 * * * *",
		enabled:  true,
	},
	{
		name:     "Refresh analytics (watch_plays)",
		taskType: "refresh_watch_plays",
		// Every 10 min: rebuilds the watch_plays materialized view that the
		// analytics dashboard reads. The refresh recomputes a lead() window
		// over all stop/scrobble history, so it's deliberately off-request and
		// not too frequent; analytics tolerates a few minutes' lag (the
		// endpoint also memoizes its response for 5 min on top of this).
		// A run with no stop/scrobble change since the last rebuild is a
		// single index-only probe and skips the refresh (see
		// scheduler.NewRefreshWatchPlaysHandler), so an idle server pays
		// almost nothing for this cadence.
		cronExpr: "*/10 * * * *",
		enabled:  true,
	},
	{
		name:     "Request download status (Radarr/Sonarr)",
		taskType: "arr_request_sync",
		// Every 5 min: refreshes the live download state of in-flight media
		// requests (queued / downloading / stalled / failed) from their
		// Radarr/Sonarr instances and sends the one-time "download failed"
		// notices. One queue fetch per enabled instance plus a bounded
		// number of per-title lookups, so cheap at this cadence; the arr
		// webhook triggers targeted syncs in between. With no requests in
		// flight a run makes no outbound calls at all.
		cronExpr: "*/5 * * * *",
		enabled:  true,
	},
	{
		name:     "Refresh smart collections",
		taskType: "smart_collections",
		// Hourly: re-resolves every smart (rule-based) manual collection
		// against the library so new and re-matched movies and shows join or
		// leave it. One indexed query per smart collection; with none it does
		// nothing. Saving a collection's rules refreshes it immediately too.
		cronExpr: "41 * * * *",
		enabled:  true,
	},
	{
		name:     "Import NFO collections",
		taskType: "nfo_collections",
		// Daily 3:17am: re-reads the movie.nfo files of libraries whose
		// nfo_collections setting is on and adds their movies to the <set>
		// (and, if chosen, <tag>) collections. New movies are added as
		// they're enriched; this catches NFO files edited since. With no
		// library opted in it reads nothing.
		cronExpr: "17 3 * * *",
		enabled:  true,
	},
	{
		name:     "Refresh podcast feeds",
		taskType: "podcast_refresh",
		// Hourly at :07: re-reads every subscribed podcast feed (a
		// conditional GET, so an unchanged feed answers 304), downloads new
		// episodes where auto-download is on, and applies each feed's
		// keep-latest retention. With no subscriptions it does nothing.
		cronExpr: "7 * * * *",
		enabled:  true,
	},
	{
		name:     "Send digest emails",
		taskType: "digest_send",
		// Hourly at :19: sends the weekly / monthly digest to each opted-in
		// user once their period's send day and hour (Settings > Email, server
		// time) have come. A user gets each period at most once, empty digests
		// are skipped, and sends are paced. While the digest is off server-wide
		// (the default) or SMTP isn't configured it does nothing.
		cronExpr: "19 * * * *",
		enabled:  true,
	},
	{
		name:     "Refresh IMDb, Rotten Tomatoes and Metacritic scores",
		taskType: "external_ratings",
		// Hourly at :41: looks up movies' and shows' scores on OMDb, the
		// ones still missing first, then recent titles weekly and older
		// ones every 90 days, using what's left of the key's daily limit
		// (Settings, 1000 by default) over the last 24 hours. Hourly so the
		// budget is spent as it frees up; most runs find nothing to do.
		// Without an OMDb key in Settings it does nothing.
		cronExpr: "41 * * * *",
		enabled:  true,
	},
	{
		name:     "OCR image subtitles",
		taskType: "ocr_subtitles",
		// Weekly, Sunday 4:00am local — a full-library OCR sweep of image-based
		// (PGS/VOBSUB/DVB) subtitle streams is CPU-heavy and can run for hours,
		// so it's off-peak and infrequent. SkipExisting defaults true, so after
		// the first pass each run only processes newly imported image subs.
		// Seeded DISABLED: appears in the Tasks UI ready to enable, never runs
		// on its own.
		cronExpr: "0 4 * * 0",
		enabled:  false,
	},
	{
		name:     "Video integrity probe",
		taskType: "integrity_probe",
		// Nightly at 3:41am local (prime-offset like the other off-peak
		// jobs). Spot-decodes ~15 frames per file at three offsets to catch
		// damaged/fake releases before playback does; ~2-10 s of CPU+I/O
		// per file, so each run drains a bounded batch (default 250) of
		// still-unchecked files and continues the next night. Seeded
		// DISABLED per the OCR precedent: a heavy opt-in sweep that must be
		// one click discoverable in the Tasks UI but never run unprompted.
		cronExpr: "41 3 * * *",
		enabled:  false,
	},
	{
		name:     "Music loudness analysis",
		taskType: "loudness_analysis",
		// Nightly at 4:13am local (prime-offset, clear of the integrity
		// probe at 3:41). Measures EBU R128 loudness of music files with no
		// ReplayGain tags — a full decode per file, a few seconds each — and
		// writes ReplayGain 2.0 track and album gain, so normalisation works
		// for them too. Each run measures a bounded batch (default 500
		// files, failed attempts included, within a 120-minute budget;
		// ffmpeg runs niced) and continues the next night. A file that
		// times out is set aside for a week instead of heading every
		// run. Seeded DISABLED per the integrity-probe precedent: a heavy
		// opt-in sweep, one click to enable in the Tasks UI.
		cronExpr: "13 4 * * *",
		enabled:  false,
	},
	{
		name:     "Photo face detection",
		taskType: "face_detection",
		// Nightly at 1:53am local (prime-offset, clear of the 2-4am block).
		// Finds faces in photos not yet looked at — a downscaled decode and
		// a cascade pass per photo, newest first, up to 500 photos within a
		// 30-minute budget — so people can be named. Seeded DISABLED: face
		// data is personal, so collecting it is the operator's decision.
		cronExpr: "53 1 * * *",
		enabled:  false,
	},
	{
		name:     "Seek-bar thumbnail backfill",
		taskType: "trickplay_backfill",
		// Nightly at 2:29am local (prime-offset, and clear of the 3am
		// block of other off-peak jobs). Generates trickplay sprites for
		// items in trickplay-enabled libraries that never had them —
		// oldest first, within a 45-minute budget, one ffmpeg job at a
		// time, and paused while any transcode is active. Seeded ENABLED:
		// unlike the OCR/integrity sweeps this is the feature working as
		// designed (seek previews for the existing catalogue), each
		// library has its own off switch, and the budget bounds the cost.
		cronExpr: "29 2 * * *",
		enabled:  true,
	},
	{
		name:     "Chapter thumbnails backfill",
		taskType: "chapter_thumbnails",
		// Nightly at 2:47am local, after the sprite backfill. Adds chapter
		// thumbnails to items whose seek-bar sprites were generated before
		// chapter thumbnails existed (new and regenerated sprites get them in
		// the same run) — one seek-and-decode per chapter, oldest items
		// first, within a 30-minute budget. Seeded DISABLED: an opt-in sweep
		// of the back catalogue, never run unprompted.
		cronExpr: "47 2 * * *",
		enabled:  false,
	},
	{
		name:     "Converted download cache cleanup",
		taskType: "download_cache_cleanup",
		// Hourly at :13. Evicts converted downloads past their expiry, then
		// the least recently used ones while the cache is over
		// DOWNLOAD_CACHE_MAX_GB, and removes orphaned files. Seeded ENABLED:
		// without it the cache only ever grows. With no downloads it reads
		// two empty lists and a directory.
		cronExpr: "13 * * * *",
		enabled:  true,
	},
	{
		name:     "Franchise collections",
		taskType: "franchise_collections",
		// Nightly at 4:53am local (prime-offset, clear of the other
		// off-peak jobs). Looks up the TMDB collection of movies matched
		// before franchise tracking existed — a bounded batch per run
		// (default 200 movie-details lookups, most served from the TMDB
		// disk cache, plus at most 100 collection fetches) — refreshes
		// stale collection snapshots, and reconciles franchise
		// collections whose members were added or deleted. Seeded
		// ENABLED: it is the feature converging on an existing library,
		// and the per-run budgets bound the TMDB traffic.
		cronExpr: "53 4 * * *",
		enabled:  true,
	},
	{
		name:     "Download missing subtitles",
		taskType: "subtitle_auto_download",
		// Every 6 hours at :47. For movies and episodes (newest first) with
		// no subtitle in a wanted language, searches OpenSubtitles and
		// downloads the best match — at most 40 searches a run, a miss
		// retried after 1, 7 and 30 days, and a day's pause once the
		// provider's daily download quota runs out. Seeded ENABLED because
		// it does nothing at all until an admin turns automatic downloads
		// on (Settings ▸ Subtitles, off by default) and OpenSubtitles is
		// set up; every 6 hours spreads the small free-tier quota over the
		// day instead of spending it in one burst.
		cronExpr: "47 */6 * * *",
		enabled:  true,
	},
	{
		name:     "Purge expired sessions, notifications and run history",
		taskType: "retention_purge",
		// Hourly at :37. Deletes refresh sessions past their expiry,
		// password-reset links that are spent or expired, notifications over
		// 30 days old, and task-run history beyond each task's newest 50 runs
		// or 30 days, whichever keeps more (the scheduler alone writes about
		// 2,000 rows a day). Seeded ENABLED: without it these tables only
		// grow. Each step is one indexed DELETE; most runs delete little.
		cronExpr: "37 * * * *",
		enabled:  true,
	},
}

// seedSystemTasks inserts any missing required task rows. Idempotent —
// repeated calls are a no-op because EnsureSystemTask only writes when
// no row of that task_type already exists. Safe to run on every boot.
//
// Errors are logged but not returned: a transient DB hiccup here
// shouldn't prevent the server from starting. The next reboot will
// retry, and the admin's Tasks UI exposes manual recreation.
func seedSystemTasks(ctx context.Context, q *gen.Queries, logger *slog.Logger) {
	// Local time, NOT UTC: the running scheduler (nextRunFor) and the task API
	// both compute next_run_at from local time.Now(), so a cron like "0 4 * * *"
	// means 4 AM local. Seeding with .UTC() would make the very first fire land
	// at a different wall-clock than every subsequent one on a non-UTC host.
	now := time.Now()
	for _, t := range requiredSystemTasks {
		next, err := scheduler.NextRun(t.cronExpr, now)
		if err != nil {
			logger.ErrorContext(ctx, "seed system task: cron parse",
				"task_type", t.taskType, "cron_expr", t.cronExpr, "err", err)
			continue
		}
		err = q.EnsureSystemTask(ctx, gen.EnsureSystemTaskParams{
			Name:      t.name,
			TaskType:  t.taskType,
			CronExpr:  t.cronExpr,
			Enabled:   t.enabled,
			NextRunAt: pgtype.Timestamptz{Time: next, Valid: true},
		})
		if err != nil {
			logger.WarnContext(ctx, "seed system task: ensure",
				"task_type", t.taskType, "err", err)
			continue
		}
	}
}
