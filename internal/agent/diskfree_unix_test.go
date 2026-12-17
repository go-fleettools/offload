//go:build linux || darwin

package agent

import (
	"math"
	"syscall"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestAvailFromStatRefusesNegativeBlockSize(t *testing.T) {
	if _, err := availFromStat(10, -1); err != syscall.EINVAL {
		t.Fatalf("negative Bsize: err = %v, want EINVAL", err)
	}
	if got, err := availFromStat(10, 4096); err != nil || got != 40960 {
		t.Fatalf("availFromStat(10, 4096) = %d, %v", got, err)
	}
	if got, err := availFromStat(math.MaxUint64, 2); err != nil || got != math.MaxUint64 {
		t.Fatalf("overflow must saturate: %d, %v", got, err)
	}
}

func TestStatfsFreeMissingPathErrors(t *testing.T) {
	if _, err := statfsFree(t.TempDir() + "/does/not/exist"); err == nil {
		t.Fatal("statfs of a missing path must fail, so checkFree can fail open")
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
