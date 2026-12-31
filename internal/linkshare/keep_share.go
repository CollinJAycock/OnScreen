package linkshare

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/scanner"
)

// Files is what the main server sends an outpost from.
type Files struct {
	Store mediastore.Store
	// Thumbs is the folder of a title's seek pictures.
	Thumbs func(item uuid.UUID) string
	// Text reads a text subtitle stream out of a file, as WebVTT.
	Text func(ctx context.Context, file uuid.UUID, stream int) ([]byte, error)
	// Kbps limits all outposts together, in kilobits a second. 0: no limit.
	Kbps func(ctx context.Context) int
	// Write saves pins and reports. It has to be the writable database.
	Write gen.DBTX
}

// WithFiles lets outposts copy files.
func (s *Share) WithFiles(f Files) *Share {
	s.files, s.pace, s.write = f, &pacer{kbps: f.Kbps}, gen.New(f.Write)
	return s
}

// List lengths. A person's list is what they want first, so it needn't be long.
const (
	wantWatching  = 50
	wantNext      = 50
	wantWatchlist = 200
	wantNew       = 20 // for each library
	aheadOf       = 3  // episodes, of each show
	visibleChunk  = 2000
)

type wantedOne struct {
	id  uuid.UUID
	why string
}

// wants is what somebody wants to have on an outpost, the most important first. It
// doesn't look whether they may see it.
func (s *Share) wants(ctx context.Context, person uuid.UUID, pins []gen.OutpostPin, news []uuid.UUID) ([]wantedOne, error) {
	var out []wantedOne
	seen := map[uuid.UUID]bool{}
	add := func(why string, ids ...uuid.UUID) {
		for _, id := range ids {
			if !seen[id] && len(out) < maxWanted {
				seen[id] = true
				out = append(out, wantedOne{id, why})
			}
		}
	}
	for _, pin := range pins {
		if len(out) >= maxWanted {
			break
		}
		ids := []uuid.UUID{uuid.UUID(pin.ItemID.Bytes)}
		if pin.CollectionID.Valid {
			var err error
			if ids, err = s.q.ListPlaylistTitles(ctx, gen.ListPlaylistTitlesParams{ID: uuid.UUID(pin.CollectionID.Bytes), UserID: person, Most: maxWanted}); err != nil {
				return nil, fmt.Errorf("read a pinned playlist: %w", err)
			}
		}
		under, err := s.q.ListPlayableUnder(ctx, gen.ListPlayableUnderParams{Ids: ids, Most: maxWanted})
		if err != nil {
			return nil, fmt.Errorf("read what is pinned: %w", err)
		}
		for _, u := range under {
			add(WhyPinned, u.ID)
		}
	}

	watching, err := s.q.ListContinueWatching(ctx, gen.ListContinueWatchingParams{UserID: person, Limit: wantWatching})
	if err != nil {
		return nil, fmt.Errorf("continue watching: %w", err)
	}
	var episodes []uuid.UUID
	for _, w := range watching {
		add(WhyWatching, w.ID)
		if w.Type == "episode" {
			episodes = append(episodes, w.ID)
		}
	}
	next, err := s.q.ListNextUp(ctx, gen.ListNextUpParams{UserID: person, ResultLimit: wantNext})
	if err != nil {
		return nil, fmt.Errorf("next up: %w", err)
	}
	starts := make([]uuid.UUID, len(next))
	for i, n := range next {
		starts[i] = n.ID
		add(WhyNext, n.ID)
	}
	ahead, err := s.ahead(ctx, person, episodes, aheadOf)
	if err != nil {
		return nil, err
	}
	after, err := s.ahead(ctx, person, starts, aheadOf-1)
	if err != nil {
		return nil, err
	}
	// The next one of every show before the one after that.
	for i := range aheadOf {
		for _, shows := range [][][]uuid.UUID{ahead, after} {
			for _, show := range shows {
				if i < len(show) {
					add(WhyNext, show[i])
				}
			}
		}
	}

	planned := "plan_to_watch"
	list, err := s.q.ListWatchlist(ctx, gen.ListWatchlistParams{UserID: person, Status: &planned, Lim: wantWatchlist})
	if err != nil {
		return nil, fmt.Errorf("watchlist: %w", err)
	}
	var films, shows []uuid.UUID
	for _, w := range list {
		if w.WatchState == "watched" {
			continue
		}
		if w.Type == "show" {
			shows = append(shows, w.ID)
		} else {
			films = append(films, w.ID)
		}
	}
	under, err := s.q.ListPlayableUnder(ctx, gen.ListPlayableUnderParams{Ids: films, Most: maxWanted})
	if err != nil {
		return nil, fmt.Errorf("watchlist: %w", err)
	}
	for _, u := range under {
		add(WhyWatchlist, u.ID)
	}
	begin, err := s.ahead(ctx, person, shows, aheadOf)
	if err != nil {
		return nil, err
	}
	for _, show := range begin {
		add(WhyWatchlist, show...)
	}

	if len(news) > 0 {
		ids, err := s.q.ListNewInLibraries(ctx, gen.ListNewInLibrariesParams{UserID: person, Libraries: news, Each: wantNew})
		if err != nil {
			return nil, fmt.Errorf("what is new: %w", err)
		}
		add(WhyNew, ids...)
	}
	return out, nil
}

