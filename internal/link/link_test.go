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
	"net/http"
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
	at      time.Time
	outpost bool
}

type memStore struct {
	mu      sync.Mutex
	peers   map[uuid.UUID]Peer
	invites map[uuid.UUID]*memInvite
	removed []Fingerprint
	claims  int
	seen    int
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

func (s *memStore) UsableInvites(_ context.Context, now time.Time) ([]OpenInvite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []OpenInvite
	for id, i := range s.invites {
		if now.Before(i.expires) && (i.by.IsZero() || now.Sub(i.at) < inviteRetry) {
			out = append(out, OpenInvite{id, i.hash})
		}
	}
	return out, nil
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
	s.claims++
	i := s.invites[id]
	if i == nil || !secret.Matches(i.hash) || now.After(i.expires) || (!i.by.IsZero() && i.by != p.Fingerprint) {
		return Peer{}, ErrInviteInvalid
	}
	if i.outpost != (p.Kind == KindOutpost) {
		return Peer{}, ErrInviteInvalid
	}
	i.by, i.at = p.Fingerprint, now
	p.Status = StatusAwaitingApproval
	if i.outpost {
		p.Status = StatusActive
	}
	return s.save(p), nil
}

func (s *memStore) RecordSeen(_ context.Context, id uuid.UUID, seen Seen) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen++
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
	if p := s.peers[id]; p.Kind == KindOutpost {
		s.removed = append(s.removed, p.Fingerprint)
	}
	delete(s.peers, id)
}

func (s *memStore) Removed(context.Context) ([]Fingerprint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.removed), nil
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
	h.t = timing{poll: 100 * time.Millisecond, retryMin: 20 * time.Millisecond, retryMax: 200 * time.Millisecond, refresh: 150 * time.Millisecond, checkEvery: time.Hour, checkTime: 300 * time.Millisecond}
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

// flakyRoute forwards connections to a server, and can cut or silently stall
// the ones it carries.
type flakyRoute struct {
	net.Listener
	mu    sync.Mutex
	conns []net.Conn
	stall map[net.Conn]bool
}

func newFlakyRoute(t *testing.T, to string) *flakyRoute {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &flakyRoute{Listener: l, stall: map[net.Conn]bool{}}
	t.Cleanup(func() { l.Close(); r.cut(0, len(r.conns)) })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				continue
			}
			r.mu.Lock()
			r.conns = append(r.conns, in)
			r.mu.Unlock()
			pipe := func(dst, src net.Conn) {
				buf := make([]byte, 32<<10)
				for {
					n, err := src.Read(buf)
					r.mu.Lock()
					stalled := r.stall[in]
					r.mu.Unlock()
					if stalled {
						continue // read and dropped: neither side is told
					}
					if err != nil {
						in.Close()
						out.Close()
						return
					}
					if _, err := dst.Write(buf[:n]); err != nil {
						return
					}
				}
			}
			go pipe(out, in)
			go pipe(in, out)
		}
	}()
	return r
}

func (r *flakyRoute) cut(from, to int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.conns[from:to] {
		delete(r.stall, c)
		c.Close()
	}
}

