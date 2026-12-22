package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/onscreen/onscreen/internal/mediastore"
)

// sampleSize is the number of bytes read from the start, middle, and end of a
// file to compute a fast partial hash. 4 MiB per region gives a 12 MiB read
// regardless of file size, making hashing of large media files sub-second
// while still being collision-resistant enough for move detection (ADR-011).
const sampleSize = 4 * 1024 * 1024 // 4 MiB

// fileInfo caches mtime + size to avoid recomputing hashes unnecessarily (ADR-011).
type fileInfo struct {
	mtime time.Time
	size  int64
	hash  string
}

const maxHashCacheEntries = 50000

var (
	hashCacheMu  sync.Mutex
	hashCache    = map[string]fileInfo{} // current generation
	hashCacheOld = map[string]fileInfo{} // previous generation (read-only, evicted next overflow)
)

// HashFile computes a fast partial hash of a local file. It is a thin wrapper
// over HashFileStore using the local-filesystem backend, kept for callers (and
// tests) that already hold an os.FileInfo.
func HashFile(ctx context.Context, path string, info os.FileInfo) (*string, error) {
	return HashFileStore(ctx, mediastore.Local{}, path, info.Size(), info.ModTime())
}

// HashFileStore computes a fast partial hash of the file at path, reading its
// bytes through the given media store (so the source may live in object storage).
// Samples the beginning, middle, and end plus the size; the result is cached
// keyed by (path, mtime, size) so re-scanning an unchanged file is free.
//
// For a path that is a symbolic link the cache key is the file the link
// resolves to, not the link: a link re-pointed at another file with the same
// size and mtime would otherwise get the old file's hash, and the scan would
// keep the old file's probe data for it.
func HashFileStore(ctx context.Context, store mediastore.Store, path string, size int64, modTime time.Time) (*string, error) {
	key := path
	if target, ok := mediastore.LinkTarget(store, path); ok {
		key = target
	}
	hashCacheMu.Lock()
	if cached, ok := hashCache[key]; ok {
		if cached.mtime.Equal(modTime) && cached.size == size {
			hashCacheMu.Unlock()
			s := cached.hash
			return &s, nil
		}
	} else if cached, ok := hashCacheOld[key]; ok {
		if cached.mtime.Equal(modTime) && cached.size == size {
			// Promote from old generation so it survives the next eviction.
			hashCache[key] = cached
			hashCacheMu.Unlock()
			s := cached.hash
			return &s, nil
		}
	}
	hashCacheMu.Unlock()

	// A link's target is read at its resolved on-disk path (no remap: it
	// is one already), so the bytes hashed are the file the cache key names
	// even if the link is re-pointed meanwhile.
	src := store
	if key != path {
		src = mediastore.Local{}
	}
	hash, err := computeHash(ctx, src, key, size)
	if err != nil {
		return nil, err
	}

	hashCacheMu.Lock()
	if len(hashCache) >= maxHashCacheEntries {
		// Rotate: current becomes old (read-only), old is discarded.
		hashCacheOld = hashCache
		hashCache = make(map[string]fileInfo, maxHashCacheEntries/2)
	}
	hashCache[key] = fileInfo{
		mtime: modTime,
		size:  size,
		hash:  hash,
	}
	hashCacheMu.Unlock()

	return &hash, nil
}

// computeHash reads up to sampleSize bytes from three regions of the file
// (start, middle, end) and hashes them together with the file size.
// For files smaller than 3×sampleSize the entire file is hashed.
func computeHash(ctx context.Context, store mediastore.Store, path string, size int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("hash cancelled: %w", err)
	}

	f, err := store.Open(ctx, path)
	if err != nil {
		return "", fmt.Errorf("open for hash: %w", err)
	}
	defer f.Close()
	return HashReader(ctx, f, size)
}

// HashReader computes the partial content hash HashFileStore records
// (media_files.file_hash) from f, a file of size bytes, reading from its
// start. The stream route uses it to check, on the handle it is about to
// serve, that a file reached through a link is still the one the scan
// probed.
func HashReader(ctx context.Context, f io.ReadSeeker, size int64) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("hash cancelled: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("seek for hash: %w", err)
	}

	h := sha256.New()

	// Mix in the file size so that truncated files produce different hashes.
	var sizeBuf [8]byte
	binary.LittleEndian.PutUint64(sizeBuf[:], uint64(size))
	h.Write(sizeBuf[:])

	if size <= int64(3*sampleSize) {
		// Small file: hash the whole thing.
		if _, err := io.Copy(h, f); err != nil {
			return "", fmt.Errorf("read for hash: %w", err)
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}

	// Large file: sample start, middle, and end.
	regions := []int64{
		0,
		size/2 - int64(sampleSize)/2,
		size - int64(sampleSize),
	}

	buf := make([]byte, sampleSize)
	for _, offset := range regions {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("hash cancelled: %w", err)
		}
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return "", fmt.Errorf("seek for hash: %w", err)
		}
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			return "", fmt.Errorf("read for hash: %w", err)
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}
