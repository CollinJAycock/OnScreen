package link

import (
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// handshakeLimiter bounds what strangers can make the link port do: a
// handshake costs a signature. Each address gets a short burst and then one
// every two seconds, and may have a few under way at once, so one stranger
// can't use up the slots by stalling. An IPv6 home counts as one address, and
// a /48 (what a stranger can easily have thousands of homes' worth of) has a
// limit of its own.
//
// Addresses linked servers were last seen at have slots of their own, so a
// flood from elsewhere can't keep a linked server out.
type handshakeLimiter struct {
	mu    sync.Mutex
	addrs map[netip.Prefix]*bucket
	nets  map[netip.Prefix]*bucket // IPv6 /48s
	slots chan struct{}
	known chan struct{}
}

type bucket struct {
	l      *rate.Limiter
	last   time.Time
	active int
	max    int
}

const (
	maxHandshakes        = 256
	maxKnownHandshakes   = 32
	maxHandshakesPerAddr = 8
	maxHandshakesPerNet  = 32
	maxTracked           = 4096
)

func newHandshakeLimiter() *handshakeLimiter {
	return &handshakeLimiter{
		addrs: map[netip.Prefix]*bucket{}, nets: map[netip.Prefix]*bucket{},
		slots: make(chan struct{}, maxHandshakes), known: make(chan struct{}, maxKnownHandshakes),
	}
}

// addrKey is what counts as one address: an IPv4 address or an IPv6 /64.
func addrKey(ip netip.Addr) netip.Prefix {
	ip = ip.Unmap().WithZone("")
	bits := 32
	if ip.Is6() {
		bits = 64
	}
	p, _ := ip.Prefix(bits)
	return p
}

// get finds or makes a bucket. A full table drops an idle entry rather than
// turning newcomers away.
func get(m map[netip.Prefix]*bucket, key netip.Prefix, limit int, every time.Duration, burst int) *bucket {
	if b := m[key]; b != nil {
		return b
	}
	if len(m) >= maxTracked {
		// Map order is random: the oldest idle one of a sample will do.
		var victim netip.Prefix
		var oldest *bucket
		seen := 0
		for k, b := range m {
			if b.active == 0 && (oldest == nil || b.last.Before(oldest.last)) {
				victim, oldest = k, b
			}
			if seen++; seen >= 32 && oldest != nil {
				break
			}
		}
		if oldest != nil {
			delete(m, victim)
		}
	}
	b := &bucket{l: rate.NewLimiter(rate.Every(every), burst), max: limit}
	m[key] = b
	return b
}

// start reports whether a handshake from ip may begin; done ends it. known
// marks an address a linked server was seen at.
func (h *handshakeLimiter) start(ip netip.Addr, known bool, now time.Time) (done func(), ok bool) {
	ip = ip.Unmap()
	h.mu.Lock()
	defer h.mu.Unlock()
	var use []*bucket
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		// Inside: the local network, or a proxy in front (Docker's, for
		// IPv6) that stands for everybody.
		use = append(use, get(h.addrs, addrKey(ip), maxHandshakes/2, 100*time.Millisecond, 100))
	} else {
		use = append(use, get(h.addrs, addrKey(ip), maxHandshakesPerAddr, 2*time.Second, 20))
		if ip.Is6() && !known {
			net, _ := ip.WithZone("").Prefix(48)
			use = append(use, get(h.nets, net, maxHandshakesPerNet, 500*time.Millisecond, 60))
		}
	}
	for _, b := range use {
		b.last = now
	}
	for _, b := range use {
		if b.active >= b.max || !b.l.AllowN(now, 1) {
			return nil, false
		}
	}
	slots := h.slots
	if known {
		slots = h.known
	}
	select {
	case slots <- struct{}{}:
	default:
		return nil, false
	}
	for _, b := range use {
		b.active++
	}
	return func() {
		<-slots
		h.mu.Lock()
		for _, b := range use {
			b.active--
		}
		h.mu.Unlock()
	}, true
}
