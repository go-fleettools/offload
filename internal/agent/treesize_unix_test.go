//go:build !windows

package agent

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

// A sparse file costs its blocks, not its apparent length.
func TestTreeSizeCountsBlocksNotApparentSize(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(filepath.Join(dir, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 40); err != nil {
		t.Skipf("no sparse files here: %v", err)
	}
	f.Close()
	if size, _ := treeSize(dir); size >= 1<<30 {
		t.Fatalf("a hole-only file counted %d bytes", size)
	}
}

// Hard links to one inode are one file.
func TestTreeSizeCountsAHardLinkedFileOnce(t *testing.T) {
	dir := t.TempDir()
	one := filepath.Join(dir, "a")
	if err := os.WriteFile(one, incompressible(t, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	single := settledSize(t, dir)
	for _, n := range []string{"b", "c", "d"} {
		if err := os.Link(one, filepath.Join(dir, n)); err != nil {
			t.Skipf("no hard links here: %v", err)
		}
	}
	if got, _ := treeSize(dir); got != single {
		t.Fatalf("4 links = %d, 1 file = %d", got, single)
	}
}

// A tree with too many entries is reported as maximal, not walked forever.
func TestTreeSizeBoundsTheEntryCount(t *testing.T) {
	old := maxTreeEntries
	defer func() { maxTreeEntries = old }()
	maxTreeEntries = 10
	dir := t.TempDir()
	for i := 0; i < 20; i++ {
		if err := os.WriteFile(filepath.Join(dir, string(rune('a'+i))), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if size, _ := treeSize(dir); size != math.MaxInt64 {
		t.Fatalf("size = %d, want saturated", size)
	}
}
