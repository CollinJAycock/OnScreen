package link

import (
	"context"
	"crypto/tls"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

// peerState is a linked server while the manager runs.
type peerState struct {
	cancel   context.CancelFunc
	wake     chan struct{}
	checking sync.Mutex // see Manager.Check

	mu        sync.Mutex
	row       Peer
	conns     []*conn
	problem   string
	problemAt time.Time
	rtt       time.Duration
	runs      []string // RunIDs seen, oldest first
	greeted   time.Time
	checked   time.Time // when this peer was last asked to test our port
	checkedAt string    // and which addresses it tested
	saved     Seen
	// duplicate is when an older run of the peer last came back. Copies take
	// turns being connected, so this is shown for a while and not only at
	// that moment.
	duplicate time.Time
	// stopped: unlinked. A connection that was still being set up is closed
	// instead of added.
	stopped bool
	// told: the other side ended the link, so it needn't hear it from us.
	told bool
	// lost is when a connection last closed that nothing had replaced.
	lost     time.Time
	observed netip.Addr    // our address, as this peer sees it
	from     netip.Prefix  // where it last connected from
	requests *rate.Limiter // what it may ask of us
	tested   time.Time     // when we last tested its port
}

const showDuplicate = 10 * time.Minute

func newPeerState(row Peer, cancel context.CancelFunc, every time.Duration) *peerState {
	return &peerState{cancel: cancel, wake: make(chan struct{}, 1), row: row, requests: rate.NewLimiter(rate.Every(every), 10)}
}

// sees is this server's address as the peer reports it.
func (p *peerState) sees() netip.Addr {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.observed
}

// wasAt reports whether the peer was last seen at an address: where it
// connected from, or a number among its addresses.
func (p *peerState) wasAt(key netip.Prefix) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.from == key {
		return true
	}
	for _, list := range [][]string{p.row.Addresses, p.row.Learned} {
		for _, a := range list {
			if ap, err := netip.ParseAddrPort(a); err == nil && addrKey(ap.Addr()) == key {
				return true
			}
		}
	}
	return false
}

func (p *peerState) nudge() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

func (p *peerState) update(row Peer) {
	p.mu.Lock()
	moved := !slices.Equal(p.row.Addresses, row.Addresses)
	p.row = row
	p.mu.Unlock()
	if moved {
		p.nudge()
	}
}

func (p *peerState) stop() {
	p.cancel()
	p.mu.Lock()
	conns := p.conns
	p.conns, p.stopped = nil, true
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// hangUp closes the connections opened before a time.
func (p *peerState) hangUp(before time.Time) {
	p.mu.Lock()
	conns := slices.Clone(p.conns)
	p.mu.Unlock()
	for _, c := range conns {
		if c.opened.Before(before) {
			_ = c.Close()
		}
	}
}

func (p *peerState) snapshot() Peer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.row
}

// find returns the newest live connection in one direction.
func (p *peerState) find(out bool) *conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range slices.Backward(p.conns) {
		if c.out == out && c.alive() {
			return c
		}
	}
	return nil
}

// outgoing is the connection this server makes requests on, or nil.
func (p *peerState) outgoing() *conn { return p.find(true) }

func (p *peerState) connected() bool { return p.find(true) != nil && p.find(false) != nil }

// setProblem reports whether it is a new one.
func (p *peerState) setProblem(reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.problem == reason {
		return false
	}
	p.problem, p.problemAt = reason, time.Now()
	return true
}

func (p *peerState) status() PeerStatus {
	in, out := p.find(false), p.find(true)
	p.mu.Lock()
	defer p.mu.Unlock()
	st := PeerStatus{ID: p.row.ID, Connected: in != nil && out != nil, Problem: p.problem}
	at := p.problemAt.UTC()
	if !p.duplicate.IsZero() && time.Since(p.duplicate) < showDuplicate {
		st.Problem, at = ReasonDuplicate, p.duplicate.UTC()
	}
	if st.Problem != "" {
		st.ProblemAt = &at
	}
	if st.Connected {
		st.Outbound = out.dialed
		st.Address = out.address
		if !out.dialed && out.remote.IsValid() {
			st.Address = out.remote.String()
		}
		since := out.opened.UTC()
		st.Since = &since
		st.RTTMillis = int(p.rtt.Milliseconds())
	}
	return st
}

