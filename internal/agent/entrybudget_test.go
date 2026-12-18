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

// chainDepth is the number of d levels left under dir, or -1 if dir is gone.
func chainDepth(t *testing.T, dir string) int {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		return -1
	}
	n := 0
	for {
		nr, err := r.OpenRoot("d")
		r.Close()
		if err != nil {
			return n
		}
		n++
		r = nr
	}
}

// stepClock replaces the clock of the removals by one that moves step at every
// reading, so a run is stopped after a known number of steps whatever the speed
// of the machine. The returned counter is the readings.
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
// many unlinks as the budget allows, and reported. What it removed is gone.
func TestPressureTrimBudgetBoundsTheWorkOfOneEntry(t *testing.T) {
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
		t.Fatalf("%d clock readings: the run went on far past its budget of 100", *n)
	}
	if d := chainDepth(t, entry); d < 0 || d >= 500 {
		t.Fatalf("depth %d after a cut run: want the entry present and smaller than 500", d)
	}
}

// A cut run keeps its progress (offload#31): consecutive runs finish the deep
// entry and then reach the newer one behind it, which a cut entry must not
// starve. Each run makes the oldest entry smaller.
func TestPressureTrimCutRunsFinishADeepEntryAndThenTheNewerOnes(t *testing.T) {
	base := t.TempDir()
	deep := filepath.Join(base, "gocache", "aa", "01-d")
	newer := filepath.Join(base, "gocache", "aa", "02-d")
	deepChain(t, deep, 500)
	deepChain(t, newer, 3)
	now := time.Now()
	if err := os.Chtimes(deep, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	old := pressureBudget
	pressureBudget = 100 * time.Millisecond
	defer func() { pressureBudget = old }()
	stepClock(t, time.Millisecond)

	prev := 500
	for run := 1; ; run++ {
		if run > 30 {
			t.Fatalf("still going after 30 cut runs: deep %d, newer %d", chainDepth(t, deep), chainDepth(t, newer))
		}
		err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40)
		if err == nil {
			break
		}
		if !errors.Is(err, errBudget) {
			t.Fatalf("run %d: %v", run, err)
		}
		if d := chainDepth(t, deep); d >= prev {
			t.Fatalf("run %d left the deep entry at depth %d, it was %d: a cut run made no progress", run, d, prev)
		} else if d >= 0 {
			prev = d
		}
	}
	for _, p := range []string{deep, newer} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s is still there after the runs", p)
		}
	}
}

// With time to spare the same chain is removed in one run, so the cut above is
// the budget's.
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
// the same bound: a deep chain is cut and reported, and the calls that follow
// finish it, each removing something.
func TestRemoveWritableBudgetBoundsOneCallAndCutCallsFinishTheTree(t *testing.T) {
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
		t.Fatalf("%d clock readings: the call went on far past its budget of 100", *n)
	}
	prev := chainDepth(t, tree)
	if prev < 0 || prev >= 250 {
		t.Fatalf("depth %d after a cut call: want the tree present and smaller than 250", prev)
	}
	for call := 2; ; call++ {
		if call > 20 {
			t.Fatalf("still going after 20 cut calls, depth %d", chainDepth(t, tree))
		}
		if err := removeWritable(tree); err == nil {
			break
		} else if !errors.Is(err, errBudget) {
			t.Fatalf("call %d: %v", call, err)
		}
		d := chainDepth(t, tree)
		if d >= prev {
			t.Fatalf("call %d left depth %d, it was %d: a cut call made no progress", call, d, prev)
		}
		prev = d
	}
	if _, serr := os.Lstat(tree); serr == nil {
		t.Fatal("the tree is still there")
	}
}

// A budget that is spent before the call begins still removes something, or a
// tree would never go.
func TestRemoveWritableMakesProgressWhateverTheBudget(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "t")
	deepChain(t, tree, 12)
	old := removeBudget
	removeBudget = 0
	defer func() { removeBudget = old }()
	stepClock(t, time.Millisecond)

	for call := 1; ; call++ {
		if call > 40 {
			t.Fatalf("still going after 40 calls, depth %d", chainDepth(t, tree))
		}
		if removeWritable(tree) == nil {
			break
		}
	}
	if _, serr := os.Lstat(tree); serr == nil {
		t.Fatal("the tree is still there")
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

// A directory that cannot be opened is removed by Root.RemoveAll instead, which
// does not chmod: a read-only subdirectory below it makes that removal fail and
// be reported, while the siblings are still removed.
func TestTreeRemoverFallsBackWhenADirectoryCannotBeOpened(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permission bits are not enforced on windows")
	}
	dir := t.TempDir()
	for _, p := range []string{"bad/inner", "good/inner"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "bad", "inner", "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "bad", "inner"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "bad", "inner"), 0o700) })
	good := filepath.Join(dir, "good")
	if err := os.Chmod(good, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(good, 0o700) })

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
	w := treeRemover{deadline: time.Now().Add(time.Hour)}
	if err := w.remove(r, "."); err == nil {
		t.Error("remove = nil, want the error of the fallback on a read-only subdirectory")
	}
	if _, err := os.Lstat(filepath.Join(dir, "bad", "inner", "f")); err != nil {
		t.Errorf("bad/inner/f: %v: the walk went on into a directory it could not open", err)
	}
	if _, err := os.Lstat(good); err == nil {
		t.Error("good was not removed: the sibling of the unopenable directory must still go")
	}
}
