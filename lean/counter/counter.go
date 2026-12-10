// Package counter is a goroutine-safe counter whose locking is modelled
// and proved correct in proof/Counter.lean.
package counter

import "sync"

// Counter can be incremented from many goroutines at once.
type Counter struct {
	mu sync.Mutex
	n  int
}

// Inc adds 1. The steps match the Lean model one to one:
// idle -> locked -> read -> wrote -> done.
func (c *Counter) Inc() {
	c.mu.Lock()   // idle   -> locked
	v := c.n      // locked -> read
	c.n = v + 1   // read   -> wrote
	c.mu.Unlock() // wrote  -> done
}

// Value returns the current count.
func (c *Counter) Value() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}
