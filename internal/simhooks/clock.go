package simhooks

import (
	"sync"
	"time"
)

// DefaultStartTime is the default deterministic epoch used when a zero start
// time is provided to VirtualClock or DeterministicExecutor.
var DefaultStartTime = time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

// VirtualClock is a thread-safe deterministic clock for simulations and tests.
type VirtualClock struct {
	mu  sync.RWMutex
	now time.Time
}

// NewVirtualClock constructs a VirtualClock initialized at start (UTC).
// If start is zero, DefaultStartTime is used.
func NewVirtualClock(start time.Time) *VirtualClock {
	if start.IsZero() {
		start = DefaultStartTime
	}
	return &VirtualClock{
		now: start.UTC(),
	}
}

// Now returns the current virtual time in UTC.
func (c *VirtualClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Advance moves the virtual clock forward (or backward if negative) by d and
// returns the updated UTC timestamp.
func (c *VirtualClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d).UTC()
	return c.now
}

// Set updates the virtual clock to t (UTC).
func (c *VirtualClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}
