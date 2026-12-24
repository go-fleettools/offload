package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// canned answers a probe with fixed bytes.
type canned struct {
	out     []byte
	start   error
	noWrite bool // the request cannot be sent
}

type deaf struct{ io.WriteCloser }

func (deaf) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

type sink struct{}

func (sink) Write(p []byte) (int, error) { return len(p), nil }
func (sink) Close() error                { return nil }

func (c canned) Start(context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	if c.start != nil {
		return nil, nil, nil, c.start
	}
	var in io.WriteCloser = sink{}
	if c.noWrite {
		in = deaf{in}
	}
	return in, bytes.NewReader(c.out), func() error { return nil }, nil
}

func frames(t *testing.T, fs ...any) []byte {
	t.Helper()
	var b bytes.Buffer
	for i := 0; i < len(fs); i += 2 {
		if err := wire.WriteJSON(&b, fs[i].(wire.Type), fs[i+1]); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

func TestProbeClient(t *testing.T) {
	ready := wire.Ready{Version: wire.Version}
	answer := wire.Exit{Probe: &wire.Probe{Cores: 7}}
	good := frames(t, wire.TReady, ready, wire.TExit, answer)
	for name, c := range map[string]struct {
		tr   canned
		want string // "" = the probe succeeds
	}{
		"good":        {canned{out: good}, ""},
		"start":       {canned{start: errors.New("no ssh")}, "no ssh"},
		"silent":      {canned{}, "did not start"},
		"old agent":   {canned{out: frames(t, wire.TReady, wire.Ready{Version: wire.Version + 1}, wire.TExit, answer)}, "bad greeting"},
		"deaf":        {canned{out: good, noWrite: true}, "sending the probe"},
		"hangs up":    {canned{out: frames(t, wire.TReady, ready)}, "waiting for the probe"},
		"refuses":     {canned{out: frames(t, wire.TReady, ready, wire.TRefuse, wire.Refuse{Code: wire.CodeSetup, Msg: "not today"})}, "not today"},
		"no probe in": {canned{out: frames(t, wire.TReady, ready, wire.TExit, wire.Exit{})}, "bad probe answer"},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panicked: %v", r)
				}
			}()
			p, err := Probe(context.Background(), c.tr, "1.27.4", -1, time.Minute)
			switch {
			case c.want == "" && (err != nil || p == nil || p.Cores != 7):
				t.Errorf("%+v %v", p, err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("%+v %v, want %q", p, err, c.want)
			}
		})
	}
}
