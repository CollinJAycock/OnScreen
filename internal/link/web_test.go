package link

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/redis/go-redis/v9"
)

// front is a proxy as many have in front of their server, Cloudflare's for example: it ends
// the outer TLS connection, sees all that is in it, and makes another to the server.
type front struct {
	*httptest.Server
	mu     sync.Mutex
	seen   bytes.Buffer
	open   int
	served int
	down   bool
	cut    []io.Closer
}

type tapped struct {
	io.ReadWriteCloser
	f *front
}

func (t tapped) Read(b []byte) (int, error) {
	n, err := t.ReadWriteCloser.Read(b)
	t.f.see(b[:n])
	return n, err
}

func (t tapped) Write(b []byte) (int, error) { t.f.see(b); return t.ReadWriteCloser.Write(b) }

func (f *front) see(b []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.seen.Len() < 8<<20 {
		f.seen.Write(b)
	}
}

func (f *front) count() (open, served int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.open, f.served
}

func (f *front) hangUp() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cut {
		_ = c.Close()
	}
	f.cut = nil
}

// inFront puts one in front of a server, whose web address it becomes. serve is what that
// answers with.
func inFront(t *testing.T, serve http.HandlerFunc) *front {
	t.Helper()
	f := &front{}
	behind := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.open++
		f.served++
		f.mu.Unlock()
		defer func() { f.mu.Lock(); f.open--; f.mu.Unlock() }()
		if r.URL.Path != WebPath {
			t.Errorf("asked for %s", r.URL)
		}
		serve(w, r)
	}))
	// The real server ends every answer after a minute. A link lasts for weeks.
	behind.Config.WriteTimeout, behind.Config.ReadTimeout = 300*time.Millisecond, 300*time.Millisecond
	behind.Start()
	to, _ := url.Parse(behind.URL)
	proxy := httputil.NewSingleHostReverseProxy(to)
	proxy.ErrorLog = nil
	proxy.ModifyResponse = func(res *http.Response) error {
		if rw, ok := res.Body.(io.ReadWriteCloser); ok {
			f.mu.Lock()
			f.cut = append(f.cut, rw)
			f.mu.Unlock()
			res.Body = tapped{rw, f}
		}
		return nil
	}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		down := f.down
		f.mu.Unlock()
		if down {
			http.Error(w, "nobody is there", http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		f.hangUp()
		f.CloseClientConnections()
		f.Close()
		behind.CloseClientConnections()
		behind.Close()
	})
	return f
}

