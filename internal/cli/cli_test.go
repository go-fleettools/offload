package cli

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/wire"
)

var _ = elf.EM_X86_64

func noenv(string) string { return "" }

// onHost names a host, so that no pool is probed.
func onHost(k string) string {
	if k == "OFFLOAD_HOST" {
		return "fractal"
	}
	return ""
}

func TestParseOptions(t *testing.T) {
	defer crashAsFailure(t)
	env := func(k string) string {
		return map[string]string{"OFFLOAD_HOST": "boxy", "FOO": "bar"}[k]
	}
	o, rest, err := ParseOptions([]string{"--cores", "8", "--wait=30m", "--avoid", "9,13", "--env", "GOAMD64=v3", "--pass", "FOO", "-v", "-count=1", "--cores=2", "./..."}, env)
	if err != nil {
		t.Fatal(err)
	}
	if o.Host != "boxy" || o.Cores != 8 || o.Wait.Minutes() != 30 || !reflect.DeepEqual(o.Avoid, []int{9, 13}) ||
		o.Env["GOAMD64"] != "v3" || o.Env["FOO"] != "bar" || !o.Verbose {
		t.Errorf("%+v", o)
	}
	// Everything from the first non-offload flag on belongs to go, even a flag
	// that looks like ours.
	if !reflect.DeepEqual(rest, []string{"-count=1", "--cores=2", "./..."}) {
		t.Errorf("rest = %q", rest)
	}
	_, rest, err = ParseOptions([]string{"--", "--cores", "3"}, noenv)
	if err != nil || !reflect.DeepEqual(rest, []string{"--cores", "3"}) {
		t.Errorf("-- handling: %q %v", rest, err)
	}
	bad := [][]string{
		{"--cores"}, {"--cores", "0"}, {"--cores", "65"}, {"--cores", "x"}, {"--wait", "25h"}, {"--wait", "-1s"},
		{"--max-output-mb", "0"}, {"--max-output-mb", "99999"}, {"--avoid", "a"}, {"--avoid", "9,-1"},
		{"--env", "NOEQ"}, {"--env", "GOPROXY=x"}, {"--env", "PATH=/x"}, {"--pass", "UNSET_VAR"}, {"--env", "GH_TOKEN=x"},
		{"--env", "GONOSUMDB=*"}, {"--max-load", "x"},
		{"--max-load", "NaN"}, {"--max-load", "Inf"}, {"--max-load", "-Inf"}, {"--max-load", "0"}, {"--max-load", "-3"},
		{"--min-free-gb", "x"}, {"--min-free-gb", "NaN"}, {"--min-free-gb", "-1"}, {"--min-free-gb", "Inf"}, {"--min-free-gb", "2000000"},
	}
	for _, a := range bad {
		if _, _, err := ParseOptions(a, noenv); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
}

func TestMinFreeFlag(t *testing.T) {
	defer crashAsFailure(t)
	for _, c := range []struct {
		args []string
		gb   float64
		wire int64
	}{
		{nil, 5, 5 << 30},
		{[]string{"--min-free-gb", "8"}, 8, 8 << 30},
		{[]string{"--min-free-gb=0.5"}, 0.5, 1 << 29},
		{[]string{"--min-free-gb", "0"}, 0, -1}, // 0 on the wire would mean "the default"
		// A tiny floor must not truncate to 0, the wire's "default 5 GiB".
		{[]string{"--min-free-gb", "0.0000000001"}, 0.0000000001, 1},
		{[]string{"--min-free-gb", "5e-324"}, 5e-324, 1},
	} {
		o, _, err := ParseOptions(c.args, noenv)
		if err != nil || o.MinFreeGB != c.gb || minFreeBytes(o.MinFreeGB) != c.wire {
			t.Errorf("%q: %+v %v, wire %d want %d", c.args, o, err, minFreeBytes(o.MinFreeGB), c.wire)
		}
	}
}

func TestSplitOutput(t *testing.T) {
	defer crashAsFailure(t)
	cases := []struct {
		in   []string
		rest []string
		out  string
		err  bool
	}{
		{[]string{"-o", "x", "./..."}, []string{"./..."}, "x", false},
		{[]string{"-o=y", "-v"}, []string{"-v"}, "y", false},
		{[]string{"./a", "--", "-o", "z"}, []string{"./a", "--", "-o", "z"}, "", false},
		{[]string{"-o"}, nil, "", true},
		{[]string{"--o=w", "-v"}, []string{"-v"}, "w", false},
	}
	for _, c := range cases {
		rest, out, err := splitOutput(c.in)
		if (err != nil) != c.err || out != c.out || (!c.err && !reflect.DeepEqual(rest, c.rest)) {
			t.Errorf("%q: %q %q %v", c.in, rest, out, err)
		}
	}
}

func TestHasFlagAndSafeName(t *testing.T) {
	if !hasFlag([]string{"-fuzz=F"}, "fuzz") || !hasFlag([]string{"--fuzz", "F"}, "fuzz") || hasFlag([]string{"--", "-fuzz"}, "fuzz") || hasFlag([]string{"-fuzztime=1s"}, "fuzz") {
		t.Error("hasFlag")
	}
	for in, want := range map[string]string{"a.test": "a.test", "a b/c": "a_b_c", "": "bin", "..": "..", "$(x)": "__x_"} {
		got := safeName(in)
		if in == ".." {
			want = "bin"
		}
		if got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
	}
	if len(safeName(strings.Repeat("a", 500))) != 200 {
		t.Error("long name not cut")
	}
}

func fakeELF(t *testing.T, machine uint16, class byte, typ uint16) string {
	t.Helper()
	b := make([]byte, 64)
	copy(b, "\x7fELF")
	b[4] = class
	b[5] = 1
	b[6] = 1
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint16(b[16:], typ)
	binary.LittleEndian.PutUint16(b[18:], machine)
	p := filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(p, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckLinuxAMD64(t *testing.T) {
	defer crashAsFailure(t)
	if err := checkLinuxAMD64(fakeELF(t, uint16(elf.EM_X86_64), 2, 2)); err != nil {
		t.Errorf("amd64 refused: %v", err)
	}
	if err := checkLinuxAMD64(fakeELF(t, uint16(elf.EM_AARCH64), 2, 2)); err == nil {
		t.Error("arm64 accepted")
	}
	junk := filepath.Join(t.TempDir(), "j")
	_ = os.WriteFile(junk, []byte("#!/bin/sh\n"), 0o755)
	if err := checkLinuxAMD64(junk); err == nil {
		t.Error("a script accepted")
	}
	if err := checkLinuxAMD64(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing file accepted")
	}
}

// scripted is a transport whose agent answers from a script.
type scripted struct {
	hello   *wire.Hello
	exit    wire.Exit
	refuse  *wire.Refuse
	started int
}

func (s *scripted) Start(ctx context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	s.started++
	cr, cw := io.Pipe() // client -> agent
	ar, aw := io.Pipe() // agent -> client
	go func() {
		defer aw.Close()
		_ = wire.WriteJSON(aw, wire.TReady, wire.Ready{Version: wire.Version, Build: "fake"})
		typ, p, err := wire.ReadFrame(cr, 1<<24)
		if err != nil || typ != wire.THello {
			return
		}
		var h wire.Hello
		_ = wire.DecodeJSON(p, &h)
		s.hello = &h
		if s.refuse != nil {
			_ = wire.WriteJSON(aw, wire.TRefuse, *s.refuse)
			return
		}
		_ = wire.WriteJSON(aw, wire.TNeed, wire.Need{})
		for {
			typ, _, err := wire.ReadFrame(cr, 1<<24)
			if err != nil || typ == wire.TEnd {
				break
			}
		}
		_ = wire.WriteFrame(aw, wire.TStdout, []byte("hello from the host\n"))
		_ = wire.WriteJSON(aw, wire.TExit, s.exit)
	}()
	return cw, ar, func() error { return nil }, nil
}

func runCLI(t *testing.T, dir string, tr *scripted, args ...string) (string, string, error) {
	t.Helper()
	defer crashAsFailure(t)
	root := NewRoot(Deps{
		Transport: func(*Options) (client.Transport, error) { return tr, nil },
		Getwd:     func() (string, error) { return dir, nil },
		Getenv:    onHost, // the pool is tested in pool_test.go
		Version:   "v0.0.0",
	})
	var so, se bytes.Buffer
	root.SetOut(&so)
	root.SetErr(&se)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return so.String(), se.String(), err
}

func gitModule(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := exec.Command("git", "-C", d, "init", "-q").Run(); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, "go.mod"), []byte("module m\n\ngo 1.21\n"), 0o644)
	_ = os.WriteFile(filepath.Join(d, "a.go"), []byte("package m\n"), 0o644)
	return d
}

func exitCode(err error) int {
	var e *ExitError
	if errors.As(err, &e) {
		return e.Code
	}
	if err == nil {
		return 0
	}
	return -1
}

func TestRunOpExitStatusAndStreaming(t *testing.T) {
	d := gitModule(t)
	tr := &scripted{}
	so, _, err := runCLI(t, d, tr, "test", "--cores", "2", "-count=1", "./...")
	if err != nil || !strings.Contains(so, "hello from the host") {
		t.Fatalf("%v %q", err, so)
	}
	if tr.hello.Op != "test" || tr.hello.Cores != 2 || !reflect.DeepEqual(tr.hello.Args, []string{"-count=1", "./..."}) {
		t.Errorf("hello: %+v", tr.hello)
	}
	tr = &scripted{exit: wire.Exit{Code: 1}}
	_, _, err = runCLI(t, d, tr, "test", "./...")
	if exitCode(err) != 1 {
		t.Errorf("go's status lost: %v", err)
	}
	if tr.hello.Cores != 4 {
		t.Errorf("default cores for test = %d", tr.hello.Cores)
	}
	tr = &scripted{}
	_, _, _ = runCLI(t, d, tr, "bench", "-bench=.", "./...")
	if tr.hello.Cores != 1 {
		t.Errorf("default cores for bench = %d", tr.hello.Cores)
	}
}

func TestRunOpRefusalCodes(t *testing.T) {
	d := gitModule(t)
	for _, code := range []int{wire.CodeBusy, wire.CodeRefused, wire.CodeOverloaded} {
		tr := &scripted{refuse: &wire.Refuse{Code: code, Msg: "no"}}
		_, _, err := runCLI(t, d, tr, "test", "./...")
		if exitCode(err) != code {
			t.Errorf("code %d came back as %v", code, err)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	d := gitModule(t)
	for _, a := range [][]string{
		{"fuzz", "./..."},
		{"exec"},
		{"status", "x"},
		{"build", "-o"},
		{"test", "--cores", "0"},
		{"setup", "extra"},
	} {
		tr := &scripted{}
		_, _, err := runCLI(t, d, tr, a...)
		if exitCode(err) != wire.CodeUsage {
			t.Errorf("%q: %v", a, err)
		}
		if tr.started != 0 {
			t.Errorf("%q: a usage error reached the transport", a)
		}
	}
}

func TestExecRefusesNonLinuxBinary(t *testing.T) {
	d := gitModule(t)
	bin := filepath.Join(d, "x.test")
	_ = os.WriteFile(bin, []byte("MZ"), 0o755)
	tr := &scripted{}
	_, _, err := runCLI(t, d, tr, "exec", bin, "-test.v")
	if exitCode(err) != wire.CodeUsage || tr.started != 0 {
		t.Errorf("%v started=%d", err, tr.started)
	}
	good := fakeELF(t, uint16(elf.EM_X86_64), 2, 2)
	_, _, err = runCLI(t, d, tr, "exec", good, "-test.v")
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.hello.Args) != 2 || !strings.HasPrefix(tr.hello.Args[0], ".offload-bin/") || tr.hello.Args[1] != "-test.v" {
		t.Errorf("args: %q", tr.hello.Args)
	}
}

func TestDevelopmentBuildNeedsAgentBinary(t *testing.T) {
	root := NewRoot(Deps{Getwd: func() (string, error) { return gitModule(t), nil }, Getenv: noenv, Version: "(devel)"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"status"})
	defer crashAsFailure(t)
	if err := root.Execute(); exitCode(err) != wire.CodeUsage {
		t.Errorf("%v", err)
	}
}

func TestVersionCommand(t *testing.T) {
	root := NewRoot(Deps{Getwd: os.Getwd, Getenv: noenv, Version: "v1.2.3"})
	var so bytes.Buffer
	root.SetOut(&so)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil || !strings.Contains(so.String(), "v1.2.3") {
		t.Errorf("%v %q", err, so.String())
	}
}
