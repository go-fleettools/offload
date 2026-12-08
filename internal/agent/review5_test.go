// Not built on windows: the agent is a stub there (sys_windows.go), and these
// tests drive the real agent with POSIX file modes, locks and shell scripts.

//go:build !windows

package agent

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failOnPanic, deferred, turns a crash of the code under test (a nil FileInfo
// used after a failed Info) into a failure of the test that reached it, so a
// removed guard is caught by an assertion and not by luck.
func failOnPanic(t *testing.T) {
	t.Helper()
	if r := recover(); r != nil {
		t.Errorf("the code under test crashed: %v", r)
	}
}

// The default depth bound is what the README states: 127 nested directories
// below the root are measured, 128 are not (the tree counts as over any cap).
func TestDefaultDepthBound(t *testing.T) {
	for _, c := range []struct {
		levels int
		sat    bool
	}{{127, false}, {128, true}} {
		root := t.TempDir()
		deep := filepath.Join(root, strings.Repeat("d"+string(filepath.Separator), c.levels))
		if err := os.MkdirAll(deep, 0o755); err != nil {
			t.Skipf("cannot nest %d directories: %v", c.levels, err)
		}
		if n, _ := treeSize(root); (n == math.MaxInt64) != c.sat {
			t.Errorf("%d levels: size %d, saturated want %v", c.levels, n, c.sat)
		}
	}
}

// The 128-bit total is over a cap that its low half alone does not exceed: two
// sizes near 2^63 and a few bytes carry into the high half and leave a small
// low half.
func TestSizeSumCarryIsOver(t *testing.T) {
	var s sizeSum
	s.add(math.MaxInt64 - 1)
	s.add(math.MaxInt64 - 1)
	s.add(10)
	if s.hi == 0 || s.lo > 1<<62 {
		t.Fatalf("setup: hi=%d lo=%d, want a carry and a small low half", s.hi, s.lo)
	}
	if !s.over(1 << 40) {
		t.Error("a total of more than 2^64 bytes is not over a 1 TiB cap")
	}
}
