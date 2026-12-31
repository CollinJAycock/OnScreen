package linkshare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/transcode"
	"github.com/onscreen/onscreen/internal/valkey"
)

// The side that has the film, and converts it.

// Converting is what this server converts with for linked servers: the workers that it
// converts with for its own viewers.
type Converting struct {
	Sessions *transcode.SessionStore
	// Send answers with one of the files that a conversion has made: for HEAD, only whether
	// it is there yet.
	Send func(w http.ResponseWriter, r *http.Request, s *transcode.Session, part string)
	// Head is the number of its latest piece, -1 before there is one.
	Head func(ctx context.Context, s *transcode.Session, ending string) int
	// Kill ends one that this process runs at once. The others end by themselves within
	// seconds of their session.
	Kill func(session string)
	// Most is the largest picture and bitrate that this server makes for anybody.
	Most func() (width, height, kbps int)
	// Source is where a worker without this server's disks reads a file; "" when it can't.
	Source func(ctx context.Context, file uuid.UUID, path string) string
}

// WithConverting lets linked servers have films converted here.
func (s *Share) WithConverting(c Converting) *Share {
	s.converting = c
	return s
}

const (
	// claimTime is how long a job may wait for a worker.
	claimTime = 20 * time.Second
	// maxRunning is how many jobs one linked server may have at once, whatever it says about
	// its viewers. A player that changes its quality has two for a moment.
	maxRunning = 24
)

// ClientPrefix begins what stands in for the address of a viewer of a linked server.
const ClientPrefix = "link:"

// LinkClient is that for one linked server.
func LinkClient(link uuid.UUID) string { return ClientPrefix + link.String() }

// sessionOf is the id of a session here. It belongs to one link, whatever that calls it.
func sessionOf(link uuid.UUID, kind, name string) string {
	h := sha256.Sum256([]byte(link.String() + "\x00" + kind + "\x00" + name))
	return "link-" + hex.EncodeToString(h[:16])
}

// cardOf is the session that Now Playing shows for somebody who watches a title. Its
// conversions are its children, as the quality steps of a stream of this server's are.
func cardOf(p link.Peer, v viewing) string {
	return sessionOf(p.ID, "viewer", v.viewer.String()+" "+v.item.String())
}

// mayConvert checks that this viewer may have a file converted right now, and answers
// otherwise. done ends their being counted.
func (s *Share) mayConvert(w http.ResponseWriter, r *http.Request, p link.Peer, viewer, file uuid.UUID, start bool) (f gen.GetFileToKeepRow, done func(), ok bool) {
	ctx := r.Context()
	f, err := s.mayPlay(ctx, p, viewer, file)
	switch {
	case errors.Is(err, mediastore.ErrNotFound):
		http.NotFound(w, r)
		return f, nil, false
	case err != nil:
		s.fail(w, r, p, "look up a file to convert", err)
		return f, nil, false
	}
	v := viewing{viewer, f.MediaItemID}
	if s.stopped(ctx, p, v) {
		refuse(w, http.StatusForbidden, mediastore.RefusedStopped)
		return f, nil, false
	}
	direct, err := s.q.IsSharedDirectOnly(ctx, gen.IsSharedDirectOnlyParams{LinkID: p.ID, ItemID: f.MediaItemID})
	if err != nil {
		s.fail(w, r, p, "read the limits of a library", err)
		return f, nil, false
	}
	if direct {
		refuse(w, http.StatusForbidden, mediastore.RefusedDirectOnly)
		return f, nil, false
	}
	limits, err := s.q.GetLinkLimits(ctx, p.ID)
	if err != nil {
		s.fail(w, r, p, "read the limits of a link", err)
		return f, nil, false
	}
	streams, conversions := int(limits.MaxStreams), int(limits.MaxConversions)
	if p.Kind == link.KindOutpost {
		streams, conversions = 0, 0 // its people have limits of their own
	}
	rs := s.readers(p)
	// Whoever is refused isn't counted.
	if !rs.room(rs.playing, v, streams) {
		refuse(w, http.StatusTooManyRequests, mediastore.RefusedStreams)
		return f, nil, false
	}
	if !rs.room(rs.converted, v, conversions) {
		refuse(w, http.StatusTooManyRequests, mediastore.RefusedConversions)
		return f, nil, false
	}
	if !start {
		return f, func() {}, true
	}
	watching, ok := rs.begin(v, streams)
	if !ok {
		refuse(w, http.StatusTooManyRequests, mediastore.RefusedStreams)
		return f, nil, false
	}
	converting, ok := rs.count(rs.converted, v, conversions)
	if !ok {
		watching()
		refuse(w, http.StatusTooManyRequests, mediastore.RefusedConversions)
		return f, nil, false
	}
	return f, func() { converting(); watching() }, true
}