// add registers a connection and drops the ones it makes redundant. It
// reports false, and closes the connection, if the peer was unlinked while the
// connection was being set up.
func (m *Manager) add(p *peerState, fp Fingerprint, c *conn) bool {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		_ = c.Close()
		return false
	}
	if !c.dialed && c.remote.IsValid() {
		p.from = addrKey(c.remote)
	}
	var drop []*conn
	keep := make([]*conn, 0, len(p.conns)+1)
	for _, o := range append(p.conns, c) {
		switch {
		case !o.alive():
			drop = append(drop, o)
		case o != c && o.out == c.out && o.dialed == c.dialed:
			// The same side opened it again: the old one is dead and just
			// hasn't timed out yet (its address changed).
			drop = append(drop, o)
		default:
			keep = append(keep, o)
		}
	}
	// Both sides connected at once: keep the one opened by the server with
	// the lower fingerprint. Each side closes only its own, so they agree.
	if m.id.Fingerprint.String() > fp.String() {
		for _, dir := range []bool{true, false} {
			ours := slices.IndexFunc(keep, func(o *conn) bool { return o.out == dir && o.dialed })
			theirs := slices.IndexFunc(keep, func(o *conn) bool { return o.out == dir && !o.dialed })
			if ours >= 0 && theirs >= 0 {
				drop = append(drop, keep[ours])
				keep = slices.Delete(keep, ours, ours+1)
			}
		}
	}
	p.conns = keep
	p.mu.Unlock()
	for _, o := range drop {
		_ = o.Close()
	}
	go func() {
		<-c.closed
		p.mu.Lock()
		if i := slices.Index(p.conns, c); i >= 0 { // not replaced by a newer one
			p.conns = slices.Delete(p.conns, i, i+1)
			p.lost = time.Now()
		}
		p.mu.Unlock()
		p.nudge()
	}()
	return true
}

type candidate struct {
	address string
	typed   bool
}

// candidates lists where to try a peer: what last worked, what the admin
// typed, then what the peer told us. Web addresses come after all others, even
// if one worked last: the port may have been opened since, and is faster.
func candidates(p Peer) []candidate {
	var out []candidate
	add := func(a string, typed bool) {
		if a != "" && !slices.ContainsFunc(out, func(c candidate) bool { return c.address == a }) {
			out = append(out, candidate{a, typed})
		}
	}
	if slices.Contains(p.Addresses, p.LastAddress) || slices.Contains(p.Learned, p.LastAddress) {
		add(p.LastAddress, slices.Contains(p.Addresses, p.LastAddress))
	}
	for _, a := range p.Addresses {
		add(a, true)
	}
	for _, a := range p.Learned {
		add(a, false)
	}
	slices.SortStableFunc(out, func(a, b candidate) int {
		switch {
		case isWeb(a.address) == isWeb(b.address):
			return 0
		case isWeb(a.address):
			return 1
		}
		return -1
	})
	return out
}

