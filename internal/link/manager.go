package link

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Settings is the admin's choice (Settings ▸ Linked servers).
type Settings struct {
	Enabled bool
	// Accept opens the link port. A home that can't open one leaves it off
	// and only connects out.
	Accept bool
	// Port is the public port peers are told; 0 = the listen port.
	Port int
	// Addresses are this server's own names or public addresses.
	Addresses []string
}

// Config is the manager's fixed wiring.
type Config struct {
	Identity   *Identity
	Store      Store
	Settings   func(ctx context.Context) Settings
	Name       func(ctx context.Context) string
	Version    string
	ListenAddr string
	// Outpost: this server is one. It has one link, to its main server, and
	// is linked with a setup code.
	Outpost bool
	// Router reports the public address and port the router gave us, when
	// automatic port mapping is on. Optional.
	Router func(ctx context.Context) (netip.AddrPort, bool)
	// Serve answers a linked server's requests that aren't about the link
	// itself (internal/linkshare). Linked is told when a link comes up.
	// Optional.
	Serve  func(p Peer) http.Handler
	Linked func(p Peer)
	// Publish and Shared carry the live state between the nodes of a
	// cluster (SharedStatus). Optional.
	Publish func(ctx context.Context, st Status)
	Shared  func(ctx context.Context) (Status, bool)
	Logger  *slog.Logger
}

type timing struct {
	poll, retryMin, retryMax, refresh, checkEvery time.Duration
	// checkTime is how long a port test for a peer takes when an address
	// didn't work, whatever the reason was.
	checkTime time.Duration
}

// Manager keeps this server connected to its peers. One node of a cluster
// runs it (the master instance).
type Manager struct {
	cfg    Config
	id     *Identity
	log    *slog.Logger
	runID  string
	t      timing
	kick   chan struct{}
	limit  *handshakeLimiter
	dialer func(typed bool) *net.Dialer
	usable func([]string) []string
	local6 func() []netip.Addr

	inviteMu sync.Mutex
	invites  []OpenInvite
	inviteAt time.Time
	pairing  map[netip.Prefix]int // connections presenting an invite

	// roots are the certificate authorities for web addresses. nil: the system's.
	roots *x509.CertPool

	mu        sync.Mutex
	running   bool
	ctx       context.Context //nolint:containedctx // of Run
	way       context.Context //nolint:containedctx // of connections that come in at the web address; nil while none may
	wayOff    context.CancelFunc
	set       Settings
	peers     map[Fingerprint]*peerState
	removed   map[Fingerprint]bool // outposts that an admin removed
	ln        net.Listener
	listenErr string
	port      PortCheck
}

// New builds a manager. Nothing listens or connects until Run.
func New(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	var run [8]byte
	_, _ = rand.Read(run[:])
	return &Manager{
		cfg: cfg, id: cfg.Identity, log: cfg.Logger, runID: hex.EncodeToString(run[:]),
		t:      timing{poll: 30 * time.Second, retryMin: time.Second, retryMax: time.Minute, refresh: 5 * time.Minute, checkEvery: 24 * time.Hour, checkTime: 6 * time.Second},
		kick:   make(chan struct{}, 1),
		limit:  newHandshakeLimiter(),
		dialer: func(typed bool) *net.Dialer { return dialer(typed, dialTimeout) },
		usable: publicOnly,
		local6: localIPv6,
		peers:  map[Fingerprint]*peerState{}, pairing: map[netip.Prefix]int{},
	}
}

// Fingerprint names this server.
func (m *Manager) Fingerprint() Fingerprint { return m.id.Fingerprint }

