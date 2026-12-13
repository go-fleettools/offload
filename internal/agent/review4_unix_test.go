//go:build !windows

package agent

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A directory the walk may not list (mode 000) is recorded and counted by its
// own blocks only: it does not saturate the tree, and the run is not killed
// for it. The limit (its content is hidden from the cap) is in the README.
func TestWalkDirRecordsAnUnreadableDirectoryWithoutSaturating(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 directory")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	write(t, filepath.Join(locked, "big"), make([]byte, 100000), time.Now())
	write(t, filepath.Join(dir, "open", "f"), make([]byte, 5000), time.Now())
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	var got []string
	oldReport := reportUnreadable
	reportUnreadable = func(d string) { got = append(got, d) }
	defer func() { reportUnreadable = oldReport }()
	size, _ := treeSize(dir)
	if size == math.MaxInt64 || size == 0 {
		t.Fatalf("size = %d, want a measured size", size)
	}
	if len(got) != 1 || got[0] != locked {
		t.Errorf("unreadable directories recorded: %v, want [%s]", got, locked)
	}
}
