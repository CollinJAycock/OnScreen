// Package mediastore abstracts where media bytes live so the streaming and scan
// tiers stop assuming a local filesystem path. It is the HA roadmap's storage
// step (docs/ha-roadmap.md §3): the local backend wraps os.Open and is the
// default, while a future object-storage backend (S3/GCS) can either range-read
// or — better — hand back a signed URL a CDN/client fetches directly, taking the
// bytes off the app tier entirely.
//
// The introduction is deliberately non-breaking: today the only backend is
// Local, whose SignedURL returns "" (can't offload), so Serve streams through
// the app via http.ServeContent exactly as the previous http.ServeFile did.
//
// Keys: a key is whatever locates the bytes for a backend. For Local the key is
// the absolute FilePath the scanner already stores, so no schema change is
// needed now. A stable content key resolved per-site (for multi-site DR) is a
// later step — see the roadmap's "Content addressing" gap.
package mediastore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onscreen/onscreen/internal/ffsafe"
)

// ErrNotFound is returned by a backend when the key does not exist, so callers
// (HTTP handlers, the scanner) can map it to a 404 / skip instead of a 500.
var ErrNotFound = errors.New("mediastore: not found")

// FileInfo is the backend-agnostic subset of os.FileInfo the serving and scan
// tiers actually need: Size for Content-Length, ModTime for caching /
// If-Modified-Since and the scanner's mtime+size hash-skip (ADR-011).
type FileInfo struct {
	Size    int64
	ModTime time.Time
	// IsDir is set when the key names a directory (Local only: object
	// storage has no directory keys); Size is then 0. A directory has no
	// bytes to read, so Open refuses it, and a caller that wants a file
	// stats through StatFile, which refuses it too.
	IsDir bool
}

