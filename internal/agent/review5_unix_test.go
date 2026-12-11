//go:build !windows

package agent

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// notADir names the failures that mean "no longer the directory it was listed
// as", and nothing else.
func TestNotADir(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&os.PathError{Op: "open", Path: "p", Err: syscall.ENOTDIR}, true},
		{&os.PathError{Op: "open", Path: "p", Err: syscall.ELOOP}, true},
		{&os.PathError{Op: "open", Path: "p", Err: syscall.EACCES}, false},
		{&os.PathError{Op: "open", Path: "p", Err: syscall.EIO}, false},
		{nil, false},
	} {
		if got := notADir(c.err); got != c.want {
			t.Errorf("notADir(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// The entry bound is the one the README states (more than four million
// entries count as over any cap), and it is exact: a tree of exactly the bound
// is measured, one entry more saturates.
func TestMaxTreeEntries(t *testing.T) {
	if maxTreeEntries != 1<<22 {
		t.Errorf("maxTreeEntries = %d, want 4194304", maxTreeEntries)
	}
	old := maxTreeEntries
	defer func() { maxTreeEntries = old }()
	dir := t.TempDir()
	for _, n := range []string{"a", "b", "c"} {
		write(t, filepath.Join(dir, n), []byte("x"), time.Now())
	}
	// The root counts: 4 entries.
	maxTreeEntries = 4
	if n, _ := treeSize(dir); n == math.MaxInt64 {
		t.Error("a tree of exactly the bound saturated")
	}
	maxTreeEntries = 3
	if n, _ := treeSize(dir); n != math.MaxInt64 {
		t.Error("a tree over the bound did not saturate")
	}
}

// A FIFO swapped in for a directory after it was listed must not block the
// walk (a plain open of a FIFO with no writer waits for ever, and the agent's
// Exit frame and lease wait behind the walk).
func TestWalkDirDoesNotBlockOnAFIFO(t *testing.T) {
	p := filepath.Join(t.TempDir(), "swapped")
	if err := mkfifo(p); err != nil {
		t.Skipf("no fifo: %v", err)
	}
	done := make(chan bool, 1)
	go func() { done <- walkDir(p, 0, func(os.FileInfo) error { return nil }) }()
	select {
	case ok := <-done:
		if !ok {
			t.Error("a FIFO in place of a directory has nothing to count: want true")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("walkDir blocked on a FIFO")
	}
}

// A symlink swapped in for a directory is not followed.
func TestWalkDirDoesNotFollowASymlink(t *testing.T) {
	d := t.TempDir()
	target := filepath.Join(d, "target")
	write(t, filepath.Join(target, "f"), []byte("x"), time.Now())
	link := filepath.Join(d, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	var n int
	if !walkDir(link, 0, func(os.FileInfo) error { n++; return nil }) || n != 0 {
		t.Errorf("walked %d entries through a symlink", n)
	}
}

// A directory that can be listed but not searched (mode 0400) hides the sizes
// of its entries: it is recorded once, never silently, and does not saturate
// the tree. The limit is in the README.
func TestWalkDirRecordsAListedButUnsearchableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches a mode 0400 directory")
	}
	defer failOnPanic(t)
	dir := t.TempDir()
	ro := filepath.Join(dir, "ro")
	for _, n := range []string{"a", "b", "c"} {
		write(t, filepath.Join(ro, n), make([]byte, 50000), time.Now())
	}
	write(t, filepath.Join(dir, "open", "f"), make([]byte, 5000), time.Now())
	if err := os.Chmod(ro, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	var got []string
	old := reportUnreadable
	reportUnreadable = func(d string) { got = append(got, d) }
	defer func() { reportUnreadable = old }()
	if size, _ := treeSize(dir); size == math.MaxInt64 || size == 0 {
		t.Errorf("size = %d, want a measured size", size)
	}
	if len(got) != 1 || got[0] != ro {
		t.Errorf("recorded %v, want [%s] once", got, ro)
	}
}

// An entry whose path is longer than the system accepts cannot be measured
// (its Info fails with ENAMETOOLONG): the tree counts as over any cap rather
// than the entry counting as nothing.
func TestTreeSizeSaturatesOnAPathTheSystemRefuses(t *testing.T) {
	root := tooLongTree(t)
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("the walk used an entry it could not describe: %v", r)
		}
	}()
	if n, _ := treeSize(root); n != math.MaxInt64 {
		t.Errorf("size = %d, want the maximum for an unmeasurable entry", n)
	}
}

// The unmeasurable entry is never handed to visit (a nil FileInfo) and the walk
// stops there.
func TestWalkDirNeverVisitsAnUnmeasurableEntry(t *testing.T) {
	root := tooLongTree(t)
	sawNil := false
	defer func() {
		// Without the guard the walk dereferences the nil FileInfo: report that
		// as a failure of this assertion, not as a crash of the suite.
		if r := recover(); r != nil {
			t.Errorf("the walk used a nil FileInfo: %v", r)
		}
	}()
	ok := walkDir(root, 0, func(fi os.FileInfo) error {
		if fi == nil {
			sawNil = true
			return os.ErrInvalid // stop before the walk dereferences it
		}
		return nil
	})
	if sawNil {
		t.Error("visit was called with a nil FileInfo for an entry Info could not describe")
	}
	if ok {
		t.Error("the walk went on past an unmeasurable entry")
	}
}

// tooLongTree builds a tree whose deepest directory opens but holds an entry
// whose full path the system refuses, and returns its root.
func tooLongTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	abs, err := os.Getwd() // the directory's real name, which the walk will use
	if err != nil {
		t.Fatal(err)
	}
	seg := strings.Repeat("n", 100)
	for {
		if _, err := os.Lstat(filepath.Join(abs, seg)); err != nil && !os.IsNotExist(err) {
			break // this name would make the path too long: abs is the deepest openable
		}
		if err := os.Mkdir(seg, 0o755); err != nil {
			t.Skipf("cannot nest: %v", err)
		}
		if err := os.Chdir(seg); err != nil {
			t.Skipf("cannot nest: %v", err)
		}
		abs = filepath.Join(abs, seg)
		if len(abs) > 1<<16 {
			t.Skip("this system accepts any path length")
		}
	}
	// abs itself opens; a file named with 255 bytes in it does not stat by path.
	if err := os.WriteFile(strings.Repeat("f", 255), []byte("x"), 0o644); err != nil {
		t.Skipf("cannot create the long entry: %v", err)
	}
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	return root
}
