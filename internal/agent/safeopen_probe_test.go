package agent

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The probes of the real gate: each fixture is a package in a throwaway module
// root that is scanned by scanPackage, the very function TestEveryPathFunctionIsNamed
// runs on the module. A probe is red when the gate stops looking at what it
// names (the forbiddenImports call, the real-file-name exemption, the DLL types,
// time.LoadLocation, os.Setenv), which the module itself, being clean, cannot show.
func TestScanGateProbes(t *testing.T) {
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	t.Cleanup(func() { build.Default.CgoEnabled = cgo })
	const dir = "internal/agent"
	cases := []struct {
		name  string
		goos  string
		files map[string]string // file name -> source
		want  string            // a substring of the findings; "" = no finding at all
	}{
		{"an unlisted import (forbiddenImports must run in the gate)", "linux",
			map[string]string{"a.go": "package agent\n\nimport \"crypto/tls\"\n\nvar _ = tls.VersionTLS12\n"},
			"imports crypto/tls"},
		{"a //line directive does not grant the safe-path exemption", "linux",
			map[string]string{"evil.go": "package agent\n\nimport \"os\"\n\n//line safeopen_x.go:1\nfunc f(p string) { _, _ = os.ReadFile(p) }\n"},
			"os.ReadFile"},
		{"a name that only starts with safeopen_ is not exempt", "linux",
			map[string]string{"safeopen_x.go": "package agent\n\nimport \"os\"\n\nfunc f(p string) { _, _ = os.ReadFile(p) }\n"},
			"os.ReadFile"},
		{"a //line directive naming a real exempt file does not grant it to another", "linux",
			map[string]string{"evil.go": "package agent\n\nimport \"os\"\n\n//line safeopen_unix.go:1\nfunc f(p string) { _, _ = os.ReadFile(p) }\n"},
			"os.ReadFile"},
		{"the real safeopen_unix.go is exempt (control)", "linux",
			map[string]string{"safeopen_unix.go": "package agent\n\nimport \"os\"\n\nfunc f(p string) { _, _ = os.ReadFile(p) }\n"},
			""},
		{"a syscall.LazyDLL literal on windows", "windows",
			map[string]string{"dll.go": "package agent\n\nimport \"syscall\"\n\nfunc f(p string) { d := &syscall.LazyDLL{Name: p}; _ = d.Load() }\n"},
			"syscall.LazyDLL#type"},
		{"a syscall.DLL literal on windows", "windows",
			map[string]string{"dll.go": "package agent\n\nimport \"syscall\"\n\nfunc f(p string) *syscall.DLL { return &syscall.DLL{Name: p} }\n"},
			"syscall.DLL#type"},
		{"time.LoadLocation opens a path", "linux",
			map[string]string{"z.go": "package agent\n\nimport \"time\"\n\nfunc f(n string) { _, _ = time.LoadLocation(n) }\n"},
			"time.LoadLocation"},
		{"os.Setenv steers what a later open reads", "linux",
			map[string]string{"z.go": "package agent\n\nimport \"os\"\n\nfunc f(d string) { _ = os.Setenv(\"ZONEINFO\", d) }\n"},
			"os.Setenv"},
		// hamadryad is not trusted as a whole: its Gen*File methods call os.Create
		// on their argument, which follows a symlink and blocks on a FIFO.
		{"a cobra Gen*File method opens a path by name", "linux",
			map[string]string{"c.go": "package agent\n\nimport \"github.com/go-hamadryad/hamadryad/cobra\"\n\nfunc f(p string) { _ = (&cobra.Command{}).GenBashCompletionFile(p) }\n"},
			"cobra.Command.GenBashCompletionFile"},
		{"a cobra Gen*File method through a method value", "linux",
			map[string]string{"c.go": "package agent\n\nimport \"github.com/go-hamadryad/hamadryad/cobra\"\n\nvar g = (&cobra.Command{}).GenZshCompletionFile\n"},
			"cobra.Command.GenZshCompletionFile"},
		{"cobra.CompDebug appends to the file an environment variable names", "linux",
			map[string]string{"c.go": "package agent\n\nimport \"github.com/go-hamadryad/hamadryad/cobra\"\n\nfunc f() { cobra.CompDebug(\"x\", false) }\n"},
			"cobra.CompDebug"},
		{"a hamadryad package the module does not use is refused at its import", "linux",
			map[string]string{"c.go": "package agent\n\nimport _ \"github.com/go-hamadryad/hamadryad/cobra/gen\"\n"},
			"imports github.com/go-hamadryad/hamadryad/cobra/gen"},
		{"a cobra command that opens no path is not a finding (control)", "linux",
			map[string]string{"c.go": "package agent\n\nimport \"github.com/go-hamadryad/hamadryad/cobra\"\n\nfunc f() { _ = (&cobra.Command{}).Execute() }\n"},
			""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			for n, src := range c.files {
				if err := os.WriteFile(filepath.Join(root, dir, n), []byte(src), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			bad, err := scanPackage(root, dir, c.goos, map[string]bool{}, map[string]bool{})
			if err != nil {
				t.Fatal(err)
			}
			all := strings.Join(bad, "\n")
			if c.want == "" {
				if len(bad) != 0 {
					t.Errorf("unexpected findings:\n%s", all)
				}
				return
			}
			if !strings.Contains(all, c.want) {
				t.Errorf("the gate did not find %q; findings: %q", c.want, all)
			}
		})
	}
}

// A package below testdata/, vendor/ or a dot directory is importable by its
// explicit path and never scanned, so the import is refused.
func TestImportThroughAnUnscannedDirectoryIsRefused(t *testing.T) {
	const mod = "github.com/go-fleettools/offload/"
	for _, p := range []string{
		mod + "internal/agent/testdata/fablepkg", mod + "testdata/x", mod + "vendor/x",
		mod + "internal/vendor/x", mod + ".hidden/x",
	} {
		if importAllowed(p) {
			t.Errorf("%s is allowed", p)
		}
	}
	for _, p := range []string{mod + "internal/wire", mod + "internal/agent"} {
		if !importAllowed(p) {
			t.Errorf("%s is refused", p)
		}
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "i.go", "package pkg\n\nimport _ \""+mod+"internal/agent/testdata/fablepkg\"\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := forbiddenImports(fset, "internal/pkg", []*ast.File{f}); len(got) != 1 || !strings.Contains(got[0], "testdata/fablepkg") {
		t.Errorf("found %v, want the testdata import", got)
	}
}
