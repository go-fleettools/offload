// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A failed lock attempt yields no lock, whatever the attempt also returned.
func TestLockRunReturnsNilWhenTheLockFails(t *testing.T) {
	old := takeRunLock
	defer func() { takeRunLock = old }()
	takeRunLock = func(string, time.Duration) (*lock, error) {
		return &lock{}, errors.New("no flock here")
	}
	if k := lockRun(t.TempDir()); k != nil {
		t.Fatal("lockRun returned a lock although taking it failed")
	}
}

// A run directory with no lock file is judged by its mtime alone: the lock is
// never attempted on a file that could not be opened.
func TestRunHeldWithoutLockFileNeverTriesTheLock(t *testing.T) {
	old := tryFlock
	defer func() { tryFlock = old }()
	calls := 0
	tryFlock = func(f *os.File) error { calls++; return old(f) }

	now := time.Now()
	dir := t.TempDir()
	if held, _ := runHeld(dir, now.Add(-24*time.Hour), now); held {
		t.Fatal("an old directory with no lock file must not count as live")
	}
	if held, _ := runHeld(dir, now, now); !held {
		t.Fatal("a recently touched directory with no lock file must count as live")
	}
	if calls != 0 {
		t.Fatalf("flock was attempted %d times on a missing lock file", calls)
	}
}

// When taking the lock fails after the file was created, the file is removed,
// so runHeld falls back to the mtime rule and a live run is not evicted.
func TestLockRunFailureLeavesNoLockFileAndRunStaysHeld(t *testing.T) {
	old := blockingLock
	defer func() { blockingLock = old }()
	blockingLock = func(path string, _ time.Duration) (*lock, error) {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return nil, errors.New("gave up")
	}
	dir := t.TempDir()
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir), past, past); err != nil {
		t.Fatal(err)
	}
	if k := lockRun(dir); k != nil {
		t.Fatal("lockRun returned a lock")
	}
	if _, err := os.Lstat(filepath.Join(dir, runLockName)); !os.IsNotExist(err) {
		t.Fatalf("lock file left behind: %v", err)
	}
	now := time.Now()
	if held, _ := runHeld(dir, now, now); !held {
		t.Fatal("a freshly touched run was judged dead")
	}
}
