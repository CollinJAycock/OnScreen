package linkshare

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"

	"github.com/onscreen/onscreen/internal/db"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// Links knows the linked servers. *link.PGStore satisfies it.
type Links interface {
	Peers(ctx context.Context) ([]link.Peer, error)
}

// Conn makes requests to them. *link.Manager satisfies it.
type Conn interface {
	Do(ctx context.Context, id uuid.UUID, method, path string, header http.Header, body io.Reader) (*http.Response, error)
}

// Libraries removes a library with everything in it. *library.Service
// satisfies it.
type Libraries interface {
	Delete(ctx context.Context, id uuid.UUID) error
	// Purge takes up a Delete that was interrupted.
	Purge(ctx context.Context, id uuid.UUID) error
}

// Errors an admin can cause.
var (
	ErrNotOffered   = errors.New("linkshare: the linked server doesn't share that library")
	ErrAlreadyAdded = errors.New("linkshare: that library is already here")
)

// States of a linked library (libraries.link_state).
const (
	StateWithdrawn = "withdrawn"
	StateFailed    = "failed"
	stateRemoved   = "removed"
)

const (
	syncEvery = 15 * time.Minute
	// lookEvery is how soon a library added on another node of the cluster,
	// or a link ended there, is noticed, and so are changed titles in the
	// libraries shared with others (announce).
	lookEvery = 20 * time.Second
	// maxPass is how long one server's libraries are copied at a stretch. The
	// next pass goes on where this one stopped.
	maxPass = 10 * time.Minute
)

// Hooks tell the rest of the server. All are optional.
type Hooks struct {
	Changed func()                  // a library was added, or its state changed
	Copied  func(library uuid.UUID) // some of its titles changed
	// Ended: on an outpost, somebody left, was signed out or may see less. What they
	// are watching has to end.
	Ended func(ctx context.Context, people []uuid.UUID)
	// Reached: a linked server has just answered.
	Reached func(link uuid.UUID)
}

// Syncer keeps the copies of what linked servers share up to date. One node of
// a cluster runs it: the one that has the links.
//
// Each server is a pass of its own, so a slow or hostile one doesn't hold up
// the others, or the removal of what an ended link left behind.
type Syncer struct {
	pool      *pgxpool.Pool
	q         *gen.Queries
	links     Links
	conn      Conn
	libraries Libraries
	art       *ArtCache
	hooks     Hooks
	log       *slog.Logger
	every     time.Duration

	wake   chan struct{} // something is due
	slots  chan struct{} // passes at the same time
	passes sync.WaitGroup

	mu    sync.Mutex
	due   map[uuid.UUID]bool // links to look at now; everyLink is all of them
	busy  map[uuid.UUID]bool // links with a pass; true: and it is to be repeated
	told  map[uuid.UUID]*told
	tags  map[uuid.UUID]string // the ETag of the list each library was last copied from
	marks map[uuid.UUID]string // what each linked server was last told about (announce)
	dirty map[uuid.UUID]bool   // libraries whose titles changed in this pass
	// swept: libraries without titles their server no longer has, as far as
	// this node knows.
	swept  map[uuid.UUID]bool
	copied map[uuid.UUID]*copied
	names  time.Time // when unused people and studios were last removed
	// people: on an outpost, the household as of the last pass. Titles are
	// labelled for them.
	people map[uuid.UUID][]uuid.UUID
	// keeper, on an outpost, keeps files.
	keeper *Keeper
}

// copied is how much was copied into a library since a time.
type copied struct {
	since time.Time
	bytes int64
}

// told is how often a linked server may cause a pass.
type told struct {
	rate    *rate.Limiter
	waiting bool
}

// everyLink stands for all links.
var everyLink = uuid.Nil

// NewSyncer builds the receiving side. pool must be the writable one.
func NewSyncer(pool *pgxpool.Pool, links Links, conn Conn, libraries Libraries, art *ArtCache, hooks Hooks, log *slog.Logger) *Syncer {
	return &Syncer{pool: pool, q: gen.New(pool), links: links, conn: conn, libraries: libraries, art: art, hooks: hooks,
		log: log, every: syncEvery, wake: make(chan struct{}, 1), slots: make(chan struct{}, 4), due: map[uuid.UUID]bool{},
		busy: map[uuid.UUID]bool{}, told: map[uuid.UUID]*told{}, tags: map[uuid.UUID]string{}, dirty: map[uuid.UUID]bool{}, people: map[uuid.UUID][]uuid.UUID{},
		swept: map[uuid.UUID]bool{}, copied: map[uuid.UUID]*copied{}}
}