// able answers whether a file would be converted, and what is possible.
func (s *Share) able(w http.ResponseWriter, r *http.Request, p link.Peer) {
	file, err := uuid.Parse(r.PathValue("file"))
	viewer, err2 := uuid.Parse(r.Header.Get(headerViewer))
	if err != nil || err2 != nil {
		http.NotFound(w, r)
		return
	}
	if _, _, ok := s.mayConvert(w, r, p, viewer, file, false); !ok {
		return
	}
	a := Able{}
	if a.Features, a.Codecs, err = s.converting.Sessions.FleetFeatures(r.Context()); err != nil {
		s.fail(w, r, p, "list the workers", err)
		return
	}
	a.Width, a.Height, a.Kbps = s.converting.Most()
	reply(w, r, a)
}

// source reads what a film is like: its files in order, all of the same title.
func (s *Share) source(ctx context.Context, item uuid.UUID, films []uuid.UUID) ([]media.File, error) {
	rows, err := s.q.ListFilesOfTitles(ctx, []uuid.UUID{item})
	if err != nil {
		return nil, err
	}
	out := make([]media.File, 0, len(films))
	for _, id := range films {
		n := len(out)
		for _, row := range rows {
			if row.ID == id {
				out = append(out, asFile(row))
			}
		}
		if len(out) == n || out[n].VideoCodec == nil {
			return nil, mediastore.ErrNotFound
		}
	}
	return out, nil
}

// job makes of what the other server asks for one that this server's workers do.
func (s *Share) job(ctx context.Context, id string, a convertAsk, files []media.File) transcode.TranscodeJob {
	width, height, kbps := s.converting.Most()
	most := func(v, limit int) int {
		if limit > 0 && (v == 0 || v > limit) {
			return limit
		}
		return v
	}
	j := transcode.TranscodeJob{
		SessionID: id, SessionDir: transcode.SessionDir(id), Decision: "transcode",
		FilePath: files[0].FilePath, SourceURL: s.converting.Source(ctx, files[0].ID, files[0].FilePath),
		StartOffsetSec: a.Start, OutputTSOffsetSec: a.Shift,
		Width: most(a.Width, width) &^ 1, Height: most(a.Height, height) &^ 1, BitrateKbps: most(a.Kbps, kbps),
		PreferHEVC: a.HEVC, PreferAV1: a.AV1, ForceFMP4: a.FMP4, TSSegments: a.TS, Force8Bit: a.Bits8, OutputLimits: a.Limits,
		AudioCodec: a.Audio, AudioChannels: a.Channels, AudioBitrateKbps: a.AudioKbps, AudioStreamIndex: a.AudioStream,
		AudioPassthrough: a.Passthrough && a.Audio == "copy", NightMode: a.Night, PlaybackRate: a.Rate, BurnSubtitle: a.Burn,
		EnqueuedAt: time.Now(),
	}
	j.Describe(files[0])
	if len(files) > 1 {
		for i, f := range files {
			part := transcode.SourcePart{FileID: f.ID.String(), FilePath: f.FilePath, SourceURL: j.SourceURL}
			if i > 0 {
				part.SourceURL = s.converting.Source(ctx, f.ID, f.FilePath)
			}
			if f.DurationMS != nil {
				part.DurationMS = *f.DurationMS
			}
			j.Parts = append(j.Parts, part)
		}
	}
	return j
}

