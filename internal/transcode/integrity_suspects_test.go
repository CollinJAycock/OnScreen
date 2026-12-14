package transcode

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/testvalkey"
)

// A file flagged twice is probed once, every flag goes to one popper, and the
// set expires if nothing drains it.
func TestIntegritySuspects_FlagAndPop(t *testing.T) {
	ctx := context.Background()
	v := testvalkey.New(t)
	store := NewSessionStore(v)
	a, b := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{a, a, b, uuid.Nil} {
		if err := store.FlagIntegritySuspect(ctx, id); err != nil {
			t.Fatalf("flag %s: %v", id, err)
		}
	}
	if ttl := v.Raw().TTL(ctx, integritySuspectsKey).Val(); ttl <= 0 || ttl > integritySuspectsTTL {
		t.Errorf("suspect set TTL = %v, want (0, %v]", ttl, integritySuspectsTTL)
	}
	first, err := store.PopIntegritySuspects(ctx, 1)
	if err != nil || len(first) != 1 {
		t.Fatalf("pop 1: %v %v", first, err)
	}
	rest, err := store.PopIntegritySuspects(ctx, 10)
	if err != nil || len(rest) != 1 {
		t.Fatalf("pop rest: %v %v", rest, err)
	}
	got := []string{first[0].String(), rest[0].String()}
	want := []string{a.String(), b.String()}
	sort.Strings(got)
	sort.Strings(want)
	if got[0] != want[0] || got[1] != want[1] {
		t.Errorf("popped %v, want %v (the nil ID never queued)", got, want)
	}
	if empty, err := store.PopIntegritySuspects(ctx, 10); err != nil || len(empty) != 0 {
		t.Errorf("drained set: %v %v", empty, err)
	}
}

// The worker flags the session's file and every part of a stacked movie, and
// nothing once the session is gone.
func TestWorker_FlagIntegritySuspect(t *testing.T) {
	ctx := context.Background()
	store := NewSessionStore(testvalkey.New(t))
	w := &Worker{store: store, logger: slog.Default()}

	file, part2 := uuid.New(), uuid.New()
	sess := Session{ID: NewSessionID(), UserID: uuid.New(), MediaItemID: uuid.New(), FileID: file,
		Decision: "transcode", CreatedAt: time.Now().UTC(),
		Parts: []SourcePart{{FileID: file.String()}, {FileID: part2.String()}}}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	w.flagIntegritySuspect(TranscodeJob{SessionID: sess.ID}, false, errors.New("exit status 1"))
	ids, _ := store.PopIntegritySuspects(ctx, 10)
	if len(ids) != 2 {
		t.Fatalf("flagged %v, want the file and its second part", ids)
	}

	w.flagIntegritySuspect(TranscodeJob{SessionID: "gone"}, true, nil)
	if ids, _ := store.PopIntegritySuspects(ctx, 10); len(ids) != 0 {
		t.Errorf("a missing session flagged %v", ids)
	}
}

func TestSuspectIntegrity(t *testing.T) {
	fail := errors.New("exit status 1")
	cases := []struct {
		name                    string
		audioOnly, selfExited   bool
		exitErr                 error
		deadChroma, wantSuspect bool
	}{
		{"failed on its own after every retry", false, true, fail, false, true},
		{"dead chroma, software retry recovered", false, true, nil, true, true},
		{"clean exit", false, true, nil, false, false},
		{"killed (stop, supersede, idle)", false, false, fail, false, false},
		{"killed with no error", false, false, nil, false, false},
		{"audio only", true, true, fail, false, false},
	}
	for _, tc := range cases {
		if got := suspectIntegrity(tc.audioOnly, tc.selfExited, tc.exitErr, tc.deadChroma); got != tc.wantSuspect {
			t.Errorf("%s: suspect = %v, want %v", tc.name, got, tc.wantSuspect)
		}
	}
}
