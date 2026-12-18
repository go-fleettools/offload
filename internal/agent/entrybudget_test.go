package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// deepChain makes dir/d/d/d/... depth levels deep, one os.Root per level (a
// path-based MkdirAll would meet the path length limit of the system).
func deepChain(t *testing.T, dir string, depth int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < depth; i++ {
		if err := r.Mkdir("d", 0o755); err != nil {
			t.Fatal(err)
		}
		nr, err := r.OpenRoot("d")
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		r = nr
	}
	r.Close()
}

// stepClock replaces the clock of the walks inside one entry by one that moves
// step at every reading, so a walk is stopped after a known number of steps
// whatever the speed of the machine. The returned counter is the readings.
func stepClock(t *testing.T, step time.Duration) *int {
	t.Helper()
	n := new(int)
	start := time.Now()
	old := budgetNow
	budgetNow = func() time.Time { *n++; return start.Add(time.Duration(*n) * step) }
	t.Cleanup(func() { budgetNow = old })
	return n
}

// The time budget of the pressure trim bounds the work inside ONE entry, not
// only the number of entries (offload#30): a deep chain is cut after about as
// many directories as the budget allows, reported, and left whole.
func TestPressureTrimBudgetBoundsTheWalkOfOneEntry(t *testing.T) {
	base := t.TempDir()
	entry := filepath.Join(base, "gocache", "aa", "01-d")
	deepChain(t, entry, 500)
	old := pressureBudget
	pressureBudget = 100 * time.Millisecond
	defer func() { pressureBudget = old }()
	n := stepClock(t, time.Millisecond)

	err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40)
	if !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget: the budget ran out inside the entry", err)
	}
	if *n > 110 {
		t.Fatalf("%d clock readings: the walk went on far past its budget of 100", *n)
	}
	if _, serr := os.Lstat(entry); serr != nil {
		t.Fatalf("the entry cut by the budget was not left whole: %v", serr)
	}
}

// With time to spare the same chain is removed, so the cut above is the budget's.
func TestPressureTrimRemovesADeepEntryWithTimeToSpare(t *testing.T) {
	base := t.TempDir()
	entry := filepath.Join(base, "gocache", "aa", "01-d")
	deepChain(t, entry, 500)
	if err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40); err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Lstat(entry); serr == nil {
		t.Fatal("the deep entry was not removed")
	}
}

// removeWritable (the module cache, fuzz cache and run directory removal) has
// the same bound: a deep chain is cut, reported, and left whole.
func TestRemoveWritableBudgetBoundsTheWalkOfOneTree(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "t")
	deepChain(t, tree, 250)
	old := removeBudget
	removeBudget = 100 * time.Millisecond
	defer func() { removeBudget = old }()
	n := stepClock(t, time.Millisecond)

	err := removeWritable(tree)
	if !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget", err)
	}
	if *n > 110 {
		t.Fatalf("%d clock readings: the walk went on far past its budget of 100", *n)
	}
	if _, serr := os.Lstat(tree); serr != nil {
		t.Fatalf("the tree cut by the budget was not left whole: %v", serr)
	}
}

func TestRemoveWritableRemovesADeepTreeWithTimeToSpare(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "t")
	deepChain(t, tree, 120)
	if err := removeWritable(tree); err != nil {
		t.Fatal(err)
	}
	if _, serr := os.Lstat(tree); serr == nil {
		t.Fatal("the deep tree was not removed")
	}
}