// worse keeps the more informative of two reasons.
func worse(a, b string) string {
	rank := map[string]int{ReasonNoAddress: 0, ReasonUnreachable: 1, ReasonNotOnScreen: 2, ReasonNoWebSocket: 3, ReasonCertificate: 4, ReasonWrongServer: 5, ReasonRefused: 6, ReasonRemoved: 7}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// keepConnected dials a peer whenever a direction is missing and refreshes a
// healthy link now and then. It backs off while dialling fails, and also when
// a link comes up and drops again at once, so a peer that keeps hanging up
// doesn't keep this server busy.
func (m *Manager) keepConnected(ctx context.Context, p *peerState) {
	wait := m.t.retryMin
	backoff := func() time.Duration {
		// Up to a fifth either way, so two servers don't retry in step.
		d := time.Duration(float64(wait) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // G404: jitter
		wait = min(wait*2, m.t.retryMax)
		return d
	}
	// sleep ends early when a connection opened or closed, or the address
	// changed.
	sleep := func(d time.Duration) {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		case <-p.wake:
		}
	}
	var up time.Time
	for ctx.Err() == nil {
		if p.connected() {
			if up.IsZero() {
				up = time.Now()
				if m.cfg.Linked != nil {
					m.cfg.Linked(p.snapshot())
				}
			}
			p.setProblem("")
			m.refresh(ctx, p)
			sleep(m.t.poll)
			if p.connected() && time.Since(up) >= m.t.poll {
				wait = m.t.retryMin
			}
			continue
		}
		if !up.IsZero() {
			// It just dropped. Give the other side a moment: it may be back
			// first.
			if time.Since(up) < m.t.poll {
				sleep(backoff())
			} else {
				sleep(m.t.retryMin / 4)
			}
			up = time.Time{}
			if !p.connected() {
				// Both directions take the same route, so the other one is
				// most likely dead too and hasn't noticed: that takes a ping
				// that isn't answered. Replace both.
				p.mu.Lock()
				lost := p.lost
				p.mu.Unlock()
				p.hangUp(lost)
			}
			continue
		}
		if err := m.connect(ctx, p); err != nil {
			if ctx.Err() != nil {
				return
			}
			if reasonOf(err) == ReasonRemoved {
				m.removedByMain(ctx, p)
			}
			// Without an address it is always the other side that connects.
			if reason := reasonOf(err); p.setProblem(reason) && reason != ReasonNoAddress {
				m.log.InfoContext(ctx, "linked servers: can't connect", "server", p.snapshot().DisplayName(), "err", err)
			}
			sleep(backoff())
		} else if !p.connected() {
			sleep(m.t.retryMin)
		}
	}
}

// removedByMain ends the link of an outpost whose main server says that it was
// removed. The connection has proven that server's key.
func (m *Manager) removedByMain(ctx context.Context, p *peerState) {
	row := p.snapshot()
	if row.Kind != KindMain {
		return
	}
	if err := m.cfg.Store.End(ctx, row.ID); err != nil {
		m.log.WarnContext(ctx, "outpost: end the link", "err", err)
		return // it calls again
	}
	p.mu.Lock()
	p.told = true
	p.mu.Unlock()
	m.log.InfoContext(ctx, "outpost: removed by its main server", "server", row.DisplayName())
	m.Kick()
}

// connect opens whichever directions are missing, at the first address that
// works.
func (m *Manager) connect(ctx context.Context, p *peerState) error {
	row := p.snapshot()
	at := candidates(row)
	if p.find(true) == nil {
		c, won, err := m.race(ctx, at, row.Fingerprint, protoForward)
		if err != nil {
			return err
		}
		if err := clientConn(c); err != nil {
			_ = c.Close()
			return err
		}
		if err := m.greet(ctx, p, c); err != nil {
			_ = c.Close()
			return err
		}
		if !m.add(p, row.Fingerprint, c) {
			return errNotPaired
		}
		at = []candidate{won}
	}
	if p.find(false) == nil {
		c, _, err := m.race(ctx, at, row.Fingerprint, protoReverse)
		if err != nil {
			return err
		}
		if !m.add(p, row.Fingerprint, c) {
			return errNotPaired
		}
		go serveConn(c, m.handler(p, c), maxStreams)
	}
	return nil
}

// greet exchanges hellos on an outgoing connection.
func (m *Manager) greet(ctx context.Context, p *peerState, c *conn) error {
	var h hello
	start := time.Now()
	if err := call(ctx, c, pathHello, m.hello(ctx, c), &h); err != nil {
		return err
	}
	p.mu.Lock()
	p.rtt, p.greeted = time.Since(start), time.Now()
	p.mu.Unlock()
	m.heard(ctx, p, c, h)
	return nil
}

// heard takes in what a peer said about itself, and about us.
func (m *Manager) heard(ctx context.Context, p *peerState, c *conn, h hello) {
	seen := Seen{Name: CleanName(h.Name), Version: cleanVersion(h.Version), At: time.Now().UTC()}
	if h.Accepts {
		addrs := h.Addresses
		if !c.dialed && c.remote.IsValid() && h.Port > 0 && h.Port <= 65535 {
			addrs = append(slices.Clone(addrs), net.JoinHostPort(c.remote.String(), strconv.Itoa(h.Port)))
		}
		if len(addrs) > 2*maxAddresses {
			addrs = addrs[:2*maxAddresses]
		}
		seen.Learned = m.usable(addrs)
	}
	if c.dialed {
		seen.LastAddress = c.address
	}

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}
	row := p.row
	if ip, err := netip.ParseAddr(h.YouAre); err == nil && IsPublicIP(ip) {
		p.observed = ip.Unmap()
	}
	duplicate := p.sawRun(h.RunID)
	warn := duplicate && time.Since(p.duplicate) > showDuplicate
	changed := seen.Name != p.saved.Name || seen.Version != p.saved.Version || seen.LastAddress != p.saved.LastAddress ||
		!slices.Equal(seen.Learned, p.saved.Learned) || seen.At.Sub(p.saved.At) > m.t.refresh/2
	if changed {
		p.saved = seen
		p.row.Name, p.row.Version, p.row.Learned = seen.Name, seen.Version, seen.Learned
		if seen.LastAddress != "" {
			p.row.LastAddress = seen.LastAddress
		}
	}
	activate := row.Status == StatusAwaitingPeer
	if activate {
		p.row.Status = StatusActive
	}
	if duplicate {
		p.duplicate = time.Now()
	}
	p.mu.Unlock()

	if warn {
		m.log.WarnContext(ctx, "linked servers: two copies of a linked server are running with the same key", "server", row.DisplayName())
	}
	if activate {
		if err := m.cfg.Store.Activate(ctx, row.ID); err != nil {
			m.log.WarnContext(ctx, "linked servers: activate", "server", row.DisplayName(), "err", err)
		} else {
			m.log.InfoContext(ctx, "linked servers: linked", "server", row.DisplayName())
		}
	}
	if changed {
		if err := m.cfg.Store.RecordSeen(ctx, row.ID, seen); err != nil && ctx.Err() == nil {
			m.log.WarnContext(ctx, "linked servers: record", "server", row.DisplayName(), "err", err)
		}
	}
}

