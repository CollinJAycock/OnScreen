package link

import (
	"context"
	"errors"
	"time"
)

// stagger is the head start each address gets over the next one.
const stagger = 300 * time.Millisecond

// race tries a peer's addresses in order, starting the next when one fails or
// has had its head start, and returns the first connection that completes. A
// peer may list several (a name, IPv4, IPv6) and a dead one takes seconds to
// give up on.
func (m *Manager) race(ctx context.Context, cands []candidate, want Fingerprint, proto string) (*conn, candidate, error) {
	if len(cands) == 0 {
		return nil, candidate{}, &dialError{ReasonNoAddress, errors.New("no address to try")}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops the losers
	type result struct {
		c   *conn
		at  candidate
		err error
	}
	results := make(chan result)
	start := func(at candidate) {
		go func() {
			c, err := m.dialPeer(ctx, at.address, at.typed, want, proto)
			select {
			case results <- result{c, at, err}:
			case <-ctx.Done():
				if c != nil {
					_ = c.Close()
				}
			}
		}()
	}
	next, waiting := 1, 1
	start(cands[0])
	t := time.NewTimer(stagger)
	defer t.Stop()
	more := func() {
		if next < len(cands) {
			start(cands[next])
			next++
			waiting++
			t.Reset(stagger)
		}
	}
	var worst error
	reason := ReasonNoAddress
	for {
		select {
		case <-ctx.Done():
			return nil, candidate{}, ctx.Err()
		case <-t.C:
			more()
		case r := <-results:
			if r.err == nil {
				return r.c, r.at, nil
			}
			waiting--
			if w := worse(reason, reasonOf(r.err)); w != reason || worst == nil {
				reason, worst = w, r.err
			}
			more()
			if waiting == 0 {
				return nil, candidate{}, &dialError{reason, worst}
			}
		}
	}
}
