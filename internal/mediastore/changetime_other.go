//go:build !linux && !windows

package mediastore

import (
	"io/fs"
	"time"
)

// changeTime is fi's mtime: a link's own timestamp, set when it is made.
func changeTime(fi fs.FileInfo) time.Time {
	return fi.ModTime()
}
