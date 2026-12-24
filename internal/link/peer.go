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
	"sync"
	"time"

	"github.com/google/uuid"
)

// peerState is a linked server while the manager runs.
type peerState struct {
	cancel context.CancelFunc
	wake   chan struct{}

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
}

const showDuplicate = 10 * time.Minute

func newPeerState(row Peer, cancel context.CancelFunc) *peerState {
	return &peerState{cancel: cancel, wake: make(chan struct{}, 1), row: row}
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
	p.conns = nil
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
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

func (p *peerState) setProblem(reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.problem != reason {
		p.problem, p.problemAt = reason, time.Now()
	}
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

// add registers a connection and drops the ones it makes redundant.
func (m *Manager) add(p *peerState, fp Fingerprint, c *conn) {
	p.mu.Lock()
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
		p.conns = slices.DeleteFunc(p.conns, func(o *conn) bool { return o == c })
		p.mu.Unlock()
		p.nudge()
	}()
}

type candidate struct {
	address string
	typed   bool
}

// candidates lists where to try a peer: what last worked, what the admin
// typed, then what the peer told us.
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
	return out
}

// worse keeps the more informative of two reasons.
func worse(a, b string) string {
	rank := map[string]int{ReasonNoAddress: 0, ReasonUnreachable: 1, ReasonNotOnScreen: 2, ReasonWrongServer: 3, ReasonRefused: 4}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// keepConnected dials a peer whenever a direction is missing, backing off
// while it fails, and refreshes a healthy link now and then.
func (m *Manager) keepConnected(ctx context.Context, p *peerState) {
	wait := m.t.retryMin
	for ctx.Err() == nil {
		next := m.t.poll
		if p.connected() {
			p.setProblem("")
			wait = m.t.retryMin
			m.refresh(ctx, p)
		} else if err := m.connect(ctx, p); err != nil {
			if ctx.Err() != nil {
				return
			}
			p.setProblem(reasonOf(err))
			// Up to a fifth either way, so two servers don't retry in step.
			next = time.Duration(float64(wait) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // G404: jitter
			wait = min(wait*2, m.t.retryMax)
		} else {
			next = m.t.retryMin
		}
		t := time.NewTimer(next)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-p.wake:
			t.Stop()
			// A connection just closed or opened, or the address changed.
			// Give a closed one a moment: the other side may be back first.
			select {
			case <-ctx.Done():
				return
			case <-time.After(m.t.retryMin / 4):
			}
		}
	}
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
		m.add(p, row.Fingerprint, c)
		at = []candidate{won}
	}
	if p.find(false) == nil {
		c, _, err := m.race(ctx, at, row.Fingerprint, protoReverse)
		if err != nil {
			return err
		}
		m.add(p, row.Fingerprint, c)
		go serveConn(c, m.handler(p, c))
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
	row := p.row
	duplicate := p.sawRun(h.RunID)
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

	if duplicate {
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
	if ip, err := netip.ParseAddr(h.YouAre); err == nil && IsPublicIP(ip) {
		m.mu.Lock()
		moved := m.observed.IsValid() && m.observed != ip.Unmap()
		m.observed = ip.Unmap()
		m.mu.Unlock()
		if moved {
			m.log.InfoContext(ctx, "linked servers: this server's public address changed")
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
		s = s[:32]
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
		if a, err := NormalizeAddress(r.Address); err == nil && r.OK {
			res.Open, res.Address = true, a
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
	var mu sync.Mutex
	var lastCheck time.Time
	mux.HandleFunc("POST "+pathCheck, func(w http.ResponseWriter, r *http.Request) {
		var req checkReply
		if !readJSON(w, r, &req) {
			return
		}
		mu.Lock()
		if time.Since(lastCheck) < m.checkLimit()*9/10 {
			mu.Unlock()
			http.Error(w, "too soon", http.StatusTooManyRequests)
			return
		}
		lastCheck = time.Now()
		mu.Unlock()
		addrs := make([]string, 0, maxAddresses)
		for _, q := range req.Results {
			if len(addrs) == 2*maxAddresses {
				break
			}
			addrs = append(addrs, q.Address)
		}
		// Only at public addresses, and only to see whether this peer's own
		// key answers there.
		addrs = m.usable(addrs)
		fp := p.snapshot().Fingerprint
		rep := checkReply{Results: asResults(addrs)}
		var wg sync.WaitGroup
		for i, a := range addrs {
			wg.Go(func() {
				t, err := m.dialPeer(r.Context(), a, false, fp, protoCheck)
				if err != nil {
					rep.Results[i].Reason = reasonOf(err)
					return
				}
				_ = t.Close()
				rep.Results[i].OK = true
			})
		}
		wg.Wait()
		writeJSON(w, rep)
	})
	mux.HandleFunc("POST "+pathUnlink, func(w http.ResponseWriter, r *http.Request) {
		row := p.snapshot()
		if err := m.cfg.Store.End(r.Context(), row.ID); err != nil {
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		m.log.InfoContext(r.Context(), "linked servers: ended by the other server", "server", row.DisplayName())
		writeJSON(w, struct{}{})
		m.Kick()
	})
	return mux
}

// accept runs the link port.
func (m *Manager) accept(ctx context.Context, ln net.Listener) {
	paired := func(fp Fingerprint) bool { return m.peer(fp) != nil }
	conf := listenTLS(m.id, paired, m.pairingOpen)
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
		done, ok := m.limit.start(ap.Addr(), time.Now())
		if !ok {
			_ = raw.Close()
			continue
		}
		go func() {
			t := tls.Server(raw, conf)
			hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
			err := t.HandshakeContext(hctx)
			cancel()
			done()
			if err != nil {
				_ = raw.Close()
				m.log.DebugContext(ctx, "linked servers: refused a connection", "from", ap.Addr().String(), "err", err)
				return
			}
			m.accepted(ctx, t)
		}()
	}
}

// accepted hands a proven connection to its peer.
func (m *Manager) accepted(ctx context.Context, t *tls.Conn) {
	cs := t.ConnectionState()
	fp, err := peerFingerprint(cs)
	if err != nil || cs.NegotiatedProtocol == protoCheck {
		_ = t.Close()
		return
	}
	pairing := cs.NegotiatedProtocol == protoPair
	p := m.peer(fp)
	if p == nil && !pairing {
		_ = t.Close() // unlinked a moment ago
		return
	}
	_ = t.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	if _, err := t.Write([]byte{accepted}); err != nil {
		_ = t.Close()
		return
	}
	_ = t.SetWriteDeadline(time.Time{})
	c := newConn(t, cs.NegotiatedProtocol == protoReverse, false, "")
	switch {
	case pairing:
		// An invite takes one request; nothing here lives long.
		stop := time.AfterFunc(2*callTimeout, func() { _ = c.Close() })
		defer stop.Stop()
		serveConn(c, m.pairHandler(fp, c))
		_ = c.Close()
	case c.out:
		if err := clientConn(c); err != nil {
			_ = c.Close()
			return
		}
		if err := m.greet(ctx, p, c); err != nil {
			_ = c.Close()
			return
		}
		m.add(p, fp, c)
		p.nudge()
	default:
		m.add(p, fp, c)
		p.nudge()
		serveConn(c, m.handler(p, c))
		_ = c.Close()
	}
}

func (m *Manager) pairHandler(fp Fingerprint, c *conn) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+pathPair, func(w http.ResponseWriter, r *http.Request) {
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
		p := Peer{Name: CleanName(req.Hello.Name), Fingerprint: fp, Version: cleanVersion(req.Hello.Version)}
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
		m.log.InfoContext(r.Context(), "linked servers: another server used an invite and is waiting for approval",
			"server", p.Name, "from", c.remote.String())
		m.Kick()
		writeJSON(w, pairReply{Name: CleanName(m.cfg.Name(r.Context()))})
	})
	return mux
}
