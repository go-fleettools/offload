package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/startbench"
)

// TestStartbenchHelpNamesTheCopyBounds keeps the help in step with the bounds
// CheckCopies enforces: the long help is a constant, so a change of MaxCopies
// or MaxCopyFiles without its text fails here; the flag text is built from them.
func TestStartbenchHelpNamesTheCopyBounds(t *testing.T) {
	long := strings.Join(strings.Fields(startbenchLong), " ")
	want := fmt.Sprintf("--copies N (default 3, min 1, max %d, and at most %d copy files over all variants)", startbench.MaxCopies, startbench.MaxCopyFiles)
	if !strings.Contains(long, want) {
		t.Errorf("long help does not contain %q", want)
	}
	sb, _, err := RootCmd().Find([]string{"startbench"})
	if err != nil || sb.Name() != "startbench" {
		t.Fatalf("no startbench command: %v", err)
	}
	f := sb.Flags().Lookup("copies")
	if f == nil {
		t.Fatal("no --copies flag")
	}
	wantFlag := fmt.Sprintf("max %d, at most %d copy files", startbench.MaxCopies, startbench.MaxCopyFiles)
	if !strings.Contains(f.Usage, wantFlag) {
		t.Errorf("--copies usage %q does not contain %q", f.Usage, wantFlag)
	}
}
