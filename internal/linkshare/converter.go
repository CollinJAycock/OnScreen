package linkshare

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/transcode"
	"github.com/onscreen/onscreen/internal/valkey"
)

// The side where somebody watches.

// Converter has films converted by the linked server they come from. To the rest of this
// server it is one more worker, whose address is LinkClient of that link.
type Converter struct {
	p        *Player
	q        *gen.Queries
	sessions *transcode.SessionStore
	log      *slog.Logger

	mu   sync.Mutex
	jobs map[string]conversion // by their name
}

type conversion struct {
	use
	session string // here
}

const (
	// ableTime is how long the other server may take to say whether it converts something.
	ableTime = 8 * time.Second
	// partTime is how long somebody waits for a piece while the connection is gone. The
	// player asks again after that.
	partTime = 25 * time.Second
	maxPart  = 512 << 20
	// lookAfter is how often it looks whether somebody still wants what is converted.
	lookAfter = 3 * time.Second
)

// NewConverter builds it. sessions is where this server keeps its own.
func NewConverter(db gen.DBTX, p *Player, sessions *transcode.SessionStore, log *slog.Logger) *Converter {
	c := &Converter{p: p, q: gen.New(db), sessions: sessions, log: log, jobs: map[string]conversion{}}
	p.rate = func(ctx context.Context, key string) int {
		n, err := c.q.GetRateOfFile(ctx, key)
		if err != nil {
			return 0
		}
		return int(n)
	}
	p.more = c.routes
	return c
}

// Original is the path of a file on the server that it comes from: its own, or that of what
// an outpost keeps on its disk. false for a file that is only here.
func (c *Converter) Original(ctx context.Context, f media.File) (string, bool) {
	if mediastore.IsRemote(f.FilePath) {
		return f.FilePath, true
	}
	if c.p.mask != nil {
		return "", false // only an outpost keeps any
	}
	row, err := c.q.GetOriginalOfKept(ctx, f.ID)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			c.log.WarnContext(ctx, "linked servers: look up the original of a file", "file", f.ID, "err", err)
		}
		return "", false
	}
	return "link://" + row.LinkID.String() + "/" + row.RemoteID.String(), true
}

// Room is how many kilobits a second a film from there may take, for whoever ctx is. known
// is false when nobody knows how fast that line is.
func (c *Converter) Room(ctx context.Context, key string) (kbps int, known bool) {
	link, _, ok := parseRemote(key)
	if !ok {
		return 0, false
	}
	go c.p.measure(context.WithoutCancel(ctx), link, testAfter) // for the next one, if this is old
	return c.p.Room(link, c.p.viewerOf(ctx))
}

// Able asks the other server what it would do with a file, for whoever ctx is. The error is
// ErrOffline, a RefusedError or ErrNotFound.
func (c *Converter) Able(ctx context.Context, key string) (Able, error) {
	var a Able
	link, file, ok := parseRemote(key)
	if !ok {
		return a, mediastore.ErrNotFound
	}
	err := c.p.request(ctx, ableTime, link, c.p.viewerOf(ctx), http.MethodGet, pathConvert+"/"+file.String(), nil, &a)
	return a, err
}

// request makes a JSON request for a viewer. Often only one of the two connections broke,
// so it is made again once.
func (p *Player) request(ctx context.Context, most time.Duration, link, viewer uuid.UUID, method, path string, in, out any) (err error) {
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for range 2 {
		if err = p.once(ctx, most, link, viewer, method, path, body, out); !errors.Is(err, mediastore.ErrOffline) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

func (p *Player) once(ctx context.Context, most time.Duration, link, viewer uuid.UUID, method, path string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, most)
	defer cancel()
	stop := p.watch(ctx, link)
	defer stop()
	res, err := p.conn.Do(ctx, link, method, path, http.Header{headerViewer: {p.called(link, viewer)}, "Content-Type": {"application/json"}}, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %w", mediastore.ErrOffline, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return playError(res)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("%w: %w", mediastore.ErrOffline, err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%w: %w", errBadData, err)
	}
	return nil
}

