package link

import (
	"context"
	"encoding/json"
	"time"
)

// KV is the shared store the status travels through. *valkey.Client
// satisfies it.
type KV interface {
	Set(ctx context.Context, key string, value any, ttl time.Duration) error
	Get(ctx context.Context, key string) (string, error)
}

const (
	sharedStatusKey = "links:status"
	publishEvery    = 5 * time.Second
	sharedStatusTTL = 20 * time.Second
)

// SharedStatus carries the live state from the node that runs the links to
// the one an admin's request lands on.
type SharedStatus struct{ KV KV }

// Publish stores st. Best effort.
func (s SharedStatus) Publish(ctx context.Context, st Status) {
	if s.KV == nil {
		return
	}
	if b, err := json.Marshal(st); err == nil {
		_ = s.KV.Set(ctx, sharedStatusKey, string(b), sharedStatusTTL)
	}
}

// Load reads the last published state; false when no node is running links.
func (s SharedStatus) Load(ctx context.Context) (Status, bool) {
	if s.KV == nil {
		return Status{}, false
	}
	raw, err := s.KV.Get(ctx, sharedStatusKey)
	if err != nil || raw == "" {
		return Status{}, false
	}
	var st Status
	if json.Unmarshal([]byte(raw), &st) != nil {
		return Status{}, false
	}
	return st, true
}
