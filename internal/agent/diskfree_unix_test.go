//go:build linux || darwin

package agent

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestAvailFromStatRefusesNegativeBlockSize(t *testing.T) {
	if _, err := availFromStat(10, 0, -1); err != syscall.EINVAL {
		t.Fatalf("negative Bsize: err = %v, want EINVAL", err)
	}
	if got, err := availFromStat(10, -1, 4096); err != nil || got != 40960 {
		t.Fatalf("a non-positive Frsize falls back to Bsize: %d, %v", got, err)
	}
	if got, err := availFromStat(10, 0, 4096); err != nil || got != 40960 {
		t.Fatalf("availFromStat(10, 0, 4096) = %d, %v", got, err)
	}
	// f_bavail counts f_frsize units on linux, not f_bsize ones (statfs(2)).
	if got, err := availFromStat(10, 512, 4096); err != nil || got != 5120 {
		t.Fatalf("frsize must win over bsize: %d, %v", got, err)
	}
	if got, err := availFromStat(math.MaxUint64, 0, 2); err != nil || got != math.MaxUint64 {
		t.Fatalf("overflow must saturate: %d, %v", got, err)
	}
}

func TestStatfsFreeMissingPathErrors(t *testing.T) {
	if _, err := statfsFree(t.TempDir() + "/does/not/exist"); err == nil {
		t.Fatal("statfs of a missing path must fail, so checkFree can fail open")
	}
}

// A filesystem that cannot be read fails open, but says so.
func TestCheckFreeWarnsWhenItCannotRead(t *testing.T) {
	var got string
	cfg := Config{Base: "/data/cache/offload", Warn: func(s string) { got += s },
		Free: func(string) (uint64, error) { return 0, errors.New("EIO boom") }}
	if re := checkFree(cfg, &wire.Hello{MinFree: 1}); re != nil {
		t.Fatalf("an unreadable filesystem refused: %v", re)
	}
	for _, want := range []string{"/data/cache/offload", "EIO boom", "skipped"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning %q lacks %q", got, want)
		}
	}
	if !strings.HasSuffix(got, "\n") || strings.Count(got, "\n") != 1 {
		t.Errorf("warning is not one line: %q", got)
	}
}

// The check runs after the idle-time GC: a host under the floor before the GC
// and above it after must run. The fake sees the GC's stamp once it has run.
func TestServeChecksFreeAfterGC(t *testing.T) {
	cfg := serveCfg(t, "")
	cfg.Free = func(base string) (uint64, error) {
		if _, err := os.Stat(filepath.Join(base, "gc.stamp")); err == nil {
			return 50 << 30, nil
		}
		return 1 << 30, nil
	}
	f := script("true")
	h := execHello(f)
	h.MinFree = 5 << 30
	r := serveLiveUpload(t, cfg, h, f)
	if code := r.exit(t).Code; code != 0 {
		t.Fatalf("the check ran before the GC freed space: exit %d", code)
	}
}

func TestCheckFreeDisabledNeverReadsTheFilesystem(t *testing.T) {
	cfg := Config{Base: "x", Free: func(string) (uint64, error) {
		t.Fatal("a disabled check must not read the filesystem")
		return 0, nil
	}}
	if re := checkFree(cfg, &wire.Hello{MinFree: -1}); re != nil {
		t.Fatalf("disabled check refused: %v", re)
	}
}
