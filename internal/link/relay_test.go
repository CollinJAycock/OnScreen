package link

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// memory is what the nodes have in common.
type memory struct {
	mu sync.Mutex
	m  map[string]string
}

func (k *memory) Set(_ context.Context, key string, v any, _ time.Duration) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = v.(string)
	return nil
}

func (k *memory) Get(_ context.Context, key string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.m[key], nil
}

// holds is a node that has the connections, or doesn't.
type holds struct {
	yes     bool
	answer  func(method, path string, h http.Header, body []byte) (*http.Response, error)
	checked []uuid.UUID
}

func (h *holds) Running() bool                                           { return h.yes }
func (h *holds) Check(_ context.Context, id uuid.UUID)                   { h.checked = append(h.checked, id) }
func (h *holds) ServeWeb(http.ResponseWriter, *http.Request, netip.Addr) {}
func (h *holds) Do(_ context.Context, _ uuid.UUID, method, path string, header http.Header, body io.Reader) (*http.Response, error) {
	if !h.yes {
		return nil, ErrNotConnected
	}
	b, _ := io.ReadAll(body)
	return h.answer(method, path, header, b)
}

func replied(code int, h http.Header, body io.Reader) *http.Response {
	return &http.Response{StatusCode: code, Header: h, Body: io.NopCloser(body)}
}

