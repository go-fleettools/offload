package agent

import (
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// forbiddenPathFuncs are the functions that open, read, write or walk a path
// they are given, and so follow a symlink in the last component or block on a
// FIFO: only safeopen_*.go may reach them. Stat, rename, remove, mkdir and
// chmod are not in the list.
var forbiddenPathFuncs = map[string][]string{
	"os":                    {"Open", "OpenFile", "ReadFile", "WriteFile", "Create", "ReadDir", "OpenRoot", "OpenInRoot"},
	"io/ioutil":             {"ReadFile", "WriteFile", "ReadDir"},
	"io/fs":                 {"WalkDir", "ReadFile", "ReadDir", "Glob"},
	"path/filepath":         {"Walk", "WalkDir", "Glob"},
	"syscall":               {"Open", "Openat"},
	"golang.org/x/sys/unix": {"Open", "Openat", "Openat2"},
}

// forbiddenRoot are the methods of os.Root that open a path.
var forbiddenRoot = []string{"Open", "OpenFile", "OpenRoot", "Create", "ReadFile", "WriteFile"}

func in(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// forbiddenRefs type-checks files and returns every reference (a call, a
// function value, through any import alias or a dot import) to a forbidden
// function, with how many references to the os package it resolved: a scan that
// resolved none was blind.
func forbiddenRefs(fset *token.FileSet, files []*ast.File) (hits []string, osUses int) {
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{
		Importer:    importer.ForCompiler(fset, "source", nil),
		Error:       func(error) {}, // the other platform's files do not all type-check here
		FakeImportC: true,
	}
	_, _ = conf.Check("agent", fset, files, info)
	for id, obj := range info.Uses {
		fn, ok := obj.(*types.Func)
		if !ok || fn.Pkg() == nil {
			continue
		}
		path := fn.Pkg().Path()
		if path == "os" {
			osUses++
		}
		bad := false
		if recv := fn.Type().(*types.Signature).Recv(); recv != nil {
			t := recv.Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			if n, ok := t.(*types.Named); ok && path == "os" && n.Obj().Name() == "Root" {
				bad = in(forbiddenRoot, fn.Name())
			}
		} else {
			bad = in(forbiddenPathFuncs[path], fn.Name())
		}
		if bad {
			hits = append(hits, fset.Position(id.Pos()).String()+" "+path+"."+fn.Name())
		}
	}
	return hits, osUses
}

// The agent opens, reads and walks a path it did not create through
// safeopen_*.go and nowhere else (the helpers of safeio.go are built on them): a
// plain os.Open follows a symlink and blocks on a FIFO. The scan resolves
// identifiers with go/types, so an aliased import, a dot import and a method
// value are found as well as a plain call.
func TestOnlySafeOpenOpensPaths(t *testing.T) {
	for _, goos := range []string{runtime.GOOS, "windows"} {
		ctx := build.Default
		ctx.GOOS = goos
		ctx.CgoEnabled = false
		pkg, err := ctx.ImportDir(".", 0)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		var files []*ast.File
		for _, n := range pkg.GoFiles {
			if strings.HasPrefix(n, "safeopen_") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(".", n), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		hits, osUses := forbiddenRefs(fset, files)
		if osUses == 0 {
			t.Fatalf("%s: the scan resolved no use of package os: it is blind", goos)
		}
		if len(hits) > 0 {
			t.Errorf("%s: a path is opened outside safeOpen: %s", goos, strings.Join(hits, ", "))
		}
	}
}

// The control: each spelling of a forbidden reference is found (red if
// forbiddenRefs stops resolving aliases, dot imports, function values, the
// os.Root methods or any listed package), and allowed ones are not.
func TestForbiddenRefsFindsEverySpelling(t *testing.T) {
	src := `package agent

import (
	"io/fs"
	"io/ioutil"
	. "os"
	o "os"
	"path/filepath"
)

func f(root *o.Root) {
	_, _ = o.Open("a")                       // aliased import
	_, _ = Open("b")                         // dot import
	g := o.ReadFile                          // function value
	_ = g
	_, _ = root.Open("c")                    // method of os.Root
	open := root.OpenFile                    // method value
	_ = open
	_, _ = o.ReadDir("d")
	_ = o.WriteFile("e", nil, 0)
	_, _ = o.Create("f")
	_ = filepath.WalkDir("g", nil)
	_ = filepath.Walk("h", nil)
	_, _ = filepath.Glob("i")
	_ = fs.WalkDir(nil, "j", nil)
	_, _ = fs.ReadFile(nil, "k")
	_, _ = ioutil.ReadFile("l")
	_, _ = o.Stat("allowed")
	_ = o.Remove("allowed")
	_ = filepath.Join("allowed")
	var file *o.File
	_, _ = file.ReadDir(-1) // reading an open descriptor is not a path
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	hits, _ := forbiddenRefs(fset, []*ast.File{f})
	want := []string{
		"os.Open", "os.Open", "os.ReadFile", "os.Open", "os.OpenFile", "os.ReadDir", "os.WriteFile",
		"os.Create", "path/filepath.WalkDir", "path/filepath.Walk", "path/filepath.Glob",
		"io/fs.WalkDir", "io/fs.ReadFile", "io/ioutil.ReadFile",
	}
	got := map[string]int{}
	for _, h := range hits {
		got[h[strings.LastIndex(h, " ")+1:]]++
	}
	need := map[string]int{}
	for _, w := range want {
		need[w]++
	}
	for k, n := range need {
		if got[k] != n {
			t.Errorf("%s found %d times, want %d (hits: %v)", k, got[k], n, hits)
		}
	}
	if len(hits) != len(want) {
		t.Errorf("%d hits, want %d: %v", len(hits), len(want), hits)
	}
}
