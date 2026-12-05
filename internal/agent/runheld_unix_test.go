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
		done := make(chan bool, 1)
		go func() { h, _ := runHeld(dir, old, now); done <- h }()
		select {
		case h := <-done:
			if h {
				t.Errorf("%s: an old directory counted as live", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: runHeld blocked", name)
		}
	}
}
