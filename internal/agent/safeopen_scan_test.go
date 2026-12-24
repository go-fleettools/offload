package agent

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The scan is a deny-list turned inside out: EVERY function of the packages that
// take a path (or run a program, or open a connection) is a finding, except the
// ones named in allowedPathFuncs below, each with the reason it is safe where it
// is. A new function of the standard library that opens a path is therefore
// caught the day it is used, not the day someone remembers to list it.
var trackedPkgs = []string{
	"os", "syscall", "io/ioutil", "io/fs", "path/filepath", "os/exec", "archive/zip",
	"archive/tar", "plugin", "net", "net/http",
}

// trackedPrefixes are packages by prefix (debug/elf, debug/macho, ...).
var trackedPrefixes = []string{"debug/"}

// methodTypes are the types whose methods take a path (a Root and the file
// systems): every method of them is a finding. Methods of *os.File, FileInfo
// and DirEntry are not: they act on a descriptor that is already open.
var methodTypes = []string{
	"os.Root", "io/fs.FS", "io/fs.ReadFileFS", "io/fs.ReadDirFS", "io/fs.GlobFS",
	"io/fs.StatFS", "io/fs.SubFS",
	// these take a path, a program or an address as a method too
	"net.Dialer", "net.ListenConfig", "net.Resolver", "net/http.Dir", "net/http.Client",
	"net/http.Transport", "net/http.Server", "os/exec.Cmd",
}

// harmlessTypes are the types of the packages whose every type is a finding
// (typeFlagged) that name no path, program or address: values of an open
// descriptor, metadata, errors. Every other type of those packages needs a row.
var harmlessTypes = map[string]bool{
	"os.File": true, "os.FileInfo": true, "os.FileMode": true, "os.DirEntry": true,
	"os.PathError": true, "os.LinkError": true, "os.SyscallError": true, "os.Signal": true,
	"os.Process": true, "os.ProcessState": true,
	"io/fs.File": true, "io/fs.FileInfo": true, "io/fs.FileMode": true, "io/fs.DirEntry": true,
	"io/fs.PathError": true, "io/fs.WalkDirFunc": true,
	"os/exec.ExitError": true, "os/exec.Error": true,
}

// typeFlagged reports whether a use of the type is a finding: the types that
// carry a path-taking method (methodTypes), and every type of the packages that
// do file, program and network work, apart from harmlessTypes. The types of
// syscall, archive/*, debug/* and net (Conn, Addr, IP...) are data or act on an
// open stream.
func typeFlagged(path, name string) bool {
	full := path + "." + name
	if slices.Contains(methodTypes, full) {
		return true
	}
	switch path {
	case "syscall":
		// A literal syscall.LazyDLL{Name: path} loads a library by path and
		// NewProc(..).Call reaches any Win32 entry point, with no function of
		// syscall named: the types are the finding (NewLazyDLL and LoadDLL are
		// functions of a tracked package and are found as such).
		return name == "LazyDLL" || name == "DLL" || name == "LazyProc" || name == "Proc"
	case "os", "io/fs", "os/exec", "path/filepath", "io/ioutil", "net/http", "plugin":
		return !harmlessTypes[full]
	}
	return false
}

// pureVars are the package variables of a tracked package that name no path:
// every other package variable of one (http.DefaultClient, http.DefaultTransport)
// is a finding, because it is a way to dial or serve that no function names.
func pureVar(path, name string) bool {
	return strings.HasPrefix(name, "Err") || name == "SkipDir" || name == "SkipAll" ||
		(path == "os" && (name == "Args" || name == "Stdin" || name == "Stdout" || name == "Stderr" || name == "Interrupt" || name == "Kill"))
}