// Another node gets the same answers as the one that holds the connections.
func TestRelay(t *testing.T) {
	id, kv := uuid.New(), &memory{m: map[string]string{}}
	var srv *httptest.Server
	one := &holds{yes: true}
	first := NewRelay(one, kv, "secret", func() string { return srv.URL })
	serve := func(w http.ResponseWriter, r *http.Request) {
		got, err := uuid.Parse(strings.TrimPrefix(r.URL.Path, RelayPath+"/"))
		if err != nil {
			t.Error(err)
		}
		first.Serve(w, r, got)
	}
	srv = httptest.NewServer(http.HandlerFunc(serve))
	defer func() { srv.CloseClientConnections(); srv.Close() }()
	other := &holds{}
	second := NewRelay(other, kv, "secret", func() string { return "http://second" })
	if _, err := second.Do(t.Context(), id, "GET", "/x", nil, nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("before anybody holds them: %v", err)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	first.Run(ctx) // says where it is once
	second.at = time.Time{}

	ask := func(method, path string, h http.Header, body io.Reader) (*http.Response, error) {
		res, err := second.Do(t.Context(), id, method, path, h, body)
		if err == nil {
			t.Cleanup(func() { _ = res.Body.Close() })
		}
		return res, err
	}
	var seen string
	film := bytes.Repeat([]byte("film"), 100_000)
	one.answer = func(method, path string, h http.Header, body []byte) (*http.Response, error) {
		seen = method + " " + path + " " + h.Get("Range") + " " + h.Get("X-Onscreen-Viewer") + " " + string(body)
		if len(h) != 2 {
			t.Errorf("the linked server gets %v", h)
		}
		return replied(206, http.Header{"Etag": {`"a"`}, "Content-Range": {"bytes 0-1/2"}, "Content-Encoding": {"gzip"}, "Connection": {"close"}}, bytes.NewReader(film)), nil
	}
	h := http.Header{"Range": {"bytes=0-"}, "X-Onscreen-Viewer": {"anna"}}
	res, err := ask("GET", "/link/v1/play/1?ext=.ts", h, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 206 || !bytes.Equal(b, film) || res.Header.Get("ETag") != `"a"` || res.Header.Get("Content-Encoding") != "gzip" {
		t.Errorf("%d, %d bytes, %v, %v", res.StatusCode, len(b), res.Header, err)
	}
	if seen != "GET /link/v1/play/1?ext=.ts bytes=0- anna " {
		t.Errorf("asked for %q", seen)
	}
	if res, err := ask("POST", "/link/v1/convert", h, strings.NewReader("a job")); err != nil || !strings.HasSuffix(seen, "anna a job") {
		t.Errorf("a job: %q, %v", seen, err)
	} else if _, err := io.Copy(io.Discard, res.Body); err != nil {
		t.Error(err)
	}
	// How large something is, without it.
	one.answer = func(string, string, http.Header, []byte) (*http.Response, error) {
		return replied(200, http.Header{"Content-Length": {"77000000000"}}, strings.NewReader("")), nil
	}
	if res, err := ask("HEAD", "/link/v1/play/1", h, nil); err != nil || res.Header.Get("Content-Length") != "77000000000" {
		t.Errorf("its size: %v, %v", res, err)
	}
	// What the linked server refuses is its answer, and not that it can't be reached.
	one.answer = func(string, string, http.Header, []byte) (*http.Response, error) {
		return replied(404, http.Header{}, strings.NewReader("no")), nil
	}
	if res, err := ask("GET", "/link/v1/play/1", h, nil); err != nil || res.StatusCode != 404 {
		t.Errorf("one that isn't there: %v, %v", res, err)
	}
	// A film that breaks off isn't the end of it.
	one.answer = func(string, string, http.Header, []byte) (*http.Response, error) {
		return replied(200, http.Header{}, io.MultiReader(strings.NewReader("half a"), broken{})), nil
	}
	if res, err := ask("GET", "/link/v1/play/1", h, nil); err != nil {
		t.Error(err)
	} else if b, err := io.ReadAll(res.Body); err == nil {
		t.Errorf("a broken one is read to the end: %q", b)
	}
	one.answer = func(string, string, http.Header, []byte) (*http.Response, error) { return nil, ErrNotConnected }
	if _, err := ask("GET", "/x", h, nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("when that one isn't connected either: %v", err)
	}
	second.Check(t.Context(), id)
	if len(one.checked) != 1 || one.checked[0] != id || len(other.checked) != 0 {
		t.Errorf("looked at: %v, %v", one.checked, other.checked)
	}
	srv.CloseClientConnections()
	srv.Close()
	if _, err := ask("GET", "/x", h, nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("when that node is gone: %v", err)
	}
	// The one that has just taken over doesn't ask itself.
	third := NewRelay(&holds{}, kv, "secret", func() string { return srv.URL })
	if _, err := third.Do(t.Context(), id, "GET", "/x", h, nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("asks itself: %v", err)
	}
}

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errors.New("the connection broke") }

// Nobody but this server's own nodes gets anything through it.
func TestRelay_OnlyForItsOwnNodes(t *testing.T) {
	id := uuid.New()
	asked := 0
	r := NewRelay(&holds{yes: true, answer: func(string, string, http.Header, []byte) (*http.Response, error) {
		asked++
		return replied(200, http.Header{}, strings.NewReader("a film")), nil
	}}, nil, "secret", nil)
	call := func(change func(r *http.Request), method, path, body string, signer *Relay, at time.Time) int {
		req := httptest.NewRequest(method, RelayPath+"/"+id.String(), strings.NewReader(body))
		stamp := strconv.FormatInt(at.Unix(), 10)
		req.Header.Set(headerRelayPath, path)
		req.Header.Set(headerRelaySum, bodySum([]byte(body)))
		req.Header.Set(headerRelaySigned, stamp+"."+signer.sign(method, id, path, stamp, bodySum([]byte(body))))
		if change != nil {
			change(req)
		}
		rec := httptest.NewRecorder()
		r.Serve(rec, req, id)
		return rec.Code
	}
	own := NewRelay(nil, nil, "secret", nil)
	now := time.Now()
	if code := call(nil, "GET", "/a", "", own, now); code != 200 || asked != 1 {
		t.Fatalf("one of its own: %d, asked %d times", code, asked)
	}
	for what, code := range map[string]int{
		"another server's":     call(nil, "GET", "/a", "", NewRelay(nil, nil, "another secret", nil), now),
		"without a secret":     call(nil, "GET", "/a", "", NewRelay(nil, nil, "", nil), now),
		"an old one":           call(nil, "GET", "/a", "", own, now.Add(-2*time.Minute)),
		"one from tomorrow":    call(nil, "GET", "/a", "", own, now.Add(24*time.Hour)),
		"for something else":   call(func(r *http.Request) { r.Header.Set(headerRelayPath, "/b") }, "GET", "/a", "", own, now),
		"with another body":    call(func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("other")) }, "POST", "/a", "job", own, now),
		"by another method":    call(func(r *http.Request) { r.Method = "DELETE" }, "GET", "/a", "", own, now),
		"without a signature":  call(func(r *http.Request) { r.Header.Del(headerRelaySigned) }, "GET", "/a", "", own, now),
		"with only half a one": call(func(r *http.Request) { r.Header.Set(headerRelaySigned, strconv.FormatInt(now.Unix(), 10)) }, "GET", "/a", "", own, now),
	} {
		if code != 404 {
			t.Errorf("%s: %d", what, code)
		}
	}
	if asked != 1 {
		t.Errorf("a linked server was asked %d times", asked)
	}
	// And nothing is read of what a stranger sends, which would fill the memory.
	req := httptest.NewRequest("POST", RelayPath+"/"+id.String(), unread{t})
	req.Header.Set(headerRelayPath, "/a")
	req.Header.Set(headerRelaySigned, strconv.FormatInt(now.Unix(), 10)+".00")
	rec := httptest.NewRecorder()
	if r.Serve(rec, req, id); rec.Code != 404 {
		t.Errorf("a stranger's: %d", rec.Code)
	}
}

type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("a stranger's request is read")
	return 0, io.EOF
}
