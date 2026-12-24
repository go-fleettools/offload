package cli

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/wire"
)

// noCrash turns a nil dereference or index error, which a removed guard would
// cause, into a failed assertion: the guard is then held by the assertion, not
// by luck.
func noCrash(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("%s: the code went on past a refusal and crashed: %v", what, r)
		}
	}()
	f()
}

// crashAsFailure is deferred first in a test: a crash becomes a failed assertion.
func crashAsFailure(t *testing.T) {
	t.Helper()
	if r := recover(); r != nil {
		t.Fatalf("the code went on past a refusal and crashed: %v", r)
	}
}

func TestSetupTransportFailure(t *testing.T) {
	d := Deps{Getenv: onHost, Version: "(devel)"}
	root := NewRoot(d)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"setup"})
	err := root.Execute()
	wantExit(t, err, wire.CodeUsage, "this is a development build ((devel))")
	d.Transport = func(*Options) (client.Transport, error) { return nil, &ExitError{Code: 99, Msg: "no transport"} }
	_, _, err = runT(t, d, nil, "setup")
	wantExit(t, err, 99, "no transport")
}

// installable is a transport that is not installed until Install has run.
type installable struct {
	scripted
	installed  bool
	installErr error
	installs   int
	gotGo      string
	gotBin     string
}

func (i *installable) Start(ctx context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	if !i.installed {
		return nil, nil, nil, &client.TransportError{Kind: client.ErrNotInstalled, Msg: "not installed here"}
	}
	return i.scripted.Start(ctx)
}

func (i *installable) Install(_ context.Context, goVersion, binary string) error {
	i.installs++
	i.gotGo, i.gotBin = goVersion, binary
	if i.installErr != nil {
		return i.installErr
	}
	i.installed = true
	return nil
}

// notInstalledOnly reports a missing agent but cannot install one.
type notInstalledOnly struct{}

func (notInstalledOnly) Start(context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	return nil, nil, nil, &client.TransportError{Kind: client.ErrNotInstalled, Msg: "not installed here"}
}

func runT(t *testing.T, d Deps, tr client.Transport, args ...string) (so, se string, err error) {
	t.Helper()
	if tr != nil {
		d.Transport = func(*Options) (client.Transport, error) { return tr, nil }
	}
	if d.Getenv == nil {
		d.Getenv = onHost
	}
	if d.Version == "" {
		d.Version = "v0.0.0"
	}
	root := NewRoot(d)
	var bo, be bytes.Buffer
	root.SetOut(&bo)
	root.SetErr(&be)
	root.SetArgs(args)
	noCrash(t, strings.Join(args, " "), func() { err = root.ExecuteContext(context.Background()) })
	return bo.String(), be.String(), err
}

func wantExit(t *testing.T, err error, code int, msg string) {
	t.Helper()
	var e *ExitError
	if !errors.As(err, &e) {
		t.Fatalf("want ExitError %d %q, got %v", code, msg, err)
	}
	if e.Code != code || !strings.Contains(e.Msg, msg) {
		t.Errorf("got exit %d %q, want %d containing %q", e.Code, e.Msg, code, msg)
	}
}

func TestBuildVersionOf(t *testing.T) {
	for _, c := range []struct {
		bi   *debug.BuildInfo
		ok   bool
		want string
	}{
		{&debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}}, true, "v1.2.3"},
		{&debug.BuildInfo{Main: debug.Module{Version: ""}}, true, "(devel)"},
		{&debug.BuildInfo{Main: debug.Module{Version: "v9.9.9"}}, false, "(devel)"},
	} {
		if got := versionOf(c.bi, c.ok); got != c.want {
			t.Errorf("versionOf(%q, %v) = %q, want %q", c.bi.Main.Version, c.ok, got, c.want)
		}
	}
}

func TestAgentNeedsHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows: the home directory comes from USERPROFILE, not HOME, and the agent is a stub")
	}
	t.Setenv("HOME", "")
	_, _, err := runT(t, Deps{}, nil, "agent")
	if err == nil || !strings.Contains(err.Error(), "HOME") {
		t.Errorf("agent without a home: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := NewRoot(Deps{Getenv: noenv, Version: "v0.0.0", Reserve: 1})
	root.SetIn(strings.NewReader(""))
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"agent"})
	noCrash(t, "agent", func() { err = root.ExecuteContext(context.Background()) })
	if err != nil && strings.Contains(err.Error(), "HOME") {
		t.Errorf("agent with a home refused it: %v", err)
	}
}

