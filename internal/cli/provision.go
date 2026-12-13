package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-fleettools/offload/internal/client"
	"github.com/go-fleettools/offload/internal/wire"
	"github.com/go-hamadryad/hamadryad/cobra"
)

const goReleasesLimit = 32 << 20

// goReleasesURL is a variable only so a test can point it at httptest.
var goReleasesURL = "https://go.dev/dl/?mode=json&include=all"

// httpGoReleases fetches go.dev's release list over HTTPS only.
func httpGoReleases(ctx context.Context) (io.ReadCloser, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, goReleasesURL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	c := *http.DefaultClient
	c.CheckRedirect = httpsOnly
	resp, err := c.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("go.dev answered HTTP %d", resp.StatusCode)
	}
	return &limitedBody{io.LimitReader(resp.Body, goReleasesLimit), resp.Body, cancel}, nil
}

// httpsOnly refuses a redirect to anything but https, so a checksum is never
// taken from a downgraded connection, and keeps net/http's limit of 10 hops.
func httpsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("refusing a redirect to %s", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

type limitedBody struct {
	io.Reader
	c      io.Closer
	cancel context.CancelFunc
}

func (b *limitedBody) Close() error { defer b.cancel(); return b.c.Close() }

func provisionCmd(d Deps) *cobra.Command {
	var host, goVer string
	cmd := &cobra.Command{
		Use:   "provision --host ALIAS --go VERSION",
		Short: "Install Go, git, gcc and mount the data volume on a host",
		Long: `Bring a host to what offload needs, over ssh with the host's pinned keys:
the Go SDK at ~/sdk/go<VERSION> (its SHA-256 is read from go.dev and a
mismatch is refused), git, gcc, curl, and the data volume on ~/.cache (formatted
only when it carries no filesystem at all, never reformatted). Idempotent: a
second run changes nothing and says so. Data blkid cannot recognise (plain
dm-crypt, a raw database device) looks blank to it: check the spare disk. Both flags are required; no default
host is assumed.`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return fail(wire.CodeUsage, "provision takes no arguments, only --host and --go")
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if host == "" || goVer == "" {
				return fail(wire.CodeUsage, "provision needs both --host and --go")
			}
			return runProvision(cmd, d, host, goVer)
		},
	}
	cmd.Flags().StringVar(&host, "host", "", "ssh alias of the host (required)")
	cmd.Flags().StringVar(&goVer, "go", "", "Go version to install, e.g. 1.27.5 (required)")
	return cmd
}

func runProvision(cmd *cobra.Command, d Deps, host, goVer string) error {
	open := d.GoReleases
	if open == nil {
		open = httpGoReleases
	}
	doc, err := open(cmd.Context())
	if err != nil {
		return fail(wire.CodeSetup, "cannot read the go.dev release list: %v", err)
	}
	defer doc.Close()
	sum, err := client.GoArchiveSHA256(doc, goVer)
	if err != nil {
		return asExit(err)
	}
	var r client.Remote
	if d.Remote != nil {
		r = d.Remote(host, cmd.ErrOrStderr())
	} else {
		r = &client.SSH{Host: host, Stderr: cmd.ErrOrStderr()}
	}
	steps, err := client.Provision(cmd.Context(), r, client.Plan{GoVersion: goVer, GoSHA256: sum})
	out := cmd.OutOrStdout()
	changed := false
	for _, s := range steps {
		mark := "ok     "
		if s.Changed {
			mark, changed = "CHANGED", true
		}
		fmt.Fprintf(out, "%s %-8s %s\n", mark, s.Name, s.Detail)
	}
	if err != nil {
		return asExit(err)
	}
	if changed {
		fmt.Fprintln(out, "offload: provisioned", host)
	} else {
		fmt.Fprintln(out, "offload: nothing changed on", host)
	}
	return nil
}