// look has one link looked at now.
func (s *Syncer) look(link uuid.UUID) {
	s.mu.Lock()
	s.due[link] = true
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Told is for a server that connected or says its shares changed. It is looked
// at right away; if that happens a lot, once a minute.
func (s *Syncer) Told(link uuid.UUID) {
	s.mu.Lock()
	t := s.told[link]
	if t == nil {
		t = &told{rate: rate.NewLimiter(rate.Every(time.Minute), 10)}
		s.told[link] = t
	}
	if t.waiting {
		s.mu.Unlock()
		return
	}
	wait := t.rate.Reserve().Delay()
	t.waiting = wait > 0
	s.mu.Unlock()
	if wait <= 0 {
		s.look(link)
		return
	}
	time.AfterFunc(wait, func() {
		s.mu.Lock()
		t.waiting = false
		s.mu.Unlock()
		s.look(link)
	})
}

// Run copies every quarter of an hour, and whenever something is due.
func (s *Syncer) Run(ctx context.Context) {
	defer s.passes.Wait()
	t := time.NewTicker(s.every)
	defer t.Stop()
	look := time.NewTicker(lookEvery)
	defer look.Stop()
	s.look(everyLink)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.look(everyLink)
		case <-look.C:
			// Beside this loop: it waits for answers, for less than lookEvery.
			s.passes.Go(func() { s.announce(ctx) })
			libs, err := s.q.ListLinkedLibraries(ctx)
			if err == nil && slices.ContainsFunc(libs, func(l gen.ListLinkedLibrariesRow) bool {
				return !l.Linked || !l.LinkSyncedAt.Valid && l.LinkState == "" && !s.tried(l.ID)
			}) {
				s.look(everyLink)
			}
		case <-s.wake:
			s.mu.Lock()
			due := s.due
			s.due = map[uuid.UUID]bool{}
			s.mu.Unlock()
			s.start(ctx, due)
		}
	}
}

// tried reports whether the library's catalog was asked for since this node
// started: one whose server is off shouldn't be asked for again and again.
func (s *Syncer) tried(library uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tags[library]
	return ok
}

// start removes what ended links left behind, and begins a pass for each of
// these links.
func (s *Syncer) start(ctx context.Context, due map[uuid.UUID]bool) {
	libs, err := s.q.ListLinkedLibraries(ctx)
	if err != nil {
		s.warn(ctx, "list linked libraries", err)
		return
	}
	byLink := map[uuid.UUID][]gen.ListLinkedLibrariesRow{}
	for _, l := range libs {
		if !l.Linked {
			// Unlinked: the library goes, as when an admin deletes one.
			if err := s.libraries.Delete(ctx, l.ID); err != nil {
				s.warn(ctx, "remove an unlinked library", err)
			}
			continue
		}
		byLink[l.LinkID] = append(byLink[l.LinkID], l)
	}
	peers, err := s.links.Peers(ctx)
	if err != nil {
		s.warn(ctx, "list linked servers", err)
		return
	}
	if !slices.ContainsFunc(peers, func(p link.Peer) bool { return p.Kind == link.KindMain && p.Status != link.StatusEnded }) {
		// Not an outpost, or not any more: then nobody lives here either.
		if gone, err := s.q.DeleteOutpostPeopleExcept(ctx, []uuid.UUID{}); err != nil {
			s.warn(ctx, "remove the household", err)
		} else if len(gone) > 0 {
			s.log.InfoContext(ctx, "outpost: disconnected, the household is removed", "people", len(gone))
			if s.hooks.Ended != nil {
				s.hooks.Ended(ctx, gone)
			}
		}
		if s.keeper != nil {
			s.keeper.unlinked(ctx)
		}
	}
	for _, p := range peers {
		if p.Status == link.StatusActive && (due[everyLink] || due[p.ID]) {
			for _, l := range byLink[p.ID] {
				if !s.tried(l.ID) {
					s.setTag(l.ID, "")
				}
			}
			s.pass(p.ID, func() {
				s.slots <- struct{}{}
				defer func() { <-s.slots }()
				limited, cancel := context.WithTimeout(ctx, maxPass)
				defer cancel()
				s.peer(limited, p, byLink[p.ID])
				s.settle(ctx, byLink[p.ID])
			})
		}
	}
	if s.art != nil {
		s.art.sweep(ctx, libs)
	}
	s.pass(everyLink, func() { s.tidy(ctx) })
}

// pass runs f unless there is a pass for the same link already, which is then
// repeated: it may have read what has just changed.
func (s *Syncer) pass(link uuid.UUID, f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.busy[link]; ok {
		s.busy[link] = link != everyLink
		return
	}
	s.busy[link] = false
	s.passes.Go(func() {
		defer func() {
			s.mu.Lock()
			again := s.busy[link]
			delete(s.busy, link)
			s.mu.Unlock()
			if again {
				s.look(link)
			}
		}()
		f()
	})
}