func TestLink_OneDeadDirectionReplacesBoth(t *testing.T) {
	for i, name := range []string{"requests out", "requests in"} {
		t.Run(name, func(t *testing.T) {
			a, b := newHome(t, "A", false), newHome(t, "B", true)
			route := newFlakyRoute(t, b.set.Addresses[0])
			b.set.Addresses = []string{route.Addr().String()}
			link(a, b)
			a.run(t)
			b.run(t)
			eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
			// The route died, but only one connection shows it.
			route.mu.Lock()
			if n := len(route.conns); n < 2 {
				route.mu.Unlock()
				t.Fatalf("%d connections", n)
			}
			route.stall[route.conns[1-i]] = true
			route.mu.Unlock()
			route.cut(i, i+1)
			quick := func(from, to *home) bool {
				done := make(chan error, 1)
				go func() { done <- ask(t, from, to) }()
				select {
				case err := <-done:
					return err == nil
				case <-time.After(300 * time.Millisecond):
					return false
				}
			}
			eventually(t, "A asks B", func() bool { return quick(a, b) })
			eventually(t, "B asks A", func() bool { return quick(b, a) })
		})
	}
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

func TestLink_UnlinkReachesPastADeadConnection(t *testing.T) {
	a, b := newHome(t, "A", false), newHome(t, "B", true)
	route := newFlakyRoute(t, b.set.Addresses[0])
	b.set.Addresses = []string{route.Addr().String()}
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return a.up(b.Fingerprint()) && b.up(a.Fingerprint()) })
	route.mu.Lock()
	for _, c := range route.conns {
		route.stall[c] = true
	}
	route.mu.Unlock()
	a.store.remove(a.store.only(t).ID)
	a.Kick()
	eventually(t, "B is told", func() bool { return b.store.only(t).Status == StatusEnded })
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
	now := time.Now()
	try := func(h *handshakeLimiter, ip string, known bool, n int, finish bool) int {
		got := 0
		for range n {
			if done, ok := h.start(netip.MustParseAddr(ip), known, now); ok {
				got++
				if finish {
					done()
				}
			}
		}
		return got
	}
	h := newHandshakeLimiter()
	// The same home's /64 is one address.
	if n := try(h, "2001:db8:1:2::5", false, 15, true) + try(h, "2001:db8:1:2:ffff::9", false, 15, true); n != 20 {
		t.Errorf("a burst let %d through, want 20", n)
	}
	if try(h, "203.0.113.9", false, 1, true) != 1 {
		t.Error("another address was held back too")
	}
	if n := try(h, "198.51.100.4", false, 20, false); n != maxHandshakesPerAddr {
		t.Errorf("one address holds %d open, want %d", n, maxHandshakesPerAddr)
	}
	now = now.Add(3 * time.Second)
	if try(h, "2001:db8:1:2::5", false, 1, true) != 1 {
		t.Error("still refused after waiting")
	}

	// One /48 with thousands of /64s, stalling every handshake it can.
	h = newHandshakeLimiter()
	held := 0
	for i := range 5000 {
		held += try(h, netip.AddrFrom16([16]byte{0x20, 1, 0xd, 0xb8, 0, 7, byte(i >> 8), byte(i), 15: 1}).String(), false, 1, false)
	}
	if held != maxHandshakesPerNet {
		t.Errorf("one /48 holds %d open, want %d", held, maxHandshakesPerNet)
	}
	if try(h, "203.0.113.9", false, 1, false) != 1 {
		t.Error("a full table turned a newcomer away")
	}
	// Many networks together take every ordinary slot; a linked server still
	// gets in.
	for i := range 400 {
		try(h, netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)}).String(), false, 1, false)
	}
	if try(h, "203.0.113.77", false, 1, false) != 0 {
		t.Error("the total isn't limited")
	}
	if try(h, "203.0.113.77", true, 1, false) != 1 {
		t.Error("strangers locked a linked server out")
	}
	if len(h.addrs) > maxTracked || len(h.nets) > maxTracked {
		t.Errorf("tracking %d addresses and %d networks", len(h.addrs), len(h.nets))
	}
}

// ── A hostile caller or peer ─────────────────────────────────────────────────

// rawPair opens a pairing connection with a key of its own.
func rawPair(t *testing.T, from *home, addr string, want Fingerprint) (*conn, error) {
	t.Helper()
	c, err := from.dialPeer(t.Context(), addr, true, want, protoPair)
	if err != nil {
		return nil, err
	}
	return c, clientConn(c)
}

func TestHostile_GuessingInvitesNeverReachesTheDatabase(t *testing.T) {
	a := newHome(t, "A", true).run(t)
	eventually(t, "listening", func() bool { return a.Status(t.Context()).Listening })
	a.invite(t)
	m := newHome(t, "M", false)
	c, err := rawPair(t, m, a.set.Addresses[0], a.Fingerprint())
	if err != nil {
		t.Fatal(err)
	}
	answered := 0
	for range 20 {
		err := call(t.Context(), c, pathPair, pairRequest{InviteID: uuid.NewString(), Secret: make([]byte, 32)}, nil)
		var se *statusError
		if errors.As(err, &se) {
			answered++
		}
	}
	if answered != 1 {
		t.Errorf("one connection got %d answers, want 1", answered)
	}
	if a.store.claims != 0 {
		t.Errorf("guesses made %d database transactions", a.store.claims)
	}
}

func TestHostile_PairingConnectionsAreCapped(t *testing.T) {
	a := newHome(t, "A", false)
	from := netip.MustParseAddr("203.0.113.9")
	if _, ok := a.startPairing(from); ok {
		t.Fatal("a place without an open invite")
	}
	a.invite(t)
	a.inviteAt = time.Time{}
	open := 0
	var last func()
	for range 10 {
		if done, ok := a.startPairing(from); ok {
			open++
			last = done
		}
	}
	if open != maxPairingPerAddr {
		t.Errorf("one address holds %d", open)
	}
	last()
	if _, ok := a.startPairing(from); !ok {
		t.Error("a finished one still counts")
	}
	for i := range 200 {
		a.startPairing(netip.AddrFrom4([4]byte{198, 18, 0, byte(i)}))
	}
	total := 0
	for _, n := range a.pairing {
		total += n
	}
	if total != maxPairing {
		t.Errorf("%d in all, want %d", total, maxPairing)
	}
}