// Store abstracts media-byte storage. Implementations must be safe for
// concurrent use.
type Store interface {
	// Open returns a range-seekable reader for playback input (direct play,
	// remux/transcode source, scan probe). The reader backs HTTP Range via Seek.
	// Returns ErrNotFound when key is absent.
	Open(ctx context.Context, key string) (io.ReadSeekCloser, error)

	// Stat returns size + modtime. Returns ErrNotFound when key is absent.
	// Local also answers for a directory (FileInfo.IsDir); a caller that is
	// about to read the bytes, or takes a hit to mean "the file exists",
	// uses StatFile instead.
	Stat(ctx context.Context, key string) (FileInfo, error)

	// SignedURL returns a URL this server's own readers (ffprobe, ffmpeg, a
	// transcode worker) can fetch directly, bypassing the app tier. Returns ""
	// (nil error) when the backend can't offload — e.g. local FS — so the
	// caller reads through Open instead.
	//
	// It may be a CDN URL with no signature and no expiry (see S3), so it must
	// never be handed to a client: Serve and every other client-facing redirect
	// use ClientURL.
	SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// Presigner is an optional Store capability: a time-limited URL that the
// storage backend itself authenticates (an S3 presigned GET). Unlike
// SignedURL it never returns an unauthenticated URL, so it is the only kind
// of URL a client is redirected to (see ClientURL).
type Presigner interface {
	PresignedURL(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// ClientURL returns a URL a client may be redirected to for key: the
// backend's presigned URL, valid for ttl. "" (nil error) when the backend
// can't presign for clients (see ClientPresigns), and the bytes must stream
// through the app.
//
// A CDN base URL is deliberately never returned. It is cdnBase/objectKey with
// no signature and no expiry, and the key is the library-relative path, so
// anyone who got one URL could guess the rest and fetch any title, past the
// library ACL, rating ceiling, labels and watch limit, for ever. Until a CDN
// URL signer exists, a CDN base serves only server-side reads.
func ClientURL(ctx context.Context, s Store, key string, ttl time.Duration) (string, error) {
	if IsRemote(key) {
		return "", nil // the bucket doesn't have it
	}
	p, ok := clientPresigner(s)
	if !ok {
		return "", nil
	}
	return p.PresignedURL(ctx, key, ttl)
}

// ClientPresigns reports whether ClientURL hands clients presigned URLs for
// s's objects: the backend (behind a Provider, the active one) can presign,
// and either has no CDN base or the operator opted in to presigning behind
// one (Provider.WithClientPresignBehindCDN, env S3_CLIENT_PRESIGN). Callers
// use it to skip work that only matters for a redirect.
//
// Behind a CDN base, clients stream through the app unless opted in. Such a
// deployment used to send clients to the CDN, so its bucket endpoint is often
// reachable only from the LAN or the CDN (a self-hosted MinIO behind a tunnel,
// plain http), and carries no CORS rule for the web app's static-ABR XHRs: a
// redirect there would break playback after an upgrade.
func ClientPresigns(s Store) bool {
	_, ok := clientPresigner(s)
	return ok
}

// cdnFronted is implemented by a backend that can have a CDN base (S3).
type cdnFronted interface {
	HasCDNBase() bool
}

// clientPresigner resolves s (through a Provider, to its active backend) to
// the Presigner whose URLs a client may be sent to; false when there is none.
func clientPresigner(s Store) (Presigner, bool) {
	behindCDN := false
	if p, ok := s.(*Provider); ok {
		s, behindCDN = p.current(), p.presignBehindCDN.Load()
	}
	ps, ok := s.(Presigner)
	if !ok {
		return nil, false
	}
	if c, ok := s.(cdnFronted); ok && c.HasCDNBase() && !behindCDN {
		return nil, false
	}
	return ps, true
}

// ErrReferenceObject is SourceURL's refusal: the object's bytes are a playlist
// or reference document (HLS, DASH, ffconcat, SDP, IMF), not media.
var ErrReferenceObject = errors.New("mediastore: object is a playlist or reference file, not media")

// SniffReference reads the first bytes of key through s and reports whether
// they are a playlist or reference document ffmpeg would pick by content —
// ffsafe.LooksLikeReferenceFile's check, for any backend. A read error is
// returned.
func SniffReference(ctx context.Context, s Store, key string) (bool, error) {
	f, err := s.Open(ctx, key)
	if err != nil {
		return false, err
	}
	defer f.Close()
	return ffsafe.SniffReference(f)
}

// SourceURL is SignedURL for handing to ffprobe or ffmpeg. "" (nil error) when
// the backend can't offload: the caller passes the local path, which ffsafe
// sniffs itself. Otherwise it first reads the object through the store and
// refuses a playlist or reference document with ErrReferenceObject.
//
// ffmpeg runs an http(s) input with the network stack enabled, and picks its
// demuxer from content. A DASH or HLS manifest stored under a media name
// (Movie.mkv) made ffprobe fetch every URL it lists — cloud metadata, internal
// admin endpoints — before the post-probe format check could refuse it, and it
// did so again on every scan, loudness pass and pre-encode. A read error is
// returned too: the caller must not hand ffmpeg a source it couldn't check.
func SourceURL(ctx context.Context, s Store, key string, ttl time.Duration) (string, error) {
	u, err := s.SignedURL(ctx, key, ttl)
	if err != nil || u == "" {
		return "", err
	}
	ref, err := SniffReference(ctx, s, key)
	if err != nil {
		return "", fmt.Errorf("mediastore: read source before probing: %w", err)
	}
	if ref {
		return "", ErrReferenceObject
	}
	return u, nil
}

// ObjectInfo identifies one stored object during a Walk: a Store key plus its
// size and modtime, so a caller (the scanner) can apply its mtime+size fast-skip
// without a second Stat.
type ObjectInfo struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// Lister is an optional Store capability: enumerating stored objects under a
// prefix. The scanner (file discovery) and static-ABR pre-encode (enumerating
// popular titles) use it. It's separate from Store because the serving /
// transcode / artwork read paths don't need it, and a backend that genuinely
// can't list shouldn't be forced to fake it.
type Lister interface {
	// Walk calls fn for every object under prefix, recursively, in unspecified
	// order. A non-nil error from fn (or context cancellation) stops the walk and
	// is returned. Keys yielded are in the same namespace Open/Stat accept, so a
	// yielded ObjectInfo.Key can be passed straight back to Open.
	Walk(ctx context.Context, prefix string, fn func(ObjectInfo) error) error
}

// Putter is an optional Store capability: writing derived artifacts back to the
// store — extracted cover art today, pre-encoded static-ABR segments later.
// Separate from Store because the read paths (serve / transcode / scan source)
// don't need it.
type Putter interface {
	// Put writes data at key, overwriting any existing object. For Local the key
	// is a filesystem path (parent directories are created); for S3 it maps to the
	// bucket object key.
	Put(ctx context.Context, key string, data []byte) error
}

// StreamPutter is an optional Store capability: writing an object from a
// reader, for content too large to buffer — downloaded podcast episodes. Like
// Put, a reader never sees a partial object at key.
type StreamPutter interface {
	// PutStream writes r's bytes at key, overwriting any existing object. size
	// is the byte count when known, -1 otherwise.
	PutStream(ctx context.Context, key string, r io.Reader, size int64) error
}

// Deleter is an optional Store capability: removing an object — a podcast
// episode retention drops. Deleting a key that doesn't exist is not an error.
type Deleter interface {
	Delete(ctx context.Context, key string) error
}

// PathMapping rewrites a key prefix. It's the content-addressing primitive for
// multi-site active/passive DR: a standby site resolves the primary's absolute
// FilePaths (carried verbatim in the replicated Postgres) against its own mount
// point. From and To are folders: a key strictly inside From — matched on whole
// path elements, so /media/a covers /media/a/x.mkv but not /media/ab/x.mkv or
// /media/a itself — has From replaced by To.
type PathMapping struct {
	From string
	To   string
}

// rewrite returns key with m applied, and whether m covers key. A trailing
// separator on either side is ignored; a From that is empty or a bare root
// covers nothing (a root mapping would capture every path on the server).
//
// Matching at a separator boundary, and never a key equal to From, is what
// keeps a mapping folder-to-folder even when it was stored before the settings
// page validated mappings: a literal prefix let From name one item's file and
// To any file on the server (its .env, say), and streaming the item then read
// that file.
func (m PathMapping) rewrite(key string) (string, bool) {
	from := strings.TrimRight(m.From, `/\`)
	if from == "" || (len(from) == 2 && from[1] == ':') {
		return "", false
	}
	if len(key) <= len(from) || !strings.HasPrefix(key, from) {
		return "", false
	}
	if c := key[len(from)]; c != '/' && c != '\\' {
		return "", false
	}
	return strings.TrimRight(m.To, `/\`) + key[len(from):], true
}

// Local serves bytes from the local filesystem; the key is an absolute path.
// This is the default backend and preserves the pre-abstraction behaviour.
//
// Remap is empty by default (identity — the local-disk default every install
// uses). At a multi-site secondary, set it so a replicated DB's primary-site
// paths resolve against the local mount; see PathMapping.
type Local struct {
	Remap []PathMapping
}

// resolve applies the first matching remap (see PathMapping), or returns key
// unchanged.
func (l Local) resolve(key string) string {
	for _, m := range l.Remap {
		if p, ok := m.rewrite(key); ok {
			return p
		}
	}
	return key
}

// ErrNotRegular is the refusal of a key that names something other than a
// regular file — a directory, device, FIFO or socket — directly or through a
// symbolic link: from Local.Open, Serve and StatFile for any of them, and from
// Local.Stat for all but a directory. It is an ErrNotFound, so handlers 404.
//
// A link planted in a library folder can point anywhere the server can read.
// Links to regular files stay allowed (debrid and rclone libraries are built
// from links that leave the library root); a link to /dev/zero, a FIFO (whose
// open blocks a request goroutine) or a directory is never media.
var ErrNotRegular = fmt.Errorf("%w (not a regular file)", ErrNotFound)

// Open implements Store. The key must resolve to a regular file (see
// ErrNotRegular); it is checked before the open, since opening a FIFO blocks,
// and again on the open handle.
func (l Local) Open(_ context.Context, key string) (io.ReadSeekCloser, error) {
	p := l.resolve(key)
	if _, err := regularStat(p); err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, ErrNotRegular
	}
	return f, nil
}

// Stat implements Store, following links. It answers for a regular file and
// for a directory (FileInfo.IsDir): the refresh-art sweep tells a deleted
// poster from an unmounted folder by statting the folder, and a podcast
// download must see a directory already holding its file name. Anything else
// (a device, FIFO or socket) is ErrNotRegular. Stat never opens the target;
// a caller that wants a file uses StatFile, and Open refuses a directory.
func (l Local) Stat(_ context.Context, key string) (FileInfo, error) {
	fi, err := os.Stat(l.resolve(key))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return FileInfo{}, ErrNotFound
		}
		return FileInfo{}, err
	}
	switch {
	case fi.IsDir():
		return FileInfo{ModTime: fi.ModTime(), IsDir: true}, nil
	case !fi.Mode().IsRegular():
		return FileInfo{}, ErrNotRegular
	}
	return FileInfo{Size: fi.Size(), ModTime: fi.ModTime()}, nil
}

// StatFile is s.Stat for a caller that wants a file: one about to read the
// bytes, or one that takes a hit to mean "the file is there". A key naming a
// directory is ErrNotRegular (an ErrNotFound), as a device or FIFO already is
// from Local.Stat.
func StatFile(ctx context.Context, s Store, key string) (FileInfo, error) {
	info, err := s.Stat(ctx, key)
	if err != nil {
		return FileInfo{}, err
	}
	if info.IsDir {
		return FileInfo{}, ErrNotRegular
	}
	return info, nil
}

// regularStat stats p, following links, and refuses a non-regular target.
func regularStat(p string) (fs.FileInfo, error) {
	fi, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, ErrNotRegular
	}
	return fi, nil
}

// IsSymlink reports whether key is a symbolic link on the local filesystem
// (its last element, the kind of entry a library walk finds), either in Local
// directly or as the active backend behind a Provider. false for object
// storage, which has no links, and when key can't be read.
func IsSymlink(s Store, key string) bool {
	l, ok := localBackend(s)
	if !ok {
		return false
	}
	fi, err := os.Lstat(l.resolve(key))
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// SignedURL implements Store. Local FS can't offload to a CDN, so it returns ""
// and the caller streams through the app.
func (l Local) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "", nil
}

// Walk implements Lister by walking the local directory tree rooted at prefix.
// Directories are descended but only files are yielded; the key is the file's
// path (the same value Open/Stat accept). Walk does not apply Remap — scanning
// happens at the primary site, where paths are already local.
func (l Local) Walk(ctx context.Context, prefix string, fn func(ObjectInfo) error) error {
	return filepath.WalkDir(prefix, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return fn(ObjectInfo{Key: path, Size: info.Size(), ModTime: info.ModTime()})
	})
}

// Put implements Putter, writing atomically (temp file + rename) so a crash or
// concurrent reader never sees a partial file. Parent directories are created.
// Honours Remap so a multi-site standby writes to its own mount.
func (l Local) Put(_ context.Context, key string, data []byte) error {
	p := l.resolve(key)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".mediastore-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, p); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// PutStream implements StreamPutter: Put's temp file + rename, copied from r
// instead of a buffer.
func (l Local) PutStream(ctx context.Context, key string, r io.Reader, _ int64) error {
	p := l.resolve(key)
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".mediastore-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, ctxReader{ctx: ctx, r: r}); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, p); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// Delete implements Deleter. A missing file is not an error.
func (l Local) Delete(_ context.Context, key string) error {
	if err := os.Remove(l.resolve(key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ctxReader stops a copy when ctx is cancelled, so a cancelled PutStream from
// a slow source doesn't run to the end.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Serve writes the media identified by key to w, honouring HTTP Range,
// If-Modified-Since, and content-type sniffing (via name's extension) — the same
// semantics as http.ServeFile. If the store can presign (object storage), it
// 302-redirects the client to the presigned URL and takes the bytes off the app
// tier; otherwise it streams through the app via http.ServeContent. It never
// redirects to a CDN base URL (see ClientURL). Only a regular file streams: a
// directory, device or FIFO is ErrNotRegular before anything opens it.
//
// name is used only for content-type detection and should be the basename of the
// key. ttl bounds the presigned URL's validity when offloading. A ttl <= 0
// never offloads: the bytes stream through the app, so every Range request
// comes back to the caller's per-request checks (the bucket checks a presigned
// URL, not this server, for as long as it is valid).
//
// The caller is responsible for any auth/ACL checks and for response headers it
// wants set before calling (Content-Disposition, write-deadline reset, etc.).
// A redirect is always sent with Cache-Control: no-store and without an ETag,
// whatever the caller set for the bytes: its target expires with ttl, and a
// cached redirect would send a browser or shared cache to a URL the bucket has
// started to refuse.
//
// An error means that nothing has been written yet.
func Serve(w http.ResponseWriter, r *http.Request, store Store, key, name string, ttl time.Duration) error {
	return ServeWithLinkCheck(w, r, store, key, name, ttl, nil)
}

// ServeWithLinkCheck is Serve with check run on a local file that it opened
// through a symbolic link (see LinkCheck), before any byte is written. A nil
// check serves as Serve does.
func ServeWithLinkCheck(w http.ResponseWriter, r *http.Request, store Store, key, name string, ttl time.Duration, check LinkCheck) error {
	if ttl > 0 {
		if signed, err := ClientURL(r.Context(), store, key, ttl); err == nil && signed != "" {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Del("ETag")
			http.Redirect(w, r, signed, http.StatusFound)
			return nil
		}
	}

	// A directory, device or FIFO is refused here, before anything opens it
	// (ErrNotRegular, an ErrNotFound); Local.Open checks again.
	info, err := StatFile(r.Context(), store, key)
	if err != nil {
		return err
	}
	f, err := store.Open(r.Context(), key)
	if err != nil {
		return err
	}
	defer f.Close()

	if check != nil {
		if err := checkLinked(r.Context(), store, key, f, check); err != nil {
			return err
		}
	}

	if p, ok := f.(Preparer); ok && r.Method != http.MethodHead {
		if err := p.Prepare(r.Header.Get("Range")); err != nil {
			return err
		}
	}

	http.ServeContent(w, r, name, info.ModTime, f)
	return nil
}