// Dispatch has a job done by the server that its film comes from. It implements
// transcode.SessionStore.WithElsewhere.
func (c *Converter) Dispatch(ctx context.Context, j transcode.TranscodeJob) (string, error) {
	link, file, ok := parseRemote(j.FilePath)
	if !ok {
		return "", fmt.Errorf("%w: %s isn't on a linked server", mediastore.ErrNotFound, j.FilePath)
	}
	sess, err := c.sessions.Get(ctx, j.SessionID)
	if err != nil {
		return "", fmt.Errorf("look up the session of a job: %w", err)
	}
	a := convertAsk{
		Name: transcode.SessionDirName(j.SessionID, j.Incarnation), Films: []uuid.UUID{file}, Start: j.StartOffsetSec, Shift: j.OutputTSOffsetSec,
		Width: j.Width, Height: j.Height, Kbps: j.BitrateKbps, HEVC: j.PreferHEVC, AV1: j.PreferAV1, FMP4: j.ForcesFMP4(), TS: j.TSSegments, Bits8: j.Force8Bit,
		Limits: j.OutputLimits, Audio: j.AudioCodec, Channels: j.AudioChannels, AudioKbps: j.AudioBitrateKbps, AudioStream: j.AudioStreamIndex,
		Passthrough: j.AudioPassthrough, Night: j.NightMode, Rate: j.PlaybackRate, Burn: j.BurnSubtitle,
	}
	if len(j.Parts) > 1 {
		a.Films = nil
		for _, part := range j.Parts {
			from, id, ok := parseRemote(part.FilePath)
			if !ok || from != link {
				return "", fmt.Errorf("%w: a part of it isn't there", mediastore.ErrNotFound)
			}
			a.Films = append(a.Films, id)
		}
	}
	var got convertReply
	if err := c.p.request(ctx, claimTime+5*time.Second, link, sess.UserID, http.MethodPost, pathConvert, a, &got); err != nil {
		// It may have begun, and the answer got lost.
		c.note(a.Name, conversion{use{link: link, viewer: sess.UserID, last: time.Now()}, j.SessionID})
		go c.end(a.Name)
		return "", fmt.Errorf("have a film converted by a linked server: %w", err)
	}
	c.note(a.Name, conversion{use{link: link, viewer: sess.UserID, kbps: j.BitrateKbps + max(j.AudioBitrateKbps, 128), last: time.Now()}, j.SessionID})
	if err := c.sessions.SetWorkerInfo(ctx, j.SessionID, "link", LinkClient(link), got.HEVC, got.AV1); err != nil {
		c.end(a.Name) // it was stopped meanwhile
		return "", fmt.Errorf("note who converts a film: %w", err)
	}
	c.log.InfoContext(ctx, "linked servers: a linked server converts a film", "session_id", j.SessionID, "link", link,
		"width", j.Width, "height", j.Height, "kbps", j.BitrateKbps, "from", j.StartOffsetSec)
	return LinkClient(link), nil
}

func (c *Converter) note(name string, j conversion) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, old := range c.jobs {
		if time.Since(old.last) > 12*time.Hour {
			delete(c.jobs, k)
		}
	}
	c.jobs[name] = j
}

// KillSession ends what is converted elsewhere for a session, whichever attempt that is. The
// other server ends it by itself too, some time after nobody has asked for any of it.
func (c *Converter) KillSession(id string) {
	c.mu.Lock()
	var names []string
	for name := range c.jobs {
		if name == id || strings.HasPrefix(name, id+"-i") {
			names = append(names, name)
		}
	}
	c.mu.Unlock()
	for _, name := range names {
		go c.end(name)
	}
}

// Run ends what is converted elsewhere for sessions that are gone, or go on with another
// attempt, however that came about: a worker of this server's own looks after that itself,
// and a linked server can't.
func (c *Converter) Run(ctx context.Context) {
	t := time.NewTicker(lookAfter)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.sweep(ctx)
		}
	}
}

func (c *Converter) sweep(ctx context.Context) {
	c.mu.Lock()
	jobs := maps.Clone(c.jobs)
	c.mu.Unlock()
	for name, j := range jobs {
		sess, err := c.sessions.Get(ctx, j.session)
		if errors.Is(err, valkey.ErrNotFound) || err == nil && sess.DirName() != name {
			go c.end(name)
		}
	}
}

func (c *Converter) end(name string) {
	c.mu.Lock()
	j, ok := c.jobs[name]
	delete(c.jobs, name)
	c.mu.Unlock()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ableTime)
	defer cancel()
	if res, err := c.p.conn.Do(ctx, j.link, http.MethodDelete, pathConvert+"/"+name, nil, nil); err == nil {
		_ = res.Body.Close()
	}
}

// ── What it has made ─────────────────────────────────────────────────────────

// Worker is where the files of a conversion are fetched from: what the address of a session
// (Session.WorkerAddr) stands for on this computer. false for a worker of this server's own.
func (c *Converter) Worker(addr string) (host string, ok bool) {
	id, ok := strings.CutPrefix(addr, ClientPrefix)
	if !ok || c.p.address == "" {
		return "", false
	}
	return strings.TrimPrefix(c.p.address, "http://") + "convert/" + id, true
}

// routes answers there, as a worker does.
func (c *Converter) routes(mux *http.ServeMux, path string) {
	mux.HandleFunc("GET "+path+"convert/{link}/segments/{name}/{part}", c.part)
	mux.HandleFunc("GET "+path+"convert/{link}/seghead/{name}", c.head)
}

