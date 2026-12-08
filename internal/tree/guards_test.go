// Not built on windows: these tests assert POSIX permission bits (exec bit,
// read-only and unsearchable directories) that windows does not have.

//go:build !windows

package tree

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func notRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission refusals cannot be provoked as root")
	}
}

func TestCleanRelBoundsAndReasons(t *testing.T) {
	long := strings.Repeat("a/", 2048) + "a" // 4097 bytes
	if _, err := CleanRel(long); !errors.Is(err, ErrPath) || !strings.Contains(err.Error(), "longer than") {
		t.Errorf("4097 bytes: %v", err)
	}
	ok := strings.Repeat("a/", 2047) + "a" // 4095 bytes
	if _, err := CleanRel(ok); err != nil {
		t.Errorf("4095 bytes refused: %v", err)
	}
	if _, err := CleanRel(""); !errors.Is(err, ErrPath) || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty: %v", err)
	}
	if _, err := CleanRel("/a"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("absolute reason: %v", err)
	}
}

func TestParseHashRefusals(t *testing.T) {
	for name, h := range map[string]string{
		"short":   strings.Repeat("a", 62),
		"long":    strings.Repeat("a", 66),
		"not hex": strings.Repeat("z", 64),
		"upper":   strings.Repeat("A", 64),
	} {
		if _, err := ParseHash(h); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := ParseHash(strings.Repeat("ab", 32)); err != nil {
		t.Errorf("valid hash refused: %v", err)
	}
	if _, err := ParseHash(strings.Repeat("z", 64)); err == nil || !strings.Contains(err.Error(), "not hex") {
		t.Errorf("reason: %v", err)
	}
	for _, n := range []int{62, 66} {
		if _, err := ParseHash(strings.Repeat("a", n)); err == nil || !strings.Contains(err.Error(), "64") {
			t.Errorf("length %d reason: %v", n, err)
		}
	}
}

func repoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "-q")
	for p, body := range files {
		write(t, root, p, body, 0o644)
	}
	return root
}

func TestCollectRefusesABackslashName(t *testing.T) {
	root := repoWith(t, map[string]string{"a\\b": "x"})
	if _, _, err := Collect(root); !errors.Is(err, ErrPath) {
		t.Fatalf("err = %v, want ErrPath", err)
	}
}

func lowered(t *testing.T, entries int, file, total int64) {
	t.Helper()
	e, f, to := collectEntries, collectFile, collectTotal
	collectEntries, collectFile, collectTotal = entries, file, total
	t.Cleanup(func() { collectEntries, collectFile, collectTotal = e, f, to })
}

func TestCollectLimits(t *testing.T) {
	root := repoWith(t, map[string]string{"a": "12345", "b": "12345"})

	lowered(t, 2, 5, 10) // exactly at every limit: accepted
	if _, _, err := Collect(root); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
	lowered(t, 1, 5, 10)
	if _, _, err := Collect(root); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "files") {
		t.Errorf("entries: %v", err)
	}
	lowered(t, 2, 4, 10)
	if _, _, err := Collect(root); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "bytes (limit") {
		t.Errorf("file size: %v", err)
	}
	lowered(t, 2, 5, 9)
	if _, _, err := Collect(root); !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "the tree exceeds") {
		t.Errorf("total: %v", err)
	}
}

func TestCollectUnreadableFile(t *testing.T) {
	notRoot(t)
	root := repoWith(t, map[string]string{"a": "x"})
	if err := os.Chmod(filepath.Join(root, "a"), 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Collect(root); err == nil {
		t.Fatal("an unreadable file was collected")
	}
}

func TestCollectUnstatableFile(t *testing.T) {
	notRoot(t)
	root := repoWith(t, map[string]string{"d/a": "x"})
	git(t, root, "add", "-A") // tracked, so git lists it without reading the directory
	d := filepath.Join(root, "d")
	if err := os.Chmod(d, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(d, 0o755) })
	if _, _, err := Collect(root); err == nil {
		t.Fatal("a file in an unsearchable directory was collected")
	}
}