func TestParseOptionsMessages(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--cores"}, "--cores needs a value"},
		{[]string{"-v", "--host"}, "--host needs a value"},
		{[]string{"--cores", "0"}, "--cores: must be 1..64"},
	} {
		noCrash(t, strings.Join(c.args, " "), func() {
			_, _, err := ParseOptions(c.args, noenv)
			if err == nil || err.Error() != c.want {
				t.Errorf("%q: %v, want %q", c.args, err, c.want)
			}
		})
	}
	o, rest, err := ParseOptions([]string{"--host", "h"}, noenv)
	if err != nil || o.Host != "h" || len(rest) != 0 {
		t.Errorf("a value at the very end: %+v %q %v", o, rest, err)
	}
}

func TestSplitOutputMessage(t *testing.T) {
	for _, in := range [][]string{{"-o"}, {"x", "--o"}} {
		noCrash(t, "splitOutput", func() {
			_, _, err := splitOutput(in)
			if err == nil || err.Error() != "-o needs a value" {
				t.Errorf("%q: %v", in, err)
			}
		})
	}
	rest, out, err := splitOutput([]string{"--o", "v", "./x"})
	if err != nil || out != "v" || len(rest) != 1 || rest[0] != "./x" {
		t.Errorf("--o v: %q %q %v", rest, out, err)
	}
}

func TestCheckLinuxAMD64Messages(t *testing.T) {
	noCrash(t, "checkLinuxAMD64", func() {
		missing := filepath.Join(t.TempDir(), "missing")
		err := checkLinuxAMD64(missing)
		if err == nil || !strings.Contains(err.Error(), "is not an ELF executable") || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing: %v", err)
		}
		err = checkLinuxAMD64(fakeELF(t, uint16(elf.EM_AARCH64), 2, 2))
		if err == nil || !strings.Contains(err.Error(), "the host runs linux/amd64") {
			t.Errorf("arm64: %v", err)
		}
		if err := checkLinuxAMD64(fakeELF(t, uint16(elf.EM_X86_64), 2, 2)); err != nil {
			t.Errorf("amd64: %v", err)
		}
	})
}

func TestUsageMessages(t *testing.T) {
	d := gitModule(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"exec"}, "offload exec needs the binary to run"},
		{[]string{"fuzz", "./..."}, "offload fuzz needs -fuzz FuzzName"},
		{[]string{"status", "x"}, "status takes only offload's own flags"},
		{[]string{"build", "-o"}, "-o needs a value"},
		{[]string{"test", "--cores", "0"}, "--cores: must be 1..64"},
		{[]string{"setup", "--cores", "0"}, "--cores: must be 1..64"},
		{[]string{"setup", "extra"}, "setup takes only offload's own flags"},
	} {
		tr := &scripted{}
		_, _, err := runT(t, Deps{Getwd: func() (string, error) { return d, nil }}, tr, c.args...)
		wantExit(t, err, wire.CodeUsage, c.want)
		if tr.started != 0 {
			t.Errorf("%q reached the transport", c.args)
		}
	}
}

func TestHelpStopsBeforeTheTransport(t *testing.T) {
	d := gitModule(t)
	for _, op := range []string{"setup", "test", "status"} {
		tr := &scripted{}
		so, _, err := runT(t, Deps{Getwd: func() (string, error) { return d, nil }}, tr, op, "--help")
		if err != nil || tr.started != 0 || tr.hello != nil || !strings.Contains(so, "offload "+op) {
			t.Errorf("%s --help: err=%v started=%d out=%q", op, err, tr.started, so)
		}
	}
}

func TestSetupNeedsAnInstaller(t *testing.T) {
	_, _, err := runT(t, Deps{}, &scripted{}, "setup")
	wantExit(t, err, wire.CodeUsage, "this transport needs no setup")
}

func TestSetupInstalls(t *testing.T) {
	tr := &installable{}
	so, _, err := runT(t, Deps{}, tr, "setup", "--host", "boxy", "--go", "1.26.0", "--agent-binary", "/some/bin")
	if err != nil || tr.installs != 1 || tr.gotGo != "1.26.0" || tr.gotBin != "/some/bin" || so != "offload: agent installed on boxy\n" {
		t.Errorf("err=%v installs=%d go=%q bin=%q out=%q", err, tr.installs, tr.gotGo, tr.gotBin, so)
	}
	tr = &installable{installErr: &client.Error{Code: wire.CodeSetup, Msg: "boom"}}
	so, _, err = runT(t, Deps{}, tr, "setup")
	wantExit(t, err, wire.CodeSetup, "boom")
	if so != "" {
		t.Errorf("success printed on failure: %q", so)
	}
	tr = &installable{installErr: errors.New("plain")}
	_, _, err = runT(t, Deps{}, tr, "setup")
	wantExit(t, err, wire.CodeProtocol, "plain")
}

