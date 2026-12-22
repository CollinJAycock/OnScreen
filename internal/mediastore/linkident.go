package mediastore

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Identity of a library file reached through a symbolic link (B2 follow-up).
//
// The scan's probe data vouches for the file it was taken from, not for the
// path. Replace a scanned Movies/X (2024).mkv with a link to the server's
// .env and the row still says h264, so a check that only asked "did the scan
// find media here?" served the .env. These helpers let the serving and scan
// tiers tell when the file behind a path is no longer the one the scan saw.

// LinkCheck vets a file that ServeWithLinkCheck opened through a symbolic
// link, on the open handle the bytes will then be served from (so the file
// checked is the file served, whatever happens to the link meanwhile). f is
// at offset 0 and info is the handle's own stat; Serve rewinds f afterwards.
// A non-nil error stops the serve and is returned to the caller; wrap
// ErrNotFound for a 404.
type LinkCheck func(ctx context.Context, f io.ReadSeeker, info fs.FileInfo) error

// checkLinked runs check on f, opened from key in store, when f was reached
// through a symbolic link: key's last element is a link, or the entry there
// is no longer the file f has open (it was swapped while being opened). A
// file opened at its own directory entry, and anything from object storage
// (no links), skip the check.
func checkLinked(ctx context.Context, store Store, key string, f io.ReadSeekCloser, check LinkCheck) error {
	l, ok := localBackend(store)
	if !ok {
		return nil
	}
	of, ok := f.(*os.File)
	if !ok {
		return nil
	}
	info, err := of.Stat()
	if err != nil {
		return err
	}
	entry, err := os.Lstat(l.resolve(key))
	if err == nil && entry.Mode().IsRegular() && os.SameFile(entry, info) {
		return nil
	}
	if err := check(ctx, of, info); err != nil {
		return err
	}
	_, err = of.Seek(0, io.SeekStart)
	return err
}

// localBackend returns s as a Local store, directly or as the active backend
// behind a Provider; false for object storage.
func localBackend(s Store) (Local, bool) {
	if p, ok := s.(*Provider); ok {
		s = p.current()
	}
	l, ok := s.(Local)
	return l, ok
}

// LinkTarget returns the on-disk path key leads to, every link resolved,
// when key is a symbolic link on the local filesystem (its last element, as
// IsSymlink); false otherwise, and when the link doesn't resolve. The
// scanner keys its content-hash cache by it, so a link re-pointed at
// another file of the same size and mtime isn't taken for the old one.
func LinkTarget(s Store, key string) (string, bool) {
	l, ok := localBackend(s)
	if !ok {
		return "", false
	}
	p := l.resolve(key)
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		return "", false
	}
	target, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	return target, true
}

// maxLinkHops bounds the chain LinkChangedSince follows (Linux's own limit
// on links in one path walk is 40).
const maxLinkHops = 40

// LinkChangedSince reports whether key is a symbolic link on the local
// filesystem that was made or changed at or after t: it, or a link it leads
// to (a link to a link), has a change time not before t. On Linux that is
// the ctime, which creating, renaming or re-pointing a link sets and nothing
// can set back; elsewhere the newest of the link's own timestamps. false for
// object storage, a key that isn't a link, and one that can't be read; true
// when the chain breaks or loops past the first link.
//
// The scanner's mtime fast skip compares the target's mtime with the row's
// scanned_at, which says nothing about a link that is newer than the scan:
// a scanned file replaced by a link to an older file of the same size was
// fast-skipped for good, its old probe data kept.
func LinkChangedSince(s Store, key string, t time.Time) bool {
	l, ok := localBackend(s)
	if !ok {
		return false
	}
	p := l.resolve(key)
	for hop := 0; ; hop++ {
		fi, err := os.Lstat(p)
		if err != nil {
			return hop > 0
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			return false
		}
		if hop == maxLinkHops || !changeTime(fi).Before(t) {
			return true
		}
		target, err := os.Readlink(p)
		if err != nil {
			return true
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(p), target)
		}
		p = target
	}
}
