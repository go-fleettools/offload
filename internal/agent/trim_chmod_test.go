//go:build !windows

package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// A directory openDir can open is reset through its descriptor; only one it
// cannot open (no read permission) takes the by-name fallback.
func TestMakeRemovableUsesTheDescriptorWhenItCanOpen(t *testing.T) {
	var named []string
	old := chmodInRoot
	chmodInRoot = func(r *os.Root, name string) error { named = append(named, name); return old(r, name) }
	t.Cleanup(func() { chmodInRoot = old })
	root := t.TempDir()
	open, shut := filepath.Join(root, "open"), filepath.Join(root, "shut")
	for _, d := range []string{open, shut} {
		if err := os.Mkdir(d, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(shut, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(open, 0o700); _ = os.Chmod(shut, 0o700) })
	makeRemovable(root, open)
	if len(named) != 0 {
		t.Errorf("an openable directory was chmod'ed by name: %v", named)
	}
	if fi, _ := os.Stat(open); fi.Mode().Perm() != 0o700 {
		t.Errorf("open: mode %o, want 700", fi.Mode().Perm())
	}
	makeRemovable(root, shut)
	if len(named) != 1 || named[0] != "shut" {
		t.Errorf("the unreadable directory did not take the by-name path: %v", named)
	}
	if fi, _ := os.Stat(shut); fi.Mode().Perm() != 0o700 {
		t.Errorf("shut: mode %o, want 700", fi.Mode().Perm())
	}
}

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

// A directory the run left without read permission (0000, 0300, 0100) cannot be
// opened by openDir, so its mode must be reset by name before it is listed: main
// removed these trees, and a GC that cannot would fail every hour while the disk
// grows.
func TestRemoveWritableRemovesUnreadableDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything: the case cannot arise")
	}
	for _, mode := range []os.FileMode{0o000, 0o300, 0o100} {
		t.Run(mode.String(), func(t *testing.T) {
			run := filepath.Join(t.TempDir(), "run")
			x := filepath.Join(run, "x")
			y := filepath.Join(x, "y")
			if err := os.MkdirAll(y, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(y, "f"), make([]byte, 1<<20), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(x, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(x, 0o700) })
			if err := removeWritable(run); err != nil {
				t.Fatalf("a directory at mode %v was not removed: %v", mode, err)
			}
			if _, err := os.Lstat(run); !os.IsNotExist(err) {
				t.Errorf("tree still there: %v", err)
			}
		})
	}
}

// The name of an unreadable directory is swapped for a symlink to a directory
// outside the tree after the check and before the chmod: the target keeps its
// mode, whatever the mode of the directory that was swapped out.
func TestMakeRemovableSurvivesALinkSwappedInAfterTheCheck(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything: the case cannot arise")
	}
	for _, mode := range []os.FileMode{0o000, 0o100, 0o300} {
		t.Run(mode.String(), func(t *testing.T) {
			base := t.TempDir()
			outside := filepath.Join(base, "outside")
			tree := filepath.Join(base, "tree")
			victim := filepath.Join(tree, "victim")
			for _, d := range []string{outside, victim} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(outside, 0o500); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(victim, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(outside, 0o700); _ = os.Chmod(victim, 0o700) })
			swapped := false
			beforeChmod = func() {
				_ = os.Chmod(victim, 0o700)
				if os.Remove(victim) == nil && os.Symlink(outside, victim) == nil {
					swapped = true
				}
			}
			t.Cleanup(func() { beforeChmod = func() {} })
			makeRemovable(tree, victim)
			if !swapped {
				t.Fatal("the test did not swap the name for a link")
			}
			if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o500 {
				t.Errorf("a link swapped in after the check was chmod'ed through: %v %v", fi, err)
			}
		})
	}
}

// A symlink is not chmod'ed through: makeRemovable refuses what Lstat does not
// call a directory.
func TestMakeRemovableDoesNotFollowALink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(target, 0o700) })
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip(err)
	}
	makeRemovable(root, link)
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o500 {
		t.Errorf("the target of a symlink was chmod'ed: %v %v", fi, err)
	}
}

// A PARENT of the directory replaced by a symlink to a directory outside the tree
// is not followed, for a directory that can be opened (descriptor chmod) and for
// one that cannot (Root chmod): the target keeps its mode.
func TestMakeRemovableNeverChmodsThroughAParentSymlink(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything: the case cannot arise")
	}
	for _, mode := range []os.FileMode{0o500, 0o000} {
		t.Run(mode.String(), func(t *testing.T) {
			root, outside := t.TempDir(), t.TempDir()
			victim := filepath.Join(outside, "victim")
			if err := os.Mkdir(victim, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(victim, 0o700) })
			if err := os.Symlink(outside, filepath.Join(root, "a")); err != nil {
				t.Fatal(err)
			}
			makeRemovable(root, filepath.Join(root, "a", "victim"))
			if fi, err := os.Lstat(victim); err != nil || fi.Mode().Perm() != mode {
				t.Errorf("a directory outside the tree changed mode through a symlinked parent: %v %v", fi, err)
			}
		})
	}
}
