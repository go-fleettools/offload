package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

// TestDelegateHelper is the delegate: the test binary itself, re-run with
// DELEGATE_HELPER set. It does what its first argument after "--" says.
func TestDelegateHelper(t *testing.T) {
	if os.Getenv("DELEGATE_HELPER") != "1" {
		t.Skip("runs only as the delegate of the tests below")
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	switch args[0] {
	case "pass":
		fmt.Println("PASS")
		os.Exit(0)
	case "fail":
		fmt.Fprintln(os.Stderr, "FAIL")
		os.Exit(1)
	case "show":
		wd, _ := os.Getwd()
		fmt.Println("wd=" + wd)
		fmt.Println("delegate=" + os.Getenv("OFFLOAD_DELEGATE"))
		fmt.Println("args=" + strings.Join(args[1:], ","))
		os.Exit(0)
	}
	os.Exit(3)
}

// delegateEnv writes an allow-list naming entries and returns a Deps seam
// pointing at it.
func delegateEnv(t *testing.T, entries ...string) func() (string, error) {
	t.Helper()
	cfg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfg, "offload"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "# the allow-list\n\n" + strings.Join(entries, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(cfg, "offload", DelegatesFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return func() (string, error) { return cfg, nil }
}

func self(t *testing.T) string {
	t.Helper()
	p, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A copy that no umask can have made group-writable, as a go build's output
	// is on a host with umask 002.
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	cp := filepath.Join(t.TempDir(), "delegate"+filepath.Ext(p))
	if err := os.WriteFile(cp, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cp, 0o755); err != nil {
		t.Fatal(err)
	}
	return cp
}

func runDelegateCLI(t *testing.T, cfg func() (string, error), dir string, args ...string) (string, string, error) {
	t.Helper()
	defer crashAsFailure(t)
	t.Setenv("DELEGATE_HELPER", "1")
	root := NewRoot(Deps{
		Getwd:     func() (string, error) { return dir, nil },
		Getenv:    onHost,
		Version:   "v0.0.0",
		ConfigDir: cfg,
	})
	var so, se bytes.Buffer
	root.SetOut(&so)
	root.SetErr(&se)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return so.String(), se.String(), err
}

func helperArgs(bin, mode string, more ...string) []string {
	return append([]string{"test", "--delegate", bin, "-test.run=^TestDelegateHelper$", "--", mode}, more...)
}

func TestDelegateVerdicts(t *testing.T) {
	bin := self(t)
	cfg := delegateEnv(t, bin)
	for _, c := range []struct {
		mode string
		want int
	}{
		{"pass", 0},
		{"fail", 1},
		{"other", wire.CodeNoVerdict}, // the helper exits 3
	} {
		t.Run(c.mode, func(t *testing.T) {
			_, _, err := runDelegateCLI(t, cfg, t.TempDir(), helperArgs(bin, c.mode)...)
			if got := exitCode(err); got != c.want {
				t.Fatalf("exit %d (%v), want %d", got, err, c.want)
			}
		})
	}
}

func TestDelegateRunsInTheWorkingDirectoryWithItsArguments(t *testing.T) {
	bin := self(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := runDelegateCLI(t, delegateEnv(t, bin), dir, helperArgs(bin, "show", "-failfast", "./...")...)
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(bin)
	for _, want := range []string{"wd=" + dir, "delegate=" + resolved, "args=-failfast,./..."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestDelegateNotStartable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits")
	}
	// A file the allow-list names and that is not executable: allowed, then
	// the start fails, which is no verdict and never a pass.
	dir := t.TempDir()
	bin := filepath.Join(dir, "runner")
	if err := os.WriteFile(bin, []byte("not a program"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, se, err := runDelegateCLI(t, delegateEnv(t, bin), dir, "test", "--delegate", bin)
	if got := exitCode(err); got != wire.CodeNoVerdict {
		t.Fatalf("exit %d (%v), want %d", got, err, wire.CodeNoVerdict)
	}
	_ = se
}

// The operating system words a missing file its own way, so what is asserted is
// the error's kind, not its text.
func TestDelegateRegularFileOfAMissingPath(t *testing.T) {
	_, err := regularFile(filepath.Join(t.TempDir(), "nope"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing path: %v", err)
	}
}

func TestDelegateRefusals(t *testing.T) {
	bin := self(t)
	missing := filepath.Join(t.TempDir(), "nope")
	other := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(other, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		cfg  func() (string, error)
		args []string
		code int
		msg  string
	}{
		{"not listed", delegateEnv(t, other), helperArgs(bin, "pass"), wire.CodeRefused, "not in the allow-list"},
		{"empty list", delegateEnv(t), helperArgs(bin, "pass"), wire.CodeRefused, "not in the allow-list"},
		{"relative path", delegateEnv(t, bin), []string{"test", "--delegate", "qemutest"}, wire.CodeUsage, "absolute"},
		{"missing file", delegateEnv(t, bin), []string{"test", "--delegate", missing}, wire.CodeRefused, "--delegate " + missing + ":"},
		{"host flag", delegateEnv(t, bin), []string{"test", "--delegate", bin, "--go", "go1.99"}, wire.CodeUsage, "incompatible with --go"},
		{"env flag", delegateEnv(t, bin), []string{"test", "--env", "A=b", "--delegate", bin}, wire.CodeUsage, "incompatible with --env"},
		{"a directory", delegateEnv(t, t.TempDir()), []string{"test", "--delegate", t.TempDir()}, wire.CodeRefused, "not a regular file"},
		{"not for bench", delegateEnv(t, bin), []string{"bench", "--delegate", bin}, wire.CodeUsage, "offload test only"},
		{"no config dir", func() (string, error) { return "", os.ErrNotExist }, helperArgs(bin, "pass"), wire.CodeRefused, "no config directory"},
		{"relative entry", delegateEnv(t, "qemutest"), helperArgs(bin, "pass"), wire.CodeRefused, "not an absolute path"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := runDelegateCLI(t, c.cfg, t.TempDir(), c.args...)
			if got := exitCode(err); got != c.code {
				t.Fatalf("exit %d (%v), want %d", got, err, c.code)
			}
			if !strings.Contains(err.Error(), c.msg) {
				t.Fatalf("error %q lacks %q", err, c.msg)
			}
		})
	}
}

func TestDelegateRefusesWritableByOthers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits")
	}
	bin := self(t)
	dir := t.TempDir()
	loose := filepath.Join(dir, "loose")
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(loose, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o775); err != nil {
		t.Fatal(err)
	}
	_, _, err = runDelegateCLI(t, delegateEnv(t, loose), dir, helperArgs(loose, "pass")...)
	if exitCode(err) != wire.CodeRefused || !strings.Contains(err.Error(), "writable by others") {
		t.Fatalf("a delegate writable by its group: %v", err)
	}

	// The allow-list itself is held to the same rule.
	cfg := delegateEnv(t, bin)
	base, _ := cfg()
	if err := os.Chmod(filepath.Join(base, "offload", DelegatesFile), 0o666); err != nil {
		t.Fatal(err)
	}
	_, _, err = runDelegateCLI(t, cfg, dir, helperArgs(bin, "pass")...)
	if exitCode(err) != wire.CodeRefused || !strings.Contains(err.Error(), "writable by others") {
		t.Fatalf("an allow-list writable by others: %v", err)
	}
}

func TestDelegateAllowListIsNotAFile(t *testing.T) {
	bin := self(t)
	cfg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cfg, "offload", DelegatesFile), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := runDelegateCLI(t, func() (string, error) { return cfg, nil }, cfg, helperArgs(bin, "pass")...)
	if exitCode(err) != wire.CodeRefused || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a directory as allow-list: %v", err)
	}
}

func TestDelegateMissingAllowListIsEmpty(t *testing.T) {
	bin := self(t)
	cfg := t.TempDir()
	_, _, err := runDelegateCLI(t, func() (string, error) { return cfg, nil }, cfg, helperArgs(bin, "pass")...)
	if exitCode(err) != wire.CodeRefused || !strings.Contains(err.Error(), "not in the allow-list (0 entries)") {
		t.Fatalf("no allow-list file: %v", err)
	}
}

func TestDelegateUnreadableAllowList(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("mode bits are not enforced")
	}
	bin := self(t)
	cfg := delegateEnv(t, bin)
	base, _ := cfg()
	list := filepath.Join(base, "offload", DelegatesFile)
	if err := os.Chmod(list, 0); err != nil {
		t.Fatal(err)
	}
	_, _, err := runDelegateCLI(t, cfg, base, helperArgs(bin, "pass")...)
	if exitCode(err) != wire.CodeRefused || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("an unreadable allow-list: %v", err)
	}
}

