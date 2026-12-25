package cli

// One test per refusal of pool.go. This file sorts first so that, under
// -failfast, a missing refusal is reported here by an assertion before a later
// test trips over it in a goroutine.

import (
	"context"
	"debug/elf"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/wire"
)

// bare is a transport that cannot install anything.
type bare struct{ client.Transport }

func TestGuardPoolTransportError(t *testing.T) {
	a := idle(0)
	_, _, err := runPoolDeps(t, nil, "a\n", func(d *Deps) {
		d.Transport = func(*Options) (client.Transport, error) { return a, errors.New("no transport") }
	}, "test")
	if err == nil || !strings.Contains(err.Error(), "no transport") || a.ran("probe") {
		t.Fatalf("%v", err)
	}
}

func TestGuardPoolConfigDir(t *testing.T) {
	_, err := poolHosts(Deps{ConfigDir: func() (string, error) { return "", errors.New("homeless") }})
	if err == nil || !strings.Contains(err.Error(), "no config directory") {
		t.Fatalf("%v", err)
	}
}

// openAndFail opens a readable file and reports an error with it, so that code
// ignoring the error would read it. The file is closed with the test: Windows
// does not remove an open file.
func openAndFail(t *testing.T, name string) func(string) (*os.File, error) {
	return func(string) (*os.File, error) {
		f, _ := os.Open(name)
		t.Cleanup(func() { _ = f.Close() })
		return f, errors.New("cannot open")
	}
}

// hostsDir is a config directory whose hosts file holds content.
func hostsDir(t *testing.T, content string) (Deps, string) {
	t.Helper()
	cfg := t.TempDir()
	name := filepath.Join(cfg, "offload", HostsFile)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Deps{ConfigDir: func() (string, error) { return cfg, nil }}, name
}

func TestGuardPoolFile(t *testing.T) {
	refused := func(name string, d Deps, want string) {
		t.Helper()
		got, err := poolHosts(d)
		if exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	d, name := hostsDir(t, "a\n")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(name, 0o666); err != nil {
			t.Fatal(err)
		}
		refused("writable by others", d, "writable by others")
	}

	d, _ = hostsDir(t, "a\n"+strings.Repeat("#", maxHostsBytes))
	refused("too large", d, "larger than")

	d, name = hostsDir(t, "a\n")
	old := openFile
	defer func() { openFile = old }()
	openFile = openAndFail(t, name)
	refused("open", d, "cannot open")
	dir := t.TempDir()
	openFile = func(string) (*os.File, error) { return os.Open(dir) }
	refused("read", d, name+": ")
}

func TestGuardPoolKey(t *testing.T) {
	write := func(dir, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mod := t.TempDir()
	write(mod, "// a comment\ngo 1.27\nmodule example.org/x\n")
	if got := poolKey(mod); got != "example.org/x" {
		t.Errorf("module path: %q", got)
	}
	for _, line := range []string{"module example.org/c // why", "module example.org/c//why"} {
		c := t.TempDir()
		write(c, line+"\n")
		if got := poolKey(c); got != "example.org/c" {
			t.Errorf("%q: %q", line, got)
		}
	}
	// without a module, the go.mod of the working directory is not read
	cwd, none := t.TempDir(), t.TempDir()
	write(cwd, "module example.org/cwd\n")
	t.Chdir(cwd)
	if got := poolKey(none); got != none {
		t.Errorf("no module: %q", got)
	}
	old := openFile
	defer func() { openFile = old }()
	openFile = openAndFail(t, filepath.Join(mod, "go.mod"))
	if got := poolKey(mod); got != mod {
		t.Errorf("unreadable go.mod: %q", got)
	}
}

func TestGuardChooseNoneAnswered(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("panicked: %v", r)
		}
	}()
	m := &member{host: "a", err: errors.New("down")}
	if got := choose([]*member{m}, &Options{}, 1, "k"); got != nil {
		t.Errorf("picked %s", got.host)
	}
}

func TestGuardInstallOn(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("panicked: %v", r)
		}
	}()
	if err := installOn(context.Background(), bare{}, &Options{}); exitCode(err) != wire.CodeUsage {
		t.Errorf("%v", err)
	}
}

// bad hosts files end every verb before any host is reached.
func TestGuardPoolBadFileEndsTheRun(t *testing.T) {
	for _, verb := range []string{"test", "setup", "status"} {
		if _, _, err := runPool(t, nil, "-x\n", verb); exitCode(err) != wire.CodeUsage {
			t.Errorf("%s: %v", verb, err)
		}
	}
}

func TestGuardPoolNeedsAModuleBeforeProbing(t *testing.T) {
	a := idle(0)
	dir := t.TempDir()
	_, _, err := runPoolDeps(t, map[string]*fakeHost{"a": a}, "a\n", func(d *Deps) {
		d.Getwd = func() (string, error) { return dir, nil }
	}, "test")
	if exitCode(err) != wire.CodeUsage || a.ran("probe") {
		t.Fatalf("%v %v", err, a.ops)
	}
}

func TestGuardPoolPMUSudoNeedsAHost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("startbench is POSIX-only: refused on windows, see TestStartbenchRefusesWindows")
	}
	a := idle(0)
	bin := fakeELF(t, uint16(elf.EM_X86_64), 2, 2)
	_, _, err := runPool(t, map[string]*fakeHost{"a": a}, "a\n", "startbench", "--pmu-sudo", "x="+bin, "y="+bin)
	if exitCode(err) != wire.CodeUsage || !strings.Contains(err.Error(), "--pmu-sudo needs") || len(a.ops) != 0 {
		t.Fatalf("%v %v", err, a.ops)
	}
}

// stays answers that the toolchain is missing even after an install.
func TestGuardPoolInstallsOnce(t *testing.T) {
	a := idle(0)
	a.probe.Go, a.stays = false, true
	_, se, err := runPool(t, map[string]*fakeHost{"a": a}, "a\n", "test")
	if exitCode(err) != wire.CodeSetup || a.installs != 1 {
		t.Fatalf("%v, %d installs\n%s", err, a.installs, se)
	}
}

func TestGuardPoolInstallFailure(t *testing.T) {
	a := idle(0)
	a.missing, a.installEr = true, errors.New("disk full")
	_, _, err := runPool(t, map[string]*fakeHost{"a": a}, "a\n", "test")
	if exitCode(err) != wire.CodeProtocol || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("%v", err)
	}
}

func TestGuardPoolPicksNothing(t *testing.T) {
	a := idle(0)
	a.down = &client.Error{Code: wire.CodeUnreachable, Msg: "down"}
	_, _, err := runPool(t, map[string]*fakeHost{"a": a}, "a\n", "test")
	wantExit(t, err, wire.CodeUnreachable, "a: down")
}
