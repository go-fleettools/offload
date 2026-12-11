// Not built on windows: these tests fake ssh and the agent with POSIX shell
// scripts and file modes, and the agent they drive is a stub on windows.

//go:build !windows

package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

const hostile = "\x1b[31mred\u009b2Jend"

func noControl(t *testing.T, what, s string) {
	t.Helper()
	if strings.ContainsAny(s, "\x1b\u009b") {
		t.Errorf("%s reaches the terminal with a control character: %q", what, s)
	}
	if !strings.Contains(s, "red") {
		t.Errorf("%s lost its text: %q", what, s)
	}
}

func TestTrimMsgCleans(t *testing.T) {
	noControl(t, "trimMsg", trimMsg(hostile))
}

func TestSSHOutCleansHostStderr(t *testing.T) {
	buf := make([]byte, 8)
	for name, code := range map[string]int{"not installed": 127, "unreachable": 255, "exited": 1} {
		b := &boundedBuf{}
		_, _ = b.Write([]byte(hostile))
		o := &sshOut{r: strings.NewReader(""), wait: func() error { return exitError(t, code) }, errs: b}
		_, err := o.Read(buf)
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		var te *TransportError
		if errors.As(err, &te) {
			noControl(t, name, te.Msg)
		}
		noControl(t, name, err.Error())
	}
}

func TestInstallCleansSetupOutput(t *testing.T) {
	fail := fakeSSH(t, "printf 'red\\033[31m\\302\\233 2J' >&2; exit 1")
	err := (&SSH{Host: "h", Agent: "v1", Command: fail}).Install(context.Background(), "1.27.4", "")
	var e *Error
	if !errors.As(err, &e) || e.Code != wire.CodeSetup {
		t.Fatalf("%v", err)
	}
	noControl(t, "install output", e.Msg)
}

// The results error printed after the exit frame (client.go, "offload: results:")
// carries local paths and OS errors, which can hold control characters (a -o
// target named with a C1 byte). It must go through clean like every other line.
// The build-on-the-host install must take the agent's install.lock before it
// runs go: the agent's cache trim skips while that lock is held.
func TestSSHInstallTakesTheInstallLockBeforeGo(t *testing.T) {
	logs := t.TempDir()
	argv := filepath.Join(logs, "argv")
	s := &SSH{Host: "fractal", Agent: "v0.2.1", Command: fakeSSH(t, "printf '%s\\n' \"$@\" > "+argv)}
	if err := s.Install(context.Background(), "1.27.4", ""); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(argv)
	got := string(b)
	lock := strings.Index(got, `flock -w 600 9 ||`)
	goRun := strings.Index(got, `/bin/go" install`)
	if lock < 0 || goRun < 0 || lock > goRun {
		t.Errorf("install.lock is not taken before go install (lock at %d, go at %d) in\n%s", lock, goRun, got)
	}
	if !strings.Contains(got, "command -v flock") {
		t.Errorf("no refusal when flock(1) is missing in\n%s", got)
	}
}

func TestResultsErrorLineIsCleaned(t *testing.T) {
	target := filepath.Join(t.TempDir(), "red\u009b2Jout")
	if err := os.WriteFile(target, []byte("not a program"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _, se, _ := play(t, func(r *Request) {
		r.Op, r.BuildOut = "build", target
		r.Args = []string{"."}
	}, simple, func(c *conv) {
		c.uploaded()
		_ = wire.WriteFrame(c.out, wire.TArtifact, []byte("junk"))
		_ = wire.WriteFrame(c.out, wire.TArtifactEnd, nil)
		c.send(wire.TExit, wire.Exit{Code: 0})
	})
	if !strings.Contains(se.String(), "offload: results: ") {
		t.Fatalf("no results error line: %q", se)
	}
	noControl(t, "results error", se.String())
}

func TestFuzzCorpusNamesAreCleaned(t *testing.T) {
	root := t.TempDir()
	s, se := sinkFor("fuzz", root, "")
	s.write(tarOf(t, "testdata/fuzz/F/red\u009b2J"))
	s.end()
	if err := s.finish(0); err != nil {
		t.Fatal(err)
	}
	noControl(t, "corpus line", se.String())
}
