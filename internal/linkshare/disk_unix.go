//go:build !windows

package linkshare

import "golang.org/x/sys/unix"

// diskSpace is how much is free on a folder's disk, and how big that is.
func diskSpace(dir string) (free, total int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	block := int64(st.Bsize)                                       //nolint:unconvert // its type differs between systems
	return int64(st.Bavail) * block, int64(st.Blocks) * block, nil //nolint:gosec,unconvert // G115: disks are smaller than that
}
