package v1

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"sync"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/scanner"
)

// refuseUnprobedLink 404s a library file reached through a symbolic link when
// the scan found no media in it, and reports whether it did.
//
// Anyone who can create a link in a library folder (a household member with
// NFS/SMB write access, an unpacker restoring archive links) could point
// Movies/X (2024)/X (2024).mkv at the server's .env or TLS key. ffprobe fails
// on it, the scanner still indexes the file with minimal metadata (so a
// transiently unreadable real file still appears), and /media/stream and
// /media/download then served the raw bytes to every account with that
// library. Links that leave the library root can't simply be refused: debrid
// and rclone libraries are built from them. What a planted link can't fake is
// a successful probe of the file it leads to, so a linked file is served only
// when its row records one, and (linkedFileCheck, on the handle being served)
// the file is the one that probe read. Links to directories, devices and
// FIFOs are refused by the store itself (mediastore.ErrNotRegular); a regular
// file is served as before, probed or not.
//
// This is the cheap early refusal, before the gates; linkedFileCheck is the
// one that counts. It is the only one for a book, whose row says nothing about
// what the scan found: that takes a look into the file.
func refuseUnprobedLink(w http.ResponseWriter, r *http.Request, store mediastore.Store, logger *slog.Logger, file *media.File, item *media.Item) bool {
	if isBook(item) || hasProbedMedia(file) || !mediastore.IsSymlink(store, file.FilePath) {
		return false
	}
	logger.WarnContext(r.Context(), "refusing to serve a linked file the scan found no media in",
		"file_id", file.ID, "path", file.FilePath)
	respond.NotFound(w, r)
	return true
}

// hasProbedMedia reports whether the scan found media in file: an audio or
// video stream, or decoded image dimensions.
func hasProbedMedia(file *media.File) bool {
	return file.VideoCodec != nil || file.AudioCodec != nil || file.ResolutionW != nil
}

func isBook(item *media.Item) bool { return item != nil && item.Type == "book" }

// errUnverifiedLink is linkedFileCheck's refusal. An ErrNotFound, so the
// routes answer 404.
var errUnverifiedLink = fmt.Errorf("%w (linked file is not the one the scan probed)", mediastore.ErrNotFound)

// linkedFileCheck returns the check /media/stream and /media/download run,
// through mediastore.ServeWithLinkCheck, on a library file they opened
// through a symbolic link: the row's probe data must vouch for the file
// being served, not just for the path.
//
// Probe data describes the file the scan read. Replace a scanned X.mkv with a
// link to the server's .env and the row still records h264, so asking only
// whether the scan found media served the .env until a rescan re-probed the
// path — never, for a network mount with no change events and a same-size
// target older than the scan, which the mtime fast skip passes over. So the
// file behind the link must also have the size and content hash
// (media_files.file_hash: SHA-256 over the size and three 4 MiB samples) the
// scan recorded with that probe. The hash is read from the open handle the
// bytes are then served from, so re-pointing the link mid-request changes
// nothing. A book has no probe data, so its file is looked into (hasPages). A
// verdict is remembered per file and handle identity (see linkVerdicts), so
// only the first request for a link pays for the read.
func linkedFileCheck(logger *slog.Logger, file *media.File, item *media.Item) mediastore.LinkCheck {
	return func(ctx context.Context, f io.ReadSeeker, info fs.FileInfo) error {
		refuse := func(reason string) error {
			logger.WarnContext(ctx, "refusing to serve a linked file the scan doesn't vouch for",
				"file_id", file.ID, "path", file.FilePath, "reason", reason)
			return errUnverifiedLink
		}
		switch {
		case !isBook(item) && !hasProbedMedia(file):
			return refuse("the scan found no media in it")
		case file.FileHash == nil:
			return refuse("the scan recorded no content hash")
		case info.Size() != file.FileSize:
			return refuse("its size differs from the scanned file's")
		}
		reason, known := linkVerdicts.lookup(file.ID, *file.FileHash, info)
		if !known {
			sum, err := scanner.HashReader(ctx, f, info.Size())
			if err == nil && sum != *file.FileHash {
				reason = "its content differs from the scanned file's"
			} else if err == nil && isBook(item) {
				var isOne bool
				if isOne, err = hasPages(f, info.Size()); !isOne {
					reason = "it is neither a comic nor an EPUB"
				}
			}
			if err != nil {
				return refuse("reading it failed: " + err.Error())
			}
			linkVerdicts.store(file.ID, *file.FileHash, info, reason)
		}
		if reason != "" {
			return refuse(reason)
		}
		return nil
	}
}

// hasPages reports whether f is a comic or an EPUB. The page count of the library entry
// doesn't say so: it is one for all files of a book. A link to the server's .env beside a
// real comic, with its name, was served as another version of that. An error says that f
// couldn't be read.
func hasPages(f io.ReadSeeker, size int64) (bool, error) {
	at, ok := f.(io.ReaderAt)
	if !ok {
		return false, errors.New("it can only be read from the start")
	}
	book := &bookReader{ReadSeeker: f, at: at}
	return scanner.HasBookPages(book, size), book.err
}

// bookReader is a file that keeps the first error of reading it.
type bookReader struct {
	io.ReadSeeker
	at  io.ReaderAt
	err error
}

func (b *bookReader) Read(p []byte) (int, error) { return b.keep(b.ReadSeeker.Read(p)) }

func (b *bookReader) ReadAt(p []byte, off int64) (int, error) { return b.keep(b.at.ReadAt(p, off)) }

func (b *bookReader) keep(n int, err error) (int, error) {
	if err != nil && !errors.Is(err, io.EOF) && b.err == nil {
		b.err = err
	}
	return n, err
}

// maxLinkVerdicts bounds linkVerdicts; past it the map starts over.
const maxLinkVerdicts = 4096

// linkVerdict is linkedFileCheck's answer for one file: why the file behind its
// link, identified by info (same file, size and mtime), isn't served, or "". hash
// is the row's file_hash when it was checked.
type linkVerdict struct {
	hash   string
	info   fs.FileInfo
	reason string
}

// linkVerdictCache remembers linkedFileCheck's answers by media file ID, so a
// player's Range requests don't each re-read 12 MiB of a debrid mount, and a
// refused link's don't either.
type linkVerdictCache struct {
	mu sync.Mutex
	m  map[uuid.UUID]linkVerdict
}

var linkVerdicts = &linkVerdictCache{m: map[uuid.UUID]linkVerdict{}}

// lookup returns the remembered verdict for id when it was reached for the
// same file_hash and the same file, unchanged (known=false otherwise).
func (c *linkVerdictCache) lookup(id uuid.UUID, hash string, info fs.FileInfo) (reason string, known bool) {
	c.mu.Lock()
	v, found := c.m[id]
	c.mu.Unlock()
	if !found || v.hash != hash || !os.SameFile(v.info, info) ||
		v.info.Size() != info.Size() || !v.info.ModTime().Equal(info.ModTime()) {
		return "", false
	}
	return v.reason, true
}

func (c *linkVerdictCache) store(id uuid.UUID, hash string, info fs.FileInfo, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= maxLinkVerdicts {
		c.m = map[uuid.UUID]linkVerdict{}
	}
	c.m[id] = linkVerdict{hash: hash, info: info, reason: reason}
}