// convert begins a job, and answers once a worker has it.
func (s *Share) convert(w http.ResponseWriter, r *http.Request, p link.Peer) {
	ctx, cancel := context.WithTimeout(r.Context(), claimTime+10*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	viewer, err := uuid.Parse(r.Header.Get(headerViewer))
	var a convertAsk
	if err != nil || json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&a) != nil || a.check() != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	rs := s.readers(p)
	select {
	case rs.running <- struct{}{}:
		defer func() { <-rs.running }()
	default:
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	f, done, ok := s.mayConvert(w, r, p, viewer, a.Films[0], true)
	if !ok {
		return
	}
	defer done()
	files, err := s.source(ctx, f.MediaItemID, a.Films)
	switch {
	case errors.Is(err, mediastore.ErrNotFound):
		http.NotFound(w, r)
		return
	case err != nil:
		s.fail(w, r, p, "read what a film is like", err)
		return
	}
	id := sessionOf(p.ID, "job", a.Name)
	if old, err := s.converting.Sessions.Get(ctx, id); err == nil && old.UserID == viewer && old.WorkerAddr != "" {
		reply(w, r, convertReply{old.HEVCOutput, old.AV1Output}) // the answer to the first attempt got lost
		return
	}
	if n, err := s.runningFor(ctx, p); err != nil || n >= maxRunning {
		refuse(w, http.StatusTooManyRequests, mediastore.RefusedConversions)
		return
	}
	job := s.job(ctx, id, a, files)
	v := viewing{viewer, f.MediaItemID}
	card := transcode.Session{
		ID: cardOf(p, v), UserID: viewer, MediaItemID: v.item, FileID: f.ID, Decision: "transcode", FilePath: f.FilePath, OverLink: true,
		CreatedAt: time.Now(), LastActivityAt: time.Now(), ClientName: p.DisplayName(), ClientIP: LinkClient(p.ID),
		BitrateKbps: job.BitrateKbps, OutputWidth: job.Width, OutputHeight: job.Height, OutputAudioCodec: job.AudioCodec, OutputAudioChannels: job.AudioChannels,
		HEVCOutput: a.HEVC, AV1Output: a.AV1, AudioStreamIndex: a.AudioStream,
	}
	card.SetTranscodeReasons([]transcode.ReasonMessage{transcode.NewReasonMessage("reason.forLinked", "server", p.DisplayName())})
	if old, err := s.converting.Sessions.Get(ctx, card.ID); err == nil {
		card.CreatedAt = old.CreatedAt
	}
	child := transcode.Session{
		ID: id, UserID: viewer, MediaItemID: v.item, FileID: f.ID, Decision: "transcode", FilePath: f.FilePath, OverLink: true,
		CreatedAt: time.Now(), ParentID: card.ID, ClientName: p.DisplayName(), ClientIP: LinkClient(p.ID),
		HEVCOutput: a.HEVC, AV1Output: a.AV1, FMP4Segments: job.ForcesFMP4(), TSSegments: a.TS,
	}
	for _, one := range []transcode.Session{card, child} {
		if err := s.converting.Sessions.Create(ctx, one); err != nil {
			s.fail(w, r, p, "begin a conversion", err)
			return
		}
	}
	if _, err := s.converting.Sessions.DispatchJob(ctx, job); err != nil {
		s.finish(ctx, id)
		s.fail(w, r, p, "hand out a conversion", err)
		return
	}
	s.log.InfoContext(ctx, "linked servers: converting a title for another server", "server", p.DisplayName(), "session", id, "item", v.item,
		"width", job.Width, "height", job.Height, "kbps", job.BitrateKbps, "from", a.Start)
	got, err := s.claimed(ctx, id)
	if err != nil {
		s.finish(ctx, id)
		if r.Context().Err() == nil || errors.Is(err, errNoWorker) {
			refuse(w, http.StatusTooManyRequests, mediastore.RefusedConversions)
		}
		return
	}
	reply(w, r, convertReply{got.HEVCOutput, got.AV1Output})
}

var errNoWorker = errors.New("linkshare: no worker took the job")

// claimed waits until a worker has begun with a job.
func (s *Share) claimed(ctx context.Context, id string) (*transcode.Session, error) {
	for end := time.Now().Add(claimTime); time.Now().Before(end); {
		got, err := s.converting.Sessions.Get(ctx, id)
		if errors.Is(err, valkey.ErrNotFound) {
			return nil, err // ended meanwhile
		}
		if err == nil && got.WorkerAddr != "" {
			return got, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil, errNoWorker
}

// runningFor counts the jobs of one linked server that somebody still fetches from.
func (s *Share) runningFor(ctx context.Context, p link.Peer) (n int, err error) {
	all, err := s.converting.Sessions.List(ctx)
	if err != nil {
		return 0, err
	}
	for _, one := range all {
		at := one.LastActivityAt
		if at.IsZero() {
			at = one.CreatedAt
		}
		if one.OverLink && one.ParentID != "" && one.ClientIP == LinkClient(p.ID) && time.Since(at) < playingFor {
			n++
		}
	}
	return n, nil
}

// finish ends a job.
func (s *Share) finish(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.converting.Sessions.Delete(ctx, id); err != nil {
		s.log.WarnContext(ctx, "linked servers: end a conversion", "session", id, "err", err)
	}
	if s.converting.Kill != nil {
		s.converting.Kill(id)
	}
}

// job of the request, if whom it is for may still see it. It answers otherwise.
func (s *Share) running(w http.ResponseWriter, r *http.Request, p link.Peer) (sess *transcode.Session, done func(), ok bool) {
	ctx := r.Context()
	name := r.PathValue("name")
	if !conversionName.MatchString(name) {
		http.NotFound(w, r)
		return nil, nil, false
	}
	sess, err := s.converting.Sessions.Get(ctx, sessionOf(p.ID, "job", name))
	if errors.Is(err, valkey.ErrNotFound) {
		http.NotFound(w, r)
		return nil, nil, false
	}
	if err != nil {
		s.fail(w, r, p, "look up a conversion", err)
		return nil, nil, false
	}
	v := viewing{sess.UserID, sess.MediaItemID}
	switch err := s.maySee(ctx, p, v); {
	case errors.Is(err, mediastore.ErrNotFound):
		s.finish(ctx, sess.ID)
		http.NotFound(w, r)
		return nil, nil, false
	case err != nil:
		s.fail(w, r, p, "look up who may see a title", err)
		return nil, nil, false
	}
	if s.stopped(ctx, p, v) {
		s.finish(ctx, sess.ID)
		refuse(w, http.StatusForbidden, mediastore.RefusedStopped)
		return nil, nil, false
	}
	// They are counted, and were let in when it began.
	rs := s.readers(p)
	watching, _ := rs.count(rs.playing, v, 0)
	converting, _ := rs.count(rs.converted, v, 0)
	s.converting.Sessions.TouchActivity(ctx, sess.ID)
	s.converting.Sessions.TouchActivity(ctx, sess.ParentID)
	return sess, func() { converting(); watching() }, true
}

// converted sends one of the files that a job has made.
func (s *Share) converted(w http.ResponseWriter, r *http.Request, p link.Peer) {
	part := r.PathValue("part")
	if !conversionPart.MatchString(part) {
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
	sess, done, ok := s.running(w, r, p)
	if !ok {
		return
	}
	defer done()
	s.converting.Send(pacedWriter{w, r.Context(), rs.pace}, r, sess, part)
}

// convertedHead says how far a job is.
func (s *Share) convertedHead(w http.ResponseWriter, r *http.Request, p link.Peer) {
	ending := r.URL.Query().Get("ext")
	if ending != ".ts" && ending != ".m4s" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if sess, done, ok := s.running(w, r, p); ok {
		defer done()
		_, _ = io.WriteString(w, strconv.Itoa(s.converting.Head(r.Context(), sess, ending)))
	}
}

// endConversion ends a job because nobody at the other end wants it any more.
func (s *Share) endConversion(w http.ResponseWriter, r *http.Request, p link.Peer) {
	if name := r.PathValue("name"); conversionName.MatchString(name) {
		id := sessionOf(p.ID, "job", name)
		if sess, err := s.converting.Sessions.Get(r.Context(), id); err == nil {
			s.finish(r.Context(), id)
			s.log.InfoContext(r.Context(), "linked servers: a conversion for another server ended", "server", p.DisplayName(), "session", id, "item", sess.MediaItemID)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// speed sends zeros for a few seconds, as fast as this server lets that one have a film.
func (s *Share) speed(w http.ResponseWriter, r *http.Request, p link.Peer) {
	ctx, cancel := context.WithTimeout(r.Context(), testTime)
	defer cancel()
	out := pacedWriter{w, ctx, s.readers(p).pace}
	w.Header().Set("Content-Type", "application/octet-stream")
	piece := make([]byte, paceStep)
	for sent := 0; sent < speedBytes; sent += len(piece) {
		if _, err := out.Write(piece); err != nil {
			return
		}
	}
}
