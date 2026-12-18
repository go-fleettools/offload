package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	// The listing reads the clock once per subdirectory (256), so the budget
	// leaves about 140 readings for the unlinks.
	pressureBudget = 400 * time.Millisecond
	defer func() { pressureBudget = old }()
	n := stepClock(t, time.Millisecond)

	err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40)
	if !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget: the budget ran out inside the entry", err)
	}
	if *n > 410 {
		t.Fatalf("%d clock readings: the run went on far past its budget of 400", *n)
	}
	if d := chainDepth(t, entry); d < 0 || d >= 500 {
		t.Fatalf("depth %d after a cut run: want the entry present and smaller than 500", d)
	}
}

// entrySize is the number of directories left in a chain entry: its levels and
// the entry itself, or 0 once it is gone.
func entrySize(t *testing.T, dir string) int {
	t.Helper()
	return chainDepth(t, dir) + 1
}

// A cut run keeps its progress (offload#31): consecutive runs finish the deep
// entry and then reach the newer one behind it, which a cut entry must not
// starve. Each run makes what is left smaller. Progress is counted over both
// entries: removing the last level of the deep entry stamps it with the time of
// that removal, so the next run may start with the newer entry instead.
func TestPressureTrimCutRunsFinishADeepEntryAndThenTheNewerOnes(t *testing.T) {
	base := t.TempDir()
	deep := filepath.Join(base, "gocache", "aa", "01-d")
	newer := filepath.Join(base, "gocache", "aa", "02-d")
	deepChain(t, deep, 600)
	deepChain(t, newer, 3)
	now := time.Now()
	if err := os.Chtimes(deep, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	old := pressureBudget
	pressureBudget = 400 * time.Millisecond
	defer func() { pressureBudget = old }()
	stepClock(t, time.Millisecond)

	// About 140 unlinks a run, so 605 directories take about 5 runs; the bound
	// only stops a loop, the strict progress below is the assertion.
	prev := entrySize(t, deep) + entrySize(t, newer)
	runs := 0
	for run := 1; ; run++ {
		if run > 700 {
			t.Fatalf("still going after 700 cut runs: deep %d, newer %d", chainDepth(t, deep), chainDepth(t, newer))
		}
		err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40)
		runs = run
		if err == nil {
			break
		}
		if !errors.Is(err, errBudget) {
			t.Fatalf("run %d: %v", run, err)
		}
		left := entrySize(t, deep) + entrySize(t, newer)
		if left >= prev {
			t.Fatalf("run %d left %d directories, it was %d: a cut run made no progress", run, left, prev)
		}
		prev = left
	}
	if runs < 3 {
		t.Fatalf("finished in %d runs: the budget did not cut, so this test proved nothing", runs)
	}
	for _, p := range []string{deep, newer} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s is still there after the runs", p)
		}
	}
}

// A run whose listing spent the budget after finding an entry still removes
// something from it, or a cache whose listing outlasts the budget would never
// shrink.
func TestPressureTrimRemovesSomethingWhenTheListingSpentTheBudget(t *testing.T) {
	base := t.TempDir()
	entry := filepath.Join(base, "gocache", "00", "01-d")
	deepChain(t, entry, 5)
	old := pressureBudget
	pressureBudget = 50 * time.Millisecond // the listing reads the clock 256 times
	defer func() { pressureBudget = old }()
	stepClock(t, time.Millisecond)

	err := trimGoCachePressure(base, func(string) (uint64, error) { return 0, nil }, 1<<40)
	if !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget: the listing was cut", err)
	}
	if d := chainDepth(t, entry); d < 0 || d >= 5 {
		t.Fatalf("depth %d after the run: want the entry present and smaller than 5", d)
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
	} else if !strings.Contains(err.Error(), "bad") {
		t.Errorf("remove = %v, want the error of bad itself, held back until its siblings were tried", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "bad", "inner", "f")); err != nil {
		t.Errorf("bad/inner/f: %v: the walk went on into a directory it could not open", err)
	}
	if _, err := os.Lstat(good); err == nil {
		t.Error("good was not removed: the sibling of the unopenable directory must still go")
	}
}