// settle hides what this server has itself, and tells the rest of the server
// what changed.
func (s *Syncer) settle(ctx context.Context, libs []gen.ListLinkedLibrariesRow) {
	for _, l := range libs {
		// Also when nothing was copied: this server's own titles and its
		// viewers' permissions change too.
		limited, cancel := context.WithTimeout(ctx, time.Minute)
		n, err := s.hideDuplicates(limited, l.ID)
		cancel()
		if err != nil {
			s.warn(ctx, "look for duplicates", err, "library", l.Name)
		}
		if (n > 0 || s.tookChanges(l.ID)) && s.hooks.Copied != nil {
			s.hooks.Copied(l.ID)
		}
	}
}

// removeNames removes the people and studios no title has any more: titles
// that a linked server took back can leave very many.
func (s *Syncer) removeNames(ctx context.Context) error {
	if _, err := s.q.DeleteUnusedPeople(ctx); err != nil {
		return err
	}
	_, err := s.q.DeleteUnusedStudios(ctx)
	return err
}

// tidy finishes the removal of linked libraries: it takes up one that a
// restart cut short, and removes the names that came with them.
func (s *Syncer) tidy(ctx context.Context) {
	if time.Since(s.names) > time.Hour {
		s.names = time.Now()
		if err := s.removeNames(ctx); err != nil {
			s.warn(ctx, "remove unused names", err)
		}
	}
	libs, err := s.q.ListRemovedLinkedLibraries(ctx)
	if err != nil {
		s.warn(ctx, "list removed libraries", err)
		return
	}
	for _, l := range libs {
		switch {
		case l.Titles && l.Idle:
			err = s.libraries.Purge(ctx, l.ID)
		case !l.Titles && l.Settled:
			if err = s.removeNames(ctx); err == nil {
				err = s.q.SetLinkedLibraryState(ctx, gen.SetLinkedLibraryStateParams{State: stateRemoved, ID: l.ID})
			}
		}
		if err != nil {
			s.warn(ctx, "clean up after a removed library", err)
			return
		}
	}
}

func (s *Syncer) warn(ctx context.Context, what string, err error, args ...any) {
	if ctx.Err() == nil {
		s.log.WarnContext(ctx, "linked libraries: "+what, append(args, "err", err)...)
	}
}

func (s *Syncer) peer(ctx context.Context, p link.Peer, libs []gen.ListLinkedLibrariesRow) {
	offers, err := s.offers(ctx, p)
	if errors.Is(err, link.ErrNotConnected) {
		return // the links page says so
	}
	if err != nil {
		s.warn(ctx, "ask what is shared", err, "server", p.DisplayName())
		return
	}
	if s.hooks.Reached != nil {
		s.hooks.Reached(p.ID)
	}
	stored, err := json.Marshal(offers)
	if err == nil {
		err = s.q.SetLinkOffers(ctx, gen.SetLinkOffersParams{Offers: stored, ID: p.ID})
	}
	if err != nil {
		s.warn(ctx, "keep what is shared", err, "server", p.DisplayName())
	}
	if p.Kind == link.KindMain {
		err := s.main(ctx, p, offers)
		if err == nil && s.keeper != nil {
			err = s.keeper.follow(ctx, p)
		}
		if s.keeper != nil {
			s.keeper.took(err)
		}
		if err != nil && !errors.Is(err, link.ErrNotConnected) && ctx.Err() == nil {
			s.warn(ctx, "follow the main server", err)
		}
		return
	}
	s.copyLibraries(ctx, p, libs, offers)
}

// copyLibraries copies what is offered of a server's libraries that are used here.
func (s *Syncer) copyLibraries(ctx context.Context, p link.Peer, libs []gen.ListLinkedLibrariesRow, offers []Offer) {
	var err error
	for _, l := range libs {
		if ctx.Err() != nil {
			return
		}
		state := ""
		if !slices.ContainsFunc(offers, func(o Offer) bool { return o.ID == l.LinkLibraryID }) {
			state, err = StateWithdrawn, s.withdraw(ctx, l.ID)
		} else {
			err = s.library(ctx, p, l)
		}
		if err != nil {
			if errors.Is(err, link.ErrNotConnected) {
				return
			}
			if ctx.Err() != nil {
				s.log.InfoContext(ctx, "linked libraries: stopped copying for now", "server", p.DisplayName(), "library", l.Name)
				return
			}
			s.warn(ctx, "copy a library", err, "server", p.DisplayName(), "library", l.Name)
			state = StateFailed
		}
		if state != "" && state == l.LinkState {
			continue
		}
		if err := s.q.SetLinkedLibraryState(ctx, gen.SetLinkedLibraryStateParams{State: state, ID: l.ID}); err != nil {
			s.warn(ctx, "keep a library's state", err, "library", l.Name)
		} else if state != l.LinkState {
			s.librariesChanged()
		}
	}
}

