// Not built on windows: these tests assert POSIX permission bits (exec bit,
// read-only and unsearchable directories) that windows does not have.

//go:build !windows

package tree

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func write(t *testing.T, root, rel, body string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestCollect(t *testing.T) {
	root := t.TempDir()
	git(t, root, "init", "-q")
	write(t, root, "go.mod", "module x\n", 0o644)
	write(t, root, ".gitignore", "ignored.txt\nbuild/\n", 0o644)
	write(t, root, "tracked.go", "package x\n", 0o644)
	write(t, root, "pkg/testdata/golden.txt", "golden\n", 0o644)
	write(t, root, "run.sh", "#!/bin/sh\n", 0o755)
	write(t, root, "gone.go", "package x\n", 0o644)
	git(t, root, "add", ".")
	git(t, root, "commit", "-q", "-m", "init")
	write(t, root, "untracked.go", "package x\n", 0o644)           // included: not ignored
	write(t, root, "ignored.txt", "no\n", 0o644)                   // excluded
	write(t, root, "build/out.bin", "no\n", 0o644)                 // excluded
	write(t, root, "tracked.go", "package x // modified\n", 0o644) // modified content
	if err := os.Remove(filepath.Join(root, "gone.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "link")

	srcs, warns, err := Collect(root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]wire.Entry{}
	for _, s := range srcs {
		got[s.Entry.Path] = s.Entry
	}
	for _, want := range []string{"go.mod", ".gitignore", "tracked.go", "pkg/testdata/golden.txt", "run.sh", "untracked.go"} {
		if _, ok := got[want]; !ok {
			t.Errorf("%s missing from %v", want, keys(got))
		}
	}
	for _, no := range []string{"ignored.txt", "build/out.bin", "gone.go", "link"} {
		if _, ok := got[no]; ok {
			t.Errorf("%s must not be sent", no)
		}
	}
	if got["run.sh"].Mode != 0o755 || got["tracked.go"].Mode != 0o644 {
		t.Errorf("modes: %o %o", got["run.sh"].Mode, got["tracked.go"].Mode)
	}
	h, _, _ := HashFile(filepath.Join(root, "tracked.go"))
	if got["tracked.go"].Hash != h {
		t.Error("modified working-tree content not the one hashed")
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "link") {
		t.Errorf("warnings = %v", warns)
	}
	if err := ValidateManifest(manifestOf(srcs)); err != nil {
		t.Errorf("own manifest invalid: %v", err)
	}
}

func manifestOf(s []Source) []wire.Entry {
	var m []wire.Entry
	for _, x := range s {
		m = append(m, x.Entry)
	}
	return m
}

func keys(m map[string]wire.Entry) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

func TestCollectOutsideGit(t *testing.T) {
	if _, _, err := Collect(t.TempDir()); err == nil {
		t.Fatal("a directory that is not a git repository must be refused")
	}
}

func mkTar(t *testing.T, hs ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range hs {
		h := h
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(bytes.Repeat([]byte("z"), int(h.Size))); err != nil {
				t.Fatal(err)
			}
		}
	}
	tw.Close()
	return b.Bytes()
}

func TestExtractTar(t *testing.T) {
	dest := t.TempDir()
	names, err := ExtractTar(bytes.NewReader(mkTar(t,
		tar.Header{Name: "a/testdata/fuzz/F/seed1", Mode: 0o644, Size: 3},
		tar.Header{Name: "bin", Mode: 0o755, Size: 2},
	)), dest, 10, 100, nil)
	if err != nil || len(names) != 2 {
		t.Fatalf("%v %v", names, err)
	}
	fi, err := os.Stat(filepath.Join(dest, "bin"))
	if err != nil || fi.Mode()&0o100 == 0 {
		t.Errorf("exec bit lost: %v %v", fi, err)
	}
}

func TestExtractTarSkip(t *testing.T) {
	dest := t.TempDir()
	skip := func(rel string) bool { return rel == "known" }
	data := mkTar(t,
		tar.Header{Name: "known", Mode: 0o644, Size: 50},
		tar.Header{Name: "fresh", Mode: 0o644, Size: 3},
	)
	// The skipped entry counts toward neither the file nor the byte limit.
	names, err := ExtractTarSkip(bytes.NewReader(data), dest, 1, 3, nil, skip)
	if err != nil || len(names) != 1 || names[0] != "fresh" {
		t.Fatalf("%v %v", names, err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "known")); err == nil {
		t.Error("a skipped entry was written")
	}
	// Skipping does not excuse a path the other checks refuse.
	_, err = ExtractTarSkip(bytes.NewReader(mkTar(t, tar.Header{Name: "../known", Mode: 0o644, Size: 1})), dest, 5, 5, nil, func(string) bool { return true })
	if err == nil {
		t.Error("a traversal was skipped instead of refused")
	}
	_, err = ExtractTarSkip(bytes.NewReader(mkTar(t, tar.Header{Name: "no", Mode: 0o644, Size: 1})), dest, 5, 5, func(string) bool { return false }, func(string) bool { return true })
	if err == nil {
		t.Error("a disallowed path was skipped instead of refused")
	}
}

func TestExtractTarRefusals(t *testing.T) {
	cases := map[string][]tar.Header{
		"traversal": {{Name: "../evil", Size: 1, Mode: 0o644}},
		"absolute":  {{Name: "/tmp/evil", Size: 1, Mode: 0o644}},
		"symlink":   {{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
		"hardlink":  {{Name: "l", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}},
		"device":    {{Name: "d", Typeflag: tar.TypeChar}},
		"too big":   {{Name: "big", Size: 1000, Mode: 0o644}},
		"too many":  {{Name: "1", Size: 1, Mode: 0o644}, {Name: "2", Size: 1, Mode: 0o644}, {Name: "3", Size: 1, Mode: 0o644}},
	}
	for name, hs := range cases {
		dest := t.TempDir()
		_, err := ExtractTar(bytes.NewReader(mkTar(t, hs...)), dest, 2, 100, nil)
		if err == nil {
			t.Errorf("%s accepted", name)
		}
		// Nothing may have escaped the destination.
		if _, serr := os.Stat(filepath.Join(filepath.Dir(dest), "evil")); serr == nil {
			t.Errorf("%s: wrote outside dest", name)
		}
	}
	dest := t.TempDir()
	_, err := ExtractTar(bytes.NewReader(mkTar(t, tar.Header{Name: "x/y", Size: 1, Mode: 0o644})), dest, 5, 100,
		func(rel string) bool { return strings.HasPrefix(rel, "testdata/") })
	if err == nil {
		t.Error("allow predicate ignored")
	}
}

func TestSafeCreateRefusesSymlinkedParent(t *testing.T) {
	dest, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dest, "d")); err != nil {
		t.Fatal(err)
	}
	if f, err := SafeCreate(dest, "d/evil", 0o644); err == nil {
		f.Close()
		t.Fatal("wrote through a symlinked directory")
	}
	if _, err := os.Stat(filepath.Join(outside, "evil")); err == nil {
		t.Fatal("file landed outside")
	}
	// A symlink in the way of the file itself.
	if err := os.Symlink(filepath.Join(outside, "target"), filepath.Join(dest, "l")); err != nil {
		t.Fatal(err)
	}
	if f, err := SafeCreate(dest, "l", 0o644); err == nil {
		f.Close()
		t.Fatal("followed a symlink at the leaf")
	}
}

func TestFindModuleRoot(t *testing.T) {
	root := t.TempDir()
	write(t, root, "go.mod", "module x\n", 0o644)
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := FindModuleRoot(sub)
	if err != nil || got != root {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := FindModuleRoot(t.TempDir()); err == nil {
		t.Skip("a go.mod exists above the temp dir on this machine")
	}
}

// FuzzExtractTar: arbitrary bytes as a tar never write outside dest and never panic.
func FuzzExtractTar(f *testing.F) {
	f.Add(mkTarSeed("a/b", "x"))
	f.Add(mkTarSeed("../evil", "x"))
	f.Fuzz(func(t *testing.T, data []byte) {
		root := t.TempDir()
		dest := filepath.Join(root, "dest")
		if err := os.Mkdir(dest, 0o755); err != nil {
			t.Fatal(err)
		}
		_, _ = ExtractTar(bytes.NewReader(data), dest, 20, 1<<16, nil)
		ents, _ := os.ReadDir(root)
		if len(ents) != 1 {
			t.Fatalf("something was written beside dest: %v", ents)
		}
	})
}

func mkTarSeed(name, body string) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte(body))
	tw.Close()
	return b.Bytes()
}
