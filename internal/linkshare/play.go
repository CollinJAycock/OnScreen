package linkshare

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/ffsafe"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// The side that plays. Player opens files on linked servers as if they were here.

const (
	// silence is how long nothing may arrive before the connection is looked at: one that
	// is dead doesn't say so.
	silence = 8 * time.Second
	// skipBytes is how far ahead it reads on rather than asking anew.
	skipBytes = 256 << 10
	// factsFor is how long the size of a file is used again.
	factsFor = time.Minute
)

// Checker looks whether a link still answers, and hangs up otherwise, so that it connects
// again. *link.Manager satisfies it.
type Checker interface {
	Check(ctx context.Context, id uuid.UUID)
}

// Player reads files on linked servers. It is a mediastore.Remote.
type Player struct {
	conn Conn
	// viewer says for whom something is read; see viewerOf.
	viewer func(ctx context.Context) uuid.UUID
	// mask hides who somebody is from another admin's server; nil on an outpost, whose
	// people are its main server's.
	mask []byte
	log  *slog.Logger
	// patience is how long a film waits for a connection that broke. By then the player
	// has nothing left to show.
	patience time.Duration
	// address begins the addresses for ffmpeg: http://127.0.0.1:<port>/<secret>/
	address string

	// rate is how many kilobits a second a file takes, 0 when that isn't known.
	rate func(ctx context.Context, key string) int
	// pause is what goes before a test of the line, for what is being copied to stop.
	pause time.Duration
	// more is what else is answered at address; see Converter.
	more func(mux *http.ServeMux, path string)

	mu    sync.Mutex
	facts map[factsKey]facts
	last  time.Time // when somebody last read something
	lines map[uuid.UUID]*gauge
	uses  map[string]use // what is being watched, by its path or the name of its conversion
}

type factsKey struct {
	key    string
	viewer uuid.UUID
}

type facts struct {
	info mediastore.FileInfo
	tag  string
	kbps int
	at   time.Time
}

// NewPlayer builds the playing side. viewer returns who a request is from, uuid.Nil for
// nobody in particular. With a secret, other servers get ids that mean nothing outside this
// one, and not the same for two of them. nil is for an outpost.
func NewPlayer(conn Conn, viewer func(ctx context.Context) uuid.UUID, secret []byte, log *slog.Logger) *Player {
	return &Player{conn: conn, viewer: viewer, mask: secret, log: log, patience: time.Minute, pause: 2 * time.Second,
		facts: map[factsKey]facts{}, lines: map[uuid.UUID]*gauge{}, uses: map[string]use{}}
}

// called is what the other server knows a viewer as.
func (p *Player) called(link, viewer uuid.UUID) string {
	if p.mask == nil {
		return viewer.String()
	}
	h := hmac.New(sha256.New, p.mask)
	h.Write([]byte("onscreen viewer of a linked server\x00"))
	h.Write(link[:])
	h.Write(viewer[:])
	id, _ := uuid.FromBytes(h.Sum(nil)[:16])
	return id.String()
}

type viewerKey struct{}

// WithViewer says for whom files are read in this context, where that isn't known from the
// request.
func WithViewer(ctx context.Context, viewer uuid.UUID) context.Context {
	return context.WithValue(ctx, viewerKey{}, viewer)
}

func (p *Player) viewerOf(ctx context.Context) uuid.UUID {
	if v, ok := ctx.Value(viewerKey{}).(uuid.UUID); ok {
		return v
	}
	if p.viewer != nil {
		return p.viewer(ctx)
	}
	return uuid.Nil
}

// Busy reports whether somebody is watching something from a linked server.
func (p *Player) Busy() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return time.Since(p.last) < playingFor
}

func (p *Player) read() {
	p.mu.Lock()
	p.last = time.Now()
	p.mu.Unlock()
}

