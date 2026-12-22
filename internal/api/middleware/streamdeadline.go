package middleware

import (
	"io"
	"net/http"
	"time"
)

// DefaultStreamIdleTimeout is how long a streamed media response may go
// without the client taking any more of it before the connection is closed.
//
// Media bodies outlive the API server's 60 s WriteTimeout (a native engine
// reads a FLAC at decode rate, a download takes as long as the link does),
// so the streaming handlers used to clear the deadline entirely. Then a
// client that simply stopped reading (a zero TCP window) held its goroutine,
// open file, socket and kernel send buffer forever, and tens of thousands of
// such requests exhausted memory and file descriptors for everyone.
//
// The window is generous on purpose: a paused player legitimately stops
// reading once its buffer is full. Ten minutes covers a long pause; a player
// paused longer finds the connection closed on resume and re-requests the
// range from where it was (browsers' media stacks, ExoPlayer, the desktop
// engine's reconnecting reader and Kodi all do), exactly as they already do
// behind a reverse proxy's idle timeout.
const DefaultStreamIdleTimeout = 10 * time.Minute

// streamDeadlineChunk is how many bytes one deadline extension covers on the
// io.ReaderFrom (sendfile) path. The kernel copy can't report progress while
// it runs, so the copy is split into chunks of this size and the deadline is
// pushed out before each one: "no progress" means not even this much was
// taken within the idle window, which at ten minutes is under 2 KB/s, below
// any real audio stream.
const streamDeadlineChunk = 1 << 20

// deadlineExtendEvery throttles deadline updates on the Write path, which
// http.ServeContent's 32 KB copies would otherwise hit for every buffer.
const deadlineExtendEvery = time.Second

// StreamIdleDeadline wraps w for a long media body: it replaces the server's
// WriteTimeout with a rolling deadline that is pushed idle into the future
// whenever the client makes progress, so a client that stops reading is cut
// off after idle while a slow or long one is not. io.ReaderFrom is kept, so
// http.ServeContent still reaches the connection's sendfile path, one chunk
// at a time. Use it in place of clearing the write deadline.
func StreamIdleDeadline(w http.ResponseWriter, idle time.Duration) http.ResponseWriter {
	iw := &idleDeadlineWriter{
		ResponseWriter: w,
		rc:             http.NewResponseController(w),
		idle:           idle,
		chunk:          streamDeadlineChunk,
		every:          deadlineExtendEvery,
	}
	iw.extend(true)
	return iw
}

type idleDeadlineWriter struct {
	http.ResponseWriter
	rc       *http.ResponseController
	idle     time.Duration
	chunk    int64
	every    time.Duration
	extended time.Time
}

// extend pushes the write deadline out to now+idle; unless force, at most
// once per w.every. Writers without deadline support (test recorders)
// ignore it.
func (w *idleDeadlineWriter) extend(force bool) {
	now := time.Now()
	if !force && now.Sub(w.extended) < w.every {
		return
	}
	w.extended = now
	_ = w.rc.SetWriteDeadline(now.Add(w.idle))
}

func (w *idleDeadlineWriter) Write(p []byte) (int, error) {
	w.extend(false)
	return w.ResponseWriter.Write(p)
}

// ReadFrom copies src in chunks of w.chunk bytes, extending the deadline
// before each. Every chunk is an *io.LimitedReader over the same underlying
// reader, so when that is an *os.File (or a LimitedReader over one, which is
// what http.ServeContent passes) the connection still sends it with
// sendfile.
func (w *idleDeadlineWriter) ReadFrom(src io.Reader) (int64, error) {
	lr, limited := src.(*io.LimitedReader)
	var total int64
	for {
		want, r := w.chunk, src
		if limited {
			if lr.N <= 0 {
				return total, nil
			}
			want, r = min(want, lr.N), lr.R
		}
		w.extend(false)
		n, err := readFrom(w.ResponseWriter, &io.LimitedReader{R: r, N: want})
		total += n
		if limited {
			lr.N -= n
		}
		if err != nil || n < want {
			// A short chunk without an error is the end of src.
			return total, err
		}
	}
}

// Flush delegates to the underlying writer if it implements http.Flusher.
func (w *idleDeadlineWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *idleDeadlineWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
