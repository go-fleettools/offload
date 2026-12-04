package main

import (
	"os"
	"path/filepath"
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
