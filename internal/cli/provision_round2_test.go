package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
)

// A package removed but not purged (dpkg status "rc") is not installed.
func TestProvisionRemovedNotPurgedPackageIsReinstalled(t *testing.T) {
	f := newHost()
	f.pkgs, f.pkgStatus = true, "rc "
	f.goOK, f.goOut = true, "go version go1.27.5 linux/amd64\n"
	f.mounted, f.chowned = true, true
	out, err := runProv(t, f, releasesJSON, "--host", "h1", "--go", "1.27.5")
	if err != nil {
		t.Fatal(err, out)
	}
	if !strings.Contains(out, "CHANGED packages") {
		t.Errorf("a config-files-only package was reported installed:\n%s", out)
	}
	if len(f.calls) == 0 || f.calls[1][0] != "dpkg-query" {
		t.Errorf("packages not read with dpkg-query: %v", f.calls[1])
	}
}

// ~/.cache mounted from something else (tmpfs, another disk) is refused.
func TestProvisionForeignMountIsRefused(t *testing.T) {
	f := newHost()
	f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64\n"
	f.mounted, f.chowned, f.foreign = true, true, true
	out, err := runProv(t, f, releasesJSON, "--host", "h1", "--go", "1.27.5")
	if err == nil || exitOf(t, err) != 77 || strings.Contains(out, "nothing changed") {
		t.Fatalf("err=%v\n%s", err, out)
	}
}

// A failing repair chown is an error, not a silent success.
func TestProvisionRootOwnedChownFails(t *testing.T) {
	f := newHost()
	f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64\n"
	f.mounted = true
	out, err := runProv2(t, chownRepairFails{f})
	if err == nil || exitOf(t, err) != 77 || !strings.Contains(err.Error(), "chown") {
		t.Fatalf("err=%v\n%s", err, out)
	}
}

type chownRepairFails struct{ *fakeHost }

func (c chownRepairFails) Run(ctx context.Context, argv []string) ([]byte, error) {
	if argv[0] == "sh" && strings.HasPrefix(argv[2], "sudo -n chown") {
		return nil, &client.RunError{Code: 1, Stderr: "sudo: a password is required"}
	}
	return c.fakeHost.Run(ctx, argv)
}

// The right volume, owned by root, is repaired and reported as a change.
func TestProvisionRootOwnedVolumeIsChowned(t *testing.T) {
	f := newHost()
	f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64\n"
	f.mounted = true
	out, err := runProv(t, f, releasesJSON, "--host", "h1", "--go", "1.27.5")
	if err != nil || !strings.Contains(out, "CHANGED volume") || !f.chowned {
		t.Fatalf("chowned=%v err=%v\n%s", f.chowned, err, out)
	}
}
