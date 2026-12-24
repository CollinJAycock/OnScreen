package link

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ── A store in memory ────────────────────────────────────────────────────────

type memInvite struct {
	hash    []byte
	expires time.Time
	by      Fingerprint
}

type memStore struct {
	mu      sync.Mutex
	peers   map[uuid.UUID]Peer
	invites map[uuid.UUID]*memInvite
}

func newMemStore() *memStore {
	return &memStore{peers: map[uuid.UUID]Peer{}, invites: map[uuid.UUID]*memInvite{}}
}

func (s *memStore) Peers(context.Context) ([]Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Peer
	for _, p := range s.peers {
		out = append(out, p)
	}
	return out, nil
}

func (s *memStore) HasOpenInvite(_ context.Context, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, i := range s.invites {
		if i.by.IsZero() && now.Before(i.expires) {
			return true, nil
		}
	}
	return false, nil
}

func (s *memStore) save(p Peer) Peer {
	for id, o := range s.peers {
		if o.Fingerprint == p.Fingerprint {
			p.ID = id
			if o.Status == StatusActive || (o.Status != StatusEnded && o.Status != p.Status) {
				p.Status = StatusActive // both sides have agreed
			}
			s.peers[id] = p
			return p
		}
	}
	p.ID = uuid.New()
	s.peers[p.ID] = p
	return p
}

func (s *memStore) SavePeer(_ context.Context, p Peer) (Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.save(p), nil
}

func (s *memStore) ClaimInvite(_ context.Context, id uuid.UUID, secret Secret, p Peer, now time.Time) (Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.invites[id]
	if i == nil || !secret.Matches(i.hash) || now.After(i.expires) || (!i.by.IsZero() && i.by != p.Fingerprint) {
		return Peer{}, ErrInviteInvalid
	}
	i.by = p.Fingerprint
	p.Status = StatusAwaitingApproval
	return s.save(p), nil
}

func (s *memStore) RecordSeen(_ context.Context, id uuid.UUID, seen Seen) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.peers[id]; ok {
		p.Name, p.Version, p.Learned, p.LastSeen = seen.Name, seen.Version, seen.Learned, seen.At
		if seen.LastAddress != "" {
			p.LastAddress = seen.LastAddress
		}
		s.peers[id] = p
	}
	return nil
}

func (s *memStore) setStatus(id uuid.UUID, st string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		return ErrNotFound
	}
	p.Status = st
	s.peers[id] = p
	return nil
}

func (s *memStore) Activate(_ context.Context, id uuid.UUID) error {
	return s.setStatus(id, StatusActive)
}
func (s *memStore) End(_ context.Context, id uuid.UUID) error { return s.setStatus(id, StatusEnded) }

func (s *memStore) remove(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.peers, id)
}

func (s *memStore) only(t *testing.T) Peer {
	t.Helper()
	ps, _ := s.Peers(context.Background())
	if len(ps) != 1 {
		t.Fatalf("have %d peers, want 1: %+v", len(ps), ps)
	}
	return ps[0]
}

// ── A test home ──────────────────────────────────────────────────────────────