func (h *home) serveWeb(w http.ResponseWriter, r *http.Request) {
	from, err := callerOf(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h.ServeWeb(w, r, from)
}

// trust has a server take a proxy's certificate for one of the internet's.
func (h *home) trust(f *front) {
	h.roots = f.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
}

// behindAProxy makes two linked servers. The first can only be reached at its web address.
func behindAProxy(t *testing.T) (a, b *home, f *front) {
	t.Helper()
	a, b = newHome(t, "Kim's films", true), newHome(t, "B", false)
	f = inFront(t, a.serveWeb)
	a.set.Addresses = []string{f.URL}
	b.trust(f)
	link(a, b)
	return a, b, f
}

// Two servers are linked through one's web address, both ways and for a long time, and what
// is on the way doesn't see what they say.
func TestWeb_ThroughAProxy(t *testing.T) {
	a, b, f := behindAProxy(t)
	film := make([]byte, 12<<20)
	_, _ = rand.Read(film)
	a.cfg.Serve = func(Peer) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Title", "a film nobody else knows of")
			_, _ = w.Write(film)
		})
	}
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
	st := b.Status(t.Context()).Peers[0]
	if st.Address != f.URL || !st.Outbound {
		t.Errorf("it is connected to %q", st.Address)
	}
	if err := ask(t, a, b); err != nil {
		t.Errorf("the one behind the proxy asks: %v", err)
	}
	began := time.Now()
	res, err := b.Do(t.Context(), b.store.only(t).ID, http.MethodGet, "/a/film", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := sha256.New()
	n, err := io.Copy(got, res.Body)
	_ = res.Body.Close()
	if want := sha256.Sum256(film); err != nil || !bytes.Equal(got.Sum(nil), want[:]) {
		t.Errorf("%d bytes, %v", n, err)
	}
	t.Logf("12 MB in %s", time.Since(began).Round(time.Millisecond))
	time.Sleep(time.Second) // longer than any answer of that server may take
	if open, _ := f.count(); open != 2 {
		t.Errorf("%d connections are open", open)
	}
	if err := ask(t, b, a); err != nil {
		t.Errorf("after a while: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, secret := range []string{"Kim's films", "a film nobody", "HTTP/2.0", "/a/film", "v-test", string(film[1000:1016])} {
		if bytes.Contains(f.seen.Bytes(), []byte(secret)) {
			t.Errorf("the proxy sees %q", secret)
		}
	}
	if f.seen.Len() < 1<<20 {
		t.Errorf("the proxy saw only %d bytes: this test proves nothing", f.seen.Len())
	}
}

// An invite carries the web address, and the other server uses it.
func TestWeb_Invite(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	f := inFront(t, a.serveWeb)
	a.set.Addresses = []string{f.URL}
	b.trust(f)
	a.run(t)
	b.run(t)
	text := a.invite(t)
	code, _ := ParseCode(text)
	if len(code.Addresses) != 1 || code.Addresses[0] != f.URL {
		t.Fatalf("the code says %v", code.Addresses)
	}
	if got, err := b.use(t, text); err != nil || got.ReplyCode != "" {
		t.Fatalf("%+v, %v", got, err)
	}
	if err := a.store.setStatus(a.store.only(t).ID, StatusActive); err != nil {
		t.Fatal(err)
	}
	a.Kick()
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
	// The other one also finds that this address works.
	eventually(t, "tested", func() bool {
		p := a.Status(t.Context()).Port
		return p.Checked && p.Open && p.Address == f.URL
	})
}

// The connection breaks, or the proxy is gone for a while: it comes back by itself, and
// nothing of the old one is left.
func TestWeb_ComesBack(t *testing.T) {
	a, b, f := behindAProxy(t)
	a.run(t)
	b.run(t)
	linked := func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) }
	eventually(t, "linked", linked)
	f.hangUp()
	eventually(t, "it is noticed", func() bool { _, served := f.count(); return served > 2 })
	eventually(t, "linked again", linked)
	f.mu.Lock()
	f.down = true
	f.mu.Unlock()
	f.hangUp()
	eventually(t, "it says why", func() bool {
		p := b.Status(t.Context()).Peers[0]
		return !p.Connected && p.Problem == ReasonUnreachable
	})
	f.mu.Lock()
	f.down = false
	f.mu.Unlock()
	eventually(t, "linked once more", linked)
	eventually(t, "only what is needed is open", func() bool { open, _ := f.count(); return open == 2 })
	b.stop()
	eventually(t, "nothing is left", func() bool { open, _ := f.count(); return open == 0 })
}

// Whatever else is at an address, the admin is told what it is.
func TestWeb_WhatIsThere(t *testing.T) {
	a, b, other := newHome(t, "A", true), newHome(t, "B", false), newHome(t, "C", true)
	other.set.Addresses = []string{"https://other.example.net"}
	other.run(t)
	eventually(t, "it is open", func() bool { return other.Status(t.Context()).Listening })
	for name, c := range map[string]struct {
		serve http.HandlerFunc
		want  string
	}{
		"a web page":          {func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }, ReasonNotOnScreen},
		"nothing of the kind": {http.NotFound, ReasonNotOnScreen},
		"it sends us on": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1/admin", http.StatusFound)
		}, ReasonNotOnScreen},
		"a proxy, and nothing": {func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "", http.StatusBadGateway) }, ReasonUnreachable},
		"another OnScreen":     {other.serveWeb, ReasonWrongServer},
		"a proxy that keeps the header to itself": {func(w http.ResponseWriter, r *http.Request) {
			r.Header.Del("Upgrade")
			r.Header.Del("Connection")
			other.serveWeb(w, r)
		}, ReasonNoWebSocket},
		"it isn't open there": {newHome(t, "D", true).serveWeb, ReasonNotOnScreen},
		"another WebSocket": {func(w http.ResponseWriter, r *http.Request) {
			if c, err := websocket.Accept(w, r, nil); err == nil {
				_ = c.CloseNow()
			}
		}, ReasonNotOnScreen},
	} {
		f := inFront(t, c.serve)
		b.trust(f)
		if _, err := b.dialPeer(t.Context(), f.URL, true, a.Fingerprint(), protoForward); reasonOf(err) != c.want {
			t.Errorf("%s: %v, want %s", name, err, c.want)
		}
	}
	// Nobody vouches for this one's certificate.
	f := inFront(t, a.serveWeb)
	b.roots = nil
	if _, err := b.dialPeer(t.Context(), f.URL, true, a.Fingerprint(), protoForward); reasonOf(err) != ReasonCertificate {
		t.Errorf("a certificate that nobody knows: %v", err)
	}
}