// offers asks what the other server shares.
func (s *Syncer) offers(ctx context.Context, p link.Peer) ([]Offer, error) {
	var in []Offer
	limit := int64(256 << 10)
	if p.Kind == link.KindMain {
		limit = 8 << 20 // with who may open each
	}
	if _, err := s.ask(ctx, p.ID, http.MethodGet, pathLibraries, nil, &in, limit); err != nil {
		return nil, err
	}
	out := []Offer{}
	seen := map[uuid.UUID]bool{}
	for _, o := range first(in, maxLibraries) {
		if o.ID == uuid.Nil || seen[o.ID] || !Shareable(o.Type) {
			continue
		}
		seen[o.ID] = true
		if o.Name = link.CleanName(o.Name); o.Name == "" {
			o.Name = o.Type
		}
		o.Items = min(max(o.Items, 0), maxEntries)
		out = append(out, o)
	}
	return out, nil
}

// withdraw empties a library that is no longer shared. The library itself stays
// until an admin removes it, and so do titles that somebody has watched, rated
// or listed, out of sight: all of that is still there if it is shared again.
func (s *Syncer) withdraw(ctx context.Context, library uuid.UUID) error {
	have, err := s.q.ListLinkItems(ctx, library)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, len(have))
	for i, h := range have {
		ids[i] = h.ItemID
	}
	s.setTag(library, "")
	return s.remove(ctx, library, ids)
}

func (s *Syncer) remove(ctx context.Context, library uuid.UUID, ids []uuid.UUID) error {
	for part := range slices.Chunk(ids, 1000) {
		if err := s.q.RemoveLinkedItems(ctx, gen.RemoveLinkedItemsParams{LibraryID: library, Ids: part}); err != nil {
			return fmt.Errorf("remove titles: %w", err)
		}
	}
	if s.art != nil {
		s.art.drop(library, ids)
	}
	s.mu.Lock()
	if len(ids) > 0 {
		delete(s.swept, library)
	}
	swept := s.swept[library]
	s.mu.Unlock()
	if swept {
		return nil
	}
	if err := s.removeLeftovers(ctx, library); err != nil {
		return fmt.Errorf("remove titles: %w", err)
	}
	s.mu.Lock()
	s.swept[library] = true
	s.mu.Unlock()
	return nil
}

// removeLeftovers deletes hidden titles that nobody here has anything on, from
// episodes up to shows.
func (s *Syncer) removeLeftovers(ctx context.Context, library uuid.UUID) error {
	for range 3 {
		ids, err := s.q.ListLinkedLeftovers(ctx, library)
		if err != nil {
			return err
		}
		n := int64(0)
		for part := range slices.Chunk(ids, 1000) {
			one, err := s.q.DeleteLinkedLeftovers(ctx, gen.DeleteLinkedLeftoversParams{Ids: part, LibraryID: library})
			if err != nil {
				return err
			}
			n += one
		}
		if n == 0 {
			return nil
		}
	}
	return nil
}

// spend counts what is copied into a library, and reports whether that is
// still within a day's limit.
func (s *Syncer) spend(library uuid.UUID, bytes int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.copied[library]
	if c == nil || time.Since(c.since) > 24*time.Hour {
		c = &copied{since: time.Now()}
		s.copied[library] = c
	}
	c.bytes += bytes
	return c.bytes <= maxDaily
}

func (s *Syncer) tag(library uuid.UUID) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tags[library]
}

func (s *Syncer) librariesChanged() {
	if s.hooks.Changed != nil {
		s.hooks.Changed()
	}
}

// tookChanges reports, once, that a library's titles changed.
func (s *Syncer) tookChanges(library uuid.UUID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.dirty[library]
	delete(s.dirty, library)
	return was
}

func (s *Syncer) setTag(library uuid.UUID, tag string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tags[library] = tag
}

