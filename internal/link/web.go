package link

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// A link through the address that people open in their browser: a WebSocket on the server's
// ordinary port. Nothing has to be opened for it where a reverse proxy or a tunnel leads to
// this server anyway.
//
// It only carries bytes. The link's own TLS runs inside, with both keys checked as on the
// link port, so whatever is on the way (which ends the outer connection, and starts another)
// sees that two servers are connected and how much they exchange, and nothing of what.

const (
	// WebPath is where a server takes such connections.
	WebPath = "/link/connect"
	// webProtocol is what both sides call it, so that nothing else that speaks WebSocket
	// takes part by mistake.
	webProtocol = "onscreen-link"
)

// isWeb reports whether an address is a web address, and not a host with the link's port.
func isWeb(address string) bool {
	return strings.HasPrefix(address, "https://") || strings.HasPrefix(address, "http://")
}

// normalizeWeb checks a web address: a scheme and a host, and a port if it isn't the usual.
func normalizeWeb(s string) (string, error) {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path != "" && u.Path != "/" {
		return "", ErrAddressInvalid
	}
	scheme, host, port := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), u.Port()
	if ip, err := netip.ParseAddr(host); err == nil {
		if host = ip.Unmap().String(); ip.Unmap().Is6() {
			host = "[" + host + "]"
		}
	} else if !validHostname(host) {
		return "", ErrAddressInvalid
	}
	usual := map[string]string{"https": "443", "http": "80"}[scheme]
	if usual == "" {
		return "", ErrAddressInvalid
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", ErrAddressInvalid
		}
		if port = strconv.Itoa(n); port != usual {
			host += ":" + port
		}
	}
	return scheme + "://" + host, nil
}

// AddressHost is the host in an address that NormalizeAddress returned.
func AddressHost(address string) string {
	if isWeb(address) {
		u, err := url.Parse(address)
		if err != nil {
			return ""
		}
		return u.Hostname()
	}
	host, _, _ := net.SplitHostPort(address)
	return host
}

// IsWebAddress reports whether an address that NormalizeAddress returned is a web address
// that others can be given: with a certificate that says whose it is.
func IsWebAddress(address string) bool { return strings.HasPrefix(address, "https://") }

// webConn is the connection that a WebSocket makes.
type webConn struct {
	net.Conn
	ws     *websocket.Conn
	remote net.Addr
	once   sync.Once
	closed chan struct{}
}

func newWebConn(ws *websocket.Conn, remote net.Addr) *webConn {
	// Its lifetime is its own: neither that of the request, nor of dialling.
	return &webConn{Conn: websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws: ws, remote: remote, closed: make(chan struct{})}
}

// Close hangs up at once, without the farewell that WebSocket has: nobody answers on a
// connection that is dead, and TLS and HTTP/2 inside have said theirs.
func (c *webConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		_ = c.ws.CloseNow()
		go func() { _ = c.Conn.Close() }() // its timers
	})
	return nil
}

func (c *webConn) RemoteAddr() net.Addr {
	if c.remote != nil {
		return c.remote
	}
	return c.Conn.RemoteAddr()
}

// dialWeb opens a connection at a web address. Like any address, one that a peer told us
// about must lead to the internet, and not into this network (Manager.dialer).
func (m *Manager) dialWeb(ctx context.Context, address string, typed bool) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	ws, res, err := websocket.Dial(ctx, address+WebPath, &websocket.DialOptions{ //nolint:bodyclose // it leaves none to close
		Subprotocols: []string{webProtocol}, CompressionMode: websocket.CompressionDisabled,
		HTTPClient: &http.Client{
			// A proxy in the environment isn't for this, and neither is wherever the other
			// side would send us instead.
			Transport: &http.Transport{
				DialContext: m.dialer(typed).DialContext, DisableKeepAlives: true, TLSHandshakeTimeout: handshakeTimeout,
				TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, RootCAs: m.roots},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	})
	if err != nil {
		reason := ReasonUnreachable
		var bad *tls.CertificateVerificationError
		switch {
		case errors.As(err, &bad):
			reason = ReasonCertificate
		case res == nil || res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests: // what a proxy says when nobody is behind it
		case res.StatusCode == http.StatusUpgradeRequired:
			reason = ReasonNoWebSocket
		default:
			reason = ReasonNotOnScreen
		}
		return nil, &dialError{reason, err}
	}
	if ws.Subprotocol() != webProtocol {
		_ = ws.CloseNow()
		return nil, &dialError{ReasonNotOnScreen, errProtocol}
	}
	return newWebConn(ws, nil), nil
}

// ServeWeb takes a connection at WebPath, from a caller at an address, and returns when it
// has ended. What happens on it is the same as on the link port, and so are the limits.
func (m *Manager) ServeWeb(w http.ResponseWriter, r *http.Request, from netip.Addr) {
	m.mu.Lock()
	ctx := m.way
	m.mu.Unlock()
	if ctx == nil {
		http.NotFound(w, r)
		return
	}
	if !webRequest(w, r) {
		return
	}
	done, ok := m.limit.start(from, m.known(from), time.Now())
	if !ok {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "too many connections", http.StatusTooManyRequests)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{webProtocol}, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		done()
		return // it has answered
	}
	c := newWebConn(ws, net.TCPAddrFromAddrPort(netip.AddrPortFrom(from, 0)))
	defer c.Close()
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	if ws.Subprotocol() != webProtocol {
		done()
		return
	}
	m.shake(ctx, c, from, done)
	<-c.closed
}

// setWay lets others in through the web address, or no longer, in line with the settings:
// only while it is among the addresses that the admin gives them. Those who came in that way
// are hung up on when it ends. m.mu is held.
func (m *Manager) setWay(set Settings) {
	on := m.ctx != nil && set.Enabled && set.Accept && slices.ContainsFunc(set.Addresses, func(a string) bool {
		n, err := NormalizeAddress(a)
		return err == nil && IsWebAddress(n)
	})
	switch {
	case on && m.way == nil:
		m.way, m.wayOff = context.WithCancel(m.ctx)
	case !on && m.way != nil:
		m.wayOff()
		m.way, m.wayOff = nil, nil
	}
}

// webRequest reports whether a request at WebPath is one for a connection. If it isn't, it
// has answered.
func webRequest(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.Header.Get("Origin") != "": // a browser says where it comes from, and has no business here
		http.NotFound(w, r)
	case !strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		// Most often a proxy in front that keeps this header to itself. The other server
		// tells its admin.
		w.Header().Set("Upgrade", "websocket")
		http.Error(w, "this address is for WebSocket connections", http.StatusUpgradeRequired)
	default:
		return true
	}
	return false
}

var errNoCaller = errors.New("link: no caller's address")

// callerOf is who made a request. The router has put the address there that proxies in front
// of this server vouch for.
func callerOf(r *http.Request) (netip.Addr, error) {
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().Unmap(), nil
	}
	if a, err := netip.ParseAddr(trimBrackets(r.RemoteAddr)); err == nil {
		return a.Unmap(), nil
	}
	return netip.Addr{}, errNoCaller
}
