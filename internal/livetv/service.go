package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/livetv/schedulesdirect"
)

// ErrNotFound is returned by Service lookup methods when no matching row
// exists. Handlers map this to HTTP 404.
var ErrNotFound = errors.New("livetv: not found")

// TunerDevice mirrors a `tuner_devices` row at the domain level. Drivers
// are looked up by ID through the DriverManager — the row itself just
// carries the persisted config + descriptive fields.
type TunerDevice struct {
	ID         uuid.UUID
	Type       TunerType
	Name       string
	Config     json.RawMessage
	TuneCount  int
	Enabled    bool
	LastSeenAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Channel mirrors a `channels` row. Joined-in tuner metadata appears on
// ChannelWithTuner since the channel table doesn't carry it.
type Channel struct {
	ID           uuid.UUID
	TunerID      uuid.UUID
	Number       string
	Callsign     *string
	Name         string
	LogoURL      *string
	Enabled      bool
	SortOrder    int32
	EPGChannelID *string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// EPGSource mirrors a `epg_sources` row. Config is opaque JSON whose
// shape depends on Type: XMLTV uses {"url": "..."}; Schedules Direct
// uses {"username":"...","password_hash":"...","lineup":"..."}.
type EPGSource struct {
	ID                 uuid.UUID
	Type               EPGSourceType
	Name               string
	Config             json.RawMessage
	RefreshIntervalMin int32
	Enabled            bool
	LastPullAt         *time.Time
	LastError          *string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// EPGSourceType identifies an EPG backend.
type EPGSourceType string

const (
	EPGSourceTypeXMLTVURL        EPGSourceType = "xmltv_url"
	EPGSourceTypeXMLTVFile       EPGSourceType = "xmltv_file"
	EPGSourceTypeSchedulesDirect EPGSourceType = "schedules_direct"
)

// XMLTVSourceConfig is the per-source config blob for XMLTV sources.
// Source is a URL ("https://provider/grid.xml") or local file path.
type XMLTVSourceConfig struct {
	Source string `json:"source"`
}

// SchedulesDirectConfig is the per-source config blob for the SD JSON
// service. Username + password authenticate against schedulesdirect.org;
// LineupIDs scopes the schedule pull to the specific lineups the user
// has subscribed (per-zip OTA, cable provider, satellite, etc.).
//
// Password is stored encrypted at rest by the EPG-source CRUD layer
// using the same AES-256-GCM secret box that wraps webhook + plugin
// credentials — see internal/secrets.
type SchedulesDirectConfig struct {
	Username string `json:"username"`
	// PasswordSHA1 is the lowercase hex sha1(password) per the SD
	// auth contract — not the raw password. Storing the hash here
	// instead of the raw password means a DB dump leaks only the
	// already-hashed credential, which SD requires for every login
	// request anyway.
	PasswordSHA1 string `json:"password_sha1"`
	// LineupIDs the SD account is subscribed to. Empty means "pull
	// every subscribed lineup the API tells us about" — useful for
	// new users who haven't picked yet, but each pull will be slow.
	LineupIDs []string `json:"lineup_ids"`
}

// CreateEPGSourceParams is the input to Querier.CreateEPGSource.
type CreateEPGSourceParams struct {
	Type               EPGSourceType
	Name               string
	Config             json.RawMessage
	RefreshIntervalMin int32
}

// UpsertEPGProgramParams is one programme for Querier.UpsertEPGPrograms. Times
// are normalized to UTC by the ingester before reaching this struct.
type UpsertEPGProgramParams struct {
	ChannelID       uuid.UUID
	SourceProgramID string
	Title           string
	Subtitle        *string
	Description     *string
	Category        []string
	Rating          *string
	SeasonNum       *int32
	EpisodeNum      *int32
	OriginalAirDate *time.Time
	StartsAt        time.Time
	EndsAt          time.Time
	RawData         []byte
}

// RefreshResult is the outcome of one EPG source refresh — surfaced in
// the API response so the settings UI can show "ingested 8,432 programs,
// auto-mapped 7 channels."
type RefreshResult struct {
	ProgramsIngested    int
	ChannelsAutoMatched int
	UnmappedChannels    int
	Skipped             int // programs with bad timestamps
}

// ChannelWithTuner is what the channels-list endpoint returns — the
// channel row plus the parent tuner's name/type so the UI can group or
// label streams by source.
type ChannelWithTuner struct {
	Channel
	TunerName string
	TunerType TunerType
}

// EPGProgram is one row in the guide-grid response. Matches the columns
// surfaced by ListEPGProgramsInWindow — enough to render a clickable
// time-slot tile (title, subtitle, episode tag, time) without a follow-up
// per-program fetch.
type EPGProgram struct {
	ID              uuid.UUID
	ChannelID       uuid.UUID
	Title           string
	Subtitle        *string
	Description     *string
	Category        []string
	Rating          *string
	SeasonNum       *int32
	EpisodeNum      *int32
	OriginalAirDate *time.Time
	StartsAt        time.Time
	EndsAt          time.Time
}

// NowNextEntry is one upcoming program in the channels-page now/next
// display — at most two rows per channel (current + next). Channels
// with no EPG data don't appear here; the client merges by channel_id
// against the channels list and renders "no guide data" for missing IDs.
type NowNextEntry struct {
	ChannelID  uuid.UUID
	ProgramID  uuid.UUID
	Title      string
	Subtitle   *string
	StartsAt   time.Time
	EndsAt     time.Time
	SeasonNum  *int32
	EpisodeNum *int32
}

// Querier is the slice of generated sqlc methods the service uses. Kept
// narrow so a mock can stand in for it in tests without dragging the rest
// of the gen package along.
type Querier interface {
	CreateTunerDevice(ctx context.Context, p CreateTunerDeviceParams) (TunerDevice, error)
	GetTunerDevice(ctx context.Context, id uuid.UUID) (TunerDevice, error)
	ListTunerDevices(ctx context.Context) ([]TunerDevice, error)
	UpdateTunerDevice(ctx context.Context, p UpdateTunerDeviceParams) (TunerDevice, error)
	SetTunerEnabled(ctx context.Context, id uuid.UUID, enabled bool) error
	TouchTunerLastSeen(ctx context.Context, id uuid.UUID) error
	DeleteTunerDevice(ctx context.Context, id uuid.UUID) error

	UpsertChannel(ctx context.Context, p UpsertChannelParams) (Channel, error)
	GetChannel(ctx context.Context, id uuid.UUID) (Channel, error)
	ListChannels(ctx context.Context, enabled *bool) ([]ChannelWithTuner, error)
	ListChannelsByTuner(ctx context.Context, tunerID uuid.UUID) ([]Channel, error)
	SetChannelEnabled(ctx context.Context, id uuid.UUID, enabled bool) error
	SetChannelSortOrder(ctx context.Context, id uuid.UUID, sortOrder int32) error
	GetNowAndNextForChannels(ctx context.Context) ([]NowNextEntry, error)
	ListEPGProgramsInWindow(ctx context.Context, from, to time.Time) ([]EPGProgram, error)

	// EPG sources + ingestion.
	ListEPGSources(ctx context.Context) ([]EPGSource, error)
	GetEPGSource(ctx context.Context, id uuid.UUID) (EPGSource, error)
	CreateEPGSource(ctx context.Context, p CreateEPGSourceParams) (EPGSource, error)
	DeleteEPGSource(ctx context.Context, id uuid.UUID) error
	SetEPGSourceEnabled(ctx context.Context, id uuid.UUID, enabled bool) error
	RecordEPGPull(ctx context.Context, id uuid.UUID, lastError *string) error
	ListUnmappedChannels(ctx context.Context) ([]Channel, error)
	SetChannelEPGID(ctx context.Context, id uuid.UUID, epgChannelID *string) error
	GetChannelByEPGID(ctx context.Context, epgChannelID string) (Channel, error)
	// UpsertEPGPrograms writes one refresh's programmes in a single
	// transaction (batched; unchanged programmes aren't rewritten) and
	// returns how many went through. With onRowErr nil the first failing
	// row rolls the whole write back and is returned as the error;
	// otherwise failing rows are passed to onRowErr and skipped.
	UpsertEPGPrograms(ctx context.Context, ps []UpsertEPGProgramParams, onRowErr func(UpsertEPGProgramParams, error)) (int, error)
	TrimOldEPGPrograms(ctx context.Context) error
	ListAllKnownEPGChannelIDs(ctx context.Context) ([]string, error)
}

// CreateTunerDeviceParams is the input to Querier.CreateTunerDevice.
type CreateTunerDeviceParams struct {
	Type      TunerType
	Name      string
	Config    json.RawMessage
	TuneCount int
}

// UpdateTunerDeviceParams is the input to Querier.UpdateTunerDevice.
type UpdateTunerDeviceParams struct {
	ID        uuid.UUID
	Name      string
	Config    json.RawMessage
	TuneCount int
}

// UpsertChannelParams is the input to Querier.UpsertChannel.
type UpsertChannelParams struct {
	TunerID  uuid.UUID
	Number   string
	Callsign *string
	Name     string
	LogoURL  *string
}

// SchedulesDirectClient is the slice of schedulesdirect.Client the EPG
// refresh path uses — kept narrow so tests can fake it without touching
// the network.
type SchedulesDirectClient interface {
	ListLineups(ctx context.Context) ([]schedulesdirect.Lineup, error)
	GetLineup(ctx context.Context, lineupID string) (*schedulesdirect.LineupMap, error)
	FetchSchedules(ctx context.Context, req []schedulesdirect.ScheduleRequest) ([]schedulesdirect.StationSchedule, error)
	FetchPrograms(ctx context.Context, ids []string) ([]schedulesdirect.Program, error)
}

// SchedulesDirectClientFn is a factory the Service calls per refresh
// to build an SD client with the source's stored credentials.
// Replaceable in tests via SetSchedulesDirectClientFn.
type SchedulesDirectClientFn func(username, passwordSHA1 string) SchedulesDirectClient

// Service ties together the Querier (persistence), the Registry (per-row
// Driver factories), and an in-memory cache of live Drivers. A Driver
// instance is constructed once per tuner_devices row and reused so that
// tuner state (e.g. cached tune count from /discover.json) doesn't get
// thrown away on every API call.
type Service struct {
	q          Querier
	registry   *Registry
	logger     *slog.Logger
	sdClientFn SchedulesDirectClientFn

	mu      sync.RWMutex
	drivers map[uuid.UUID]Driver

	// nowNext caches NowAndNext's result (the same for every viewer) until
	// nowNextUntil; see NowAndNext. nowNextMu guards these fields and is
	// held only to read or write them, never across the query: concurrent
	// misses share one query through nowNextFlight instead. nowNextEpoch
	// counts invalidations; it is part of the flight key, and a query
	// stores its result only if no invalidation came while it ran.
	nowNextMu     sync.Mutex
	nowNext       []NowNextEntry
	nowNextUntil  time.Time
	nowNextEpoch  uint64
	nowNextFlight singleflight.Group
}

// nowNextTTL is the longest one now/next result is reused. The channels
// page, every channel switch in the web player and the TV clients ask for
// it; the result isn't per user, so one global copy serves them all.
const nowNextTTL = 60 * time.Second

// nowNextQueryTimeout bounds the shared now/next query, which runs detached
// from the request that started it (so that request ending can't fail the
// others waiting on it).
const nowNextQueryTimeout = 30 * time.Second

// invalidateNowNext drops the cached now/next result after a change to the
// channels, tuners or guide data it was built from (on this instance;
// another instance's change shows within nowNextTTL).
func (s *Service) invalidateNowNext() {
	s.nowNextMu.Lock()
	s.nowNext, s.nowNextUntil = nil, time.Time{}
	s.nowNextEpoch++
	s.nowNextMu.Unlock()
}

// cachedNowNext returns the cached now/next result if it is still good,
// and the current epoch.
func (s *Service) cachedNowNext() ([]NowNextEntry, uint64, bool) {
	s.nowNextMu.Lock()
	defer s.nowNextMu.Unlock()
	if time.Now().Before(s.nowNextUntil) {
		return s.nowNext, s.nowNextEpoch, true
	}
	return nil, s.nowNextEpoch, false
}

// NewService wires the dependencies. Drivers are built lazily on first
// access so a flaky tuner doesn't block startup.
func NewService(q Querier, registry *Registry, logger *slog.Logger) *Service {
	return &Service{
		q:        q,
		registry: registry,
		logger:   logger,
		drivers:  make(map[uuid.UUID]Driver),
		sdClientFn: func(u, p string) SchedulesDirectClient {
			return schedulesdirect.New(u, p)
		},
	}
}

// SetSchedulesDirectClientFn replaces the default SD client factory —
// used by tests to inject a fake.
func (s *Service) SetSchedulesDirectClientFn(fn SchedulesDirectClientFn) {
	s.sdClientFn = fn
}

// ── Tuner CRUD ────────────────────────────────────────────────────────────────

// CreateTuner persists a tuner row, builds the Driver, and runs an initial
// Discover so the channels table is populated before the user even hits
// the channels page. Discover failure doesn't roll back the row — the
// device might just be temporarily down; the settings UI surfaces the
// error and the user can retry.
func (s *Service) CreateTuner(ctx context.Context, p CreateTunerDeviceParams) (TunerDevice, error) {
	row, err := s.q.CreateTunerDevice(ctx, p)
	if err != nil {
		return TunerDevice{}, fmt.Errorf("create tuner: %w", err)
	}
	if _, err := s.discoverAndPersist(ctx, row); err != nil {
		s.logger.WarnContext(ctx, "initial tuner discover failed",
			"tuner_id", row.ID, "err", err)
	}
	return row, nil
}

// GetTuner returns a row by ID.
func (s *Service) GetTuner(ctx context.Context, id uuid.UUID) (TunerDevice, error) {
	row, err := s.q.GetTunerDevice(ctx, id)
	if err != nil {
		return TunerDevice{}, fmt.Errorf("get tuner: %w", err)
	}
	return row, nil
}

// ListTuners returns all tuner rows for the settings UI.
func (s *Service) ListTuners(ctx context.Context) ([]TunerDevice, error) {
	rows, err := s.q.ListTunerDevices(ctx)
	if err != nil {
		return nil, fmt.Errorf("list tuners: %w", err)
	}
	return rows, nil
}

// UpdateTuner persists changes and invalidates the cached Driver so the
// next access rebuilds with the new config. Discover is not auto-rerun on
// update — operator can click "Rescan channels" in the settings UI.
func (s *Service) UpdateTuner(ctx context.Context, p UpdateTunerDeviceParams) (TunerDevice, error) {
	row, err := s.q.UpdateTunerDevice(ctx, p)
	if err != nil {
		return TunerDevice{}, fmt.Errorf("update tuner: %w", err)
	}
	s.invalidateDriver(p.ID)
	return row, nil
}

// SetTunerEnabled toggles the device on/off. Disabled tuners stay in the
// table but are excluded from channel listings and HLS proxy lookups.
func (s *Service) SetTunerEnabled(ctx context.Context, id uuid.UUID, enabled bool) error {
	if err := s.q.SetTunerEnabled(ctx, id, enabled); err != nil {
		return fmt.Errorf("set tuner enabled: %w", err)
	}
	s.invalidateNowNext()
	if !enabled {
		s.invalidateDriver(id)
	}
	return nil
}

// DeleteTuner cascades through channels and EPG programs at the DB level.
// In-memory driver cache is invalidated on the way out.
func (s *Service) DeleteTuner(ctx context.Context, id uuid.UUID) error {
	if err := s.q.DeleteTunerDevice(ctx, id); err != nil {
		return fmt.Errorf("delete tuner: %w", err)
	}
	s.invalidateNowNext()
	s.invalidateDriver(id)
	return nil
}

// DiscoverHDHomeRuns runs an SSDP-style UDP broadcast to find
// HDHomeRun devices on the local subnet, then enriches each result with
// `/discover.json` metadata (TunerCount, FriendlyName). Used by the
// settings UI's "Find devices" button so users don't have to type IPs.
func (s *Service) DiscoverHDHomeRuns(ctx context.Context) ([]DiscoveredDevice, error) {
	devices, err := DiscoverHDHomeRuns(ctx, 3*time.Second)
	if err != nil {
		return nil, fmt.Errorf("discover hdhomeruns: %w", err)
	}
	// Enrich each device: fetch /discover.json for tune_count + friendly
	// name. Failures are non-fatal — we still return the device with the
	// fields we got from the UDP response.
	for i := range devices {
		d := NewHDHomeRunDriver("", HDHomeRunConfig{HostURL: devices[i].BaseURL})
		enrichCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if _, err := d.Discover(enrichCtx); err == nil {
			devices[i].TunerCount = d.TuneCount()
		} else {
			s.logger.WarnContext(ctx, "hdhr enrich failed",
				"base_url", devices[i].BaseURL, "err", err)
		}
		cancel()
	}
	return devices, nil
}

// RescanTuner re-runs Discover for an existing tuner and upserts the
// channel list. Returns the count of channels currently visible after the
// scan. Used by the settings UI's "Rescan channels" button.
func (s *Service) RescanTuner(ctx context.Context, id uuid.UUID) (int, error) {
	row, err := s.q.GetTunerDevice(ctx, id)
	if err != nil {
		return 0, fmt.Errorf("get tuner: %w", err)
	}
	return s.discoverAndPersist(ctx, row)
}

// ── Channels ─────────────────────────────────────────────────────────────────

// ListChannels returns channels across all enabled tuners, optionally
// filtered to enabled-only. Each row carries the parent tuner's name +
// type so the UI can render badges without a second query.
func (s *Service) ListChannels(ctx context.Context, enabledOnly bool) ([]ChannelWithTuner, error) {
	var enabledFilter *bool
	if enabledOnly {
		t := true
		enabledFilter = &t
	}
	rows, err := s.q.ListChannels(ctx, enabledFilter)
	if err != nil {
		return nil, fmt.Errorf("list channels: %w", err)
	}
	return rows, nil
}

// GetChannel returns one channel row.
func (s *Service) GetChannel(ctx context.Context, id uuid.UUID) (Channel, error) {
	c, err := s.q.GetChannel(ctx, id)
	if err != nil {
		return Channel{}, fmt.Errorf("get channel: %w", err)
	}
	return c, nil
}

// SetChannelEnabled toggles a channel. Disabled channels stay in the
// table — operators sometimes want to hide IPTV junk from the guide
// without losing the discovered metadata.
func (s *Service) SetChannelEnabled(ctx context.Context, id uuid.UUID, enabled bool) error {
	if err := s.q.SetChannelEnabled(ctx, id, enabled); err != nil {
		return fmt.Errorf("set channel enabled: %w", err)
	}
	s.invalidateNowNext()
	return nil
}

// ReorderChannels applies a new ordering. `orderedIDs` is the list of
// channel UUIDs in the desired top-to-bottom order; each index becomes
// the channel's sort_order. IDs not in the list are untouched (caller
// should pass the whole visible set).
//
// This is a simple N-row update rather than a drag-and-drop "move X
// above Y" operation — easier for the client to drive and avoids the
// classic fractional-position edge cases.
func (s *Service) ReorderChannels(ctx context.Context, orderedIDs []uuid.UUID) error {
	for i, id := range orderedIDs {
		if err := s.q.SetChannelSortOrder(ctx, id, int32(i)); err != nil {
			return fmt.Errorf("set sort order for %s: %w", id, err)
		}
	}
	return nil
}

// NowAndNext returns current + next program per enabled channel, suitable
// for direct rendering in the channels page. Programs may be nil when EPG
// data hasn't been ingested yet.
//
// The result is shared and cached: for nowNextTTL, but never past the
// earliest end time among its programs, because that is when the current
// program of some channel changes. So the page doesn't show a finished
// program as "now". Callers must not modify the returned slice.
//
// Concurrent misses share one query. A caller stops waiting when its own
// context ends; the query carries on (up to nowNextQueryTimeout) for the
// others, so a stalled database doesn't queue every Live TV page behind it.
func (s *Service) NowAndNext(ctx context.Context) ([]NowNextEntry, error) {
	cached, epoch, ok := s.cachedNowNext()
	if ok {
		return cached, nil
	}
	ch := s.nowNextFlight.DoChan(strconv.FormatUint(epoch, 10), func() (any, error) {
		// A caller that missed just before the previous flight stored its
		// result lands here: serve that result rather than query again.
		if rows, _, ok := s.cachedNowNext(); ok {
			return rows, nil
		}
		qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nowNextQueryTimeout)
		defer cancel()
		now := time.Now()
		rows, err := s.q.GetNowAndNextForChannels(qctx)
		if err != nil {
			return nil, err
		}
		until := now.Add(nowNextTTL)
		for _, r := range rows {
			if r.EndsAt.Before(until) {
				until = r.EndsAt
			}
		}
		s.nowNextMu.Lock()
		if s.nowNextEpoch == epoch {
			s.nowNext, s.nowNextUntil = rows, until
		}
		s.nowNextMu.Unlock()
		return rows, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, fmt.Errorf("now and next: %w", res.Err)
		}
		rows, _ := res.Val.([]NowNextEntry)
		return rows, nil
	}
}

// Guide returns every program across visible channels overlapping the
// window [from, to]. Caller is responsible for sensible window sizing
// (the UI currently uses 4-hour windows snapped to the half-hour). An
// empty result just means no EPG data has been ingested for that range
// — handlers should render an empty grid rather than 404.
func (s *Service) Guide(ctx context.Context, from, to time.Time) ([]EPGProgram, error) {
	if !to.After(from) {
		return nil, fmt.Errorf("guide: window must have to > from")
	}
	rows, err := s.q.ListEPGProgramsInWindow(ctx, from, to)
	if err != nil {
		return nil, fmt.Errorf("guide window: %w", err)
	}
	return rows, nil
}

// ── Streaming ────────────────────────────────────────────────────────────────

// OpenChannelStream resolves the channel's tuner, builds (or reuses) the
// Driver, and opens an upstream MPEG-TS stream. Caller is responsible for
// closing the returned Stream — that's what releases the tune slot.
//
// Returns ErrNotFound if the channel doesn't exist or its tuner is
// disabled. ErrAllTunersBusy bubbles up unchanged from the Driver.
func (s *Service) OpenChannelStream(ctx context.Context, channelID uuid.UUID) (Stream, error) {
	ch, err := s.q.GetChannel(ctx, channelID)
	if err != nil {
		s.logger.WarnContext(ctx, "open channel stream: channel lookup failed",
			"channel_id", channelID, "err", err)
		return nil, ErrNotFound
	}
	tuner, err := s.q.GetTunerDevice(ctx, ch.TunerID)
	if err != nil {
		s.logger.WarnContext(ctx, "open channel stream: tuner lookup failed",
			"channel_id", channelID, "tuner_id", ch.TunerID, "err", err)
		return nil, ErrNotFound
	}
	if !tuner.Enabled {
		s.logger.WarnContext(ctx, "open channel stream: tuner disabled",
			"channel_id", channelID, "tuner_id", tuner.ID)
		return nil, ErrNotFound
	}
	driver, err := s.driverFor(tuner)
	if err != nil {
		s.logger.ErrorContext(ctx, "open channel stream: driver build failed",
			"tuner_id", tuner.ID, "tuner_type", tuner.Type, "err", err)
		return nil, fmt.Errorf("driver for tuner %s: %w", tuner.ID, err)
	}
	stream, err := driver.OpenStream(ctx, ch.Number)
	if err != nil {
		// Any driver's transport error may name a credential-bearing
		// stream URL; every caller (the HLS proxy's log, the DVR worker)
		// gets it cut to scheme://host.
		err = RedactURLError(err)
		s.logger.WarnContext(ctx, "open channel stream: driver OpenStream failed",
			"channel_id", channelID, "channel_number", ch.Number,
			"tuner_id", tuner.ID, "err", err)
	}
	return stream, err
}

// AuthorizeRTMPKey reports whether streamKey matches the configured key of an
// enabled RTMP broadcast device. It is wired into the embedded RTMP server as
// the publish authorizer, so only known broadcasters can push. A publish is
// rare (one per "go live"), so the per-call ListTunerDevices scan is fine;
// keys are compared in constant time.
func (s *Service) AuthorizeRTMPKey(streamKey string) bool {
	if streamKey == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := s.q.ListTunerDevices(ctx)
	if err != nil {
		s.logger.WarnContext(ctx, "rtmp authorize: list tuners failed", "err", err)
		return false
	}
	for _, t := range rows {
		if t.Type != TunerTypeRTMP || !t.Enabled {
			continue
		}
		var cfg RTMPConfig
		if err := json.Unmarshal(t.Config, &cfg); err != nil {
			continue
		}
		if cfg.StreamKey != "" && constantTimeKeyEqual(cfg.StreamKey, streamKey) {
			return true
		}
	}
	return false
}

// ── EPG sources ──────────────────────────────────────────────────────────────

// ListEPGSources returns all configured EPG sources.
func (s *Service) ListEPGSources(ctx context.Context) ([]EPGSource, error) {
	rows, err := s.q.ListEPGSources(ctx)
	if err != nil {
		return nil, fmt.Errorf("list epg sources: %w", err)
	}
	return rows, nil
}

// CreateEPGSource persists a new source. Refresh is not auto-triggered —
// the caller (settings UI) typically follows up with a Refresh call so
// the user gets immediate feedback that auth + URL are valid.
func (s *Service) CreateEPGSource(ctx context.Context, p CreateEPGSourceParams) (EPGSource, error) {
	if p.RefreshIntervalMin <= 0 {
		p.RefreshIntervalMin = 360 // 6h default; matches schema default
	}
	row, err := s.q.CreateEPGSource(ctx, p)
	if err != nil {
		return EPGSource{}, fmt.Errorf("create epg source: %w", err)
	}
	return row, nil
}

// DeleteEPGSource removes a source. Does not delete already-ingested
// programs — they expire naturally via TrimOldEPGPrograms.
func (s *Service) DeleteEPGSource(ctx context.Context, id uuid.UUID) error {
	if err := s.q.DeleteEPGSource(ctx, id); err != nil {
		return fmt.Errorf("delete epg source: %w", err)
	}
	s.invalidateNowNext()
	return nil
}

// SetEPGSourceEnabled toggles a source. Disabled sources are skipped
// by the background refresh loop (when implemented in Phase B Round 2).
func (s *Service) SetEPGSourceEnabled(ctx context.Context, id uuid.UUID, enabled bool) error {
	if err := s.q.SetEPGSourceEnabled(ctx, id, enabled); err != nil {
		return fmt.Errorf("set epg source enabled: %w", err)
	}
	return nil
}

// RefreshEPGSource pulls the source's grid, parses it, auto-matches
// any unmapped channels, and upserts programs.
//
// Auto-match strategy: for each unmapped enabled channel, try matching
// the source's <channel> entries against (in order):
//  1. lcn → channel.number (most reliable, e.g. "5.1" matches HDHomeRun
//     guide numbers exactly)
//  2. display-name → channel.callsign (case-insensitive substring)
//  3. display-name → channel.name (case-insensitive substring)
//
// Programs whose `channel` attribute doesn't resolve to a known channel
// are silently dropped — there's no point recording EPG for channels
// the user hasn't tuned.
//
// last_pull_at + last_error are recorded on every call regardless of
// outcome so the settings UI can show "last pulled 12s ago, 8 errors".
func (s *Service) RefreshEPGSource(ctx context.Context, id uuid.UUID) (RefreshResult, error) {
	src, err := s.q.GetEPGSource(ctx, id)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("get epg source: %w", err)
	}

	// New or replaced programs: the cached now/next is out of date however
	// the pull ends (a failed pull may have upserted some of them).
	defer s.invalidateNowNext()

	var result RefreshResult
	switch src.Type {
	case EPGSourceTypeXMLTVURL, EPGSourceTypeXMLTVFile:
		result, err = s.refreshXMLTV(ctx, src)
	case EPGSourceTypeSchedulesDirect:
		result, err = s.refreshSchedulesDirect(ctx, src)
	default:
		err = fmt.Errorf("epg refresh: unsupported source type %q", src.Type)
	}
	// Always record the pull, success or failure, so the UI can surface
	// the error inline. Wrap the original error for the caller.
	var lastErr *string
	if err != nil {
		msg := err.Error()
		lastErr = &msg
	}
	if recErr := s.q.RecordEPGPull(ctx, src.ID, lastErr); recErr != nil {
		s.logger.WarnContext(ctx, "record epg pull",
			"source_id", src.ID, "err", recErr)
	}
	if err != nil {
		return result, err
	}
	// Best-effort cleanup of expired programs after a successful pull —
	// keeps the table from growing unboundedly across many sources.
	if trimErr := s.q.TrimOldEPGPrograms(ctx); trimErr != nil {
		s.logger.WarnContext(ctx, "trim old epg programs", "err", trimErr)
	}
	return result, nil
}

// refreshXMLTV is the XMLTV-specific path. Schedules Direct will get its
// own refresh* method when added — RefreshEPGSource picks based on type.
func (s *Service) refreshXMLTV(ctx context.Context, src EPGSource) (RefreshResult, error) {
	if src.Type != EPGSourceTypeXMLTVURL && src.Type != EPGSourceTypeXMLTVFile {
		return RefreshResult{}, fmt.Errorf("xmltv refresh: unsupported source type %q", src.Type)
	}
	var cfg XMLTVSourceConfig
	if err := json.Unmarshal(src.Config, &cfg); err != nil {
		return RefreshResult{}, fmt.Errorf("xmltv config parse: %w", err)
	}
	if cfg.Source == "" {
		return RefreshResult{}, fmt.Errorf("xmltv source: empty source URL/path")
	}

	body, err := FetchXMLTV(ctx, cfg.Source)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("fetch: %w", err)
	}
	defer body.Close()

	xmltvChannels, programs, skipped, err := ParseXMLTV(body)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("parse: %w", err)
	}

	matched, err := s.autoMatchChannels(ctx, xmltvChannels)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("auto-match: %w", err)
	}

	// Resolve EPG channel IDs to OnScreen channel UUIDs in a single pass —
	// then upsert. A program whose channel has no mapping (still NULL after
	// auto-match) is silently dropped.
	idCache := make(map[string]uuid.UUID, len(programs))
	rows := make([]UpsertEPGProgramParams, 0, len(programs))
	for _, p := range programs {
		uid, ok := idCache[p.ChannelID]
		if !ok {
			ch, err := s.q.GetChannelByEPGID(ctx, p.ChannelID)
			if err != nil {
				idCache[p.ChannelID] = uuid.Nil
				continue
			}
			uid = ch.ID
			idCache[p.ChannelID] = uid
		}
		if uid == uuid.Nil {
			continue
		}
		var subPtr, descPtr, ratingPtr *string
		if p.Subtitle != "" {
			s := p.Subtitle
			subPtr = &s
		}
		if p.Description != "" {
			s := p.Description
			descPtr = &s
		}
		if p.Rating != "" {
			s := p.Rating
			ratingPtr = &s
		}
		rows = append(rows, UpsertEPGProgramParams{
			ChannelID:       uid,
			SourceProgramID: p.SourceProgramID(),
			Title:           p.Title,
			Subtitle:        subPtr,
			Description:     descPtr,
			Category:        p.Category,
			Rating:          ratingPtr,
			SeasonNum:       p.SeasonNum,
			EpisodeNum:      p.EpisodeNum,
			OriginalAirDate: p.OriginalAirDate,
			StartsAt:        p.StartsAt,
			EndsAt:          p.EndsAt,
		})
	}
	// One transaction for the whole grid; a failing programme fails the
	// refresh (as before) and leaves the previous grid in place.
	ingested, err := s.q.UpsertEPGPrograms(ctx, rows, nil)
	if err != nil {
		return RefreshResult{}, err
	}

	// Count channels that remain unmapped after auto-match — surfaced in
	// the UI so users know how many they need to map manually.
	unmapped, err := s.q.ListUnmappedChannels(ctx)
	unmappedCount := 0
	if err == nil {
		unmappedCount = len(unmapped)
	}

	return RefreshResult{
		ProgramsIngested:    ingested,
		ChannelsAutoMatched: matched,
		UnmappedChannels:    unmappedCount,
		Skipped:             skipped,
	}, nil
}

