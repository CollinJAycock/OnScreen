package mediastore

import (
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Library link policy (B2).
//
// A symbolic link planted in a library folder can point at any file the server
// can read: its .env, a TLS key. Media files may still be links that leave
// the library root (debrid and rclone libraries are built from them); they
// are served only when the scan probed media in them and the file behind the
// link is still the one it probed (see the stream route and LinkCheck).
// Everything else read from a library folder (artwork served as is, and the
// sidecars a scan copies into the database or the poster cache: .lrc lyrics,
// .nfo metadata, folder / cover art) is read through a link only when the
// link resolves inside the library's own roots, or inside a directory the
// operator allowlisted with LIBRARY_LINK_ROOTS.

// linkRoots holds the operator allowlist (LIBRARY_LINK_ROOTS).
var linkRoots atomic.Pointer[[]string]

// SetLinkRoots sets the directories, besides a library's own roots, that a
// link in a library folder may resolve into for its sidecars and artwork to
// be read (LIBRARY_LINK_ROOTS). Entries that aren't absolute paths are
// dropped and returned, so the caller can report them.
func SetLinkRoots(roots []string) (ignored []string) {
	kept := make([]string, 0, len(roots))
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if !filepath.IsAbs(r) {
			ignored = append(ignored, r)
			continue
		}
		kept = append(kept, filepath.Clean(r))
	}
	linkRoots.Store(&kept)
	return ignored
}

// LinkRoots returns the LIBRARY_LINK_ROOTS allowlist.
func LinkRoots() []string {
	if p := linkRoots.Load(); p != nil {
		return *p
	}
	return nil
}

// WithinRoots reports whether path may be read as a library file: with every
// symbolic link in it resolved, it lies inside one of roots or one of
// LinkRoots (each resolved too). A path that reaches no link is always
// allowed (it is where the caller found it), and one that doesn't resolve (a
// dangling link, a missing file) never is.
func WithinRoots(path string, roots []string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	if resolved == filepath.Clean(path) {
		return true
	}
	for _, r := range roots {
		if insideRoot(resolved, r) {
			return true
		}
	}
	for _, r := range LinkRoots() {
		if insideRoot(resolved, r) {
			return true
		}
	}
	return false
}

// StaysInRoots is WithinRoots for key and roots in s's namespace. A backend
// with no local filesystem (object storage) has no links: always true. For
// Local, directly or behind a Provider, key and roots are first mapped to
// their on-disk paths (Local.Remap, a DR standby's mount points).
func StaysInRoots(s Store, key string, roots []string) bool {
	l, ok := localBackend(s)
	if !ok {
		return true
	}
	mapped := make([]string, len(roots))
	for i, r := range roots {
		// A mapping covers paths strictly inside its From, so map a child of
		// the root and take its directory: the root itself maps too.
		mapped[i] = filepath.Dir(l.resolve(filepath.Join(r, "x")))
	}
	return WithinRoots(l.resolve(key), mapped)
}

// insideRoot reports whether resolved (already link-free) is root or inside
// it, with root taken both as written and with its own links resolved (a
// library root that is itself a link, /media → /mnt/media).
func insideRoot(resolved, root string) bool {
	if root == "" {
		return false
	}
	if contains(filepath.Clean(root), resolved) {
		return true
	}
	if rr, err := filepath.EvalSymlinks(root); err == nil && contains(rr, resolved) {
		return true
	}
	return false
}

// contains reports whether p is dir or a path inside it (filepath.Rel, which
// compares case-insensitively on Windows).
func contains(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
