//go:build !windows

package agent

import (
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
		"fifo":    func(p string) error { return syscall.Mkfifo(p, 0o600) },
	} {
		dir := t.TempDir()
		if err := plant(filepath.Join(dir, runLockName)); err != nil {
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

type noSysInfo struct{ os.FileInfo }

func (noSysInfo) Size() int64 { return 77 }
func (noSysInfo) Sys() any    { return nil }

// Without a stat structure the apparent size is the only figure there is.
func TestFileUsageFallsBackToTheSize(t *testing.T) {
	if n, _, linked := fileUsage(noSysInfo{}); n != 77 || linked {
		t.Fatalf("fileUsage = %d linked=%v, want 77 unlinked", n, linked)
	}
}