func TestHostile_PeerCannotFloodUs(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.t.poll = 6 * time.Second // so requests refill at the real rate relative to the test
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return b.up(a.Fingerprint()) })
	c := b.peer(a.Fingerprint()).outgoing()
	ok := 0
	for i := range 500 {
		h := b.hello(t.Context(), c)
		h.Name = "name " + strings.Repeat("x", i%50)
		if call(t.Context(), c, pathHello, h, nil) == nil {
			ok++
		}
	}
	if ok > 15 {
		t.Errorf("%d of 500 were answered", ok)
	}
	a.store.mu.Lock()
	defer a.store.mu.Unlock()
	if a.store.seen > 20 {
		t.Errorf("%d database writes", a.store.seen)
	}
}

func TestHostile_PortTestTellsNothingAboutOthers(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	b.run(t)
	eventually(t, "linked", func() bool { return b.up(a.Fingerprint()) })
	open, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	go func() {
		for {
			c, err := open.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	fp := b.Fingerprint()
	var times []time.Duration
	for _, addr := range []string{open.Addr().String(), freeAddr(t), a.set.Addresses[0]} {
		start := time.Now()
		res := a.testPort(t.Context(), fp, []string{addr})
		times = append(times, time.Since(start))
		if len(res) != 1 || res[0] != (checkResult{Address: addr}) {
			t.Errorf("answer about %s: %+v", addr, res)
		}
	}
	for _, d := range times {
		if d < a.t.checkTime || d > a.t.checkTime+200*time.Millisecond {
			t.Errorf("times differ: %v", times)
			break
		}
	}
	// Reconnecting doesn't buy another test.
	p := a.peer(fp)
	asked := 0
	for range 5 {
		c := b.peer(a.Fingerprint()).outgoing()
		if c == nil {
			eventually(t, "back", func() bool { return b.up(a.Fingerprint()) })
			c = b.peer(a.Fingerprint()).outgoing()
		}
		p.mu.Lock()
		p.tested = time.Now()
		p.mu.Unlock()
		if call(t.Context(), c, pathCheck, checkReply{Results: asResults([]string{"203.0.113.7:22"})}, nil) == nil {
			asked++
		}
		c.Close()
		eventually(t, "back", func() bool { return b.up(a.Fingerprint()) })
	}
	if asked != 0 {
		t.Errorf("%d tests inside the limit", asked)
	}
}

func TestHostile_RemovedPeerCannotFinishConnecting(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	eventually(t, "ready", func() bool { return a.Status(t.Context()).Listening && a.peer(b.Fingerprint()) != nil })
	p := a.peer(b.Fingerprint())
	// B dials so that A asks, and sits on its answer to A's hello.
	c, err := b.dialPeer(t.Context(), a.set.Addresses[0], true, a.Fingerprint(), protoReverse)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	go serveConn(c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		writeJSON(w, hello{Name: "late", RunID: "x", YouAre: "198.51.100.200"})
	}), 8)
	time.Sleep(100 * time.Millisecond)
	a.store.remove(a.store.only(t).ID)
	a.Kick()
	eventually(t, "removed", func() bool { return a.peer(b.Fingerprint()) == nil })
	close(release)
	select {
	case <-c.closed:
	case <-time.After(3 * time.Second):
		t.Error("the connection outlived the link")
	}
	if p.sees().IsValid() {
		t.Error("its answer still counted")
	}
}

func TestHostile_OnePeerCannotMoveOurAddress(t *testing.T) {
	a := newHome(t, "A", true)
	a.set.Addresses = nil
	say := func(fp byte, addr string) {
		p := newPeerState(Peer{Fingerprint: Fingerprint{fp}}, func() {}, time.Second)
		p.observed = netip.MustParseAddr(addr)
		a.peers[Fingerprint{fp}] = p
	}
	say(1, "198.51.100.66")
	if got := a.ownAddresses(t.Context(), a.set); len(got) != 0 {
		t.Errorf("the word of one peer went into invites: %v", got)
	}
	say(2, "203.0.113.7")
	if got := a.ownAddresses(t.Context(), a.set); len(got) != 0 {
		t.Errorf("two that disagree: %v", got)
	}
	say(3, "203.0.113.7")
	if got := a.ownAddresses(t.Context(), a.set); len(got) != 1 || !strings.HasPrefix(got[0], "203.0.113.7:") {
		t.Errorf("two that agree: %v", got)
	}
}