// ahead returns the next episodes after each of these.
func (s *Share) ahead(ctx context.Context, person uuid.UUID, ids []uuid.UUID, each int32) ([][]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListEpisodesAhead(ctx, gen.ListEpisodesAheadParams{UserID: person, Ids: ids, Each: each})
	if err != nil {
		return nil, fmt.Errorf("next episodes: %w", err)
	}
	out := make([][]uuid.UUID, len(ids))
	for _, r := range rows {
		out[r.Place-1] = append(out[r.Place-1], r.ID)
	}
	return out, nil
}

// visibleAll is visible for any number of ids.
func (s *Share) visibleAll(ctx context.Context, p link.Peer, ids []uuid.UUID) (map[uuid.UUID]seen, error) {
	out := map[uuid.UUID]seen{}
	for part := range slices.Chunk(ids, visibleChunk) {
		some, err := s.visible(ctx, p, part)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, some)
	}
	return out, nil
}

// toKeep says which of these titles an outpost may keep, by the same rule as
// everything else that it sees.
func (s *Share) toKeep(ctx context.Context, p link.Peer, ids, people []uuid.UUID) (map[uuid.UUID]wantedTitle, map[uuid.UUID]seen, error) {
	sees, err := s.visibleAll(ctx, p, ids)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.q.ListToKeep(ctx, gen.ListToKeepParams{Salt: s.salt, People: people, Ids: slices.Collect(maps.Keys(sees)), LinkID: p.ID})
	if err != nil {
		return nil, nil, err
	}
	out := make(map[uuid.UUID]wantedTitle, len(rows))
	for _, r := range rows {
		out[r.ID] = wantedTitle{Type: r.Type, Tag: fmt.Sprintf("%016x", uint64(s.seal(r.ID, r.Hash))), Watched: r.Watched} //nolint:gosec // G115: the bits, not the number
	}
	return out, sees, nil
}

// wanted answers what each of the household wants to have on their outpost.
func (s *Share) wanted(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req wantedRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	done, ok := s.listing(w, r, p)
	if !ok {
		return
	}
	defer done()
	out, err := s.wantedBy(r.Context(), p, first(req.Have, 20*maxWanted))
	if err != nil {
		s.fail(w, r, p, "work out what an outpost should keep", err)
		return
	}
	reply(w, r, out)
}

