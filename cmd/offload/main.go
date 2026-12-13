// Command offload runs go test, fuzz, bench and build on a shared remote host.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode"

	"github.com/go-fleettools/offload/internal/cli"
	"github.com/go-fleettools/offload/internal/wire"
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
			fmt.Fprintln(os.Stderr, "offload:", printable(ee.Msg))
		}
		return exitStatus(ee.Code)
	}
	fmt.Fprintln(os.Stderr, "offload:", printable(err.Error()))
	return 64
}

// printable replaces every control character of a message with '?': a message
// can carry text from a peer (an HTTP status line, a remote stderr), and the
// terminal must never interpret it as escape sequences.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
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
