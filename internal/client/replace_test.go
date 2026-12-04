package client

import (
	"io/fs"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestReplaceable(t *testing.T) {
	cases := []struct {
		name string
		mode fs.FileMode
		goos string
		want bool
	}{
		{"unix executable", 0o755, "linux", true},
		{"unix plain file", 0o644, "linux", false},
		{"windows plain file", 0o666, "windows", true},
		{"directory", fs.ModeDir | 0o755, "linux", false},
		{"directory on windows", fs.ModeDir | 0o777, "windows", false},
		{"symlink on windows", fs.ModeSymlink | 0o777, "windows", false},
	}
	for _, c := range cases {
		if got := replaceable(c.mode, c.goos); got != c.want {
			t.Errorf("%s: replaceable = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestFuzzAllowRefusesGitMetadata(t *testing.T) {
	a := &artifactSink{h: &wire.Hello{Op: "fuzz"}, root: t.TempDir()}
	for _, rel := range []string{".git/refs/heads/testdata/fuzz/x", "pkg/.GIT/testdata/fuzz/x", ".git/testdata/fuzz/x"} {
		if a.allow(rel) {
			t.Errorf("allow(%q) = true, want false", rel)
		}
	}
	if !a.allow("pkg/testdata/fuzz/FuzzX/new") {
		t.Error("a new corpus file was refused")
	}
}
