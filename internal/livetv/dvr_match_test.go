package livetv

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// matchFakeQuerier is an in-memory DVRQuerier covering what Match touches.
type matchFakeQuerier struct {
	DVRQuerier // panic on anything else

	schedules []Schedule
	programs  []EPGProgram

	epgReads []MatchProgramFilter
	upserts  []UpsertRecordingParams
	written  bool // what UpsertRecording reports
}

func (q *matchFakeQuerier) FailDueRecordingsOnDisabledChannels(context.Context) (int64, error) {
	return 0, nil
}

func (q *matchFakeQuerier) ListEnabledSchedules(context.Context) ([]Schedule, error) {
	return q.schedules, nil
}

func (q *matchFakeQuerier) ListEPGProgramsForMatch(_ context.Context, f MatchProgramFilter) ([]EPGProgram, error) {
	q.epgReads = append(q.epgReads, f)
	return q.programs, nil
}

func (q *matchFakeQuerier) ListTunerDevices(context.Context) ([]TunerDevice, error) {
	return nil, nil
}

func (q *matchFakeQuerier) UpsertRecording(_ context.Context, p UpsertRecordingParams) (bool, error) {
	q.upserts = append(q.upserts, p)
	return q.written, nil
}

// With no enabled rule the per-minute matcher must not read the guide.
func TestMatch_NoSchedulesSkipsEPGRead(t *testing.T) {
	q := &matchFakeQuerier{programs: []EPGProgram{{ID: uuid.New(), ChannelID: uuid.New(), Title: "x"}}}
	m, c, err := newCapDVR(q).Match(context.Background())
	if err != nil || m != 0 || c != 0 {
		t.Fatalf("Match = %d, %d, %v; want 0, 0, nil", m, c, err)
	}
	if len(q.epgReads) != 0 {
		t.Fatalf("EPG read %d time(s) with no schedules, want 0", len(q.epgReads))
	}
}

// The guide read is scoped to the channels and programmes the rules name.
func TestMatch_EPGReadScopedToRules(t *testing.T) {
	user := uuid.New()
	chSeries, chBlock, chOnce := uuid.New(), uuid.New(), uuid.New()
	prog := uuid.New()
	title := "News"
	start, end := "20:00", "21:00"
	q := &matchFakeQuerier{schedules: []Schedule{
		{ID: uuid.New(), UserID: user, Type: ScheduleTypeSeries, ChannelID: &chSeries, TitleMatch: &title},
		{ID: uuid.New(), UserID: user, Type: ScheduleTypeChannelBlock, ChannelID: &chBlock, TimeStart: &start, TimeEnd: &end},
		{ID: uuid.New(), UserID: user, Type: ScheduleTypeOnce, ProgramID: &prog, ChannelID: &chOnce},
		// A second rule on the same channel doesn't repeat it.
		{ID: uuid.New(), UserID: user, Type: ScheduleTypeSeries, ChannelID: &chSeries, TitleMatch: &title},
	}}
	if _, _, err := newCapDVR(q).Match(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(q.epgReads) != 1 {
		t.Fatalf("EPG reads = %d, want 1", len(q.epgReads))
	}
	f := q.epgReads[0]
	if f.AllChannels {
		t.Error("scoped rules widened the read to every channel")
	}
	if len(f.ChannelIDs) != 2 || f.ChannelIDs[0] != chSeries || f.ChannelIDs[1] != chBlock {
		t.Errorf("ChannelIDs = %v, want [%s %s]", f.ChannelIDs, chSeries, chBlock)
	}
	if len(f.ProgramIDs) != 1 || f.ProgramIDs[0] != prog {
		t.Errorf("ProgramIDs = %v, want [%s]", f.ProgramIDs, prog)
	}
	if got := f.To.Sub(f.From); got != 48*time.Hour {
		t.Errorf("window = %v, want 48h", got)
	}
}

// A rule with no channel scope (validation forbids it, but an old row could
// have one) still matches on every channel.
func TestMatchFilterFor_UnscopedRuleReadsAllChannels(t *testing.T) {
	title := "News"
	f, ok := matchFilterFor([]Schedule{{Type: ScheduleTypeSeries, TitleMatch: &title}}, time.Now(), time.Now())
	if !ok || !f.AllChannels {
		t.Fatalf("filter = %+v ok=%v, want AllChannels", f, ok)
	}
	// Only a spent 'once' rule with no programme: nothing can match.
	if _, ok := matchFilterFor([]Schedule{{Type: ScheduleTypeOnce}}, time.Now(), time.Now()); ok {
		t.Error("a rule that can match nothing still triggered an EPG read")
	}
}

// Unchanged recordings come back as written=false: that is the steady state,
// not a failure, and two of a user's rules on the same airing write once.
func TestMatch_UnchangedAndDuplicateMatches(t *testing.T) {
	user := uuid.New()
	ch := uuid.New()
	title := "News"
	first, last := uuid.New(), uuid.New()
	now := time.Now().UTC()
	progID := uuid.New()
	q := &matchFakeQuerier{
		schedules: []Schedule{
			{ID: first, UserID: user, Type: ScheduleTypeSeries, ChannelID: &ch, TitleMatch: &title, Priority: 5},
			{ID: last, UserID: user, Type: ScheduleTypeSeries, ChannelID: &ch, TitleMatch: &title, PaddingPostSec: 60},
		},
		programs: []EPGProgram{{ID: progID, ChannelID: ch, Title: "News", StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour)}},
		written:  false,
	}
	matched, conflicts, err := newCapDVR(q).Match(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if matched != 1 || conflicts != 0 {
		t.Errorf("matched=%d conflicts=%d, want 1/0 (an unchanged row is no conflict)", matched, conflicts)
	}
	if len(q.upserts) != 1 {
		t.Fatalf("upserts = %d, want 1 per (user, programme)", len(q.upserts))
	}
	// Same owner as before the dedupe: the last rule in list order.
	if got := q.upserts[0]; *got.ScheduleID != last || !got.EndsAt.Equal(now.Add(2*time.Hour+time.Minute)) {
		t.Errorf("upsert = schedule %s ends %v, want schedule %s ends +1m", *got.ScheduleID, got.EndsAt, last)
	}
}
