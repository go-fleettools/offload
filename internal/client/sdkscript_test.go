//go:build linux

package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sdkHost is a fake host: a HOME, a PATH directory with a fake `go` that
// answers `go env GOROOT` (the host's toolchain download) and a fake
// toolchain whose bin/go records that the agent was built with it.
type sdkHost struct {
	home, bin, log, marker, tool string
}

func newSDKHost(t *testing.T, goBody string) *sdkHost {
	t.Helper()
	h := &sdkHost{home: t.TempDir(), bin: t.TempDir()}
	h.log = filepath.Join(t.TempDir(), "calls")
	h.marker = filepath.Join(t.TempDir(), "built")
	h.tool = filepath.Join(t.TempDir(), "toolchain")
	write := func(p, body string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(h.tool, "bin", "go"), "#!/bin/sh\ntouch "+h.marker+"\n")
	write(filepath.Join(h.tool, "VERSION"), "go1.99.9\ntime 2026-01-01T00:00:00Z\n")
	write(filepath.Join(h.bin, "go"), "#!/bin/sh\necho \"$GOTOOLCHAIN $*\" >> "+h.log+"\n"+goBody)
	return h
}

func (h *sdkHost) run(t *testing.T) (string, error) {
	t.Helper()
	e := newEnv(t, nil)
	cmd := exec.Command("sh", "-c", buildScript(`"$HOME/.cache/offload/bin/v1"`, "1.99.9", "v1.0.0"))
	cmd.Env = append(os.Environ(), "HOME="+h.home, "PATH="+h.bin+":"+e.bin+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestSDKScriptInstallsAMissingSDKThenBuilds(t *testing.T) {
	h := newSDKHost(t, "")
	h.bin2(t)
	out, err := h.run(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(h.marker); err != nil {
		t.Errorf("the agent was not built with the installed SDK: %s", out)
	}
	if _, err := os.Stat(filepath.Join(h.home, "sdk", "go1.99.9", "bin", "go")); err != nil {
		t.Errorf("the SDK was not installed: %v", err)
	}
	calls, _ := os.ReadFile(h.log)
	if !strings.Contains(string(calls), "go1.99.9 env GOROOT") {
		t.Errorf("the host go was not asked for toolchain go1.99.9: %q", calls)
	}
	left, _ := filepath.Glob(filepath.Join(h.home, "sdk", "*.part.*"))
	if len(left) != 0 {
		t.Errorf("temporary copies left: %v", left)
	}
}

// bin2 rewrites the fake host go so that it prints the fake toolchain's path.
func (h *sdkHost) bin2(t *testing.T) {
	t.Helper()
	body := "#!/bin/sh\necho \"$GOTOOLCHAIN $*\" >> " + h.log + "\necho " + h.tool + "\n"
	if err := os.WriteFile(filepath.Join(h.bin, "go"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestSDKScriptLeavesAnInstalledSDKAlone(t *testing.T) {
	h := newSDKHost(t, "exit 1\n")
	if err := os.MkdirAll(filepath.Join(h.home, "sdk", "go1.99.9", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.home, "sdk", "go1.99.9", "bin", "go"), []byte("#!/bin/sh\ntouch "+h.marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := h.run(t)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if calls, err := os.ReadFile(h.log); err == nil {
		t.Errorf("the host go was called although the SDK exists: %q", calls)
	}
	if _, err := os.Stat(h.marker); err != nil {
		t.Errorf("the existing SDK was not used: %s", out)
	}
}

func TestSDKScriptRefusesWhenTheHostCannotFetchIt(t *testing.T) {
	h := newSDKHost(t, "exit 1\n")
	out, err := h.run(t)
	if err == nil {
		t.Fatalf("the script went on without an SDK:\n%s", out)
	}
	if !strings.Contains(out, "could not fetch go1.99.9") {
		t.Errorf("the refusal does not say why: %s", out)
	}
	if _, err := os.Stat(filepath.Join(h.home, "sdk", "go1.99.9")); err == nil {
		t.Error("an SDK directory was created by a failed fetch")
	}
	if _, err := os.Stat(h.marker); err == nil {
		t.Error("the agent was built without an SDK")
	}
}

func TestSDKScriptRefusesAToolchainWithoutGo(t *testing.T) {
	h := newSDKHost(t, "echo /nonexistent/toolchain\n")
	out, err := h.run(t)
	if err == nil || !strings.Contains(out, "has no bin/go") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(h.home, "sdk", "go1.99.9")); err == nil {
		t.Error("an SDK directory was created from a missing toolchain")
	}
}

// A host go older than 1.21 ignores GOTOOLCHAIN and answers with its own GOROOT:
// it must not be installed under the requested version's name.
func TestSDKScriptRefusesAToolchainOfAnotherVersion(t *testing.T) {
	h := newSDKHost(t, "")
	h.bin2(t)
	if err := os.WriteFile(filepath.Join(h.tool, "VERSION"), []byte("go1.19.8\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := h.run(t)
	if err == nil || !strings.Contains(out, "not go1.99.9") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(h.home, "sdk", "go1.99.9")); err == nil {
		t.Error("a toolchain of another version was installed under the requested name")
	}
}

func TestSDKScriptCleansAFailedCopy(t *testing.T) {
	h := newSDKHost(t, "")
	h.bin2(t)
	// A file the copy cannot read makes cp fail half way.
	secret := filepath.Join(h.tool, "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(secret); err == nil {
		f.Close()
		t.Skip("running as a user that reads mode 000 files")
	}
	out, err := h.run(t)
	if err == nil || !strings.Contains(out, "could not copy") {
		t.Fatalf("the script went on: %v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(h.home, "sdk", "go1.99.9")); err == nil {
		t.Error("a half-copied SDK was left in place")
	}
	left, _ := filepath.Glob(filepath.Join(h.home, "sdk", "*.part.*"))
	if len(left) != 0 {
		t.Errorf("temporary copies left: %v", left)
	}
}
