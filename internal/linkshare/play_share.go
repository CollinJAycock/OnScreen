package linkshare

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// The side that has the files.

// Watching is this server's own view of what is playing. Both are optional.
type Watching struct {
	// Playing notes that somebody at the other end of a link is reading a file.
	Playing func(p link.Peer, viewer, item, file uuid.UUID, path string)
	// Stopped reports whether an admin has just stopped that.
	Stopped func(ctx context.Context, p link.Peer, viewer, item uuid.UUID) bool
}

const (
	// mayFor is how long an answer about who may see a title is used again. A player
	// asks for a film in many pieces.
	mayFor = 20 * time.Second
	// playingFor is how long a film counts as playing after its last piece. A player
	// that has enough doesn't ask for a while.
	playingFor = 45 * time.Second
	// maxReads is how many pieces one linked server gets at once.
	maxReads = 48
)

// viewing is one person and one title.
type viewing struct{ viewer, item uuid.UUID }

// readers is what one linked server is playing from here.
type readers struct {
	slots chan struct{}
	// texts: reading a subtitle out of a film takes all of the film.
	texts chan struct{}
	pace  *pacer

	// running are the jobs being handed out.
	running chan struct{}

	mu        sync.Mutex
	may       map[viewing]time.Time // until when they may see it
	playing   map[viewing]*playing
	converted map[viewing]*playing // those of them that this server converts for
}

// playing is a title that somebody is watching: as long as a request for it is open, however
// slowly it is read, and for a while after.
type playing struct {
	open int
	last time.Time
}

func (s *Share) readers(p link.Peer) *readers {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.reading[p.ID]
	if r == nil {
		r = &readers{slots: make(chan struct{}, maxReads), texts: make(chan struct{}, 1), running: make(chan struct{}, 4), may: map[viewing]time.Time{},
			playing: map[viewing]*playing{}, converted: map[viewing]*playing{}}
		r.pace = &pacer{kbps: func(ctx context.Context) int {
			l, err := s.q.GetLinkLimits(ctx, p.ID)
			if err != nil {
				return 0
			}
			return int(l.MaxKbps)
		}}
		s.reading[p.ID] = r
	}
	return r
}

// begin counts somebody as playing a title, until done. false when that is one too many.
func (r *readers) begin(v viewing, most int) (done func(), ok bool) {
	return r.count(r.playing, v, most)
}

func (r *readers) count(in map[viewing]*playing, v viewing, most int) (done func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := among(in, v)
	if p == nil {
		if most > 0 && len(in) >= most {
			return nil, false
		}
		p = &playing{}
		in[v] = p
	}
	p.open++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		p.open--
		p.last = time.Now()
	}, true
}

// room reports whether somebody would be let in.
func (r *readers) room(in map[viewing]*playing, v viewing, most int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return among(in, v) != nil || most == 0 || len(in) < most
}

// among looks somebody up, after those who have left were taken out.
func among(in map[viewing]*playing, v viewing) *playing {
	for k, p := range in {
		if p.open == 0 && time.Since(p.last) > playingFor {
			delete(in, k)
		}
	}
	return in[v]
}

// mayPlay finds the file, and checks that this viewer may see its title right now, by the
// same rule as everything else that is shared.
func (s *Share) mayPlay(ctx context.Context, p link.Peer, viewer, file uuid.UUID) (gen.GetFileToKeepRow, error) {
	f, err := s.q.GetFileToKeep(ctx, file)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, mediastore.ErrNotFound
	}
	if err != nil {
		return f, err
	}
	return f, s.maySee(ctx, p, viewing{viewer, f.MediaItemID})
}

func (s *Share) maySee(ctx context.Context, p link.Peer, v viewing) error {
	r := s.readers(p)
	r.mu.Lock()
	until := r.may[v]
	r.mu.Unlock()
	if time.Now().Before(until) {
		return nil
	}
	sees, err := s.visible(ctx, p, []uuid.UUID{v.item})
	if err != nil {
		return err
	}
	t, ok := sees[v.item]
	// Another admin's server decides by itself which of its people see what is shared
	// with it. An outpost's are this server's.
	if !ok || p.Kind == link.KindOutpost && !slices.Contains(t.viewers, v.viewer) {
		return mediastore.ErrNotFound
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.may) > 10_000 {
		clear(r.may)
	}
	r.may[v] = time.Now().Add(mayFor)
	return nil
}

func refuse(w http.ResponseWriter, status int, reason string) {
	w.Header().Set(headerRefused, reason)
	http.Error(w, "refused", status)
}

