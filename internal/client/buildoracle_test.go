package client

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// goBuildExtensions returns every extension go/build's own `switch ext`
// statements name, read from the installed GOROOT. go/build is the authority
// on which files the go command reads from a package directory; `go help
// filetype` is not (it omits Fortran).
func goBuildExtensions(t *testing.T) []string {
	t.Helper()
	file := filepath.Join(build.Default.GOROOT, "src", "go", "build", "build.go")
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatalf("go/build source unreadable: %v", err)
	}
	seen := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		sw, ok := n.(*ast.SwitchStmt)
		if !ok {
			return true
		}
		if id, ok := sw.Tag.(*ast.Ident); !ok || id.Name != "ext" {
			return true
		}
		for _, st := range sw.Body.List {
			cc, ok := st.(*ast.CaseClause)
			if !ok {
				continue
			}
			for _, e := range cc.List {
				lit, ok := e.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					continue
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("bad literal %s: %v", lit.Value, err)
				}
				seen[s] = true
			}
		}
		return true
	})
	var out []string
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// TestBuildResultRefusesEveryGoBuildExtension fails when go/build learns an
// extension this package accepts as a build result name.
func TestBuildResultRefusesEveryGoBuildExtension(t *testing.T) {
	exts := goBuildExtensions(t)
	// The oracle must have read the switches: these are known to be there.
	for _, want := range []string{".go", ".c", ".f90", ".syso", ".swigcxx"} {
		found := false
		for _, e := range exts {
			found = found || e == want
		}
		if !found {
			t.Fatalf("oracle read %v, which lacks %q: it parsed the wrong thing", exts, want)
		}
	}
	for _, ext := range exts {
		if !strings.HasPrefix(ext, ".") {
			continue
		}
		name := "zz" + ext
		if buildResultName(name) {
			t.Errorf("buildResultName(%q) = true: go/build reads %s files", name, ext)
		}
		if !buildInputName(name) {
			t.Errorf("buildInputName(%q) = false: go/build reads %s files", name, ext)
		}
	}
}
