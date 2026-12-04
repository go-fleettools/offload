package client

import (
	"context"
	"errors"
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