// library brings one library up to date.
func (s *Syncer) library(ctx context.Context, p link.Peer, l gen.ListLinkedLibrariesRow) error {
	list, tag, err := s.list(ctx, p, l)
	if err != nil {
		return err
	}
	if list == nil {
		return nil // unchanged
	}
	have, err := s.q.ListLinkItems(ctx, l.ID)
	if err != nil {
		return err
	}
	known := make(map[uuid.UUID]gen.ListLinkItemsRow, len(have))
	for _, h := range have {
		known[h.ItemID] = h
	}
	size := int64(0) // of what stays as it is
	var need []entry
	seen := make(map[uuid.UUID]bool, len(list))
	for _, e := range list {
		id := itemID(p.Fingerprint, itemTypes[e.kind], e.id)
		if seen[id] {
			continue
		}
		seen[id] = true
		if h := known[id]; h.Hash == nil || *h.Hash != e.hash {
			need = append(need, e)
		} else {
			size += int64(h.Bytes)
		}
	}
	var gone []uuid.UUID
	for _, h := range have {
		if !seen[h.ItemID] {
			gone = append(gone, h.ItemID)
		}
	}
	// Removals first: they make room for what took their place.
	if err := s.remove(ctx, l.ID, gone); err != nil {
		return err
	}
	// Shows before seasons before episodes.
	slices.SortStableFunc(need, func(a, b entry) int { return cmp.Compare(a.kind, b.kind) })
	missed, changed, pages := 0, 0, 0
	for page := range slices.Chunk(need, pageItems) {
		if size > maxLibrary {
			return errTooMuch
		}
		n, later, bytes, err := s.page(ctx, p, l, page)
		if err != nil {
			return err
		}
		missed += len(page) - n
		changed += later
		size += bytes
		// On a new server the tables were empty when PostgreSQL chose how to
		// run these statements. Without a look at how they've grown it keeps
		// reading them from end to end.
		if pages++; pages == 5 || pages == 50 {
			if _, err := s.pool.Exec(ctx, `ANALYZE media_items, media_files, link_items`); err != nil {
				s.warn(ctx, "refresh table statistics", err)
			}
		}
	}
	if len(need)+len(gone) > 0 {
		s.mu.Lock()
		s.dirty[l.ID] = true
		s.mu.Unlock()
		s.log.InfoContext(ctx, "linked libraries: copied", "server", p.DisplayName(), "library", l.Name,
			"titles", len(seen), "new_or_changed", len(need)-missed, "removed", len(gone), "skipped", missed)
	}
	// Remembered only when what is here is what the list says, so the next pass looks
	// again: nothing was missed, and nothing has changed since the list was made. (It
	// may be back to how it was by then, and the list the same as this one.)
	if missed+changed > 0 {
		tag = ""
	}
	s.setTag(l.ID, tag)
	return nil
}

// list fetches a library's ids and hashes; nil when it hasn't changed.
func (s *Syncer) list(ctx context.Context, p link.Peer, l gen.ListLinkedLibrariesRow) ([]entry, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	h := http.Header{}
	if tag := s.tag(l.ID); tag != "" {
		h.Set("If-None-Match", tag)
	}
	res, err := s.conn.Do(ctx, p.ID, http.MethodGet, pathLibraries+"/"+l.LinkLibraryID.String()+"/list", h, nil)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusNotModified:
		return nil, "", nil
	case http.StatusOK:
	default:
		return nil, "", statusError(res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxEntries*entrySize+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > maxEntries*entrySize {
		return nil, "", errBadData
	}
	out, err := parseEntries(b)
	return out, res.Header.Get("ETag"), err
}

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("the other server answered %d", int(e)) }

// ask makes a JSON request. It returns how much came back, unpacked, also when
// that couldn't be used.
func (s *Syncer) ask(ctx context.Context, id uuid.UUID, method, path string, in, out any, limit int64) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var body io.Reader
	h := http.Header{"Accept-Encoding": {"gzip"}}
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(b)
		h.Set("Content-Type", "application/json")
	}
	res, err := s.conn.Do(ctx, id, method, path, h, body)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 0, statusError(res.StatusCode)
	}
	var r io.Reader = res.Body
	if strings.EqualFold(res.Header.Get("Content-Encoding"), "gzip") {
		z, err := gzip.NewReader(r)
		if err != nil {
			return 0, errBadData
		}
		defer z.Close()
		r = z
	}
	// The limits are on what it unpacks to.
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	switch {
	case ctx.Err() != nil:
		return int64(len(b)), ctx.Err()
	case err != nil:
		return int64(len(b)), fmt.Errorf("%w: %w", errBadData, err)
	case int64(len(b)) > limit || values(b) > maxValues:
		return int64(len(b)), errTooBig
	}
	if err := json.Unmarshal(b, out); err != nil {
		return int64(len(b)), fmt.Errorf("%w: %w", errBadData, err)
	}
	return int64(len(b)), nil
}

// post sends something that needs no answer.
func (s *Syncer) post(ctx context.Context, id uuid.UUID, path string, body []byte) error {
	res, err := s.conn.Do(ctx, id, http.MethodPost, path, http.Header{"Content-Type": {"application/json"}}, bytes.NewReader(body))
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	if res.StatusCode >= 300 {
		return statusError(res.StatusCode)
	}
	return nil
}