// TestDelegateFileSystemFailures forces each call the checks make to fail, one
// at a time, the way a race on the file system would.
func TestDelegateFileSystemFailures(t *testing.T) {
	boom := errors.New("injected failure")
	bin := self(t)
	cases := []struct {
		name string
		set  func(t *testing.T)
	}{
		{"evalSymlinks", func(t *testing.T) {
			old := evalSymlinks
			t.Cleanup(func() { evalSymlinks = old })
			evalSymlinks = func(string) (string, error) { return "", boom }
		}},
		{"statPath", func(t *testing.T) {
			old := statPath
			t.Cleanup(func() { statPath = old })
			statPath = func(string) (os.FileInfo, error) { return nil, boom }
		}},
		{"openFile", func(t *testing.T) {
			old := openFile
			t.Cleanup(func() { openFile = old })
			openFile = func(string) (*os.File, error) { return nil, boom }
		}},
		{"statOpen", func(t *testing.T) {
			old := statOpen
			t.Cleanup(func() { statOpen = old })
			statOpen = func(*os.File) (os.FileInfo, error) { return nil, boom }
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.set(t)
			_, _, err := runDelegateCLI(t, delegateEnv(t, bin), t.TempDir(), helperArgs(bin, "pass")...)
			if exitCode(err) != wire.CodeRefused || !strings.Contains(err.Error(), "injected failure") {
				t.Fatalf("%s failing: %v", c.name, err)
			}
		})
	}
}

func TestDelegateNoWorkingDirectory(t *testing.T) {
	defer crashAsFailure(t)
	bin := self(t)
	t.Setenv("DELEGATE_HELPER", "1")
	root := NewRoot(Deps{
		Getwd:     func() (string, error) { return "", errors.New("cwd gone") },
		Getenv:    onHost,
		Version:   "v0.0.0",
		ConfigDir: delegateEnv(t, bin),
	})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs(helperArgs(bin, "pass"))
	err := root.ExecuteContext(context.Background())
	if exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), "cwd gone") {
		t.Fatalf("no working directory: %v", err)
	}
}

func TestDelegateSymlinkIsResolved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	bin := self(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	// Listed by its target, asked for by a link to it: the same file.
	_, _, err := runDelegateCLI(t, delegateEnv(t, bin), t.TempDir(), helperArgs(link, "pass")...)
	if err != nil {
		t.Fatalf("a link to a listed file: %v", err)
	}
}

func TestDelegateHelpNamesTheFlagAndTheCode(t *testing.T) {
	out, _, err := runDelegateCLI(t, nil, t.TempDir(), "test", "--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--delegate PATH", "no verdict: 81"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q", want)
		}
	}
}
