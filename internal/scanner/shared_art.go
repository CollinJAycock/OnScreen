package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

// Up to v3.2.1, films in one folder all got the poster.jpg of the first one there, and
// so did shows. The seasons of a new show got the poster of whichever was looked up
// first, as they all went by one episode's file. The scheduled job for missing artwork
// gives such titles their own, a few with each run (GiveOwnPictures).

// SharedArtStore is the part of the media service that GiveOwnPictures needs.
type SharedArtStore interface {
	ListSharedArt(ctx context.Context) ([]media.SharedArt, error)
	ClearItemArtPaths(ctx context.Context, id uuid.UUID, clearPoster, clearFanart bool) error
	TouchEnrichAttempt(ctx context.Context, id uuid.UUID) error
}

var _ SharedArtStore = (*media.Service)(nil)

// maxFailedInARow is how many titles in a row can't be looked up before the provider is
// taken to be away.
const maxFailedInARow = 5

// GiveOwnPictures looks up to limit titles up that have a picture together with another
// one, none of which was looked up less than retryAfter ago.
//
// Only the pictures change, not what else is known of the title. A title that has the
// folder of the shared picture to itself keeps it, unless it turns out to be another
// one's. One whose provider has no picture is left without, so that none is wrong.
//
// It returns how many titles are settled now, how many couldn't be looked up and have to
// wait, and how many are left for the next runs.
func (e *Enricher) GiveOwnPictures(ctx context.Context, limit int, retryAfter time.Duration) (settled, failed, left int, err error) {
	store, ok := e.updater.(SharedArtStore)
	agent := e.agentFn()
	if !ok || agent == nil || e.artwork == nil {
		return 0, 0, 0, nil
	}
	rows, err := store.ListSharedArt(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	ctx = withFolderMemo(ctx)
	run := &sharedArtRun{Enricher: e, store: store, agent: agent, limit: limit, due: time.Now().Add(-retryAfter), titles: map[uuid.UUID]*sharedTitle{}}
	for start := 0; start < len(rows); {
		end := start + 1
		for end < len(rows) && rows[end].LibraryID == rows[start].LibraryID && rows[end].Kind == rows[start].Kind && rows[end].Path == rows[start].Path {
			end++
		}
		if ctx.Err() == nil && run.limit > 0 && run.failed < maxFailedInARow {
			run.picture(ctx, rows[start:end])
		}
		start = end
	}
	seen := map[uuid.UUID]bool{}
	for _, row := range rows {
		if seen[row.ItemID] {
			continue
		}
		seen[row.ItemID] = true
		switch t := run.titles[row.ItemID]; {
		case t == nil || t.waiting:
			left++
		case t.err != nil:
			failed++
		case !t.keeps:
			settled++
		}
	}
	return settled, failed, left, ctx.Err()
}

// sharedTitle is a title that shares a picture.
type sharedTitle struct {
	item     *media.Item
	show     *media.Item // of a season
	file     *media.File
	place    artPlace
	attempt  *time.Time
	lookedUp bool
	byTitle  bool              // it had no id, and was looked up as a scan does it
	pictures map[string]string // URLs by kind
	err      error
	waiting  bool // for another run
	keeps    bool // its picture is its own
}

type sharedArtRun struct {
	*Enricher
	store  SharedArtStore
	agent  metadata.Agent
	limit  int
	due    time.Time
	titles map[uuid.UUID]*sharedTitle
	failed int // in a row
}

// picture goes through the titles that share one picture, as far as the run gets.
func (r *sharedArtRun) picture(ctx context.Context, rows []media.SharedArt) {
	kind, path := rows[0].Kind, rows[0].Path
	var given []string      // the pictures that they have got
	var left []*sharedTitle // those that still have this one
	var owner *sharedTitle  // the one that has the picture's folder to itself
	settle := func(t *sharedTitle) {
		if r.lookUp(ctx, t, false) {
			if picture, ok := r.give(ctx, t, kind, false); ok {
				if picture != "" {
					given = append(given, picture)
				}
				return
			}
		}
		left = append(left, t)
	}
	for i, row := range rows {
		if r.limit <= 0 && i < len(rows)-1 || ctx.Err() != nil {
			return // they come up again
		}
		t := r.title(ctx, row)
		switch {
		case t.item == nil:
		case !t.place.own || r.relPath(filepath.Join(t.place.dir, filepath.Base(path))) != path:
			settle(t)
		case owner == nil:
			owner = t
		default: // both are called like the folder
			for _, t := range []*sharedTitle{owner, t} {
				t.place.own = false
				settle(t)
			}
			owner = nil
		}
	}
	mayBeAnothers := func(picture string) bool {
		return (kind == posterKind || kind == fanartKind) && r.isOneOf(ctx, picture, given)
	}
	switch {
	case owner != nil:
		// It stays the picture of the folder, unless it was loaded for one of the
		// others.
		if !mayBeAnothers(filepath.Join(owner.place.dir, filepath.Base(path))) {
			owner.keeps = !owner.lookedUp
			return
		}
		owner.keeps = false
		if r.lookUp(ctx, owner, true) {
			if _, ok := r.give(ctx, owner, kind, true); ok {
				return
			}
		}
		r.clear(ctx, owner, kind)
	case len(left) == 1:
		// Alone with the picture now, it doesn't come up again.
		t := left[0]
		if t.waiting && r.lookUp(ctx, t, true) {
			if _, ok := r.give(ctx, t, kind, false); ok {
				return
			}
		}
		if mayBeAnothers(r.absPath(t.file.FilePath, path)) {
			r.clear(ctx, t, kind)
		}
	}
}

// title reads a title and its place, once per run.
func (r *sharedArtRun) title(ctx context.Context, row media.SharedArt) *sharedTitle {
	if t, ok := r.titles[row.ItemID]; ok {
		return t
	}
	t := &sharedTitle{attempt: row.AttemptedAt}
	r.titles[row.ItemID] = t
	item, err := r.updater.GetItem(ctx, row.ItemID)
	if err != nil {
		t.err = err
		return t
	}
	file := r.ownFile(ctx, item.ID, nil)
	if file == nil {
		t.err = fmt.Errorf("no file for item %s", item.ID)
		return t
	}
	switch item.Type {
	case "movie":
		t.place = r.filmPlace(ctx, item, file)
	case "show":
		t.place = r.showPlace(ctx, item, file)
	case "season":
		if item.ParentID == nil {
			t.err = fmt.Errorf("season %s has no show", item.ID)
			return t
		}
		if t.show, err = r.updater.GetItem(ctx, *item.ParentID); err != nil {
			t.err = err
			return t
		}
		t.place = r.seasonPlace(ctx, t.show, item, file)
	default: // a comic has its cover, by its id
		t.place = artPlace{dir: filepath.Dir(file.FilePath)}
	}
	t.item, t.file = item, file
	return t
}

// give gives a title that was looked up its own picture of this kind and returns the
// file's path: "" if it has none, and the title is without one now. ok is false if it has
// kept the one that it had. replace is for a picture in the title's own folder that is
// another title's.
func (r *sharedArtRun) give(ctx context.Context, t *sharedTitle, kind string, replace bool) (path string, ok bool) {
	err := func() error {
		if kind != posterKind && kind != fanartKind {
			return r.ownExtraArt(ctx, t, kind)
		}
		switch url := t.pictures[kind]; {
		case t.item.Type == "book":
			path = r.coverOf(ctx, t)
		case t.byTitle:
			// It may have got one with that.
			item, err := r.updater.GetItem(ctx, t.item.ID)
			if err != nil {
				return err
			}
			if now, before := picturePath(item, kind), picturePath(t.item, kind); now != "" && now != before {
				path = r.absPath(t.file.FilePath, now)
				return nil
			}
		case url != "":
			var err error
			if path, err = r.savePicture(ctx, t.item.ID, t.place, kind, url, replace); err != nil {
				return err
			}
			return r.setPicture(ctx, t.item.ID, kind, path)
		}
		if path != "" {
			return r.setPicture(ctx, t.item.ID, kind, path)
		}
		return r.store.ClearItemArtPaths(ctx, t.item.ID, kind == posterKind, kind == fanartKind)
	}()
	if err != nil {
		r.fail(ctx, t, err)
		return "", false
	}
	return path, true
}

func picturePath(item *media.Item, kind string) string {
	if kind == fanartKind {
		return derefStr(item.FanartPath)
	}
	return derefStr(item.PosterPath)
}

// setPicture stores the path of a poster or fanart, and leaves the rest of the item as
// it is.
func (r *sharedArtRun) setPicture(ctx context.Context, id uuid.UUID, kind, path string) error {
	rel := r.relPath(path)
	if rel == "" {
		return fmt.Errorf("%s lies in no library", path)
	}
	item, err := r.updater.GetItem(ctx, id)
	if err != nil {
		return err
	}
	p := metadataParamsOf(item)
	if p.PosterPath = &rel; kind == fanartKind {
		p.PosterPath, p.FanartPath = nil, &rel
	}
	_, err = r.updater.UpdateItemMetadata(ctx, p)
	return err
}

// ownExtraArt is give for a logo, banner or disc.
func (r *sharedArtRun) ownExtraArt(ctx context.Context, t *sharedTitle, kind string) error {
	if r.extras == nil {
		return nil
	}
	slot := map[string]*artSlot{"logo": &logoSlot, "banner": &bannerSlot, "disc": &discSlot}[kind]
	in := extrasInput{item: t.item, slots: []*artSlot{slot}, clear: true, bannerFallback: t.pictures["banner"],
		tmdbID: derefInt(t.item.TMDBID), tvdbID: derefInt(t.item.TVDBID), imdbID: derefStr(t.item.IMDBID)}
	in.at(t.place)
	r.applyExtraArt(ctx, in)
	return nil
}

// coverOf returns the cover that a scan has made of a comic's first page, or "".
func (r *sharedArtRun) coverOf(ctx context.Context, t *sharedTitle) string {
	files, ok := r.artwork.(ExtraArtDownloader)
	if path := filepath.Join(t.place.dir, t.item.ID.String()+"-poster.jpg"); ok && files.ArtFileExists(ctx, path) {
		return path
	}
	return ""
}

func (r *sharedArtRun) clear(ctx context.Context, t *sharedTitle, kind string) {
	if err := r.store.ClearItemArtPaths(ctx, t.item.ID, kind == posterKind, kind == fanartKind); err != nil {
		r.logger.WarnContext(ctx, "clear another title's picture failed", "item_id", t.item.ID, "kind", kind, "err", err)
	}
}

func (r *sharedArtRun) fail(ctx context.Context, t *sharedTitle, err error) {
	t.err = err
	r.logger.WarnContext(ctx, "a title that shares a picture didn't get its own", "item_id", t.item.ID, "title", t.item.Title, "err", err)
}

// lookUp asks the provider for a title's pictures, once. It reports whether they are
// known. A title has to wait for another run if this one has had enough, or if it was
// looked up not long ago, unless it can't wait (now).
func (r *sharedArtRun) lookUp(ctx context.Context, t *sharedTitle, now bool) bool {
	if t.lookedUp || t.err != nil {
		return t.err == nil
	}
	if t.item.Type == "book" { // nothing to ask for
		t.lookedUp = true
		return true
	}
	if ctx.Err() != nil || r.failed >= maxFailedInARow || !now && (r.limit <= 0 || t.attempt != nil && t.attempt.After(r.due)) {
		t.waiting = true
		return false
	}
	t.waiting, t.lookedUp = false, true
	r.limit--
	pictures, err := r.picturesOf(r.withLibraryLanguage(ctx, t.item.LibraryID), t)
	if ctx.Err() != nil {
		t.lookedUp, t.waiting = false, true
		return false
	}
	if terr := r.store.TouchEnrichAttempt(ctx, t.item.ID); terr != nil {
		r.logger.WarnContext(ctx, "touch enrich attempt failed", "item_id", t.item.ID, "err", terr)
	}
	if err != nil {
		r.failed++
		r.fail(ctx, t, err)
		return false
	}
	r.failed, t.pictures = 0, pictures
	return true
}

// picturesOf returns the URLs of a title's pictures, by the id that it was matched with.
// Without one, it is looked up by its title, as a scan does it.
func (r *sharedArtRun) picturesOf(ctx context.Context, t *sharedTitle) (map[string]string, error) {
	item := t.item
	switch {
	case item.Type == "season":
		if t.show.TMDBID == nil || item.Index == nil {
			return nil, nil // only TMDB has any
		}
		season, err := r.agent.GetSeason(ctx, *t.show.TMDBID, *item.Index)
		if err != nil {
			return nil, err
		}
		return map[string]string{posterKind: season.PosterURL}, nil
	case item.Type == "movie" && item.TMDBID != nil:
		film, err := r.agent.RefreshMovie(ctx, *item.TMDBID)
		if err != nil {
			return nil, err
		}
		return map[string]string{posterKind: film.PosterURL, fanartKind: film.FanartURL}, nil
	case item.Type == "show":
		show, err := r.showByID(ctx, item)
		if err != nil {
			return nil, err
		}
		if show != nil {
			return map[string]string{posterKind: show.PosterURL, fanartKind: show.FanartURL, "banner": show.BannerURL}, nil
		}
	}
	t.byTitle = true
	return nil, r.enrichItemByID(ctx, item.ID, false)
}

// showByID asks for a matched show where it was matched, nil if it has no id there.
func (r *sharedArtRun) showByID(ctx context.Context, item *media.Item) (show *metadata.TVShowResult, err error) {
	if item.AniListID != nil && r.anilistFn != nil && (item.TMDBID == nil || r.libraryIsAnime(ctx, item.LibraryID)) {
		if client := r.anilistFn(); client != nil {
			if show, err = client.GetAnimeByID(ctx, *item.AniListID); err == nil && show != nil {
				return show, nil
			}
		}
	}
	if item.TMDBID == nil {
		return nil, err
	}
	if show, err = r.agent.RefreshTV(ctx, *item.TMDBID); err != nil {
		return nil, err
	}
	if show.PosterURL == "" {
		if merged := r.tvdbShowFallback(ctx, item.Title, derefInt(item.Year), show); merged != nil {
			show = merged
		}
	}
	return show, nil
}

// absPath is where a stored picture lies, in the library's folder that a file is in.
func (e *Enricher) absPath(file, rel string) string {
	if e.scanPaths != nil {
		for _, root := range e.scanPaths() {
			if below, err := filepath.Rel(root, file); err == nil && filepath.IsLocal(below) {
				return filepath.Join(root, filepath.FromSlash(rel))
			}
		}
	}
	return ""
}

// artComparer is the part of the artwork manager that tells whether two files are the
// same picture.
type artComparer interface {
	SameArtFile(ctx context.Context, a, b string) bool
}

func (e *Enricher) isOneOf(ctx context.Context, picture string, others []string) bool {
	files, ok := e.artwork.(artComparer)
	return ok && picture != "" && slices.ContainsFunc(others, func(other string) bool {
		return filepath.Clean(other) != filepath.Clean(picture) && files.SameArtFile(ctx, picture, other)
	})
}
