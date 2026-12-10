package counter

import (
	"sync"
	"testing"
)

// Many goroutines incrementing at once must not lose updates.
// Run with -race so Go's race detector also watches the memory accesses.
func TestConcurrentInc(t *testing.T) {
	const goroutines, perG = 50, 1000
	var c Counter
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for range perG {
				c.Inc()
			}
		})
	}
	wg.Wait()
	if got, want := c.Value(), goroutines*perG; got != want {
		t.Fatalf("Value() = %d, want %d (lost %d updates)", got, want, want-got)
	}
}