// refreshSchedulesDirect pulls schedules + program metadata from the
// SD JSON service for every lineup the source's config names. SD is
// a paid service ($35/yr) — operators bring their own credentials.
//
// Flow:
//  1. Authenticate (SD client caches the token for 23 h).
//  2. For each lineup, fetch the channel/station map so we can join
//     SD station IDs to OnScreen channel.epg_channel_id values.
//  3. Pull next 7 days of airings for the matched stations in
//     batches of ≤500 stations per call (SD's documented cap).
//  4. Pull program metadata in batches of ≤5000 IDs.
//  5. Upsert each airing as one EPGProgram.
//
// Channel auto-match: SD lineups already include a station-channel
// map, so we use SD's own callsign + channel-number to populate
// epg_channel_id without the heuristics XMLTV needs. SD station IDs
// are stable (never recycled), so a callsign collision across
// lineups can't break a previously-set mapping.
func (s *Service) refreshSchedulesDirect(ctx context.Context, src EPGSource) (RefreshResult, error) {
	var cfg SchedulesDirectConfig
	if err := json.Unmarshal(src.Config, &cfg); err != nil {
		return RefreshResult{}, fmt.Errorf("schedules_direct config parse: %w", err)
	}
	if cfg.Username == "" || cfg.PasswordSHA1 == "" {
		return RefreshResult{}, fmt.Errorf("schedules_direct: empty credentials")
	}
	if len(cfg.LineupIDs) == 0 {
		return RefreshResult{}, fmt.Errorf("schedules_direct: no lineup_ids configured")
	}

	client := s.sdClientFn(cfg.Username, cfg.PasswordSHA1)

	// 1. Build station→channel map across all configured lineups.
	// stationCallsigns lets us auto-match channels by callsign (SD
	// stations carry a stable callsign + name + channel number).
	type sdChannel struct {
		callsign string
		name     string
		number   string
	}
	stations := map[string]sdChannel{}
	for _, lineupID := range cfg.LineupIDs {
		lm, err := client.GetLineup(ctx, lineupID)
		if err != nil {
			return RefreshResult{}, fmt.Errorf("get lineup %s: %w", lineupID, err)
		}
		// Build station-id → channel metadata. The map[] portion of the
		// SD response gives us the lineup-specific channel number; the
		// stations[] portion gives the callsign + display name.
		channels := make(map[string]string, len(lm.Map))
		for _, m := range lm.Map {
			channels[m.StationID] = m.Channel
		}
		for _, st := range lm.Stations {
			stations[st.StationID] = sdChannel{
				callsign: st.Callsign,
				name:     st.Name,
				number:   channels[st.StationID],
			}
		}
	}

	// 2. Auto-match SD stations to existing OnScreen channels by
	// callsign, mirroring the XMLTV path. We hand the auto-matcher a
	// shaped XMLTVChannel slice so it doesn't need a parallel
	// implementation just to recognize a different metadata source.
	xmltvShaped := make([]XMLTVChannel, 0, len(stations))
	for stationID, sc := range stations {
		xmltvShaped = append(xmltvShaped, XMLTVChannel{
			ID:           stationID,
			DisplayNames: []string{sc.callsign, sc.name},
			LCN:          sc.number,
		})
	}
	matched, err := s.autoMatchChannels(ctx, xmltvShaped)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("auto-match: %w", err)
	}

	// 3. Resolve which station IDs map to OnScreen channels — we
	// only fetch schedules for stations we'll actually surface.
	stationToOnScreen := make(map[string]uuid.UUID, len(stations))
	for stationID := range stations {
		ch, gerr := s.q.GetChannelByEPGID(ctx, stationID)
		if gerr != nil {
			continue
		}
		stationToOnScreen[stationID] = ch.ID
	}
	if len(stationToOnScreen) == 0 {
		// Nothing matched — bail with a friendly error rather than a
		// huge no-op API call.
		return RefreshResult{ChannelsAutoMatched: matched}, nil
	}

	// 4. Build the next-7-days schedule request batch. SD limits a
	// single /schedules POST to 500 stations; chunk if needed.
	dates := nextNDates(time.Now().UTC(), 7)
	stationIDs := make([]string, 0, len(stationToOnScreen))
	for sid := range stationToOnScreen {
		stationIDs = append(stationIDs, sid)
	}

	const sdScheduleBatchSize = 500
	allAirings := make(map[string][]schedulesdirect.Airing, len(stationIDs)) // stationID → airings
	for i := 0; i < len(stationIDs); i += sdScheduleBatchSize {
		end := i + sdScheduleBatchSize
		if end > len(stationIDs) {
			end = len(stationIDs)
		}
		batch := make([]schedulesdirect.ScheduleRequest, 0, end-i)
		for _, sid := range stationIDs[i:end] {
			batch = append(batch, schedulesdirect.ScheduleRequest{StationID: sid, Date: dates})
		}
		schedules, serr := client.FetchSchedules(ctx, batch)
		if serr != nil {
			return RefreshResult{}, fmt.Errorf("fetch schedules: %w", serr)
		}
		for _, sch := range schedules {
			allAirings[sch.StationID] = append(allAirings[sch.StationID], sch.Programs...)
		}
	}

	// 5. Collect unique program IDs across all airings, then batch-
	// fetch program metadata. /programs accepts up to 5000 per call.
	programIDSet := make(map[string]struct{}, 4096)
	for _, airings := range allAirings {
		for _, a := range airings {
			programIDSet[a.ProgramID] = struct{}{}
		}
	}
	programIDs := make([]string, 0, len(programIDSet))
	for pid := range programIDSet {
		programIDs = append(programIDs, pid)
	}
	const sdProgramBatchSize = 5000
	programDetails := make(map[string]schedulesdirect.Program, len(programIDs))
	for i := 0; i < len(programIDs); i += sdProgramBatchSize {
		end := i + sdProgramBatchSize
		if end > len(programIDs) {
			end = len(programIDs)
		}
		got, perr := client.FetchPrograms(ctx, programIDs[i:end])
		if perr != nil {
			return RefreshResult{}, fmt.Errorf("fetch programs: %w", perr)
		}
		for _, p := range got {
			programDetails[p.ProgramID] = p
		}
	}

	// 6. Upsert each airing.
	var rows []UpsertEPGProgramParams
	for stationID, airings := range allAirings {
		channelUUID := stationToOnScreen[stationID]
		for _, a := range airings {
			prog, ok := programDetails[a.ProgramID]
			if !ok {
				continue // SD didn't return metadata for this ID — skip
			}
			startsAt := a.AirDateTime
			endsAt := startsAt.Add(time.Duration(a.Duration) * time.Second)
			title := ""
			if len(prog.Titles) > 0 {
				title = prog.Titles[0].Title120
			}
			subPtr := strPtrOrNil(prog.EpisodeTitle150)
			descPtr := strPtrOrNil(firstSDDescription(prog))
			ratingPtr := strPtrOrNil(firstSDRating(a))
			var seasonNum, episodeNum *int32
			if s, e := firstSDSeasonEpisode(prog); s > 0 {
				v := int32(s)
				seasonNum = &v
				if e > 0 {
					ev := int32(e)
					episodeNum = &ev
				}
			}
			var origAir *time.Time
			if prog.OriginalAirDate != "" {
				if t, err := time.Parse("2006-01-02", prog.OriginalAirDate); err == nil {
					origAir = &t
				}
			}
			rows = append(rows, UpsertEPGProgramParams{
				ChannelID:       channelUUID,
				SourceProgramID: a.ProgramID,
				Title:           title,
				Subtitle:        subPtr,
				Description:     descPtr,
				Category:        prog.Genres,
				Rating:          ratingPtr,
				SeasonNum:       seasonNum,
				EpisodeNum:      episodeNum,
				OriginalAirDate: origAir,
				StartsAt:        startsAt,
				EndsAt:          endsAt,
				RawData:         nil,
			})
		}
	}
	// One transaction; as before, a programme that fails is logged and
	// skipped without losing the rest of the grid.
	ingested, err := s.q.UpsertEPGPrograms(ctx, rows, func(p UpsertEPGProgramParams, err error) {
		s.logger.WarnContext(ctx, "schedules_direct: upsert program",
			"program_id", p.SourceProgramID, "err", err)
	})
	if err != nil {
		return RefreshResult{}, fmt.Errorf("write programs: %w", err)
	}

	return RefreshResult{
		ProgramsIngested:    ingested,
		ChannelsAutoMatched: matched,
	}, nil
}

