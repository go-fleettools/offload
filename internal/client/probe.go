package client

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// ValidHost reports whether name can be given to ssh as a host.
func ValidHost(name string) bool { return hostRE.MatchString(name) }

// Probe asks the agent for its load and capacity, giving up after limit. It does
// not wait for the agent to exit: a host short of disk trims its cache after it
// has answered.
func Probe(ctx context.Context, tr Transport, goVersion string, minFree int64, limit time.Duration) (*wire.Probe, error) {
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(limit, cancel)
	defer timer.Stop()
	stdin, stdout, wait, err := tr.Start(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	p, err := probeConverse(stdin, stdout, &wire.Hello{
		Version: wire.Version, Op: "probe", Go: goVersion, Cores: 1, MaxOutput: 1 << 20, MinFree: minFree,
	})
	_ = stdin.Close()
	go func() {
		_ = wait()
		cancel()
	}()
	return p, err
}

func probeConverse(stdin io.Writer, stdout io.Reader, h *wire.Hello) (*wire.Probe, error) {
	proto := func(format string, a ...any) error {
		return &Error{wire.CodeProtocol, fmt.Sprintf(format, a...)}
	}
	t, p, err := wire.ReadFrame(stdout, 1<<20)
	if err != nil {
		return nil, startFailure(err)
	}
	var ready wire.Ready
	if t != wire.TReady || wire.DecodeJSON(p, &ready) != nil || ready.Version != wire.Version {
		return nil, proto("bad greeting from the agent")
	}
	if err := wire.WriteJSON(stdin, wire.THello, h); err != nil {
		return nil, proto("sending the probe: %v", err)
	}
	t, p, err = wire.ReadFrame(stdout, maxControl)
	if err != nil {
		return nil, proto("waiting for the probe: %v", err)
	}
	if t == wire.TRefuse {
		return nil, refusal(p)
	}
	var x wire.Exit
	if t != wire.TExit || wire.DecodeJSON(p, &x) != nil || x.Probe == nil {
		return nil, proto("bad probe answer")
	}
	return x.Probe, nil
}