type home struct {
	*Manager
	store *memStore
	mu    sync.Mutex
	set   Settings
	stop  func()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// newHome builds a server. open says whether others can reach it. Loopback
// stands in for the internet, so the address rules are switched off here and
// tested on their own.
func newHome(t *testing.T, name string, open bool) *home {
	t.Helper()
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return homeWith(t, name, open, id, newMemStore())
}

func homeWith(t *testing.T, name string, open bool, id *Identity, st *memStore) *home {
	t.Helper()
	h := &home{store: st, set: Settings{Enabled: true, Accept: open}}
	addr := freeAddr(t)
	if open {
		h.set.Addresses = []string{addr}
	}
	h.Manager = New(Config{
		Identity: id, Store: st, Version: "v-test", ListenAddr: addr, Logger: quiet,
		Settings: func(context.Context) Settings { h.mu.Lock(); defer h.mu.Unlock(); return h.set },
		Name:     func(context.Context) string { return name },
	})
	h.t = timing{poll: 100 * time.Millisecond, retryMin: 20 * time.Millisecond, retryMax: 200 * time.Millisecond, refresh: 150 * time.Millisecond, checkEvery: time.Hour}
	h.dialer = func(bool) *net.Dialer { return &net.Dialer{Timeout: time.Second} }
	h.local6 = func() []netip.Addr { return nil }
	h.usable = func(in []string) []string {
		var out []string
		for _, a := range in {
			if n, err := NormalizeAddress(a); err == nil && !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
		return out
	}
	return h
}

func (h *home) run(t *testing.T) *home {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	h.stop = func() { cancel(); <-done }
	t.Cleanup(h.stop)
	return h
}

func (h *home) invite(t *testing.T) string {
	t.Helper()
	s, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	id, exp := uuid.New(), time.Now().Add(InviteTTL)
	h.store.mu.Lock()
	h.store.invites[id] = &memInvite{hash: s.Hash(), expires: exp}
	h.store.mu.Unlock()
	return h.Invite(context.Background(), id, s, exp)
}

func (h *home) use(t *testing.T, text string) (Accepted, error) {
	t.Helper()
	code, err := ParseCode(text)
	if err != nil {
		t.Fatalf("parse code: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.Accept(ctx, code, "")
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}

func (h *home) up(fp Fingerprint) bool {
	p := h.peer(fp)
	return p != nil && p.connected()
}

// link pairs two homes directly in their stores.
func link(a, b *home) {
	pa, pb := Peer{Name: "a", Fingerprint: a.Fingerprint(), Status: StatusActive}, Peer{Name: "b", Fingerprint: b.Fingerprint(), Status: StatusActive}
	if a.set.Accept {
		pa.Addresses = a.set.Addresses
	}
	if b.set.Accept {
		pb.Addresses = b.set.Addresses
	}
	_, _ = a.store.SavePeer(context.Background(), pb)
	_, _ = b.store.SavePeer(context.Background(), pa)
}

func ask(t *testing.T, from, to *home) error {
	t.Helper()
	p := from.peer(to.Fingerprint())
	if p == nil {
		return errors.New("no peer")
	}
	c := p.outgoing()
	if c == nil {
		return errors.New("no connection")
	}
	var h hello
	return call(context.Background(), c, pathHello, from.hello(context.Background(), c), &h)
}

// ── Connecting ───────────────────────────────────────────────────────────────

func TestLink_OneOpenPortIsEnough(t *testing.T) {
	for name, open := range map[string][2]bool{"a open": {true, false}, "b open": {false, true}, "both open": {true, true}} {
		t.Run(name, func(t *testing.T) {
			a, b := newHome(t, "A", open[0]), newHome(t, "B", open[1])
			link(a, b)
			a.run(t)
			b.run(t)
			eventually(t, "both linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
			// Requests flow both ways, whoever dialled.
			eventually(t, "A asks B", func() bool { return ask(t, a, b) == nil })
			eventually(t, "B asks A", func() bool { return ask(t, b, a) == nil })
		})
	}
}

func TestLink_NeitherOpenSaysWhy(t *testing.T) {
	a, b := newHome(t, "A", false), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "a reason", func() bool {
		st := a.Status(t.Context())
		return len(st.Peers) == 1 && !st.Peers[0].Connected && st.Peers[0].Problem == ReasonNoAddress
	})
}

func TestLink_BothDialAtOnceKeepsOneConnectionEachWay(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", true)
	link(a, b)
	a.run(t)
	b.run(t)
	settled := func(h, o *home) bool {
		p := h.peer(o.Fingerprint())
		if p == nil {
			return false
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		in, out := 0, 0
		for _, c := range p.conns {
			if c.out {
				out++
			} else {
				in++
			}
		}
		return in == 1 && out == 1
	}
	eventually(t, "one each way", func() bool { return settled(a, b) && settled(b, a) })
	time.Sleep(500 * time.Millisecond)
	if !settled(a, b) || !settled(b, a) {
		t.Fatal("connections keep replacing each other")
	}
	pa, pb := a.peer(b.Fingerprint()), b.peer(a.Fingerprint())
	if !pa.outgoing().alive() || !pb.outgoing().alive() {
		t.Fatal("a settled link isn't alive")
	}
}

func TestLink_ComesBackOnANewAddress(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", true)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })

	// B moves: same key, new address, and nobody tells A.
	b.stop()
	eventually(t, "A notices", func() bool { return !a.up(b.Fingerprint()) })
	moved := homeWith(t, "B", true, b.id, b.store).run(t)
	if moved.set.Addresses[0] == b.set.Addresses[0] {
		t.Skip("got the same port")
	}
	eventually(t, "linked again", func() bool { return a.up(b.Fingerprint()) && moved.up(a.Fingerprint()) })
	eventually(t, "A learned the new address", func() bool {
		return slices.Contains(a.store.only(t).Learned, moved.set.Addresses[0])
	})
}

func TestLink_UnlinkEndsBothSides(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
	a.store.remove(a.store.only(t).ID)
	a.Kick()
	eventually(t, "B is told", func() bool { return b.store.only(t).Status == StatusEnded })
	eventually(t, "B stops", func() bool { return b.peer(a.Fingerprint()) == nil })
	if a.peer(b.Fingerprint()) != nil {
		t.Fatal("A still has the peer")
	}
}

func TestLink_TurningOffClosesThePort(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return b.up(a.Fingerprint()) })
	addr := a.set.Addresses[0]
	a.mu.Lock()
	a.set.Enabled = false
	a.mu.Unlock()
	a.Kick()
	eventually(t, "port closed", func() bool {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
	eventually(t, "B notices", func() bool { return !b.up(a.Fingerprint()) })
}

func TestLink_PortIsTestedByTheOtherServer(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "open port reported", func() bool { p := a.Status(t.Context()).Port; return p.Checked && p.Open && p.By == "B" })

	// The admin adds a name that leads nowhere, then takes it out again.
	good := a.set.Addresses[0]
	for _, want := range []bool{false, true} {
		a.mu.Lock()
		if a.set.Addresses = []string{good}; !want {
			a.set.Addresses = []string{freeAddr(t)}
		}
		a.mu.Unlock()
		a.Kick()
		eventually(t, "tested again after a change", func() bool {
			p := a.Status(t.Context()).Port
			return p.Checked && p.Open == want
		})
	}

	c, d := newHome(t, "C", true), newHome(t, "D", true)
	link(c, d)
	c.mu.Lock()
	c.set.Addresses = []string{freeAddr(t)} // a port rule that points nowhere
	c.mu.Unlock()
	c.run(t)
	d.run(t)
	eventually(t, "closed port reported", func() bool { p := c.Status(t.Context()).Port; return p.Checked && !p.Open })
}

func TestLink_TwoCopiesOfAServerAreReported(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) })
	homeWith(t, "B", false, b.id, b.store).run(t) // the same key again
	eventually(t, "reported", func() bool {
		st := a.Status(t.Context())
		return len(st.Peers) == 1 && st.Peers[0].Problem == ReasonDuplicate
	})
	time.Sleep(300 * time.Millisecond)
	if st := a.Status(t.Context()); st.Peers[0].Problem != ReasonDuplicate {
		t.Error("the warning disappeared as soon as one of them connected")
	}
}

// ── Pairing ──────────────────────────────────────────────────────────────────

func TestPair_InviteThenApprove(t *testing.T) {
	a, b := newHome(t, "Sam's server", true).run(t), newHome(t, "Kim's server", false).run(t)
	eventually(t, "listening", func() bool { return a.Status(t.Context()).Listening })
	res, err := b.use(t, a.invite(t))
	if err != nil {
		t.Fatal(err)
	}
	if res.ReplyCode != "" || res.Peer.Name != "Sam's server" || res.Peer.Status != StatusAwaitingPeer {
		t.Fatalf("unexpected result: %+v", res)
	}
	got := a.store.only(t)
	if got.Status != StatusAwaitingApproval || got.Name != "Kim's server" || got.Fingerprint != b.Fingerprint() {
		t.Fatalf("A recorded %+v", got)
	}
	// Nothing connects before the approval.
	time.Sleep(300 * time.Millisecond)
	if b.up(a.Fingerprint()) || a.peer(b.Fingerprint()) != nil {
		t.Fatal("linked before approval")
	}
	if st := b.Status(t.Context()); st.Peers[0].Problem != ReasonRefused {
		t.Fatalf("problem = %q, want %q", st.Peers[0].Problem, ReasonRefused)
	}
	if err := a.store.Activate(context.Background(), got.ID); err != nil {
		t.Fatal(err)
	}
	a.Kick()
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
	eventually(t, "B marks it active", func() bool { return b.store.only(t).Status == StatusActive })
}

func TestPair_ReplyCodeWhenTheInviterIsClosed(t *testing.T) {
	// The invite comes from the home with no open port.
	a, b := newHome(t, "A", false).run(t), newHome(t, "B", true).run(t)
	res, err := b.use(t, a.invite(t))
	if err != nil {
		t.Fatal(err)
	}
	if res.ReplyCode == "" {
		t.Fatalf("no reply code: %+v", res)
	}
	back, err := a.use(t, res.ReplyCode)
	if err != nil {
		t.Fatal(err)
	}
	if back.Peer.Status != StatusActive {
		t.Fatalf("status = %s", back.Peer.Status)
	}
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
	eventually(t, "B marks it active", func() bool { return b.store.only(t).Status == StatusActive })
}

func TestPair_NeitherReachable(t *testing.T) {
	a, b := newHome(t, "A", false).run(t), newHome(t, "B", false).run(t)
	res, err := b.use(t, a.invite(t))
	if !errors.Is(err, ErrNoWayIn) || res.Problem != ReasonNoAddress {
		t.Fatalf("err = %v, res = %+v", err, res)
	}
	if ps, _ := b.store.Peers(context.Background()); len(ps) != 0 {
		t.Fatal("a failed invite left a link behind")
	}
}

func TestPair_BothUseEachOthersInvite(t *testing.T) {
	a, b := newHome(t, "A", true).run(t), newHome(t, "B", true).run(t)
	eventually(t, "listening", func() bool {
		return a.Status(t.Context()).Listening && b.Status(t.Context()).Listening
	})
	if _, err := b.use(t, a.invite(t)); err != nil {
		t.Fatal(err)
	}
	// A's admin, instead of approving, uses a code from B.
	res, err := a.use(t, b.invite(t))
	if err != nil {
		t.Fatal(err)
	}
	if res.Peer.Status != StatusActive {
		t.Fatalf("status = %s", res.Peer.Status)
	}
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
}

func TestPair_ADeadAddressDoesNotHoldItUp(t *testing.T) {
	a, b := newHome(t, "A", true).run(t), newHome(t, "B", false).run(t)
	eventually(t, "listening", func() bool { return a.Status(t.Context()).Listening })
	// Accepts connections and never says a word.
	mute, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer mute.Close()
	code, _ := ParseCode(a.invite(t))
	code.Addresses = []string{mute.Addr().String(), freeAddr(t), a.set.Addresses[0]}
	start := time.Now()
	if _, err := b.Accept(t.Context(), code, ""); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestPair_InviteWorksOnce(t *testing.T) {
	a := newHome(t, "A", true).run(t)
	eventually(t, "listening", func() bool { return a.Status(t.Context()).Listening })
	text := a.invite(t)
	b, c := newHome(t, "B", false).run(t), newHome(t, "C", false).run(t)
	if _, err := b.use(t, text); err != nil {
		t.Fatal(err)
	}
	if _, err := c.use(t, text); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("second server: err = %v, want ErrInviteInvalid", err)
	}
	if got := a.store.only(t); got.Fingerprint != b.Fingerprint() {
		t.Fatal("the second server replaced the first")
	}
}

func TestPair_Refusals(t *testing.T) {
	a, b := newHome(t, "A", true).run(t), newHome(t, "B", false).run(t)
	eventually(t, "listening", func() bool { return a.Status(t.Context()).Listening })
	text := a.invite(t)
	code, _ := ParseCode(text)

	if _, err := a.use(t, text); !errors.Is(err, ErrCodeSelf) {
		t.Errorf("own invite: %v", err)
	}
	old := code
	old.Expires = time.Now().Add(-time.Minute)
	if _, err := b.Accept(context.Background(), old, ""); !errors.Is(err, ErrCodeExpired) {
		t.Errorf("expired: %v", err)
	}
	wrong := code
	wrong.Secret[0] ^= 1
	if _, err := b.Accept(context.Background(), wrong, ""); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("wrong secret: %v", err)
	}
	// The invite names another key: whoever answers there gets no secret.
	impostor := code
	impostor.Fingerprint[0] ^= 1
	if res, err := b.Accept(context.Background(), impostor, ""); !errors.Is(err, ErrNoWayIn) || res.Problem != ReasonWrongServer {
		t.Errorf("impostor: %v %+v", err, res)
	}
	if ps, _ := a.store.Peers(context.Background()); len(ps) != 0 {
		t.Errorf("A recorded %d peers", len(ps))
	}
	b.mu.Lock()
	b.set.Enabled = false
	b.mu.Unlock()
	if _, err := b.use(t, text); !errors.Is(err, ErrDisabled) {
		t.Errorf("turned off: %v", err)
	}
}

