package agent

import (
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review series 12 (opus) of PR #6: importAllowed accepts the dependency
// github.com/go-hamadryad/hamadryad and every package below it, and pathRefs
// tracks only standard-library packages. hamadryad/cobra's
// (*Command).GenBashCompletionFile (and the zsh, fish and powershell twins) is a
// plain os.Create(filename): it follows a symlink and blocks on a FIFO, and
// hamadryad/cobra/gen writes files with os.WriteFile. A module file calling one
// of them passes TestEveryPathFunctionIsNamed with no row and no finding.
func TestReview6s12PathFunctionThroughTheDependencyIsFound(t *testing.T) {
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	t.Cleanup(func() { build.Default.CgoEnabled = cgo })
	const dir = "internal/cli"
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	// The fixture is a module of the same path and requirements, so the source
	// importer resolves hamadryad from the module cache exactly as for the module.
	for _, n := range []string{"go.mod", "go.sum"} {
		b, err := os.ReadFile(filepath.Join("..", "..", n))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := "package cli\n\nimport \"github.com/go-hamadryad/hamadryad/cobra\"\n\n" +
		"func f(p string) error { return (&cobra.Command{}).GenBashCompletionFile(p) }\n"
	if err := os.WriteFile(filepath.Join(root, dir, "c.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	bad, err := scanPackage(root, dir, "linux", map[string]bool{}, map[string]bool{})
	if err != nil {
		t.Fatalf("the scan was blind on the fixture (not the defect under test): %v", err)
	}
	if !strings.Contains(strings.Join(bad, "\n"), "GenBashCompletionFile") {
		t.Errorf("a call that os.Create()s a path through the dependency passed the gate; findings: %q", bad)
	}
}
