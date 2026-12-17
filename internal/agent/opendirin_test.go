//go:build !windows

package agent

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// openDirIn opens a real directory, and refuses a link leading out of the root, a
// file, and anything fstat does not call a directory (or cannot stat).
func TestOpenDirInJudgesOnTheDescriptor(t *testing.T) {
	outside := t.TempDir()
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	f, err := openDirIn(r, "dir")
	if err != nil {
		t.Fatalf("a real directory was refused: %v", err)
	}
	f.Close()
	for _, name := range []string{"link", "file", "missing"} {
		if f, err := openDirIn(r, name); err == nil {
			f.Close()
			t.Errorf("%s was opened as a directory", name)
		}
	}
	// A name that cannot be opened returns the open's own error, not a verdict
	// fstat reached on a descriptor that does not exist.
	if _, err := openDirIn(r, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: got %v, want an error wrapping fs.ErrNotExist", err)
	}

	old := fstat
	t.Cleanup(func() { fstat = old })
	fstat = func(f *os.File) (os.FileInfo, error) { fi, _ := f.Stat(); return fi, errors.New("fstat failed") }
	if f, err := openDirIn(r, "dir"); err == nil {
		f.Close()
		t.Error("a directory fstat could not judge was opened")
	}
	file, err := os.Open(filepath.Join(base, "file"))
	if err != nil {
		t.Fatal(err)
	}
	fileInfo, err := file.Stat()
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	fstat = func(*os.File) (os.FileInfo, error) { return fileInfo, nil }
	if f, err := openDirIn(r, "dir"); err == nil {
		f.Close()
		t.Error("a descriptor fstat calls a file was opened as a directory")
	}
}
