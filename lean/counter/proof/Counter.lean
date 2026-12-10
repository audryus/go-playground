/-
  Concurrency model of `Counter.Inc` from ../counter.go.

  Go's `Inc` does:  Lock  ->  v := c.n  ->  c.n = v + 1  ->  Unlock
  Each arrow is a point where the scheduler may switch to another goroutine.
  We model every thread as a small state machine and let Lean consider
  EVERY possible interleaving of the threads.

  Proved below:
    1. with the mutex: never two threads inside the critical section
    2. with the mutex: when all threads finish, counter = number of threads (no lost update)
    3. with the mutex: no deadlock (every unfinished state can make progress)
    4. WITHOUT the mutex: an interleaving exists that loses an update (counter = 1 after 2 increments)
-/

/-- Where a thread is inside `Inc` (its "program counter"). -/
inductive PC where                     -- a type with exactly these five values, like a Go enum
  | idle                               -- has not started Inc yet
  | locked                             -- holds the mutex, has not read yet
  | read                               -- has read c.n into its local v
  | wrote                              -- has written v + 1, still holds the mutex
  | done                               -- has unlocked and returned
  deriving DecidableEq, Repr           -- let Lean compare PCs with == and print them

/-- The whole system at one instant: shared memory plus every thread's local state. -/
structure State where                  -- like a Go struct
  counter : Nat                        -- the shared c.n
  lock    : Option Nat                 -- which thread holds the mutex (none = unlocked)
  pcs     : List PC                    -- pcs[i] = where thread i is
  tmps    : List Nat                   -- tmps[i] = thread i's local variable v
  deriving DecidableEq, Repr           -- allows ==, so states can be put in a "seen" list

/-- Starting state: `n` threads, nobody started, counter 0, mutex free. -/
def init (n : Nat) : State :=          -- n = how many goroutines call Inc once
  { counter := 0,                      -- c.n starts at 0
    lock := none,                      -- mutex unlocked
    pcs := List.replicate n .idle,     -- every thread idle
    tmps := List.replicate n 0 }       -- every local v = 0

/-- One step of thread `i`, WITH the mutex. Returns [] if it cannot move. -/
def safeStep (s : State) (i : Nat) : List State :=
  match s.pcs[i]?, s.tmps[i]? with     -- look up thread i's PC and local v
  | some .idle, _ =>                   -- thread wants to call mu.Lock()
    if s.lock = none                   -- it only gets the mutex when it is free...
    then [{ s with lock := some i, pcs := s.pcs.set i .locked }]  -- ...take it
    else []                            -- ...otherwise it blocks (no step)
  | some .locked, _ =>                 -- v := c.n
    [{ s with tmps := s.tmps.set i s.counter, pcs := s.pcs.set i .read }]
  | some .read, some v =>              -- c.n = v + 1
    [{ s with counter := v + 1, pcs := s.pcs.set i .wrote }]
  | some .wrote, _ =>                  -- mu.Unlock()
    [{ s with lock := none, pcs := s.pcs.set i .done }]
  | _, _ => []                         -- done (or no such thread): nothing to do

/-- One step of thread `i`, WITHOUT a mutex (the buggy version). -/
def unsafeStep (s : State) (i : Nat) : List State :=
  match s.pcs[i]?, s.tmps[i]? with     -- look up thread i's PC and local v
  | some .idle, _ =>                   -- v := c.n  (no lock first!)
    [{ s with tmps := s.tmps.set i s.counter, pcs := s.pcs.set i .read }]
  | some .read, some v =>              -- c.n = v + 1
    [{ s with counter := v + 1, pcs := s.pcs.set i .done }]
  | _, _ => []                         -- finished: nothing to do

/-- All states reachable in ONE step: any thread may be the one the scheduler runs. -/
def step (thread : State → Nat → List State) (s : State) : List State :=
  (List.range s.pcs.length).flatMap (thread s)  -- try thread 0, 1, ..., n-1 and collect results

/-- "s can be reached from `start` by some sequence of steps" (some interleaving). -/
inductive Reachable (next : State → List State) (start : State) : State → Prop where
  | start : Reachable next start start  -- the start state is reachable (zero steps)
  | next {s t : State} :                -- if s is reachable and t is one step from s...
      Reachable next start s → t ∈ next s → Reachable next start t  -- ...then t is reachable

