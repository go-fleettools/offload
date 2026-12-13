package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
)

// chownFails mounts the volume, then fails at the chown line of mountScript.
type chownFails struct{ *fakeHost }

func (c chownFails) Run(ctx context.Context, argv []string) ([]byte, error) {
	out, err := c.fakeHost.Run(ctx, argv)
	if argv[0] == "sh" && strings.HasPrefix(argv[2], "dev=$1\nuuid=") {
		c.fakeHost.chowned = false // the mount happened, the chown did not
		return out, &client.RunError{Code: 1, Stderr: "sudo: a password is required"}
	}
	return out, err
}

func TestReviewMountedButNotChownedIsReportedProvisioned(t *testing.T) {
	f := newHost()
	out, err := runProv2(t, chownFails{f})
	t.Logf("run 1: err=%v\n%s", err, out)
	if err == nil {
		t.Fatal("run 1 should fail")
	}
	out, err = runProv(t, f, releasesJSON, "--host", "h1", "--go", "1.27.5")
	t.Logf("run 2: err=%v\n%s", err, out)
	if err == nil && strings.Contains(out, "nothing changed") {
		t.Errorf("DEFECT: ~/.cache was never chowned, yet run 2 exits 0 and says nothing changed")
	}
}