// details fetches titles, in smaller parts when a reply is too big. One that is
// too big by itself is left out. Everything that arrives counts towards the day's
// limit of the library, used or not.
func (s *Syncer) details(ctx context.Context, p link.Peer, library uuid.UUID, ids []uuid.UUID) ([]json.RawMessage, error) {
	if !s.spend(library, 0) {
		return nil, errTooOften
	}
	var res itemsReceived
	n, err := s.ask(ctx, p.ID, http.MethodPost, pathItems, itemsRequest{IDs: ids}, &res, maxPage)
	s.spend(library, n)
	if !errors.Is(err, errTooBig) {
		return first(res.Items, len(ids)), err
	}
	if len(ids) == 1 {
		return nil, nil
	}
	half := len(ids) / 2
	a, err := s.details(ctx, p, library, ids[:half])
	if err != nil {
		return nil, err
	}
	b, err := s.details(ctx, p, library, ids[half:])
	return append(a, b...), err
}

// ready is an item checked and translated to this server's ids.
type ready struct {
	item
	id     uuid.UUID
	parent *uuid.UUID
	hash   int64
	bytes  int32
	kind   byte
}

// page fetches and stores some titles. It returns how many, how many of all are other
// ones by now than in the list, and their size.
func (s *Syncer) page(ctx context.Context, p link.Peer, l gen.ListLinkedLibrariesRow, want []entry) (stored, changed int, size int64, err error) {
	ids := make([]uuid.UUID, len(want))
	asked := make(map[uuid.UUID]entry, len(want))
	for i, e := range want {
		ids[i], asked[e.id] = e.id, e
	}
	got, err := s.details(ctx, p, l.ID, ids)
	if err != nil {
		return 0, 0, 0, err
	}
	now := time.Now().UTC()
	var in []ready
	for _, raw := range got {
		var it item
		if json.Unmarshal(raw, &it) != nil {
			continue
		}
		e, ok := asked[it.ID]
		if !ok || !it.clean(e.kind, l.Type, now) {
			continue
		}
		delete(asked, it.ID)
		if it.Hash != e.hash {
			changed++
		}
		size += int64(len(raw))
		r := ready{item: it, id: itemID(p.Fingerprint, it.Type, it.ID), hash: it.Hash, kind: e.kind, bytes: int32(len(raw))} //nolint:gosec // G115: at most maxPage
		if it.Parent != nil {
			parent := itemID(p.Fingerprint, it.ParentType, *it.Parent)
			r.parent = &parent
		}
		in = append(in, r)
	}
	if len(in) == 0 {
		return 0, changed, 0, nil
	}
	// A title is stored only when what it belongs to is there.
	slices.SortStableFunc(in, func(a, b ready) int { return cmp.Compare(a.kind, b.kind) })
	stored, err = s.store(ctx, p, l.ID, in)
	if err == nil {
		return stored, changed, size, nil
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return 0, 0, 0, err
	}
	// One title the database refuses shouldn't keep out the other 99.
	stored = 0
	for i := range in {
		one, err := s.store(ctx, p, l.ID, in[i:i+1])
		if err != nil {
			if ctx.Err() != nil {
				return stored, changed, size, ctx.Err()
			}
			s.log.DebugContext(ctx, "linked libraries: title skipped", "server", p.DisplayName(), "title", in[i].Title, "err", err)
			continue
		}
		stored += one
	}
	return stored, changed, size, nil
}