// play sends a file, or a part of it, to somebody who watches it now.
func (s *Share) play(w http.ResponseWriter, r *http.Request, p link.Peer) {
	ctx := r.Context()
	id, err := uuid.Parse(r.PathValue("id"))
	viewer, err2 := uuid.Parse(r.Header.Get(headerViewer))
	if err != nil || err2 != nil {
		http.NotFound(w, r)
		return
	}
	rs := s.readers(p)
	select {
	case rs.slots <- struct{}{}:
		defer func() { <-rs.slots }()
	default:
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	f, err := s.mayPlay(ctx, p, viewer, id)
	switch {
	case errors.Is(err, mediastore.ErrNotFound):
		http.NotFound(w, r)
		return
	case err != nil:
		s.fail(w, r, p, "look up a file to play", err)
		return
	}
	v := viewing{viewer, f.MediaItemID}
	if s.stopped(ctx, p, v) {
		refuse(w, http.StatusForbidden, mediastore.RefusedStopped)
		return
	}
	limits, err := s.q.GetLinkLimits(ctx, p.ID)
	if err != nil {
		s.fail(w, r, p, "read the limits of a link", err)
		return
	}
	most := int(limits.MaxStreams)
	if p.Kind == link.KindOutpost {
		most = 0 // its people have limits of their own
	}
	if r.Method != http.MethodHead {
		done, ok := rs.begin(v, most)
		if !ok {
			refuse(w, http.StatusTooManyRequests, mediastore.RefusedStreams)
			return
		}
		defer done()
	}
	info, err := mediastore.StatFile(ctx, s.files.Store, f.FilePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("ETag", `"`+s.fileTag(f.ID, info)+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")
	// A film can be one request, for hours.
	out := &watchedWriter{ResponseWriter: pacedWriter{w, ctx, rs.pace}, check: func() error {
		if err := s.maySee(ctx, p, v); err != nil {
			return err
		}
		if s.stopped(ctx, p, v) {
			return mediastore.ErrRefused
		}
		if s.watching.Playing != nil {
			s.watching.Playing(p, viewer, f.MediaItemID, f.ID, f.FilePath)
		}
		return nil
	}}
	switch err := mediastore.ServeWithLinkCheck(out, r, s.files.Store, f.FilePath, "", 0, vouched(f)); {
	case errors.Is(err, mediastore.ErrNotFound):
		s.log.WarnContext(ctx, "linked servers: a file isn't sent", "path", f.FilePath, "err", err)
		w.Header().Del("ETag")
		http.NotFound(w, r)
	case err != nil:
		s.fail(w, r, p, "open a file to play", err)
	}
}

func (s *Share) stopped(ctx context.Context, p link.Peer, v viewing) bool {
	return s.watching.Stopped != nil && s.watching.Stopped(ctx, p, v.viewer, v.item)
}

// watchedWriter looks now and then whether it may go on.
type watchedWriter struct {
	http.ResponseWriter
	check func() error
	at    time.Time
}

func (w *watchedWriter) Write(b []byte) (int, error) {
	if time.Since(w.at) > mayFor {
		if err := w.check(); err != nil {
			return 0, err
		}
		w.at = time.Now()
	}
	return w.ResponseWriter.Write(b)
}

// extras says what else there is for playing a title: subtitles beside it, their timing,
// and the pictures shown while seeking.
func (s *Share) extras(w http.ResponseWriter, r *http.Request, p link.Peer) {
	item, _, ok := s.forViewer(w, r, p, false)
	if !ok {
		return
	}
	out := playReply{Files: []playFile{}}
	files, err := s.q.GetFilesToKeep(r.Context(), item)
	if err != nil {
		s.fail(w, r, p, "read the files of a title", err)
		return
	}
	for _, f := range files {
		k := playFile{ID: f.ID}
		if k.Subtitles, k.Offsets, err = s.subtitlesOf(r.Context(), f.ID); err != nil {
			s.fail(w, r, p, "read the subtitles of a title", err)
			return
		}
		out.Files = append(out.Files, k)
	}
	if out.Seek, err = s.seekOf(r.Context(), item); err != nil {
		s.fail(w, r, p, "read the seek pictures of a title", err)
		return
	}
	reply(w, r, out)
}

// forViewer is for what belongs to a title: its id, or that of a file, is in the path.
func (s *Share) forViewer(w http.ResponseWriter, r *http.Request, p link.Peer, ofFile bool) (item uuid.UUID, file gen.GetFileToKeepRow, ok bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	viewer, err2 := uuid.Parse(r.Header.Get(headerViewer))
	if err != nil || err2 != nil {
		http.NotFound(w, r)
		return item, file, false
	}
	item = id
	if ofFile {
		file, err = s.mayPlay(r.Context(), p, viewer, id)
		item = file.MediaItemID
	} else {
		err = s.maySee(r.Context(), p, viewing{viewer, id})
	}
	switch {
	case errors.Is(err, mediastore.ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		s.fail(w, r, p, "look up a title to play", err)
	}
	return item, file, err == nil
}

func (s *Share) playThumb(w http.ResponseWriter, r *http.Request, p link.Peer) {
	if item, _, ok := s.forViewer(w, r, p, false); ok {
		s.sendThumb(w, r, item)
	}
}

func (s *Share) playSubtitle(w http.ResponseWriter, r *http.Request, p link.Peer) {
	_, f, ok := s.forViewer(w, r, p, true)
	if !ok {
		return
	}
	id, err := uuid.Parse(r.PathValue("sub"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.sendSubtitle(w, r, f.ID, id)
}

// playText sends a subtitle stream that is in the file. Reading it out takes all of the
// file, so that is done here and not over the link. One at a time for each link, beside
// everything else that it asks for.
func (s *Share) playText(w http.ResponseWriter, r *http.Request, p link.Peer) {
	ctx, cancel := context.WithTimeout(r.Context(), textTime)
	defer cancel()
	r = r.WithContext(ctx)
	done, err := slot(ctx, s.readers(p).texts)
	if err != nil {
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	defer done()
	_, f, ok := s.forViewer(w, r, p, true)
	if !ok {
		return
	}
	stream, err := strconv.Atoi(r.PathValue("stream"))
	if err != nil || stream < 0 || s.files.Text == nil {
		http.NotFound(w, r)
		return
	}
	b, err := s.files.Text(r.Context(), f.ID, stream)
	switch {
	case errors.Is(err, mediastore.ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		s.fail(w, r, p, "read a subtitle out of a file", err)
	default:
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(b)
	}
}

// WithWatching has what others play from here show up as playing, and stop when an admin
// says so.
func (s *Share) WithWatching(w Watching) *Share {
	s.watching = w
	return s
}
