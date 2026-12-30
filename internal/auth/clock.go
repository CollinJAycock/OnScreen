package auth

import (
	"sync"
	"time"
)

// Clock is the time an outpost's tokens go by (docs/outposts-design.md, section 4).
// It starts at the system's time and goes by how long the program has been running
// after that, so it doesn't jump when the system's clock is put right. Small boxes
// often start with an old date and correct it, by weeks if need be, once they have
// internet: tokens made before would end at once, in the middle of a film, or not be
// valid yet.
type Clock struct {
	start time.Time
	wall  func() time.Time     // the system's clock
	run   func() time.Duration // since start; never jumps

	mu   sync.Mutex
	seen time.Duration // how much of the difference Settled was told about
}

// NewClock starts one.
func NewClock() *Clock {
	start := time.Now()
	return newClock(func() time.Time { return time.Now().Round(0) }, func() time.Duration { return time.Since(start) })
}

func newClock(wall func() time.Time, run func() time.Duration) *Clock {
	return &Clock{start: wall(), wall: wall, run: run}
}

// Now is the time that doesn't jump.
func (c *Clock) Now() time.Time { return c.start.Add(c.run()) }

// smallJump is what a difference between the two clocks has to exceed to count.
const smallJump = time.Minute

// Jump returns how far the system's clock was moved since the last Settled, 0 for not
// at all: forward is positive. at is what it would show now without that.
func (c *Clock) Jump() (by time.Duration, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wall := c.wall()
	by = wall.Sub(c.Now()) - c.seen
	if by.Abs() < smallJump {
		return 0, wall
	}
	return by, wall.Add(-by)
}

// Settled says that what depends on a jump has been put right.
func (c *Clock) Settled(by time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen += by
}

// Running is how long the program has been running.
func (c *Clock) Running() time.Duration { return c.run() }

// JumpedClock is a clock whose system clock was just put right by that much, for
// tests.
func JumpedClock(by time.Duration) *Clock {
	c := NewClock()
	c.start = c.start.Add(-by)
	return c
}