// part passes on one of the files. When the connection breaks, it goes on where it was as
// soon as there is another one.
func (c *Converter) part(w http.ResponseWriter, r *http.Request) {
	link, err := uuid.Parse(r.PathValue("link"))
	name, part := r.PathValue("name"), r.PathValue("part")
	if err != nil || !conversionName.MatchString(name) || !conversionPart.MatchString(part) {
		http.NotFound(w, r)
		return
	}
	c.mu.Lock()
	if j, ok := c.jobs[name]; ok {
		j.last = time.Now()
		c.jobs[name] = j
		c.p.using(name, j.use)
	}
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), partTime)
	defer cancel()
	path := pathConvert + "/" + name + "/files/" + part
	if part == "index.m3u8" && r.Method != http.MethodHead {
		c.playlist(ctx, w, link, path)
		return
	}
	var sent int64
	for wait := time.Duration(0); ; wait = min(wait+250*time.Millisecond, time.Second) {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		if ctx.Err() != nil {
			break
		}
		res, err := c.fetch(ctx, r.Method, link, path)
		if err != nil {
			continue
		}
		if res.StatusCode != http.StatusOK {
			_ = res.Body.Close()
			if sent == 0 {
				passStatus(w, res)
				return
			}
			break // it was there, and isn't any more
		}
		if r.Method == http.MethodHead {
			_ = res.Body.Close()
			return
		}
		n, err := c.pass(ctx, w, res, link, sent)
		_ = res.Body.Close()
		sent += n
		if err == nil {
			return
		}
	}
	if sent > 0 {
		panic(http.ErrAbortHandler) // so that nobody takes it for all of it
	}
	http.Error(w, "the linked server can't be reached", http.StatusServiceUnavailable)
}

// pass sends on what comes after the first bytes.
func (c *Converter) pass(ctx context.Context, w http.ResponseWriter, res *http.Response, link uuid.UUID, skip int64) (n int64, err error) {
	line, began, waited := c.p.line(link), time.Now(), time.Duration(0)
	measured := (&reading{g: line}).reader(c.p.watchedBody(ctx, link, res.Body))
	body := readerFunc(func(b []byte) (int, error) {
		at := time.Now()
		n, err := measured.Read(b)
		waited += time.Since(at)
		return n, err
	})
	if skip > 0 {
		if _, err := io.CopyN(io.Discard, body, skip); err != nil {
			return 0, err
		}
	} else if res.ContentLength > 0 && res.ContentLength <= maxPart {
		w.Header().Set("Content-Length", strconv.FormatInt(res.ContentLength, 10))
	}
	n, err = io.Copy(w, io.LimitReader(body, maxPart-skip))
	if err == nil {
		line.piece(began, n+skip, waited)
	}
	return n, err
}

func (c *Converter) fetch(ctx context.Context, method string, link uuid.UUID, path string) (*http.Response, error) {
	stop := c.p.watch(ctx, link)
	defer stop()
	return c.p.conn.Do(ctx, link, method, path, nil, nil)
}

func passStatus(w http.ResponseWriter, res *http.Response) {
	status := res.StatusCode
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, "not there", status)
}

// playlistLine is all that is taken over from a playlist: it goes to people's players, and
// an address in it would have them ask somebody else.
var playlistLine = regexp.MustCompile(`^(#EXTM3U|#EXT-X-(VERSION|TARGETDURATION|MEDIA-SEQUENCE):[0-9]{1,9}|#EXT-X-PLAYLIST-TYPE:(EVENT|VOD)|#EXT-X-INDEPENDENT-SEGMENTS|#EXT-X-DISCONTINUITY|#EXT-X-ENDLIST|#EXT-X-MAP:URI="init\.mp4"|#EXTINF:[0-9]{1,5}(\.[0-9]{1,9})?,|seg[0-9]{5,9}\.(ts|m4s))$`)

func cleanPlaylist(b []byte) ([]byte, error) {
	if !bytes.HasPrefix(b, []byte("#EXTM3U")) {
		return nil, errBadData
	}
	var out bytes.Buffer
	for lines := bufio.NewScanner(bytes.NewReader(b)); lines.Scan(); {
		if line := bytes.TrimSpace(lines.Bytes()); playlistLine.Match(line) {
			out.Write(line)
			out.WriteByte('\n')
		}
	}
	return out.Bytes(), nil
}

func (c *Converter) playlist(ctx context.Context, w http.ResponseWriter, link uuid.UUID, path string) {
	res, err := c.fetch(ctx, http.MethodGet, link, path)
	if err == nil && res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		passStatus(w, res)
		return
	}
	var b []byte
	if err == nil {
		b, err = io.ReadAll(io.LimitReader(c.p.watchedBody(ctx, link, res.Body), 5<<20))
		_ = res.Body.Close()
	}
	if err == nil {
		b, err = cleanPlaylist(b)
	}
	if err != nil {
		http.Error(w, "the linked server can't be reached", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write(b)
}

func (c *Converter) head(w http.ResponseWriter, r *http.Request) {
	link, err := uuid.Parse(r.PathValue("link"))
	name, ending := r.PathValue("name"), r.URL.Query().Get("ext")
	if err != nil || !conversionName.MatchString(name) || ending != ".ts" && ending != ".m4s" {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), partTime)
	defer cancel()
	res, err := c.fetch(ctx, http.MethodGet, link, pathConvert+"/"+name+"/head?ext="+ending)
	if err != nil {
		http.Error(w, "the linked server can't be reached", http.StatusServiceUnavailable)
		return
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 16))
	n, err2 := strconv.Atoi(strings.TrimSpace(string(b)))
	if res.StatusCode != http.StatusOK || err != nil || err2 != nil {
		passStatus(w, res)
		return
	}
	_, _ = io.WriteString(w, strconv.Itoa(max(n, -1)))
}
