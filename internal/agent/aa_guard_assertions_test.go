//go:build !windows

package agent

// This file's name sorts first ON PURPOSE: go test runs a package's tests in the
// order of its file names, and with -failfast the first red ends the run. The
// guards below, when a mutation removes them, make the code after them
// dereference a nil value; an older test (TestGC, agent_test.go) reaches the
// same nil first and crashes the suite, which a mutation sweep rightly calls
// luck, not a test. Run first, these tests turn that crash into an assertion
// that says what each guard is for.

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// noPanic runs f and turns a panic into a test failure, so a guard that a
// mutation removes is caught by this assertion, not by a crash of the suite.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("%s panicked instead of refusing: %v", what, p)
		}
	}()
	f()
}

// A base whose parent cannot be opened (here a regular file) is refused with the
// open's error, never walked with no Root.
func TestOpenParentRootRefusesABaseWhoseParentCannotBeOpened(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(file, "tree")
	noPanic(t, "openParentRoot", func() {
		r, _, err := openParentRoot(base, filepath.Join(base, "x", "y"))
		if r != nil {
			r.Close()
			t.Fatal("openParentRoot returned a Root under a parent that is a file")
		}
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("got %v, want ENOTDIR from opening the parent", err)
		}
	})
}

// makeRemovable of a path outside its base does nothing: no chmod, no crash.
func TestMakeRemovableOfAPathOutsideItsBaseDoesNothing(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	noPanic(t, "makeRemovable", func() { makeRemovable(t.TempDir(), outside) })
	fi, err := os.Lstat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o500 {
		t.Errorf("makeRemovable chmod'ed %s, outside its base, to %04o", outside, got)
	}
}

// A cache root that does not exist lists no unit: the walk's error for the root
// itself (with no entry) is skipped, not dereferenced.
func TestUnitListsOfAMissingRootAreEmpty(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	noPanic(t, "modTrees", func() {
		if us := modTrees(missing); len(us) != 0 {
			t.Errorf("modTrees of a missing root = %v, want none", us)
		}
	})
	noPanic(t, "fileUnits", func() {
		if us := fileUnits(missing); len(us) != 0 {
			t.Errorf("fileUnits of a missing root = %v, want none", us)
		}
	})
}

// A listing that ends (io.EOF) is a measured tree: its size is what it holds,
// not the saturated "over any cap" of an unmeasurable one.
func TestTreeSizeOfAListedTreeIsWhatItHolds(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), make([]byte, 10), 0o600); err != nil {
		t.Fatal(err)
	}
	size, _ := treeSize(dir)
	if size == math.MaxInt64 || size <= 0 {
		t.Errorf("treeSize of a one-file tree = %d: a complete listing was read as unmeasurable", size)
	}
}
