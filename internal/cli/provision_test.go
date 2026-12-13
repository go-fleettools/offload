package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/client"
)

const testSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

const releasesJSON = `[{"version":"go1.27.5","files":[
 {"filename":"go1.27.5.linux-arm64.tar.gz","os":"linux","arch":"arm64","kind":"archive","sha256":"` + "ff" + `"},
 {"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + testSHA + `"}]}]`

// fakeHost models a host: state flags change as scripts run.
type fakeHost struct {
	calls     [][]string
	arch      string
	pkgs      bool
	goOK      bool
	goOut     string
	goExit    int // exit code of the installer script
	mounted   bool
	chowned   bool   // ~/.cache is owned by the user
	foreign   bool   // ~/.cache is mounted from something that is not the volume
	pkgStatus string // dpkg-query status of the last package, "" = ii
	cacheFull bool
	lsblk     string
	blkidType string
}

func (f *fakeHost) Run(_ context.Context, argv []string) ([]byte, error) {
	f.calls = append(f.calls, argv)
	rc := func(c int) error { return &client.RunError{Code: c, Stderr: "boom"} }
	switch argv[0] {
	case "uname":
		return []byte(f.arch + "\n"), nil
	case "dpkg-query":
		if !f.pkgs {
			return []byte("ii \n"), rc(1)
		}
		if f.pkgStatus != "" {
			return []byte(strings.Repeat("ii \n", 3) + f.pkgStatus + "\n"), nil
		}
		return []byte(strings.Repeat("ii \n", 4)), nil
	case "sudo":
		if argv[4] == "apt-get" && argv[len(argv)-1] != "update" {
			f.pkgs = true
		}
	case "sdk/go1.27.5/bin/go":
		if !f.goOK {
			return nil, rc(127)
		}
		return []byte(f.goOut), nil
	case "lsblk":
		return []byte(f.lsblk), nil
	case "sh":
		switch {
		case strings.HasPrefix(argv[2], "v=$1"):
			if f.goExit != 0 {
				return nil, rc(f.goExit)
			}
			f.goOK, f.goOut = true, "go version go1.27.5 linux/amd64\n"
		case strings.HasPrefix(argv[2], `c="$HOME`): // mount probe
			switch {
			case !f.mounted:
				return nil, rc(32)
			case f.foreign:
				return nil, rc(11)
			case !f.chowned:
				return nil, rc(12)
			}
		case strings.HasPrefix(argv[2], "sudo -n chown"):
			f.chowned = true
		case strings.HasPrefix(argv[2], `[ -d "$HOME/.cache" ]`): // cacheEmptyScript
			if f.cacheFull {
				return nil, rc(5)
			}
		case strings.HasPrefix(argv[2], "dev=$1\nuuid="): // mountScript
			f.mounted, f.chowned = true, true
		}
	}
	return nil, nil
}

func newHost() *fakeHost {
	return &fakeHost{
		arch: "x86_64",
		lsblk: `{"blockdevices":[
 {"name":"vda","type":"disk","fstype":null,"label":null,"mountpoints":[null],"children":[{"name":"vda1","type":"part","fstype":"ext4","mountpoints":["/"]}]},
 {"name":"vdb","type":"disk","fstype":null,"label":null,"mountpoints":[null]}]}`,
	}
}

func runProv(t *testing.T, f *fakeHost, doc string, args ...string) (string, error) {
	t.Helper()
	root := NewRoot(Deps{
		Remote:     func(string, io.Writer) client.Remote { return f },
		GoReleases: func(context.Context) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(doc)), nil },
	})
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append([]string{"provision"}, args...))
	err := root.Execute()
	return out.String(), err
}

func exitOf(t *testing.T, err error) int {
	t.Helper()
	var ee *ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("not an ExitError: %v", err)
	}
	return ee.Code
}

func TestProvisionFreshThenIdempotent(t *testing.T) {
	f := newHost()
	out, err := runProv(t, f, releasesJSON, "--host", "h1", "--go", "1.27.5")
	if err != nil {
		t.Fatal(err, out)
	}
	for _, w := range []string{"CHANGED packages", "CHANGED go ", "CHANGED volume", "formatted /dev/vdb", "provisioned h1"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
	n := len(f.calls)
	out, err = runProv(t, f, releasesJSON, "--host", "h1", "--go", "1.27.5")
	if err != nil || !strings.Contains(out, "nothing changed on h1") || strings.Contains(out, "CHANGED") {
		t.Fatalf("second run: %v\n%s", err, out)
	}
	for _, c := range f.calls[n:] {
		switch c[0] {
		case "sh", "sudo":
			if c[0] == "sh" && strings.HasPrefix(c[2], `c="$HOME`) {
				continue // the read-only mount probe
			}
			t.Errorf("second run mutated: %v", c)
		}
	}
}

func TestProvisionUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"--host", "h"}, {"--go", "1.27.5"}, {"--host", "h", "--go", "1.27.5", "extra"}} {
		_, err := runProv(t, newHost(), releasesJSON, args...)
		if err == nil || exitOf(t, err) != 64 {
			t.Errorf("%v: want 64, got %v", args, err)
		}
	}
}