// playError turns an answer into what the rest of the server knows.
func playError(res *http.Response) error {
	reason := res.Header.Get(headerRefused)
	switch {
	case slices.Contains([]string{mediastore.RefusedStreams, mediastore.RefusedStopped, mediastore.RefusedConversions, mediastore.RefusedDirectOnly}, reason):
		return &mediastore.RefusedError{Reason: reason}
	case res.StatusCode == http.StatusNotFound:
		return mediastore.ErrNotFound
	}
	return statusError(res.StatusCode)
}

func offline(err error) error {
	if errors.Is(err, link.ErrNotConnected) {
		return fmt.Errorf("%w: %w", mediastore.ErrOffline, err)
	}
	return err
}

// Stat implements mediastore.Remote.
func (p *Player) Stat(ctx context.Context, key string) (mediastore.FileInfo, error) {
	f, err := p.factsOf(ctx, key)
	return f.info, err
}

func (p *Player) factsOf(ctx context.Context, key string) (facts, error) {
	linkID, file, ok := parseRemote(key)
	if !ok {
		return facts{}, mediastore.ErrNotFound
	}
	k := factsKey{key, p.viewerOf(ctx)}
	p.mu.Lock()
	f, known := p.facts[k]
	p.mu.Unlock()
	if known && time.Since(f.at) < factsFor {
		return f, nil
	}
	ctx, cancel := context.WithTimeout(ctx, signInTime)
	defer cancel()
	res, err := p.conn.Do(ctx, linkID, http.MethodHead, pathPlay+"/"+file.String(), http.Header{headerViewer: {p.called(linkID, k.viewer)}}, nil)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = link.ErrNotConnected // it says that it is there, and doesn't answer
		}
		return facts{}, offline(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return facts{}, playError(res)
	}
	size, err := strconv.ParseInt(res.Header.Get("Content-Length"), 10, 64)
	if err != nil || size < 0 {
		return facts{}, errBadData
	}
	changed, _ := http.ParseTime(res.Header.Get("Last-Modified"))
	f = facts{info: mediastore.FileInfo{Size: size, ModTime: changed}, tag: res.Header.Get("ETag"), at: time.Now()}
	if p.rate != nil {
		f.kbps = p.rate(ctx, key)
	}
	p.mu.Lock()
	if len(p.facts) > 1000 {
		clear(p.facts)
	}
	p.facts[k] = f
	p.mu.Unlock()
	return f, nil
}

// forget has the size of a file asked for again.
func (p *Player) forget(k factsKey) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.facts, k)
}

// Open implements mediastore.Remote. Nothing is asked for until it is read.
func (p *Player) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	f, err := p.factsOf(ctx, key)
	if err != nil {
		return nil, err
	}
	linkID, file, _ := parseRemote(key)
	return &remoteFile{p: p, ctx: ctx, link: linkID, path: pathPlay + "/" + file.String(), viewer: p.viewerOf(ctx), key: factsKey{key, p.viewerOf(ctx)}, facts: f, speed: &reading{g: p.line(linkID)}}, nil
}

// remoteFile is an open file on a linked server. When the connection breaks, it goes on
// where it was as soon as there is another one.
//
// Its beginning is looked at before anybody gets it, and then always the same. ffmpeg
// chooses by it how to read something, and a playlist under a film's name would have it
// fetch whatever that lists, from this network. The other server could send something else
// for a second request.
type remoteFile struct {
	p      *Player
	ctx    context.Context //nolint:containedctx // of the request that opened it
	link   uuid.UUID
	path   string
	viewer uuid.UUID
	key    factsKey
	facts

	pos    int64  // where the next Read is
	head   []byte // the beginning, once it was looked at
	vetted bool
	body   io.ReadCloser
	end    context.CancelFunc
	at     int64 // where body is
	until  int64 // and where it ends
	speed  *reading
	row    int // how many requests went on where the one before ended
	broken time.Time
}

const (
	// firstPiece is what is asked for to begin with: often nobody wants more, because it was
	// only a look, or somebody jumps on.
	firstPiece = 256 << 10
	nextPiece  = 4 << 20
	// slowLine, in kilobits a second: below that, what is on its way when somebody jumps
	// keeps everything else waiting, so there is never more than pieceTime of it.
	slowLine  = 60_000
	pieceTime = 1500 * time.Millisecond
)

