package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// runCapturing runs the command with os.Stderr redirected to a file.
func runCapturing(t *testing.T, args ...string) (int, string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stderr
	os.Stderr = f
	code := run(args)
	os.Stderr = old
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return code, string(b)
}

func TestRunSucceeds(t *testing.T) {
	if code, se := runCapturing(t, "version"); code != 0 || se != "" {
		t.Errorf("version: %d %q", code, se)
	}
}

func TestRunUnknownCommandIs64(t *testing.T) {
	code, se := runCapturing(t, "bogus")
	if code != 64 || !strings.HasPrefix(se, "offload: ") || !strings.Contains(se, "bogus") {
		t.Errorf("%d %q", code, se)
	}
}

func TestRunExitErrorKeepsItsCodeAndMessage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows: the fake ssh is a #!/bin/sh script, which windows cannot execute")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\necho 'disk full' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "offload")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, se := runCapturing(t, "setup", "--host", "h", "--agent-binary", bin)
	if code != 77 || !strings.HasPrefix(se, "offload: installing the agent failed") || !strings.Contains(se, "disk full") {
		t.Errorf("%d %q", code, se)
	}
}

// A code the remote agent chose must never turn a failure into a success: 0
// is an error reported as success, and 256 is cut to 0 by the operating system.
func TestExitStatusKeepsAFailureAFailure(t *testing.T) {
	for in, want := range map[int]int{
		1: 1, 3: 3, 64: 64, 255: 255,
		0: 75, 256: 75, 512: 75, 1 << 40: 75, -1: 75, -256: 75,
	} {
		if got := exitStatus(in); got != want {
			t.Errorf("exitStatus(%d) = %d, want %d", in, got, want)
		}
		if got := exitStatus(in); got < 1 || got > 255 {
			t.Errorf("exitStatus(%d) = %d is not a failure status", in, got)
		}
	}
}

func TestMainPassesAFailureStatusToExit(t *testing.T) {
	old, oldArgs := osExit, os.Args
	defer func() { osExit, os.Args = old, oldArgs }()
	got := -1
	osExit = func(c int) { got = c }
	os.Args = []string{"offload", "bogus"}
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	oldErr := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = oldErr }()
	main()
	if got != 64 {
		t.Errorf("exit %d, want 64", got)
	}
}

func TestMainExitsWithRun(t *testing.T) {
	old, oldArgs := osExit, os.Args
	defer func() { osExit, os.Args = old, oldArgs }()
	got := -1
	osExit = func(c int) { got = c }
	os.Args = []string{"offload", "version"}
	main()
	if got != 0 {
		t.Errorf("exit %d", got)
	}
}
