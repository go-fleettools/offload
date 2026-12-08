// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	write(t, filepath.Join(dir, "tmp", "blob"), make([]byte, size), now.Add(-age))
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

// A run that grows its directory past RunDirMax is stopped with exit 76 and a
// message that names the cap.
func TestServeStopsARunThatGrowsItsDirectory(t *testing.T) {
	cfg := serveCfg(t, "echo go")
	cfg.RunDirMax = 64 << 10
	cfg.GrowthPoll = 10 * time.Millisecond
	f := script(`head -c 1048576 /dev/zero > "$TMPDIR/big"; sleep 60`)
	h := execHello(f)
	r := serveLiveUpload(t, cfg, h, f)
	if r.err != nil {
		t.Fatal(r.err)
	}
	e := r.exit(t)
	if e.Code != wire.CodeOutput {
		t.Fatalf("exit %+v, want code %d", e, wire.CodeOutput)
	}
	if !strings.Contains(e.Msg, "run directory grew past 65536 bytes") {
		t.Errorf("message %q", e.Msg)
	}
}
