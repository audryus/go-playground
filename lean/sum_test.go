package lean

import (
	"bufio"
	"bytes"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
)

// Plain Go test: a few hand-picked cases.
func TestSumTo(t *testing.T) {
	cases := []struct{ n, want int }{
		{-5, 0},
		{0, 0},
		{1, 1},
		{4, 10},
		{10, 55},
		{100, 5050},
	}
	for _, c := range cases {
		if got := SumTo(c.n); got != c.want {
			t.Errorf("SumTo(%d) = %d, want %d", c.n, got, c.want)
		}
	}
}

// TestSumToMatchesLean runs the Lean model (proof/Sum.lean) and checks that
// the Go function gives the same answers. It first makes Lean check the
// proofs, so a broken proof fails this test too. Skipped if Lean is missing.
func TestSumToMatchesLean(t *testing.T) {
	leanBin := findLean(t)
	file := filepath.Join("proof", "Sum.lean")

	if out, err := exec.Command(leanBin, file).CombinedOutput(); err != nil {
		t.Fatalf("Lean proof check failed: %v\n%s", err, out)
	}

	out, err := exec.Command(leanBin, "--run", file).Output()
	if err != nil {
		t.Fatalf("running Lean model: %v", err)
	}

	sc := bufio.NewScanner(bytes.NewReader(out))
	count := 0
	for sc.Scan() {
		var n, want int
		if _, err := fmt.Sscan(sc.Text(), &n, &want); err != nil {
			t.Fatalf("bad line from Lean %q: %v", sc.Text(), err)
		}
		if got := SumTo(n); got != want {
			t.Errorf("SumTo(%d) = %d, Lean says %d", n, got, want)
		}
		count++
	}
	if count == 0 {
		t.Fatal("Lean printed no test cases")
	}
}

func findLean(t *testing.T) string {
	p, err := exec.LookPath("lean")
	if err != nil {
		t.Skip("lean not installed (mise use -g lean@latest)")
	}
	return p
}