// sawRun notes a peer's RunID and reports whether an older one came back,
// which only happens when two copies of it take turns connecting. p.mu held.
func (p *peerState) sawRun(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	i := slices.Index(p.runs, id)
	if i >= 0 && i == len(p.runs)-1 {
		return false
	}
	if i >= 0 {
		p.runs = slices.Delete(p.runs, i, i+1)
	}
	if p.runs = append(p.runs, id); len(p.runs) > 8 {
		p.runs = p.runs[1:]
	}
	return i >= 0
}

func cleanVersion(s string) string {
	s = CleanName(s)
	if len(s) > 32 {
		s = strings.ToValidUTF8(s[:32], "")
	}
	return s
}

// refresh keeps names, addresses and the port check current on a live link.
func (m *Manager) refresh(ctx context.Context, p *peerState) {
	c := p.outgoing()
	if c == nil {
		return
	}
	p.mu.Lock()
	due := time.Since(p.greeted) > m.t.refresh
	p.mu.Unlock()
	if due {
		if err := m.greet(ctx, p, c); err != nil {
			_ = c.Close()
			return
		}
	}
	m.checkPort(ctx, p, c)
}

// checkPort asks a peer to try this server's port from the outside, which
// this server can't do itself, and nobody else should be asked to.
func (m *Manager) checkPort(ctx context.Context, p *peerState, c *conn) {
	m.mu.Lock()
	set, last := m.set, m.port
	m.mu.Unlock()
	if !set.Accept {
		return
	}
	addrs := m.ownAddresses(ctx, set)
	if seen := p.sees(); len(addrs) == 0 && seen.IsValid() {
		// Nothing is known but what this peer says, so ask it about that.
		addrs = []string{net.JoinHostPort(seen.String(), strconv.Itoa(m.publicPort(set)))}
	}
	key := ""
	for _, a := range addrs {
		key += a + " "
	}
	fresh := last.Checked && last.asked == key && last.At != nil
	if fresh && last.Open && time.Since(*last.At) < m.t.checkEvery {
		return
	}
	p.mu.Lock()
	// A closed port is tried again every few minutes, since someone is
	// probably fixing it. New addresses are tried as soon as the peer allows
	// (checkLimit).
	wait := m.t.refresh
	if p.checkedAt != key {
		wait = m.checkLimit()
	}
	if time.Since(p.checked) < wait {
		p.mu.Unlock()
		return
	}
	p.checked = time.Now()
	name := p.row.DisplayName()
	p.mu.Unlock()

	var rep checkReply
	if err := call(ctx, c, pathCheck, checkReply{Results: asResults(addrs)}, &rep); err != nil {
		return
	}
	p.mu.Lock()
	p.checkedAt = key
	p.mu.Unlock()
	now := time.Now().UTC()
	res := PortCheck{Checked: len(rep.Results) > 0, By: name, At: &now, asked: key}
	for _, r := range rep.Results {
		if r.OK && slices.Contains(addrs, r.Address) {
			res.Open, res.Address = true, r.Address
			break
		}
	}
	m.mu.Lock()
	changed := !m.port.Checked || m.port.Open != res.Open
	m.port = res
	m.mu.Unlock()
	if changed && res.Checked {
		m.log.InfoContext(ctx, "linked servers: link port tested from outside", "open", res.Open)
	}
}

