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
	"unicode"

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

const volumeLabel = "offload-cache"

// goScript downloads the SDK, refuses a SHA-256 mismatch and moves it into
// place only when everything checked out. It never removes an existing
// sdk/go<ver>: a broken one is refused (exit 4).
const goScript = `v=$1; want=$2; d=sdk
[ ! -e "$d/go$v" ] || { echo "$d/go$v exists but does not run; remove it by hand" >&2; exit 4; }
mkdir -p "$d"
t=$(mktemp -d "$d/.provision.XXXXXX"); trap 'rm -rf "$t"' EXIT
curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --max-time 900 --max-filesize 536870912 -o "$t/go.tgz" "https://go.dev/dl/go$v.linux-amd64.tar.gz"
echo "$want  $t/go.tgz" | sha256sum -c - >/dev/null 2>&1 || { echo "sha256 of the download is not $want" >&2; exit 3; }
mkdir "$t/x"; tar -xzf "$t/go.tgz" -C "$t/x"
[ -x "$t/x/go/bin/go" ] || { echo "the archive holds no go/bin/go" >&2; exit 5; }
mv "$t/x/go" "$d/go$v"`

// cacheEmptyScript refuses a ~/.cache that holds files: mounting over it would
// hide them.
// A ~/.cache that cannot be listed is not an empty one: exit 5 as well.
const cacheEmptyScript = `[ -d "$HOME/.cache" ] || exit 0
l=$(ls -A "$HOME/.cache") || exit 5
[ -z "$l" ] || exit 5`

// mkfsScript formats only a device that carries no filesystem and no partition
// table signature, whatever the caller probed. A device is blank only when
// blkid says so: exit 2 (nothing found) with no output. sh -e ignores a failing
// command substitution inside a test, so the status is captured by hand and
// every other answer (exit 8 ambivalent, 4 error, 127 absent...) is a refusal
// (exit 7), never a licence to format. blkid also exits 2 with no output for a
// device it cannot open (missing node, no permission), so the device is first
// read (one block, which fails on a missing, unreadable or non-device path) and
// read again right before mkfs.
const mkfsScript = `dev=$1
readable() { sudo -n dd if="$dev" bs=4096 count=1 of=/dev/null 2>/dev/null || { echo "cannot read $dev" >&2; exit 7; }; }
readable
probe() {
	rc=0; out=$(sudo -n blkid -p -o value -s "$1" "$dev") || rc=$?
	if [ "$rc" = 2 ] && [ -z "$out" ]; then return 0; fi
	if [ "$rc" = 0 ] && [ -n "$out" ]; then echo "$dev already carries a $2" >&2; exit 6; fi
	echo "cannot tell whether $dev is blank (blkid $1 exit $rc)" >&2; exit 7
}
probe TYPE filesystem
probe PTTYPE "partition table"
readable
sudo -n mkfs.ext4 -q -L offload-cache "$dev"`

// mountProbeScript says whether ~/.cache is a mount point. mountpoint(1) exits 0
// for a mount point and 32 for a directory that is not one; any other status is
// an error. A missing ~/.cache makes mountpoint fail with 1, which is not "not
// mounted" either, so it is told apart here with exit 10. Exits: 0 the labelled
// ext4 volume is mounted and owned by the user; 10 no ~/.cache; 32 not a mount
// point; 11 a mount point that is not the offload-cache ext4 volume (tmpfs,
// another disk); 12 the right volume, owned by someone else (an earlier chown
// failed); 13 mountpoint itself failed.
const mountProbeScript = `c="$HOME/.cache"
[ -e "$c" ] || exit 10
rc=0; mountpoint -q "$c" || rc=$?
[ "$rc" = 0 ] || { [ "$rc" = 32 ] && exit 32; echo "mountpoint $c failed (exit $rc)" >&2; exit 13; }
src=$(findmnt -n -o SOURCE -T "$c"); fst=$(findmnt -n -o FSTYPE -T "$c")
[ "$fst" = ext4 ] && [ "$(lsblk -n -o LABEL "$src")" = offload-cache ] || { echo "$c is mounted from $src ($fst), not the offload-cache volume" >&2; exit 11; }
[ "$(stat -c %u "$c")" = "$(id -u)" ] || exit 12`

