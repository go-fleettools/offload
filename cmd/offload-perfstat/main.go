// Command offload-perfstat is the root wrapper for `offload startbench
// --pmu-sudo`; see package perfstat. It parses its arguments by hand on
// purpose: its argument list is the measured program, and nothing else.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/go-fleettools/offload/internal/perfstat"
)

var (
	osExit               = os.Exit
	executable           = os.Executable
	geteuid              = os.Geteuid
	stdout     io.Writer = os.Stdout
	stderr     io.Writer = os.Stderr
)

func main() { osExit(run(os.Args[1:])) }

func run(args []string) int {
	p := perfstat.Default
	self, err := executable()
	if err != nil {
		fmt.Fprintln(stderr, "offload-perfstat:", err)
		return 2
	}
	p.Self = self
	if len(args) > 0 && args[0] == "--drop" {
		return perfstat.Drop(p, args, os.Getenv, geteuid(), stderr)
	}
	return perfstat.Run(p, args, os.Getenv, geteuid(), stdout, stderr)
}