// piece is how much to ask for at once. 0: all the rest.
func (f *remoteFile) piece() int64 {
	if f.row == 0 {
		return firstPiece
	}
	if n := f.p.Piece(f.link); n > 0 {
		return n
	}
	if f.row == 1 {
		return nextPiece
	}
	return 0
}

// Piece is how much to ask for at once over a slow line, so that whoever wants something
// else doesn't wait long. 0: it isn't slow, or nobody knows.
func (p *Player) Piece(link uuid.UUID) int64 {
	kbps := p.line(link).kbps()
	if kbps == 0 || kbps >= slowLine {
		return 0
	}
	return max(int64(kbps)*1000/8*int64(pieceTime)/int64(time.Second), firstPiece)
}

func (f *remoteFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += f.pos
	case io.SeekEnd:
		offset += f.info.Size
	}
	if offset < 0 {
		return 0, errors.New("linkshare: seek before the start")
	}
	f.pos = offset
	return offset, nil
}

func (f *remoteFile) Close() error {
	f.hangUp()
	return nil
}

func (f *remoteFile) hangUp() {
	if f.body != nil {
		f.end()
		_ = f.body.Close()
		f.body = nil
	}
}

func (f *remoteFile) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for {
		if f.pos >= f.info.Size {
			return 0, io.EOF
		}
		if f.pos < int64(len(f.head)) {
			n := copy(b, f.head[f.pos:])
			f.pos += int64(n)
			return n, nil
		}
		if f.pos == 0 && !f.vetted {
			if err := f.vet(); err != nil {
				return 0, err
			}
			continue
		}
		n, err := f.some(b)
		if n > 0 {
			f.broken = time.Time{}
			f.p.using(f.key.key, use{link: f.link, viewer: f.viewer, kbps: f.kbps})
			return n, nil
		}
		f.hangUp()
		if err := f.again(err); err != nil {
			return 0, err
		}
	}
}

// Prepare implements mediastore.Preparer: it asks for the part that is wanted, so that a
// refusal can be passed on. What came is there for the first Read.
func (f *remoteFile) Prepare(span string) error {
	from, _, _, ok := oneRange(span, f.info.Size)
	if !ok || f.info.Size == 0 {
		return nil // it is answered without reading anything
	}
	var err error
	for range 2 { // often only one of the two connections broke
		f.pos = from
		if from == 0 {
			err = f.vet()
		} else if err = f.open(); err != nil {
			err = offline(err)
		}
		if err == nil || !errors.Is(err, mediastore.ErrOffline) {
			break
		}
	}
	return err
}

// vet reads the beginning, and refuses a playlist.
func (f *remoteFile) vet() error {
	f.vetted = true // for the reads below
	f.pos, f.head = 0, nil
	if err := f.open(); err != nil { // without waiting for a better connection
		f.vetted = false
		return offline(err)
	}
	var seen bytes.Buffer
	playlist, err := ffsafe.SniffReference(io.TeeReader(f, &seen))
	f.pos = 0
	switch {
	case err == nil && playlist:
		err = mediastore.ErrReferenceObject
	case err == nil && seen.Len() == 0:
		err = io.ErrUnexpectedEOF // nothing was looked at
	}
	if err != nil {
		f.vetted = false
		return err
	}
	f.head = seen.Bytes()
	return nil
}

// again waits a moment before the next attempt, or gives up with an error.
func (f *remoteFile) again(err error) error {
	switch {
	case f.ctx.Err() != nil:
		return f.ctx.Err()
	case errors.Is(err, mediastore.ErrNotFound), errors.Is(err, mediastore.ErrRefused), errors.Is(err, mediastore.ErrReferenceObject), errors.Is(err, errChanged):
		return err
	}
	now := time.Now()
	if f.broken.IsZero() {
		f.broken = now
		return nil // at once: often only one of the two connections broke
	}
	gone := now.Sub(f.broken)
	if gone > f.p.patience {
		return offline(err)
	}
	select {
	case <-f.ctx.Done():
		return f.ctx.Err()
	case <-time.After(min(max(gone/2, 250*time.Millisecond), 2*time.Second)):
		return nil
	}
}

