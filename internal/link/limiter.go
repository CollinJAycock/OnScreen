package link

import (
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// handshakeLimiter bounds what strangers can make the link port do: a
// handshake costs a signature. Each address gets a short burst and then one
// every two seconds; an IPv6 home counts as one address.
type handshakeLimiter struct {
	mu   sync.Mutex
	by   map[netip.Prefix]*limited
	slot chan struct{}
}

type limited struct {
	l    *rate.Limiter
	last time.Time
}

const (
	maxHandshakes   = 64
	maxTrackedAddrs = 4096
)

func newHandshakeLimiter() *handshakeLimiter {
	return &handshakeLimiter{by: map[netip.Prefix]*limited{}, slot: make(chan struct{}, maxHandshakes)}
}

// start reports whether a handshake from ip may begin; done ends it.
func (h *handshakeLimiter) start(ip netip.Addr, now time.Time) (done func(), ok bool) {
	ip = ip.Unmap()
	bits := 32
	if ip.Is6() {
		bits = 64
	}
	key, err := ip.Prefix(bits)
	if err != nil {
		return nil, false
	}
	h.mu.Lock()
	e := h.by[key]
	if e == nil {
		if len(h.by) >= maxTrackedAddrs {
			for k, v := range h.by {
				if now.Sub(v.last) > time.Minute {
					delete(h.by, k)
				}
			}
			if len(h.by) >= maxTrackedAddrs {
				h.mu.Unlock()
				return nil, false
			}
		}
		e = &limited{l: rate.NewLimiter(rate.Every(2*time.Second), 20)}
		h.by[key] = e
	}
	e.last = now
	allowed := e.l.AllowN(now, 1)
	h.mu.Unlock()
	if !allowed {
		return nil, false
	}
	select {
	case h.slot <- struct{}{}:
		return func() { <-h.slot }, true
	default:
		return nil, false
	}
}
