// Package lean shows a Go function that is checked two ways:
// normal Go tests (sum_test.go) and a Lean proof (proof/Sum.lean).
package lean

// SumTo returns 0 + 1 + 2 + ... + n, using Gauss's formula n*(n+1)/2.
// For n <= 0 it returns 0.
//
// proof/Sum.lean proves that this formula gives the same answer as
// adding the numbers one by one, for every n.
func SumTo(n int) int {
	if n <= 0 {
		return 0
	}
	return n * (n + 1) / 2
}
