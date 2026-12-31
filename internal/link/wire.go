package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/net/http2"

	"crypto/tls"
)

const (
	pathHello  = "/link/v1/hello"
	pathCheck  = "/link/v1/check"
	pathUnlink = "/link/v1/unlink"
	pathPair   = "/link/v1/pair"

	// protoCheck: the dialler only wants to know that this port reaches this
	// server. The listener proves its key and hangs up.
	protoCheck = "onscreen-link-check/1"

	maxMessage = 64 << 10

	dialTimeout      = 5 * time.Second
	handshakeTimeout = 10 * time.Second
	callTimeout      = 15 * time.Second
	pingEvery        = 30 * time.Second
	pingTimeout      = 10 * time.Second

	// The first byte from the side that was called.
	accepted byte = 1
	removed  byte = 2 // you were an outpost here, and an admin has removed you
)

// hello is what each side tells the other when a connection opens.
type hello struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	// RunID is random for each start of the server. Two copies of one server
	// (a restored backup next to the original) share a key but not this.
	RunID string `json:"run_id"`
	// Accepts: this server's link port is meant to be reachable, on Port and
	// at Addresses.
	Accepts   bool     `json:"accepts"`
	Port      int      `json:"port,omitempty"`
	Addresses []string `json:"addresses,omitempty"`
	// YouAre is the address the receiver of this message connected from.
	YouAre string `json:"you_are,omitempty"`
}

type checkResult struct {
	Address string `json:"address"`
	OK      bool   `json:"ok"`
	Reason  string `json:"reason,omitempty"`
}

type checkReply struct {
	Results []checkResult `json:"results"`
}

type pairRequest struct {
	InviteID string `json:"invite_id"`
	Secret   []byte `json:"secret"`
	// Outpost: the sender is one, and its code has to be for one.
	Outpost bool  `json:"outpost,omitempty"`
	Hello   hello `json:"hello"`
}

type pairReply struct {
	Name string `json:"name"`
}

// conn is one connection of a link. Requests go one way on it: out means this
// server makes them.
type conn struct {
	net.Conn
	out     bool
	dialed  bool // by this server
	address string
	remote  netip.Addr
	opened  time.Time
	cc      *http2.ClientConn // when out

	once   sync.Once
	closed chan struct{}
}

func newConn(c net.Conn, out, dialed bool, address string) *conn {
	lc := &conn{Conn: c, out: out, dialed: dialed, address: address, opened: time.Now(), closed: make(chan struct{})}
	if ap, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil {
		lc.remote = ap.Addr().Unmap()
	}
	return lc
}

// Close is called by HTTP/2 when either side hangs up or stops answering
// pings, which is how the link notices.
func (c *conn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *conn) alive() bool {
	select {
	case <-c.closed:
		return false
	default:
		return c.cc == nil || c.cc.CanTakeNewRequest()
	}
}

// ConnectionState lets net/http see the TLS state through the wrapper.
func (c *conn) ConnectionState() tls.ConnectionState {
	if t, ok := c.Conn.(*tls.Conn); ok {
		return t.ConnectionState()
	}
	return tls.ConnectionState{}
}

func clientConn(c *conn) error {
	t := &http2.Transport{
		DisableCompression: true, // media, and headers a peer chose
		ReadIdleTimeout:    pingEvery,
		PingTimeout:        pingTimeout,
	}
	cc, err := t.NewClientConn(c)
	if err != nil {
		return fmt.Errorf("link: start http/2: %w", err)
	}
	c.cc = cc
	return nil
}

func serveConn(c *conn, h http.Handler, streams uint32) {
	srv := &http2.Server{
		MaxConcurrentStreams: streams,
		ReadIdleTimeout:      pingEvery,
		PingTimeout:          pingTimeout,
	}
	srv.ServeConn(c, &http2.ServeConnOpts{
		Handler:    h,
		BaseConfig: &http.Server{MaxHeaderBytes: 32 << 10, ReadHeaderTimeout: callTimeout},
	})
}

// Reasons a connection attempt can fail, for the admin.
const (
	ReasonNoAddress   = "no_address"
	ReasonUnreachable = "unreachable"
	ReasonRefused     = "refused"      // reached, but we aren't linked (yet, or any more)
	ReasonRemoved     = "removed"      // reached, and it says that it removed this outpost
	ReasonWrongServer = "wrong_server" // some other server is at that address
	ReasonNotOnScreen = "not_onscreen"
	ReasonNoWebSocket = "no_websocket" // a proxy in front of it doesn't pass WebSockets on
	ReasonCertificate = "certificate"  // its web address has none that is valid
	ReasonDuplicate   = "duplicate"    // two copies of the peer are running
)

type dialError struct {
	reason string
	err    error
}

func (e *dialError) Error() string { return "link: " + e.reason + ": " + e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

func reasonOf(err error) string {
	var de *dialError
	if errors.As(err, &de) {
		return de.reason
	}
	return ReasonUnreachable
}

// dialPeer opens one connection and waits until the listener accepts it. In
// TLS 1.3 the dialler's handshake finishes before the listener has judged the
// dialler's key, so the listener says so explicitly with one byte.
func (m *Manager) dialPeer(ctx context.Context, address string, typed bool, want Fingerprint, proto string) (*conn, error) {
	var raw net.Conn
	var err error
	if isWeb(address) {
		if raw, err = m.dialWeb(ctx, address, typed); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
	} else if raw, err = m.dialer(typed).DialContext(ctx, "tcp", address); err != nil {
		return nil, &dialError{ReasonUnreachable, err}
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	t := tls.Client(raw, dialTLS(m.id, want, proto))
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	if err := t.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		switch {
		case errors.Is(err, errNotPaired):
			return nil, &dialError{ReasonWrongServer, err}
		case ctx.Err() != nil:
			return nil, ctx.Err()
		default:
			return nil, &dialError{ReasonNotOnScreen, err}
		}
	}
	if proto == protoCheck {
		return newConn(t, false, true, address), nil // the key is proven; nothing else to do
	}
	_ = t.SetReadDeadline(time.Now().Add(handshakeTimeout))
	var b [1]byte
	if _, err := io.ReadFull(t, b[:]); err != nil || b[0] != accepted {
		_ = t.Close()
		if err == nil && b[0] == removed {
			return nil, &dialError{ReasonRemoved, errRemoved}
		}
		if err == nil {
			err = errProtocol
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &dialError{ReasonRefused, err}
	}
	_ = t.SetReadDeadline(time.Time{})
	if !stop() {
		_ = t.Close()
		return nil, ctx.Err()
	}
	return newConn(t, proto != protoReverse, true, address), nil
}

// call makes one JSON request on an outgoing connection.
func call(ctx context.Context, c *conn, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://link"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.cc.RoundTrip(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return &statusError{res.StatusCode}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxMessage)).Decode(out)
}

type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("link: peer answered %d", e.code) }

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMessage)).Decode(v); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