/-- Explore states breadth-first. `seen` = found so far, `todo` = still to expand. -/
def explore (next : State → List State) : Nat → List State → List State → List State
  | 0, seen, _ => seen                 -- out of fuel: stop (the proofs check we were not cut short)
  | _ + 1, seen, [] => seen            -- nothing left to expand: we found everything
  | fuel + 1, seen, s :: todo =>       -- expand the next state s
    let new := (next s).filter (fun t => !seen.contains t)  -- its successors we have not seen yet
    explore next fuel (seen ++ new) (todo ++ new)           -- remember them and expand them later

/-- The key lemma (how a model checker's result becomes a real proof):
    if a list R contains the start, is closed under steps, and every state in it
    satisfies `P`, then EVERY reachable state satisfies `P`. -/
theorem all_reachable (next : State → List State) (start : State) (R : List State)
    (P : State → Prop)                                   -- the property we want
    (hstart : start ∈ R)                                 -- R contains the start state
    (hclosed : ∀ s ∈ R, ∀ t ∈ next s, t ∈ R)             -- no step leaves R
    (hP : ∀ s ∈ R, P s) :                                -- P holds everywhere in R
    ∀ s, Reachable next start s → P s := by              -- conclusion
  intro s hs                           -- take any reachable state s
  apply hP                             -- enough to show s ∈ R
  induction hs with                    -- induction on the path that reaches s
  | start => exact hstart              -- zero steps: s is the start, which is in R
  | next _ hmem ih => exact hclosed _ ih _ hmem  -- one more step from a state in R stays in R

/-- Is thread state `p` inside the critical section (holding the mutex)? -/
def inCritical (p : PC) : Bool :=
  p == .locked || p == .read || p == .wrote  -- between Lock and Unlock

/-- Have all threads returned from Inc? -/
def allDone (s : State) : Bool := s.pcs.all (· == .done)  -- every pc is done

-- ===== With the mutex, 3 goroutines =====

def N := 3                             -- number of goroutines in the model
def safeNext := step safeStep          -- the scheduler for the mutex version
def safeStates := explore safeNext 1000 [init N] [init N]  -- every state the system can reach

/-- 1. Mutual exclusion: in every reachable state, at most one thread is in the critical section. -/
theorem mutual_exclusion :
    ∀ s, Reachable safeNext (init N) s → (s.pcs.filter inCritical).length ≤ 1 := by
  apply all_reachable _ _ safeStates   -- reduce to checking the explored list
  all_goals decide +kernel             -- Lean's kernel checks every state in the list

/-- 2. No lost update: whenever all threads are done, counter = N. -/
theorem no_lost_update :
    ∀ s, Reachable safeNext (init N) s → allDone s = true → s.counter = N := by
  apply all_reachable _ _ safeStates   -- same trick
  all_goals decide +kernel             -- checked for every interleaving

/-- 3. No deadlock: every reachable state is either finished or can take a step. -/
theorem no_deadlock :
    ∀ s, Reachable safeNext (init N) s → allDone s = true ∨ safeNext s ≠ [] := by
  apply all_reachable _ _ safeStates   -- same trick
  all_goals decide +kernel             -- checked for every interleaving

-- ===== Without the mutex, 2 goroutines: the classic race =====

def unsafeNext := step unsafeStep      -- the scheduler for the buggy version

/-- 4. Lost update: there IS an interleaving where 2 increments leave counter = 1.
    The interleaving: t0 reads 0, t1 reads 0, t0 writes 1, t1 writes 1. -/
theorem lost_update :
    Reachable unsafeNext (init 2) ⟨1, none, [.done, .done], [0, 0]⟩ :=  -- final state: counter 1, both done
  .next (s := ⟨1, none, [.done, .read], [0, 0]⟩)       -- before: t0 wrote 1, t1 about to write
    (.next (s := ⟨0, none, [.read, .read], [0, 0]⟩)    -- before: both have read 0
      (.next (s := ⟨0, none, [.read, .idle], [0, 0]⟩)  -- before: t0 has read 0
        (.next .start (by decide))                     -- step 1: t0 reads c.n = 0
        (by decide))                                   -- step 2: t1 reads c.n = 0
      (by decide))                                     -- step 3: t0 writes 0 + 1
    (by decide)                                        -- step 4: t1 writes 0 + 1 (t0's update lost)
