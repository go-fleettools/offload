package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

// A directory that cannot be opened is skipped, and its siblings are still made
// writable: one refusal must not stop the preparation of the rest of the entry.
func TestMakeTreeWritableSkipsADirectoryItCannotOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission bits are not enforced on windows")
	}
	dir := t.TempDir()
	for _, p := range []string{"bad/inner", "good/inner"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	good := filepath.Join(dir, "good")
	if err := os.Chmod(good, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(good, 0o700) })
	badInner := filepath.Join(dir, "bad", "inner")
	if err := os.Chmod(badInner, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(badInner, 0o700) })

	prev := openSubRoot
	openSubRoot = func(r *os.Root, name string) (*os.Root, error) {
		if name == "bad" {
			// A usable root beside the error, so that a walk which ignored
			// the error would go on into bad and show it by an assertion.
			sr, err := prev(r, name)
			if err == nil {
				t.Cleanup(func() { sr.Close() })
			}
			return sr, errors.New("refused")
		}
		return prev(r, name)
	}
	t.Cleanup(func() { openSubRoot = prev })

	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := makeTreeWritable(r, ".", time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("makeTreeWritable = %v, want nil: a directory it cannot open is skipped", err)
	}
	fi, err := os.Stat(good)
	if err != nil {
		t.Fatal(err)
	}
	if bi, err := os.Stat(badInner); err != nil || bi.Mode().Perm() != 0o500 {
		t.Errorf("bad/inner = %v, %v: the walk went on into a directory it could not open", bi, err)
	}
	if fi.Mode().Perm()&0o200 == 0 {
		t.Errorf("good is %v: the sibling of the unopenable directory was not made writable", fi.Mode().Perm())
	}
}