// some reads a bit. An error means that there is nothing more on this request.
func (f *remoteFile) some(b []byte) (int, error) {
	if f.body != nil && f.at != f.pos {
		if ahead := f.pos - f.at; ahead > 0 && ahead <= skipBytes {
			n, _ := io.CopyN(io.Discard, f.watched(f.body), ahead)
			f.at += n
		}
		if f.at != f.pos {
			f.hangUp()
			f.row = 0
		}
	}
	if f.body != nil && f.at >= f.until { // on with the next piece
		f.hangUp()
		f.row++
	}
	if f.body == nil {
		if err := f.open(); err != nil {
			return 0, err
		}
	}
	n, err := f.watched(f.body).Read(b[:min(int64(len(b)), f.until-f.at)])
	f.at += int64(n)
	f.pos = f.at
	switch {
	case n > 0:
	case err == nil:
		err = io.ErrNoProgress
	case errors.Is(err, io.EOF):
		// Not the end: nobody may take a film that stopped coming for a short one.
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (f *remoteFile) open() error {
	f.hangUp()
	until := f.info.Size
	span := fmt.Sprintf("bytes=%d-", f.pos)
	if n := f.piece(); n > 0 && f.pos+n < until {
		until = f.pos + n
		span += strconv.FormatInt(until-1, 10)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	stop := f.p.watch(f.ctx, f.link)
	f.speed.wait(time.Now()) // over a long line, asking takes its time as well
	res, err := f.p.conn.Do(ctx, f.link, http.MethodGet, f.path, http.Header{
		headerViewer: {f.p.called(f.link, f.viewer)},
		"Range":      {span},
		"If-Match":   {f.tag},
	}, nil)
	f.speed.got(time.Now(), 0, err != nil)
	stop()
	if err != nil {
		cancel()
		return err
	}
	if res.StatusCode != http.StatusPartialContent || res.Header.Get("ETag") != f.tag ||
		!strings.HasPrefix(res.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", f.pos)) {
		cancel()
		_ = res.Body.Close()
		switch res.StatusCode {
		case http.StatusPreconditionFailed, http.StatusPartialContent, http.StatusOK, http.StatusRequestedRangeNotSatisfiable:
			f.p.forget(f.key)
			return errChanged
		}
		return playError(res)
	}
	f.body, f.end, f.at, f.until = res.Body, cancel, f.pos, until
	return nil
}

// watch has the connection looked at if nothing happens for a while. stop ends that.
func (p *Player) watch(ctx context.Context, link uuid.UUID) (stop func()) {
	c, ok := p.conn.(Checker)
	if !ok {
		return func() {}
	}
	t := time.AfterFunc(silence, func() { c.Check(context.WithoutCancel(ctx), link) })
	return func() { t.Stop() }
}

func (p *Player) watchedBody(ctx context.Context, link uuid.UUID, r io.Reader) io.Reader {
	return readerFunc(func(b []byte) (int, error) {
		stop := p.watch(ctx, link)
		defer stop()
		return r.Read(b)
	})
}

func (f *remoteFile) watched(r io.Reader) io.Reader {
	return f.speed.reader(f.p.watchedBody(f.ctx, f.link, r))
}

type readerFunc func(b []byte) (int, error)

func (r readerFunc) Read(b []byte) (int, error) { return r(b) }

// ── For ffmpeg ───────────────────────────────────────────────────────────────

// Listen opens the addresses that Address gives out: on the loopback interface only, on
// some free port, and behind a secret that is another one after every start. Serve
// answers there until ctx ends.
func (p *Player) Listen(ctx context.Context) (serve func(), err error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for ffmpeg: %w", err)
	}
	path := "/" + hex.EncodeToString(secret) + "/"
	p.address = "http://" + ln.Addr().String() + path
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+path+"film/{viewer}/{link}/{file}", p.forProgram)
	if p.more != nil {
		p.more(mux, path)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	return func() {
		stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
		defer stop()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log.ErrorContext(ctx, "linked servers: no files for ffmpeg", "err", err)
		}
	}, nil
}

// Address implements mediastore.Remote.
func (p *Player) Address(ctx context.Context, key string) (string, error) {
	linkID, file, ok := parseRemote(key)
	if !ok || p.address == "" {
		return "", mediastore.ErrNotFound
	}
	return p.address + "film/" + p.viewerOf(ctx).String() + "/" + linkID.String() + "/" + file.String(), nil
}

// IsAddress reports whether u came from Address of this process.
func (p *Player) IsAddress(u string) bool { return p.address != "" && strings.HasPrefix(u, p.address) }

// forProgram sends a file to ffmpeg or ffprobe.
func (p *Player) forProgram(w http.ResponseWriter, r *http.Request) {
	viewer, err := uuid.Parse(r.PathValue("viewer"))
	key := "link://" + r.PathValue("link") + "/" + r.PathValue("file")
	if _, _, ok := parseRemote(key); err != nil || !ok {
		http.NotFound(w, r)
		return
	}
	ctx := WithViewer(r.Context(), viewer)
	f, err := p.Open(ctx, key)
	if err != nil {
		p.failProgram(w, r, err)
		return
	}
	defer f.Close()
	size, _ := f.Seek(0, io.SeekEnd)
	from, to, partial, ok := oneRange(r.Header.Get("Range"), size)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		http.Error(w, "no such range", http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if r.Method != http.MethodHead {
		if err := f.(*remoteFile).Prepare(r.Header.Get("Range")); err != nil {
			p.failProgram(w, r, err)
			return
		}
		if _, err := f.Seek(from, io.SeekStart); err != nil {
			p.failProgram(w, r, err)
			return
		}
	}
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(to-from, 10))
	status := http.StatusOK
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to-1, size))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	var failed error // of reading, not of ffmpeg having enough
	_, err = io.CopyN(w, readerFunc(func(b []byte) (n int, err error) {
		n, err = f.Read(b)
		if err != nil && !errors.Is(err, io.EOF) {
			failed = err
		}
		return n, err
	}), to-from)
	if failed != nil && r.Context().Err() == nil {
		p.log.WarnContext(ctx, "linked servers: a film stopped", "file", key, "err", failed)
	}
	if err != nil {
		panic(http.ErrAbortHandler) // so that ffmpeg doesn't take it for the end
	}
}

func (p *Player) failProgram(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil {
		p.log.WarnContext(r.Context(), "linked servers: open a file", "err", err)
	}
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, mediastore.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, mediastore.ErrReferenceObject):
		status = http.StatusForbidden
	}
	http.Error(w, "can't be read", status)
}

// oneRange reads a Range header with one range, the only kind that programs send. to is
// the byte after the last one.
func oneRange(h string, size int64) (from, to int64, partial, ok bool) {
	if h == "" {
		return 0, size, false, true
	}
	a, b, found := strings.Cut(strings.TrimPrefix(h, "bytes="), "-")
	if !found || !strings.HasPrefix(h, "bytes=") || strings.Contains(h, ",") {
		return 0, 0, false, false
	}
	to = size
	if a == "" { // the last so many
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false, false
		}
		return max(size-n, 0), size, true, size > 0
	}
	from, err := strconv.ParseInt(a, 10, 64)
	if err != nil || from < 0 || from >= size {
		return 0, 0, false, false
	}
	if b != "" {
		last, err := strconv.ParseInt(b, 10, 64)
		if err != nil || last < from {
			return 0, 0, false, false
		}
		to = min(last+1, size)
	}
	return from, to, true, true
}