func tracked(path string) bool {
	if slices.Contains(trackedPkgs, path) {
		return true
	}
	for _, p := range trackedPrefixes {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// allowedPathFuncs names what the module may call, by package directory (from
// the module root) and symbol. Every entry says why it cannot be used to follow
// a symlink onto, or to block on, a file someone else controls. The files
// internal/agent/safeopen_unix.go and safeopen_windows.go (safePathFiles, judged
// by the real file name) are the safe path itself: their path rows are exempt.
var allowedPathFuncs = map[string]string{
	// metadata: nothing is opened, so a swapped file changes the answer and never
	// what is read, written or blocked on
	"internal/agent os.Lstat": "metadata of the path itself; links are not followed",
	"internal/agent os.Stat":  "metadata only; nothing is opened, a FIFO is not blocked on",
	// statfs follows symlinks on purpose: ~/.cache may point at another disk, and
	// that disk is the one to judge. It reads counters, never file content.
	"internal/agent syscall.Statfs": "free-space counters of the state directory's filesystem; nothing is opened or read",
	"internal/tree os.Lstat":        "metadata of the path itself; links are not followed",
	"internal/tree os.Stat":         "metadata only; nothing is opened",
	"internal/client os.Stat":       "metadata only; nothing is opened",
	"internal/client os.Lstat":      "metadata of the path itself; links are not followed",
	// names acted on, never followed
	"internal/agent os.Remove":     "unlink acts on the name, never follows a link",
	"internal/agent os.Rename":     "renames the name, never follows a link",
	"internal/client os.Rename":    "renames a name of the user's own run, never follows a link",
	"internal/agent os.Chtimes":    "times of names the agent itself created in its own directories",
	"internal/agent os.Mkdir":      "creates a directory; fails on anything that exists",
	"internal/tree os.Mkdir":       "creates a directory; fails on anything that exists",
	"internal/agent os.MkdirAll":   "directories of the agent's own tree; the locks directory is judged after (CheckLocksDir)",
	"internal/agent os.CreateTemp": "creates a fresh file (O_EXCL) in the agent's own directory",
	"internal/client os.MkdirAll":  "local directories of the user's own run",
	"internal/client os.MkdirTemp": "creates a fresh 0700 directory (O_EXCL)",
	"internal/client os.RemoveAll": "removes names, never follows a link",
	// opens
	"internal/tree os.OpenFile":   "SafeCreate opens O_NOFOLLOW|O_NONBLOCK and then fstat-checks a regular file",
	"internal/tree os.Open":       "client side: HashFile of the user's own tree, regular by Lstat just before; the user is not the adversary of their own machine",
	"internal/client os.Open":     "a local file the user named (the client is not the trust boundary)",
	"internal/client os.ReadFile": "a local file the user named",
	// the program, the flock and the formats: no path is opened by them
	"internal/agent os/exec.CommandContext":   "runs the job's argv in the agent's own run directory",
	"internal/client os/exec.CommandContext":  "runs ssh/scp of the user's own machine",
	"internal/tree os/exec.Command":           "runs git -C <root> of the user's own tree",
	"internal/tree os/exec.Cmd.Run":           "runs the git command above; the program is fixed",
	"internal/cli os/exec.Command":            "offload hook: runs git cat-file and git diff with -C <module root above the tool call's cwd>, the user's own tree",
	"internal/cli os/exec.Cmd.Run":            "runs the git commands above; the program is fixed",
	"internal/agent os/exec.Cmd.Start":        "starts the job built by exec.CommandContext above",
	"internal/agent os/exec.Cmd.Wait":         "waits for that job",
	"internal/client os/exec.Cmd.Run":         "runs the ssh/scp command built above",
	"internal/client os/exec.Cmd.Start":       "starts the ssh/scp command built above",
	"internal/client os/exec.Cmd.Wait":        "waits for that command",
	"internal/client os/exec.Cmd.StdinPipe":   "a pipe to that command, no path",
	"internal/client os/exec.Cmd.StdoutPipe":  "a pipe from that command, no path",
	"internal/agent syscall.Flock":            "locks a descriptor that safeOpen already opened",
	"internal/agent archive/tar.NewWriter":    "writes to a pipe, opens nothing",
	"internal/tree archive/tar.NewReader":     "reads an open stream; every entry goes through CleanRel and SafeCreate",
	"internal/agent io/fs.FileInfoToDirEntry": "wraps a FileInfo already read",
	// the build-cache pressure trim (gocachetrim.go): the cache directory is opened
	// once, after realChain, and every later name is resolved by that os.Root, which
	// refuses any path or link leaving it
	"internal/agent os.OpenRoot":       "opens the cache directory once, after realChain; every name below is resolved inside it",
	"internal/agent os.Root#type":      "holds the opened cache directory; no path of its own",
	"internal/agent os.Root.OpenRoot":  "a 2-hex subdirectory of the cache, Lstat-checked as a directory; the root refuses escapes",
	"internal/agent os.Root.Lstat":     "metadata inside the root; links are not followed",
	"internal/agent os.Root.Chmod":     "makes a read-only entry of the Go cache removable, inside the root",
	"internal/agent os.Root.FS":        "read-only view of the root, used to list a directory",
	"internal/agent os.Root.Close":     "closes the root",
	"internal/agent os.Root.Name":      "the directory name the root was opened with",
	"internal/agent os.Root.Remove":    "unlinks one name inside the root (a file, a link or an emptied directory); the root refuses escapes",
	"internal/agent os.Root.RemoveAll": "removes a name inside the root; the root refuses escapes",
	"internal/agent os.Root.Stat":      "metadata of the opened directory itself (\".\"), to check it is the one that was Lstat'ed",
	"internal/agent os.SameFile":       "compares two FileInfo already read (device and inode); opens nothing",
	"internal/agent os.Root.Rename":    "moves a directory of a tree being removed nearer its top, both names inside the root; the root refuses escapes",
	"internal/agent io/fs.ReadDir":     "lists a directory of an os.Root's FS, which cannot leave the root",
	"internal/cli debug/elf.Open":      "reads the header of the binary the user named",
	// startbench: a benchmark the user runs on their own machine, on binaries they
	// named and in an output directory they chose. It is not the remote agent, so
	// the user is not an adversary of their own files; every name below is the
	// user's own, none arrives over the wire.
	// test --delegate: runs a program of the user's own machine that the user's own
	// allow-list under os.UserConfigDir names; nothing arrives over the wire.
	"internal/cli os.Open":                         "opens read-only the allow-list under os.UserConfigDir (a regular file, refused when group- or world-writable, read through a 64 KiB limit)",
	"internal/cli path/filepath.EvalSymlinks":      "resolves the delegate and each allow-list entry so a link and its target are the same file; the result is compared, never opened",
	"internal/cli os/exec.CommandContext":          "runs the delegate: an absolute, allow-listed, regular file not writable by others; no shell, its arguments are the user's own",
	"internal/cli os.MkdirAll":                     "the user's own output directory (--dir) and the launcher cache under os.UserCacheDir",
	"internal/cli os.Stat":                         "metadata of a file the user named; nothing is opened",
	"internal/cli os.Remove":                       "unlinks the launcher file this command created; acts on the name, never follows a link",
	"internal/cli os.Chmod":                        "marks the launcher this command just created runnable (0700)",
	"internal/cli os.CreateTemp":                   "creates a fresh launcher file (O_EXCL) in the user's own cache directory",
	"internal/startbench os.Open":                  "opens read-only a /proc or /sys file of the user's own machine, or the stdin file the user named",
	"internal/startbench os.ReadFile":              "reads a /proc or /sys file of the user's own machine; an unreadable one reads as unknown",
	"internal/startbench os.CreateTemp":            "creates a fresh file (O_EXCL) for the output of perf, removed after",
	"internal/startbench os.OpenFile":              "creates a fresh copy of a program the client shipped (O_EXCL, in a directory made just before), refused unless its sha256 matches",
	"internal/startbench os.MkdirTemp":             "makes the private directory (0700) that holds the byte-identical copies of one run",
	"internal/startbench os.RemoveAll":             "removes the copies directory this run made; acts on the name it created",
	"internal/startbench os.Remove":                "unlinks the perf output file created above; acts on the name",
	"internal/startbench os/exec.Command":          "runs the benchmarked binary the user named, in their own directory; startbench exists to start it",
	"internal/startbench os/exec.Cmd.Run":          "runs that command, or perf, and waits",
	"internal/startbench os/exec.Cmd#type":         "the command value above; no path is opened by the type",
	"internal/startbench syscall.RawSyscall":       "the one use, in pin_linux.go (reviewed; the row names the package, not the file): the number is the constant SYS_SCHED_SETAFFINITY with pid 0 (the calling thread) and a mask held in a local array; no path, no descriptor",
	"internal/startbench os/exec.LookPath":         "finds perf on the user's own PATH; nothing is opened by the program",
	"internal/startbench debug/buildinfo.ReadFile": "reads the module build info of the binary the user named",
	"internal/client debug/pe.NewFile":             "parses an open file",
	// offload-perfstat: the root wrapper sudoers lets through (--pmu-sudo). It
	// opens no path: every program it runs is an absolute path fixed in the
	// source (perf, setpriv, env) or itself, and the only user-chosen words are
	// the arguments of the measured program, after the last "--".
	"internal/perfstat os.Pipe":           "the pipe that carries perf's --log-fd counters back; no path",
	"internal/perfstat os/exec.Command":   "runs perf at its fixed absolute path (Paths.Perf), with the fixed event list; the measured program is only an argument after --",
	"internal/perfstat os/exec.Cmd.Start": "starts that perf command",
	"internal/perfstat os/exec.Cmd.Wait":  "waits for it",
	"internal/perfstat syscall.Exec":      "replaces the wrapper's second stage by setpriv at its fixed absolute path, after every descriptor above 2 is closed",
	"internal/perfstat syscall.Syscall":   "close_range(2) (the constant number 436) over descriptors 3 and up; no path, no buffer",
	"internal/perfstat syscall.Close":     "the fallback of close_range: closes descriptors 3.. by number; no path",
	"cmd/offload-perfstat os.Geteuid":     "reads the process's own effective uid so the wrapper can refuse to run unless it is root",
}

// pureFuncs are functions of the tracked packages that never touch a file: they
// work on the text of a name, on the process, or on an error. They are not
// findings. (filepath.Abs asks the working directory, not the path.)
var pureFuncs = map[string]bool{
	"path/filepath.Join": true, "path/filepath.Base": true, "path/filepath.Dir": true,
	"path/filepath.Clean": true, "path/filepath.Ext": true, "path/filepath.Split": true,
	"path/filepath.Rel": true, "path/filepath.IsAbs": true, "path/filepath.ToSlash": true,
	"path/filepath.FromSlash": true, "path/filepath.VolumeName": true, "path/filepath.Match": true,
	"path/filepath.SplitList": true, "path/filepath.IsLocal": true, "path/filepath.Abs": true,
	"os.Getenv": true, "os.Exit": true, "os.Getpid": true, "os.Getuid": true, "os.Getgid": true,
	"os.IsNotExist": true, "os.IsExist": true, "os.IsPermission": true, "os.Environ": true,
	"os.LookupEnv": true, "os.Getwd": true, "os.Hostname": true, "os.UserHomeDir": true,
	"os.UserConfigDir": true, "os.UserCacheDir": true, "os.Executable": true,
	"os.NewSyscallError": true, "os.NewFile": true, "os.Expand": true, "os.ExpandEnv": true,
	// os.Setenv is NOT pure: ZONEINFO, SSL_CERT_FILE and the like steer what a
	// later time.LoadLocation or crypto call opens, so a use is a finding.
	"os.Unsetenv":    true,
	"syscall.Getpid": true, "syscall.Getuid": true, "syscall.Umask": true, "syscall.Kill": true,
	"syscall.Exit": true, "syscall.Getenv": true,
}

// openingFuncs are functions of packages that are otherwise inert but that open a
// path: time.LoadLocation reads $ZONEINFO or the system zoneinfo directory, by a
// plain open. A use is a finding like any tracked function.
//
// A method is keyed "<package>.<Type>.<Method>". The hamadryad rows are the
// path-taking functions of v0.16.3 (cobra/*_completions.go: os.Create(filename);
// cobra/completions.go: os.OpenFile on $BASH_COMP_DEBUG_FILE). The list is NOT
// kept complete by hand: TestEveryOpeningFuncOfADependencyIsNamed derives the
// functions that reach a path sink from the dependency's source and fails on any
// that is missing here or in reachExempt.
var openingFuncs = map[string]bool{
	"time.LoadLocation":                                             true,
	hamadryadCobra + ".CompDebug":                                   true,
	hamadryadCobra + ".CompDebugln":                                 true,
	hamadryadCobra + ".CompError":                                   true,
	hamadryadCobra + ".CompErrorln":                                 true,
	hamadryadCobra + ".Command.GenBashCompletionFile":               true,
	hamadryadCobra + ".Command.GenBashCompletionFileV2":             true,
	hamadryadCobra + ".Command.GenZshCompletionFile":                true,
	hamadryadCobra + ".Command.GenZshCompletionFileNoDesc":          true,
	hamadryadCobra + ".Command.GenFishCompletionFile":               true,
	hamadryadCobra + ".Command.GenPowerShellCompletionFile":         true,
	hamadryadCobra + ".Command.GenPowerShellCompletionFileWithDesc": true,
}

const hamadryadCobra = "github.com/go-hamadryad/hamadryad/cobra"

// ref is one finding of the scan. pos is the REAL position of the reference (a
// //line directive does not move it) and file the real file name.
type ref struct{ pos, sym, file string }

// realPos is the position of pos in the file as it is on disk: PositionFor with
// adjusted=false ignores //line directives, so a file cannot rename itself.
func realPos(fset *token.FileSet, pos token.Pos) token.Position { return fset.PositionFor(pos, false) }

// pathRefs type-checks files and returns every reference (a call, a function
// value, through any import alias or a dot import, a method value) to a function
// of a tracked package, and how many references to tracked packages it
// resolved: a scan that resolved none of a file set that imports one was blind.
func pathRefs(fset *token.FileSet, files []*ast.File, imp types.Importer) (refs []ref, resolved int, importErrs []string) {
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
	conf := types.Config{
		Importer: imp,
		// every platform is type-checked against its own standard library, so
		// ANY type error leaves uses unresolved: that is blindness
		Error:       func(err error) { importErrs = append(importErrs, err.Error()) },
		FakeImportC: true,
	}
	_, _ = conf.Check("pkg", fset, files, info)
	for id, obj := range info.Uses {
		// A USE of a type is a finding, in whatever spelling (a variable, a
		// literal, new(T), an alias, an embedding, a conversion such as
		// http.Dir("/"), an interface of the package): a method called through an
		// interface or an alias never names its receiver type, but the value had
		// to be made from the type somewhere in the module.
		if tn, ok := obj.(*types.TypeName); ok && tn.Pkg() != nil && typeFlagged(tn.Pkg().Path(), tn.Name()) {
			resolved++
			p := realPos(fset, id.Pos())
			refs = append(refs, ref{p.String(), tn.Pkg().Path() + "." + tn.Name() + "#type", p.Filename})
			continue
		}
		if v, ok := obj.(*types.Var); ok && !v.IsField() && v.Pkg() != nil && tracked(v.Pkg().Path()) &&
			v.Parent() == v.Pkg().Scope() && !pureVar(v.Pkg().Path(), v.Name()) {
			resolved++
			p := realPos(fset, id.Pos())
			refs = append(refs, ref{p.String(), v.Pkg().Path() + "." + v.Name(), p.Filename})
			continue
		}
		fn, ok := obj.(*types.Func)
		if !ok || fn.Pkg() == nil {
			continue
		}
		path := fn.Pkg().Path()
		sym := path + "." + fn.Name()
		if recv := fn.Type().(*types.Signature).Recv(); recv != nil {
			t := recv.Type()
			if p, ok := t.(*types.Pointer); ok {
				t = p.Elem()
			}
			n, ok := t.(*types.Named)
			if !ok || n.Obj().Pkg() == nil {
				continue
			}
			tn := n.Obj().Pkg().Path() + "." + n.Obj().Name()
			sym = tn + "." + fn.Name()
			if openingFuncs[sym] {
				resolved++
			} else if slices.Contains(methodTypes, tn) {
				resolved++
			} else {
				continue // a method of an open descriptor, of FileInfo, of DirEntry
			}
		} else if tracked(path) {
			resolved++
			if pureFuncs[sym] {
				continue
			}
		} else if openingFuncs[sym] {
			resolved++
		} else {
			continue
		}
		p := realPos(fset, id.Pos())
		refs = append(refs, ref{p.String(), sym, p.Filename})
	}
	return refs, resolved, importErrs
}

// importsTracked reports whether a file imports a tracked package.
func importsTracked(files []*ast.File) bool {
	for _, f := range files {
		for _, s := range f.Imports {
			if tracked(strings.Trim(s.Path.Value, `"`)) {
				return true
			}
		}
	}
	return false
}

// inertStd are the standard-library packages the module may import besides the
// tracked ones: each is reviewed to open no path, run no program and dial no
// address. A package of the standard library on neither list is refused, so a
// package that opens a path and that no list above names (text/template's
// ParseFiles, crypto/tls's LoadX509KeyPair, net/rpc, os/user) is caught by its
// import, not by a list of its functions that someone has to complete.
var inertStd = []string{
	"bufio", "bytes", "cmp", "context", "crypto/rand", "crypto/sha256", "encoding/binary",
	"encoding/hex", "encoding/json", "errors", "fmt", "io", "math", "math/bits",
	// path works on the text of a slash name and opens nothing; math/rand/v2 is a
	// generator seeded by the runtime and reads no file
	"path", "math/rand/v2",
	"os/signal", "regexp", "runtime", "runtime/debug", "slices", "sort", "strconv",
	"strings", "sync", "sync/atomic", "time", "unicode/utf8",
}

// importAllowed reports whether a file of the module may import p: a tracked
// package (judged by use), an inert standard-library package, the module's own
// packages, or the named dependency.
func importAllowed(p string) bool {
	if rest, ok := strings.CutPrefix(p, "github.com/go-fleettools/offload/"); ok {
		// a package under testdata, vendor or a dot directory is importable by its
		// explicit path but is never scanned (modulePackages skips them)
		for _, seg := range strings.Split(rest, "/") {
			if skippedDir(seg) {
				return false
			}
		}
		return true
	}
	if tracked(p) || slices.Contains(inertStd, p) {
		return true
	}
	return slices.Contains(dependencyPkgs, p)
}

// unsafeFiles are the only files that may import unsafe, by the REAL file name
// (a //line directive cannot grant it), each with what it does with it. The key
// is the module-relative path, matched EXACTLY against the scanned package's
// directory joined with the file's base name: never a suffix, so a package nested
// elsewhere (internal/agent/internal/startbench) cannot borrow the allowance.
var unsafeFiles = map[string]string{
	"internal/startbench/pin_linux.go": "startbench, run by the user on their own machine, not the agent: " +
		"passes the address of a local []uint64 CPU mask to syscall.RawSyscall(SYS_SCHED_SETAFFINITY, 0, ...) " +
		"to pin the calling thread; the standard library has no wrapper and x/sys is not a dependency; " +
		"no path is opened, only a pid-0 (self) scheduling call",
}

// unsafeAllowed reports whether the file at name, in the module-relative package
// directory dir, may import unsafe.
func unsafeAllowed(dir, name string) bool {
	_, ok := unsafeFiles[filepath.ToSlash(filepath.Join(dir, filepath.Base(name)))]
	return ok
}

// forbiddenImports lists what a file must not import or declare at all: an
// import that is on no list (importAllowed; this includes the x/sys packages, cgo
// "C", unsafe (except the files of unsafeFiles) and the template packages), and
// a go:linkname.
// dir is the module-relative directory of the package the files belong to.
func forbiddenImports(fset *token.FileSet, dir string, files []*ast.File) []string {
	var out []string
	for _, f := range files {
		for _, s := range f.Imports {
			p := strings.Trim(s.Path.Value, `"`)
			if p == "unsafe" && unsafeAllowed(dir, realPos(fset, s.Pos()).Filename) {
				continue
			}
			if !importAllowed(p) {
				out = append(out, realPos(fset, s.Pos()).String()+" imports "+p+" (on no list: review it, then name it in inertStd; a package under testdata, vendor or a dot directory is never scanned)")
			}
		}
		for _, cg := range f.Comments {
			for _, c := range cg.List {
				if strings.HasPrefix(c.Text, "//go:linkname") {
					out = append(out, realPos(fset, c.Pos()).String()+" "+c.Text)
				}
			}
		}
	}
	return out
}

// skippedDir names the directories modulePackages does not read; importAllowed
// refuses an import through one, so nothing unread is ever built into the module.
func skippedDir(name string) bool {
	return name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".")
}

// modulePackages lists the directories of the module (from its root) that hold
// non-test Go files.
func modulePackages(t *testing.T) (root string, dirs []string) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && skippedDir(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			// slash form on every host: the allow-list keys and the "internal/agent"
			// test below name directories with slashes
			rel, _ := filepath.Rel(root, filepath.Dir(p))
			if dir := filepath.ToSlash(rel); !slices.Contains(dirs, dir) {
				dirs = append(dirs, dir)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return root, dirs
}

// scanGOOS are the platforms whose files are read, each type-checked against its
// own standard library.
var scanGOOS = []string{runtime.GOOS, "windows", "linux", "darwin", "freebsd", "openbsd", "netbsd"}

// unreadable lists what a package holds that go/types cannot read: cgo (CgoEnabled
// is false in the scan, so such files are not parsed), C, assembly, syso and
// other-language files.
func unreadable(root, dir, goos string, pkg *build.Package) (bad []string) {
	for _, n := range slices.Concat(pkg.CgoFiles, pkg.CFiles, pkg.CXXFiles, pkg.MFiles, pkg.HFiles, pkg.SFiles, pkg.SwigFiles, pkg.SwigCXXFiles, pkg.SysoFiles) {
		bad = append(bad, goos+": "+filepath.Join(dir, n)+" is cgo, C or assembly: the scan cannot read it")
	}
	for _, n := range pkg.IgnoredGoFiles {
		if f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, dir, n), nil, parser.ImportsOnly); err == nil {
			for _, s := range f.Imports {
				if s.Path.Value == `"C"` {
					bad = append(bad, goos+": "+filepath.Join(dir, n)+" imports C and is not read by the scan")
				}
			}
		}
	}
	return bad
}

