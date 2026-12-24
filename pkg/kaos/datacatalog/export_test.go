package datacatalog

import "time"

// SetClock replaces the cache's clock; for tests.
func (c *Cache) SetClock(now func() time.Time) { c.now = now }

// SetClock replaces the clock failures are remembered by; for tests.
func (s *Sizes) SetClock(now func() time.Time) { s.now = now }

// SetTimeout replaces the time limit of one computation; for tests.
func (s *Sizes) SetTimeout(d time.Duration) { s.timeout = d }

// Wait returns when no computation is running or waiting; for tests.
func (s *Sizes) Wait() { s.wg.Wait() }