func TestHashFileErrors(t *testing.T) {
	if _, _, err := HashFile(filepath.Join(t.TempDir(), "absent")); !errors.Is(err, os.ErrNotExist) {
		t.Error("absent file hashed")
	}
	if _, _, err := HashFile(t.TempDir()); err == nil {
		t.Error("a directory hashed")
	}
}

func TestSafeCreateErrors(t *testing.T) {
	dest := t.TempDir()
	if f, err := SafeCreate(dest, "../x", 0o644); err == nil || !errors.Is(err, ErrPath) {
		if f != nil {
			f.Close()
		}
		t.Errorf("traversal: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dest, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if f, err := SafeCreate(dest, "d", 0o644); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		if f != nil {
			f.Close()
		}
		t.Errorf("directory in the way: %v", err)
	}
	if err := os.Symlink("d", filepath.Join(dest, "l")); err != nil {
		t.Fatal(err)
	}
	if f, err := SafeCreate(dest, "l", 0o644); err == nil {
		f.Close()
		t.Error("symlink replaced")
	}
}

func TestSafeCreateInAReadOnlyDestination(t *testing.T) {
	notRoot(t)
	dest := t.TempDir()
	if err := os.Chmod(dest, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dest, 0o755) })
	// The mkdir's own error comes back, not the later open's "no such directory".
	if f, err := SafeCreate(dest, "sub/x", 0o644); !errors.Is(err, os.ErrPermission) {
		if f != nil {
			f.Close()
		}
		t.Errorf("mkdir in a read-only destination: %v", err)
	}
	if f, err := SafeCreate(dest, "x", 0o644); err == nil { // open fails
		f.Close()
		t.Error("created a file in a read-only destination")
	}
	// An unsearchable parent is neither absent nor a directory.
	if err := os.Chmod(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dest, "p"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dest, "p", "q"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dest, "p"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dest, "p"), 0o755) })
	if f, err := SafeCreate(dest, "p/q/x", 0o644); err == nil {
		f.Close()
		t.Error("created a file below an unsearchable directory")
	}
}

func TestExtractTarOrderOfRefusals(t *testing.T) {
	// A bad name is refused as a path before any limit is looked at.
	_, err := ExtractTar(bytes.NewReader(mkTar(t, tar.Header{Name: "../x", Size: 1, Mode: 0o644})), t.TempDir(), 0, 0, nil)
	if !errors.Is(err, ErrPath) {
		t.Errorf("err = %v, want ErrPath", err)
	}
}

func TestExtractTarBrokenInputs(t *testing.T) {
	names, err := ExtractTar(strings.NewReader(strings.Repeat("not a tar archive ", 100)), t.TempDir(), 5, 100, nil)
	if err == nil || len(names) != 0 {
		t.Errorf("garbage: %v %v", names, err)
	}
	// A body cut short is an error, not a short file.
	whole := mkTar(t, tar.Header{Name: "a", Size: 600, Mode: 0o644})
	names, err = ExtractTar(bytes.NewReader(whole[:512+100]), t.TempDir(), 5, 1000, nil)
	if err == nil {
		t.Error("a truncated body was accepted")
	}
	if len(names) != 0 {
		t.Errorf("a truncated file was reported as written: %v", names)
	}
}

func TestExtractTarInAReadOnlyDestination(t *testing.T) {
	notRoot(t)
	dest := t.TempDir()
	if err := os.Chmod(dest, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dest, 0o755) })
	_, err := ExtractTar(bytes.NewReader(mkTar(t, tar.Header{Name: "a", Size: 1, Mode: 0o644})), dest, 5, 100, nil)
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("err = %v, want the permission error", err)
	}
}

func TestFindModuleRootWithoutAModule(t *testing.T) {
	if _, err := FindModuleRoot(t.TempDir()); err == nil {
		t.Skip("a go.mod exists above the temp directory")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "go.mod.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := FindModuleRoot(filepath.Join(root, "go.mod.d")); err != nil || got != root {
		t.Errorf("got %q, %v", got, err)
	}
}
