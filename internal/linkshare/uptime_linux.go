package linkshare

import (
	"time"

	"golang.org/x/sys/unix"
)

// uptime is how long this computer has been running, also while it slept. Setting the
// clock doesn't change it.
func uptime() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return time.Since(started)
	}
	return time.Duration(ts.Nano())
}