// ── Who the port lets in ─────────────────────────────────────────────────────

func dialRaw(t *testing.T, addr string, c *tls.Config) error {
	t.Helper()
	c.InsecureSkipVerify = true
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, c)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Read(make([]byte, 1))
	return err
}

func TestPort_RefusesEveryoneElse(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	eventually(t, "listening", func() bool { return a.Status(t.Context()).Listening && a.peer(b.Fingerprint()) != nil })
	addr := a.set.Addresses[0]
	stranger, _ := NewIdentity()
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour)}
	edDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, edKey.Public(), edKey)
	if err != nil {
		t.Fatal(err)
	}
	edCert := tls.Certificate{Certificate: [][]byte{edDER}, PrivateKey: edKey}

	if err := dialRaw(t, addr, &tls.Config{Certificates: []tls.Certificate{b.id.cert}, NextProtos: []string{protoForward}}); err != nil {
		t.Fatalf("the paired key was refused, so the cases below prove nothing: %v", err)
	}
	for name, c := range map[string]*tls.Config{
		"a key that isn't paired":    {Certificates: []tls.Certificate{stranger.cert}, NextProtos: []string{protoForward}},
		"no key":                     {NextProtos: []string{protoForward}},
		"an Ed25519 key":             {Certificates: []tls.Certificate{edCert}, NextProtos: []string{protoForward}},
		"pairing with no invite":     {Certificates: []tls.Certificate{stranger.cert}, NextProtos: []string{protoPair}},
		"no protocol":                {Certificates: []tls.Certificate{b.id.cert}},
		"a web browser's protocol":   {Certificates: []tls.Certificate{b.id.cert}, NextProtos: []string{"h2", "http/1.1"}},
		"classical key agreement":    {Certificates: []tls.Certificate{b.id.cert}, NextProtos: []string{protoForward}, CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}},
		"TLS 1.2":                    {Certificates: []tls.Certificate{b.id.cert}, NextProtos: []string{protoForward}, MaxVersion: tls.VersionTLS12},
		"this server's own key back": {Certificates: []tls.Certificate{a.id.cert}, NextProtos: []string{protoForward}},
	} {
		if err := dialRaw(t, addr, c); err == nil {
			t.Errorf("%s: let in", name)
		} else if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
			t.Errorf("%s: left hanging instead of refused", name)
		}
	}
}

