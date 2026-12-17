//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// makeRemovable on a path outside its base must return without touching it
// (the openParentRoot error guard). A recover turns a nil dereference into an
// assertion.
func TestMakeRemovableRefusesAPathOutsideItsBase(t *testing.T) {
	notRoot(t)
	root := t.TempDir()
	base := filepath.Join(root, "base")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{base, outside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(outside, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(outside, 0o700) })
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("makeRemovable panicked on a path outside its base: %v", r)
		}
	}()
	makeRemovable(base, outside)
	if fi, _ := os.Lstat(outside); fi.Mode().Perm() != 0 {
		t.Fatalf("outside directory chmod'ed to %v", fi.Mode().Perm())
	}
}

// A final name that is a file or does not exist is left alone (the Lstat
// guard), both sides: a real directory is made removable.
func TestMakeRemovableOnlyTouchesARealDirectory(t *testing.T) {
	notRoot(t)
	base := t.TempDir()
	file := filepath.Join(base, "f")
	if err := os.WriteFile(file, nil, 0); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "d")
	if err := os.Mkdir(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700); os.Chmod(file, 0o600) })
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("makeRemovable panicked: %v", r)
		}
	}()
	makeRemovable(base, filepath.Join(base, "missing"))
	makeRemovable(base, file)
	if fi, _ := os.Lstat(file); fi.Mode().Perm() != 0 {
		t.Fatalf("a file was chmod'ed to %v", fi.Mode().Perm())
	}
	makeRemovable(base, dir)
	if fi, _ := os.Lstat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("a real directory has mode %v, want 0700", fi.Mode().Perm())
	}
}

func TestOpenParentRootRefusesWhatIsNotUnderTheBase(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "base")
	if err := os.MkdirAll(filepath.Join(base, "..hidden"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{
		"the parent itself": root,
		"a sibling":         filepath.Join(root, "other"),
		"a relative path":   "x",
	} {
		if r, _, err := openParentRoot(base, p); err == nil {
			r.Close()
			t.Errorf("%s: accepted", name)
		}
	}
	// a name that merely starts with ".." is under the base
	r, name, err := openParentRoot(base, filepath.Join(base, "..hidden"))
	if err != nil {
		t.Fatalf("..hidden refused: %v", err)
	}
	r.Close()
	if name != "..hidden" {
		t.Fatalf("name = %q", name)
	}
}

func TestOpenParentRootRefusesAComponentThatIsNotARealDirectory(t *testing.T) {
	notRoot(t)
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"file", "missing", "link"} {
		if r, _, err := openParentRoot(base, filepath.Join(base, c, "x")); err == nil {
			r.Close()
			t.Errorf("component %s accepted", c)
		}
	}
	r, name, err := openParentRoot(base, filepath.Join(base, "real", "x"))
	if err != nil || name != "x" {
		t.Fatalf("a real component refused: %v %q", err, name)
	}
	r.Close()
}

// A directory component that Lstat sees but OpenRoot cannot open (mode 0)
// is an error, not a nil Root.
func TestOpenParentRootRefusesAnUnopenableComponent(t *testing.T) {
	notRoot(t)
	base := t.TempDir()
	d := filepath.Join(base, "shut")
	if err := os.Mkdir(d, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(d, 0o700) })
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panicked on an unopenable component: %v", r)
		}
	}()
	if r, _, err := openParentRoot(base, filepath.Join(base, "shut", "x")); err == nil {
		r.Close()
		t.Fatal("accepted")
	}
}

// Named alone so a sweep of the OpenRoot(base) guard can run it.
func TestOpenParentRootRefusesAnUnopenableBase(t *testing.T) {
	notRoot(t)
	root := t.TempDir()
	base := filepath.Join(root, "base")
	for _, shut := range []bool{false, true} {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panicked on an unopenable base: %v", r)
			}
		}()
		if shut {
			if err := os.Mkdir(base, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(base, 0o700) })
		}
		if r, _, err := openParentRoot(base, filepath.Join(base, "a", "b")); err == nil {
			r.Close()
			t.Fatalf("shut=%v: accepted", shut)
		}
	}
}
