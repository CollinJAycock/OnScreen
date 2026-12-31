package linkshare

import (
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/time/rate"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// Pictures reads this server's artwork. *artwork.Manager satisfies it.
type Pictures interface {
	Store() mediastore.Store
	Fit(ctx context.Context, path string, width, height int, png bool) ([]byte, error)
}

// Share answers linked servers' requests about the libraries shared with them.
type Share struct {
	db       gen.DBTX
	q        *gen.Queries
	pictures Pictures
	// folders lists a library's folders, which its art paths are relative to.
	folders func(ctx context.Context, library uuid.UUID) []string
	// changed is told that a linked server says its shares have changed.
	changed func(p link.Peer)
	// accounts answers for the people of an outpost's household; see
	// WithAccounts.
	accounts Accounts
	pairing  Pairing
	// files, for outposts; see WithFiles.
	files Files
	pace  *pacer
	write *gen.Queries
	// diary, for outposts; see WithHistory.
	diary History
	// salt goes into every hash; see ListSharedItems.
	salt string
	log  *slog.Logger

	// watching is what this server knows about what is playing; see WithWatching.
	watching Watching
	// converting, for linked servers and outposts; see WithConverting.
	converting Converting

	mu      sync.Mutex
	peers   map[uuid.UUID]*allowance
	reading map[uuid.UUID]*readers
}

// allowance is what one linked server may use of this one. More than that has
// to wait, so this server's own viewers don't notice.
type allowance struct {
	rate  *rate.Limiter
	slots chan struct{}
	// Pictures are decoded and encoded for every request. The other server
	// keeps them, so it asks for each only once.
	pictures     *rate.Limiter
	pictureSlots chan struct{}
	// copies are the files being sent.
	copies chan struct{}
	// signIns: checking a password is meant to be slow. Wrong ones have limits of
	// their own.
	signIns *rate.Limiter
	// lists: working out a library's list reads all of it, and so does counting
	// what is in each. One at a time, with
	// a rest twice as long as it took.
	lists chan struct{}
	// changes limits what an outpost can have stored about its people.
	changes *rate.Limiter
	// speed: one test of the line at a time.
	speed chan struct{}
}

func newAllowance() *allowance {
	return &allowance{
		rate: rate.NewLimiter(30, 100), slots: make(chan struct{}, 4), signIns: rate.NewLimiter(1, 10),
		pictures: rate.NewLimiter(20, 60), pictureSlots: make(chan struct{}, max(1, min(2, runtime.GOMAXPROCS(0)/2))),
		lists: make(chan struct{}, 1), copies: make(chan struct{}, 2), changes: rate.NewLimiter(changesPerSecond, changesAtOnce), speed: make(chan struct{}, 1),
	}
}

// NewShare builds the sharing side. db may be a read-only replica. secret keys
// the hashes in the lists; when it changes, linked servers copy everything
// again.
func NewShare(db gen.DBTX, pictures Pictures, folders func(ctx context.Context, library uuid.UUID) []string, changed func(p link.Peer), secret []byte, log *slog.Logger) *Share {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte("onscreen linked server lists/" + format))
	return &Share{db: db, q: gen.New(db), pictures: pictures, folders: folders, changed: changed, salt: hex.EncodeToString(h.Sum(nil)), log: log,
		peers: map[uuid.UUID]*allowance{}, reading: map[uuid.UUID]*readers{}}
}

func (s *Share) allowance(id uuid.UUID) *allowance {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.peers[id]
	if a == nil {
		a = newAllowance()
		s.peers[id] = a
	}
	return a
}