// unscanned lists the non-test Go files of a directory that no scanned platform
// built: a custom build tag, an architecture or a GOOS outside scanGOOS. Such a
// file would reach a build the scan never read.
func unscanned(root, dir string, read map[string]bool) (bad []string) {
	ents, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		return []string{dir + ": " + err.Error()}
	}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		if !read[filepath.Join(dir, n)] {
			bad = append(bad, filepath.Join(dir, n)+" is built by no platform the scan reads (build tag, GOARCH or GOOS)")
		}
	}
	return bad
}

// Every package of the module, on every platform it builds for, calls a function
// that takes a path only through safeopen_*.go or a row of allowedPathFuncs. A
// plain os.Open follows a symlink and blocks on a FIFO. The scan resolves
// identifiers with go/types, so an aliased import, a dot import and a method
// value are found as well as a plain call. A row that nothing uses is a failure
// too, so the table cannot rot into a list of permissions nobody exercises.
// pathRefsAs type-checks files as goos: the source importer reads build.Default,
// so the platform being scanned must be the one whose standard library it
// type-checks against.
func pathRefsAs(goos string, fset *token.FileSet, files []*ast.File) ([]ref, int, []string) {
	build.Default.GOOS = goos
	defer func() { build.Default.GOOS = runtime.GOOS }()
	return pathRefs(fset, files, importer.ForCompiler(fset, "source", nil))
}

