package livetv

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/onscreen/onscreen/internal/safehttp"
)

// A tuner or IPTV provider that accepts the connection but never answers
// used to block the tune forever (the stream clients had no timeout at
// all), pinning the HLS proxy's MaxSessions reservation and a goroutine:
// after six such channels every tune answered ALL_TUNERS_BUSY until a
// restart. The headers must now arrive within streamHeaderTimeout.

func shortStreamHeaderTimeout(t *testing.T) {
	t.Helper()
	old := streamHeaderTimeout
	streamHeaderTimeout = 200 * time.Millisecond
	t.Cleanup(func() { streamHeaderTimeout = old })
}

// hangingServer accepts requests and never answers until the test ends.
func hangingServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	return srv
}

func openWithin(t *testing.T, open func() (io.ReadCloser, error)) {
	t.Helper()
	errc := make(chan error, 1)
	go func() {
		s, err := open()
		if err == nil {
			_ = s.Close()
		}
		errc <- err
	}()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("tune succeeded against an upstream that never answered")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("tune still blocked on an upstream that never answered")
	}
}

func TestHDHomeRunDriver_OpenStream_TunerThatNeverAnswers(t *testing.T) {
	shortStreamHeaderTimeout(t)
	fake := newFakeHDHomeRun(t)
	hang := hangingServer(t)
	fake.lineup = []hdhomerunLineupEntry{
		{GuideNumber: "5.1", GuideName: "WCBS-DT", URL: hang.URL + "/auto/v5.1"},
	}
	// The lineup URL must stay on the tuner's host (sameHostname); both
	// httptest servers are 127.0.0.1.
	d := NewHDHomeRunDriver("box", HDHomeRunConfig{HostURL: fake.srv.URL})
	openWithin(t, func() (io.ReadCloser, error) { return d.OpenStream(context.Background(), "5.1") })
}

func TestM3UDriver_OpenStream_ProviderThatNeverAnswers(t *testing.T) {
	shortStreamHeaderTimeout(t)
	old := m3uStreamClient
	m3uStreamClient = newM3UStreamClient(safehttp.DialPolicy{AllowLoopback: true})
	t.Cleanup(func() { m3uStreamClient = old })

	hang := hangingServer(t)
	plSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1 tvg-chno=\"5.1\",WCBS\n"+hang.URL+"/live/5.1.ts\n")
	}))
	defer plSrv.Close()
	d := NewM3UDriver("p", M3UConfig{Source: plSrv.URL})
	if _, err := d.Discover(context.Background()); err != nil {
		t.Fatalf("discover: %v", err)
	}
	openWithin(t, func() (io.ReadCloser, error) { return d.OpenStream(context.Background(), "5.1") })
}

// The production clients carry the header timeout (and no overall one).
func TestStreamClients_HaveHeaderTimeout(t *testing.T) {
	for name, c := range map[string]*http.Client{
		"m3u":       newM3UStreamClient(safehttp.DialPolicy{}),
		"hdhomerun": NewHDHomeRunDriver("box", HDHomeRunConfig{HostURL: "http://10.0.0.50"}).stream,
	} {
		tr, ok := c.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("%s: transport %T", name, c.Transport)
		}
		if tr.ResponseHeaderTimeout < 30*time.Second {
			t.Errorf("%s: ResponseHeaderTimeout = %v, want >= 30s (HDHomeRuns take ~10 s to lock)", name, tr.ResponseHeaderTimeout)
		}
		if c.Timeout != 0 {
			t.Errorf("%s: Client.Timeout = %v would cut a live stream off", name, c.Timeout)
		}
	}
}
