package client

import (
	"debug/pe"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/go-fleettools/offload/internal/tree"
	"github.com/go-fleettools/offload/internal/wire"
)

const (
	maxArtifactFiles = 5000
	maxArtifactBytes = 1 << 30
)

// artifactSink unpacks the tar the agent streams back: new fuzz corpus files
// into the module, or the binaries of a build into the -o target. It writes
// only below its destination and only paths its allow rule accepts.
type artifactSink struct {
	h    *wire.Hello
	root string
	req  *Request
	pw   *io.PipeWriter
	done chan struct{}
	err  error
	// writeErr is a failed write into the extractor, set only by the goroutine
	// that calls write and read by finish after the exit frame.
	writeErr error
	names    []string
	started  bool
	ended    bool
	dest     string // extraction directory
	tmp      string // file-mode build: temporary directory to clean
	fileOut  string // file-mode build: the final path
}

func newArtifactSink(h *wire.Hello, root string, req *Request) *artifactSink {
	return &artifactSink{h: h, root: root, req: req}
}

func (a *artifactSink) setup() error {
	switch {
	case a.h.Op == "fuzz":
		a.dest = a.root
	case a.h.Op == "build" && a.req.BuildOut != "":
		t := a.req.BuildOut
		if st, err := os.Stat(t); strings.HasSuffix(t, "/") || (err == nil && st.IsDir()) {
			a.dest = filepath.Clean(t)
			return os.MkdirAll(a.dest, 0o755)
		}
		if err := checkReplaceable(t); err != nil {
			return err
		}
		parent := filepath.Dir(t)
		// A parent that cannot be made makes MkdirTemp fail, which reports it.
		_ = os.MkdirAll(parent, 0o755)
		tmp, err := os.MkdirTemp(parent, ".offload-out-")
		if err != nil {
			return err
		}
		a.tmp, a.dest, a.fileOut = tmp, tmp, t
	default:
		return errors.New("the agent sent results this request did not ask for")
	}
	return nil
}

// windowsUnsafe reports whether a result path holds a component Windows would
// not treat as a plain file name: a device name (CON, NUL, COM1... with or
// without an extension), a trailing dot or space (silently dropped), or a
// colon (an alternate data stream). It applies on windows only.
func windowsUnsafe(rel, goos string) bool {
	if goos != "windows" {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if strings.TrimRight(part, ". ") != part || strings.Contains(part, ":") {
			return true
		}
		base, _, _ := strings.Cut(part, ".")
		switch up := strings.ToUpper(strings.TrimRight(base, " ")); {
		case up == "CON", up == "PRN", up == "AUX", up == "NUL", up == "CONIN$", up == "CONOUT$":
			return true
		case len(up) == 4 && (strings.HasPrefix(up, "COM") || strings.HasPrefix(up, "LPT")) && up[3] >= '0' && up[3] <= '9':
			return true
		case len(up) == 5 && (strings.HasPrefix(up, "COM") || strings.HasPrefix(up, "LPT")) &&
			(up[3:] == "¹" || up[3:] == "²" || up[3:] == "³"):
			// COM¹..COM³ and LPT¹..LPT³ (superscripts, 2 bytes UTF-8) are
			// device names too (Go's own reserved-name list has them).
			return true
		}
	}
	return false
}

// hostOS is the platform allow() judges for; a variable so a test can make
// the Windows refusal observable on any host.
var hostOS = runtime.GOOS

func (a *artifactSink) allow(rel string) bool {
	if windowsUnsafe(rel, hostOS) {
		return false
	}
	if a.h.Op == "fuzz" {
		if !strings.HasPrefix(rel, "testdata/fuzz/") && !strings.Contains(rel, "/testdata/fuzz/") {
			return false
		}
		// Never into version-control metadata (a planted ref or hook).
		for _, part := range strings.Split(rel, "/") {
			if gitName(part) {
				return false
			}
		}
		// An existing seed is never rewritten (skipExisting leaves it alone).
		return true
	}
	if !buildResultName(rel) {
		return false
	}
	// A build result may replace an earlier binary, not an unrelated file:
	// an existing file that is not executable is refused.
	if a.fileOut == "" {
		if fi, err := os.Lstat(filepath.Join(a.dest, rel)); err == nil && !replaceable(filepath.Join(a.dest, rel), fi.Mode(), runtime.GOOS) {
			return false
		}
	}
	return true
}