func (s *Share) wantedBy(ctx context.Context, p link.Peer, have []uuid.UUID) (wantedReply, error) {
	out := wantedReply{People: []wantedList{}}
	terms, err := s.q.ListOutpostTerms(ctx, pgtype.UUID{Bytes: p.ID, Valid: true})
	if err != nil {
		return out, err
	}
	if len(terms) == 0 {
		return out, link.ErrNotFound
	}
	out.LockDays = int(terms[0].LockDays)
	home, err := s.q.ListHousehold(ctx, p.ID)
	if err != nil {
		return out, err
	}
	pins, err := s.q.ListOutpostPins(ctx, gen.ListOutpostPinsParams{LinkID: p.ID})
	if err != nil {
		return out, err
	}
	news, err := s.q.ListOutpostNews(ctx, gen.ListOutpostNewsParams{LinkID: p.ID})
	if err != nil {
		return out, err
	}
	ids := map[uuid.UUID]bool{}
	for _, id := range have {
		ids[id] = true
	}
	people := make([]uuid.UUID, len(home))
	lists := make([][]wantedOne, len(home))
	for i, h := range home {
		people[i] = h.ID
		var libs []uuid.UUID
		for _, n := range news {
			if n.UserID == h.ID {
				libs = append(libs, n.LibraryID)
			}
		}
		mine := slices.DeleteFunc(slices.Clone(pins), func(pin gen.OutpostPin) bool { return pin.UserID != h.ID })
		if lists[i], err = s.wants(ctx, h.ID, mine, libs); err != nil {
			return out, err
		}
		for _, t := range lists[i] {
			ids[t.id] = true
		}
	}
	titles, sees, err := s.toKeep(ctx, p, slices.Collect(maps.Keys(ids)), people)
	if err != nil {
		return out, err
	}
	out.Titles = titles
	missing := slices.DeleteFunc(slices.Clone(have), func(id uuid.UUID) bool { _, ok := titles[id]; return ok })
	if len(missing) > 0 {
		if out.Away, err = s.q.ListAwayTitles(ctx, gen.ListAwayTitlesParams{Ids: missing, LinkID: p.ID}); err != nil {
			return out, err
		}
	}
	for i, id := range people {
		l := wantedList{Person: id, Titles: []uuid.UUID{}, Why: []string{}}
		for _, t := range lists[i] {
			if _, ok := titles[t.id]; ok && slices.Contains(sees[t.id].viewers, id) {
				l.Titles, l.Why = append(l.Titles, t.id), append(l.Why, t.why)
			}
		}
		out.People = append(out.People, l)
	}
	return out, nil
}

// pinnable are the kinds of title that can be pinned.
var pinnable = []string{"movie", "show", "season", "episode", "album", "track"}

// pins says what somebody of the household has pinned, after changing it if asked to.
func (s *Share) pins(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req pinsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || count(req.Item != nil, req.Library != nil) > 1 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ok, err := s.inHousehold(r.Context(), p.ID, req.Person)
	if err != nil {
		s.fail(w, r, p, "read a household", err)
		return
	}
	if !ok {
		http.NotFound(w, r)
		return
	}
	out, err := s.pinned(r.Context(), p, req)
	if err != nil {
		s.fail(w, r, p, "change pins", err)
		return
	}
	reply(w, r, out)
}

