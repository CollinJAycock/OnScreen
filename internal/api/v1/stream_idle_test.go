package v1

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// StreamFile, DownloadFile, the offline-download and optimized-version
// routes cleared the write deadline outright, so a client that stopped
// reading (a zero TCP window) held the handler's goroutine, open file and
// socket for as long as it liked; tens of thousands of such Range requests
// exhausted memory and file descriptors. The deadline now rolls forward
// with progress and the stalled connection is closed after the idle window.
func TestStreamFile_StalledClientIsCutAfterIdle(t *testing.T) {
	old := streamIdleTimeout
	streamIdleTimeout = 300 * time.Millisecond
	t.Cleanup(func() { streamIdleTimeout = old })

	// Far larger than any socket buffer, without writing its bytes.
	path := filepath.Join(t.TempDir(), "movie.mkv")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(256 << 20); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	fileID := uuid.New()
	ms := &mockItemMedia{
		file: &media.File{ID: fileID, Status: "active", FilePath: path, MediaItemID: uuid.New()},
		item: &media.Item{ID: uuid.New(), LibraryID: uuid.New(), Type: "movie", Title: "Test"},
	}
	h := newItemHandler(ms)
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.StreamFile(w, withItemParam(r, "id", fileID.String()))
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "GET /media/stream/%s HTTP/1.1\r\nHost: test\r\nRange: bytes=0-\r\n\r\n", fileID); err != nil {
		t.Fatal(err)
	}
	// Take the headers and a little body, then stop reading.
	if _, err := io.ReadFull(bufio.NewReader(conn), make([]byte, 512)); err != nil {
		t.Fatalf("read response start: %v", err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("StreamFile still blocked on a client that stopped reading")
	}
}