func TestHostile_ReplayedCertificateLearnsNothing(t *testing.T) {
	a, b := newHome(t, "A", true), newHome(t, "B", false)
	link(a, b)
	a.run(t)
	eventually(t, "ready", func() bool { return a.Status(t.Context()).Listening && a.peer(b.Fingerprint()) != nil })
	// A stranger has the public certificate of a linked server, and of one
	// that isn't linked, but neither key.
	stranger, _ := NewIdentity()
	other, _ := NewIdentity()
	answer := func(id *Identity) string {
		cert := tls.Certificate{Certificate: id.cert.Certificate, PrivateKey: stranger.cert.PrivateKey}
		err := dialRaw(t, a.set.Addresses[0], &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{protoForward}})
		if err == nil {
			t.Fatal("let in without the key")
		}
		return err.Error()
	}
	if linked, not := answer(b.id), answer(other); linked != not {
		t.Errorf("linked: %q, not linked: %q", linked, not)
	}
}

func TestHostile_AddressesOnOurOwnNetwork(t *testing.T) {
	old := interfacePrefixes
	defer func() { interfacePrefixes = old }()
	interfacePrefixes = func() []netip.Prefix {
		return []netip.Prefix{netip.MustParsePrefix("2001:db8:5:1::10/128"), netip.MustParsePrefix("192.168.1.5/24")}
	}
	dial := func(typed bool, addr string) bool {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err := dialer(typed, 200*time.Millisecond).DialContext(ctx, "tcp", addr)
		return err != nil && strings.Contains(err.Error(), "blocked")
	}
	if !dial(false, "[2001:db8:5:1::20]:22") {
		t.Error("a peer can send us to a device on our own IPv6 network")
	}
	for _, a := range []string{"0.1.2.3:80", "240.0.0.1:80", "[64:ff9b:1::a00:1]:80", "[2002:a00:1::1]:80"} {
		if !dial(false, a) {
			t.Errorf("%s isn't blocked", a)
		}
	}
	if dial(true, "[2001:db8:5:1::20]:22") {
		t.Error("an address the admin typed was blocked")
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

func TestCleanVersion(t *testing.T) {
	if got := cleanVersion(strings.Repeat("x", 31) + "é and more"); got != strings.Repeat("x", 31) {
		t.Errorf("got %q", got)
	}
}

func TestNormalizeAddress(t *testing.T) {
	for in, want := range map[string]string{
		"Home.Example.net": "home.example.net:7369", "home.example.net:443": "home.example.net:443", " 203.0.113.7 ": "203.0.113.7:7369",
		"https://Films.example.net": "https://films.example.net", " HTTPS://films.example.net:443/ ": "https://films.example.net", "https://films.example.net:8443": "https://films.example.net:8443",
		"http://192.168.1.20:7070": "http://192.168.1.20:7070", "https://[2001:db8::7]:8443/": "https://[2001:db8::7]:8443",
		"2001:db8::7": "[2001:db8::7]:7369", "[2001:db8::7]": "[2001:db8::7]:7369", "[2001:db8::7]:8000": "[2001:db8::7]:8000", "::ffff:203.0.113.7": "203.0.113.7:7369",
	} {
		if got, err := NormalizeAddress(in); err != nil || got != want {
			t.Errorf("%q = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "https://home.example.net/onscreen", "https://user:pass@home.example.net", "https://home.example.net/?a=b", "https://home.example.net/#a", "https://", "https:///x",
		"ftp://home.example.net", "javascript://home.example.net", "https://home.example.net:99999", "https://-x.example", "https://home.example.net\r\nHost: x", "https://home%2eexample.net", "user@host", "home.example.net:0", "home.example.net:99999", "a b", "-x.example", "300.1.1.1", "home..net", "[::1", "x:y:z"} {
		if got, err := NormalizeAddress(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

func TestPublicOnly_DropsWhatAPeerMayNotSend(t *testing.T) {
	got := publicOnly([]string{"192.168.1.1:80", "10.0.0.66", "127.0.0.1", "169.254.169.254:80", "100.101.102.103", "::1", "fd00::1", "fe80::1", "localhost", "router", "0.0.0.0", "203.0.113.7", "203.0.113.7:7369", "home.example.net",
		"https://films.example.net/", "http://films.example.net", "https://192.168.1.1", "https://localhost:7070", "https://nas"})
	if want := []string{"203.0.113.7:7369", "home.example.net:7369", "https://films.example.net"}; !slices.Equal(got, want) {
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
