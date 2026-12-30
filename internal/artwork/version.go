package artwork

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"

	"github.com/onscreen/onscreen/internal/mediastore"
)

// Version names the state of a picture, at one size. It is another one as soon as there is
// another file at the path, also if that has an older date: a copied file keeps the date of its
// original. It says nothing about the path, so it can be sent to a client.
func Version(path string, file mediastore.FileInfo, width, height int) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%dx%d|%d|%d|%s", width, height, file.Size, file.ModTime.UnixNano(), path))
	return hex.EncodeToString(sum[:16])
}

// versionText, followed by the Version of what it was made from, is the comment at the start of
// each picture in the cache.
const versionText = "OnScreen resized "

// sendCached sends what the cache has at a path, if that was made from this version of the
// picture. It reports whether it did.
func sendCached(w io.Writer, cachePath, version string) (sent bool, err error) {
	f, err := os.Open(cachePath)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	start := withComment([]byte{0xFF, 0xD8}, versionText+version)
	head := make([]byte, len(start))
	if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head, start) {
		return false, nil
	}
	if _, err := w.Write(head); err != nil {
		return true, err
	}
	_, err = io.Copy(w, f)
	return true, err
}