func (s *Share) pinned(ctx context.Context, p link.Peer, req pinsRequest) (pinsReply, error) {
	out := pinsReply{Items: []pinnedItem{}, Libraries: []uuid.UUID{}}
	var err error
	switch {
	case req.Item != nil:
		out.Refused, err = s.Pin(ctx, p, req.Person, Pin{Item: *req.Item}, req.On)
	case req.Library != nil && req.On:
		var open []gen.ListSharedLibrariesRow
		if open, err = s.q.ListSharedLibraries(ctx, p.ID); err != nil {
			return out, err
		}
		if slices.ContainsFunc(open, func(l gen.ListSharedLibrariesRow) bool {
			return l.ID == *req.Library && slices.Contains(l.Viewers, req.Person)
		}) {
			err = s.write.AddOutpostNews(ctx, gen.AddOutpostNewsParams{LinkID: p.ID, UserID: req.Person, LibraryID: *req.Library})
		} else {
			out.Refused = refusedUnknown
		}
	case req.Library != nil:
		err = s.write.DropOutpostNews(ctx, gen.DropOutpostNewsParams{LinkID: p.ID, UserID: req.Person, LibraryID: *req.Library})
	}
	if err != nil {
		return out, err
	}
	one := pgtype.UUID{Bytes: req.Person, Valid: true}
	pins, err := s.write.ListOutpostPins(ctx, gen.ListOutpostPinsParams{LinkID: p.ID, UserID: one})
	if err != nil {
		return out, err
	}
	var ids []uuid.UUID
	for _, pin := range pins {
		if pin.ItemID.Valid {
			ids = append(ids, pin.ItemID.Bytes)
		}
	}
	kinds, err := s.q.GetItemsToShare(ctx, ids)
	if err != nil {
		return out, err
	}
	for _, id := range ids {
		if i := slices.IndexFunc(kinds, func(k gen.GetItemsToShareRow) bool { return k.ID == id }); i >= 0 {
			out.Items = append(out.Items, pinnedItem{id, kinds[i].Type})
		}
	}
	news, err := s.write.ListOutpostNews(ctx, gen.ListOutpostNewsParams{LinkID: p.ID, UserID: one})
	for _, n := range news {
		out.Libraries = append(out.Libraries, n.LibraryID)
	}
	return out, err
}

// Pin is what somebody wants to have on an outpost: a title or a playlist.
type Pin struct {
	Item     uuid.UUID
	Playlist uuid.UUID
}

// Pin pins something for somebody of the household, or takes that back. It returns why
// it was refused, "" when it wasn't.
func (s *Share) Pin(ctx context.Context, p link.Peer, person uuid.UUID, what Pin, on bool) (refused string, err error) {
	item := pgtype.UUID{Bytes: what.Item, Valid: what.Item != uuid.Nil}
	playlist := pgtype.UUID{Bytes: what.Playlist, Valid: what.Playlist != uuid.Nil}
	if !on {
		return "", s.write.UnpinOnOutpost(ctx, gen.UnpinOnOutpostParams{LinkID: p.ID, UserID: person, ItemID: item, CollectionID: playlist})
	}
	if item.Valid {
		sees, err := s.visible(ctx, p, []uuid.UUID{what.Item})
		if err != nil {
			return "", err
		}
		rows, err := s.q.GetItemsToShare(ctx, []uuid.UUID{what.Item})
		if err != nil {
			return "", err
		}
		if !slices.Contains(sees[what.Item].viewers, person) || len(rows) == 0 || !slices.Contains(pinnable, rows[0].Type) {
			return refusedUnknown, nil
		}
	}
	n, err := s.write.CountOutpostPins(ctx, gen.CountOutpostPinsParams{LinkID: p.ID, UserID: person})
	if err != nil {
		return "", err
	}
	if n >= maxPins {
		return refusedTooMany, nil
	}
	return "", s.write.PinOnOutpost(ctx, gen.PinOnOutpostParams{LinkID: p.ID, UserID: person, ItemID: item, CollectionID: playlist})
}