func TestProvisionUnknownVersion(t *testing.T) {
	f := newHost()
	_, err := runProv(t, f, releasesJSON, "--host", "h", "--go", "1.99.9")
	if err == nil || exitOf(t, err) != 64 || len(f.calls) != 0 {
		t.Fatalf("err=%v calls=%d", err, len(f.calls))
	}
	_, err = runProv(t, f, releasesJSON, "--host", "h", "--go", "1.27.5; rm")
	if err == nil || exitOf(t, err) != 64 || len(f.calls) != 0 {
		t.Fatalf("injection: err=%v calls=%d", err, len(f.calls))
	}
}

func TestProvisionBadChecksumShape(t *testing.T) {
	doc := strings.Replace(releasesJSON, testSHA, "XYZ", 1)
	f := newHost()
	_, err := runProv(t, f, doc, "--host", "h", "--go", "1.27.5")
	if err == nil || exitOf(t, err) != 77 || len(f.calls) != 0 {
		t.Fatalf("err=%v calls=%d", err, len(f.calls))
	}
}

func TestProvisionGarbageReleaseList(t *testing.T) {
	_, err := runProv(t, newHost(), "not json", "--host", "h", "--go", "1.27.5")
	if err == nil || exitOf(t, err) != 77 {
		t.Fatal(err)
	}
}

func TestProvisionSHAMismatch(t *testing.T) {
	f := newHost()
	f.pkgs, f.goExit = true, 3
	out, err := runProv(t, f, releasesJSON, "--host", "h", "--go", "1.27.5")
	if err == nil || exitOf(t, err) != 77 || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if f.goOK {
		t.Fatal("installed despite mismatch")
	}
}

func TestProvisionWrongArch(t *testing.T) {
	f := newHost()
	f.arch = "aarch64"
	_, err := runProv(t, f, releasesJSON, "--host", "h", "--go", "1.27.5")
	if err == nil || exitOf(t, err) != 77 || len(f.calls) != 1 {
		t.Fatalf("err=%v calls=%d", err, len(f.calls))
	}
}

func TestProvisionWrongGoVersionOutput(t *testing.T) {
	f := newHost()
	f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.4 linux/amd64\n"
	_, err := runProv(t, f, releasesJSON, "--host", "h", "--go", "1.27.5")
	if err == nil || exitOf(t, err) != 77 {
		t.Fatal(err)
	}
}

func TestProvisionRefusesNonEmptyCache(t *testing.T) {
	f := newHost()
	f.pkgs, f.goOK, f.goOut, f.cacheFull = true, true, "go version go1.27.5 linux/amd64", true
	_, err := runProv(t, f, releasesJSON, "--host", "h", "--go", "1.27.5")
	if err == nil || exitOf(t, err) != 77 || !strings.Contains(err.Error(), "refusing") {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if c[0] == "lsblk" {
			t.Fatal("probed devices despite non-empty cache")
		}
	}
}