// Strangers get no further than on the link port.
func TestWeb_Strangers(t *testing.T) {
	a := newHome(t, "A", true)
	f := inFront(t, a.serveWeb)
	a.set.Addresses = []string{f.URL}
	client := f.Client()
	get := func(h http.Header) int {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.URL+WebPath, nil)
		req.Header = h
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	upgrade := func() http.Header {
		return http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {"dGhlIHNhbXBsZSBub25jZQ=="}, "Sec-Websocket-Protocol": {webProtocol}}
	}
	if code := get(upgrade()); code != 404 {
		t.Errorf("before it runs: %d", code)
	}
	a.run(t)
	eventually(t, "it is open", func() bool { return a.Status(t.Context()).Listening })
	if code := get(http.Header{}); code != 426 {
		t.Errorf("a page: %d", code)
	}
	h := upgrade()
	h.Set("Origin", f.URL)
	if code := get(h); code != 404 {
		t.Errorf("a browser: %d", code)
	}
	dial := func() (*websocket.Conn, error) {
		c, _, err := websocket.Dial(t.Context(), f.URL+WebPath, &websocket.DialOptions{HTTPClient: client, Subprotocols: []string{webProtocol}}) //nolint:bodyclose // it has none
		return c, err
	}
	// Whoever proves no key, or one that isn't linked, is hung up on without a word.
	c, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	raw := websocket.NetConn(t.Context(), c, websocket.MessageBinary)
	_, _ = raw.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
	if b, _ := io.ReadAll(raw); len(b) > 100 || bytes.Contains(b, []byte("HTTP")) {
		t.Errorf("no TLS: %q", b)
	}
	stranger, _ := NewIdentity()
	if c, err = dial(); err != nil {
		t.Fatal(err)
	}
	s := tls.Client(websocket.NetConn(t.Context(), c, websocket.MessageBinary), dialTLS(stranger, a.Fingerprint(), protoForward))
	_ = s.HandshakeContext(t.Context())
	if n, err := s.Read(make([]byte, 1)); err == nil || n > 0 {
		t.Error("a stranger is let in")
	}
	// Each address may try so often.
	refused := 0
	for range 400 {
		if code := get(upgrade()); code == http.StatusTooManyRequests {
			refused++
		}
	}
	if refused == 0 {
		t.Error("anybody can try as often as they like")
	}
	eventually(t, "nothing is left of them", func() bool { open, _ := f.count(); return open == 0 })
}

// It is open only while the admin gives others that address, and whoever is connected
// through it has to go when that ends. The port isn't touched by it.
func TestWeb_TakenAway(t *testing.T) {
	a, b, f := behindAProxy(t)
	nowhere := freeAddr(t) // through the port they would find each other again, as they should
	a.run(t)
	b.run(t)
	linked := func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) }
	change := func(set func(*Settings)) {
		a.mu.Lock()
		set(&a.set)
		a.mu.Unlock()
		a.Kick()
	}
	for name, off := range map[string]func(*Settings){
		"nobody may connect": func(s *Settings) { s.Accept = false },
		"it is off":          func(s *Settings) { s.Enabled = false },
		"the box is cleared": func(s *Settings) { s.Addresses = []string{nowhere} },
	} {
		change(func(s *Settings) { *s = Settings{Enabled: true, Accept: true, Addresses: []string{f.URL}} })
		eventually(t, "linked", linked)
		change(off)
		eventually(t, name, func() bool { open, _ := f.count(); return open == 0 && !b.up(a.Fingerprint()) })
		_, before := f.count()
		eventually(t, name+": it is refused", func() bool {
			_, now := f.count()
			return now > before && b.Status(t.Context()).Peers[0].Problem == ReasonNotOnScreen
		})
	}
}

// A port that has been opened since is used the next time they connect, though the web
// address worked last.
func TestWeb_ThePortComesFirst(t *testing.T) {
	a, b, f := behindAProxy(t)
	a.run(t)
	b.run(t)
	at := func() string { return b.Status(t.Context()).Peers[0].Address }
	eventually(t, "through the web address", func() bool { return a.up(b.Fingerprint()) && at() == f.URL && b.store.only(t).LastAddress == f.URL })
	a.mu.Lock()
	a.set.Addresses = []string{f.URL, a.cfg.ListenAddr}
	a.mu.Unlock()
	a.Kick()
	eventually(t, "it is told", func() bool { return len(b.store.only(t).Learned) == 2 })
	f.hangUp()
	eventually(t, "directly", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) && at() == a.cfg.ListenAddr })

	got := candidates(Peer{Addresses: []string{"https://b", "c:1"}, Learned: []string{"https://a", "d:1", "e:1"}, LastAddress: "https://a"})
	var order []string
	for _, c := range got {
		order = append(order, c.address)
	}
	if s := strings.Join(order, " "); s != "c:1 d:1 e:1 https://a https://b" {
		t.Error(s)
	}
}

