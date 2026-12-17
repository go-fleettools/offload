//go:build !windows

package agent

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestAvailBytesSaturates(t *testing.T) {
	for _, c := range []struct{ blocks, size, want uint64 }{
		{0, 4096, 0},
		{1000, 4096, 4096000},
		{math.MaxUint64, 1, math.MaxUint64},
		{math.MaxUint64, 2, math.MaxUint64}, // would wrap to MaxUint64-1
		{1 << 63, 2, math.MaxUint64},        // would wrap to 0
		{1 << 40, 1 << 30, math.MaxUint64},
	} {
		if got := availBytes(c.blocks, c.size); got != c.want {
			t.Errorf("availBytes(%d, %d) = %d, want %d", c.blocks, c.size, got, c.want)
		}
	}
}

func TestFloorFor(t *testing.T) {
	for _, c := range []struct {
		in    int64
		floor int64
		on    bool
	}{
		{0, DefaultMinFree, true},
		{1 << 20, 1 << 20, true},
		{-1, 0, false},
	} {
		f, on := floorFor(&wire.Hello{MinFree: c.in})
		if f != c.floor || on != c.on {
			t.Errorf("floorFor(%d) = %d,%v want %d,%v", c.in, f, on, c.floor, c.on)
		}
	}
}

func freeCfg(free uint64, err error) Config {
	return Config{
		Base:     "/state",
		Free:     func(string) (uint64, error) { return free, err },
		Hostname: func() (string, error) { return "ccdps-test", nil },
	}
}

func TestCheckFreeDecision(t *testing.T) {
	floor := int64(1000)
	h := &wire.Hello{MinFree: floor}
	if re := checkFree(freeCfg(999, nil), h); re == nil || re.code != wire.CodeDisk {
		t.Fatalf("one byte under the floor: %+v", re)
	}
	if re := checkFree(freeCfg(1000, nil), h); re != nil {
		t.Fatalf("exactly the floor refuses: %v", re.msg)
	}
	if re := checkFree(freeCfg(1001, nil), h); re != nil {
		t.Fatalf("above the floor refuses: %v", re.msg)
	}
	if re := checkFree(freeCfg(0, nil), &wire.Hello{MinFree: -1}); re != nil {
		t.Fatalf("a disabled check refuses: %v", re.msg)
	}
	if re := checkFree(freeCfg(0, errors.New("EIO")), h); re != nil {
		t.Fatalf("an unreadable filesystem refuses: %v", re.msg)
	}
	// The default floor applies when the request carries none.
	if re := checkFree(freeCfg(uint64(DefaultMinFree)-1, nil), &wire.Hello{}); re == nil {
		t.Fatal("default floor not applied")
	}
	if re := checkFree(freeCfg(uint64(DefaultMinFree), nil), &wire.Hello{}); re != nil {
		t.Fatal("default floor refuses at the floor")
	}
}

func TestCheckFreeMessageNamesHostPathAndBytes(t *testing.T) {
	re := checkFree(freeCfg(2_800_000, nil), &wire.Hello{MinFree: 5 << 30})
	if re == nil {
		t.Fatal("no refusal")
	}
	for _, want := range []string{"ccdps-test", "/state", "2800000 bytes free", "5368709120"} {
		if !strings.Contains(re.msg, want) {
			t.Errorf("%q lacks %q", re.msg, want)
		}
	}
	c := freeCfg(0, nil)
	c.Hostname = func() (string, error) { return "evil\nhost\x1b[0m", nil }
	if re := checkFree(c, &wire.Hello{MinFree: 1}); strings.ContainsAny(re.msg, "\n\x1b") {
		t.Fatalf("control characters in %q", re.msg)
	}
}

func TestStatfsFreeReadsTheRealFilesystem(t *testing.T) {
	if _, err := statfsFree(t.TempDir()); err != nil && !strings.Contains(err.Error(), "platform") {
		t.Fatal(err)
	}
}

// A symlink to another directory is judged by the filesystem it points to
// (statfs follows it), which is how ~/.cache -> /data/cache is handled.
func TestStatfsFreeFollowsSymlinks(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "cache")
	if err := os.Symlink(dir, link); err != nil {
		t.Skip(err)
	}
	want, err := statfsFree(dir)
	if err != nil {
		t.Skip(err)
	}
	got, err := statfsFree(link)
	if err != nil {
		t.Fatal(err)
	}
	// Same filesystem, so within a small drift of each other.
	if d := int64(got) - int64(want); d > 1<<30 || d < -(1<<30) {
		t.Fatalf("link %d dir %d", got, want)
	}
}

// The refusal comes before any work: no blob is received, no run directory is
// made, the toolchain program is never started, and no exit frame is sent.
func TestServeRefusesLowDiskBeforeAnyWork(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "started")
	cfg := serveCfg(t, "")
	cfg.Free = func(string) (uint64, error) { return 3 << 30, nil }
	cfg.Hostname = func() (string, error) { return "ccdps-4", nil }
	pinned := false
	cfg.Pin = func([]int) []string { pinned = true; return nil }
	f := script("touch " + marker)
	h := execHello(f)
	h.MinFree = 5 << 30
	r := serveLiveUpload(t, cfg, h, f)
	r.refusal(t, wire.CodeDisk, "host ccdps-4 has 3221225472 bytes free")
	if _, err := os.Stat(filepath.Join(cfg.Base, "runs")); !os.IsNotExist(err) {
		t.Fatalf("a run directory exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Base, "objects")); !os.IsNotExist(err) {
		t.Fatalf("the store was written: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the toolchain ran")
	}
	if pinned {
		t.Fatal("cores were pinned")
	}
	// The same request on a roomy host runs.
	cfg.Free = func(string) (uint64, error) { return 50 << 30, nil }
	r = serveLiveUpload(t, cfg, h, f)
	if r.exit(t).Code != 0 {
		t.Fatalf("roomy host: %+v", r.exit(t))
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control: the script did not run on a roomy host: %v", err)
	}
}

func TestValidateHelloMinFreeRange(t *testing.T) {
	h := execHello()
	h.MinFree = maxMinFree + 1
	if err := validateHello(h); err == nil {
		t.Fatal("an absurd floor is accepted")
	}
	h.MinFree = maxMinFree
	if err := validateHello(h); err != nil {
		t.Fatal(err)
	}
}