func TestGetwdFailure(t *testing.T) {
	tr := &scripted{}
	_, _, err := runT(t, Deps{Getwd: func() (string, error) { return "", errors.New("no cwd") }}, tr, "test")
	wantExit(t, err, wire.CodeUsage, "no cwd")
	if tr.started != 0 {
		t.Error("reached the transport")
	}
}

func TestRunInstallsAMissingAgent(t *testing.T) {
	d := gitModule(t)
	getwd := func() (string, error) { return d, nil }
	tr := &installable{}
	so, se, err := runT(t, Deps{Getwd: getwd}, tr, "test", "--host", "boxy", "--go", "1.26.0", "./...")
	if err != nil || tr.installs != 1 || tr.started != 1 || tr.gotGo != "1.26.0" || !strings.Contains(so, "hello from the host") ||
		!strings.Contains(se, "offload: installing the agent on boxy") {
		t.Errorf("err=%v installs=%d started=%d out=%q err=%q", err, tr.installs, tr.started, so, se)
	}
	tr = &installable{installErr: &client.Error{Code: wire.CodeSetup, Msg: "boom"}}
	_, _, err = runT(t, Deps{Getwd: getwd}, tr, "test", "./...")
	wantExit(t, err, wire.CodeSetup, "boom")
	if tr.installs != 1 || tr.started != 0 {
		t.Errorf("installs=%d started=%d", tr.installs, tr.started)
	}
	_, _, err = runT(t, Deps{Getwd: getwd}, notInstalledOnly{}, "test", "./...")
	wantExit(t, err, wire.CodeProtocol, "not installed here")
}

func TestRunRefusalMessage(t *testing.T) {
	d := gitModule(t)
	tr := &scripted{refuse: &wire.Refuse{Code: wire.CodeBusy, Msg: "all slots taken"}}
	_, _, err := runT(t, Deps{Getwd: func() (string, error) { return d, nil }}, tr, "test", "./...")
	wantExit(t, err, wire.CodeBusy, "all slots taken")
	tr = &scripted{exit: wire.Exit{Code: 3}}
	_, _, err = runT(t, Deps{Getwd: func() (string, error) { return d, nil }}, tr, "test", "./...")
	wantExit(t, err, 3, "")
}

func TestExecWithoutBinaryMessage(t *testing.T) {
	d := gitModule(t)
	tr := &scripted{}
	_, _, err := runT(t, Deps{Getwd: func() (string, error) { return d, nil }}, tr, "exec", filepath.Join(d, "nope"))
	wantExit(t, err, wire.CodeUsage, "is not an ELF executable")
	wantExit(t, err, wire.CodeUsage, "build it with GOOS=linux GOARCH=amd64")
}

func TestTransportSelection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("windows: the missing-file error is worded by the OS (\"cannot find the file\"), the test asserts the POSIX wording")
	}
	var buf bytes.Buffer
	o := &Options{Host: "boxy"}
	for _, v := range []string{"v1.2.3", "v1.2.3-rc.1", "v0.0.0-20260101000000-abcdef123456"} {
		tr, err := Deps{Version: v}.transport(o, &buf)
		s, ok := tr.(*client.SSH)
		if err != nil || !ok || s.Host != "boxy" || s.Agent != v {
			t.Errorf("%s: %v %#v", v, err, tr)
		}
	}
	for _, v := range []string{"(devel)", "", "v1.2", "v1.2.3+dirty", "v1.2.3-0.2026+dirty", "1.2.3"} {
		tr, err := Deps{Version: v}.transport(o, &buf)
		wantExit(t, err, wire.CodeUsage, "this is a development build ("+v+")")
		if tr != nil {
			t.Errorf("%s: a transport came with the refusal", v)
		}
	}
	bin := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(bin, []byte("agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	tr, err := Deps{Version: "(devel)"}.transport(&Options{Host: "h", AgentBinary: bin}, &buf)
	s, ok := tr.(*client.SSH)
	want, _ := client.DevAgentName(bin)
	if err != nil || !ok || s.Agent != want || !strings.HasPrefix(s.Agent, "dev-") {
		t.Errorf("dev binary: %v %#v", err, tr)
	}
	tr, err = Deps{Version: "v1.2.3"}.transport(&Options{Host: "h", AgentBinary: filepath.Join(t.TempDir(), "missing")}, &buf)
	wantExit(t, err, wire.CodeUsage, "no such file")
	if tr != nil {
		t.Error("a transport came with the refusal")
	}
}
