// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

func skipNoFlock(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no flock")
	}
}

// mkRun makes a run directory of the given size and age, with a lock file of
// the same age.
func mkRun(t *testing.T, base, name string, age time.Duration, size int, now time.Time, withLock bool) string {
	t.Helper()
	dir := filepath.Join(base, "runs", name)
	write(t, filepath.Join(dir, "tmp", "blob"), incompressible(t, size), now.Add(-age))
	if withLock {
		write(t, filepath.Join(dir, runLockName), nil, now.Add(-age))
	}
	if err := os.Chtimes(dir, now.Add(-age), now.Add(-age)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A run whose lock is held is live however old and quiet its directory is
// (a build that is silent for hours); once the lock is free the same directory
// is evicted, by age and by the size cap alike.
func TestGCNeverEvictsARunHoldingItsLock(t *testing.T) {
	skipNoFlock(t)
	for _, tc := range []struct {
		name   string
		runMax int64
	}{{"age", 0}, {"size", 100}} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			now := time.Now()
			dir := mkRun(t, base, "held", 3*DefaultGC.RunAge, 4000, now, true)
			t.Cleanup(func() { _ = removeWritable(filepath.Join(base, "runs")) })
			k, err := tryLock(filepath.Join(dir, runLockName))
			if err != nil || k == nil {
				t.Fatalf("lock: %v %v", k, err)
			}
			p := DefaultGC
			p.RunMax = tc.runMax
			if tc.runMax > 0 {
				p.RunAge = 1000 * time.Hour // only the size path applies
			}
			if err := GC(base, now, p); err != nil {
				t.Fatal(err)
			}
			if !exists(dir) {
				t.Fatal("a run holding its lock was evicted")
			}
			k.release()
			if err := GC(base, now, p); err != nil {
				t.Fatal(err)
			}
			if exists(dir) {
				t.Error("a run whose lock is free and old was kept")
			}
		})
	}
}

// A free lock file younger than the grace may belong to a run that is just
// starting (file created, not yet locked): GC leaves it.
func TestGCSparesAFreshLockFileWithinTheGrace(t *testing.T) {
	skipNoFlock(t)
	base := t.TempDir()
	now := time.Now()
	dir := mkRun(t, base, "starting", 3*DefaultGC.RunAge, 10, now, true)
	t.Cleanup(func() { _ = removeWritable(filepath.Join(base, "runs")) })
	if err := os.Chtimes(filepath.Join(dir, runLockName), now, now); err != nil {
		t.Fatal(err)
	}
	if err := GC(base, now, DefaultGC); err != nil {
		t.Fatal(err)
	}
	if !exists(dir) {
		t.Error("a run inside the lock grace was evicted")
	}
}

// Without a lock file (an older agent's run) the mtime rule is the fallback: a
// directory touched 50 minutes ago is live, so it survives a size cap that
// would otherwise evict it; one touched 3 hours ago does not.
func TestGCFallbackRunLiveWindowIsTwoRefreshPeriods(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	recent := mkRun(t, base, "recent", 50*time.Minute, 4000, now, false)
	old := mkRun(t, base, "old", 3*time.Hour, 4000, now, false)
	t.Cleanup(func() { _ = removeWritable(filepath.Join(base, "runs")) })
	p := DefaultGC
	p.RunMax = 100
	if err := GC(base, now, p); err != nil {
		t.Fatal(err)
	}
	if !exists(recent) {
		t.Error("a lockless run touched 50 minutes ago was evicted")
	}
	if exists(old) {
		t.Error("a lockless run touched 3 hours ago was kept over the cap")
	}
}