// Handler answers one linked server.
func (s *Share) Handler(p link.Peer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+pathLibraries, func(w http.ResponseWriter, r *http.Request) { s.libraries(w, r, p) })
	mux.HandleFunc("GET "+pathLibraries+"/{id}/list", func(w http.ResponseWriter, r *http.Request) { s.list(w, r, p) })
	mux.HandleFunc("POST "+pathItems, func(w http.ResponseWriter, r *http.Request) { s.items(w, r, p) })
	mux.HandleFunc("POST "+pathChanged, func(w http.ResponseWriter, _ *http.Request) {
		if s.changed != nil {
			s.changed(p)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if p.Kind == link.KindOutpost {
		mux.HandleFunc("GET "+pathHousehold, func(w http.ResponseWriter, r *http.Request) { s.household(w, r, p) })
		mux.HandleFunc("POST "+pathSignIn, func(w http.ResponseWriter, r *http.Request) { s.signIn(w, r, p) })
		mux.HandleFunc("POST "+pathPair, func(w http.ResponseWriter, r *http.Request) { s.pair(w, r, p) })
		mux.HandleFunc("POST "+pathPairPoll, func(w http.ResponseWriter, r *http.Request) { s.pairPoll(w, r, p) })
	}
	if p.Kind == link.KindOutpost && s.diary.Pool != nil {
		mux.HandleFunc("POST "+pathHistory, func(w http.ResponseWriter, r *http.Request) { s.history(w, r, p) })
	}
	keeps := p.Kind == link.KindOutpost && s.files.Store != nil
	if keeps {
		mux.HandleFunc("POST "+pathWanted, func(w http.ResponseWriter, r *http.Request) { s.wanted(w, r, p) })
		mux.HandleFunc("POST "+pathPins, func(w http.ResponseWriter, r *http.Request) { s.pins(w, r, p) })
		mux.HandleFunc("POST "+pathReport, func(w http.ResponseWriter, r *http.Request) { s.report(w, r, p) })
		mux.HandleFunc("POST "+pathHome, func(w http.ResponseWriter, r *http.Request) { s.home(w, r, p) })
		mux.HandleFunc("GET "+pathItems+"/{id}/files", func(w http.ResponseWriter, r *http.Request) { s.titleFiles(w, r, p) })
		mux.HandleFunc("GET "+pathItems+"/{id}/seek/{name}", func(w http.ResponseWriter, r *http.Request) { s.thumb(w, r, p) })
		mux.HandleFunc("GET "+pathFiles+"/{id}/subtitles/{sub}", func(w http.ResponseWriter, r *http.Request) { s.subtitle(w, r, p) })
	}
	plays := s.files.Store != nil
	if plays {
		mux.HandleFunc("GET "+pathExtras+"/{id}", func(w http.ResponseWriter, r *http.Request) { s.extras(w, r, p) })
		mux.HandleFunc("GET "+pathExtras+"/{id}/seek/{name}", func(w http.ResponseWriter, r *http.Request) { s.playThumb(w, r, p) })
		mux.HandleFunc("GET "+pathPlay+"/{id}/subtitles/{sub}", func(w http.ResponseWriter, r *http.Request) { s.playSubtitle(w, r, p) })
	}
	a := s.allowance(p.ID)
	out := http.NewServeMux()
	out.Handle("/", limited(a.rate, a.slots, mux))
	out.Handle("GET "+pathItems+"/{id}/art/{kind}", limited(a.pictures, a.pictureSlots,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.art(w, r, p) })))
	if keeps {
		// A film takes hours, so this has no time limit.
		out.HandleFunc("GET "+pathFiles+"/{id}", func(w http.ResponseWriter, r *http.Request) {
			done, err := slot(r.Context(), a.copies)
			if err != nil {
				return
			}
			defer done()
			s.file(w, r, p)
		})
	}
	if plays {
		// No time limit either. It has limits of its own.
		out.HandleFunc("GET "+pathPlay+"/{id}", func(w http.ResponseWriter, r *http.Request) { s.play(w, r, p) })
		out.HandleFunc("GET "+pathPlay+"/{id}/text/{stream}", func(w http.ResponseWriter, r *http.Request) { s.playText(w, r, p) })
		out.HandleFunc("GET "+pathSpeed, func(w http.ResponseWriter, r *http.Request) {
			done, err := slot(r.Context(), a.speed)
			if err != nil {
				return
			}
			defer done()
			s.speed(w, r, p)
		})
	}
	if plays && s.converting.Sessions != nil {
		mux.HandleFunc("GET "+pathConvert+"/{file}", func(w http.ResponseWriter, r *http.Request) { s.able(w, r, p) })
		mux.HandleFunc("DELETE "+pathConvert+"/{name}", func(w http.ResponseWriter, r *http.Request) { s.endConversion(w, r, p) })
		// These wait for a worker, or for the next piece. They have limits of their own.
		out.HandleFunc("POST "+pathConvert, func(w http.ResponseWriter, r *http.Request) { s.convert(w, r, p) })
		out.HandleFunc("GET "+pathConvert+"/{name}/files/{part}", func(w http.ResponseWriter, r *http.Request) { s.converted(w, r, p) })
		out.HandleFunc("GET "+pathConvert+"/{name}/head", func(w http.ResponseWriter, r *http.Request) { s.convertedHead(w, r, p) })
	}
	return out
}

