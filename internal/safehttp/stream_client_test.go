package safehttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

var loopbackPolicy = DialPolicy{AllowLoopback: true}

// A peer that accepts the connection and never answers must not block Do
// forever: the headers have to arrive within the header timeout.
func TestNewStreamClient_PeerThatNeverAnswersTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)

	c := NewStreamClient(loopbackPolicy, 200*time.Millisecond)
	errc := make(chan error, 1)
	go func() {
		resp, err := c.Get(srv.URL)
		if err == nil {
			_ = resp.Body.Close()
		}
		errc <- err
	}()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("Do succeeded against a peer that never answered")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Do still blocked on a peer that never answered")
	}
}

// Once the headers are in, the body is not timed: a live stream runs as
// long as the caller reads it.
func TestNewStreamClient_BodyOutlivesHeaderTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for i := 0; i < 4; i++ {
			time.Sleep(150 * time.Millisecond)
			_, _ = io.WriteString(w, "ts")
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()

	c := NewStreamClient(loopbackPolicy, 200*time.Millisecond)
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "tstststs" {
		t.Fatalf("body %q, err %v; want the whole 600 ms stream", body, err)
	}
	if c.Timeout != 0 {
		t.Fatalf("Client.Timeout = %v; would cut a live stream off", c.Timeout)
	}
}