// The comparison of the watcher is pinned to the byte: a directory exactly at
// the cap is not stopped, one byte over is. (The serve test below proves only
// that a large file is stopped; a watcher that waited for twice the cap, or
// stopped at the cap itself, would pass it.)
func TestWatchGrowthStopsOnlyAboveTheCap(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), make([]byte, 256<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	size, _ := treeSize(dir)
	if size <= 0 {
		t.Fatalf("size %d", size)
	}
	for _, c := range []struct {
		name string
		max  int64
		stop bool
	}{
		{"cap above the size", size + 1, false},
		{"cap equal to the size", size, false},
		{"one byte over the cap", size - 1, true},
		{"far over the cap", size / 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var grew atomic.Bool
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stop := watchGrowth(dir, c.max, 5*time.Millisecond, &grew, cancel)
			select {
			case <-ctx.Done():
			case <-time.After(300 * time.Millisecond):
			}
			seen := stop()
			if grew.Load() != c.stop || (ctx.Err() != nil) != c.stop {
				t.Errorf("max %d, size %d: stopped=%v, want %v", c.max, size, grew.Load(), c.stop)
			}
			if c.stop && seen != size {
				t.Errorf("max %d: stop returned %d, want the size %d that stopped the run", c.max, seen, size)
			}
			if !c.stop && seen != 0 && seen != size {
				t.Errorf("max %d: stop returned %d, want 0 or the last size %d", c.max, seen, size)
			}
		})
	}
}

// A run that grows its directory past RunDirMax is stopped with exit 76 and a
// message that names the cap.
func TestServeStopsARunThatGrowsItsDirectory(t *testing.T) {
	cfg := serveCfg(t, "echo go")
	cfg.RunDirMax = 64 << 10
	cfg.GrowthPoll = 10 * time.Millisecond
	// Not /dev/zero: a compressing file system stores zeros in no block.
	f := script(`head -c 1048576 /dev/urandom > "$TMPDIR/big"; sleep 60`)
	h := execHello(f)
	r := serveLiveUpload(t, cfg, h, f)
	if r.err != nil {
		t.Fatal(r.err)
	}
	e := r.exit(t)
	if e.Code != wire.CodeOutput {
		t.Fatalf("exit %+v, want code %d", e, wire.CodeOutput)
	}
	if !strings.Contains(e.Msg, "run directory grew past 65536 bytes (") {
		t.Errorf("message %q", e.Msg)
	}
}

// A run directory treeSize cannot measure (here: deeper than maxTreeDepth) is
// stopped like one that is too large, but the message says it was not
// measured: "grew past 4294967296 bytes" sent a caller looking for gigabytes
// in a test that only nested 450 directories.
func TestServeNamesAnUnmeasuredRunDirectory(t *testing.T) {
	old := maxTreeDepth
	maxTreeDepth = 4
	t.Cleanup(func() { maxTreeDepth = old })
	cfg := serveCfg(t, "echo go")
	cfg.GrowthPoll = 10 * time.Millisecond
	f := script(`mkdir -p "$TMPDIR/a/b/c/d/e/f"; sleep 60`)
	h := execHello(f)
	r := serveLiveUpload(t, cfg, h, f)
	if r.err != nil {
		t.Fatal(r.err)
	}
	e := r.exit(t)
	if e.Code != wire.CodeOutput {
		t.Fatalf("exit %+v, want code %d", e, wire.CodeOutput)
	}
	if !strings.Contains(e.Msg, "could not be measured") || !strings.Contains(e.Msg, "4 or more nested directory levels") || strings.Contains(e.Msg, "grew past") {
		t.Errorf("message %q", e.Msg)
	}
}

// The two messages, pinned: a measured size is reported beside the cap, a
// saturated one never as a size.
func TestGrowthMessage(t *testing.T) {
	if got, want := growthMessage(70000, 65536), "the run directory grew past 65536 bytes (70000 measured); the run was stopped"; got != want {
		t.Errorf("measured: %q, want %q", got, want)
	}
	got := growthMessage(math.MaxInt64, 65536)
	if strings.Contains(got, "grew past") || strings.Contains(got, strconv.FormatInt(math.MaxInt64, 10)) || !strings.Contains(got, "over the 65536-byte cap") {
		t.Errorf("unmeasured: %q", got)
	}
	// One below saturation is a real, measured size.
	if got := growthMessage(math.MaxInt64-1, 65536); !strings.Contains(got, "grew past 65536 bytes") {
		t.Errorf("MaxInt64-1: %q", got)
	}
}