// noPanic runs f and turns a panic into a test failure, so a guard that a
// mutation removes is caught by this assertion, not by a crash of the suite.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("%s panicked instead of refusing: %v", what, p)
		}
	}()
	f()
}

// A file is unlinked as one entry and counted; a name that is gone is not an
// error; a name the root refuses is an error and never a crash.
func TestTreeRemoverCountsAFileAndReportsWhatItCannotStat(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w := treeRemover{deadline: time.Now().Add(time.Hour)}
	if err := w.remove(r, "f"); err != nil || w.removed != 1 {
		t.Fatalf("remove(file) = %v with %d unlinks, want nil and 1", err, w.removed)
	}
	var rerr error
	noPanic(t, "remove of a name that is gone", func() { rerr = w.remove(r, "f") })
	if rerr != nil || w.removed != 1 {
		t.Fatalf("remove(gone) = %v with %d unlinks, want nil and still 1", rerr, w.removed)
	}
	noPanic(t, "remove of a name outside the root", func() { rerr = w.remove(r, "../x") })
	if rerr == nil {
		t.Fatal("remove(../x) = nil, want the refusal of the root")
	}
}

// unlink: a name that vanished is a success that counts; any other failure is
// reported and does not count.
func TestTreeRemoverUnlinkTellsAVanishedNameFromAFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "full", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w := treeRemover{deadline: time.Now().Add(time.Hour)}
	if err := w.unlink(r, "gone"); err != nil || w.removed != 1 {
		t.Fatalf("unlink(gone) = %v, %d unlinks; want nil, 1", err, w.removed)
	}
	if err := w.unlink(r, "full"); err == nil || w.removed != 1 {
		t.Fatalf("unlink(non-empty dir) = %v, %d unlinks; want an error and still 1", err, w.removed)
	}
}

// A cut stops the walk at once: the siblings still to go are not visited, so
// the clock is not read once more for each of them.
func TestTreeRemoverStopsAtTheCutWithoutVisitingTheSiblings(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 40; i++ {
		if err := os.WriteFile(filepath.Join(dir, string(rune('a'+i%26))+string(rune('a'+i/26))), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	n := stepClock(t, time.Millisecond)
	w := treeRemover{deadline: time.Now().Add(3 * time.Millisecond)}
	if err := w.remove(r, "."); !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget", err)
	}
	if *n > 6 {
		t.Fatalf("%d clock readings after a cut at 3: the walk went on through the siblings", *n)
	}
}

// removeWritable: a missing path or parent is nothing to do; a parent that is
// not a directory is an error; a link is removed and its target is not.
func TestRemoveWritableMissingParentLinkAndBadParent(t *testing.T) {
	dir := t.TempDir()
	var merr error
	noPanic(t, "removeWritable of a missing parent", func() { merr = removeWritable(filepath.Join(dir, "no", "such")) })
	if merr != nil {
		t.Errorf("missing parent: %v, want nil", merr)
	}
	noPanic(t, "removeWritable of a missing path", func() { merr = removeWritable(filepath.Join(dir, "none")) })
	if merr != nil {
		t.Errorf("missing path: %v, want nil", merr)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	noPanic(t, "removeWritable under a file", func() { err = removeWritable(filepath.Join(dir, "file", "x")) })
	if err == nil {
		t.Error("a parent that is a file: nil, want an error")
	}
	target := filepath.Join(dir, "target")
	if e := os.MkdirAll(filepath.Join(target, "keep"), 0o755); e != nil {
		t.Fatal(e)
	}
	link := filepath.Join(dir, "link")
	if e := os.Symlink(target, link); e != nil {
		t.Skip("no symlinks:", e)
	}
	if e := removeWritable(link); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Lstat(link); e == nil {
		t.Error("the link is still there")
	}
	if _, e := os.Lstat(filepath.Join(target, "keep")); e != nil {
		t.Errorf("the target of the link was touched: %v", e)
	}
}
