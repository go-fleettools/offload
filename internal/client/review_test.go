// Not built on windows: these tests fake ssh and the agent with POSIX shell
// scripts and file modes, and the agent they drive is a stub on windows.

//go:build !windows

package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArtifactRefusesTrailingBytes(t *testing.T) {
	root := t.TempDir()
	s, _ := sinkFor("fuzz", root, "")
	s.write(tarOf(t, "testdata/fuzz/F/one"))
	s.write([]byte("garbage after the end of the archive"))
	s.end()
	err := s.finish(0)
	if err == nil {
		t.Fatal("bytes after the end of the archive must be refused")
	}
}

func TestArtifactRefusesChunkAfterEnd(t *testing.T) {
	root := t.TempDir()
	s, _ := sinkFor("fuzz", root, "")
	s.write(tarOf(t, "testdata/fuzz/F/one"))
	s.end()
	s.write([]byte("late chunk"))
	if err := s.finish(0); err == nil || !strings.Contains(err.Error(), "after the end") {
		t.Fatalf("a chunk after the end frame must be refused: %v", err)
	}
}

func TestArtifactFuzzNeverOverwritesExisting(t *testing.T) {
	root := t.TempDir()
	seed := filepath.Join(root, "testdata", "fuzz", "F", "seed")
	if err := os.MkdirAll(filepath.Dir(seed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seed, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, se := sinkFor("fuzz", root, "")
	s.write(tarOf(t, "testdata/fuzz/F/seed"))
	s.end()
	// Re-finding a known input is not an error; the seed is left as it is.
	if err := s.finish(0); err != nil || se.Len() != 0 {
		t.Errorf("an already-known input: %v %q", err, se)
	}
	if b, _ := os.ReadFile(seed); string(b) != "mine" {
		t.Errorf("seed rewritten: %q", b)
	}
}

func TestArtifactBuildDirKeepsNonExecutables(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(keep, []byte("module x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(dir, "prog")
	if err := os.WriteFile(old, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ := sinkFor("build", t.TempDir(), dir+"/")
	if s.start(); s.err != nil {
		t.Fatal(s.err)
	}
	if !s.allow("prog") {
		t.Error("an earlier binary may be replaced")
	}
	if s.allow("go.mod") {
		t.Error("a non-executable file must not be replaced")
	}
	if !s.allow("fresh") {
		t.Error("a new name is fine")
	}
	s.end()
	_ = s.finish(0)
}