func TestPort_HandshakeIsPostQuantum(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return b.up(a.Fingerprint()) })
	cs := b.peer(a.Fingerprint()).outgoing().ConnectionState()
	if cs.Version != tls.VersionTLS13 || !slices.Contains(keyAgreement, cs.CurveID) {
		t.Fatalf("negotiated %s with %s", tls.VersionName(cs.Version), cs.CurveID)
	}
	if _, err := peerFingerprint(cs); err != nil {
		t.Fatal(err)
	}
}

func TestHandshakeLimiter(t *testing.T) {
	h, now := newHandshakeLimiter(), time.Now()
	home, next := netip.MustParseAddr("2001:db8:1:2::5"), netip.MustParseAddr("2001:db8:1:2:ffff::9")
	n := 0
	for i := range 40 {
		ip := home
		if i%2 == 1 {
			ip = next // the same home's /64
		}
		if done, ok := h.start(ip, now); ok {
			done()
			n++
		}
	}
	if n != 20 {
		t.Errorf("a burst let %d through, want 20", n)
	}
	if done, ok := h.start(netip.MustParseAddr("203.0.113.9"), now); !ok {
		t.Error("another address was held back too")
	} else {
		done()
	}
	stalled := 0
	for range 20 {
		if _, ok := h.start(netip.MustParseAddr("198.51.100.4"), now); ok {
			stalled++
		}
	}
	if stalled != maxHandshakesPerAddr {
		t.Errorf("one address holds %d handshakes open, want %d", stalled, maxHandshakesPerAddr)
	}
	if done, ok := h.start(home, now.Add(3*time.Second)); !ok {
		t.Error("still refused after waiting")
	} else {
		done()
	}
}

