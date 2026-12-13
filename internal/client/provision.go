package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"

	"github.com/go-fleettools/offload/internal/wire"
)

// Remote runs one command on the host. argv is the command and its arguments:
// ssh joins them into ONE string for the remote shell, so Run single-quotes
// every element and none of them is ever interpreted. The fixed scripts of this
// file are passed as one such element (`sh -ec SCRIPT name args...`).
type Remote interface {
	Run(ctx context.Context, argv []string) ([]byte, error)
}

// RunError is a command that ran and exited with a status. ssh itself uses 255.
type RunError struct {
	Code   int
	Stderr string
}

func (e *RunError) Error() string {
	return fmt.Sprintf("exit status %d: %s", e.Code, e.Stderr)
}

// shQuote single-quotes s for a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Run implements Remote over ssh(1). Stdin is closed: a provisioning step never
// reads the terminal.
func (s *SSH) Run(ctx context.Context, argv []string) ([]byte, error) {
	if !hostRE.MatchString(s.Host) {
		return nil, &Error{wire.CodeUsage, fmt.Sprintf("host %q is not a plain host name", s.Host)}
	}
	if len(argv) == 0 {
		return nil, &Error{wire.CodeUsage, "empty remote command"}
	}
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shQuote(a)
	}
	args := append(s.base(), "--", s.Host, strings.Join(q, " "))
	cmd := commandContext(ctx, s.prog(), args...)
	var out, errBuf boundedBuf
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return []byte(out.String()), &RunError{Code: ee.ExitCode(), Stderr: trimMsg(errBuf.String())}
		}
		return nil, &Error{wire.CodeUnreachable, "cannot run ssh: " + clean(err.Error())}
	}
	return []byte(out.String()), nil
}

// Step is one provisioning step and what it did.
type Step struct {
	Name    string
	Changed bool
	Detail  string
}

// Plan is what Provision installs.
type Plan struct {
	GoVersion string // 1.27.5
	GoSHA256  string // published by go.dev for go<ver>.linux-amd64.tar.gz
}

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Packages offload and the fleet's builds need on a host.
var provisionPackages = []string{"git", "gcc", "curl", "ca-certificates"}

// cacheMount is the path, under $HOME, of the data volume.
const cacheMount = ".cache"

const volumeLabel = "offload-cache"

// goScript downloads the SDK, refuses a SHA-256 mismatch and moves it into
// place only when everything checked out. It never removes an existing
// sdk/go<ver>: a broken one is refused (exit 4).
const goScript = `v=$1; want=$2; d=sdk
[ ! -e "$d/go$v" ] || { echo "$d/go$v exists but does not run; remove it by hand" >&2; exit 4; }
mkdir -p "$d"
t=$(mktemp -d "$d/.provision.XXXXXX"); trap 'rm -rf "$t"' EXIT
curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --max-time 900 -o "$t/go.tgz" "https://go.dev/dl/go$v.linux-amd64.tar.gz"
echo "$want  $t/go.tgz" | sha256sum -c - >/dev/null 2>&1 || { echo "sha256 of the download is not $want" >&2; exit 3; }
mkdir "$t/x"; tar -xzf "$t/go.tgz" -C "$t/x"
[ -x "$t/x/go/bin/go" ] || { echo "the archive holds no go/bin/go" >&2; exit 5; }
mv "$t/x/go" "$d/go$v"`

// cacheEmptyScript refuses a ~/.cache that holds files: mounting over it would
// hide them.
const cacheEmptyScript = `[ -z "$(ls -A "$HOME/.cache" 2>/dev/null)" ] || exit 5`

// mkfsScript formats only a device that carries no filesystem and no partition
// table signature, whatever the caller probed.
const mkfsScript = `dev=$1
[ -z "$(sudo -n blkid -p -o value -s TYPE "$dev")" ] || { echo "$dev already carries a filesystem" >&2; exit 6; }
[ -z "$(sudo -n blkid -p -o value -s PTTYPE "$dev")" ] || { echo "$dev already carries a partition table" >&2; exit 6; }
sudo -n mkfs.ext4 -q -L offload-cache "$dev"`

// mountScript mounts the labelled volume on ~/.cache, persistently.
const mountScript = `mkdir -p "$HOME/.cache"
grep -q "^LABEL=offload-cache " /etc/fstab || echo "LABEL=offload-cache $HOME/.cache ext4 defaults,nofail 0 2" | sudo -n tee -a /etc/fstab >/dev/null
sudo -n mount "$HOME/.cache"
sudo -n chown "$(id -u):$(id -g)" "$HOME/.cache"`

