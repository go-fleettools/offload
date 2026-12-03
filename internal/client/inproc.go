package client

import (
	"context"
	"io"

	"github.com/go-fleettools/offload/internal/agent"
)

// InProc is a Transport that runs the agent inside this process over pipes. It
// is what the tests (and `offload --local-agent`) use: no host needed.
type InProc struct{ Config agent.Config }

// Start implements Transport.
func (t InProc) Start(ctx context.Context) (io.WriteCloser, io.Reader, func() error, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := agent.Serve(ctx, inR, outW, t.Config)
		outW.CloseWithError(err)
		inR.Close()
		done <- err
	}()
	return inW, outR, func() error { return <-done }, nil
}
