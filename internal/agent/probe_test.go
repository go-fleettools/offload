//go:build !windows

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

func TestProbe(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.GoRoot = func(string) (string, error) { return "/go", nil }
	l, code, err := acquire(bounded(t), cfg, hello(2), func(string) {})
	if err != nil {
		t.Fatalf("%d %v", code, err)
	}
	defer l.release()
	p := probe(cfg, hello(1))
	if p.Cores != 4 || p.Reserve != 1 || p.Held != 2 || p.Idle != 2 || p.Free != 1<<40 || !p.Go || p.Locked {
		t.Errorf("probe: %+v", *p)
	}
	cfg.GoRoot = func(string) (string, error) { return "", errors.New("none") }
	cfg.Free = func(string) (uint64, error) { return 0, errors.New("no statfs") }
	if p := probe(cfg, hello(1)); p.Go || p.Free != -1 {
		t.Errorf("without toolchain and statfs: %+v", *p)
	}
}

// probed is probe with a panic reported as a failed assertion.
func probed(t *testing.T, cfg Config) (p wire.Probe) {
	t.Helper()
	cfg.GoRoot = func(string) (string, error) { return "/go", nil }
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("probe panicked: %v", r)
		}
	}()
	return *probe(cfg, hello(1))
}

func TestProbeCannotReadTheCores(t *testing.T) {
	old := probeLockWait
	defer func() { probeLockWait = old }()
	probeLockWait = 20 * time.Millisecond

	cfg := fakeConfig(t)
	cfg.Topology, cfg.SysCPU = nil, filepath.Join(t.TempDir(), "missing")
	if p := probed(t, cfg); p.Cores != 0 || p.Idle != 0 {
		t.Errorf("without topology: %+v", p)
	}
	// with no core to count, the admission lock is not taken
	if _, err := os.Stat(filepath.Join(cfg.Base, "locks", "admission.lock")); !os.IsNotExist(err) {
		t.Errorf("without topology: admission lock: %v", err)
	}

	cfg = fakeConfig(t)
	locks := filepath.Join(cfg.Base, "locks")
	if err := os.Mkdir(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locks, 0o777); err != nil {
		t.Fatal(err)
	}
	if p := probed(t, cfg); p.Cores != 4 || p.Idle != 0 {
		t.Errorf("locks writable by others: %+v", p)
	}

	cfg = fakeConfig(t)
	locks = filepath.Join(cfg.Base, "locks")
	if err := os.Mkdir(locks, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := tryLock(filepath.Join(locks, "admission.lock"))
	if err != nil || held == nil {
		t.Fatal(held, err)
	}
	defer held.release()
	if p := probed(t, cfg); p.Idle != 0 || !p.Locked {
		t.Errorf("admission lock held: %+v", p)
	}
}

func TestProbeWithoutALoadSample(t *testing.T) {
	cfg := fakeConfig(t)
	cfg.Stat = func() (map[int]CPUStat, error) { return nil, errors.New("no stat") }
	if p := probed(t, cfg); p.Idle != 4 {
		t.Errorf("every free core counts: %+v", p)
	}
}

func TestServeProbe(t *testing.T) {
	for _, c := range []struct {
		name string
		free uint64
		trim bool
	}{{"room", 1 << 40, false}, {"under the floor", 1, true}} {
		cfg := serveCfg(t, "")
		cfg.Free = func(string) (uint64, error) { return c.free, nil }
		h := hello(1)
		h.Op, h.MinFree = "probe", 1<<20
		r := serveBytes(t, cfg, hellos(t, h))
		if r.err != nil || len(r.frames) != 2 || r.frames[1].t != wire.TExit {
			t.Fatalf("%s: %v %q", c.name, r.err, r.types())
		}
		_, err := os.Stat(filepath.Join(cfg.Base, "gc.stamp"))
		if (err == nil) != c.trim {
			t.Errorf("%s: gc.stamp: %v", c.name, err)
		}
	}
}