type lsblkDevice struct {
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	FSType      *string         `json:"fstype"`
	Label       *string         `json:"label"`
	Mountpoints []*string       `json:"mountpoints"`
	Children    json.RawMessage `json:"children"`
}

type lsblkOut struct {
	Blockdevices []lsblkDevice `json:"blockdevices"`
}

func (d lsblkDevice) mounted() bool {
	for _, m := range d.Mountpoints {
		if m != nil && *m != "" {
			return true
		}
	}
	return false
}

func (d lsblkDevice) fstype() string {
	if d.FSType == nil {
		return ""
	}
	return *d.FSType
}

var devNameRE = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}$`)

// pickVolume reads lsblk's JSON and decides what to do with the data volume.
// Candidates are whole disks without partitions and without a mount. Exactly
// one must exist: one that already holds ext4 labelled offload-cache is only
// mounted; one with no filesystem is formatted.
func pickVolume(raw []byte) (dev string, format bool, err error) {
	var out lsblkOut
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", false, fmt.Errorf("cannot read lsblk: %w", err)
	}
	type cand struct {
		dev    string
		format bool
	}
	var cs []cand
	for _, d := range out.Blockdevices {
		if d.Type != "disk" || d.mounted() || len(d.Children) > 0 && string(d.Children) != "null" || !devNameRE.MatchString(d.Name) {
			continue
		}
		switch {
		case d.fstype() == "":
			cs = append(cs, cand{"/dev/" + d.Name, true})
		case d.fstype() == "ext4" && d.Label != nil && *d.Label == volumeLabel:
			cs = append(cs, cand{"/dev/" + d.Name, false})
		}
	}
	switch len(cs) {
	case 0:
		return "", false, errors.New("no unused data volume found (a whole disk with no partitions, no mount, and either no filesystem or ext4 labelled " + volumeLabel + ")")
	case 1:
		return cs[0].dev, cs[0].format, nil
	}
	return "", false, fmt.Errorf("%d candidate data volumes; refusing to choose", len(cs))
}

func exitCode(err error) (int, bool) {
	var re *RunError
	if errors.As(err, &re) {
		return re.Code, true
	}
	return 0, false
}

// Provision brings the host to the plan and reports each step. It is
// idempotent: a step already satisfied reports Changed=false and runs nothing.
func Provision(ctx context.Context, r Remote, p Plan) ([]Step, error) {
	if !goVerRE.MatchString(p.GoVersion) {
		return nil, &Error{wire.CodeUsage, fmt.Sprintf("go version %q", p.GoVersion)}
	}
	if !sha256RE.MatchString(p.GoSHA256) {
		return nil, &Error{wire.CodeUsage, "the Go archive checksum is not 64 lower-case hex digits"}
	}
	fail := func(step string, err error) error {
		var ce *Error
		if errors.As(err, &ce) {
			return ce
		}
		msg := clean(err.Error())
		if code, ok := exitCode(err); ok && code == 255 {
			return &Error{wire.CodeUnreachable, "host unreachable (ssh: " + msg + ")"}
		}
		return &Error{wire.CodeSetup, step + ": " + msg}
	}
	var steps []Step

	arch, err := r.Run(ctx, []string{"uname", "-m"})
	if err != nil {
		return steps, fail("architecture", err)
	}
	if got := string(bytes.TrimSpace(arch)); got != "x86_64" {
		return steps, &Error{wire.CodeSetup, fmt.Sprintf("the host is %q; offload hosts are linux/amd64 (x86_64)", clean(got))}
	}

	// Packages.
	_, err = r.Run(ctx, append([]string{"dpkg", "-s"}, provisionPackages...))
	switch code, isRun := exitCode(err); {
	case err == nil:
		steps = append(steps, Step{Name: "packages", Detail: strings.Join(provisionPackages, ", ") + " installed"})
	case isRun && code == 1:
		env := []string{"sudo", "-n", "env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "-o", "DPkg::Lock::Timeout=900"}
		if _, err := r.Run(ctx, append(append([]string{}, env...), "update")); err != nil {
			return steps, fail("apt-get update", err)
		}
		if _, err := r.Run(ctx, append(append(append([]string{}, env...), "install", "-y"), provisionPackages...)); err != nil {
			return steps, fail("apt-get install", err)
		}
		steps = append(steps, Step{Name: "packages", Changed: true, Detail: "installed " + strings.Join(provisionPackages, ", ")})
	default:
		return steps, fail("packages", err)
	}

	// Go SDK.
	goBin := "sdk/go" + p.GoVersion + "/bin/go"
	want := "go version go" + p.GoVersion + " linux/amd64"
	out, err := r.Run(ctx, []string{goBin, "version"})
	switch code, isRun := exitCode(err); {
	case err == nil && string(bytes.TrimSpace(out)) == want:
		steps = append(steps, Step{Name: "go", Detail: "~/sdk/go" + p.GoVersion + " is " + want})
	case err == nil:
		return steps, &Error{wire.CodeSetup, fmt.Sprintf("~/sdk/go%s reports %q, not %q", p.GoVersion, clean(string(bytes.TrimSpace(out))), want)}
	case isRun && (code == 126 || code == 127):
		if _, err := r.Run(ctx, []string{"sh", "-ec", goScript, "provision", p.GoVersion, p.GoSHA256}); err != nil {
			if c, ok := exitCode(err); ok && c == 3 {
				return steps, &Error{wire.CodeSetup, "go" + p.GoVersion + ": the download does not match the SHA-256 published by go.dev; nothing was installed"}
			}
			return steps, fail("go install", err)
		}
		out, err := r.Run(ctx, []string{goBin, "version"})
		if err != nil || string(bytes.TrimSpace(out)) != want {
			return steps, &Error{wire.CodeSetup, "go" + p.GoVersion + " was installed but does not report " + want}
		}
		steps = append(steps, Step{Name: "go", Changed: true, Detail: "installed ~/sdk/go" + p.GoVersion + " (sha256 verified)"})
	default:
		return steps, fail("go", err)
	}

	// Data volume on ~/.cache.
	_, err = r.Run(ctx, []string{"mountpoint", "-q", cacheMount})
	switch code, isRun := exitCode(err); {
	case err == nil:
		steps = append(steps, Step{Name: "volume", Detail: "~/.cache is a mount point"})
	case isRun && (code == 1 || code == 32): // 1: not a mount point; 32: no such directory
		if _, err := r.Run(ctx, []string{"sh", "-ec", cacheEmptyScript}); err != nil {
			if c, ok := exitCode(err); ok && c == 5 {
				return steps, &Error{wire.CodeSetup, "~/.cache holds files and is not a mount point; refusing to mount over it"}
			}
			return steps, fail("~/.cache", err)
		}
		raw, err := r.Run(ctx, []string{"lsblk", "-J", "-o", "NAME,TYPE,FSTYPE,LABEL,MOUNTPOINTS"})
		if err != nil {
			return steps, fail("lsblk", err)
		}
		dev, format, err := pickVolume(raw)
		if err != nil {
			return steps, &Error{wire.CodeSetup, err.Error()}
		}
		detail := "mounted " + dev
		if format {
			if _, err := r.Run(ctx, []string{"sh", "-ec", mkfsScript, "provision", dev}); err != nil {
				return steps, fail("mkfs "+dev, err)
			}
			detail = "formatted " + dev + " (ext4, label " + volumeLabel + ") and mounted"
		}
		if _, err := r.Run(ctx, []string{"sh", "-ec", mountScript}); err != nil {
			return steps, fail("mount", err)
		}
		steps = append(steps, Step{Name: "volume", Changed: true, Detail: detail + " on ~/.cache"})
	default:
		return steps, fail("volume", err)
	}
	return steps, nil
}

// goRelease is the part of go.dev/dl/?mode=json that provisioning reads.
type goRelease struct {
	Version string `json:"version"`
	Files   []struct {
		Filename string `json:"filename"`
		OS       string `json:"os"`
		Arch     string `json:"arch"`
		Kind     string `json:"kind"`
		SHA256   string `json:"sha256"`
	} `json:"files"`
}

// GoArchiveSHA256 returns the SHA-256 that go.dev publishes for
// go<version>.linux-amd64.tar.gz, from the JSON document at go.dev/dl.
func GoArchiveSHA256(doc io.Reader, version string) (string, error) {
	if !goVerRE.MatchString(version) {
		return "", &Error{wire.CodeUsage, fmt.Sprintf("go version %q", version)}
	}
	var rels []goRelease
	if err := json.NewDecoder(doc).Decode(&rels); err != nil {
		return "", &Error{wire.CodeSetup, "cannot read the go.dev release list: " + clean(err.Error())}
	}
	name := "go" + version + ".linux-amd64.tar.gz"
	for _, r := range rels {
		if r.Version != "go"+version {
			continue
		}
		for _, f := range r.Files {
			if f.Filename == name && f.OS == "linux" && f.Arch == "amd64" && f.Kind == "archive" {
				if !sha256RE.MatchString(f.SHA256) {
					return "", &Error{wire.CodeSetup, "go.dev publishes a malformed checksum for " + name}
				}
				return f.SHA256, nil
			}
		}
	}
	return "", &Error{wire.CodeUsage, "go.dev publishes no " + name}
}