// chownScript hands the mounted volume to the user.
const chownScript = `sudo -n chown -h "$(id -u):$(id -g)" "$HOME/.cache"`

// mountScript mounts the selected device on ~/.cache, persistently. The fstab
// entry names the device by UUID, not by label: another device carrying the
// label could otherwise be the one mounted and chowned. nosuid,nodev: the
// volume holds build caches, never device nodes or setuid programs.
const mountScript = `dev=$1
uuid=$(sudo -n blkid -p -o value -s UUID "$dev") || uuid=
case "$uuid" in ""|*[!0-9A-Fa-f-]*) echo "cannot read the UUID of $dev" >&2; exit 7;; esac
mkdir -p "$HOME/.cache"
grep -q "^UUID=$uuid " /etc/fstab || echo "UUID=$uuid $HOME/.cache ext4 defaults,nosuid,nodev,nofail 0 2" | sudo -n tee -a /etc/fstab >/dev/null
sudo -n mount "$HOME/.cache"
sudo -n chown -h "$(id -u):$(id -g)" "$HOME/.cache"`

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

// checkDeviceKeys refuses a device object whose mountpoints or fstype key is
// absent, or in which any key is repeated: encoding/json keeps the last of a
// repeated key and leaves an absent one at its zero value, which would read as
// "unmounted" and "no filesystem". Keys are compared the way encoding/json
// matches them: by Unicode simple case folding (so "mountpointſ", with U+017F,
// is the same key as "mountpoints"), see foldKey.
func checkDeviceKeys(raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("a block device is not an object")
	}
	seen := map[string]bool{}
	for dec.More() {
		// One home for a decoder error. Decode is never called after a
		// failed Token (whether the decoder keeps a Token error differs
		// between encoding/json implementations), so the first error of
		// either call is the one returned, and it is a refusal.
		t, err := dec.Token()
		var skip json.RawMessage
		if err == nil {
			err = dec.Decode(&skip)
		}
		if err != nil {
			return err
		}
		k, _ := t.(string)
		k = foldKey(k)
		if seen[k] {
			return fmt.Errorf("block device key %q is repeated", k)
		}
		seen[k] = true
	}
	for _, k := range []string{"mountpoints", "fstype"} {
		if !seen[foldKey(k)] {
			return fmt.Errorf("block device has no %q column", k)
		}
	}
	return nil
}

