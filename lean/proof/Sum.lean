/-
  Lean model of `SumTo` from ../sum.go.

  `lean proof/Sum.lean`        checks the proofs (no output = all good)
  `lean --run proof/Sum.lean`  prints test cases that sum_test.go compares with Go
-/

/-- The obvious way: add the numbers one by one. This is the "spec". -/
def sumLoop : Nat → Nat                -- a function from natural numbers (0, 1, 2, ...) to natural numbers
  | 0     => 0                         -- case n = 0: the sum of nothing is 0
  | n + 1 => sumLoop n + (n + 1)       -- case n+1: sum up to n, then add n+1 (recursion instead of a for loop)

/-- The fast way, the same formula the Go code uses. -/
def sumFormula (n : Nat) : Nat := n * (n + 1) / 2   -- Gauss's formula; `/` on Nat rounds down, like Go's int division

/-- Key fact: twice the loop sum is n * (n + 1), for every n. -/
theorem two_mul_sumLoop (n : Nat) : 2 * sumLoop n = n * (n + 1) := by  -- the claim; `by` starts the proof
  induction n with                     -- proof by induction: prove it for 0, then "if true for k, true for k+1"
  | zero => rfl                        -- n = 0: both sides compute to 0, so they are equal by calculation (rfl)
  | succ k ih =>                       -- n = k+1; `ih` is the assumption 2 * sumLoop k = k * (k + 1)
    simp only [sumLoop]                -- unfold one step: sumLoop (k+1) becomes sumLoop k + (k+1)
    grind                              -- automatic algebra: uses ih to finish 2*(s + k+1) = (k+1)*(k+2)

/-- The formula is correct: it equals the loop for every n, not just the ones we test. -/
theorem sumFormula_eq_sumLoop (n : Nat) : sumFormula n = sumLoop n := by  -- the main claim
  unfold sumFormula                    -- replace sumFormula n with its definition, n * (n + 1) / 2
  rw [← two_mul_sumLoop]               -- rewrite n * (n + 1) as 2 * sumLoop n, using the theorem above
  omega                                -- arithmetic solver: (2 * x) / 2 = x, done

-- Quick sanity checks, run when the file is checked.
#guard sumLoop 0 == 0                  -- fails the file check if this is false
#guard sumLoop 10 == 55                -- 1 + 2 + ... + 10 = 55
#guard sumFormula 100 == 5050          -- the famous Gauss example

/-- Print "n result" lines from the proven spec, for the Go test to compare. -/
def main : IO Unit := do               -- entry point for `lean --run`; IO means it may print
  for n in [0, 1, 2, 3, 10, 100, 1000, 12345, 99999] do  -- a fixed list of inputs
    IO.println s!"{n} {sumLoop n}"     -- print e.g. "10 55"; s!"..." is string interpolation