// report keeps what an outpost says about itself.
func (s *Share) report(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var in Report
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&in); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	in.Problem = line(in.Problem, 500)
	b, err := json.Marshal(in)
	if err == nil {
		err = s.write.SaveOutpostReport(r.Context(), gen.SaveOutpostReportParams{LinkID: p.ID, Report: b})
	}
	if err != nil {
		s.fail(w, r, p, "keep an outpost's report", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// mayKeep reads the id in the path, and answers 404 unless the outpost may keep that
// title. ofFile: the id is one of a file.
func (s *Share) mayKeep(w http.ResponseWriter, r *http.Request, p link.Peer, ofFile bool) (item uuid.UUID, file gen.GetFileToKeepRow, tag string, ok bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	item = id
	if ofFile {
		file, err = s.q.GetFileToKeep(r.Context(), id)
		if errors.Is(err, pgx.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		item = file.MediaItemID
	}
	var titles map[uuid.UUID]wantedTitle
	if err == nil {
		titles, _, err = s.toKeep(r.Context(), p, []uuid.UUID{item}, []uuid.UUID{})
	}
	if err != nil {
		s.fail(w, r, p, "look up a title to keep", err)
		return
	}
	t, ok := titles[item]
	if !ok {
		http.NotFound(w, r)
	}
	return item, file, t.Tag, ok
}

// titleFiles says what an outpost needs to keep a title.
func (s *Share) titleFiles(w http.ResponseWriter, r *http.Request, p link.Peer) {
	item, _, tag, ok := s.mayKeep(w, r, p, false)
	if !ok {
		return
	}
	out, err := s.filesOf(r.Context(), item)
	if err != nil {
		s.fail(w, r, p, "read the files of a title", err)
		return
	}
	out.Tag = tag
	reply(w, r, out)
}

func (s *Share) filesOf(ctx context.Context, item uuid.UUID) (keepReply, error) {
	out := keepReply{Files: []keepFile{}}
	files, err := s.q.GetFilesToKeep(ctx, item)
	if err != nil {
		return out, err
	}
	for _, f := range files {
		row := gen.GetFileToKeepRow(f)
		if mediastore.IsSymlink(s.files.Store, f.FilePath) && (!f.Probed || f.FileHash == nil) {
			s.log.WarnContext(ctx, "outposts: a link that the scan found no media in isn't sent", "path", f.FilePath)
			continue
		}
		info, err := mediastore.StatFile(ctx, s.files.Store, f.FilePath)
		if err != nil {
			s.log.WarnContext(ctx, "outposts: a file can't be read, so it isn't sent", "path", f.FilePath, "err", err)
			continue
		}
		hash, err := scanner.HashFileStore(ctx, s.files.Store, f.FilePath, info.Size, info.ModTime)
		if err != nil {
			return out, fmt.Errorf("read %s: %w", f.FilePath, err)
		}
		if mediastore.IsSymlink(s.files.Store, f.FilePath) && *hash != *row.FileHash {
			s.log.WarnContext(ctx, "outposts: a link that leads to another file than the scan saw isn't sent", "path", f.FilePath)
			continue
		}
		k := keepFile{ID: f.ID, Size: info.Size, Ext: extOf(f.FilePath), Tag: s.fileTag(f.ID, info), Hash: *hash}
		if k.Subtitles, k.Offsets, err = s.subtitlesOf(ctx, f.ID); err != nil {
			return out, err
		}
		out.Files = append(out.Files, k)
	}
	out.Seek, err = s.seekOf(ctx, item)
	return out, err
}

// subtitlesOf lists the subtitles beside a file, and the timing of those in it.
func (s *Share) subtitlesOf(ctx context.Context, file uuid.UUID) (subs []keepSubtitle, offsets []keepOffset, err error) {
	rows, err := s.q.ListExternalSubtitlesForFile(ctx, file)
	if err != nil {
		return nil, nil, err
	}
	for _, sub := range rows {
		if fi, err := os.Stat(sub.StoragePath); err != nil || fi.Size() > maxExtra {
			continue
		}
		subs = append(subs, keepSubtitle{ID: sub.ID, Language: sub.Language, Title: deref(sub.Title), Forced: sub.Forced, SDH: sub.Sdh,
			Source: sub.Source, SourceID: deref(sub.SourceID), OffsetMS: sub.OffsetMs})
	}
	moved, err := s.q.ListSubtitleStreamOffsets(ctx, []uuid.UUID{file})
	if err != nil {
		return nil, nil, err
	}
	for _, o := range moved {
		offsets = append(offsets, keepOffset{o.StreamIndex, o.OffsetMs})
	}
	return subs, offsets, nil
}

// seekOf describes the pictures shown while seeking in a title; nil without any.
func (s *Share) seekOf(ctx context.Context, item uuid.UUID) (*keepThumbs, error) {
	seek, err := s.q.GetTrickplayStatus(ctx, item)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err != nil || seek.Status != "done" || !seek.FileID.Valid || seek.SpriteCount <= 0 || s.files.Thumbs == nil {
		return nil, nil
	}
	return &keepThumbs{File: seek.FileID.Bytes, Sprites: seek.SpriteCount, Interval: seek.IntervalSec, Width: seek.ThumbWidth, Height: seek.ThumbHeight,
		Cols: seek.GridCols, Rows: seek.GridRows, Chapters: deref(seek.ChapterThumbCount), Tag: strconv.FormatInt(seek.GeneratedAt.Time.UnixMicro(), 36)}, nil
}

// fileTag is another one when a file is another one.
func (s *Share) fileTag(id uuid.UUID, info mediastore.FileInfo) string {
	h := hmac.New(sha256.New, []byte(s.salt))
	h.Write(id[:])
	fmt.Fprintf(h, "%d\x00%s", info.Size, info.ModTime.UTC().Format(time.RFC3339Nano))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// file sends a file, or the rest of one. With If-Match it has to be the same as
// before.
func (s *Share) file(w http.ResponseWriter, r *http.Request, p link.Peer) {
	_, f, _, ok := s.mayKeep(w, r, p, true)
	if !ok {
		return
	}
	info, err := mediastore.StatFile(r.Context(), s.files.Store, f.FilePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("ETag", `"`+s.fileTag(f.ID, info)+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")
	switch err := mediastore.ServeWithLinkCheck(pacedWriter{w, r.Context(), s.pace}, r, s.files.Store, f.FilePath, "", 0, vouched(f)); {
	case errors.Is(err, mediastore.ErrNotFound):
		s.log.WarnContext(r.Context(), "outposts: a file isn't sent", "path", f.FilePath, "err", err)
		w.Header().Del("ETag")
		http.NotFound(w, r)
	case err != nil:
		s.fail(w, r, p, "open a file for an outpost", err)
	}
}

// vouched is the check for a file that is reached through a symbolic link, the same as for
// streams and downloads (v1.linkedFileCheck). Anybody who can write to a library folder can
// have a link there lead to any file that the server can read, its keys for example. So it
// has to be the one in which the scan found media.
func vouched(f gen.GetFileToKeepRow) mediastore.LinkCheck {
	return func(ctx context.Context, in io.ReadSeeker, info fs.FileInfo) error {
		if !f.Probed || f.FileHash == nil || info.Size() != f.FileSize {
			return fmt.Errorf("%w: a link to a file that the scan doesn't vouch for", mediastore.ErrNotFound)
		}
		hash, err := scanner.HashReader(ctx, in, info.Size())
		if err != nil {
			return err
		}
		if hash != *f.FileHash {
			return fmt.Errorf("%w: a link to another file than the scan saw", mediastore.ErrNotFound)
		}
		return nil
	}
}

func (s *Share) subtitle(w http.ResponseWriter, r *http.Request, p link.Peer) {
	_, f, _, ok := s.mayKeep(w, r, p, true)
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

func (s *Share) sendSubtitle(w http.ResponseWriter, r *http.Request, file, id uuid.UUID) {
	sub, err := s.q.GetExternalSubtitle(r.Context(), id)
	if err != nil || sub.FileID != file {
		http.NotFound(w, r)
		return
	}
	sendExtra(w, r, sub.StoragePath)
}

func (s *Share) thumb(w http.ResponseWriter, r *http.Request, p link.Peer) {
	item, _, _, ok := s.mayKeep(w, r, p, false)
	if !ok {
		return
	}
	s.sendThumb(w, r, item)
}

func (s *Share) sendThumb(w http.ResponseWriter, r *http.Request, item uuid.UUID) {
	name := r.PathValue("name")
	if !thumbName.MatchString(name) || s.files.Thumbs == nil {
		http.NotFound(w, r)
		return
	}
	sendExtra(w, r, filepath.Join(s.files.Thumbs(item), name))
}

func sendExtra(w http.ResponseWriter, r *http.Request, path string) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxExtra {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(b)
}
