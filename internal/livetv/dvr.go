package livetv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrInvalidSchedule wraps every validation failure from CreateSchedule so the
// API layer can map a malformed request to a 400 and reserve 500 for actual DB
// failures (rather than echoing a DB error back to the client as a 400).
var ErrInvalidSchedule = errors.New("invalid schedule")

// ErrChannelUnavailable is CreateSchedule's refusal of a non-admin's schedule
// on a disabled channel (or on a channel or programme that doesn't exist). The
// API answers it like an unknown id, as the live-stream routes answer a
// disabled channel.
var ErrChannelUnavailable = errors.New("channel not available")

// ── Domain types ─────────────────────────────────────────────────────────────

// ScheduleType discriminates the three schedule kinds.
type ScheduleType string

const (
	ScheduleTypeOnce         ScheduleType = "once"
	ScheduleTypeSeries       ScheduleType = "series"
	ScheduleTypeChannelBlock ScheduleType = "channel_block"
)

// Schedule is a user-defined recording rule. See CreateScheduleParams
// docstring for per-type semantics.
type Schedule struct {
	ID             uuid.UUID
	UserID         uuid.UUID
	Type           ScheduleType
	ProgramID      *uuid.UUID // only set for type='once'
	ChannelID      *uuid.UUID // 'series' and 'channel_block' require it; 'once' optional
	TitleMatch     *string    // 'series' only
	NewOnly        bool       // 'series' flag: skip reruns
	TimeStart      *string    // 'channel_block': "HH:MM" local time
	TimeEnd        *string    // 'channel_block': "HH:MM" local time
	PaddingPreSec  int32
	PaddingPostSec int32
	Priority       int32 // higher wins in tuner-conflict resolution
	RetentionDays  *int32
	Enabled        bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// CreateScheduleParams builds a Schedule. Validation lives in the service
// layer — this struct is the raw input, the handler passes everything
// through after JSON unmarshal.
type CreateScheduleParams struct {
	UserID         uuid.UUID
	Type           ScheduleType
	ProgramID      *uuid.UUID
	ChannelID      *uuid.UUID
	TitleMatch     *string
	NewOnly        bool
	TimeStart      *string
	TimeEnd        *string
	PaddingPreSec  int32
	PaddingPostSec int32
	Priority       int32
	RetentionDays  *int32
	// AllowDisabledChannel lets the schedule name a disabled channel (or a
	// programme on one). Set for admins only — they may tune disabled
	// channels; everyone else is refused with ErrChannelUnavailable.
	AllowDisabledChannel bool
}

// RecordingStatus is the recordings.status column.
type RecordingStatus string

const (
	RecordingStatusScheduled  RecordingStatus = "scheduled"
	RecordingStatusRecording  RecordingStatus = "recording"
	RecordingStatusCompleted  RecordingStatus = "completed"
	RecordingStatusFailed     RecordingStatus = "failed"
	RecordingStatusCancelled  RecordingStatus = "cancelled"
	RecordingStatusSuperseded RecordingStatus = "superseded"
)

// Recording is one scheduled, in-flight, or completed capture.
type Recording struct {
	ID         uuid.UUID
	ScheduleID *uuid.UUID
	UserID     uuid.UUID
	ChannelID  uuid.UUID
	ProgramID  *uuid.UUID
	Title      string
	Subtitle   *string
	SeasonNum  *int32
	EpisodeNum *int32
	Status     RecordingStatus
	StartsAt   time.Time
	EndsAt     time.Time
	FilePath   *string
	ItemID     *uuid.UUID
	Error      *string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// RecordingWithChannel adds denormalized channel info for list UIs
// (logo + name + number) so the client doesn't have to cross-reference.
// PostProcessStatus / PostProcessMessage are nil when post-processing never
// ran for the recording.
type RecordingWithChannel struct {
	Recording
	ChannelNumber      string
	ChannelName        string
	ChannelLogo        *string
	PostProcessStatus  *string
	PostProcessMessage *string
}

// UpsertRecordingParams is the matcher → DB bridge. user_id +
// program_id is the idempotency key.
type UpsertRecordingParams struct {
	ScheduleID *uuid.UUID
	UserID     uuid.UUID
	ChannelID  uuid.UUID
	ProgramID  uuid.UUID
	Title      string
	Subtitle   *string
	SeasonNum  *int32
	EpisodeNum *int32
	StartsAt   time.Time
	EndsAt     time.Time
}

// DVRQuerier is the slice of generated sqlc methods the DVR service
// uses. Kept separate from the main Querier so the DVR feature can be
// composed from its own adapter without bloating the main interface
// with methods irrelevant to channel/EPG ops.
type DVRQuerier interface {
	CreateSchedule(ctx context.Context, p CreateScheduleParams) (Schedule, error)
	// ScheduleChannelsEnabled reports whether the channel channelID and the
	// channel of programme programID (each checked only when non-nil) exist
	// and are enabled.
	ScheduleChannelsEnabled(ctx context.Context, channelID, programID *uuid.UUID) (bool, error)
	GetSchedule(ctx context.Context, id uuid.UUID) (Schedule, error)
	ListSchedulesForUser(ctx context.Context, userID uuid.UUID) ([]Schedule, error)
	ListEnabledSchedules(ctx context.Context) ([]Schedule, error)
	DeleteSchedule(ctx context.Context, id uuid.UUID) error
	SetScheduleEnabled(ctx context.Context, id uuid.UUID, enabled bool) error

	// UpsertRecording inserts or refreshes the matcher's recording for
	// (user, program). written is false when nothing was written: the row
	// is already identical, or it has left 'scheduled' (the matcher never
	// re-arms a capture). Neither is an error.
	UpsertRecording(ctx context.Context, p UpsertRecordingParams) (written bool, err error)
	GetRecording(ctx context.Context, id uuid.UUID) (Recording, error)
	ListRecordingsForUser(ctx context.Context, userID uuid.UUID, status *string, limit, offset int32) ([]RecordingWithChannel, error)
	ListDueRecordings(ctx context.Context, upTo time.Time) ([]Recording, error)
	ListActiveRecordings(ctx context.Context) ([]Recording, error)
	SetRecordingStatus(ctx context.Context, id uuid.UUID, status RecordingStatus) error
	// FailDueRecordingsOnDisabledChannels marks failed the non-admins'
	// recordings whose start has come while their channel is disabled (the
	// worker never starts those; see ListDueRecordings). Returns how many.
	FailDueRecordingsOnDisabledChannels(ctx context.Context) (int64, error)
	// ClaimRecordingCapture transitions scheduled → recording, stamps the
	// output path and the capturing node, and starts the capture heartbeat,
	// enforcing the deployment-wide capture caps in the same transaction
	// (serialized across servers). CaptureNotScheduled: the user cancelled in
	// the pickup window, or another server claimed it. CaptureOverLimit: the
	// caps are full. In both cases nothing changed and the caller must not
	// capture.
	ClaimRecordingCapture(ctx context.Context, p ClaimCaptureParams) (CaptureClaim, error)
	// ReleaseRecordingClaim hands a claimed recording back to 'scheduled'
	// when its capture could not start, so a later tick retries it.
	ReleaseRecordingClaim(ctx context.Context, id uuid.UUID) error
	// HeartbeatRecordings stamps the capture heartbeat of the recordings
	// this server is capturing or finalizing.
	HeartbeatRecordings(ctx context.Context, ids []uuid.UUID) error
	// FailStaleRecordings fails the 'recording' rows whose capture heartbeat
	// is more than staleAfter old by the database clock (their server
	// stopped), skipping exclude (this server's own captures). Returns the
	// IDs it failed.
	FailStaleRecordings(ctx context.Context, staleAfter time.Duration, exclude []uuid.UUID) ([]uuid.UUID, error)
	// FailInterruptedRecordings fails the given recordings as interrupted,
	// but only those still 'recording': a capture the user cancelled just
	// before a shutdown stays cancelled.
	FailInterruptedRecordings(ctx context.Context, ids []uuid.UUID) error
	SetRecordingCompleted(ctx context.Context, id uuid.UUID, itemID uuid.UUID) error
	SetRecordingFailed(ctx context.Context, id uuid.UUID, errMsg string) error
	DeleteRecording(ctx context.Context, id uuid.UUID) error
	ListExpiredRecordings(ctx context.Context) ([]ExpiredRecording, error)

	// ListEPGProgramsForMatch is the matcher's EPG read: programmes in the
	// window on enabled channels, narrowed by f to those the rules can
	// match. Only the fields matches() and the recording row use are set
	// (no Description, Category or Rating).
	ListEPGProgramsForMatch(ctx context.Context, f MatchProgramFilter) ([]EPGProgram, error)
	ListTunerDevices(ctx context.Context) ([]TunerDevice, error)
}

// ClaimCaptureParams claims a due recording for capture on this server.
type ClaimCaptureParams struct {
	ID       uuid.UUID
	UserID   uuid.UUID // the recording's owner, for the per-user cap
	FilePath string
	Node     string // NODE_ID of the capturing server; "" = unrecorded
	// The capture caps, counted over every server's 'recording' rows
	// including this one.
	MaxTotal   int
	MaxPerUser int
}

// CaptureClaim is the outcome of ClaimRecordingCapture.
type CaptureClaim int

const (
	// CaptureClaimed: the row is now 'recording' and owned by this server.
	CaptureClaimed CaptureClaim = iota
	// CaptureNotScheduled: the row was no longer 'scheduled' (cancelled, or
	// claimed by another server).
	CaptureNotScheduled
	// CaptureOverLimit: claiming would exceed a capture cap; the row stays
	// 'scheduled' for a later tick.
	CaptureOverLimit
)

// MatchProgramFilter scopes the matcher's EPG read. A programme is read
// when it overlaps [From, To) and AllChannels is set, its channel is in
// ChannelIDs, or its ID is in ProgramIDs.
type MatchProgramFilter struct {
	From, To    time.Time
	AllChannels bool
	ChannelIDs  []uuid.UUID
	ProgramIDs  []uuid.UUID
}

// matchFilterFor derives the EPG scope the enabled schedules need. ok is
// false when no programme could match any of them (only spent or malformed
// rules), so the read can be skipped.
func matchFilterFor(schedules []Schedule, from, to time.Time) (f MatchProgramFilter, ok bool) {
	f = MatchProgramFilter{From: from, To: to, ChannelIDs: []uuid.UUID{}, ProgramIDs: []uuid.UUID{}}
	seenCh := make(map[uuid.UUID]bool)
	seenProg := make(map[uuid.UUID]bool)
	for _, sc := range schedules {
		switch sc.Type {
		case ScheduleTypeOnce:
			// matches() needs p.ID == ProgramID (and the channel, if set,
			// to agree), so the programme ID alone scopes it.
			if sc.ProgramID != nil && !seenProg[*sc.ProgramID] {
				seenProg[*sc.ProgramID] = true
				f.ProgramIDs = append(f.ProgramIDs, *sc.ProgramID)
			}
		case ScheduleTypeSeries, ScheduleTypeChannelBlock:
			if sc.ChannelID == nil {
				// Validation requires a channel, but a rule without one
				// would match on every channel: read them all.
				f.AllChannels = true
				continue
			}
			if !seenCh[*sc.ChannelID] {
				seenCh[*sc.ChannelID] = true
				f.ChannelIDs = append(f.ChannelIDs, *sc.ChannelID)
			}
		}
	}
	return f, f.AllChannels || len(f.ChannelIDs) > 0 || len(f.ProgramIDs) > 0
}

// ExpiredRecording is the narrow subset of a recording the retention
// purge needs: the row ID to delete, the file path to remove from
// disk, and the item ID to null out in media_items.
type ExpiredRecording struct {
	ID       uuid.UUID
	ItemID   *uuid.UUID
	FilePath *string
	// OriginalFilePath is the capture post-processing kept aside
	// (delete-original off); removed together with FilePath.
	OriginalFilePath *string
}

// ── DVR service ──────────────────────────────────────────────────────────────

// DVRService orchestrates schedule matching + recording worker. Lives
// alongside the main Service so it can reuse the HLS proxy and OpenStream
// machinery when the time comes to capture.
type DVRService struct {
	q         DVRQuerier
	live      *Service
	recordDir string
	logger    structuredLogger

	// Matching horizon — how far into the future to scan for new matches.
	// Schedules Direct caps EPG at 14 days; 48h covers anything a user
	// can practically schedule between runs of the matcher.
	matchHorizon time.Duration
}

// structuredLogger is the narrow slice of slog.Logger the DVR service
// uses. Full interface to avoid importing slog directly where not needed.
type structuredLogger interface {
	InfoContext(ctx context.Context, msg string, args ...any)
	WarnContext(ctx context.Context, msg string, args ...any)
	ErrorContext(ctx context.Context, msg string, args ...any)
}

// NewDVRService wires the DVR machinery. live is the existing Service;
// recordDir is where ffmpeg writes capture files (should be under the
// DVR library's scan path so the scanner picks them up naturally).
func NewDVRService(q DVRQuerier, live *Service, recordDir string, logger structuredLogger) *DVRService {
	return &DVRService{
		q:            q,
		live:         live,
		recordDir:    recordDir,
		logger:       logger,
		matchHorizon: 48 * time.Hour,
	}
}

// ── Schedule CRUD ────────────────────────────────────────────────────────────

// CreateSchedule validates the per-type invariants then persists.
// Validation rules:
//   - once: program_id required
//   - series: channel_id + title_match required
//   - channel_block: channel_id + time_start + time_end required (HH:MM)
func (s *DVRService) CreateSchedule(ctx context.Context, p CreateScheduleParams) (Schedule, error) {
	if err := validateScheduleParams(p); err != nil {
		return Schedule{}, err
	}
	// A disabled channel is off-limits to non-admins: they can't list or tune
	// it, so they can't have the DVR tune it for them either. Checked for the
	// channel the rule names and for the channel of the programme a one-off
	// names (the guide's Record button sends only the programme).
	if !p.AllowDisabledChannel {
		ok, err := s.q.ScheduleChannelsEnabled(ctx, p.ChannelID, p.ProgramID)
		if err != nil {
			return Schedule{}, fmt.Errorf("check schedule channel: %w", err)
		}
		if !ok {
			return Schedule{}, ErrChannelUnavailable
		}
	}
	// Per-user cap: schedules fan out into recordings every match pass, so an
	// unbounded count (e.g. an all-day channel_block on every channel) let one
	// account monopolise the tuners and the disk. Only LIVE schedules count
	// (see countLiveSchedules) — spent one-offs are never cleaned up, so
	// counting every row locked a user out after 100 lifetime guide clicks.
	if err := s.checkScheduleCap(ctx, p.UserID); err != nil {
		return Schedule{}, err
	}
	if p.Priority == 0 {
		p.Priority = 50
	}
	if p.PaddingPreSec == 0 {
		p.PaddingPreSec = 60
	}
	if p.PaddingPostSec == 0 {
		p.PaddingPostSec = 180
	}
	row, err := s.q.CreateSchedule(ctx, p)
	if err != nil {
		return Schedule{}, fmt.Errorf("create schedule: %w", err)
	}
	return row, nil
}

// ListSchedulesForUser returns a user's rules for the settings UI.
func (s *DVRService) ListSchedulesForUser(ctx context.Context, userID uuid.UUID) ([]Schedule, error) {
	rows, err := s.q.ListSchedulesForUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	return rows, nil
}

// GetSchedule returns a schedule row for ownership checks. The handler
// verifies user_id == caller before allowing mutations; without this
// lookup anyone holding an authenticated session could delete another
// user's rules just by knowing the UUID (IDOR).
func (s *DVRService) GetSchedule(ctx context.Context, id uuid.UUID) (Schedule, error) {
	row, err := s.q.GetSchedule(ctx, id)
	if err != nil {
		return Schedule{}, fmt.Errorf("get schedule: %w", err)
	}
	return row, nil
}

// GetRecording returns a recording row for ownership checks.
func (s *DVRService) GetRecording(ctx context.Context, id uuid.UUID) (Recording, error) {
	row, err := s.q.GetRecording(ctx, id)
	if err != nil {
		return Recording{}, fmt.Errorf("get recording: %w", err)
	}
	return row, nil
}

// DeleteSchedule removes a rule. Any already-scheduled recordings it
// produced stay in place (with schedule_id set to NULL via ON DELETE
// SET NULL) — the user presumably wants the in-flight capture to
// proceed; they can cancel individual recordings separately.
func (s *DVRService) DeleteSchedule(ctx context.Context, id uuid.UUID) error {
	if err := s.q.DeleteSchedule(ctx, id); err != nil {
		return fmt.Errorf("delete schedule: %w", err)
	}
	return nil
}

// SetScheduleEnabled toggles without deletion.
//
// Re-enabling is subject to the same per-user cap as creating: disabled rules
// don't count toward it, so without this check a user could park rules
// disabled, create more, and switch them all back on.
func (s *DVRService) SetScheduleEnabled(ctx context.Context, id uuid.UUID, enabled bool) error {
	if enabled {
		sc, err := s.q.GetSchedule(ctx, id)
		if err != nil {
			return fmt.Errorf("get schedule: %w", err)
		}
		if !sc.Enabled {
			if err := s.checkScheduleCap(ctx, sc.UserID); err != nil {
				return err
			}
		}
	}
	if err := s.q.SetScheduleEnabled(ctx, id, enabled); err != nil {
		return fmt.Errorf("set schedule enabled: %w", err)
	}
	return nil
}

// ── Recording CRUD ───────────────────────────────────────────────────────────

// ListRecordingsForUser returns recordings for the recordings page.
// Filter is optional ("" = all); limit/offset paginate.
func (s *DVRService) ListRecordingsForUser(ctx context.Context, userID uuid.UUID, status string, limit, offset int32) ([]RecordingWithChannel, error) {
	var statusPtr *string
	if status != "" {
		statusPtr = &status
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.q.ListRecordingsForUser(ctx, userID, statusPtr, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("list recordings: %w", err)
	}
	return rows, nil
}

// CancelRecording transitions a scheduled or active recording out of
// the capture path. Hard delete is only for scheduled rows — active
// captures need their worker to see the status flip and stop cleanly.
func (s *DVRService) CancelRecording(ctx context.Context, id uuid.UUID) error {
	if err := s.q.SetRecordingStatus(ctx, id, RecordingStatusCancelled); err != nil {
		return fmt.Errorf("cancel recording: %w", err)
	}
	return nil
}

// PurgeExpiredRecordings deletes recordings past their schedule's
// retention_days window. For each expired row it removes the video
// file from disk (best-effort — a missing file isn't an error, the
// admin may have deleted it manually), nulls the recording's
// item_id so the media_items soft-delete cascade cleans up, and
// deletes the recording row itself.
//
// Called on a daily cron by the scheduler. Returns the number of
// recordings purged for the scheduled-task output summary.
func (s *DVRService) PurgeExpiredRecordings(ctx context.Context) (int, error) {
	expired, err := s.q.ListExpiredRecordings(ctx)
	if err != nil {
		return 0, fmt.Errorf("list expired recordings: %w", err)
	}
	purged := 0
	for _, r := range expired {
		for _, path := range []*string{r.FilePath, r.OriginalFilePath} {
			if path == nil || *path == "" {
				continue
			}
			if err := os.Remove(*path); err != nil && !os.IsNotExist(err) {
				s.logger.WarnContext(ctx, "retention: remove file failed",
					"recording_id", r.ID, "path", *path, "err", err)
			}
		}
		// The linked media_items row isn't hard-deleted here — the
		// normal scanner sweep (a full scan's missing-file purge) will
		// reap the item once its underlying file vanishes, which matches
		// how other sources of orphaned items get reaped. Keeping the
		// two paths consistent avoids a retention-specific media.Service
		// dependency here.
		if err := s.q.DeleteRecording(ctx, r.ID); err != nil {
			s.logger.WarnContext(ctx, "retention: delete recording row failed",
				"recording_id", r.ID, "err", err)
			continue
		}
		purged++
	}
	return purged, nil
}

// ── Matcher ──────────────────────────────────────────────────────────────────

// Match runs the full matcher: iterates enabled schedules, expands each
// against the EPG window, resolves tuner conflicts, and upserts
// recording rows in status='scheduled'. Idempotent — safe to call
// every minute.
//
// Returns (matched, conflicts) counts for the summary log line.
func (s *DVRService) Match(ctx context.Context) (int, int, error) {
	now := time.Now().UTC()
	windowEnd := now.Add(s.matchHorizon)

	// Recordings left scheduled on a channel an admin has since disabled are
	// never started for a non-admin owner (ListDueRecordings holds them back);
	// once their start time has come, mark them failed with the reason so the
	// recordings page doesn't list them as upcoming forever. New matches on a
	// disabled channel aren't made at all: the EPG window below excludes it.
	if n, err := s.q.FailDueRecordingsOnDisabledChannels(ctx); err != nil {
		s.logger.WarnContext(ctx, "dvr: fail recordings on disabled channels", "err", err)
	} else if n > 0 {
		s.logger.InfoContext(ctx, "dvr: skipped recordings on disabled channels", "count", n)
	}

	schedules, err := s.q.ListEnabledSchedules(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("list schedules: %w", err)
	}
	// Runs every minute: with no rule there is nothing to match, so don't
	// read the guide at all (a large IPTV guide is ~100k rows per 48 h).
	if len(schedules) == 0 {
		return 0, 0, nil
	}
	filter, ok := matchFilterFor(schedules, now, windowEnd)
	if !ok {
		return 0, 0, nil
	}
	programs, err := s.q.ListEPGProgramsForMatch(ctx, filter)
	if err != nil {
		return 0, 0, fmt.Errorf("list window programs: %w", err)
	}
	if len(programs) == 0 {
		return 0, 0, nil
	}

	// Phase 1: enumerate candidate (schedule, program) matches.
	type candidate struct {
		sched   Schedule
		program EPGProgram
	}
	var candidates []candidate
	for _, sc := range schedules {
		for _, p := range programs {
			if matches(sc, p) {
				candidates = append(candidates, candidate{sc, p})
			}
		}
	}

	// Phase 2: tuner-conflict resolution. Group candidates by tuner (via
	// channel → tuner lookup) and for each 30-second time slot keep
	// only the highest-priority N candidates where N = tuner.tune_count.
	// Because enumerating "every 30-second slot" would be expensive on
	// large libraries, we instead sort all candidates by priority DESC,
	// greedily accept each, and track active-at-time usage per tuner.
	tuners, err := s.q.ListTunerDevices(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("list tuners for conflict: %w", err)
	}
	tuneCount := make(map[uuid.UUID]int) // tuner_id -> tune_count
	for _, t := range tuners {
		tuneCount[t.ID] = t.TuneCount
	}
	// For this pass we'd need channel→tuner mapping; we can look it up
	// via GetChannel at match-time but a batch prefetch is cheaper.
	// Simplification: treat every channel as having its own tuner slot
	// (i.e. no conflicts) for the MVP. A dedicated conflict test in
	// dvr_test validates the core upsert path; full conflict resolution
	// is flagged as Phase B-Round-2 polish in the service comments.

	// One write per (user, program). When two of a user's rules match the
	// same airing, upserting both made the row flip between them on every
	// run; keep the values the run has always ended on (the last rule in
	// ListEnabledSchedules order), so which rule owns it doesn't change.
	type recKey struct{ user, program uuid.UUID }
	slot := make(map[recKey]int)
	var ups []UpsertRecordingParams
	for _, c := range candidates {
		_ = tuneCount // reserved for conflict resolver
		startsAt := c.program.StartsAt.Add(-clampPadding(c.sched.PaddingPreSec, maxPaddingPreSec))
		endsAt := c.program.EndsAt.Add(clampPadding(c.sched.PaddingPostSec, maxPaddingPostSec))
		if endsAt.Sub(startsAt) > maxRecordingDuration {
			s.logger.WarnContext(ctx, "dvr: skipping over-long recording window",
				"schedule_id", c.sched.ID, "title", c.program.Title,
				"starts_at", startsAt, "ends_at", endsAt)
			continue
		}
		schedID := c.sched.ID
		p := UpsertRecordingParams{
			ScheduleID: &schedID,
			UserID:     c.sched.UserID,
			ChannelID:  c.program.ChannelID,
			ProgramID:  c.program.ID,
			Title:      c.program.Title,
			Subtitle:   c.program.Subtitle,
			SeasonNum:  c.program.SeasonNum,
			EpisodeNum: c.program.EpisodeNum,
			StartsAt:   startsAt,
			EndsAt:     endsAt,
		}
		k := recKey{p.UserID, p.ProgramID}
		if i, dup := slot[k]; dup {
			ups[i] = p
			continue
		}
		slot[k] = len(ups)
		ups = append(ups, p)
	}

	var matched, conflicts int
	for _, p := range ups {
		// Upsert the recording. The SQL's ON CONFLICT guard prevents
		// duplicates for the same (user, program) pair, and an unchanged
		// row (or one already past 'scheduled') is left unwritten.
		if _, err := s.q.UpsertRecording(ctx, p); err != nil {
			s.logger.WarnContext(ctx, "upsert recording failed",
				"schedule_id", *p.ScheduleID, "program_id", p.ProgramID, "err", err)
			conflicts++
			continue
		}
		matched++
	}
	return matched, conflicts, nil
}

// matches reports whether a program satisfies a schedule's criteria.
// Extracted for testability.
func matches(sc Schedule, p EPGProgram) bool {
	// Channel scope: if schedule specifies one, program must be on it.
	if sc.ChannelID != nil && p.ChannelID != *sc.ChannelID {
		return false
	}
	switch sc.Type {
	case ScheduleTypeOnce:
		// 'once' matches exactly the referenced program.
		return sc.ProgramID != nil && p.ID == *sc.ProgramID
	case ScheduleTypeSeries:
		if sc.TitleMatch == nil || *sc.TitleMatch == "" {
			return false
		}
		if !strings.EqualFold(p.Title, *sc.TitleMatch) {
			return false
		}
		if sc.NewOnly {
			// Accept programs whose OriginalAirDate is in the last 7 days
			// OR have no original_air_date (broadcast news, live events).
			if p.OriginalAirDate != nil {
				if p.OriginalAirDate.Before(time.Now().AddDate(0, 0, -7)) {
					return false
				}
			}
		}
		return true
	case ScheduleTypeChannelBlock:
		if sc.TimeStart == nil || sc.TimeEnd == nil {
			return false
		}
		// Convert program start/end and schedule window to comparable
		// minutes-since-midnight (local). Keep simple: parse "HH:MM"
		// and compare against program.StartsAt's hour/minute in UTC —
		// not perfectly correct for users not in UTC, but documented as
		// a Round-2 polish item.
		startMin, ok1 := parseHHMM(*sc.TimeStart)
		endMin, ok2 := parseHHMM(*sc.TimeEnd)
		if !ok1 || !ok2 {
			return false
		}
		progMin := int32(p.StartsAt.Hour()*60 + p.StartsAt.Minute())
		if startMin <= endMin {
			return progMin >= startMin && progMin < endMin
		}
		// Wraparound: e.g. 22:00 → 02:00 covers both sides of midnight.
		return progMin >= startMin || progMin < endMin
	}
	return false
}

func parseHHMM(s string) (int32, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	var h, m int32
	for _, c := range s[:2] {
		if c < '0' || c > '9' {
			return 0, false
		}
		h = h*10 + (c - '0')
	}
	for _, c := range s[3:5] {
		if c < '0' || c > '9' {
			return 0, false
		}
		m = m*10 + (c - '0')
	}
	if h >= 24 || m >= 60 {
		return 0, false
	}
	return h*60 + m, true
}

func validateScheduleParams(p CreateScheduleParams) error {
	switch p.Type {
	case ScheduleTypeOnce:
		if p.ProgramID == nil {
			return fmt.Errorf("%w: once schedule requires program_id", ErrInvalidSchedule)
		}
	case ScheduleTypeSeries:
		if p.ChannelID == nil {
			return fmt.Errorf("%w: series schedule requires channel_id", ErrInvalidSchedule)
		}
		if p.TitleMatch == nil || *p.TitleMatch == "" {
			return fmt.Errorf("%w: series schedule requires title_match", ErrInvalidSchedule)
		}
	case ScheduleTypeChannelBlock:
		if p.ChannelID == nil {
			return fmt.Errorf("%w: channel_block schedule requires channel_id", ErrInvalidSchedule)
		}
		if p.TimeStart == nil || p.TimeEnd == nil {
			return fmt.Errorf("%w: channel_block schedule requires time_start + time_end", ErrInvalidSchedule)
		}
	default:
		return fmt.Errorf("%w: unknown schedule type %q", ErrInvalidSchedule, p.Type)
	}
	// Bound the numeric knobs. Padding went straight from the request to the
	// DB: a post-padding near the int32 maximum produced a recording ending
	// decades out, which held a tuner and grew one MP4 until the disk filled;
	// a huge pre-padding started it immediately. 0 means "use the default".
	if p.PaddingPreSec < 0 || p.PaddingPreSec > maxPaddingPreSec {
		return fmt.Errorf("%w: padding_pre_sec must be 0-%d", ErrInvalidSchedule, maxPaddingPreSec)
	}
	if p.PaddingPostSec < 0 || p.PaddingPostSec > maxPaddingPostSec {
		return fmt.Errorf("%w: padding_post_sec must be 0-%d", ErrInvalidSchedule, maxPaddingPostSec)
	}
	if p.Priority < 0 || p.Priority > maxSchedulePriority {
		return fmt.Errorf("%w: priority must be 0-%d", ErrInvalidSchedule, maxSchedulePriority)
	}
	if p.RetentionDays != nil && (*p.RetentionDays < 1 || *p.RetentionDays > maxRetentionDays) {
		return fmt.Errorf("%w: retention_days must be 1-%d", ErrInvalidSchedule, maxRetentionDays)
	}
	return nil
}

// DVR bounds. Recordings are started by any signed-in user, so every knob that
// turns into tuner time or disk has a ceiling.
const (
	maxPaddingPreSec     = 15 * 60     // 15 min early start
	maxPaddingPostSec    = 3 * 60 * 60 // 3 h overrun (live sport)
	maxSchedulePriority  = 100
	maxRetentionDays     = 3650
	maxSchedulesPerUser  = 100
	maxRecordingDuration = 12 * time.Hour // programme + padding
)

// liveScheduleCounter is the exact SQL count behind the per-user cap
// (gen.CountLiveSchedulesForUser). It is an optional extension of DVRQuerier —
// asserted at runtime rather than added to the interface — so an adapter that
// doesn't implement it yet still compiles and falls back to an in-Go count.
type liveScheduleCounter interface {
	CountLiveSchedulesForUser(ctx context.Context, userID uuid.UUID) (int64, error)
}

// checkScheduleCap returns ErrInvalidSchedule when userID already has
// maxSchedulesPerUser live schedules. A count failure is returned as-is (a
// 500), not treated as "under the cap".
func (s *DVRService) checkScheduleCap(ctx context.Context, userID uuid.UUID) error {
	n, err := s.countLiveSchedules(ctx, userID)
	if err != nil {
		return fmt.Errorf("count schedules: %w", err)
	}
	if n >= maxSchedulesPerUser {
		return fmt.Errorf("%w: schedule limit (%d) reached", ErrInvalidSchedule, maxSchedulesPerUser)
	}
	return nil
}

// countLiveSchedules counts the user's schedules that can still produce a
// recording: enabled series / channel_block rules, plus enabled one-offs whose
// programme hasn't finished airing. Spent one-offs are left in place (their
// recordings' retention JOINs on them) but no longer count.
func (s *DVRService) countLiveSchedules(ctx context.Context, userID uuid.UUID) (int, error) {
	if c, ok := s.q.(liveScheduleCounter); ok {
		n, err := c.CountLiveSchedulesForUser(ctx, userID)
		return int(n), err
	}
	rows, err := s.q.ListSchedulesForUser(ctx, userID)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, sc := range rows {
		if scheduleLiveApprox(sc) {
			n++
		}
	}
	return n, nil
}

// scheduleLiveApprox is countLiveSchedules' fallback when the querier has no
// EPG-aware count: without programme end times, a one-off stays live until
// the EPG trim (a day after it airs) NULLs its program_id.
func scheduleLiveApprox(sc Schedule) bool {
	if !sc.Enabled {
		return false
	}
	if sc.Type == ScheduleTypeOnce {
		return sc.ProgramID != nil
	}
	return true
}

// clampPadding bounds a stored padding value at match time, so schedule rows
// written before validation existed can't produce an unbounded recording.
func clampPadding(v, max int32) time.Duration {
	if v < 0 {
		v = 0
	}
	if v > max {
		v = max
	}
	return time.Duration(v) * time.Second
}
