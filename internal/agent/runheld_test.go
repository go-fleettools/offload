package agent

import (
	"errors"
	"os"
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
	if held, release := runHeld(dir, now.Add(-24*time.Hour), now); held {
		t.Fatal("an old directory with no lock file must not count as live")
		release()
	}
	if held, _ := runHeld(dir, now, now); !held {
		t.Fatal("a recently touched directory with no lock file must count as live")
	}
	if calls != 0 {
		t.Fatalf("flock was attempted %d times on a missing lock file", calls)
	}
}