// store writes titles in one transaction, and returns how many it took: not
// one whose parent isn't here.
func (s *Syncer) store(ctx context.Context, p link.Peer, library uuid.UUID, items []ready) (int, error) {
	stored := 0
	people := s.household(p.ID)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		took := map[int]bool{} // which statements in the batch say so
		batch := &pgx.Batch{}
		q := gen.New(db.BatchQueue{Batch: batch}) // only queues; errors come from the batch
		ids := make([]uuid.UUID, len(items))
		keep := []uuid.UUID{}
		for i, it := range items {
			ids[i] = it.id
			for _, f := range it.Files {
				keep = append(keep, fileID(p.Fingerprint, f.ID))
			}
		}
		_ = q.HideLinkedItems(ctx, gen.HideLinkedItemsParams{LibraryID: library, Ids: ids})
		for _, it := range items {
			_ = q.DisplaceLinkedItem(ctx, gen.DisplaceLinkedItemParams{LibraryID: library, ID: it.id, Type: it.Type, ParentID: pgUUID(it.parent),
				Title: it.Title, Year: opt(it.Year), Index: it.Index, DiscNumber: opt(it.Disc)})
		}
		for _, it := range items {
			took[batch.Len()] = true
			_ = q.UpsertLinkedItem(ctx, itemParams(library, it))
			row := gen.UpsertLinkItemParams{ItemID: it.id, LibraryID: library, RemoteID: it.ID, ParentID: pgUUID(it.parent), Hash: it.hash, Bytes: it.bytes}
			if e := it.External; e != nil {
				row.ImdbRating, row.ImdbVotes, row.RottenTomatoes, row.Metacritic = e.IMDBRating, e.IMDBVotes, e.RottenTomatoes, e.Metacritic
			}
			_ = q.UpsertLinkItem(ctx, row)
			if people != nil {
				_ = q.SetOutpostLabels(ctx, gen.SetOutpostLabelsParams{ID: it.id, Labels: labelsFor(people, it.Viewers)})
			}
		}
		_ = q.ClearLinkedDetails(ctx, ids)
		_ = q.DeleteLinkedFilesExcept(ctx, gen.DeleteLinkedFilesExceptParams{LibraryID: library, ItemIds: ids, Keep: keep})
		for _, it := range items {
			for _, f := range it.Files {
				_ = q.UpsertLinkedFile(ctx, fileParams(p, library, it.id, f))
			}
			for _, m := range it.Markers {
				_ = q.InsertLinkedMarker(ctx, gen.InsertLinkedMarkerParams{Kind: m.Kind, StartMs: m.StartMS, EndMs: m.EndMS, Source: m.Source, MediaItemID: it.id})
			}
			for _, c := range it.Credits {
				_ = q.InsertLinkedPerson(ctx, gen.InsertLinkedPersonParams{TmdbID: c.TMDB, Name: c.Name, ProfilePath: opt(c.Photo)})
				_ = q.InsertLinkedCredit(ctx, gen.InsertLinkedCreditParams{Role: c.Role, Job: c.Job, Character: opt(c.Character), Ord: c.Order,
					MediaItemID: it.id, TmdbID: c.TMDB})
			}
			for i, st := range it.Studios {
				_ = q.InsertLinkedStudio(ctx, gen.InsertLinkedStudioParams{Name: st.Name, Kind: st.Kind})
				_ = q.InsertLinkedItemStudio(ctx, gen.InsertLinkedItemStudioParams{Position: int32(i), MediaItemID: it.id, Kind: st.Kind, Name: st.Name}) //nolint:gosec // G115: at most 20
			}
			for i, a := range it.Artists {
				_ = q.InsertLinkedTrackArtist(ctx, gen.InsertLinkedTrackArtistParams{Role: a.Role, Position: int16(i), //nolint:gosec // G115: at most 20
					ArtistID: itemID(p.Fingerprint, "artist", a.Artist), TrackID: it.id})
			}
		}
		res := tx.SendBatch(ctx, batch)
		for i := range batch.Len() {
			done, err := res.Exec()
			if err != nil {
				_ = res.Close()
				return err
			}
			if took[i] {
				stored += int(done.RowsAffected())
			}
		}
		return res.Close()
	})
	return stored, err
}

func itemParams(library uuid.UUID, it ready) gen.UpsertLinkedItemParams {
	out := gen.UpsertLinkedItemParams{
		ID: it.id, LibraryID: library, ParentID: pgUUID(it.parent), Type: it.Type, Title: it.Title, SortTitle: it.SortTitle,
		OriginalTitle: opt(it.OriginalTitle), Year: opt(it.Year), Summary: opt(it.Summary), Tagline: opt(it.Tagline),
		Rating: numeric(it.Rating), AudienceRating: numeric(it.Audience), ContentRating: opt(it.ContentRating), DurationMs: opt(it.DurationMS),
		Genres: it.Genres, Tags: it.Tags, TmdbID: opt(it.TMDB), TvdbID: opt(it.TVDB), ImdbID: opt(it.IMDB),
		MusicbrainzID: pgUUID(it.MBID), MusicbrainzReleaseID: pgUUID(it.MBRelease), MusicbrainzReleaseGroupID: pgUUID(it.MBGroup),
		MusicbrainzArtistID: pgUUID(it.MBArtist), MusicbrainzAlbumArtistID: pgUUID(it.MBAlbumArt),
		DiscTotal: opt(it.DiscTotal), TrackTotal: opt(it.TrackTotal), OriginalYear: opt(it.FirstYear), Compilation: it.Compilation,
		ReleaseType: opt(it.ReleaseType), LyricsPlain: opt(it.Lyrics), LyricsSynced: opt(it.SyncedLyric), AnilistID: opt(it.AniList),
		MalID: opt(it.MAL), Kind: opt(it.Kind), FranchiseID: opt(it.Franchise), Index: it.Index, IndexEnd: opt(it.IndexEnd),
		DiscNumber: opt(it.Disc), CreatedAt: pgTime(it.Added), UpdatedAt: pgTime(it.Updated),
	}
	if t, err := time.Parse(time.DateOnly, it.Released); err == nil {
		out.OriginallyAvailableAt = pgtype.Date{Time: t, Valid: true}
	}
	for kind, dst := range map[string]**string{"poster": &out.PosterPath, "fanart": &out.FanartPath, "thumb": &out.ThumbPath,
		"logo": &out.LogoPath, "banner": &out.BannerPath, "disc": &out.DiscArtPath} {
		if tag := it.Art[kind]; tag != "" {
			p := artRel(library, it.id, kind, tag)
			*dst = &p
		}
	}
	return out
}

