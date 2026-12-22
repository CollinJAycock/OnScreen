//go:build windows

package mediastore

import (
	"io/fs"
	"syscall"
	"time"
)

// changeTime is the later of fi's creation and last-write times: a link's
// own timestamps, set when it is made.
func changeTime(fi fs.FileInfo) time.Time {
	t := fi.ModTime()
	if d, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		if c := time.Unix(0, d.CreationTime.Nanoseconds()); c.After(t) {
			t = c
		}
	}
	return t
}
