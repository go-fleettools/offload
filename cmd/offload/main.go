// Command offload runs go test, fuzz, bench and build on a shared remote host.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-fleettools/offload/internal/cli"
	"github.com/go-fleettools/offload/internal/wire"
)

var osExit = os.Exit

// newRoot builds the command tree; tests replace it to reach the exit paths.
var newRoot = cli.RootCmd

func main() { osExit(run(os.Args[1:])) }

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd := newRoot()
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	var ee *cli.ExitError
	if errors.As(err, &ee) {
		if ee.Msg != "" {
			fmt.Fprintln(os.Stderr, "offload:", ee.Msg)
		}
		return exitStatus(ee.Code)
	}
	fmt.Fprintln(os.Stderr, "offload:", err)
	return 64
}

// exitStatus keeps a failure a failure. The code may come from the remote
// agent: 0 would report success for an error, and a value above 255 is cut to
// 8 bits by the operating system (256 would exit 0). Anything outside 1..255
// is reported as a protocol error.
func exitStatus(code int) int {
	if code < 1 || code > 255 {
		return wire.CodeProtocol
	}
	return code
}
