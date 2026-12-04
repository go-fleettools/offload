package client

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestReplaceable(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o666); err != nil {
			t.Fatal(err)
		}
		return p
	}
	text := write("go.mod", "module x\n")
	short := write("short", "M")
	pe := write("a.exe", "MZ\x90\x00")
	elf := write("elf", "\x7fELF\x02\x01")
	macho := write("macho", "\xcf\xfa\xed\xfe....")
	missing := filepath.Join(dir, "missing")
	cases := []struct {
		name string
		path string
		mode fs.FileMode
		goos string
		want bool
	}{
		{"unix executable", text, 0o755, "linux", true},
		{"unix plain file", text, 0o644, "linux", false},
		{"windows text file", text, 0o666, "windows", false},
		{"windows short file", short, 0o666, "windows", false},
		{"windows missing file", missing, 0o666, "windows", false},
		{"windows PE", pe, 0o666, "windows", true},
		{"windows ELF", elf, 0o666, "windows", true},
		{"windows Mach-O", macho, 0o666, "windows", true},
		{"directory", dir, fs.ModeDir | 0o755, "linux", false},
		{"directory on windows", dir, fs.ModeDir | 0o777, "windows", false},
		{"symlink on windows", pe, fs.ModeSymlink | 0o777, "windows", false},
	}
	for _, c := range cases {
		if got := replaceable(c.path, c.mode, c.goos); got != c.want {
			t.Errorf("%s: replaceable = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsProgramHeader(t *testing.T) {
	for _, b := range []string{"", "M", "MZ", "\x7fEL", "\xca\xfe\xba\xbe", "\xfe\xed\xfa\xce", "\xfe\xed\xfa\xcf", "\xce\xfa\xed\xfe"} {
		want := b == "MZ" || len(b) == 4
		if got := isProgramHeader([]byte(b)); got != want {
			t.Errorf("isProgramHeader(%q) = %v, want %v", b, got, want)
		}
	}
	if isProgramHeader([]byte("abcd")) {
		t.Error("text taken for a program")
	}
}

func TestFuzzAllowRefusesGitMetadata(t *testing.T) {
	a := &artifactSink{h: &wire.Hello{Op: "fuzz"}, root: t.TempDir()}
	for _, rel := range []string{
		".git/refs/heads/testdata/fuzz/x", "pkg/.GIT/testdata/fuzz/x", ".git/testdata/fuzz/x",
		".git./testdata/fuzz/x", ".git /testdata/fuzz/x", "GIT~1/testdata/fuzz/x",
		".git::$INDEX_ALLOCATION/testdata/fuzz/x",
	} {
		if a.allow(rel) {
			t.Errorf("allow(%q) = true, want false", rel)
		}
	}
	for _, rel := range []string{"pkg/testdata/fuzz/FuzzX/new", "pkg/.github/testdata/fuzz/FuzzX/new", "gitx/testdata/fuzz/FuzzX/new"} {
		if !a.allow(rel) {
			t.Errorf("allow(%q) refused a new corpus file", rel)
		}
	}
}
