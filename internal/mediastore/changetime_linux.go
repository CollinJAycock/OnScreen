//go:build linux

package mediastore

import (
	"io/fs"
	"syscall"
	"time"
)

// changeTime is fi's ctime, or its mtime when that is later (a filesystem
// that doesn't keep ctime).
func changeTime(fi fs.FileInfo) time.Time {
	t := fi.ModTime()
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if c := time.Unix(st.Ctim.Unix()); c.After(t) {
			t = c
		}
	}
	return t
}
