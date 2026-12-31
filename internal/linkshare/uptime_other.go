//go:build !linux

package linkshare

import "time"

// uptime goes on evenly when the clock is set.
func uptime() time.Duration { return time.Since(started) }
