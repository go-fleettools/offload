package main

import (
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/cli"
	"github.com/go-hamadryad/hamadryad/cobra"
)

// The ExitError path of run goes through exitStatus: a code the remote agent
// chose (0 or 256) must come out as 75, a plain failure code unchanged.
func TestRunMapsAnExitErrorCodeThroughExitStatus(t *testing.T) {
	old := newRoot
	defer func() { newRoot = old }()
	for code, want := range map[int]int{0: 75, 256: 75, -3: 75, 3: 3, 76: 76} {
		newRoot = func() *cobra.Command {
			return &cobra.Command{
				Use: "offload", SilenceUsage: true, SilenceErrors: true,
				RunE: func(*cobra.Command, []string) error { return &cli.ExitError{Code: code, Msg: "x"} },
			}
		}
		got, se := runCapturing(t)
		if got != want {
			t.Errorf("ExitError{Code: %d} exits %d, want %d", code, got, want)
		}
		if !strings.Contains(se, "offload: x") {
			t.Errorf("stderr %q", se)
		}
	}
}