// nextNDates returns YYYY-MM-DD strings for today + the next n-1
// days, in the format SD's /schedules expects.
func nextNDates(start time.Time, n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, start.Add(time.Duration(i)*24*time.Hour).Format("2006-01-02"))
	}
	return out
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func firstSDDescription(p schedulesdirect.Program) string {
	for _, d := range p.Descriptions.Description1000 {
		if d.Description != "" {
			return d.Description
		}
	}
	for _, d := range p.Descriptions.Description100 {
		if d.Description != "" {
			return d.Description
		}
	}
	return ""
}

func firstSDRating(a schedulesdirect.Airing) string {
	for _, r := range a.Ratings {
		if r.Code != "" {
			return r.Code
		}
	}
	return ""
}

func firstSDSeasonEpisode(p schedulesdirect.Program) (int, int) {
	for _, m := range p.Metadata {
		if m.Tribune.Season > 0 {
			return m.Tribune.Season, m.Tribune.Episode
		}
		if m.Gracenote.Season > 0 {
			return m.Gracenote.Season, m.Gracenote.Episode
		}
	}
	return 0, 0
}

// autoMatchChannels tries to assign an epg_channel_id to every enabled
// channel that lacks one. Returns the number of newly-mapped channels.
//
// Match priority (first hit wins per channel):
//   - lcn exact → channel.number
//   - display-name case-insensitive → channel.callsign
//   - display-name case-insensitive → channel.name
//
// We don't unset existing mappings even if they don't appear in this
// source's channel list — operator-set or previously-matched mappings
// are sticky; they get cleared only via SetChannelEPGID(..., nil).
func (s *Service) autoMatchChannels(ctx context.Context, xmltvChans []XMLTVChannel) (int, error) {
	unmapped, err := s.q.ListUnmappedChannels(ctx)
	if err != nil {
		return 0, err
	}
	if len(unmapped) == 0 {
		return 0, nil
	}

	// Index the source channels once instead of re-scanning the whole slice (and
	// re-lowercasing every display name) per unmapped channel. The exact-LCN pass
	// — the common HDHomeRun/IPTV tvg-chno case — becomes an O(1) map lookup, and
	// the substring fallbacks reuse pre-lowercased names. Turns the old
	// O(unmapped × source × names) scan into O(unmapped + source).
	lcnToID := make(map[string]string, len(xmltvChans))
	type lcChannel struct {
		id    string
		names []string // lowercased display names
	}
	lcChans := make([]lcChannel, 0, len(xmltvChans))
	for _, x := range xmltvChans {
		if x.LCN != "" {
			if _, ok := lcnToID[x.LCN]; !ok {
				lcnToID[x.LCN] = x.ID // first wins, matching the original break-on-first
			}
		}
		names := make([]string, len(x.DisplayNames))
		for i, n := range x.DisplayNames {
			names[i] = strings.ToLower(n)
		}
		lcChans = append(lcChans, lcChannel{id: x.ID, names: names})
	}

	matched := 0
	for _, ch := range unmapped {
		found := ""
		if ch.Number != "" {
			found = lcnToID[ch.Number] // exact LCN, O(1)
		}
		if found == "" && ch.Callsign != nil {
			lcCallsign := strings.ToLower(*ch.Callsign)
			for _, x := range lcChans {
				for _, name := range x.names {
					if strings.Contains(name, lcCallsign) {
						found = x.id
						break
					}
				}
				if found != "" {
					break
				}
			}
		}
		if found == "" {
			lcName := strings.ToLower(ch.Name)
			for _, x := range lcChans {
				for _, name := range x.names {
					if strings.Contains(name, lcName) {
						found = x.id
						break
					}
				}
				if found != "" {
					break
				}
			}
		}
		if found == "" {
			continue
		}
		if err := s.q.SetChannelEPGID(ctx, ch.ID, &found); err != nil {
			s.logger.WarnContext(ctx, "set channel epg id",
				"channel_id", ch.ID, "epg_id", found, "err", err)
			continue
		}
		matched++
		s.logger.InfoContext(ctx, "auto-matched channel",
			"channel_id", ch.ID, "channel_number", ch.Number,
			"channel_name", ch.Name, "epg_id", found)
	}
	return matched, nil
}

