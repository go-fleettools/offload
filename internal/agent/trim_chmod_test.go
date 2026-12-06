//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// removeWritable opens read-only directories to make them removable, and a
// symlink to a directory outside the tree is neither followed nor chmod'ed.
func TestRemoveWritableChmodsOnlyTheTree(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	tree := filepath.Join(root, "tree")
	sub := filepath.Join(tree, "a", "b")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(tree, "a", "link")); err != nil {
		t.Skip(err)
	}
	for _, d := range []string{sub, filepath.Join(tree, "a")} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeWritable(tree); err != nil {
		t.Fatalf("a read-only tree was not removed: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Errorf("tree still there: %v", err)
	}
	fi, err := os.Stat(outside)
	if err != nil || fi.Mode().Perm() != 0o500 {
		t.Errorf("the directory behind the symlink was touched: %v %v", fi, err)
	}
}
