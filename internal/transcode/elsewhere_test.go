package transcode

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/testvalkey"
)

// A job for a linked server never gets to a worker of this one, which couldn't read the
// film.
func TestDispatchJob_Elsewhere(t *testing.T) {
	s := NewSessionStore(testvalkey.New(t))
	if err := s.RegisterWorker(t.Context(), WorkerRegistration{ID: "w", Addr: "here:1", MaxSessions: 4}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DispatchJob(t.Context(), TranscodeJob{SessionID: "a", Elsewhere: true}); !errors.Is(err, ErrNoCapableWorker) {
		t.Errorf("when nobody can take it: %v", err)
	}
	var got TranscodeJob
	s.WithElsewhere(func(_ context.Context, j TranscodeJob) (string, error) { got = j; return "link:x", nil })
	if addr, err := s.DispatchJob(t.Context(), TranscodeJob{SessionID: "a", Elsewhere: true}); addr != "link:x" || err != nil || got.SessionID != "a" {
		t.Errorf("%q, %v, %+v", addr, err, got)
	}
	if j, err := s.DequeueJob(t.Context(), "here:1", 10*time.Millisecond); j != nil || err != nil {
		t.Errorf("a worker here got it: %+v, %v", j, err)
	}
	if addr, err := s.DispatchJob(t.Context(), TranscodeJob{SessionID: "b"}); addr != "here:1" || err != nil {
		t.Errorf("one of this server's own: %q, %v", addr, err)
	}
}

func TestListByUserItem_LeavesLinkedServersAlone(t *testing.T) {
	s := NewSessionStore(testvalkey.New(t))
	anna, film := uuid.New(), uuid.New()
	for _, one := range []Session{{ID: "here"}, {ID: "there", OverLink: true}} {
		one.UserID, one.MediaItemID, one.CreatedAt = anna, film, time.Now()
		if err := s.Create(t.Context(), one); err != nil {
			t.Fatal(err)
		}
	}
	if list, err := s.ListByUserItem(t.Context(), anna, film); err != nil || len(list) != 1 || list[0].ID != "here" {
		t.Errorf("%+v, %v", list, err)
	}
	if _, err := s.DeleteByMedia(t.Context(), anna, film); err != nil {
		t.Error(err)
	}
	if list, err := s.ListByUser(t.Context(), anna); err != nil || len(list) != 1 || list[0].ID != "there" {
		t.Errorf("after she stopped at home: %+v, %v", list, err)
	}
}

// The line to a linked server can be gone for a minute or two.
func TestWatchdog_WaitsForALine(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		quiet time.Duration
		over  bool
		want  watchdogDecision
	}{
		{50 * time.Second, false, watchdogKeep}, {70 * time.Second, false, watchdogIdle},
		{2 * time.Minute, true, watchdogKeep}, {4 * time.Minute, true, watchdogIdle},
	} {
		if got := watchdogVerdict(&Session{LastActivityAt: now.Add(-c.quiet), OverLink: c.over}, nil, 0, now); got != c.want {
			t.Errorf("quiet for %s, over a link %v: %s, want %s", c.quiet, c.over, got, c.want)
		}
	}
}

func TestDescribe(t *testing.T) {
	name := func(s string) *string { return &s }
	for _, c := range []struct {
		f    media.File
		want TranscodeJob
	}{
		{media.File{VideoCodec: name("HEVC"), AudioCodec: name("dts"), HDRType: name("hdr10")}, TranscodeJob{IsHEVC: true, NeedsToneMap: true}},
		{media.File{VideoCodec: name("h264")}, TranscodeJob{IsH264: true, NoAudio: true}},
		{media.File{VideoCodec: name("av1"), AudioCodec: name("opus"), HDRType: name("")}, TranscodeJob{IsAV1: true}},
		{media.File{AudioCodec: name("flac")}, TranscodeJob{}},
	} {
		var j TranscodeJob
		if j.Describe(c.f); j.IsHEVC != c.want.IsHEVC || j.IsAV1 != c.want.IsAV1 || j.IsH264 != c.want.IsH264 || j.NeedsToneMap != c.want.NeedsToneMap || j.NoAudio != c.want.NoAudio {
			t.Errorf("%+v: %+v", c.f, j)
		}
	}
}

func TestFleetFeatures(t *testing.T) {
	s := NewSessionStore(testvalkey.New(t))
	for id, w := range map[string]WorkerRegistration{
		"a": {Features: []string{WorkerFeatureNightMode}, Capabilities: []string{"libx264"}},
		"b": {Features: []string{WorkerFeatureNightMode, WorkerFeatureDVTonemap}, Capabilities: []string{"h264_nvenc", "hevc_nvenc"}},
	} {
		w.ID, w.Addr = id, id+":1"
		if err := s.RegisterWorker(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	features, codecs, err := s.FleetFeatures(t.Context())
	if err != nil || len(features) != 2 || len(codecs) != 1 || codecs[0] != "hevc" {
		t.Errorf("%v, %v, %v", features, codecs, err)
	}
}
