//go:build !windows

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// Review of offload#26: a FIFO swapped in for a parent component after its
// Lstat must be refused with ENOTDIR, never opened. Root.OpenRoot opens its last
// component without O_DIRECTORY or O_NONBLOCK, so opening the FIFO itself blocks
// until a writer appears. The test holds a writer open, so a regression answers
// with the wrong error instead of hanging the suite.
func TestOpenParentRootRefusesAFIFOSwappedInWithoutBlocking(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "a")
	if err := os.MkdirAll(filepath.Join(dir, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	var writer *os.File
	t.Cleanup(func() {
		if writer != nil {
			writer.Close()
		}
	})
	afterLstat = func(_ *os.Root, c string) {
		if c != "a" || writer != nil {
			return
		}
		if err := os.Rename(dir, filepath.Join(base, "moved")); err != nil {
			t.Error(err)
			return
		}
		if err := syscall.Mkfifo(dir, 0o600); err != nil {
			t.Error(err)
			return
		}
		w, err := os.OpenFile(dir, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Error(err)
			return
		}
		writer = w
	}
	t.Cleanup(func() { afterLstat = func(*os.Root, string) {} })

	type result struct {
		r   *os.Root
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, _, err := openParentRoot(base, filepath.Join(dir, "x"))
		done <- result{r, err}
	}()
	select {
	case res := <-done:
		if res.err == nil {
			if res.r != nil {
				res.r.Close()
			}
			t.Fatal("openParentRoot opened a FIFO swapped in for a directory")
		}
		if res.r != nil {
			t.Fatal("openParentRoot returned a Root with its error")
		}
		if !errors.Is(res.err, syscall.ENOTDIR) {
			t.Fatalf("got %v, want ENOTDIR: the FIFO was opened, not refused as a path component", res.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("openParentRoot blocked on a FIFO swapped in for a directory")
	}
	if writer == nil {
		t.Fatal("the swap never ran: no component was checked")
	}
}

// The tree being removed lies where the run can write: a tree root swapped for
// a link to a directory outside it must not lead makeRemovable there.
func TestMakeRemovableRefusesATreeRootThatIsALink(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	sub := filepath.Join(outside, "sub")
	if err := os.Mkdir(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
	tree := filepath.Join(base, "m@v1")
	if err := os.Symlink(outside, tree); err != nil {
		t.Fatal(err)
	}
	makeRemovable(tree, filepath.Join(tree, "sub"))
	fi, err := os.Lstat(sub)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o500 {
		t.Errorf("makeRemovable chmod'ed %s to %04o through a tree root that is a link", sub, got)
	}
}

// A base with no parent to resolve it from is refused: "." would make the
// working directory the trusted parent and leave the tree root unchecked.
func TestOpenParentRootRefusesABaseWithoutAParent(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Join("x", "y"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{".", string(filepath.Separator)} {
		if r, _, err := openParentRoot(base, filepath.Join(base, "x", "y")); err == nil {
			r.Close()
			t.Errorf("openParentRoot(%q) resolved a path from a base with no parent", base)
		}
	}
}

// A run that turns gomod/cache into a link must not switch the module cap off:
// the module trees beside it are still trimmed, and nothing behind the link is.
func TestTrimStillTrimsModuleTreesBesideASymlinkedCache(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "download", "precious")
	if err := os.MkdirAll(filepath.Dir(victim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(base, "gomod", "example.com", "m@v1")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "go.mod"), []byte("module m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{victim, filepath.Join(tree, "go.mod"), tree} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(base, "gomod", "cache")); err != nil {
		t.Fatal(err)
	}
	err := trimCaches(base, time.Now(), GCPolicy{ModAge: time.Hour})
	if err == nil {
		t.Error("trimCaches said nothing of the symlinked gomod/cache")
	}
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the old module tree beside a symlinked cache/ was kept (%v): one link switched the cap off", err)
	}
	if _, err := os.Lstat(victim); err != nil {
		t.Errorf("the trim deleted a file behind the symlinked cache/: %v", err)
	}
}
