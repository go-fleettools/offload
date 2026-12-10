// Not built on windows: it uses the helpers of the POSIX-only client tests.

//go:build !windows

package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildResultNames(t *testing.T) {
	for _, n := range []string{".zshenv", ".bashrc", "..", ".", "", "../x", "/abs", "a/b", "a\\b", "x\x00y", "x.", "x ", "x:y",
		"CON", "con", "nul.exe", "com1", "LPT9.txt", "aux", "prn.x", "a\nb", strings.Repeat("a", 201),
		// Build inputs a hostile agent could plant beside the project.
		"zz_init_test.go", "main.go", "X.GO", "go.mod", "go.sum", "go.work", "go.work.sum", "Makefile", "GNUmakefile", "rules.mk"} {
		if buildResultName(n) {
			t.Errorf("buildResultName(%q) = true, want false", n)
		}
	}
	for _, n := range []string{"prog", "prog.exe", "my-tool_2", "a.b.c", "x+y", "console", "com10", "_x"} {
		if !buildResultName(n) {
			t.Errorf("buildResultName(%q) = false, want true", n)
		}
	}
}

func TestBuildAllowRefusesHostileNames(t *testing.T) {
	dir := t.TempDir()
	a, _ := sinkFor("build", "", dir+"/")
	if err := a.setup(); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".zshenv", "../x", "sub/prog", "nul.exe"} {
		if a.allow(rel) {
			t.Errorf("allow(%q) = true, want false", rel)
		}
	}
	if !a.allow("prog") {
		t.Error("a plain binary name was refused")
	}
	// An existing file that is not a program is not replaced; a program is.
	if err := os.WriteFile(filepath.Join(dir, "notes"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "old"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if a.allow("notes") {
		t.Error("allow overwrote an existing non-executable file")
	}
	if !a.allow("old") {
		t.Error("an earlier executable was not replaceable")
	}
}

// Only a fuzz result is skipped when it already exists: a build result is
// always delivered, whatever the project root holds under the same name.
func TestBuildResultIsNeverSkippedAsKnown(t *testing.T) {
	root, out := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "prog"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ := sinkFor("build", root, out+"/")
	s.write(tarOf(t, "prog"))
	s.end()
	if err := s.finish(0); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(out, "prog")) {
		t.Error("the built binary was skipped because the project root has a file of that name")
	}
}

func TestCheckReplaceableAllowsAMissingTarget(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("checkReplaceable panicked on a missing target: %v", r)
		}
	}()
	if err := checkReplaceable(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Errorf("a missing target must be allowed, got %v", err)
	}
}

func TestBuildFileModeRefusesToOverwriteANonProgram(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "main.go")
	if err := os.WriteFile(target, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ := sinkFor("build", "", target)
	s.write(tarOf(t, "prog"))
	s.end()
	if s.err == nil || !strings.Contains(s.err.Error(), "not an executable program") {
		t.Errorf("the refusal came after the transfer, not before it: err = %v", s.err)
	}
	if err := s.finish(0); err == nil || !strings.Contains(err.Error(), "not an executable program") {
		t.Errorf("finish = %v, want a refusal to overwrite", err)
	}
	if b, _ := os.ReadFile(target); string(b) != "package main\n" {
		t.Errorf("the source file was overwritten: %q", b)
	}
	// Made executable between setup and finish: still refused if it changed
	// the other way.
	if err := os.Chmod(target, 0o755); err != nil {
		t.Fatal(err)
	}
	s, _ = sinkFor("build", "", target)
	s.write(tarOf(t, "prog"))
	s.end()
	if err := os.Chmod(target, 0o644); err != nil { // swapped during the run
		t.Fatal(err)
	}
	if err := s.finish(0); err == nil || !strings.Contains(err.Error(), "not an executable program") {
		t.Errorf("finish after the target changed = %v, want a refusal", err)
	}
}
