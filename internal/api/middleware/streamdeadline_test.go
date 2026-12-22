package middleware

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// deadlineRecorder stands in for the connection's writer: it records every
// write deadline and the reader each ReadFrom (sendfile) call was given.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
	srcs      []io.Reader
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.deadlines = append(d.deadlines, t)
	return nil
}

func (d *deadlineRecorder) ReadFrom(src io.Reader) (int64, error) {
	d.srcs = append(d.srcs, src)
	return io.Copy(d.ResponseRecorder, src)
}

func TestStreamIdleDeadline_SetsARollingDeadlineNotNone(t *testing.T) {
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	StreamIdleDeadline(rec, time.Hour)
	if len(rec.deadlines) != 1 {
		t.Fatalf("deadlines set: %d, want 1", len(rec.deadlines))
	}
	d := rec.deadlines[0]
	if d.IsZero() || d.Before(before.Add(time.Hour)) || d.After(time.Now().Add(time.Hour)) {
		t.Fatalf("deadline %v, want now+1h (never the zero 'no deadline')", d)
	}
}

// http.ServeContent hands io.Copy an *io.LimitedReader over the *os.File; the
// wrapper must pass the copy on as LimitedReaders over that same *os.File so
// the connection can still sendfile it, extending the deadline per chunk.
func TestStreamIdleDeadline_ReadFromKeepsSendfileShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "media.bin")
	body := []byte("0123456789")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	w := StreamIdleDeadline(rec, time.Hour)
	iw := w.(*idleDeadlineWriter)
	iw.chunk, iw.every = 4, 0

	if _, ok := w.(io.ReaderFrom); !ok {
		t.Fatal("wrapper hides io.ReaderFrom")
	}
	n, err := io.CopyN(w, f, int64(len(body))) // what ServeContent does
	if err != nil || n != int64(len(body)) {
		t.Fatalf("CopyN = %d, %v", n, err)
	}
	if rec.Body.String() != string(body) {
		t.Fatalf("body = %q", rec.Body.String())
	}
	if len(rec.srcs) != 3 {
		t.Fatalf("underlying ReadFrom calls: %d, want 3 chunks of <=4 bytes", len(rec.srcs))
	}
	for i, src := range rec.srcs {
		lr, ok := src.(*io.LimitedReader)
		if !ok {
			t.Fatalf("chunk %d: %T, want *io.LimitedReader", i, src)
		}
		if _, ok := lr.R.(*os.File); !ok {
			t.Fatalf("chunk %d reads from %T, want the *os.File (sendfile)", i, lr.R)
		}
	}
	if len(rec.deadlines) != 1+3 {
		t.Fatalf("deadlines: %d, want the initial one plus one per chunk", len(rec.deadlines))
	}

	// Without a limit the copy still stops at EOF.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	rec2 := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	w2 := StreamIdleDeadline(rec2, time.Hour).(*idleDeadlineWriter)
	w2.chunk = 4
	if n, err := w2.ReadFrom(f); err != nil || n != int64(len(body)) || rec2.Body.String() != string(body) {
		t.Fatalf("unlimited ReadFrom = %d, %v, %q", n, err, rec2.Body.String())
	}
}

// writeSparse makes a file far larger than any socket buffer without writing
// its bytes.
func writeSparse(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "big.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// StalledStreamClient opens a GET on srv and reads only the first bytes of
// the response, then stops reading with the connection open: a zero TCP
// window, as from a client parking connections (or a paused player). The
// caller closes the returned conn.
func stalledStreamClient(t *testing.T, srv *httptest.Server, path string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: test\r\n\r\n", path); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(bufio.NewReader(conn), make([]byte, 64)); err != nil {
		t.Fatalf("read response start: %v", err)
	}
	return conn
}

// A client that stops reading is cut off after the idle window instead of
// holding the handler (goroutine, open file, socket) forever.
func TestStreamIdleDeadline_StalledClientIsCutOff(t *testing.T) {
	path := writeSparse(t, 256<<20)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		f, err := os.Open(path)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		w = StreamIdleDeadline(w, 300*time.Millisecond)
		http.ServeContent(w, r, "big.bin", time.Time{}, f)
	}))
	defer srv.Close()

	conn := stalledStreamClient(t, srv, "/big.bin")
	defer conn.Close()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("handler still blocked on a client that stopped reading")
	}
}

// A client that reads the whole body gets all of it, through the real
// connection's ReadFrom.
func TestStreamIdleDeadline_FullBodyOverRealConn(t *testing.T) {
	data := bytes.Repeat([]byte("onscreen"), (3<<20)/8+3) // > 3 chunks, not chunk-aligned
	path := filepath.Join(t.TempDir(), "m.bin")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, err := os.Open(path)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		http.ServeContent(StreamIdleDeadline(w, time.Minute), r, "m.bin", time.Time{}, f)
	}))
	defer srv.Close()

	for _, rng := range []string{"", "bytes=5-2097160"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		want := data
		if rng != "" {
			req.Header.Set("Range", rng)
			want = data[5:2097161]
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("range %q: %d bytes (err %v), want %d", rng, len(got), err, len(want))
		}
	}
}
