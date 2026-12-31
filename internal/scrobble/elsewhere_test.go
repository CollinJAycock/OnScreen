package scrobble

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// What was heard on an outpost goes out with the time it was heard, and nothing says that
// it is playing now.
func TestPlayedElsewhere_Music(t *testing.T) {
	h := newHarness(t, Settings{LastFMSessionKey: "sk-1", ListenBrainzToken: "tok", ListenBrainzEnabled: true}, fakeMedia{trackOK: true, track: zeppelin}, bothApps)
	at := h.clock.Add(-50 * time.Hour)
	h.svc.OnElsewhere(context.Background(), h.user, []Play{
		{MediaID: uuid.New(), PositionMS: 200_000, DurationMS: dur(295_000), At: at},
		{MediaID: uuid.New(), PositionMS: 20_000, DurationMS: dur(295_000), At: at.Add(time.Minute)}, // skipped
		{MediaID: uuid.New(), PositionMS: 290_000, DurationMS: dur(295_000), At: at.Add(time.Hour)},
	}, []Mark{{MediaID: uuid.New(), At: at}}) // a mark on an album says nothing about listening
	calls := h.srv.calls("track.scrobble")
	if len(calls) != 2 || calls[0].form.Get("timestamp") != "1699819800" || calls[1].form.Get("timestamp") != "1699823310" {
		t.Errorf("last.fm: %d scrobbles: %+v", len(calls), calls)
	}
	listens := h.srv.calls("lb")
	if len(listens) != 2 {
		t.Fatalf("listenbrainz: %d listens, want 2", len(listens))
	}
	for i, want := range []int64{at.Unix(), at.Add(time.Hour).Unix()} {
		payload, _ := listens[i].body["payload"].([]any)
		if got := payload[0].(map[string]any)["listened_at"]; listens[i].body["listen_type"] != "single" || got != float64(want) {
			t.Errorf("listenbrainz: %+v, want %d", listens[i].body, want)
		}
	}
	if n := len(h.srv.calls("updateNowPlaying")); n != 0 {
		t.Errorf("%d times announced as playing now", n)
	}
}

// Films go to Trakt's history in one go: those watched to where Trakt counts them, once,
// and those that somebody marked.
func TestPlayedElsewhere_Trakt(t *testing.T) {
	h := newHarness(t, traktLinked, fakeMedia{videoOK: true, video: Video{Title: "Heat", Year: 1995, TMDBID: 949, DurationMS: 10_000_000}}, bothApps)
	at := h.clock.Add(-50 * time.Hour)
	h.svc.OnElsewhere(context.Background(), h.user, []Play{
		{MediaID: uuid.New(), PositionMS: 8_000_000, At: at},
		{MediaID: uuid.New(), PositionMS: 7_900_000, At: at},                                            // not to the end
		{MediaID: uuid.New(), PositionMS: 7_900_000, DurationMS: dur(8_000_000), At: at.Add(time.Hour)}, // a shorter version
		{MediaID: uuid.New(), PositionMS: 9_900_000, At: at.Add(65 * time.Minute), Again: true},         // the rest of it
	}, []Mark{{MediaID: uuid.New(), At: at.Add(2 * time.Hour)}})
	calls := h.srv.calls("/sync/history")
	if len(calls) != 1 {
		t.Fatalf("%d requests, want 1", len(calls))
	}
	movies, _ := calls[0].body["movies"].([]any)
	if len(movies) != 3 || movies[0].(map[string]any)["watched_at"] != "2023-11-12T20:13:20Z" || movies[1].(map[string]any)["watched_at"] != "2023-11-12T21:13:20Z" ||
		movies[2].(map[string]any)["watched_at"] != "2023-11-12T22:13:20Z" {
		t.Errorf("movies: %+v", movies)
	}
	if n := len(h.srv.calls("/scrobble/")); n != 0 {
		t.Errorf("%d live scrobbles", n)
	}

	h.svc.OnElsewhere(context.Background(), h.user, []Play{{MediaID: uuid.New(), PositionMS: 1000, At: at}}, nil)
	if n := len(h.srv.calls("/sync/history")); n != 1 {
		t.Error("a request about nothing")
	}
}
