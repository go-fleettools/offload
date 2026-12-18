package agent

import (
	"errors"
	"io/fs"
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

// hoist moves nothing at the top of the tree or right below it, where no chain
// is shortened, and at most once per run. It is the FIRST test of the package:
// without the guard, a later test's walk hoists from the top, indexes an empty
// path and kills the test binary before this assertion could run.
func TestTreeRemoverHoistsOnlyBelowTheTopAndOncePerRun(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"t/x", "t/a/x", "t/a/y"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Right below the top first: this case does not crash without the guard,
	// it moves t/x, so the assertion and not a panic says what the guard is for.
	w := treeRemover{top: r, path: []string{"t"}}
	if w.hoist("x", lstat(t, dir, "t/x")) {
		t.Error("hoist right below the top = true, want false")
	}
	if _, err := os.Lstat(filepath.Join(dir, "t", "x")); err != nil {
		t.Errorf("t/x: %v: moved by a hoist right below the top", err)
	}
	w.path = []string{"t", "a"}
	if !w.hoist("x", lstat(t, dir, "t/a/x")) || w.steps != 1 {
		t.Fatalf("hoist of t/a/x = false or %d steps, want true and 1", w.steps)
	}
	if _, err := os.Lstat(filepath.Join(dir, "t", "a", "x")); err == nil {
		t.Error("t/a/x is still in place after its hoist")
	}
	if w.hoist("y", lstat(t, dir, "t/a/y")) {
		t.Error("a second hoist in the same run = true, want false")
	}
	if _, err := os.Lstat(filepath.Join(dir, "t", "a", "y")); err != nil {
		t.Errorf("t/a/y: %v: moved by a second hoist", err)
	}
	top := treeRemover{top: r}
	var ok bool
	fi := lstat(t, dir, "t")
	noPanic(t, "a hoist at the top", func() { ok = top.hoist("t", fi) })
	if ok {
		t.Error("hoist at the top = true, want false")
	}
}

// lstat goes through an os.Root, as the descent does: on Windows os.Lstat
// returns a FileInfo whose identity is read only when os.SameFile first needs
// it, through the PATH, so a swap made after the Lstat would be followed and
// the swapped directory would compare equal to itself; Root.Lstat reads the
// identity from the handle at once.
func lstat(t *testing.T, dir, rel string) fs.FileInfo {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fi, err := r.Lstat(filepath.FromSlash(rel))
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// hoist moves nothing when the path from the top no longer names the directory
// the descent reached: an ancestor swapped for a link to a sibling would make
// the rename move the sibling's subtree (offload#31, third review, H2).
func TestTreeRemoverHoistRefusesAPathThatNamesAnotherDirectory(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"t/a/x", "t/sib/x/keep"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(p)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	reached := lstat(t, dir, "t/a/x")
	if err := os.Rename(filepath.Join(dir, "t", "a"), filepath.Join(dir, "t", "a.old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sib", filepath.Join(dir, "t", "a")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w := treeRemover{top: r, path: []string{"t", "a"}}
	if w.hoist("x", reached) {
		t.Error("hoist through a swapped ancestor = true, want false")
	}
	if _, err := os.Lstat(filepath.Join(dir, "t", "sib", "x", "keep")); err != nil {
		t.Errorf("t/sib/x/keep: %v: the sibling's subtree was moved", err)
	}
}

// A run whose first step was an unlink that FAILED still hoists a chain deeper
// than half its budget: a failed unlink is no progress, and an entry that cannot
// be unlinked, met before the chain, must not keep the chain whole run after run
// (offload#31, third review, H1).
func TestTreeRemoverHoistsAfterAFailedUnlink(t *testing.T) {
	dir := t.TempDir()
	tree := filepath.Join(dir, "t")
	deepChain(t, tree, 100)
	if err := os.MkdirAll(filepath.Join(dir, "full", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stepClock(t, time.Millisecond)
	w := treeRemover{deadline: time.Now().Add(40 * time.Millisecond), top: r}
	w.hoistAt = budgetNow().Add(20 * time.Millisecond)
	if err := w.unlink(r, "full"); err == nil {
		t.Fatal("a non-empty directory was unlinked")
	}
	if err := w.remove(r, "t"); !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget", err)
	}
	ents, err := os.ReadDir(tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".trimcut-") {
			return
		}
	}
	t.Errorf("no .trimcut- directory under the top after a failed first unlink: %v", ents)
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

// treeWeight is the sum, over every directory left in the tree at dir (dir
// included), of its depth plus one, or 0 once dir is gone. Both kinds of step
// of a run lower it: an unlink removes a directory, a hoist moves a subtree
// nearer the top. It walks with one os.Root per level, like deepChain.
func treeWeight(t *testing.T, dir string) int {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		return 0
	}
	defer r.Close()
	return subWeight(t, r, 1)
}

func subWeight(t *testing.T, r *os.Root, depth int) int {
	t.Helper()
	ents, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		t.Fatal(err)
	}
	w := depth
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		sr, err := r.OpenRoot(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		w += subWeight(t, sr, depth+1)
		sr.Close()
	}
	return w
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

	// About 70 levels of descent before a hoist, so the chain is cut into
	// pieces first and the pieces are then removed; the bound only stops a
	// loop, the strict progress below is the assertion.
	prev := treeWeight(t, deep) + treeWeight(t, newer)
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
		left := treeWeight(t, deep) + treeWeight(t, newer)
		if left >= prev {
			t.Fatalf("run %d left a tree weight of %d, it was %d: a cut run made no progress", run, left, prev)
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
	if d := chainDepth(t, tree); d < 0 || d >= 250 {
		t.Fatalf("depth %d after a cut call: want the tree present and smaller than 250", d)
	}
	prev := treeWeight(t, tree)
	for call := 2; ; call++ {
		if call > 60 {
			t.Fatalf("still going after 60 cut calls, weight %d", treeWeight(t, tree))
		}
		if err := removeWritable(tree); err == nil {
			break
		} else if !errors.Is(err, errBudget) {
			t.Fatalf("call %d: %v", call, err)
		}
		d := treeWeight(t, tree)
		if d >= prev {
			t.Fatalf("call %d left weight %d, it was %d: a cut call made no progress", call, d, prev)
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
	if err := w.remove(r, "f"); err != nil || w.steps != 1 {
		t.Fatalf("remove(file) = %v with %d steps, want nil and 1", err, w.steps)
	}
	var rerr error
	noPanic(t, "remove of a name that is gone", func() { rerr = w.remove(r, "f") })
	if rerr != nil || w.steps != 1 {
		t.Fatalf("remove(gone) = %v with %d steps, want nil and still 1", rerr, w.steps)
	}
	noPanic(t, "remove of a name outside the root", func() { rerr = w.remove(r, "../x") })
	if rerr == nil {
		t.Fatal("remove(../x) = nil, want the refusal of the root")
	}
}

// unlink: a name that vanished is a success; any other failure is reported.
// Both are steps of the run (offload#31: a failed unlink counts, so a tree
// whose every unlink fails is tried for one budget, not to its end).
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
	if err := w.unlink(r, "gone"); err != nil || w.steps != 1 {
		t.Fatalf("unlink(gone) = %v, %d steps; want nil, 1", err, w.steps)
	}
	if err := w.unlink(r, "full"); err == nil || errors.Is(err, errBudget) || w.steps != 2 {
		t.Fatalf("unlink(non-empty dir) = %v, %d steps; want the failure and 2", err, w.steps)
	}
}

// A run whose every unlink fails still reads its deadline after the first
// attempt and stops there (offload#31, second review: counting successes only,
// it never did, and tried the whole tree whatever its budget).
func TestTreeRemoverFailingUnlinksStillMeetTheDeadline(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "full", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stepClock(t, time.Millisecond)
	w := treeRemover{deadline: time.Now().Add(3 * time.Millisecond)}
	for i := 1; ; i++ {
		if i > 40 {
			t.Fatal("40 failed unlinks and the deadline was never met")
		}
		err := w.unlink(r, "full")
		if errors.Is(err, errBudget) {
			break
		}
		if err == nil {
			t.Fatal("a non-empty directory was unlinked")
		}
	}
}

// A run that took its first step and then meets its deadline before a
// directory does not descend into it: the deadline is charged to the descent,
// not only to the unlinks at its bottom (offload#31, second review).
func TestTreeRemoverDoesNotDescendPastTheDeadline(t *testing.T) {
	dir := t.TempDir()
	deepChain(t, filepath.Join(dir, "top", "b"), 10)
	if err := os.WriteFile(filepath.Join(dir, "top", "a"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	opens := 0
	prev := openSubRoot
	openSubRoot = func(r *os.Root, name string) (*os.Root, error) { opens++; return prev(r, name) }
	t.Cleanup(func() { openSubRoot = prev })
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	// Readings: 1 the start of the run, 2 before top, 3 before b, which is past.
	stepClock(t, time.Millisecond)
	w := treeRemover{deadline: time.Now().Add(2500 * time.Microsecond)}
	if err := w.remove(r, "top"); !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget", err)
	}
	if opens != 1 {
		t.Errorf("%d directories opened, want top alone: the run descended into b after its deadline", opens)
	}
	if _, err := os.Lstat(filepath.Join(dir, "top", "a")); err == nil {
		t.Error("top/a is still there: the run's first step was not taken")
	}
}

// A run that spent half its budget descending a chain before its first step
// hoists the directory it reached to the top of the tree, and stops: the chain
// is cut, nothing is lost, and the tree is lighter (offload#31, second review).
func TestTreeRemoverHoistsADeepChainAtHalfTheBudget(t *testing.T) {
	tree := filepath.Join(t.TempDir(), "t")
	deepChain(t, tree, 100)
	before := treeWeight(t, tree)
	old := removeBudget
	removeBudget = 40 * time.Millisecond
	defer func() { removeBudget = old }()
	stepClock(t, time.Millisecond)

	if err := removeWritable(tree); !errors.Is(err, errBudget) {
		t.Fatalf("error %v, want errBudget", err)
	}
	ents, err := os.ReadDir(tree)
	if err != nil {
		t.Fatal(err)
	}
	var cut string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".trimcut-") {
			cut = e.Name()
		}
	}
	if cut == "" {
		t.Fatalf("no .trimcut- directory under the top: %v", ents)
	}
	d, c := chainDepth(t, tree), chainDepth(t, filepath.Join(tree, cut))
	if d >= 30 || d < 2 {
		t.Errorf("chain left at the top is %d deep, want it cut near half the budget (about 20)", d)
	}
	if d+1+c != 100 {
		t.Errorf("%d levels above the cut, 1 hoisted, %d below it: %d, want the 100 levels all kept", d, c, d+1+c)
	}
	if after := treeWeight(t, tree); after >= before {
		t.Errorf("weight %d after the hoist, %d before: want it lighter", after, before)
	}
}

// With the real clock, one cut call costs about its budget whatever the depth
// (offload#31, second review: on darwin the descent alone grows faster than the
// depth, 7.9 s at depth 2000 for a 50 ms budget before the descent was charged).
func TestRemoveWritableCutCallCostIsBoundedOnTheRealClock(t *testing.T) {
	if testing.Short() {
		t.Skip("builds deep chains")
	}
	old := removeBudget
	removeBudget = 50 * time.Millisecond
	defer func() { removeBudget = old }()
	for _, depth := range []int{500, 1500} {
		tree := filepath.Join(t.TempDir(), "t")
		t0 := time.Now()
		deepChain(t, tree, depth)
		start := time.Now()
		err := removeWritable(tree)
		el := time.Since(start)
		t.Logf("depth %d: built in %v, one call %v", depth, start.Sub(t0), el)
		if err != nil && !errors.Is(err, errBudget) {
			t.Fatalf("depth %d: %v", depth, err)
		}
		if el > 20*removeBudget {
			t.Errorf("depth %d: one call took %v, more than 20 budgets of %v", depth, el, removeBudget)
		}
	}
}

// A directory swapped for a symlink to a sibling between its Lstat and its open
// is refused: the descriptor is not the directory that was looked at, and the
// sibling it leads to keeps its content (offload#31, second review).
func TestTreeRemoverRefusesADirectorySwappedBeforeItsOpen(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"victim/x", "sib/keep"} {
		if err := os.MkdirAll(filepath.Join(dir, "top", p), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	prev := openSubRoot
	openSubRoot = func(r *os.Root, name string) (*os.Root, error) {
		if name == "victim" {
			if err := r.Rename("victim", "victim.old"); err != nil {
				t.Fatal(err)
			}
			if err := r.Symlink("sib", "victim"); err != nil {
				t.Skip("no symlinks:", err)
			}
		}
		return prev(r, name)
	}
	t.Cleanup(func() { openSubRoot = prev })

	// The walk is asked for victim alone, so whatever happens to sib happens
	// through the swapped name.
	r, err := os.OpenRoot(filepath.Join(dir, "top"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	w := treeRemover{deadline: time.Now().Add(time.Hour)}
	err = w.remove(r, "victim")
	if err == nil || !strings.Contains(err.Error(), "changed while it was opened") {
		t.Errorf("remove = %v, want the refusal of the swapped directory", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "top", "sib", "keep")); err != nil {
		t.Errorf("sib/keep: %v: the content of the sibling was removed through the swapped name", err)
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