// ListKnownEPGIDs returns every EPG channel ID the system currently
// knows about — from existing channel mappings and from ingested
// program rows. Used by the manual-mapping UI so operators can pick
// from a dropdown instead of typing IDs.
func (s *Service) ListKnownEPGIDs(ctx context.Context) ([]string, error) {
	ids, err := s.q.ListAllKnownEPGChannelIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list epg ids: %w", err)
	}
	return ids, nil
}

// ListUnmappedChannels returns enabled channels that don't yet have an
// epg_channel_id. Surface this in the settings UI with a dropdown so
// the user can pick an ID from ListKnownEPGIDs.
func (s *Service) ListUnmappedChannels(ctx context.Context) ([]Channel, error) {
	rows, err := s.q.ListUnmappedChannels(ctx)
	if err != nil {
		return nil, fmt.Errorf("list unmapped channels: %w", err)
	}
	return rows, nil
}

// SetChannelEPGID is the manual-override path for the settings UI. nil
// clears the mapping so the next ingest re-runs auto-match.
func (s *Service) SetChannelEPGID(ctx context.Context, id uuid.UUID, epgChannelID *string) error {
	if err := s.q.SetChannelEPGID(ctx, id, epgChannelID); err != nil {
		return fmt.Errorf("set channel epg id: %w", err)
	}
	s.invalidateNowNext()
	return nil
}

