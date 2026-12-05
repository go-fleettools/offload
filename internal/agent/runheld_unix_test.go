//go:build !windows

package agent

import (
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A symlink or a FIFO planted as .run.lock is not a lock: it is never followed
// or blocked on, and the mtime rule decides.
func TestRunHeldIgnoresPlantedLockFile(t *testing.T) {
	now := time.Now()
	old := now.Add(-24 * time.Hour)
	for name, plant := range map[string]func(string) error{
		"symlink": func(p string) error { return os.Symlink(os.DevNull, p) },
		"fifo":    mkfifo,
	} {
		dir := t.TempDir()
		if err := plant(filepath.Join(dir, runLockName)); err != nil {
			if name == "fifo" {
				continue // a platform without FIFOs
			}
			t.Fatal(err)
		}
		flocks := 0
		oldFlock := tryFlock
		tryFlock = func(f *os.File) error { flocks++; return oldFlock(f) }
		defer func() { tryFlock = oldFlock }()
		done := make(chan bool, 1)
		go func() { h, _ := runHeld(dir, old, now); done <- h }()
		select {
		case h := <-done:
			if h {
				t.Errorf("%s: an old directory counted as live", name)
			}
			if flocks != 0 {
				t.Errorf("%s: flock was tried on a file that is not a regular lock file", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: runHeld blocked", name)
		}
	}
}

// A failed open is a refusal even if the call also handed back a file: the
// mtime rule decides, the file is not locked.
func TestRunHeldOpenErrorWinsOverTheFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, runLockName)
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(p, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	oldOpen := openLock
	openLock = func(path string) (*os.File, error) {
		f, _ := os.OpenFile(path, os.O_RDWR, 0)
		return f, os.ErrPermission
	}
	defer func() { openLock = oldOpen }()
	if h, _ := runHeld(dir, now, now); !h {
		t.Fatal("a fresh directory whose lock could not be opened was judged free")
	}
}

type noSysInfo struct{ os.FileInfo }

func (noSysInfo) Size() int64 { return 77 }
func (noSysInfo) Sys() any    { return nil }

// Without a stat structure the apparent size is the only figure there is.
func TestFileUsageFallsBackToTheSize(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("fileUsage without a stat structure panicked: %v", r)
		}
	}()
	if n, _, linked := fileUsage(noSysInfo{}); n != 77 || linked {
		t.Fatalf("fileUsage = %d linked=%v, want 77 unlinked", n, linked)
	}
}

type statInfo struct {
	os.FileInfo
	st *syscall.Stat_t
}

func (s statInfo) Sys() any { return s.st }

// st_blocks * 512 must not wrap: a hostile or corrupt count saturates.
func TestFileUsageClampsHugeBlockCounts(t *testing.T) {
	st := &syscall.Stat_t{}
	st.Blocks = math.MaxInt64
	n, _, _ := fileUsage(statInfo{noSysInfo{}, st})
	if n <= 0 || n < math.MaxInt64/2 {
		t.Fatalf("fileUsage = %d for a maximal block count", n)
	}
	st.Blocks = 8
	if n, _, _ := fileUsage(statInfo{noSysInfo{}, st}); n != 4096 {
		t.Fatalf("fileUsage = %d for 8 blocks, want 4096", n)
	}
}

// A directory that cannot be opened cannot be measured: the tree counts as over
// any cap.
func TestTreeSizeCountsAnUnreadableDirectoryAsOver(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	dir := t.TempDir()
	hidden := filepath.Join(dir, "hidden")
	if err := os.Mkdir(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hidden, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(hidden, 0o700)
	if n, _ := treeSize(dir); n != math.MaxInt64 {
		t.Fatalf("treeSize = %d, want the maximum", n)
	}
}