// Running reports whether this node holds the connections.
func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Kick re-reads the settings and the peers now (they were just changed).
func (m *Manager) Kick() {
	m.inviteMu.Lock()
	m.inviteAt = time.Time{}
	m.inviteMu.Unlock()
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Run keeps the links up until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	m.mu.Lock()
	m.running, m.ctx = true, ctx
	m.mu.Unlock()
	defer func() {
		m.stop()
		m.mu.Lock()
		m.setWay(Settings{})
		m.running = false
		m.mu.Unlock()
	}()
	if m.cfg.Publish != nil {
		go func() {
			t := time.NewTicker(publishEvery)
			defer t.Stop()
			for {
				m.cfg.Publish(ctx, m.Status(ctx))
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	tick := time.NewTicker(m.t.poll)
	defer tick.Stop()
	for {
		m.sync(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-m.kick:
		}
	}
}

func (m *Manager) stop() {
	m.mu.Lock()
	ln, peers := m.ln, m.peers
	m.ln, m.peers = nil, map[Fingerprint]*peerState{}
	m.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	for _, p := range peers {
		p.stop()
	}
}

// sync brings the listener and the peers in line with the settings and the
// database.
func (m *Manager) sync(ctx context.Context) {
	set := m.cfg.Settings(ctx)
	if !set.Enabled {
		m.mu.Lock()
		m.set, m.listenErr, m.port = set, "", PortCheck{}
		m.setWay(set)
		m.mu.Unlock()
		m.stop()
		return
	}
	m.listen(ctx, set)

	rows, err := m.cfg.Store.Peers(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.WarnContext(ctx, "linked servers: list", "err", err)
		}
		return // keep what is running
	}
	removed, err := m.cfg.Store.Removed(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.WarnContext(ctx, "linked servers: list removed outposts", "err", err)
		}
		return
	}
	m.mu.Lock()
	m.removed = make(map[Fingerprint]bool, len(removed))
	for _, fp := range removed {
		m.removed[fp] = true
	}
	want := make(map[Fingerprint]bool, len(rows))
	var gone []*peerState
	for _, row := range rows {
		if !row.mayConnect() {
			continue
		}
		want[row.Fingerprint] = true
		if p := m.peers[row.Fingerprint]; p != nil {
			p.update(row)
			continue
		}
		pctx, cancel := context.WithCancel(ctx)
		p := newPeerState(row, cancel, m.t.poll/6)
		m.peers[row.Fingerprint] = p
		go m.keepConnected(pctx, p)
	}
	for fp, p := range m.peers {
		if !want[fp] {
			gone = append(gone, p)
			delete(m.peers, fp)
		}
	}
	m.mu.Unlock()
	for _, p := range gone {
		go m.goodbye(ctx, p)
	}
}

// wasRemoved reports whether the key is one of an outpost that an admin removed.
func (m *Manager) wasRemoved(fp Fingerprint) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removed[fp]
}

// goodbye drops a peer that is no longer linked. It tells the other side
// first, so its admin sees "ended" and not a server that never answers. Best
// effort: the peer is refused from now on anyway.
func (m *Manager) goodbye(ctx context.Context, p *peerState) {
	p.mu.Lock()
	row, told := p.row, p.told
	p.mu.Unlock()
	tell := func(c *conn) bool {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return call(ctx, c, pathUnlink, struct{}{}, nil) == nil
	}
	if c := p.outgoing(); c != nil && !told {
		told = tell(c)
	}
	p.stop()
	if told {
		return
	}
	// The connection may have died without anyone noticing yet.
	m.mu.Lock()
	again := !m.set.Enabled || m.peers[row.Fingerprint] != nil
	m.mu.Unlock()
	if again {
		return
	}
	c, _, err := m.race(ctx, candidates(row), row.Fingerprint, protoForward)
	if err != nil {
		return
	}
	defer c.Close()
	if clientConn(c) == nil {
		tell(c)
	}
}

func (m *Manager) listen(ctx context.Context, set Settings) {
	m.mu.Lock()
	changed := m.set.Accept != set.Accept || m.set.Port != set.Port || !slices.Equal(m.set.Addresses, set.Addresses)
	m.set = set
	m.setWay(set)
	if changed {
		m.port = PortCheck{}
	}
	peers := make([]*peerState, 0, len(m.peers))
	for _, p := range m.peers {
		peers = append(peers, p)
	}
	ln := m.ln
	if !set.Accept {
		m.ln, m.listenErr = nil, ""
	}
	m.mu.Unlock()
	if changed {
		// Tell connected peers now where to find this server.
		defer func() {
			for _, p := range peers {
				p.mu.Lock()
				p.greeted = time.Time{}
				p.mu.Unlock()
				p.nudge()
			}
		}()
	}
	switch {
	case !set.Accept && ln != nil:
		_ = ln.Close()
		m.log.InfoContext(ctx, "linked servers: link port closed")
	case set.Accept && ln == nil:
		nl, err := (&net.ListenConfig{}).Listen(ctx, "tcp", m.cfg.ListenAddr)
		m.mu.Lock()
		if err != nil {
			first := m.listenErr == ""
			m.listenErr = err.Error()
			m.mu.Unlock()
			if first {
				m.log.ErrorContext(ctx, "linked servers: can't open the link port", "addr", m.cfg.ListenAddr, "err", err)
			}
			return
		}
		m.ln, m.listenErr = nl, ""
		m.mu.Unlock()
		m.log.InfoContext(ctx, "linked servers: link port open", "addr", nl.Addr().String())
		go m.accept(ctx, nl)
	}
}