func fileParams(p link.Peer, library, item uuid.UUID, f file) gen.UpsertLinkedFileParams {
	return gen.UpsertLinkedFileParams{
		ID: fileID(p.Fingerprint, f.ID), RemoteID: f.ID, LibraryID: library, MediaItemID: item, FileSize: f.Size,
		Container: opt(f.Container), VideoCodec: opt(f.VideoCodec), AudioCodec: opt(f.AudioCodec), ResolutionW: opt(f.Width),
		ResolutionH: opt(f.Height), Bitrate: opt(f.Bitrate), HdrType: opt(f.HDR), FrameRate: numeric(f.FrameRate),
		AudioStreams: jsonOrNull(f.Audio), SubtitleStreams: jsonOrNull(f.Subtitles), Chapters: jsonOrNull(f.Chapters),
		DurationMs: opt(f.DurationMS), BitDepth: opt(f.BitDepth), SampleRate: opt(f.SampleRate), ChannelLayout: opt(f.ChannelLayout),
		Lossless: f.Lossless, ReplaygainTrackGain: numeric(f.TrackGain), ReplaygainTrackPeak: numeric(f.TrackPeak),
		ReplaygainAlbumGain: numeric(f.AlbumGain), ReplaygainAlbumPeak: numeric(f.AlbumPeak), ReplaygainSource: opt(f.GainSource),
		VideoBitDepth: opt(f.VideoBitDepth), DvProfile: f.DVProfile, Edition: opt(f.Edition), PartIndex: f.Part,
		VideoProfile: opt(f.VideoProfile), VideoLevel: opt(f.VideoLevel), CreatedAt: pgTime(f.Added),
	}
}

// Offers lists what a linked server last said it shares.
func (s *Syncer) Offers(ctx context.Context, linkID uuid.UUID) ([]Offer, error) {
	b, err := s.q.GetLinkOffers(ctx, linkID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, link.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var out []Offer
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Add makes a library here out of one a linked server shares. Only admins see
// it until they give someone access.
func (s *Syncer) Add(ctx context.Context, linkID, remote uuid.UUID, name string) (uuid.UUID, error) {
	offers, err := s.Offers(ctx, linkID)
	if err != nil {
		return uuid.Nil, err
	}
	i := slices.IndexFunc(offers, func(o Offer) bool { return o.ID == remote })
	if i < 0 {
		return uuid.Nil, ErrNotOffered
	}
	if name == "" {
		name = offers[i].Name
	}
	id, err := s.q.AddLinkedLibrary(ctx, gen.AddLinkedLibraryParams{Name: name, Type: offers[i].Type, LinkLibraryID: remote, LinkID: linkID})
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, link.ErrNotFound
	case errors.As(err, &pg) && pg.Code == "23505":
		return uuid.Nil, ErrAlreadyAdded
	case err != nil:
		return uuid.Nil, err
	}
	s.librariesChanged()
	s.look(linkID)
	return id, nil
}

// announce tells the linked servers when a title in a library that is shared with
// them was added, removed or changed since the last call. It asks the database, so
// it doesn't matter what changed the title, or on which node of a cluster.
//
// A server that is new here is told as well, the first time. It compares everything by
// itself when the link comes up, but something may have changed between that and this
// look. (A message that is lost with the connection isn't missed: it compares again.)
func (s *Syncer) announce(ctx context.Context) {
	rows, err := s.q.ListSharedContentMarks(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "linked servers: look for changed titles", "err", err)
		}
		return
	}
	marks := make(map[uuid.UUID]string, len(rows))
	var changed []uuid.UUID
	s.mu.Lock()
	for _, r := range rows {
		marks[r.LinkID] = r.Mark
		if s.marks[r.LinkID] != r.Mark { // "": nothing is shared with it, or it is new
			changed = append(changed, r.LinkID)
		}
	}
	s.marks = marks
	s.mu.Unlock()
	var told sync.WaitGroup
	for _, id := range changed {
		told.Go(func() { s.Notify(ctx, id) })
	}
	told.Wait()
}

// Notify tells a linked server that what is shared with it has changed, so it
// looks now and not within a quarter of an hour. Best effort.
func (s *Syncer) Notify(ctx context.Context, linkID uuid.UUID) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if res, err := s.conn.Do(ctx, linkID, http.MethodPost, pathChanged, nil, nil); err == nil {
		_ = res.Body.Close()
	}
}
