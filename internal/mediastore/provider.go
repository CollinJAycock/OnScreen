package mediastore

import (
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Provider is a hot-swappable Store: it delegates every call to the backend
// currently configured, and Set atomically replaces that backend when the admin
// changes storage settings — so the serving and transcode tiers pick up a new
// backend without a restart. Because it satisfies Store itself, handlers hold it
// via WithMediaStore exactly like any other backend and never learn it can swap.
//
// A plain RWMutex (not atomic.Value) guards the backend because the concrete
// type changes across a swap (Local ⇆ *S3), which atomic.Value forbids. Reads
// happen per stream request; the read-lock is uncontended except during the
// rare Set.
type Provider struct {
	mu     sync.RWMutex
	cur    Store
	remote Remote // files on linked servers; see WithRemote

	// presignBehindCDN lets ClientURL presign client URLs for a backend
	// that has a CDN base (see ClientPresigns); env S3_CLIENT_PRESIGN.
	presignBehindCDN atomic.Bool
}

var (
	_ Store  = (*Provider)(nil)
	_ Lister = (*Provider)(nil)
	_ Putter = (*Provider)(nil)

	_ StreamPutter = (*Provider)(nil)
	_ Deleter      = (*Provider)(nil)
	_ Presigner    = (*Provider)(nil)
)

// NewProvider returns a Provider serving from s, or from Local when s is nil.
func NewProvider(s Store) *Provider {
	if s == nil {
		s = Local{}
	}
	return &Provider{cur: s}
}

// WithClientPresignBehindCDN sets whether a backend with a CDN base still
// redirects clients to presigned bucket URLs (true) or streams their bytes
// through the app (false, the default). A backend with no CDN base always
// presigns. The operator opts in (S3_CLIENT_PRESIGN=true) once the bucket
// endpoint is reachable from every client and allows the web app's origin in
// its CORS rule. Returns p for chaining.
func (p *Provider) WithClientPresignBehindCDN(on bool) *Provider {
	p.presignBehindCDN.Store(on)
	return p
}

// Set replaces the active backend. A nil backend resets to Local (the safe
// default), so a misconfigured swap degrades to local serving rather than
// nil-panicking the serve path.
func (p *Provider) Set(s Store) {
	if s == nil {
		s = Local{}
	}
	p.mu.Lock()
	p.cur = s
	p.mu.Unlock()
}

func (p *Provider) current() Store {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cur
}

// IsLocal reports whether s reads from the local filesystem — either directly,
// or as the active backend behind a Provider. The scanner uses it to keep its
// optimised local directory walk (with subtree pruning) for local deployments
// and switch to store.Walk only for a remote backend.
func IsLocal(s Store) bool {
	if p, ok := s.(*Provider); ok {
		s = p.current()
	}
	_, ok := s.(Local)
	return ok
}

// Open implements Store.
func (p *Provider) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	if r, err := p.remoteFor(key); err != nil {
		return nil, err
	} else if r != nil {
		return r.Open(ctx, key)
	}
	return p.current().Open(ctx, key)
}

// Stat implements Store.
func (p *Provider) Stat(ctx context.Context, key string) (FileInfo, error) {
	if r, err := p.remoteFor(key); err != nil {
		return FileInfo{}, err
	} else if r != nil {
		return r.Stat(ctx, key)
	}
	return p.current().Stat(ctx, key)
}

// SignedURL implements Store. There is none for a file on a linked server: Input gives
// an address that only this computer can use.
func (p *Provider) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if IsRemote(key) {
		return "", nil
	}
	return p.current().SignedURL(ctx, key, ttl)
}

// PresignedURL implements Presigner by delegating to the active backend when it
// may presign for clients (ClientPresigns); otherwise "" (stream through the
// app), never its SignedURL.
func (p *Provider) PresignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if IsRemote(key) {
		return "", nil
	}
	return ClientURL(ctx, p, key, ttl)
}

// Walk implements Lister by delegating to the active backend when it supports
// listing. A backend that isn't a Lister yields a clear error rather than a
// panic, so a caller can fall back (e.g. the scanner keeps its local walk).
func (p *Provider) Walk(ctx context.Context, prefix string, fn func(ObjectInfo) error) error {
	cur := p.current()
	l, ok := cur.(Lister)
	if !ok {
		return fmt.Errorf("mediastore: backend %T does not support listing", cur)
	}
	return l.Walk(ctx, prefix, fn)
}

// Put implements Putter by delegating to the active backend when it supports
// writes; a backend that isn't a Putter yields a clear error rather than a panic.
func (p *Provider) Put(ctx context.Context, key string, data []byte) error {
	cur := p.current()
	pt, ok := cur.(Putter)
	if !ok {
		return fmt.Errorf("mediastore: backend %T does not support writes", cur)
	}
	return pt.Put(ctx, key, data)
}

// PutStream implements StreamPutter by delegating to the active backend when it
// supports streamed writes.
func (p *Provider) PutStream(ctx context.Context, key string, r io.Reader, size int64) error {
	cur := p.current()
	sp, ok := cur.(StreamPutter)
	if !ok {
		return fmt.Errorf("mediastore: backend %T does not support streamed writes", cur)
	}
	return sp.PutStream(ctx, key, r, size)
}

// Delete implements Deleter by delegating to the active backend when it
// supports deletes.
func (p *Provider) Delete(ctx context.Context, key string) error {
	cur := p.current()
	d, ok := cur.(Deleter)
	if !ok {
		return fmt.Errorf("mediastore: backend %T does not support deletes", cur)
	}
	return d.Delete(ctx, key)
}