// skipExisting is true for a fuzz result that is already a corpus file: the
// agent re-finding a known input must not abort the extraction of the new ones.
func (a *artifactSink) skipExisting(rel string) bool {
	if a.h.Op != "fuzz" {
		return false
	}
	_, err := os.Lstat(filepath.Join(a.root, filepath.FromSlash(rel)))
	return err == nil
}

// checkReplaceable refuses a -o file target that exists and is not a program:
// a build must not overwrite an unrelated file (a source file, a config).
func checkReplaceable(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s exists and is not a regular file", path)
	}
	if !replaceable(path, fi.Mode(), runtime.GOOS) {
		return fmt.Errorf("%s exists and is not an executable program; refusing to overwrite it", path)
	}
	return nil
}

var buildNameRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]{0,199}$`)

// buildResultName says whether the agent may name a file of a build result
// this way. `go build` names a binary after its package (plus .exe), so the
// grammar is narrow on purpose: no leading dot (no .zshenv, .bashrc,
// .ssh...), no separator of either kind, no NUL or control character, no
// space, no ':' (an alternate data stream on Windows), no trailing dot
// (Windows drops it, so "x." would be "x"), and no Windows device name.
func buildResultName(name string) bool {
	if !buildNameRE.MatchString(name) || strings.HasSuffix(name, ".") {
		return false
	}
	if buildInputName(name) {
		return false
	}
	stem, _, _ := strings.Cut(strings.ToUpper(name), ".")
	switch stem {
	case "CON", "PRN", "AUX", "NUL":
		return false
	}
	if len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '0' && stem[3] <= '9' {
		return false
	}
	return true
}

// buildInputName says whether a name is one the next go or make run would
// read as input: a Go source file (a planted zz_init_test.go runs code in the
// next `go test`), go.mod, go.sum, go.work, a makefile, or any file the go
// command reads from a package directory (`go help filetype`). With `-o dir/`
// a hostile agent chooses the names, so a build result may not take them; a
// real binary is named after its package and has none of these shapes.
func buildInputName(name string) bool {
	l := strings.ToLower(name)
	switch l {
	case "go.mod", "go.sum", "go.work", "go.work.sum", "makefile", "gnumakefile", "bsdmakefile":
		return true
	}
	// The list is lowered, so .S and .s, .C and .c collapse: both are refused.
	for _, ext := range buildInputExts {
		if strings.HasSuffix(l, ext) {
			return true
		}
	}
	return false
}

// buildInputExts is every extension go/build's own `switch ext` files from a
// package directory (lowercase), plus .mk. go/build is the authority, not
// `go help filetype`, which omits Fortran; TestBuildResultRefusesEveryGoBuildExtension
// reads the installed GOROOT and fails when go/build learns one not listed here.
var buildInputExts = []string{
	".go", ".mk",
	".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx", ".m",
	".f", ".for", ".f90",
	".s", ".sx", ".swig", ".swigcxx", ".syso",
}

// replaceable says whether an existing file may be replaced by a build
// result: a regular file that is a program. Where the system has execute bits
// that is an executable file; Windows reports every regular file the same way,
// so the content decides: a parseable PE image (debug/pe checks the DOS
// header, the PE signature and the COFF header, not just the two bytes MZ) or
// an ELF or Mach-O header.
func replaceable(path string, m fs.FileMode, goos string) bool {
	if !m.IsRegular() {
		return false
	}
	if goos != "windows" {
		return m.Perm()&0o111 != 0
	}
	// A file that cannot be opened is a nil *os.File: Read reports an error
	// and reads nothing, Close is harmless, and nothing matches.
	f, _ := os.Open(path)
	defer f.Close()
	var b [4]byte
	n, _ := io.ReadFull(f, b[:])
	if isProgramHeader(b[:n]) {
		return true
	}
	pf, err := pe.NewFile(f)
	if err == nil {
		_ = pf.Close()
	}
	return err == nil
}

// isProgramHeader recognises the first bytes of an ELF or Mach-O file. A PE
// is recognised by parsing it, see replaceable.
func isProgramHeader(b []byte) bool {
	// A shorter slice equals none of the four-byte headers.
	switch string(b) {
	case "\x7fELF", "\xfe\xed\xfa\xce", "\xfe\xed\xfa\xcf", "\xce\xfa\xed\xfe", "\xcf\xfa\xed\xfe", "\xca\xfe\xba\xbe":
		return true
	}
	return false
}

// gitName says whether a path component can name version-control metadata
// on some system: any case, Windows trailing dots and spaces, 8.3 short
// names and alternate data streams.
func gitName(part string) bool {
	if strings.Contains(part, ":") {
		return true
	}
	p := strings.ToLower(strings.TrimRight(part, ". "))
	return p == ".git" || strings.HasPrefix(p, "git~")
}

func (a *artifactSink) start() {
	pr, pw := io.Pipe()
	a.pw = pw
	a.done = make(chan struct{})
	err := a.setup()
	// Marked started only once setup returned: if it panics, abort (deferred by
	// the caller) must not wait for a goroutine that was never launched.
	a.started = true
	if err != nil {
		// Keep the stream flowing into nothing, so write and end need no
		// special case for a sink that cannot extract.
		a.err = err
		go func() {
			defer close(a.done)
			_, _ = io.Copy(io.Discard, pr)
		}()
		return
	}
	go func() {
		defer close(a.done)
		names, err := tree.ExtractTarSkip(pr, a.dest, maxArtifactFiles, maxArtifactBytes, a.allow, a.skipExisting)
		a.names = names
		if err != nil {
			a.err = err
		}
		pr.CloseWithError(errors.Join(err, errors.New("extraction stopped")))
	}()
}

func (a *artifactSink) write(p []byte) {
	if !a.started {
		a.start()
	}
	// A failed write means the extractor stopped: either it failed (a.err says
	// why) or it read the end of the archive and bytes still came, or the
	// stream was already closed. The last two are the agent's fault.
	if _, err := a.pw.Write(p); err != nil && a.writeErr == nil {
		a.writeErr = err
	}
}

// end closes the stream and waits for the extraction. An end with no chunk
// before it is an empty tar.
func (a *artifactSink) end() {
	if !a.started {
		a.start()
	}
	a.ended = true
	a.pw.Close()
	<-a.done
}

func (a *artifactSink) abort() {
	if a.started && !a.ended {
		a.pw.CloseWithError(errors.New("aborted"))
		<-a.done
	}
	if a.tmp != "" {
		os.RemoveAll(a.tmp)
		a.tmp = ""
	}
}

// finish reports the sink's outcome once the exit frame arrived.
func (a *artifactSink) finish(code int) error {
	if !a.started && code == 0 && a.h.Op == "build" && a.req.BuildOut != "" {
		return errors.New("the build produced no binary (is the package a main package?)")
	}
	if a.started && !a.ended {
		a.end()
		if a.err == nil {
			a.err = errors.New("the result stream was cut short")
		}
	}
	err := a.err
	if err == nil && a.writeErr != nil {
		err = fmt.Errorf("the agent sent result bytes after the end of the archive: %w", a.writeErr)
	}
	if err == nil && a.fileOut != "" {
		switch len(a.names) {
		case 1:
			// The target may have changed during the run: look again.
			if err = checkReplaceable(a.fileOut); err == nil {
				err = os.Rename(filepath.Join(a.tmp, a.names[0]), a.fileOut)
			}
		case 0:
			err = errors.New("the build produced no binary (is the package a main package?)")
		default:
			err = fmt.Errorf("the build produced %d binaries; give -o a directory (end it with /)", len(a.names))
		}
	}
	if a.tmp != "" {
		os.RemoveAll(a.tmp)
		a.tmp = ""
	}
	if err == nil && a.h.Op == "fuzz" {
		for _, n := range a.names {
			fmt.Fprintf(a.req.Stderr, "offload: new corpus file %s\n", clean(n))
		}
	}
	return err
}
