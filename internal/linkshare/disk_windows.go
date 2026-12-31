package linkshare

import "golang.org/x/sys/windows"

// diskSpace is how much is free on a folder's disk, and how big that is.
func diskSpace(dir string) (free, total int64, err error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, err
	}
	var avail, size, all uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &size, &all); err != nil {
		return 0, 0, err
	}
	return int64(avail), int64(size), nil //nolint:gosec // G115: disks are smaller than that
}