// ── Internals ────────────────────────────────────────────────────────────────

// driverFor returns the cached Driver for a tuner row, building it (and
// caching) on first access. Concurrent first-access for the same tuner is
// safe — extra builds are wasted but harmless.
func (s *Service) driverFor(tuner TunerDevice) (Driver, error) {
	s.mu.RLock()
	d, ok := s.drivers[tuner.ID]
	s.mu.RUnlock()
	if ok {
		return d, nil
	}
	built, err := s.registry.Build(tuner.Type, tuner.Name, tuner.Config)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	// Re-check after acquiring write lock to avoid replacing a Driver
	// another goroutine just installed.
	if existing, ok := s.drivers[tuner.ID]; ok {
		s.mu.Unlock()
		return existing, nil
	}
	s.drivers[tuner.ID] = built
	s.mu.Unlock()
	return built, nil
}

func (s *Service) invalidateDriver(id uuid.UUID) {
	s.mu.Lock()
	delete(s.drivers, id)
	s.mu.Unlock()
}

// discoverAndPersist runs Discover on the tuner's Driver and upserts the
// returned channels, refreshing tune_count and last_seen_at on success.
// Returns the number of channels persisted.
func (s *Service) discoverAndPersist(ctx context.Context, tuner TunerDevice) (int, error) {
	driver, err := s.driverFor(tuner)
	if err != nil {
		return 0, err
	}
	chans, err := driver.Discover(ctx)
	if err != nil {
		return 0, fmt.Errorf("discover: %w", err)
	}
	// New or renamed channels (CreateTuner, RescanTuner): the cached
	// now/next is out of date however the upserts end.
	defer s.invalidateNowNext()
	for _, c := range chans {
		callsign := nullIfEmpty(c.Callsign)
		logo := nullIfEmpty(c.LogoURL)
		if _, err := s.q.UpsertChannel(ctx, UpsertChannelParams{
			TunerID:  tuner.ID,
			Number:   c.Number,
			Callsign: callsign,
			Name:     c.Name,
			LogoURL:  logo,
		}); err != nil {
			return 0, fmt.Errorf("upsert channel %s: %w", c.Number, err)
		}
	}
	// Refresh persisted tune_count if Discover learned a new value.
	if tc := driver.TuneCount(); tc > 0 && tc != tuner.TuneCount {
		if _, err := s.q.UpdateTunerDevice(ctx, UpdateTunerDeviceParams{
			ID:        tuner.ID,
			Name:      tuner.Name,
			Config:    tuner.Config,
			TuneCount: tc,
		}); err != nil {
			s.logger.WarnContext(ctx, "update tune_count after discover",
				"tuner_id", tuner.ID, "err", err)
		}
	}
	if err := s.q.TouchTunerLastSeen(ctx, tuner.ID); err != nil {
		// Non-fatal — last_seen_at is just observability.
		s.logger.WarnContext(ctx, "touch last_seen_at",
			"tuner_id", tuner.ID, "err", err)
	}
	return len(chans), nil
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
