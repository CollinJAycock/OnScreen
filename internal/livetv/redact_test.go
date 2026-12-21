package livetv

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const secretStreamURL = "http://user:hunter2@127.0.0.1:1/live/USERNAME/PASSWORD/123.ts?token=SECRETTOKEN"

func assertNoStreamSecrets(t *testing.T, what, msg string) {
	t.Helper()
	for _, s := range []string{"USERNAME", "PASSWORD", "SECRETTOKEN", "/live/", "hunter2"} {
		if strings.Contains(msg, s) {
			t.Errorf("%s leaks %q: %s", what, s, msg)
		}
	}
}

// net/http's *url.Error keeps a stream URL's path and query (it masks only a
// userinfo password), and Xtream-style IPTV URLs carry the provider account
// there. RedactURLError cuts it to scheme://host and keeps the error chain.
func TestRedactURLError(t *testing.T) {
	d := NewM3UDriver("p", M3UConfig{Source: "/x"})
	d.streams["5"] = secretStreamURL
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := d.OpenStream(ctx, "5")
	if err == nil {
		t.Fatal("expected a dial error")
	}
	assertNoStreamSecrets(t, "m3u OpenStream error", err.Error())
	if !strings.Contains(err.Error(), "http://127.0.0.1:1") {
		t.Errorf("redacted error lost the scheme and host: %s", err)
	}
	var ue *url.Error
	var oe *net.OpError
	if !errors.As(err, &ue) || !errors.As(err, &oe) {
		t.Errorf("redaction broke the error chain: %v", err)
	}

	if RedactURLError(nil) != nil {
		t.Error("nil in, non-nil out")
	}
	plain := errors.New("status 503")
	if RedactURLError(plain) != plain {
		t.Error("an error with no URL must come back unchanged")
	}
	bad := &url.Error{Op: "parse", URL: "http://[::1/live/USERNAME/PASSWORD", Err: errors.New("missing ']'")}
	assertNoStreamSecrets(t, "unparseable URL", RedactURLError(bad).Error())
}

// A recording that fails to start after its programme ended stores a fixed
// reason in recordings.error, which the (non-admin) owner reads back from
// GET /tv/recordings: never the upstream error and its stream URL.
func TestDVR_FailedStartStoresGenericReason(t *testing.T) {
	_, dialErr := NewM3UDriver("p", M3UConfig{Source: "/x"}).OpenStream(context.Background(), "missing")
	if !errors.Is(dialErr, ErrChannelNotFound) {
		t.Fatalf("setup: %v", dialErr)
	}
	urlErr := &url.Error{Op: "Get", URL: secretStreamURL, Err: errors.New("dial tcp 127.0.0.1:1: connection refused")}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{urlErr, "tuner unreachable"},
		{ErrAllTunersBusy, "all tuners busy"},
		{ErrChannelNotFound, "channel not available"},
		{ErrNotFound, "channel not available"},
	} {
		q := newDVRFakeQuerier()
		w := newTestDVRWorker(t, q, &dvrFakeSource{err: tc.err}, nil, nil)
		id := uuid.New()
		q.add(Recording{
			ID: id, ChannelID: uuid.New(), Title: "Over", Status: RecordingStatusScheduled,
			StartsAt: time.Now().Add(-2 * time.Hour), EndsAt: time.Now().Add(-time.Hour),
		})
		w.startDueRecordings(context.Background())
		q.mu.Lock()
		got := q.recs[id].Error
		q.mu.Unlock()
		if got == nil || *got != tc.want {
			t.Errorf("start error %v stored %v, want %q", tc.err, got, tc.want)
		}
		if got != nil {
			assertNoStreamSecrets(t, "recordings.error", *got)
		}
	}
}