// checkLimit is how often one peer may ask for a port test.
func (m *Manager) checkLimit() time.Duration { return m.t.retryMax / 2 }

func asResults(addrs []string) []checkResult {
	out := make([]checkResult, len(addrs))
	for i, a := range addrs {
		out[i].Address = a
	}
	return out
}

// maxStreams is how many requests a peer may have open on one connection.
const maxStreams = 64

// handler answers a peer's requests on one connection.
func (m *Manager) handler(p *peerState, c *conn) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+pathHello, func(w http.ResponseWriter, r *http.Request) {
		var h hello
		if !readJSON(w, r, &h) {
			return
		}
		m.heard(r.Context(), p, c, h)
		writeJSON(w, m.hello(r.Context(), c))
	})
	mux.HandleFunc("POST "+pathCheck, func(w http.ResponseWriter, r *http.Request) {
		var req checkReply
		if !readJSON(w, r, &req) {
			return
		}
		p.mu.Lock()
		soon := time.Since(p.tested) < m.checkLimit()*9/10
		if !soon {
			p.tested = time.Now()
		}
		p.mu.Unlock()
		if soon {
			http.Error(w, "too soon", http.StatusTooManyRequests)
			return
		}
		addrs := make([]string, 0, maxAddresses)
		for _, q := range req.Results {
			if len(addrs) == 2*maxAddresses {
				break
			}
			addrs = append(addrs, q.Address)
		}
		writeJSON(w, checkReply{Results: m.testPort(r.Context(), p.snapshot().Fingerprint, m.usable(addrs))})
	})
	mux.HandleFunc("POST "+pathUnlink, func(w http.ResponseWriter, r *http.Request) {
		row := p.snapshot()
		if err := m.cfg.Store.End(r.Context(), row.ID); err != nil && !errors.Is(err, ErrNotFound) {
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		p.mu.Lock()
		p.told = true
		p.mu.Unlock()
		m.log.InfoContext(r.Context(), "linked servers: ended by the other server", "server", row.DisplayName())
		writeJSON(w, struct{}{})
		m.Kick()
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, own := mux.Handler(r); own == "" && m.cfg.Serve != nil {
			if row := p.snapshot(); row.Status == StatusActive {
				m.cfg.Serve(row).ServeHTTP(w, r)
				return
			}
		}
		// Per peer and not per connection, or reconnecting would reset it.
		if !p.requests.Allow() {
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// testPort tries a peer's own port for it. The peer chose the addresses, so
// the answer is only whether its key answered: not why not, and not through
// how long it took either.
func (m *Manager) testPort(ctx context.Context, fp Fingerprint, addrs []string) []checkResult {
	ctx, cancel := context.WithTimeout(ctx, m.t.checkTime)
	defer cancel()
	out := asResults(addrs)
	var wg sync.WaitGroup
	for i, a := range addrs {
		wg.Go(func() {
			if t, err := m.dialPeer(ctx, a, false, fp, protoCheck); err == nil {
				_ = t.Close()
				out[i].OK = true
			}
		})
	}
	wg.Wait()
	if slices.ContainsFunc(out, func(r checkResult) bool { return !r.OK }) {
		<-ctx.Done()
	}
	return out
}

// accept runs the link port.
func (m *Manager) accept(ctx context.Context, ln net.Listener) {
	for {
		raw, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			m.log.WarnContext(ctx, "linked servers: accept", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		ap, err := netip.ParseAddrPort(raw.RemoteAddr().String())
		if err != nil {
			_ = raw.Close()
			continue
		}
		done, ok := m.limit.start(ap.Addr(), m.known(ap.Addr()), time.Now())
		if !ok {
			_ = raw.Close()
			continue
		}
		go m.shake(ctx, raw, ap.Addr(), done)
	}
}

// shake has a caller prove its key, and goes on with whoever could. done ends its place among
// those who are doing that.
func (m *Manager) shake(ctx context.Context, raw net.Conn, from netip.Addr, done func()) {
	t := tls.Server(raw, listenTLS(m.id))
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	err := t.HandshakeContext(hctx)
	cancel()
	done()
	if err != nil {
		_ = raw.Close()
		m.log.DebugContext(ctx, "linked servers: refused a connection", "from", from.String(), "err", err)
		return
	}
	m.accepted(ctx, t)
}

// accepted decides what a caller that has proven its key may do. Nothing it
// sends is read before that.
func (m *Manager) accepted(ctx context.Context, t *tls.Conn) {
	cs := t.ConnectionState()
	fp, err := peerFingerprint(cs)
	if err != nil || fp == m.id.Fingerprint || cs.NegotiatedProtocol == protoCheck {
		_ = t.Close() // a port test only wants to see our key
		return
	}
	c := newConn(t, cs.NegotiatedProtocol == protoReverse, false, "")
	defer func() {
		if !c.out {
			_ = c.Close()
		}
	}()
	if cs.NegotiatedProtocol == protoPair {
		done, ok := m.startPairing(c.remote)
		if !ok || !greenLight(t) {
			_ = c.Close()
			if ok {
				done()
			}
			return
		}
		defer done()
		stop := time.AfterFunc(pairingTime, func() { _ = c.Close() })
		defer stop.Stop()
		serveConn(c, m.pairHandler(fp, c), 1)
		return
	}
	p := m.peer(fp)
	if p == nil && m.wasRemoved(fp) {
		_ = answer(t, removed)
		_ = c.Close()
		return
	}
	if p == nil || !greenLight(t) {
		_ = c.Close()
		return
	}
	if !c.out {
		if m.add(p, fp, c) {
			p.nudge()
			serveConn(c, m.handler(p, c), maxStreams)
		}
		return
	}
	if clientConn(c) != nil || m.greet(ctx, p, c) != nil {
		_ = c.Close()
		return
	}
	if m.add(p, fp, c) {
		p.nudge()
	}
}

// greenLight tells the caller it was let in.
func greenLight(t *tls.Conn) bool { return answer(t, accepted) }

func answer(t *tls.Conn, b byte) bool {
	_ = t.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	_, err := t.Write([]byte{b})
	return err == nil && t.SetWriteDeadline(time.Time{}) == nil
}

// pairHandler takes one invite and hangs up.
func (m *Manager) pairHandler(fp Fingerprint, c *conn) http.Handler {
	mux := http.NewServeMux()
	var used atomic.Bool
	mux.HandleFunc("POST "+pathPair, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close") // HTTP/2 finishes this reply, then closes
		if used.Swap(true) {
			http.Error(w, "one request", http.StatusTooManyRequests)
			return
		}
		var req pairRequest
		if !readJSON(w, r, &req) {
			return
		}
		id, err := uuid.Parse(req.InviteID)
		var secret Secret
		if err != nil || len(req.Secret) != len(secret) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		copy(secret[:], req.Secret)
		if !m.recognises(id, secret) {
			http.Error(w, "invite not valid", http.StatusForbidden)
			return
		}
		p := Peer{Name: CleanName(req.Hello.Name), Fingerprint: fp, Version: cleanVersion(req.Hello.Version), Kind: KindServer}
		if req.Outpost {
			p.Kind = KindOutpost
		}
		if req.Hello.Accepts {
			addrs := req.Hello.Addresses
			if len(addrs) > 2*maxAddresses {
				addrs = addrs[:2*maxAddresses]
			}
			p.Learned = m.usable(addrs)
		}
		if _, err := m.cfg.Store.ClaimInvite(r.Context(), id, secret, p, time.Now()); err != nil {
			if errors.Is(err, ErrInviteInvalid) {
				http.Error(w, "invite not valid", http.StatusForbidden)
				return
			}
			m.log.ErrorContext(r.Context(), "linked servers: use invite", "err", err)
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		what := "linked servers: another server used an invite and is waiting for approval"
		if req.Outpost {
			what = "outposts: a new one used its setup code"
		}
		m.log.InfoContext(r.Context(), what, "server", p.Name, "from", c.remote.String())
		m.Kick()
		writeJSON(w, pairReply{Name: CleanName(m.cfg.Name(r.Context()))})
	})
	return mux
}