func limited(rate *rate.Limiter, slots chan struct{}, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		if rate.Wait(ctx) != nil {
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ctx.Done():
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Share) fail(w http.ResponseWriter, r *http.Request, p link.Peer, what string, err error) {
	if r.Context().Err() == nil {
		s.log.WarnContext(r.Context(), "linked servers: "+what, "server", p.DisplayName(), "err", err)
	}
	http.Error(w, "try again", http.StatusServiceUnavailable)
}

// listing waits for this server's turn to have a list worked out; done ends it. See
// allowance.lists.
func (s *Share) listing(w http.ResponseWriter, r *http.Request, p link.Peer) (done func(), ok bool) {
	a := s.allowance(p.ID)
	select {
	case a.lists <- struct{}{}:
		started := time.Now()
		return func() { time.AfterFunc(min(2*time.Since(started), 30*time.Second), func() { <-a.lists }) }, true
	case <-r.Context().Done():
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return nil, false
	}
}

func (s *Share) libraries(w http.ResponseWriter, r *http.Request, p link.Peer) {
	done, ok := s.listing(w, r, p)
	if !ok {
		return
	}
	defer done()
	rows, err := s.q.ListSharedLibraries(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, p, "list shared libraries", err)
		return
	}
	counts, err := s.q.CountSharedTopLevel(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, p, "count shared libraries", err)
		return
	}
	out := make([]Offer, 0, len(rows))
	for _, l := range rows {
		o := Offer{ID: l.ID, Name: l.Name, Type: l.Type, Viewers: l.Viewers, Withheld: l.Withheld, Downloads: l.Downloads}
		for _, c := range counts {
			if c.LibraryID == l.ID {
				o.Items = int(c.Items)
			}
		}
		out = append(out, o)
	}
	reply(w, r, out)
}

// list sends every title of a library: its kind, id and hash.
func (s *Share) list(w http.ResponseWriter, r *http.Request, p link.Peer) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	done, ok := s.listing(w, r, p)
	if !ok {
		return
	}
	defer done()
	// Not shared (any more) is an answer, and not the same as empty.
	shared, err := s.q.ListSharedLibraries(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, p, "list a shared library", err)
		return
	}
	if !slices.ContainsFunc(shared, func(l gen.ListSharedLibrariesRow) bool { return l.ID == id }) {
		http.NotFound(w, r)
		return
	}
	rows, err := s.q.ListSharedItems(r.Context(), gen.ListSharedItemsParams{Salt: s.salt, LinkID: p.ID, LibraryID: pgtype.UUID{Bytes: id, Valid: true}})
	if err != nil {
		s.fail(w, r, p, "list a shared library", err)
		return
	}
	slices.SortFunc(rows, func(a, b gen.ListSharedItemsRow) int { return slices.Compare(a.ID[:], b.ID[:]) })
	body := make([]byte, 0, len(rows)*entrySize)
	for _, row := range rows {
		kind := slices.Index(itemTypes, row.Type)
		if kind < 0 {
			continue
		}
		body = appendEntry(body, entry{byte(kind), row.ID, s.seal(row.ID, row.Hash)})
	}
	sum := sha256.Sum256(body)
	tag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", tag)
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// seal makes a title's hash safe to send. The database's own hash is quick, but it
// isn't made to keep a secret, even with one in front of it.
func (s *Share) seal(id uuid.UUID, hash int64) int64 {
	h := hmac.New(sha256.New, []byte(s.salt))
	h.Write(id[:])
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(hash))) //nolint:gosec // G115: the bits, not the number
	return int64(binary.BigEndian.Uint64(h.Sum(nil)))         //nolint:gosec // G115: the same
}