// slowStore is what the nodes have in common, a moment away or gone.
type slowStore struct {
	memory
	fail error
}

func (s *slowStore) Get(ctx context.Context, key string) (string, error) {
	if s.fail != nil {
		return "", s.fail
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.memory.Get(ctx, key)
}

// Whoever asks and hangs up doesn't keep a node from finding the one with the links.
func TestWeb_HangingUpOnANode(t *testing.T) {
	kv := &slowStore{memory: memory{m: map[string]string{relayKey: "http://first"}}}
	now := time.Now()
	r := NewRelay(&holds{}, kv, "secret", func() string { return "http://second" })
	r.now = func() time.Time { return now }
	gone, stop := context.WithCancel(t.Context())
	stop()
	r.Connect(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, WebPath, nil).WithContext(gone))
	if got := r.find(t.Context()); got != "http://first" {
		t.Errorf("after a stranger hung up: %q", got)
	}
	now, kv.fail = now.Add(relayFor), errors.New("no route to host")
	if got := r.find(t.Context()); got != "http://first" {
		t.Errorf("while the store can't be asked: %q", got)
	}
	now, kv.fail = now.Add(relayFor), redis.Nil
	if got := r.find(t.Context()); got != "" {
		t.Errorf("when there is none: %q", got)
	}
}

// The web address of a cluster leads to a node that doesn't hold the links.
func TestWeb_ToAnyNode(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	kv := &memory{m: map[string]string{}}
	var first *Relay
	one := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case RelayWebPath:
			first.ServeConnect(w, r)
		default:
			t.Errorf("the first node is asked for %s", r.URL)
		}
	}))
	defer func() { one.CloseClientConnections(); one.Close() }()
	first = NewRelay(a, kv, "secret", func() string { return one.URL })
	second := NewRelay(&holds{}, kv, "secret", func() string { return "http://second" })
	f := inFront(t, second.Connect)
	a.set.Addresses = []string{f.URL}
	b.trust(f)
	link(a, b)
	a.run(t)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	first.Run(ctx)
	b.run(t)
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
	if err := ask(t, a, b); err != nil {
		t.Error(err)
	}
	// Only its own nodes may pass connections on, and say where they are from.
	for what, h := range map[string]http.Header{
		"unsigned": {headerRelayPath: {relayConnect + "203.0.113.7"}},
		"another":  {headerRelayPath: {relayConnect + "203.0.113.7"}, headerRelaySigned: {"1.ab"}},
	} {
		req := httptest.NewRequest(http.MethodGet, RelayWebPath, nil)
		for k, v := range h {
			req.Header[http.CanonicalHeaderKey(k)] = v
		}
		rec := httptest.NewRecorder()
		if first.ServeConnect(rec, req); rec.Code != 404 {
			t.Errorf("%s: %d", what, rec.Code)
		}
	}
	b.stop()
	eventually(t, "nothing is left", func() bool { open, _ := f.count(); return open == 0 })
}

// A server tells others its direct addresses first.
func TestWeb_DirectAddressesFirst(t *testing.T) {
	h := newHome(t, "A", true)
	set := Settings{Enabled: true, Accept: true, Addresses: []string{"https://films.example.net/", "home.example.net", "https://films.example.net"}, Port: 7400}
	if got := h.ownAddresses(t.Context(), set); strings.Join(got, " ") != "home.example.net:7400 https://films.example.net" {
		t.Errorf("%v", got)
	}
	if AddressHost("https://films.example.net:8443") != "films.example.net" || AddressHost("[2001:db8::7]:7369") != "2001:db8::7" {
		t.Error("the host of an address")
	}
}

// A connection where nobody answers any more is given up at once, however it was made.
func TestWeb_HangingUpDoesNotWait(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan *websocket.Conn, 1)
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			accepted <- c // and never reads
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	c, _, err := websocket.Dial(t.Context(), "http://"+ln.Addr().String(), nil) //nolint:bodyclose // it has none
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = (<-accepted).CloseNow() }()
	w := newWebConn(c, nil)
	began := time.Now()
	_ = w.Close()
	if _, err := w.Write([]byte("x")); err == nil || time.Since(began) > time.Second {
		t.Errorf("%v after %s", err, time.Since(began))
	}
}
