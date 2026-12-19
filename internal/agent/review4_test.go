// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A directory removed between its listing and its opening (a build deletes its
// temporary directories while the walk runs) has nothing to count; it must not
// make the whole tree read as over any cap.
func TestWalkDirCountsNothingForAVanishedDirectory(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a", "f"), []byte("x"), time.Now())
	write(t, filepath.Join(dir, "b", "f"), []byte("x"), time.Now())
	seen := 0
	ok := walkDir(dir, 0, func(fi os.FileInfo) error {
		seen++
		if fi.IsDir() {
			// Gone before the walk opens it.
			_ = os.RemoveAll(filepath.Join(dir, fi.Name()))
		}
		return nil
	})
	if !ok {
		t.Error("a directory that vanished mid-walk saturated the walk")
	}
	if seen != 2 {
		t.Errorf("visited %d entries, want the 2 directories", seen)
	}
}

func TestTreeSizeIsNotSaturatedByAVanishingDirectory(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "keep"), make([]byte, 5000), time.Now())
	for i := 0; i < 20; i++ {
		write(t, filepath.Join(dir, string(rune('a'+i)), "f"), []byte("x"), time.Now())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			_ = os.RemoveAll(filepath.Join(dir, string(rune('a'+i))))
		}
	}()
	defer func() {
		// An entry that vanished is skipped, not used: a nil FileInfo reaching the
		// walk is a failure of this test, not a crash of the suite.
		if r := recover(); r != nil {
			<-done
			t.Errorf("the walk used an entry that vanished: %v", r)
		}
	}()
	for n := 0; n < 200; n++ {
		if size, _ := treeSize(dir); size == math.MaxInt64 {
			t.Fatal("a directory removed during the walk saturated the size")
		}
	}
	<-done
}

// Two runs and a saturated one: the saturated tree is evicted first and what
// it was never counted as is not subtracted from the rest.
func TestGCEvictsASaturatedRunFirstAndKeepsWhatFits(t *testing.T) {
	old := maxTreeEntries
	maxTreeEntries = 5
	defer func() { maxTreeEntries = old }()
	base := t.TempDir()
	now := time.Now()
	small1 := mkRun(t, base, "small1", 4*time.Hour, 10000, now, false)
	small2 := mkRun(t, base, "small2", 3*time.Hour, 10000, now, false)
	// Older than runLive (an hour), else a run without a lock reads as live.
	big := mkRun(t, base, "big", 90*time.Minute, 10000, now, false)
	for i := 0; i < 6; i++ {
		write(t, filepath.Join(big, "tmp", string(rune('a'+i))), []byte("x"), now.Add(-90*time.Minute))
	}
	if err := os.Chtimes(big, now.Add(-90*time.Minute), now.Add(-90*time.Minute)); err != nil {
		t.Fatal(err)
	}
	settledSize(t, small2)
	one := settledSize(t, small1)
	if one == math.MaxInt64 || one == 0 {
		t.Fatalf("a small run measures %d", one)
	}
	t.Cleanup(func() { _ = removeWritable(filepath.Join(base, "runs")) })
	p := DefaultGC
	p.RunAge = 1000 * time.Hour
	p.RunMax = one + one/2
	if err := GC(base, now, p); err != nil {
		t.Fatal(err)
	}
	if exists(big) {
		t.Error("the unbounded run survived")
	}
	if exists(small1) {
		t.Error("the oldest small run survived a cap that holds only one")
	}
	if !exists(small2) {
		t.Error("the newest small run was evicted although it fits")
	}
}

func TestTrimUnitsEvictsASaturatedUnitFirstAndKeepsWhatFits(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	var units []cacheUnit
	for i, sz := range []int64{1000, 1000, 1000, math.MaxInt64} {
		p := filepath.Join(dir, string(rune('a'+i)))
		write(t, p, []byte("x"), now.Add(-time.Duration(4-i)*time.Hour))
		units = append(units, cacheUnit{p, now.Add(-time.Duration(4-i) * time.Hour), sz})
	}
	if err := trimUnits(units, now, 0, 1500); err != nil {
		t.Fatal(err)
	}
	if exists(units[3].path) {
		t.Error("the saturated unit survived")
	}
	for _, i := range []int{0, 1} {
		if exists(units[i].path) {
			t.Errorf("unit %d survived a cap that holds one", i)
		}
	}
	if !exists(units[2].path) {
		t.Error("the newest unit was evicted although it fits")
	}
}

func TestSizeSumIsExactPastInt64(t *testing.T) {
	var s sizeSum
	for i := 0; i < 4; i++ {
		s.add(math.MaxInt64 - 1)
	}
	if !s.over(math.MaxInt64 - 1) {
		t.Error("four huge sizes are under a cap of one of them")
	}
	for i := 0; i < 3; i++ {
		s.sub(math.MaxInt64 - 1)
	}
	if s.over(math.MaxInt64 - 1) {
		t.Error("what remains is exactly one, which fits")
	}
	s.add(math.MaxInt64)
	if !s.over(math.MaxInt64 - 1) {
		t.Error("an unbounded size is not over the cap")
	}
	s.sub(math.MaxInt64)
	if s.over(math.MaxInt64 - 1) {
		t.Error("removing the unbounded size left the total over")
	}
}

// The README states one minute for a free lock file that counts as live.
func TestRunLockGraceIsOneMinute(t *testing.T) {
	if runLockGrace != time.Minute {
		t.Fatalf("runLockGrace = %v, the README says one minute", runLockGrace)
	}
	now := time.Now()
	for _, c := range []struct {
		age  time.Duration
		held bool
	}{{59 * time.Second, true}, {61 * time.Second, false}} {
		dir := mkRun(t, t.TempDir(), "r", 5*time.Hour, 10, now, true)
		lock := filepath.Join(dir, runLockName)
		if err := os.Chtimes(lock, now.Add(-c.age), now.Add(-c.age)); err != nil {
			t.Fatal(err)
		}
		held, release := runHeld(dir, now.Add(-5*time.Hour), now)
		release()
		if held != c.held {
			t.Errorf("a free lock file %v old: held = %v, want %v", c.age, held, c.held)
		}
	}
}

// A negative or zero size changes nothing (it must not wrap into a huge one).
func TestSizeSumIgnoresNonPositiveSizes(t *testing.T) {
	var s sizeSum
	s.add(100)
	for _, n := range []int64{0, -1, -100, math.MinInt64} {
		s.add(n)
		s.sub(n)
	}
	if s.hi != 0 || s.lo != 100 || s.sat != 0 {
		t.Errorf("sum = {%d %d %d}, want exactly 100", s.hi, s.lo, s.sat)
	}
}