// pickVolume reads lsblk's JSON and decides what to do with the data volume.
// Candidates are whole disks without partitions and without a mount. Exactly
// one must exist: one that already holds ext4 labelled offload-cache is only
// mounted; one with no filesystem is formatted.
func pickVolume(raw []byte) (dev string, format bool, err error) {
	var top struct {
		Blockdevices []json.RawMessage `json:"blockdevices"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return "", false, fmt.Errorf("cannot read lsblk: %w", err)
	}
	var out lsblkOut
	for _, rd := range top.Blockdevices {
		var d lsblkDevice
		if err := json.Unmarshal(rd, &d); err != nil {
			return "", false, fmt.Errorf("cannot read lsblk: %w", err)
		}
		out.Blockdevices = append(out.Blockdevices, d)
	}
	// Every device of the tree is key-checked here (labelCount does it), so a
	// repeated or folded column is refused before any candidate is chosen.
	n := 0
	for _, rd := range top.Blockdevices {
		c, err := labelCount(rd, 0)
		if err != nil {
			return "", false, fmt.Errorf("cannot read lsblk: %w", err)
		}
		n += c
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
		// Only the chosen disk may carry the label, anywhere in the tree: a
		// partition or a mounted disk labelled the same is a second claimant
		// that a mount by label could resolve to.
		want := 0
		if !cs[0].format {
			want = 1
		}
		if n != want {
			return "", false, fmt.Errorf("%d devices carry the label %s besides the chosen disk; refusing to choose", n-want, volumeLabel)
		}
		return cs[0].dev, cs[0].format, nil
	}
	return "", false, fmt.Errorf("%d candidate data volumes; refusing to choose", len(cs))
}

// labelCount counts the devices of one lsblk subtree (the device itself and
// every descendant) whose label is the offload volume's. The depth is bounded.
func labelCount(raw json.RawMessage, depth int) (int, error) {
	if depth > 8 {
		return 0, errors.New("block devices nest too deeply")
	}
	if err := checkDeviceKeys(raw); err != nil {
		return 0, err
	}
	var d struct {
		Label    *string           `json:"label"`
		Children []json.RawMessage `json:"children"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return 0, err
	}
	n := 0
	if d.Label != nil && *d.Label == volumeLabel {
		n++
	}
	for _, c := range d.Children {
		k, err := labelCount(c, depth+1)
		if err != nil {
			return 0, err
		}
		n += k
	}
	return n, nil
}

// foldKey maps a key to the smallest rune of each rune's simple-folding orbit,
// so two keys that encoding/json would match (strings.EqualFold) share a form.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < m {
				m = f
			}
		}
		return m
	}, s)
}

// allInstalled reports whether dpkg-query printed n ${db:Status-Abbrev} lines,
// each of three characters (want, status, error flag) with status "i"
// (installed) and a blank error flag. The want column is free: a package put
// on hold with apt-mark reads "hi " and is installed.
func allInstalled(out []byte, n int) bool {
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != n {
		return false
	}
	for _, l := range lines {
		if len(l) != 3 || l[1] != 'i' || l[2] != ' ' {
			return false
		}
	}
	return true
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
	// dpkg -s exits 0 for a removed-but-not-purged package (rc), so the
	// status of each one is read and only status "i" with a blank error flag
	// counts as installed (a held package, "hi ", is installed).
	pout, err := r.Run(ctx, append([]string{"dpkg-query", "-W", "-f", "${db:Status-Abbrev}\\n"}, provisionPackages...))
	switch code, isRun := exitCode(err); {
	case err == nil && allInstalled(pout, len(provisionPackages)):
		steps = append(steps, Step{Name: "packages", Detail: strings.Join(provisionPackages, ", ") + " installed"})
	case err == nil || isRun && code == 1:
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
	_, err = r.Run(ctx, []string{"sh", "-ec", mountProbeScript})
	switch code, isRun := exitCode(err); {
	case err == nil:
		steps = append(steps, Step{Name: "volume", Detail: "~/.cache is the " + volumeLabel + " volume"})
	case isRun && code == 11:
		return steps, &Error{wire.CodeSetup, "~/.cache is a mount point, but not the " + volumeLabel + " ext4 volume; refusing to use it"}
	case isRun && code == 12:
		if _, err := r.Run(ctx, []string{"sh", "-ec", chownScript}); err != nil {
			return steps, fail("chown", err)
		}
		steps = append(steps, Step{Name: "volume", Changed: true, Detail: "~/.cache was not owned by the user; chowned"})
	case isRun && (code == 10 || code == 32): // 10: no ~/.cache yet; 32: a directory that is not a mount point
		if _, err := r.Run(ctx, []string{"sh", "-ec", cacheEmptyScript}); err != nil {
			if c, ok := exitCode(err); ok && c == 5 {
				return steps, &Error{wire.CodeSetup, "~/.cache holds files (or cannot be listed) and is not a mount point; refusing to mount over it"}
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
		if _, err := r.Run(ctx, []string{"sh", "-ec", mountScript, "provision", dev}); err != nil {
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
