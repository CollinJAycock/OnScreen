package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/link"
)

// echo holds the links, and says back what it hears.
type echo struct{ from chan netip.Addr }

func (echo) Running() bool                    { return true }
func (echo) Check(context.Context, uuid.UUID) {}
func (echo) Do(context.Context, uuid.UUID, string, string, http.Header, io.Reader) (*http.Response, error) {
	return nil, link.ErrNotConnected
}

func (e echo) ServeWeb(w http.ResponseWriter, r *http.Request, from netip.Addr) {
	e.from <- from
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	n := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
	_, _ = io.Copy(n, n)
}

// A link through the server's web address goes through all that the server puts around its
// answers, and outlasts the time that those have.
func TestLinkConnect_ThroughTheRouter(t *testing.T) {
	e := echo{make(chan netip.Addr, 1)}
	router, _, _ := newTestRouterWith(t, t.TempDir(), func(h *Handlers) {
		h.LinkRelay = link.NewRelay(e, nil, "secret", nil)
	})
	srv := httptest.NewUnstartedServer(router)
	srv.Config.WriteTimeout, srv.Config.ReadTimeout = 200*time.Millisecond, 200*time.Millisecond
	srv.Start()
	defer func() { srv.CloseClientConnections(); srv.Close() }()
	c, _, err := websocket.Dial(t.Context(), srv.URL+link.WebPath, &websocket.DialOptions{HTTPHeader: http.Header{"X-Forwarded-For": {"203.0.113.7"}}}) //nolint:bodyclose // it has none
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	if from := <-e.from; from.String() != "203.0.113.7" {
		t.Errorf("it is from %s, says the proxy in front", from)
	}
	n := websocket.NetConn(t.Context(), c, websocket.MessageBinary)
	b := make([]byte, 5)
	for range 3 {
		if _, err := n.Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(n, b); err != nil || string(b) != "hello" {
			t.Fatalf("%q, %v", b, err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	res, err := http.Get(srv.URL + link.RelayWebPath) //nolint:noctx,gosec // a test
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Errorf("the way for its own nodes: %d", res.StatusCode)
	}
}