func (m *Manager) peer(fp Fingerprint) *peerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peers[fp]
}

// ErrNotConnected means a linked server can't be asked anything right now, or
// that another node holds the links.
var ErrNotConnected = errors.New("link: not connected")

// Do sends a request to a linked server. The caller closes the body.
func (m *Manager) Do(ctx context.Context, id uuid.UUID, method, path string, header http.Header, body io.Reader) (*http.Response, error) {
	m.mu.Lock()
	var p *peerState
	for _, q := range m.peers {
		if q.snapshot().ID == id {
			p = q
		}
	}
	m.mu.Unlock()
	if p == nil {
		return nil, ErrNotConnected
	}
	c := p.outgoing()
	if c == nil {
		return nil, ErrNotConnected
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://link"+path, body)
	if err != nil {
		return nil, err
	}
	if header != nil {
		req.Header = header
	}
	return c.cc.RoundTrip(req)
}

// checkAnswer is how long a connection has to answer Check. Even on a slow line that is
// full of video, a ping gets through in less.
const checkAnswer = 5 * time.Second

// Check looks whether a peer still answers on the connection that Do uses. If not, both
// are closed, so that it connects again at once: noticing that by itself takes up to 40
// seconds, and somebody is waiting for their film.
func (m *Manager) Check(ctx context.Context, id uuid.UUID) {
	m.mu.Lock()
	var p *peerState
	for _, q := range m.peers {
		if q.snapshot().ID == id {
			p = q
		}
	}
	m.mu.Unlock()
	if p == nil || !p.checking.TryLock() {
		return
	}
	defer p.checking.Unlock()
	c := p.outgoing()
	if c == nil {
		return
	}
	at := time.Now()
	ctx, cancel := context.WithTimeout(ctx, checkAnswer)
	defer cancel()
	if err := c.cc.Ping(ctx); err != nil {
		m.log.InfoContext(ctx, "linked servers: a connection doesn't answer any more", "server", p.snapshot().DisplayName())
		p.hangUp(at)
	}
}

// usableInvites is what the link port accepts right now, read from the
// database at most every few seconds: strangers can trigger this.
func (m *Manager) usableInvites() []OpenInvite {
	m.inviteMu.Lock()
	defer m.inviteMu.Unlock()
	if now := time.Now(); now.Sub(m.inviteAt) > 5*time.Second {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		inv, err := m.cfg.Store.UsableInvites(ctx, now)
		if err != nil {
			inv = nil
		}
		m.invites, m.inviteAt = inv, now
	}
	return m.invites
}

// recognises reports whether an invite and its secret are ones we made. It
// never asks the database about what a stranger sent.
func (m *Manager) recognises(id uuid.UUID, secret Secret) bool {
	for _, i := range m.usableInvites() {
		if i.ID == id && secret.Matches(i.SecretHash) {
			return true
		}
	}
	return false
}

const (
	maxPairing        = 64
	maxPairingPerAddr = 2
	pairingTime       = 10 * time.Second
)

// startPairing takes a place for a connection from a key that isn't linked.
// There are none unless an invite is open.
func (m *Manager) startPairing(from netip.Addr) (done func(), ok bool) {
	if len(m.usableInvites()) == 0 {
		return nil, false
	}
	key, limit := addrKey(from), maxPairingPerAddr
	if from.IsPrivate() {
		limit = maxPairing // a proxy in front may stand for everybody
	}
	m.inviteMu.Lock()
	defer m.inviteMu.Unlock()
	total := 0
	for _, n := range m.pairing {
		total += n
	}
	if total >= maxPairing || m.pairing[key] >= limit {
		return nil, false
	}
	m.pairing[key]++
	return func() {
		m.inviteMu.Lock()
		defer m.inviteMu.Unlock()
		if m.pairing[key]--; m.pairing[key] == 0 {
			delete(m.pairing, key)
		}
	}, true
}

// publicPort is the port peers should use.
func (m *Manager) publicPort(set Settings) int {
	if set.Port > 0 {
		return set.Port
	}
	if _, p, err := net.SplitHostPort(m.cfg.ListenAddr); err == nil {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return n
		}
	}
	return DefaultPort
}

