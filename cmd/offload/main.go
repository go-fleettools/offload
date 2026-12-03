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
)

var osExit = os.Exit

func main() { osExit(run(os.Args[1:])) }

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd := cli.RootCmd()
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
		return ee.Code
	}
	fmt.Fprintln(os.Stderr, "offload:", err)
	return 64
}
