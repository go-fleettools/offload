package agent

import (
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// pathSinkPkgs are the packages whose package-level functions take a path, a
// program or a directory: reaching one of them (other than a pureFuncs row) from
// a function of a dependency is how that function opens a path.
var pathSinkPkgs = map[string]bool{
	"os": true, "io/ioutil": true, "syscall": true, "path/filepath": true, "os/exec": true,
}

// funcKey spells a function as openingFuncs does: "<pkg>.<Func>" or
// "<pkg>.<Type>.<Method>".
func funcKey(fn *types.Func) string {
	if fn.Pkg() == nil {
		return fn.Name()
	}
	sig, _ := fn.Type().(*types.Signature)
	if sig != nil && sig.Recv() != nil {
		rt := sig.Recv().Type()
		if p, ok := rt.(*types.Pointer); ok {
			rt = p.Elem()
		}
		if n, ok := rt.(*types.Named); ok {
			return fn.Pkg().Path() + "." + n.Obj().Name() + "." + fn.Name()
		}
	}
	return fn.Pkg().Path() + "." + fn.Name()
}

// isPathSink says whether a use of fn is a function that opens, creates,
// removes or runs something by name.
func isPathSink(fn *types.Func) bool {
	if fn.Pkg() == nil {
		return false
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		return false
	}
	key := funcKey(fn)
	if key == "time.LoadLocation" {
		return true
	}
	return pathSinkPkgs[fn.Pkg().Path()] && !pureFuncs[key]
}

// reachingFuncs type-checks the package at the version go.mod pins (the module
// cache, found through go/build in module mode) and returns the key of every
// exported function, and exported method of an exported type, from which a
// path sink is reachable through calls inside the package. Calls through an
// interface are not followed: a dispatch that opens a path is a function the
// package's own code calls by name on some concrete type, which is.
func reachingFuncs(t *testing.T, pkgPath string) []string {
	t.Helper()
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	defer func() { build.Default.CgoEnabled = cgo }()

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	bp, err := build.Default.Import(pkgPath, wd, 0)
	if err != nil {
		t.Fatalf("%s: %v", pkgPath, err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, n := range bp.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(bp.Dir, n), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatalf("%s: no Go file read from %s", pkgPath, bp.Dir)
	}
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
	pkg, err := conf.Check(pkgPath, fset, files, info)
	if err != nil {
		t.Fatalf("%s: %v", pkgPath, err)
	}

	callees := map[string]map[string]bool{}
	direct := map[string]bool{}
	exported := map[string]bool{}
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			self, ok := info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			key := funcKey(self)
			callees[key] = map[string]bool{}
			if self.Exported() {
				exported[key] = true
				if sig, ok := self.Type().(*types.Signature); ok && sig.Recv() != nil {
					rt := sig.Recv().Type()
					if p, ok := rt.(*types.Pointer); ok {
						rt = p.Elem()
					}
					if n, ok := rt.(*types.Named); ok && !n.Obj().Exported() {
						delete(exported, key)
					}
				}
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				fn, ok := info.Uses[id].(*types.Func)
				if !ok {
					return true
				}
				if isPathSink(fn) {
					direct[key] = true
				}
				if fn.Pkg() == pkg {
					callees[key][funcKey(fn)] = true
				}
				return true
			})
		}
	}
	reach := map[string]bool{}
	for k := range direct {
		reach[k] = true
	}
	for changed := true; changed; {
		changed = false
		for k, cs := range callees {
			if reach[k] {
				continue
			}
			for c := range cs {
				if reach[c] {
					reach[k] = true
					changed = true
					break
				}
			}
		}
	}
	var out []string
	for k := range reach {
		if exported[k] {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// reachExempt are exported functions of a dependency from which a path sink is
// reachable and that are NOT findings, each with the reason.
//
// These reach os.OpenFile only through the completion debug log (CompErrorln ->
// CompDebug), whose path is the user's own $BASH_COMP_DEBUG_FILE, set in the
// environment of the process that runs the command: the user is not the
// adversary of their own machine (series 13, not blocking). The direct
// references to CompDebug, CompError and the like stay findings.
var reachExempt = map[string]string{
	hamadryadCobra + ".Command.Execute":         "reaches the debug log only through __complete; path is the user's $BASH_COMP_DEBUG_FILE",
	hamadryadCobra + ".Command.ExecuteC":        "same as Execute",
	hamadryadCobra + ".Command.ExecuteContext":  "same as Execute",
	hamadryadCobra + ".Command.ExecuteContextC": "same as Execute",
	hamadryadCobra + ".GeneratePrebuilt":        "runs help, which reaches the debug log as Execute does",
	hamadryadCobra + ".VerifyPrebuilt":          "calls GeneratePrebuilt",
}

// TestEveryOpeningFuncOfADependencyIsNamed derives, from the source of each
// allowed dependency package at the version go.mod pins, every exported
// function that reaches a path sink, and requires each to be a row of
// openingFuncs (or a reasoned row of reachExempt). The set is derived, never
// written by hand: a hand list was the defect (series 13). Deleting a row of
// openingFuncs turns this test red.
func TestEveryOpeningFuncOfADependencyIsNamed(t *testing.T) {
	derivedAny := false
	derived := map[string]bool{}
	for _, p := range dependencyPkgs {
		for _, k := range reachingFuncs(t, p) {
			derived[k] = true
			derivedAny = true
			if openingFuncs[k] {
				continue
			}
			if _, ok := reachExempt[k]; ok {
				continue
			}
			t.Errorf("%s reaches a path sink and is not a row of openingFuncs", k)
		}
	}
	if !derivedAny {
		t.Fatal("the derivation found nothing: it did not read the package")
	}
	// The opposite direction: a hamadryad row that nothing derives is stale.
	for k := range openingFuncs {
		if strings.HasPrefix(k, "github.com/go-hamadryad/") && !derived[k] {
			t.Errorf("openingFuncs row %s is reached by nothing derived: stale or unreadable", k)
		}
	}
	for k, why := range reachExempt {
		if why == "" {
			t.Errorf("reachExempt row %s has no reason", k)
		}
	}
}
