package link

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// One node of a cluster holds the connections to linked servers (Manager). Relay lets the
// others use them: what a node wants from a linked server, it asks that one for.

// Holder is what holds the connections. *Manager satisfies it.
type Holder interface {
	Do(ctx context.Context, id uuid.UUID, method, path string, header http.Header, body io.Reader) (*http.Response, error)
	Check(ctx context.Context, id uuid.UUID)
	// Running: this node is the one.
	Running() bool
}

const (
	// RelayPath is where the others ask: RelayPath/{id}.
	RelayPath = "/internal/link"

	relayKey   = "link:relay"
	relayTTL   = 20 * time.Second
	relayEvery = 5 * time.Second
	// relayFor is how long an address is used again, and relayFresh how old a request may
	// be: the clocks of two nodes aren't the same.
	relayFor   = 3 * time.Second
	relayFresh = time.Minute
	relayBody  = 32 << 20

	headerRelayPath   = "X-Onscreen-Relay-Path"
	headerRelaySigned = "X-Onscreen-Relay-Signed"
	headerRelaySum    = "X-Onscreen-Relay-Sum" // of the body
	headerRelayGone   = "X-Onscreen-Relay-Gone"
	// relayed begins the headers that are meant for the linked server.
	relayed = "X-Onscreen-Relay-Header-"
	// relayCheck in place of a path has the connection looked at.
	relayCheck = "check"
)

// Relay makes requests to linked servers from any node. It implements the same as Manager
// does for whoever reads from them.
type Relay struct {
	links  Holder
	kv     KV
	secret []byte
	// address is where the other nodes reach this one, http(s)://host:port, or "".
	address func() string
	client  *http.Client
	now     func() time.Time

	mu     sync.Mutex
	at     time.Time
	holder string
}

// NewRelay builds it. secretKey is what all nodes of a server have in common.
func NewRelay(links Holder, kv KV, secretKey string, address func() string) *Relay {
	m := hmac.New(sha256.New, []byte(secretKey))
	m.Write([]byte("onscreen requests between the nodes of a server, for its links"))
	return &Relay{links: links, kv: kv, secret: m.Sum(nil), address: address, now: time.Now, client: &http.Client{
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			DisableCompression:  true, // it is passed on as it is
			MaxIdleConnsPerHost: 16,
			IdleConnTimeout:     time.Minute,
			// A node's certificate is for the name that people use. The request is signed, so
			// nothing is given away, and what comes back is another server's: nobody trusts
			// it.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // G402: see above
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Run tells the other nodes where this one is, while it holds the connections.
func (r *Relay) Run(ctx context.Context) {
	t := time.NewTicker(relayEvery)
	defer t.Stop()
	for {
		if a := r.address(); a != "" && r.kv != nil {
			_ = r.kv.Set(ctx, relayKey, a, relayTTL)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// find returns the node that holds the connections, "" when there is none.
func (r *Relay) find(ctx context.Context) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kv == nil || r.now().Sub(r.at) < relayFor {
		return r.holder
	}
	a, err := r.kv.Get(ctx, relayKey)
	if err != nil || r.address != nil && a == r.address() {
		a = "" // it was this one until a moment ago
	}
	r.holder, r.at = a, r.now()
	return a
}

// Do sends a request to a linked server, as Manager.Do does.
func (r *Relay) Do(ctx context.Context, id uuid.UUID, method, path string, header http.Header, body io.Reader) (*http.Response, error) {
	if res, err := r.links.Do(ctx, id, method, path, header, body); !errors.Is(err, ErrNotConnected) || r.links.Running() {
		return res, err
	}
	node := r.find(ctx)
	if node == "" {
		return nil, ErrNotConnected
	}
	var b []byte
	if body != nil {
		var err error
		if b, err = io.ReadAll(io.LimitReader(body, relayBody+1)); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, node+RelayPath+"/"+id.String(), bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	for k, v := range header {
		req.Header[http.CanonicalHeaderKey(relayed+k)] = v
	}
	at := strconv.FormatInt(r.now().Unix(), 10)
	req.Header.Set(headerRelayPath, path)
	sum := bodySum(b)
	req.Header.Set(headerRelaySum, sum)
	req.Header.Set(headerRelaySigned, at+"."+r.sign(method, id, path, at, sum))
	res, err := r.client.Do(req) //nolint:gosec // G107: one of this server's own nodes
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: ask the node that holds the links: %w", ErrNotConnected, err)
	}
	if res.Header.Get(headerRelayGone) != "" || res.StatusCode == http.StatusNotFound && res.Header.Get(headerRelayPath) == "" {
		_ = res.Body.Close()
		return nil, ErrNotConnected
	}
	return res, nil
}

// Check has the connection to a linked server looked at, as Manager.Check does.
func (r *Relay) Check(ctx context.Context, id uuid.UUID) {
	if r.links.Running() {
		r.links.Check(ctx, id)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*checkAnswer)
	defer cancel()
	if res, err := r.Do(ctx, id, http.MethodPost, relayCheck, nil, nil); err == nil {
		_ = res.Body.Close()
	}
}

func bodySum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (r *Relay) sign(method string, id uuid.UUID, path, at, sum string) string {
	m := hmac.New(sha256.New, r.secret)
	fmt.Fprintf(m, "%s\n%s\n%q\n%s\n%q", method, id, path, at, sum)
	return hex.EncodeToString(m.Sum(nil))
}

// signed checks that a request is from another node of this server, and from just now. It
// goes by what the request says its body is.
func (r *Relay) signed(req *http.Request, id uuid.UUID, path string) bool {
	at, sum, ok := strings.Cut(req.Header.Get(headerRelaySigned), ".")
	sent, err := strconv.ParseInt(at, 10, 64)
	return ok && err == nil && r.now().Sub(time.Unix(sent, 0)).Abs() < relayFresh && hmac.Equal([]byte(sum), []byte(r.sign(req.Method, id, path, at, req.Header.Get(headerRelaySum))))
}

// Serve answers another node: RelayPath/{id}.
func (r *Relay) Serve(w http.ResponseWriter, req *http.Request, id uuid.UUID) {
	path := req.Header.Get(headerRelayPath)
	// Anybody can ask here. Nothing is read of a request before it's clear that it is one
	// of this server's own.
	if path == "" || !r.signed(req, id, path) {
		http.NotFound(w, req)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, relayBody))
	if err != nil || bodySum(body) != req.Header.Get(headerRelaySum) {
		http.NotFound(w, req)
		return
	}
	w.Header().Set(headerRelayPath, "1") // so that a 404 is the linked server's
	if path == relayCheck {
		r.links.Check(req.Context(), id)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	header := http.Header{}
	for k, v := range req.Header {
		if name, ok := strings.CutPrefix(k, relayed); ok {
			header[http.CanonicalHeaderKey(name)] = v
		}
	}
	res, err := r.links.Do(req.Context(), id, req.Method, path, header, bytes.NewReader(body))
	if err != nil {
		w.Header().Set(headerRelayGone, "1")
		http.Error(w, "not connected", http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	for k, v := range res.Header {
		switch k {
		case "Connection", "Transfer-Encoding", "Keep-Alive", "Trailer", "Upgrade":
		default:
			w.Header()[k] = v
		}
	}
	w.WriteHeader(res.StatusCode)
	flush := http.NewResponseController(w)
	buf := make([]byte, 64<<10)
	for {
		n, err := res.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			_ = flush.Flush()
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler) // so that nobody takes it for all of it
		}
	}
}
