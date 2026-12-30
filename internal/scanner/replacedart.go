package scanner

import (
	"context"
	"fmt"
	"hash/fnv"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// Somebody puts their own poster.jpg beside a film or a show. Its item has that path already, so nothing
// changes there, and clients go on showing the old picture, which they keep (artworkCacheControl in
// internal/api). So each scan notes on its way what these pictures are like, and has the items change that show
// one which isn't what the last scan has seen.
//
// The covers of albums and audiobooks are files of their own, which the scan makes from what lies beside them
// (noticeArt, noticeBookArt).

// titleArtKinds are the ends of the names of pictures that a title can have beside its files: poster.jpg,
// "Film (2020)-fanart.jpg", clearlogo.png.
var titleArtKinds = []string{"poster", "fanart", "logo", "banner", "disc", "discart", "cdart"}

// isTitleArt reports whether a file can be such a picture. One with an item's ID in its name is written by the
// server, which changes the item then.
func isTitleArt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg", ".png":
	default:
		return false
	}
	stem := strings.ToLower(strings.TrimSuffix(name, path.Ext(name)))
	return slices.ContainsFunc(titleArtKinds, func(kind string) bool { return strings.HasSuffix(stem, kind) }) && !hasItemID(name)
}

// hasItemID reports whether a picture's name begins with the ID of an item.
func hasItemID(name string) bool {
	_, err := uuid.Parse(name[:min(len(name), 36)])
	return err == nil
}

// keptByClients is how long a client can keep a picture, and a bit more.
const keptByClients = 8 * 24 * time.Hour

// seenArt is what the scans of a library have seen of these pictures since the server has started, by a hash of
// their paths: there can be hundreds of thousands.
type seenArt struct {
	mu   sync.Mutex
	seen map[uint64]seenPicture
}

type seenPicture struct {
	sum uint64 // of its size and date
	at  int64  // when it was seen, as time.Time.UnixNano
}

// replaced reports whether a picture isn't the one that the last scan has seen. An item that was changed after
// since knows it: it has got the picture from the server.
func (a *seenArt) replaced(path, sum uint64, written, now time.Time) (since time.Time, ok bool) {
	a.mu.Lock()
	last, known := a.seen[path]
	a.mu.Unlock()
	switch {
	case !known:
		// It is new, or the server has started since the last scan. The clocks may differ a little.
		return written, written.After(now.Add(-keptByClients)) && written.Before(now.Add(time.Hour))
	case last.sum == sum:
		return time.Time{}, false
	case written.Before(time.Unix(0, last.at)):
		return now, true // somebody has put it there with its old date
	}
	return written, true
}

// artWalk is what one scan sees of these pictures.
type artWalk struct {
	before   *seenArt
	at       time.Time
	seen     map[uint64]seenPicture
	replaced []media.ReplacedPicture
}

// walkArt has a scan of a library look at its pictures. Those of a library of photos are items themselves.
func (s *Scanner) walkArt(libraryID uuid.UUID, libraryType string) *artWalk {
	if libraryType == "photo" {
		return nil
	}
	before, _ := s.titleArt.LoadOrStore(libraryID, &seenArt{seen: map[uint64]seenPicture{}})
	return &artWalk{before: before.(*seenArt), at: time.Now(), seen: map[uint64]seenPicture{}}
}

// see notes a picture.
func (w *artWalk) see(path string, size int64, written time.Time, roots []string) {
	path = filepath.Clean(path) // on Windows, a folder scan can have it with other slashes
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(path))
	key := hash.Sum64()
	hash.Reset()
	_, _ = fmt.Fprint(hash, size, " ", written.UnixNano())
	sum := hash.Sum64()
	w.seen[key] = seenPicture{sum, w.at.UnixNano()}
	if since, ok := w.before.replaced(key, sum, written, w.at); ok {
		w.replaced = append(w.replaced, media.ReplacedPicture{Path: artworkPathOf(path, roots), Written: since})
	}
}

// showReplacedArt has the items change whose pictures were replaced. If that fails, the next scan tries it
// again.
func (s *Scanner) showReplacedArt(ctx context.Context, libraryID uuid.UUID, st *scanState) {
	walk := st.titleArt
	if st.titleArt = nil; walk == nil { // a second walk of this scan doesn't look
		return
	}
	items, err := s.media.PicturesReplaced(ctx, libraryID, walk.replaced)
	if err != nil {
		s.logger.WarnContext(ctx, "have replaced pictures loaded again failed", "library_id", libraryID, "pictures", len(walk.replaced), "err", err)
		return
	}
	if items > 0 {
		s.logger.InfoContext(ctx, "pictures beside the files were replaced; clients load them again", "library_id", libraryID, "items", items)
	}
	walk.before.mu.Lock()
	defer walk.before.mu.Unlock()
	for path, picture := range walk.seen {
		walk.before.seen[path] = picture
	}
}