// seen is who may see a title, and the hash that goes with that.
type seen struct {
	viewers []uuid.UUID
	hash    int64
}

// visible narrows ids down to the titles p may see, and says who may see each.
func (s *Share) visible(ctx context.Context, p link.Peer, ids []uuid.UUID) (map[uuid.UUID]seen, error) {
	if len(ids) == 0 {
		return nil, nil // to the query, no ids means every title
	}
	rows, err := s.q.ListSharedItems(ctx, gen.ListSharedItemsParams{Salt: s.salt, LinkID: p.ID, Ids: ids})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]seen, len(rows))
	for _, r := range rows {
		out[r.ID] = seen{r.Viewers, s.seal(r.ID, r.Hash)}
	}
	return out, nil
}

// items sends the details of the titles asked for, leaving out any the other
// server may not see (any more).
func (s *Share) items(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req itemsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || len(req.IDs) > pageItems {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	visible, err := s.visible(r.Context(), p, req.IDs)
	if err != nil {
		s.fail(w, r, p, "read shared titles", err)
		return
	}
	out, err := s.load(r.Context(), p, visible)
	if err != nil {
		s.fail(w, r, p, "read shared titles", err)
		return
	}
	reply(w, r, itemsReply{Items: out})
}

func (s *Share) load(ctx context.Context, p link.Peer, visible map[uuid.UUID]seen) ([]item, error) {
	if len(visible) == 0 {
		return []item{}, nil
	}
	ids := slices.Collect(maps.Keys(visible))
	rows, err := s.q.GetItemsToShare(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]item, len(rows))
	at := make(map[uuid.UUID]*item, len(rows))
	folders := map[uuid.UUID][]string{}
	var imdb []string
	for i, row := range rows {
		out[i] = toItem(row)
		out[i].Viewers, out[i].Hash = visible[row.ID].viewers, visible[row.ID].hash
		at[row.ID] = &out[i]
		if out[i].IMDB != "" {
			imdb = append(imdb, out[i].IMDB)
		}
		if _, ok := folders[row.LibraryID]; !ok {
			folders[row.LibraryID] = s.folders(ctx, row.LibraryID)
		}
		out[i].Art = s.artTags(ctx, row, folders[row.LibraryID])
	}
	files, err := s.q.GetFilesToShare(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		it := at[f.MediaItemID]
		it.Files = append(it.Files, toFile(f))
	}
	markers, err := s.q.GetMarkersToShare(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, m := range markers {
		it := at[m.MediaItemID]
		it.Markers = append(it.Markers, marker{m.Kind, m.StartMs, m.EndMs, m.Source})
	}
	credits, err := s.q.GetCreditsToShare(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, c := range credits {
		it := at[c.MediaItemID]
		it.Credits = append(it.Credits, credit{TMDB: deref(c.TmdbID), Name: c.Name, Photo: deref(c.ProfilePath), Role: c.Role, Job: c.Job,
			Character: deref(c.Character), Order: c.Ord})
	}
	studios, err := s.q.GetStudiosToShare(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, st := range studios {
		it := at[st.MediaItemID]
		it.Studios = append(it.Studios, studio{st.Name, st.Kind, deref(st.TmdbID)})
	}
	artists, err := s.q.GetTrackArtistsToShare(ctx, ids)
	if err != nil {
		return nil, err
	}
	names := make([]uuid.UUID, len(artists))
	for i, a := range artists {
		names[i] = a.ArtistID
	}
	// An artist can be held back when the track isn't.
	seen, err := s.visible(ctx, p, names)
	if err != nil {
		return nil, err
	}
	for _, a := range artists {
		if _, ok := seen[a.ArtistID]; ok {
			it := at[a.TrackID]
			it.Artists = append(it.Artists, trackArtist{a.ArtistID, a.Role})
		}
	}
	if len(imdb) > 0 {
		ratings, err := s.q.GetExternalRatingsToShare(ctx, imdb)
		if err != nil {
			return nil, err
		}
		for i := range out {
			for _, e := range ratings {
				if e.ImdbID == out[i].IMDB {
					out[i].External = &external{e.ImdbRating, e.ImdbVotes, e.RottenTomatoes, e.Metacritic}
				}
			}
		}
	}
	return out, nil
}

func artPath(row gen.GetItemsToShareRow, kind string) string {
	switch kind {
	case "poster":
		return deref(row.PosterPath)
	case "fanart":
		return deref(row.FanartPath)
	case "thumb":
		return deref(row.ThumbPath)
	case "logo":
		return deref(row.LogoPath)
	case "banner":
		return deref(row.BannerPath)
	case "disc":
		return deref(row.DiscArtPath)
	}
	return ""
}

// findArt looks a picture up under the library's folders.
func (s *Share) findArt(ctx context.Context, folders []string, rel string) (string, mediastore.FileInfo, bool) {
	clean := path.Clean("/" + filepath.ToSlash(rel))[1:]
	if rel == "" || clean == "" {
		return "", mediastore.FileInfo{}, false
	}
	for _, f := range folders {
		abs := filepath.Join(f, filepath.FromSlash(clean))
		if info, err := mediastore.StatFile(ctx, s.pictures.Store(), abs); err == nil {
			return abs, info, true
		}
	}
	return "", mediastore.FileInfo{}, false
}

// artTags names each picture by the file it is, so the other server fetches it
// again when the file changes and not otherwise.
func (s *Share) artTags(ctx context.Context, row gen.GetItemsToShareRow, folders []string) map[string]string {
	tags := map[string]string{}
	for _, k := range artKinds {
		rel := artPath(row, k.name)
		if _, info, ok := s.findArt(ctx, folders, rel); ok {
			// Keyed like the hashes: it is made of a path, which isn't sent.
			h := hmac.New(sha256.New, []byte(s.salt))
			fmt.Fprintf(h, "%s\x00%d\x00%s", rel, info.Size, info.ModTime.UTC().Format(time.RFC3339Nano))
			tags[k.name] = hex.EncodeToString(h.Sum(nil)[:8])
		}
	}
	return tags
}

func (s *Share) art(w http.ResponseWriter, r *http.Request, p link.Peer) {
	id, err := uuid.Parse(r.PathValue("id"))
	kind, ok := artKindOf(r.PathValue("kind"))
	if err != nil || !ok {
		http.NotFound(w, r)
		return
	}
	ids, err := s.visible(r.Context(), p, []uuid.UUID{id})
	if err != nil {
		s.fail(w, r, p, "read a shared picture", err)
		return
	}
	if len(ids) == 0 {
		http.NotFound(w, r)
		return
	}
	rows, err := s.q.GetItemsToShare(r.Context(), []uuid.UUID{id})
	if err != nil || len(rows) == 0 {
		s.fail(w, r, p, "read a shared picture", err)
		return
	}
	abs, _, ok := s.findArt(r.Context(), s.folders(r.Context(), rows[0].LibraryID), artPath(rows[0], kind.name))
	if !ok {
		http.NotFound(w, r)
		return
	}
	data, err := s.pictures.Fit(r.Context(), abs, kind.width, kind.height, kind.png)
	if err != nil {
		s.log.DebugContext(r.Context(), "linked servers: a shared picture can't be read", "path", abs, "err", err)
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", map[bool]string{true: "image/png", false: "image/jpeg"}[kind.png])
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

// reply sends JSON, packed when the other side takes it: details are mostly
// text, and a home's upload is slow.
func reply(w http.ResponseWriter, r *http.Request, v any) {
	w.Header().Set("Content-Type", "application/json")
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		_ = json.NewEncoder(w).Encode(v)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	z := gzip.NewWriter(w)
	_ = json.NewEncoder(z).Encode(v)
	_ = z.Close()
}