func TestProvisionVolumeChoice(t *testing.T) {
	cases := map[string]struct {
		lsblk  string
		mkfs   bool
		refuse bool
	}{
		"none":               {`{"blockdevices":[{"name":"vda","type":"disk","fstype":null,"mountpoints":[null],"children":[{"name":"vda1"}]}]}`, false, true},
		"two":                {`{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"mountpoints":[null]},{"name":"vdc","type":"disk","fstype":null,"mountpoints":[null]}]}`, false, true},
		"foreign filesystem": {`{"blockdevices":[{"name":"vdb","type":"disk","fstype":"xfs","mountpoints":[null]}]}`, false, true},
		"mounted":            {`{"blockdevices":[{"name":"vdb","type":"disk","fstype":null,"mountpoints":["/mnt"]}]}`, false, true},
		"already ours":       {`{"blockdevices":[{"name":"vdb","type":"disk","fstype":"ext4","label":"offload-cache","mountpoints":[null]}]}`, false, false},
		"bad name":           {`{"blockdevices":[{"name":"vdb;rm","type":"disk","fstype":null,"mountpoints":[null]}]}`, false, true},
		"garbage":            {`nope`, false, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newHost()
			f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64"
			f.lsblk = c.lsblk
			_, err := runProv(t, f, releasesJSON, "--host", "h", "--go", "1.27.5")
			if c.refuse {
				if err == nil || exitOf(t, err) != 77 {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			for _, call := range f.calls {
				if call[0] == "sh" && strings.Contains(call[2], "mkfs") {
					if c.refuse || !c.mkfs {
						t.Fatalf("formatted in case %q", name)
					}
				}
			}
		})
	}
}

func TestProvisionUnreachable(t *testing.T) {
	f := &unreachable{}
	_, err := runProv2(t, f)
	if err == nil || exitOf(t, err) != 71 {
		t.Fatal(err)
	}
}

// failing wraps a fakeHost and fails the first command match selects.
type failing struct {
	*fakeHost
	match func(argv []string) bool
	err   error
}

func (f *failing) Run(ctx context.Context, argv []string) ([]byte, error) {
	if f.match(argv) {
		f.calls = append(f.calls, argv)
		return nil, f.err
	}
	return f.fakeHost.Run(ctx, argv)
}

func script(prefix string) func([]string) bool {
	return func(a []string) bool { return a[0] == "sh" && strings.HasPrefix(a[2], prefix) }
}

func TestProvisionStepFailures(t *testing.T) {
	boom := &client.RunError{Code: 9, Stderr: "boom"}
	apt := func(verb string) func([]string) bool {
		return func(a []string) bool {
			return a[0] == "sudo" && a[len(a)-1] == verb || a[0] == "sudo" && verb == "install" && len(a) > 6 && a[6] == "install"
		}
	}
	cases := []struct {
		name  string
		prep  func(*fakeHost)
		match func([]string) bool
		then  func(*fakeHost) bool // must hold: nothing past the failure ran
		want  string
	}{
		{"apt update", func(*fakeHost) {}, apt("update"), func(f *fakeHost) bool { return !f.pkgs }, "apt-get update"},
		{"apt install", func(*fakeHost) {}, func(a []string) bool { return a[0] == "sudo" && a[len(a)-1] == "ca-certificates" }, func(f *fakeHost) bool { return !f.pkgs }, "apt-get install"},
		{"lsblk", func(f *fakeHost) { f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64" }, func(a []string) bool { return a[0] == "lsblk" }, func(f *fakeHost) bool { return !f.mounted }, "lsblk: exit status 9"},
		{"mkfs", func(f *fakeHost) { f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64" }, func(a []string) bool { return a[0] == "sh" && a[len(a)-2] == "provision" }, func(f *fakeHost) bool { return !f.mounted }, "mkfs /dev/vdb"},
		{"mount", func(f *fakeHost) { f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64" }, script("dev=$1\nuuid="), func(f *fakeHost) bool { return !f.mounted }, "mount"},
		{"cache probe", func(f *fakeHost) { f.pkgs, f.goOK, f.goOut = true, true, "go version go1.27.5 linux/amd64" }, script(`[ -d "$HOME/.cache" ]`), func(f *fakeHost) bool {
			for _, c := range f.calls {
				if c[0] == "lsblk" {
					return false
				}
			}
			return true
		}, "~/.cache"},
		{"go install", func(f *fakeHost) { f.pkgs = true }, script("v=$1"), func(f *fakeHost) bool { return !f.goOK }, "go install"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHost()
			c.prep(h)
			f := &failing{fakeHost: h, match: c.match, err: boom}
			_, err := runProv2(t, f)
			if err == nil || exitOf(t, err) != 77 || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want 77 containing %q, got %v", c.want, err)
			}
			if !c.then(h) {
				t.Fatalf("a step ran after the failure: %v", h.calls)
			}
		})
	}
}

// A client.Error from the runner keeps its own exit status.
func TestProvisionKeepsClientErrorCode(t *testing.T) {
	f := &failing{fakeHost: newHost(), match: func(a []string) bool { return a[0] == "uname" }, err: &client.Error{Code: 71, Msg: "gone"}}
	_, err := runProv2(t, f)
	if err == nil || exitOf(t, err) != 71 {
		t.Fatal(err)
	}
}

func TestProvisionInstallThatDoesNotTake(t *testing.T) {
	h := newHost()
	h.pkgs = true
	f := &failing{fakeHost: h, match: script("v=$1"), err: nil}
	_, err := runProv2(t, f) // the installer "succeeds" and installs nothing
	if err == nil || exitOf(t, err) != 77 || !strings.Contains(err.Error(), "does not report") {
		t.Fatal(err)
	}
}

func TestProvisionGarbageLsblkSaysSo(t *testing.T) {
	h := newHost()
	h.pkgs, h.goOK, h.goOut, h.lsblk = true, true, "go version go1.27.5 linux/amd64", "nope"
	_, err := runProv2(t, h)
	if err == nil || !strings.Contains(err.Error(), "cannot read lsblk") {
		t.Fatal(err)
	}
}

type unreachable struct{}

func (unreachable) Run(context.Context, []string) ([]byte, error) {
	return nil, &client.RunError{Code: 255, Stderr: "no route"}
}

func runProv2(t *testing.T, r client.Remote) (string, error) {
	t.Helper()
	root := NewRoot(Deps{
		Remote: func(string, io.Writer) client.Remote { return r },
		GoReleases: func(context.Context) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(releasesJSON)), nil
		},
	})
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"provision", "--host", "h", "--go", "1.27.5"})
	err := root.Execute()
	return out.String(), err
}
