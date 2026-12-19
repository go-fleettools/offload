// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAddSatSaturates(t *testing.T) {
	for _, c := range []struct{ a, b, want int64 }{
		{1, 2, 3}, {math.MaxInt64, 1, math.MaxInt64}, {math.MaxInt64, math.MaxInt64, math.MaxInt64},
		{math.MaxInt64 - 1, 1, math.MaxInt64}, {5, -3, 5}, {0, 0, 0},
	} {
		if got := addSat(c.a, c.b); got != c.want {
			t.Errorf("addSat(%d, %d) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// A size is added to a running total only by addSat: a plain `+=` wraps
// negative at the top and reads as "under the cap" (round 1 fixed treeSize,
// round 2 found the sums over it). This lists every such assignment in the
// package's own code.
func TestSizesAreSummedWithAddSat(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go") && fi.Name() != "cores.go" // cores.go counts CPUs
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	sized := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		if !ok {
			return false
		}
		n := strings.ToLower(id.Name)
		return strings.Contains(n, "total") || strings.Contains(n, "size") || strings.Contains(n, "bytes")
	}
	files := 0
	for _, p := range pkgs {
		for _, f := range p.Files {
			files++
			ast.Inspect(f, func(n ast.Node) bool {
				a, ok := n.(*ast.AssignStmt)
				if !ok || len(a.Lhs) != 1 || !sized(a.Lhs[0]) {
					return true
				}
				plain := a.Tok == token.ADD_ASSIGN || a.Tok == token.SUB_ASSIGN
				if b, ok := a.Rhs[0].(*ast.BinaryExpr); ok && a.Tok == token.ASSIGN && (b.Op == token.ADD || b.Op == token.SUB) {
					plain = true
				}
				if plain {
					t.Errorf("%s: a size is summed or subtracted without sizeSum/addSat", fset.Position(a.Pos()))
				}
				return true
			})
		}
	}
	if files < 5 {
		t.Fatalf("scanned %d files; the scan is not reading the package", files)
	}
}

// Two runs of saturated size must still trip the cap: unsaturated, their sum
// wraps negative and nothing is evicted.
func TestGCRunsTotalSaturatesAndTheCapHolds(t *testing.T) {
	old := maxTreeEntries
	maxTreeEntries = 1
	defer func() { maxTreeEntries = old }()
	base := t.TempDir()
	now := time.Now()
	a := mkRun(t, base, "a", 4*time.Hour, 10, now, false)
	mkRun(t, base, "b", 3*time.Hour, 10, now, false)
	t.Cleanup(func() { _ = removeWritable(filepath.Join(base, "runs")) })
	p := DefaultGC
	p.RunAge = 1000 * time.Hour
	p.RunMax = 100
	if err := GC(base, now, p); err != nil {
		t.Fatal(err)
	}
	if exists(a) {
		t.Error("the oldest run survived a cap that two runs of maximal size exceed")
	}
}

func TestTrimUnitsTotalSaturatesAndTheCapHolds(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	now := time.Now()
	write(t, a, []byte("x"), now.Add(-2*time.Hour))
	write(t, b, []byte("x"), now.Add(-time.Hour))
	units := []cacheUnit{{a, now.Add(-2 * time.Hour), math.MaxInt64}, {b, now.Add(-time.Hour), math.MaxInt64}}
	if err := trimUnits(units, now, 0, 100); err != nil {
		t.Fatal(err)
	}
	if exists(a) {
		t.Error("the oldest unit survived a cap that two units of maximal size exceed")
	}
}

// A listing is read in batches; the answer does not depend on the batch.
func TestTreeSizeIsTheSameWhateverTheBatch(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 40; i++ {
		write(t, filepath.Join(dir, "d", string(rune('a'+i%26))+string(rune('a'+i/26))), incompressible(t, 5000), time.Now())
	}
	settledSize(t, dir)
	// A walk that never ends fails here instead of hanging the suite.
	within := func() int64 {
		c := make(chan int64, 1)
		go func() { n, _ := treeSize(dir); c <- n }()
		select {
		case n := <-c:
			return n
		case <-time.After(15 * time.Second):
			t.Fatal("treeSize did not return")
			return 0
		}
	}
	want := within()
	if want == 0 {
		t.Fatal("empty size")
	}
	old := treeBatch
	defer func() { treeBatch = old }()
	for _, n := range []int{1, 3, 1000} {
		treeBatch = n
		if got := within(); got != want {
			t.Errorf("batch %d: %d, want %d", n, got, want)
		}
	}
}

// A listing that answers an empty batch with no error forever is refused, not
// read forever; a listing that ends in io.EOF is the normal end.
func TestWalkDirRefusesAListingThatNeverEnds(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"), []byte("x"), time.Now())
	old := listBatch
	defer func() { listBatch = old }()
	// Empty and error-free, but only 1000 times: a walk that does not refuse
	// it ends in io.EOF and answers true, instead of reading forever.
	calls := 0
	listBatch = func(*os.File, int) ([]os.DirEntry, error) {
		if calls++; calls > 1000 {
			return nil, io.EOF
		}
		return nil, nil
	}
	if walkDir(dir, 0, func(os.FileInfo) error { return nil }) {
		t.Error("an endless empty listing was accepted")
	}
	listBatch = old
	if !walkDir(dir, 0, func(os.FileInfo) error { return nil }) {
		t.Error("a normal listing was refused")
	}
}

// A read error ends the listing of that directory: what was listed counts, the
// walk answers true and never asks again.
func TestWalkDirStopsAtAListingReadError(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"), []byte("x"), time.Now())
	old := listBatch
	defer func() { listBatch = old }()
	calls := 0
	listBatch = func(f *os.File, n int) ([]os.DirEntry, error) {
		if calls++; calls > 1 {
			return nil, nil // a walk that reads on after the error lands here
		}
		ents, _ := old(f, n)
		return ents, errors.New("EIO")
	}
	seen := 0
	if !walkDir(dir, 0, func(os.FileInfo) error { seen++; return nil }) {
		t.Error("a listing that failed after some entries was refused")
	}
	if calls != 1 || seen != 1 {
		t.Errorf("calls = %d, entries seen = %d, want 1 and 1", calls, seen)
	}
}

func TestTreeSizeBounds(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 10; i++ {
		write(t, filepath.Join(dir, "x", string(rune('a'+i))), []byte("x"), time.Now())
	}
	t.Run("entries", func(t *testing.T) {
		old := maxTreeEntries
		maxTreeEntries = 5
		defer func() { maxTreeEntries = old }()
		if n, _ := treeSize(dir); n != math.MaxInt64 {
			t.Errorf("%d, want the maximum", n)
		}
	})
	t.Run("depth", func(t *testing.T) {
		deep := filepath.Join(dir, "p", "q", "r", "s", "t")
		write(t, filepath.Join(deep, "f"), []byte("x"), time.Now())
		old := maxTreeDepth
		maxTreeDepth = 3
		defer func() { maxTreeDepth = old }()
		if n, _ := treeSize(dir); n != math.MaxInt64 {
			t.Errorf("%d, want the maximum", n)
		}
	})
	t.Run("fits", func(t *testing.T) {
		if n, _ := treeSize(dir); n == math.MaxInt64 || n <= 0 {
			t.Errorf("%d for a small tree", n)
		}
	})
}

// The defaults the README states.
func TestDefaultsAreWhatTheREADMEStates(t *testing.T) {
	if DefaultRunDirMax != 4<<30 {
		t.Errorf("DefaultRunDirMax = %d", int64(DefaultRunDirMax))
	}
	var c Config
	c.defaults()
	if c.RunDirMax != DefaultRunDirMax || c.GrowthPoll != 5*time.Second {
		t.Errorf("defaults: RunDirMax %d, GrowthPoll %v", c.RunDirMax, c.GrowthPoll)
	}
}

func lockMod(t *testing.T, mod time.Time) (dir string) {
	t.Helper()
	dir = t.TempDir()
	p := filepath.Join(dir, runLockName)
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A free lock file counts as a live run up to runLockGrace after its mtime
// (inclusive), and not a second beyond.
func TestRunHeldGraceBoundary(t *testing.T) {
	skipNoFlock(t)
	now := time.Now().Truncate(time.Second)
	old := now.Add(-24 * time.Hour)
	for _, c := range []struct {
		age  time.Duration
		held bool
	}{{runLockGrace - time.Second, true}, {runLockGrace, true}, {runLockGrace + time.Second, false}} {
		dir := lockMod(t, now.Add(-c.age))
		h, release := runHeld(dir, old, now)
		release()
		if h != c.held {
			t.Errorf("lock file %v old: held=%v, want %v", c.age, h, c.held)
		}
	}
}

// A lock that cannot be taken for another reason than being held is no
// verdict: the mtime rule decides, on either side.
func TestRunHeldLockErrorFallsBackToTheMtime(t *testing.T) {
	skipNoFlock(t)
	now := time.Now()
	oldFlock := tryFlock
	tryFlock = func(*os.File) error { return errors.New("no flock here") }
	defer func() { tryFlock = oldFlock }()
	dir := lockMod(t, now.Add(-24*time.Hour))
	if h, _ := runHeld(dir, now, now); !h {
		t.Error("a fresh directory was judged free because its lock could not be taken")
	}
	if h, _ := runHeld(dir, now.Add(-24*time.Hour), now); h {
		t.Error("an old directory was judged live because its lock could not be taken")
	}
}

// A symlink to a regular, free, old file is not followed (O_NOFOLLOW): were it
// opened, the target would be locked and judged free.
func TestRunHeldDoesNotFollowASymlinkedLock(t *testing.T) {
	skipNoFlock(t)
	now := time.Now()
	target := lockMod(t, now.Add(-24*time.Hour))
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(target, runLockName), filepath.Join(dir, runLockName)); err != nil {
		t.Skip(err)
	}
	if h, _ := runHeld(dir, now, now); !h {
		t.Error("a symlinked lock file was followed")
	}
}

// A lock file with a second hard link is shared with another path: it is not
// ours to hold, so the mtime rule decides.
func TestRunHeldIgnoresAHardLinkedLock(t *testing.T) {
	skipNoFlock(t)
	now := time.Now()
	dir := lockMod(t, now.Add(-24*time.Hour))
	if err := os.Link(filepath.Join(dir, runLockName), filepath.Join(t.TempDir(), "other")); err != nil {
		t.Skip(err)
	}
	if h, _ := runHeld(dir, now, now); !h {
		t.Error("a hard-linked lock file was taken as a lock")
	}
}

// A removal that fails is recorded and its size is not credited: the next run
// directory is still evicted to reach the cap.
func TestGCCapLoopKeepsGoingAfterAFailedRemoval(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	a := mkRun(t, base, "a", 4*time.Hour, 4000, now, false)
	b := mkRun(t, base, "b", 3*time.Hour, 4000, now, false)
	t.Cleanup(func() { _ = removeWritable(filepath.Join(base, "runs")) })
	failing := errors.New("busy")
	old := removeTree
	removeTree = func(p string) error {
		if p == a {
			return failing
		}
		return old(p)
	}
	defer func() { removeTree = old }()
	p := DefaultGC
	p.RunAge = 1000 * time.Hour
	p.RunMax = 5000
	if err := GC(base, now, p); !errors.Is(err, failing) {
		t.Fatalf("GC error %v, want the removal's", err)
	}
	if !exists(a) || exists(b) {
		t.Errorf("a exists=%v b exists=%v: want a kept (removal failed) and b evicted", exists(a), exists(b))
	}
}

func TestTrimUnitsRecordsRemovalErrors(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	mk := func(name string, age time.Duration) cacheUnit {
		p := filepath.Join(dir, name)
		write(t, p, []byte("x"), now.Add(-age))
		return cacheUnit{p, now.Add(-age), 4000}
	}
	first, second := errors.New("first"), errors.New("second")
	old := removeTree
	defer func() { removeTree = old }()

	t.Run("age", func(t *testing.T) {
		a, b := mk("age-a", 48*time.Hour), mk("age-b", 47*time.Hour)
		removeTree = func(p string) error {
			if p == a.path {
				return first
			}
			return second
		}
		if err := trimUnits([]cacheUnit{a, b}, now, time.Hour, 0); err != first {
			t.Errorf("error %v, want the first", err)
		}
	})
	t.Run("size", func(t *testing.T) {
		a, b, c := mk("size-a", 3*time.Hour), mk("size-b", 2*time.Hour), mk("size-c", time.Hour)
		var removed []string
		removeTree = func(p string) error {
			removed = append(removed, filepath.Base(p))
			if p == a.path {
				return first
			}
			if p == b.path {
				return second
			}
			return nil
		}
		if err := trimUnits([]cacheUnit{a, b, c}, now, 0, 4000); err != first {
			t.Errorf("error %v, want the first", err)
		}
		// a and b fail without being credited; c is then removed too,
		// the cap being reached only when 8000 of 12000 are gone.
		if len(removed) != 3 {
			t.Errorf("removals tried: %v", removed)
		}
	})
}

// The run lock is held for as long as the run is in progress, and for the
// removal of its directory: a GC probing at any time sees a live run.
func TestServeHoldsTheRunLockThroughTheRunAndItsRemoval(t *testing.T) {
	skipNoFlock(t)
	cfg := serveCfg(t, "echo go")
	f := script(`touch "$TMPDIR/ready"; while [ ! -e "$TMPDIR/go-on" ]; do sleep 0.02; done`)
	h := execHello(f)

	var mu sync.Mutex
	var during, atRemoval string
	probe := func() string {
		matches, _ := filepath.Glob(filepath.Join(cfg.Base, "runs", "*", runLockName))
		if len(matches) != 1 {
			return "no lock file"
		}
		k, err := tryLock(matches[0])
		if err != nil {
			return "error: " + err.Error()
		}
		if k == nil {
			return "held"
		}
		k.release()
		return "free"
	}
	oldRemove := removeTree
	removeTree = func(p string) error {
		mu.Lock()
		atRemoval = probe()
		mu.Unlock()
		return oldRemove(p)
	}
	defer func() { removeTree = oldRemove }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			ready, _ := filepath.Glob(filepath.Join(cfg.Base, "runs", "*", "tmp", "ready"))
			if len(ready) == 1 {
				mu.Lock()
				during = probe()
				mu.Unlock()
				_ = os.WriteFile(filepath.Join(filepath.Dir(ready[0]), "go-on"), nil, 0o600)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	r := serveLiveUpload(t, cfg, h, f)
	<-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	mu.Lock()
	defer mu.Unlock()
	if during != "held" {
		t.Errorf("while the run was in progress its lock was %q, want held", during)
	}
	if atRemoval != "held" {
		t.Errorf("while its directory was being removed the lock was %q, want held", atRemoval)
	}
}