// ── Keys, codes, addresses ───────────────────────────────────────────────────

func TestIdentity_SurvivesStorage(t *testing.T) {
	a, _ := NewIdentity()
	b, err := LoadIdentity(a.Stored())
	if err != nil || a.Fingerprint != b.Fingerprint {
		t.Fatalf("%v: %s vs %s", err, a.Fingerprint, b.Fingerprint)
	}
	for _, bad := range []StoredIdentity{{}, {Type: "ed25519", Seed: a.Stored().Seed}, {Type: KeyTypeMLDSA65, Seed: "!"}, {Type: KeyTypeMLDSA65, Seed: "c2hvcnQ="}} {
		if _, err := LoadIdentity(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if d := a.Fingerprint.Display(); strings.ReplaceAll(d, " ", "") != a.Fingerprint.String() || len(strings.Fields(d)) != 16 {
		t.Errorf("display = %q", d)
	}
}

func TestCode_RoundTrip(t *testing.T) {
	s, _ := NewSecret()
	in := Code{Reply: true, InviteID: uuid.New(), Secret: s, Fingerprint: Fingerprint{1, 2, 3}, Expires: time.Now().Add(time.Hour).UTC().Truncate(time.Second),
		Name: "Sam's server", Addresses: []string{"home.example.net", "203.0.113.7:7400", "[2001:db8::7]:7369"}}
	text := in.Encode()
	if len(text) > 400 {
		t.Errorf("code is %d characters", len(text))
	}
	// As a messenger might wrap it, and with the prefix retyped.
	mangled := " OSL1-" + text[len(codePrefix):60] + "\r\n  " + text[60:] + "\n"
	out, err := ParseCode(mangled)
	if err != nil {
		t.Fatal(err)
	}
	if out.InviteID != in.InviteID || out.Secret != in.Secret || out.Fingerprint != in.Fingerprint || !out.Reply || !out.Expires.Equal(in.Expires) || out.Name != in.Name {
		t.Errorf("got %+v", out)
	}
	if !slices.Equal(out.Addresses, []string{"home.example.net:7369", "203.0.113.7:7400", "[2001:db8::7]:7369"}) {
		t.Errorf("addresses = %v", out.Addresses)
	}
	for name, bad := range map[string]string{"empty": "", "other text": "hello there", "cut short": text[:len(text)-5], "one letter changed": text[:40] + string(text[40]^1) + text[41:], "prefix only": codePrefix} {
		if _, err := ParseCode(bad); !errors.Is(err, ErrCodeInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func FuzzParseCode(f *testing.F) {
	s, _ := NewSecret()
	f.Add(Code{InviteID: uuid.New(), Secret: s, Name: "x", Addresses: []string{"a.example"}}.Encode())
	f.Add("osl1-AAAA")
	f.Fuzz(func(t *testing.T, text string) {
		if c, err := ParseCode(text); err == nil {
			if len(c.Addresses) > maxAddresses || len([]rune(c.Name)) > maxNameLen {
				t.Fatalf("limits not kept: %+v", c)
			}
		}
	})
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"Sam's  server\n":        "Sam's server",
		"a\u202egnp.exe\u202c":   "agnp.exe",
		"zero\u200bwidth\x00":    "zerowidth",
		"\xff\xfe":               "",
		strings.Repeat("é", 100): strings.Repeat("é", maxNameLen),
		"  客厅的服务器 ":              "客厅的服务器",
	} {
		if got := CleanName(in); got != want {
			t.Errorf("CleanName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeAddress(t *testing.T) {
	for in, want := range map[string]string{
		"Home.Example.net": "home.example.net:7369", "home.example.net:443": "home.example.net:443", " 203.0.113.7 ": "203.0.113.7:7369",
		"2001:db8::7": "[2001:db8::7]:7369", "[2001:db8::7]": "[2001:db8::7]:7369", "[2001:db8::7]:8000": "[2001:db8::7]:8000", "::ffff:203.0.113.7": "203.0.113.7:7369",
	} {
		if got, err := NormalizeAddress(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "https://home.example.net", "user@host", "home.example.net:0", "home.example.net:99999", "a b", "-x.example", "300.1.1.1", "home..net", "[::1", "x:y:z"} {
		if got, err := NormalizeAddress(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

func TestPublicOnly_DropsWhatAPeerMayNotSend(t *testing.T) {
	got := publicOnly([]string{"192.168.1.1:80", "10.0.0.66", "127.0.0.1", "169.254.169.254:80", "100.101.102.103", "::1", "fd00::1", "fe80::1", "localhost", "router", "0.0.0.0", "203.0.113.7", "203.0.113.7:7369", "home.example.net"})
	if want := []string{"203.0.113.7:7369", "home.example.net:7369"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	many := make([]string, 50)
	for i := range many {
		many[i] = "203.0.113." + string(rune('1'+i%9)) + ":" + "70" + string(rune('0'+i/10)) + string(rune('0'+i%10))
	}
	if n := len(publicOnly(many)); n != maxAddresses {
		t.Errorf("kept %d addresses", n)
	}
}

func TestDialer_RefusesInsideAddresses(t *testing.T) {
	try := func(typed bool, addr string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		c, err := dialer(typed, 300*time.Millisecond).DialContext(ctx, "tcp", addr)
		if err == nil {
			c.Close()
		}
		return err
	}
	blocked := func(err error) bool { return err != nil && strings.Contains(err.Error(), "blocked") }
	for _, a := range []string{"127.0.0.1:1", "169.254.169.254:80", "100.64.1.2:7369", "[::1]:1", "[::ffff:100.64.1.2]:7369"} {
		for _, typed := range []bool{true, false} {
			if err := try(typed, a); !blocked(err) {
				t.Errorf("%s (typed=%v): %v", a, typed, err)
			}
		}
	}
	if err := try(false, "192.168.250.250:7369"); !blocked(err) {
		t.Errorf("a peer sent us into the local network: %v", err)
	}
	if err := try(true, "192.168.250.250:7369"); blocked(err) {
		t.Errorf("an address the admin typed was blocked: %v", err)
	}
}