// The control of the per-platform type-check: a file that is valid on the host
// and has a type error on another scanned platform (syscall.Flock does not exist
// on windows) must fail the gate, with the platform named. Red when pathRefsAs
// stops switching build.Default.GOOS: the host alone then sees nothing wrong.
func TestTypeErrorOnAnotherGOOSFailsTheGate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture is valid only off windows: the host is the platform that fails")
	}
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	t.Cleanup(func() { build.Default.CgoEnabled = cgo })
	root := t.TempDir()
	dir := "pkg"
	if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "package pkg\n\nimport \"syscall\"\n\nvar _ = syscall.Flock\n"
	if err := os.WriteFile(filepath.Join(root, dir, "a.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	failed := map[string]bool{}
	for _, goos := range scanGOOS {
		ctx := build.Default
		ctx.GOOS = goos
		ctx.CgoEnabled = false
		pkg, err := ctx.ImportDir(filepath.Join(root, dir), 0)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		var files []*ast.File
		for _, n := range pkg.GoFiles {
			f, err := parser.ParseFile(fset, filepath.Join(root, dir, n), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		if _, _, errs := pathRefsAs(goos, fset, files); len(errs) > 0 {
			failed[goos] = true
		}
	}
	if !failed["windows"] {
		t.Errorf("a type error on windows did not fail the gate (failed on %v)", failed)
	}
	if failed[runtime.GOOS] {
		t.Errorf("the fixture must be valid on the host %s: %v", runtime.GOOS, failed)
	}
}

// safePathFiles are the two files that are the safe path itself: their path rows
// are exempt. The exemption is judged by the REAL file name (a //line directive
// cannot grant it) and names exactly these files, not a prefix.
var safePathFiles = map[string]bool{
	"internal/agent/safeopen_unix.go":    true,
	"internal/agent/safeopen_windows.go": true,
}

// scanPackage reads one package of the module as goos and returns its findings:
// unreadable files, forbidden imports and every reference to a path function that
// no row of allowedPathFuncs names. An error means the scan itself was blind.
func scanPackage(root, dir, goos string, read, used map[string]bool) (bad []string, err error) {
	ctx := build.Default
	ctx.GOOS = goos
	ctx.CgoEnabled = false
	pkg, err := ctx.ImportDir(filepath.Join(root, dir), 0)
	if err != nil {
		if _, none := err.(*build.NoGoError); none {
			return nil, nil
		}
		return nil, err
	}
	bad = append(bad, unreadable(root, dir, goos, pkg)...)
	fset := token.NewFileSet()
	var files []*ast.File
	for _, n := range pkg.GoFiles {
		read[filepath.Join(dir, n)] = true
		f, err := parser.ParseFile(fset, filepath.Join(root, dir, n), nil, parser.ParseComments)
		if err != nil {
			return nil, err
		}
		// the safe path itself is type-checked and held to the forbidden
		// imports like every file; only its path rows are exempt (below)
		files = append(files, f)
	}
	bad = append(bad, forbiddenImports(fset, dir, files)...)
	// the source importer reads build.Default: the platform being scanned
	// must be the one whose standard library it type-checks against
	refs, resolved, importErrs := pathRefsAs(goos, fset, files)
	if len(importErrs) > 0 {
		return nil, fmt.Errorf("%s/%s: the scan could not import a package, so its uses are unresolved: %v", goos, dir, importErrs)
	}
	if resolved == 0 && importsTracked(files) {
		return nil, fmt.Errorf("%s/%s: the scan resolved no use of a tracked package: it is blind", goos, dir)
	}
	for _, r := range refs {
		if safePathFiles[filepath.ToSlash(filepath.Join(dir, filepath.Base(r.file)))] {
			continue // the safe path itself
		}
		key := dir + " " + r.sym
		if _, ok := allowedPathFuncs[key]; ok {
			used[key] = true
			continue
		}
		bad = append(bad, goos+": "+r.pos+" "+r.sym+" (add "+`"`+key+`"`+" with its reason, or use safeOpen)")
	}
	return bad, nil
}

func TestEveryPathFunctionIsNamed(t *testing.T) {
	// the source importer reads build.Default: without cgo it never needs a C
	// compiler to import os/user (a dependency of archive/tar)
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	t.Cleanup(func() { build.Default.CgoEnabled = cgo })
	root, dirs := modulePackages(t)
	if len(dirs) < 4 {
		t.Fatalf("found only %v: the scan is blind", dirs)
	}
	used := map[string]bool{}
	read := map[string]bool{}
	var bad []string
	for _, goos := range scanGOOS {
		for _, dir := range dirs {
			found, err := scanPackage(root, dir, goos, read, used)
			if err != nil {
				t.Fatal(err)
			}
			bad = append(bad, found...)
		}
	}
	for _, dir := range dirs {
		bad = append(bad, unscanned(root, dir, read)...)
	}
	sort.Strings(bad)
	bad = slices.Compact(bad)
	if len(bad) > 0 {
		t.Errorf("a function that takes a path is not named:\n%s", strings.Join(bad, "\n"))
	}
	for k := range allowedPathFuncs {
		if !used[k] {
			t.Errorf("allowedPathFuncs has a row nothing uses: %q", k)
		}
	}
}

// The control: each spelling of a path function is found (red if pathRefs stops
// resolving aliases, dot imports, function values, os.Root, fs.FS, the program
// and network packages or any tracked package), and what acts on an open
// descriptor is not.
func TestPathRefsFindsEverySpelling(t *testing.T) {
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	goos := build.Default.GOOS
	// The control names syscall.Mkfifo, which exists on unix only: import it as linux.
	build.Default.GOOS = "linux"
	t.Cleanup(func() { build.Default.CgoEnabled = cgo; build.Default.GOOS = goos })
	src := `package pkg

import (
	"archive/zip"
	"context"
	"io/fs"
	"io/ioutil"
	"net"
	"net/http"
	. "os"
	o "os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func f(root *o.Root, fsys fs.FS) {
	_, _ = o.Open("a")             // aliased import
	_, _ = Open("b")               // dot import
	g := o.ReadFile                // function value
	_ = g
	_, _ = root.Open("c")          // method of os.Root
	open := root.OpenFile          // method value
	_ = open
	_, _ = fsys.Open("d")          // method of an fs.FS
	_, _ = o.DirFS("e").(fs.ReadFileFS)
	_ = o.Truncate("f", 0)
	_ = o.Chtimes("g", time.Time{}, time.Time{})
	_ = o.Chmod("h", 0)
	_ = exec.Command("i")
	_, _ = syscall.Open("j", 0, 0)
	_ = syscall.Mkfifo("k", 0)
	_, _ = zip.OpenReader("l")
	_ = filepath.WalkDir("m", nil)
	_, _ = filepath.Glob("n")
	_, _ = ioutil.ReadFile("o")
	_ = o.Stat
	_ = exec.Cmd{Path: "p"} // a literal runs a program too
}

func more(d *net.Dialer, lc *net.ListenConfig, c *exec.Cmd, hc *http.Client) {
	_, _ = d.Dial("unix", "q")                       // method of net.Dialer
	_, _ = lc.Listen(context.Background(), "unix", "r") // method of net.ListenConfig
	_ = c.Run()                                      // method of exec.Cmd
	_, _ = http.Dir("/").Open("s")                   // method of http.Dir
	_, _ = hc.Get("t")                               // method of http.Client
	_, _ = http.DefaultClient.Get("u")               // a package variable
	_ = http.DefaultTransport
	_ = o.ErrNotExist // an error value names no path
	_ = o.Args
}

func ok(file *o.File, fi o.FileInfo, de o.DirEntry) {
	_, _ = file.ReadDir(-1) // reading an open descriptor is not a path
	_ = file.Chmod(0)
	_ = fi.Name()
	_ = de.IsDir()
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	refs, _, importErrs := pathRefs(fset, []*ast.File{f}, importer.ForCompiler(fset, "source", nil))
	if len(importErrs) > 0 {
		t.Fatalf("the control could not import: %v", importErrs)
	}
	got := map[string]int{}
	for _, r := range refs {
		if strings.HasSuffix(r.sym, "#type") {
			continue // the uses of types are pinned by TestPathRefsFindsEveryTypeSpelling
		}
		got[r.sym]++
	}
	want := map[string]int{
		"os.Open": 2, "os.ReadFile": 1, "os.Root.Open": 1, "os.Root.OpenFile": 1,
		"io/fs.FS.Open": 1, "os.DirFS": 1, "os.Truncate": 1, "os.Chtimes": 1, "os.Chmod": 1,
		"os/exec.Command": 1, "syscall.Open": 1, "syscall.Mkfifo": 1, "archive/zip.OpenReader": 1,
		"path/filepath.WalkDir": 1, "path/filepath.Glob": 1, "io/ioutil.ReadFile": 1, "os.Stat": 1,
		"net.Dialer.Dial": 1, "net.ListenConfig.Listen": 1, "os/exec.Cmd.Run": 1,
		"net/http.Dir.Open": 1, "net/http.Client.Get": 2, "net/http.DefaultClient": 1,
		"net/http.DefaultTransport": 1,
	}
	for k, n := range want {
		if got[k] != n {
			t.Errorf("%s found %d times, want %d (found: %v)", k, got[k], n, got)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s found, which acts on an open descriptor or is not a path", k)
		}
	}
	// the other findings of the scan
	src2 := "package pkg\n\nimport _ \"golang.org/x/sys/unix\"\nimport _ \"text/template\"\nimport _ \"html/template\"\nimport _ \"unsafe\"\n\n//go:linkname x runtime.x\nvar x int\n"
	f2, err := parser.ParseFile(fset, "y.go", src2, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	if got := forbiddenImports(fset, "internal/pkg", []*ast.File{f2}); len(got) != 5 {
		t.Errorf("x/sys, template, html/template, unsafe imports and go:linkname: found %v, want all five", got)
	}
}

// unsafe is allowed in the named file only: the same source under any other name,
// or under the same name in any other package directory (a package nested inside
// the agent included), stays a finding, so the allowance is not a way in for the
// rest of the module.
func TestUnsafeIsAllowedInItsNamedFileOnly(t *testing.T) {
	const src = "package pkg\n\nimport \"unsafe\"\n\nvar _ unsafe.Pointer\n"
	for _, c := range []struct {
		dir, name string
		want      int
	}{
		{"internal/startbench", "pin_linux.go", 0},
		{"internal/startbench", "pin_linux.go.evil", 1},
		{"internal/startbench", "other.go", 1},
		{"internal/startbench", "xpin_linux.go", 1},
		{"internal/agent", "pin_linux.go", 1},
		{"internal/agent/internal/startbench", "pin_linux.go", 1},
		{"x/internal/startbench", "pin_linux.go", 1},
		{"startbench", "pin_linux.go", 1},
	} {
		fset := token.NewFileSet()
		// the parsed name carries a root, as the real scan's does
		f, err := parser.ParseFile(fset, filepath.Join("/r", c.dir, c.name), src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		if got := forbiddenImports(fset, c.dir, []*ast.File{f}); len(got) != c.want {
			t.Errorf("%s/%s: %d findings, want %d: %v", c.dir, c.name, len(got), c.want, got)
		}
	}
}

// The evasions of a gate that judged methods by their static receiver type: each
// fixture reaches a method of a tracked type without ever writing the call on
// that type, through an interface, an alias or an allocation. Each must be found
// as a use of the type, and the spellings that touch only an open descriptor must
// not.
func TestPathRefsFindsEveryTypeSpelling(t *testing.T) {
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	goos := build.Default.GOOS
	build.Default.GOOS = "linux"
	t.Cleanup(func() { build.Default.CgoEnabled = cgo; build.Default.GOOS = goos })
	cases := []struct {
		name, src string
		want      []string
	}{
		{"http.Dir through http.FileSystem",
			"import \"net/http\"\n\nfunc f() { var fsys http.FileSystem = http.Dir(\"/\"); _, _ = fsys.Open(\"x\") }\n",
			[]string{"net/http.FileSystem#type", "net/http.Dir#type"}},
		{"net.Dialer through a local interface",
			"import \"net\"\n\ntype dialer interface{ Dial(n, a string) (net.Conn, error) }\n\nfunc f() { var d dialer = &net.Dialer{}; _, _ = d.Dial(\"unix\", \"x\") }\n",
			[]string{"net.Dialer#type"}},
		{"exec.Cmd literal through an alias",
			"import \"os/exec\"\n\ntype C = exec.Cmd\n\nfunc f() { c := &C{Path: \"p\"}; _ = c.Run() }\n",
			[]string{"os/exec.Cmd#type"}},
		{"new(exec.Cmd)",
			"import \"os/exec\"\n\nfunc f() { c := new(exec.Cmd); _ = c.Run() }\n",
			[]string{"os/exec.Cmd#type"}},
		{"var c exec.Cmd",
			"import \"os/exec\"\n\nfunc f() { var c exec.Cmd; _ = c.Run() }\n",
			[]string{"os/exec.Cmd#type"}},
		{"an embedded os.Root",
			"import \"os\"\n\ntype s struct{ *os.Root }\n",
			[]string{"os.Root#type"}},
		{"a descriptor is not a path",
			"import \"os\"\n\nfunc f(file *os.File, fi os.FileInfo, m os.FileMode) {}\n",
			nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "x.go", "package pkg\n\n"+c.src, 0)
			if err != nil {
				t.Fatal(err)
			}
			refs, _, errs := pathRefs(fset, []*ast.File{f}, importer.ForCompiler(fset, "source", nil))
			if len(errs) > 0 {
				t.Fatalf("the fixture does not type-check: %v", errs)
			}
			var got []string
			for _, r := range refs {
				if strings.HasSuffix(r.sym, "#type") {
					got = append(got, r.sym)
				}
			}
			slices.Sort(got)
			got = slices.Compact(got)
			want := slices.Clone(c.want)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("type uses found %v, want %v", got, want)
			}
		})
	}
}

// The import allow-list: a package of the standard library that is on no list
// (it may open a path, read a key file or run a template include) is refused at
// its import, so the gate does not depend on a list of its functions.
func TestImportOfAnUnlistedPackageIsRefused(t *testing.T) {
	for _, p := range []string{"crypto/tls", "text/template", "html/template", "net/rpc", "net/http/httputil", "os/user", "unsafe", "C", "golang.org/x/sys/unix", "example.com/other"} {
		if importAllowed(p) {
			t.Errorf("%s is allowed", p)
		}
	}
	for _, p := range []string{"os", "net/http", "fmt", "github.com/go-fleettools/offload/internal/wire", "github.com/go-hamadryad/hamadryad/cobra"} {
		if !importAllowed(p) {
			t.Errorf("%s is refused", p)
		}
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "z.go", "package pkg\n\nimport _ \"crypto/tls\"\nimport _ \"fmt\"\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := forbiddenImports(fset, "internal/pkg", []*ast.File{f}); len(got) != 1 || !strings.Contains(got[0], "crypto/tls") {
		t.Errorf("found %v, want only crypto/tls", got)
	}
}

// dependencies are the modules go.mod requires, reviewed: hamadryad is the cobra
// substitute (command-line parsing; its source is outside this scan).
var dependencies = []string{"github.com/go-hamadryad/hamadryad"}

// dependencyPkgs are the packages of those modules the module imports, and only
// those: a package below the module (cobra/gen calls os.WriteFile) is refused at
// its import until it is read and named here. The functions of these packages
// that open a path are DERIVED, not listed by hand, by
// TestEveryOpeningFuncOfADependencyIsNamed (type-checked source, transitive
// reach of os/syscall/filepath/exec functions); each is a row of openingFuncs or
// of reachExempt. Calls through an interface are not followed.
var dependencyPkgs = []string{
	"github.com/go-hamadryad/hamadryad/cobra",
	"github.com/go-hamadryad/hamadryad/pflag",
}

// The control of the file-level findings: a directory holding a cgo file, a C
// file, an assembly file, a syso object, a file behind a custom build tag, a
// file for a GOOS outside scanGOOS and a file for another architecture is
// refused for every one of them.
func TestScanRefusesWhatItCannotRead(t *testing.T) {
	root := t.TempDir()
	dir := "pkg"
	if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(root, dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package pkg\n")
	write("cgo.go", "package pkg\n\nimport \"C\"\n")
	write("c.c", "int x;\n")
	write("asm.s", "")
	write("o.syso", "")
	write("tag.go", "//go:build offloadextra\n\npackage pkg\n")
	write("other_plan9.go", "package pkg\n")
	write("arch_s390x.go", "package pkg\n")
	if runtime.GOARCH == "s390x" {
		t.Skip("the foreign architecture is the host's")
	}
	ctx := build.Default
	ctx.CgoEnabled = false
	pkg, err := ctx.ImportDir(filepath.Join(root, dir), 0)
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Join(unreadable(root, dir, "linux", pkg), "\n")
	for _, want := range []string{"c.c", "asm.s", "o.syso", "cgo.go"} {
		if !strings.Contains(bad, want) {
			t.Errorf("%s is not refused as unreadable: %q", want, bad)
		}
	}
	read := map[string]bool{}
	for _, n := range pkg.GoFiles {
		read[filepath.Join(dir, n)] = true
	}
	left := strings.Join(unscanned(root, dir, read), "\n")
	for _, want := range []string{"tag.go", "other_plan9.go", "arch_s390x.go"} {
		if !strings.Contains(left, want) {
			t.Errorf("%s is not refused as built by no scanned platform: %q", want, left)
		}
	}
	if strings.Contains(left, "a.go") {
		t.Errorf("a.go was read and must not be refused: %q", left)
	}
}

// A new dependency is code outside the module that this scan cannot see (cobra's
// completion writer calls os.Create): adding or dropping one is a decision, so it
// fails here until the list is updated beside the reason.
func TestDependenciesAreNamed(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "require ") {
			l = strings.TrimPrefix(l, "require ")
		} else if strings.HasPrefix(l, "go ") || strings.HasPrefix(l, "module ") || strings.HasPrefix(l, "toolchain ") ||
			l == "" || l == "(" || l == ")" || strings.HasPrefix(l, "//") {
			continue
		}
		if f := strings.Fields(l); len(f) >= 2 {
			got = append(got, f[0])
		}
	}
	slices.Sort(got)
	if want := dependencies; !slices.Equal(got, want) {
		t.Errorf("go.mod requires %v, this test names %v: a dependency is code the path scan cannot read; review it, then update the list", got, want)
	}
}

// A row of the allowed table is exercised: the control above has no entry in the
// table, so a table that allowed everything would still fail it.
func TestAllowedTableHasReasons(t *testing.T) {
	for k, why := range allowedPathFuncs {
		if len(strings.Fields(why)) < 2 {
			t.Errorf("%q has no reason", k)
		}
		if i := strings.IndexByte(k, ' '); i < 0 || strings.Contains(k[i+1:], " ") {
			t.Errorf("%q is not \"<dir> <package>.<Func>\"", k)
		}
	}
}
