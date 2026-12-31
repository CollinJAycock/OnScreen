package mediastore

import (
	"context"
	"errors"
	"io"
)

// Errors about files on a linked server.
var (
	// ErrOffline: the linked server can't be reached right now.
	ErrOffline = errors.New("mediastore: the linked server can't be reached")
	// ErrRefused: it doesn't send the file now; see RefusedError.
	ErrRefused = errors.New("mediastore: the linked server doesn't send this file now")
)

// RefusedError is ErrRefused with the linked server's reason.
type RefusedError struct {
	// Reason is one of the Refused constants.
	Reason string
}

// Reasons of a RefusedError.
const (
	RefusedStreams     = "streams"     // as many are playing as that server allows
	RefusedStopped     = "stopped"     // its admin stopped this one
	RefusedConversions = "conversions" // it converts for as many as it allows, or can
	RefusedDirectOnly  = "direct_only" // it doesn't convert this
)

func (e *RefusedError) Error() string { return ErrRefused.Error() + ": " + e.Reason }
func (e *RefusedError) Unwrap() error { return ErrRefused }

// Remote reads files on linked servers: those whose key IsRemote. It is asked on behalf
// of whoever the context belongs to, since the other server checks what they may see.
type Remote interface {
	Open(ctx context.Context, key string) (io.ReadSeekCloser, error)
	Stat(ctx context.Context, key string) (FileInfo, error)
	// Address is where a program on this computer, ffmpeg or ffprobe, can read the
	// file. Nothing else can use it, and it lasts as long as this process.
	Address(ctx context.Context, key string) (string, error)
}

// Preparer is a file that can say, before anything was answered, whether a request for it is
// going to work: with its Range header.
type Preparer interface {
	Prepare(span string) error
}

// WithRemote has a Provider read files on linked servers through r. Returns p for
// chaining.
func (p *Provider) WithRemote(r Remote) *Provider {
	p.mu.Lock()
	p.remote = r
	p.mu.Unlock()
	return p
}

// remoteFor returns what reads key, if that is on a linked server. ErrNotFound without
// anything that could.
func (p *Provider) remoteFor(key string) (Remote, error) {
	if !IsRemote(key) {
		return nil, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.remote == nil {
		return nil, ErrNotFound
	}
	return p.remote, nil
}

// Input is what ffmpeg and ffprobe on this computer are given to read key: an address
// for a file on a linked server, and key itself otherwise.
func Input(ctx context.Context, s Store, key string) (string, error) {
	if !IsRemote(key) {
		return key, nil
	}
	if p, ok := s.(*Provider); ok {
		if r, err := p.remoteFor(key); err != nil {
			return "", err
		} else if r != nil {
			return r.Address(ctx, key)
		}
	}
	return "", ErrNotFound
}
