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

const visibleChunk = 2000

// wants is what was picked for an outpost: the titles that play, the newest pick first. It
// doesn't look whether they may be kept there.
func (s *Share) wants(ctx context.Context, outpost uuid.UUID) ([]uuid.UUID, error) {
	pins, err := s.q.ListOutpostPins(ctx, outpost)
	if err != nil {
		return nil, fmt.Errorf("read what was picked: %w", err)
	}
	var ids []uuid.UUID
	for _, pin := range pins {
		if !pin.CollectionID.Valid {
			ids = append(ids, pin.ItemID.Bytes)
			continue
		}
		list, err := s.q.ListPlaylistTitles(ctx, gen.ListPlaylistTitlesParams{ID: pin.CollectionID.Bytes, Most: maxWanted})
		if err != nil {
			return nil, fmt.Errorf("read a playlist: %w", err)
		}
		ids = append(ids, list...)
	}
	under, err := s.q.ListPlayableUnder(ctx, gen.ListPlayableUnderParams{Ids: ids, Most: maxWanted})
	if err != nil {
		return nil, fmt.Errorf("read what is in it: %w", err)
	}
	out := make([]uuid.UUID, 0, len(under))
	seen := make(map[uuid.UUID]bool, len(under))
	for _, u := range under {
		if !seen[u.ID] {
			seen[u.ID] = true
			out = append(out, u.ID)
		}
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
func (s *Share) toKeep(ctx context.Context, p link.Peer, ids []uuid.UUID) (map[uuid.UUID]wantedTitle, error) {
	sees, err := s.visibleAll(ctx, p, ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListToKeep(ctx, gen.ListToKeepParams{Salt: s.salt, Ids: slices.Collect(maps.Keys(sees)), LinkID: p.ID})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]wantedTitle, len(rows))
	for _, r := range rows {
		out[r.ID] = wantedTitle{Type: r.Type, Tag: fmt.Sprintf("%016x", uint64(s.seal(r.ID, r.Hash)))} //nolint:gosec // G115: the bits, not the number
	}
	return out, nil
}

// wanted answers what an outpost is to keep: what was picked for it, and nothing else.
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
	have := first(req.Have, 2*maxWanted)
	out, err := s.wantedBy(r.Context(), p, have)
	if err != nil {
		s.fail(w, r, p, "work out what an outpost should keep", err)
		return
	}
	if err := s.write.ForgetTakenOff(r.Context(), gen.ForgetTakenOffParams{LinkID: p.ID, Have: have}); err != nil {
		s.log.WarnContext(r.Context(), "linked libraries: tidy up what was taken off", "server", p.DisplayName(), "err", err)
	}
	reply(w, r, out)
}

// wantedBy looks at everything as it is at one moment. A title that came back in the middle
// of it would otherwise be there for one question, and not for the next.
func (s *Share) wantedBy(ctx context.Context, p link.Peer, have []uuid.UUID) (out wantedReply, err error) {
	db, ok := s.db.(interface {
		BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error)
	})
	if !ok {
		return s.wantedNow(ctx, p, have)
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return (&Share{q: gen.New(tx), salt: s.salt, log: s.log}).wantedNow(ctx, p, have)
}

func (s *Share) wantedNow(ctx context.Context, p link.Peer, have []uuid.UUID) (wantedReply, error) {
	out := wantedReply{Wanted: []uuid.UUID{}}
	terms, err := s.q.ListOutpostTerms(ctx, pgtype.UUID{Bytes: p.ID, Valid: true})
	if err != nil {
		return out, err
	}
	if len(terms) == 0 {
		return out, link.ErrNotFound
	}
	out.LockDays = int(terms[0].LockDays)
	picked, err := s.wants(ctx, p.ID)
	if err != nil {
		return out, err
	}
	ids := map[uuid.UUID]bool{}
	for _, id := range slices.Concat(have, picked) {
		ids[id] = true
	}
	if out.Titles, err = s.toKeep(ctx, p, slices.Collect(maps.Keys(ids))); err != nil {
		return out, err
	}
	for _, id := range picked {
		if _, ok := out.Titles[id]; ok {
			out.Wanted = append(out.Wanted, id)
		}
	}
	if out.Off, err = s.q.ListTakenOff(ctx, gen.ListTakenOffParams{LinkID: p.ID, Items: have}); err != nil {
		return out, err
	}
	missing := slices.DeleteFunc(slices.Clone(have), func(id uuid.UUID) bool { _, ok := out.Titles[id]; return ok })
	if len(missing) > 0 {
		out.Away, err = s.q.ListAwayTitles(ctx, gen.ListAwayTitlesParams{Ids: missing, LinkID: p.ID})
	}
	return out, err
}