// ownAddresses is where peers can reach this server, best first: what the
// admin typed, what the router says, what peers have seen, and this machine's
// own IPv6 addresses. Web addresses come last, because what goes there takes a
// way around. Whether they work is for the port check to find out.
func (m *Manager) ownAddresses(ctx context.Context, set Settings) []string {
	if !set.Accept {
		return nil
	}
	port := m.publicPort(set)
	var out, web []string
	add := func(a string) {
		n, err := NormalizeAddress(a)
		switch {
		case err != nil:
		case isWeb(n):
			if !slices.Contains(web, n) && len(web) < maxAddresses {
				web = append(web, n)
			}
		case !slices.Contains(out, n) && len(out)+len(web) < maxAddresses:
			out = append(out, n)
		}
	}
	for _, a := range set.Addresses {
		if _, _, err := net.SplitHostPort(a); err != nil && !strings.Contains(a, "://") {
			a = net.JoinHostPort(trimBrackets(a), strconv.Itoa(port))
		}
		add(a)
	}
	if m.cfg.Router != nil {
		if ap, ok := m.cfg.Router(ctx); ok && IsPublicIP(ap.Addr()) {
			add(ap.String())
		}
	}
	if seen := m.observed(); seen.IsValid() {
		add(net.JoinHostPort(seen.String(), strconv.Itoa(port)))
	}
	for _, ip := range m.local6() {
		add(net.JoinHostPort(ip.String(), strconv.Itoa(port)))
	}
	return append(out, web...)
}

// observed is this server's public address as its peers see it, once two of
// them agree. The word of one isn't enough: this goes into invites and to
// other peers, and would let that one send them to an address of its choice.
func (m *Manager) observed() netip.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[netip.Addr]bool{}
	for _, p := range m.peers {
		a := p.sees()
		if a.IsValid() && seen[a] {
			return a
		}
		seen[a] = true
	}
	return netip.Addr{}
}

// known reports whether a linked server was last seen at ip.
func (m *Manager) known(ip netip.Addr) bool {
	key := addrKey(ip)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.peers {
		if p.wasAt(key) {
			return true
		}
	}
	return false
}

// localIPv6 lists this machine's public IPv6 addresses, two at most: privacy
// extensions can give an interface many. There are none inside a container on
// Docker's default network.
func localIPv6() []netip.Addr {
	var out []netip.Addr
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if ip, ok := netip.AddrFromSlice(n.IP); ok && ip.Is6() && !ip.Is4In6() && IsPublicIP(ip) {
			if out = append(out, ip); len(out) == 2 {
				break
			}
		}
	}
	return out
}

// addresses is ownAddresses from any node: what peers have seen is known only
// to the node running the links.
func (m *Manager) addresses(ctx context.Context, set Settings) []string {
	m.mu.Lock()
	running := m.running
	m.mu.Unlock()
	if !running && m.cfg.Shared != nil {
		if st, ok := m.cfg.Shared(ctx); ok && len(st.Addresses) > 0 && set.Accept {
			return st.Addresses
		}
	}
	return m.ownAddresses(ctx, set)
}

func trimBrackets(s string) string {
	if len(s) > 1 && s[0] == '[' && s[len(s)-1] == ']' {
		return s[1 : len(s)-1]
	}
	return s
}

func (m *Manager) hello(ctx context.Context, to *conn) hello {
	m.mu.Lock()
	set := m.set
	m.mu.Unlock()
	h := hello{Name: CleanName(m.cfg.Name(ctx)), Version: m.cfg.Version, RunID: m.runID, Accepts: set.Accept}
	if set.Accept {
		h.Port = m.publicPort(set)
		h.Addresses = m.addresses(ctx, set)
	}
	if to != nil && !to.dialed && to.remote.IsValid() {
		h.YouAre = to.remote.String()
	}
	return h
}

