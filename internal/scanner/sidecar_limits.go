package scanner

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/onscreen/onscreen/internal/mediastore"
)

// Size caps for the sidecar files a scan reads next to the media (.lrc
// lyrics, cover/folder art). Library folders hold whatever a release, a
// download client or another user put there, so a multi-GB "cover.jpg" or
// "track.lrc" must not be read whole: it would run the server out of memory
// on every full scan for as long as the file stays on disk. Vars so tests
// can lower them.
var (
	// maxLRCSidecarBytes: a long synced lyric file is tens of KB.
	maxLRCSidecarBytes int64 = 1 << 20
	// maxSidecarArtBytes matches the artwork package's decode cap
	// (artwork.maxArtworkBytes): art past it would be refused there anyway.
	maxSidecarArtBytes int64 = 64 << 20
)

// errSidecarTooLarge is returned for a sidecar past its cap.
var errSidecarTooLarge = errors.New("sidecar file is over its size limit")

// readCapped reads all of r, failing with errSidecarTooLarge once it has
// more than limit bytes (it never buffers more than limit+1).
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errSidecarTooLarge
	}
	return data, nil
}

// errSidecarOutsideLibrary is returned for a sidecar reached through a
// symbolic link that resolves outside the library (see readSidecarFile).
var errSidecarOutsideLibrary = errors.New("sidecar file links outside the library")

// readSidecarFile reads a regular file of at most limit bytes. Anything
// else (a directory, a FIFO that would block the open, a device) or a file
// past the cap is an error, and a file past the cap is logged so an operator
// can find it.
//
// roots are the library's roots. A sidecar reached through a symbolic link
// is read only when the link resolves inside them or LIBRARY_LINK_ROOTS
// (mediastore.WithinRoots): a planted Track.lrc → the server's .env was
// stored as the track's lyrics, which the lyrics API hands to every viewer
// of the library, and a folder.jpg link was copied into a poster the
// artwork route serves.
func readSidecarFile(path string, limit int64, roots []string) ([]byte, error) {
	if !mediastore.WithinRoots(path, roots) {
		slog.Warn("scanner: skipping a sidecar file that links outside the library", "path", path)
		return nil, errSidecarOutsideLibrary
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	if fi.Size() > limit {
		slog.Warn("scanner: skipping oversized sidecar file", "path", path, "size", fi.Size(), "limit", limit)
		return nil, errSidecarTooLarge
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := readCapped(f, limit) // the file may have grown since the stat
	if errors.Is(err, errSidecarTooLarge) {
		slog.Warn("scanner: skipping oversized sidecar file", "path", path, "limit", limit)
	}
	return data, err
}