// pinnable are the kinds of title that can be picked.
var pinnable = []string{"movie", "show", "season", "episode", "album", "track"}

// pins says what was picked for an outpost, after changing it if asked to. Only for the one
// who looks after it.
func (s *Share) pins(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req pinsRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil || count(req.Item != nil, req.Playlist != nil, len(req.Off) > 0) > 1 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	home, err := s.q.ListHousehold(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, p, "read a household", err)
		return
	}
	if !slices.ContainsFunc(home, func(h gen.ListHouseholdRow) bool { return h.ID == req.Person && h.Caretaker }) {
		reply(w, r, pinsReply{Items: []pinnedItem{}, Refused: refusedUnknown})
		return
	}
	out, err := s.pinned(r.Context(), p, req)
	if err != nil {
		s.fail(w, r, p, "change what was picked", err)
		return
	}
	reply(w, r, out)
}

func (s *Share) pinned(ctx context.Context, p link.Peer, req pinsRequest) (pinsReply, error) {
	out := pinsReply{Items: []pinnedItem{}}
	var err error
	switch {
	case req.Item != nil:
		out.Refused, err = s.Pin(ctx, p, req.Person, Pin{Item: *req.Item})
	case req.Playlist != nil:
		err = s.Unpin(ctx, p, nil, *req.Playlist)
	case len(req.Off) > 0:
		err = s.Unpin(ctx, p, req.Off, uuid.Nil)
	}
	if err != nil {
		return out, err
	}
	pins, err := s.write.ListOutpostPins(ctx, p.ID)
	for _, pin := range pins {
		if pin.CollectionID.Valid {
			out.Playlists = append(out.Playlists, PinnedPlaylist{pin.CollectionID.Bytes, pin.Name})
		} else {
			out.Items = append(out.Items, pinnedItem{pin.ItemID.Bytes, pin.Type})
		}
	}
	return out, err
}

// Pin is what is picked for an outpost: a title or a playlist.
type Pin struct {
	Item     uuid.UUID
	Playlist uuid.UUID
}

// Pin picks something for an outpost. The caller has checked that this person looks after
// it. It returns why it was refused, "" when it wasn't.
func (s *Share) Pin(ctx context.Context, p link.Peer, person uuid.UUID, what Pin) (refused string, err error) {
	item := pgtype.UUID{Bytes: what.Item, Valid: what.Item != uuid.Nil}
	playlist := pgtype.UUID{Bytes: what.Playlist, Valid: what.Playlist != uuid.Nil}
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
	if err := s.write.PinOnOutpost(ctx, gen.PinOnOutpostParams{LinkID: p.ID, ItemID: item, CollectionID: playlist}); err != nil {
		return "", err
	}
	n, err := s.write.CountOutpostPins(ctx, p.ID)
	if err != nil || n.Pins <= maxPins && n.Titles <= maxWanted {
		return "", err
	}
	var items []uuid.UUID
	if item.Valid {
		items = []uuid.UUID{what.Item}
	}
	return refusedTooMany, s.write.UnpinOnOutpost(ctx, gen.UnpinOnOutpostParams{LinkID: p.ID, Items: items, CollectionID: playlist})
}

// Unpin takes titles or a playlist off. They are deleted on the outpost with all that is in
// them, but for what another pick covers. The titles needn't have been picked.
func (s *Share) Unpin(ctx context.Context, p link.Peer, items []uuid.UUID, playlist uuid.UUID) error {
	if items == nil {
		items = []uuid.UUID{}
	}
	list := pgtype.UUID{Bytes: playlist, Valid: playlist != uuid.Nil}
	off, err := s.write.ListUnderPin(ctx, gen.ListUnderPinParams{Items: items, CollectionID: list})
	if err != nil {
		return err
	}
	if err := s.write.UnpinOnOutpost(ctx, gen.UnpinOnOutpostParams{LinkID: p.ID, Items: items, CollectionID: list}); err != nil {
		return err
	}
	return s.write.TakeOffOutpost(ctx, gen.TakeOffOutpostParams{LinkID: p.ID, Items: off})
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
		titles, err = s.toKeep(r.Context(), p, []uuid.UUID{item})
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