// PeerStatus is one link's live state.
type PeerStatus struct {
	ID        uuid.UUID `json:"id"`
	Connected bool      `json:"connected"`
	// Outbound: this server opened the connection.
	Outbound  bool       `json:"outbound"`
	Address   string     `json:"address,omitempty"`
	Since     *time.Time `json:"since,omitempty"`
	RTTMillis int        `json:"rtt_ms,omitempty"`
	Problem   string     `json:"problem,omitempty"`
	ProblemAt *time.Time `json:"problem_at,omitempty"`
}

// PortCheck is what another server found when it tried this one's port.
type PortCheck struct {
	Checked bool       `json:"checked"`
	Open    bool       `json:"open"`
	Address string     `json:"address,omitempty"`
	By      string     `json:"by,omitempty"`
	At      *time.Time `json:"at,omitempty"`
	asked   string
}

// Status is the live state, for the settings page.
type Status struct {
	Running     bool         `json:"running"`
	Listening   bool         `json:"listening"`
	ListenError string       `json:"listen_error,omitempty"`
	Addresses   []string     `json:"addresses"`
	Port        PortCheck    `json:"port"`
	Peers       []PeerStatus `json:"peers"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

// Status returns the live state: this node's when it runs the links, else what
// the node that does last published.
func (m *Manager) Status(ctx context.Context) Status {
	m.mu.Lock()
	if !m.running && m.cfg.Shared != nil {
		m.mu.Unlock()
		if st, ok := m.cfg.Shared(ctx); ok {
			return st
		}
		m.mu.Lock()
	}
	st := Status{Running: m.running, Listening: m.ln != nil, ListenError: m.listenErr, Port: m.port, UpdatedAt: time.Now().UTC(), Peers: []PeerStatus{}}
	set := m.set
	peers := make([]*peerState, 0, len(m.peers))
	for _, p := range m.peers {
		peers = append(peers, p)
	}
	m.mu.Unlock()
	st.Addresses = m.ownAddresses(ctx, set)
	if st.Addresses == nil {
		st.Addresses = []string{}
	}
	for _, p := range peers {
		st.Peers = append(st.Peers, p.status())
	}
	return st
}

// Errors Accept can return beside the code's own.
var (
	// ErrNoWayIn: their server can't be reached, and this one has no address
	// to put in a reply code.
	ErrNoWayIn = errors.New("link: neither server can reach the other")
	// ErrDisabled: linking is turned off.
	ErrDisabled = errors.New("link: linked servers is turned off")
	// ErrMainUnreachable: an outpost can't reach the server that made its code.
	ErrMainUnreachable = errors.New("link: the main server can't be reached")
	// ErrHasMain: an outpost belongs to one server at a time.
	ErrHasMain = errors.New("link: this outpost has a main server already")
)

// Accepted is the outcome of using an invite.
type Accepted struct {
	Peer Peer
	// ReplyCode is set when their server couldn't be reached: the admin sends
	// it back, and the other server connects here instead.
	ReplyCode string
	// Problem says why their server couldn't be reached.
	Problem string
}

// Accept uses a code the admin pasted. typed is an address the admin entered
// for the other server, if any. It works on any node: it makes its own
// connection and leaves the result in the database for the running manager.
func (m *Manager) Accept(ctx context.Context, code Code, typed string) (Accepted, error) {
	set := m.cfg.Settings(ctx)
	if !set.Enabled {
		return Accepted{}, ErrDisabled
	}
	m.mu.Lock()
	if !m.running {
		m.set = set // a node that doesn't run the links still says hello
	}
	m.mu.Unlock()
	switch {
	case code.Fingerprint == m.id.Fingerprint:
		return Accepted{}, ErrCodeSelf
	case code.Outpost && !m.cfg.Outpost:
		return Accepted{}, ErrCodeOutpost
	case m.cfg.Outpost && !code.Outpost:
		return Accepted{}, ErrCodeServer
	}
	if m.cfg.Outpost {
		if err := m.onlyMain(ctx, code.Fingerprint); err != nil {
			return Accepted{}, err
		}
	}
	now := time.Now()
	if now.After(code.Expires) {
		return Accepted{}, ErrCodeExpired
	}
	p := Peer{Name: code.Name, Fingerprint: code.Fingerprint, Learned: m.usable(code.Addresses), Kind: KindServer}
	if m.cfg.Outpost {
		p.Kind = KindMain
	}
	if typed != "" {
		a, err := NormalizeAddress(typed)
		if err != nil {
			return Accepted{}, err
		}
		p.Addresses = []string{a}
	}
	if code.Reply {
		// They hold our invite's secret, and an admin here pasted the code:
		// both sides have agreed.
		saved, err := m.cfg.Store.ClaimInvite(ctx, code.InviteID, code.Secret, p, now)
		if err != nil {
			return Accepted{}, err
		}
		if err := m.cfg.Store.Activate(ctx, saved.ID); err != nil {
			return Accepted{}, err
		}
		saved.Status = StatusActive
		m.Kick()
		return Accepted{Peer: saved}, nil
	}

	p.Status = StatusAwaitingPeer
	problem := ""
	c, at, err := m.race(ctx, candidates(p), code.Fingerprint, protoPair)
	switch {
	case err == nil:
		name, err := m.pair(ctx, c, code)
		if err != nil {
			var se *statusError
			if errors.As(err, &se) && se.code == http.StatusForbidden {
				return Accepted{}, ErrInviteInvalid
			}
			return Accepted{}, err
		}
		if n := CleanName(name); n != "" {
			p.Name = n
		}
		p.LastAddress = at.address
		saved, err := m.cfg.Store.SavePeer(ctx, p)
		if err != nil {
			return Accepted{}, err
		}
		m.Kick()
		return Accepted{Peer: saved}, nil
	case ctx.Err() != nil:
		return Accepted{}, ctx.Err()
	case reasonOf(err) == ReasonRefused:
		return Accepted{}, ErrInviteInvalid // the right server, with no invite open
	default:
		problem = reasonOf(err)
	}
	if m.cfg.Outpost {
		return Accepted{Problem: problem}, ErrMainUnreachable // it is always the outpost that connects
	}
	own := m.addresses(ctx, set)
	if len(own) == 0 {
		return Accepted{Problem: problem}, ErrNoWayIn
	}
	saved, err := m.cfg.Store.SavePeer(ctx, p)
	if err != nil {
		return Accepted{}, err
	}
	m.Kick()
	reply := Code{Reply: true, InviteID: code.InviteID, Secret: code.Secret, Fingerprint: m.id.Fingerprint,
		Expires: code.Expires, Name: m.cfg.Name(ctx), Addresses: own}
	return Accepted{Peer: saved, ReplyCode: reply.Encode(), Problem: problem}, nil
}

// Invite returns the code for a stored invite.
func (m *Manager) Invite(ctx context.Context, id uuid.UUID, secret Secret, expires time.Time) string {
	return m.code(ctx, id, secret, expires, false)
}

// SetupCode returns the code for an outpost, like Invite. ErrNoWayIn if this
// server has no address to put into it: an outpost never waits for a connection.
func (m *Manager) SetupCode(ctx context.Context, id uuid.UUID, secret Secret, expires time.Time) (string, error) {
	if len(m.addresses(ctx, m.cfg.Settings(ctx))) == 0 {
		return "", ErrNoWayIn
	}
	return m.code(ctx, id, secret, expires, true), nil
}

func (m *Manager) code(ctx context.Context, id uuid.UUID, secret Secret, expires time.Time, outpost bool) string {
	set := m.cfg.Settings(ctx)
	m.Kick()
	return Code{Outpost: outpost, InviteID: id, Secret: secret, Fingerprint: m.id.Fingerprint, Expires: expires,
		Name: m.cfg.Name(ctx), Addresses: m.addresses(ctx, set)}.Encode()
}

// onlyMain makes sure that an outpost has one main server.
func (m *Manager) onlyMain(ctx context.Context, fp Fingerprint) error {
	peers, err := m.cfg.Store.Peers(ctx)
	if err != nil {
		return err
	}
	for _, p := range peers {
		if p.Status != StatusEnded && p.Fingerprint != fp {
			return ErrHasMain
		}
	}
	return nil
}

// pair presents an invite on a connection to the server that made it.
func (m *Manager) pair(ctx context.Context, c *conn, code Code) (string, error) {
	defer c.Close()
	if err := clientConn(c); err != nil {
		return "", err
	}
	var rep pairReply
	err := call(ctx, c, pathPair, pairRequest{InviteID: code.InviteID.String(), Secret: code.Secret[:], Outpost: code.Outpost, Hello: m.hello(ctx, nil)}, &rep)
	return rep.Name, err
}
