package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// admissionLimit is how long one admission attempt waits for the admission
// lock before it reports busy (a variable so tests can shorten it).
var admissionLimit = 10 * time.Second

// errLockWait is lockBlocking giving up on a lock somebody else holds: that is
// contention, unlike a failure to open or lock the file.
var errLockWait = errors.New("held for over")

// lease holds the per-core locks of one run.
type lease struct {
	locks []*lock
	cores []int // physical core indices
	cpus  []int // logical CPUs to pin to, lowest first
}

func (l *lease) release() {
	if l == nil {
		return
	}
	for _, k := range l.locks {
		k.release()
	}
	l.locks = nil
}

func (c *Config) topology() ([][]int, error) {
	if c.Topology != nil {
		return c.Topology, nil
	}
	return ReadTopology(c.SysCPU)
}

func (c *Config) sample() (map[int]float64, error) {
	read := func() (map[int]CPUStat, error) {
		if c.Stat != nil {
			return c.Stat()
		}
		f, err := openRead(c.ProcStat)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return ParseProcStat(f)
	}
	a, err := read()
	if err != nil {
		return nil, err
	}
	time.Sleep(c.Sample)
	b, err := read()
	if err != nil {
		return nil, err
	}
	return BusyFractions(a, b), nil
}

// acquire waits (up to the request's wait) for k idle physical cores and locks
// them. A run takes whole cores (both hardware threads), so two runs never
// share a core. At least cfg.Reserve physical cores are never handed out, and
// a core named in the request's avoid list never is. The returned code is the
// wire refusal code when err != nil.
func acquire(ctx context.Context, cfg Config, h *wire.Hello, notify func(string)) (*lease, int, error) {
	topo, err := cfg.topology()
	if err != nil {
		return nil, wire.CodeProtocol, fmt.Errorf("topology: %w", err)
	}
	var pool []int
	for i := range topo {
		if !slices.Contains(h.Avoid, i) {
			pool = append(pool, i)
		}
	}
	if h.Cores > len(pool)-cfg.Reserve {
		return nil, wire.CodeRefused, fmt.Errorf("%d cores requested, at most %d may be used (%d physical, %d reserved, %d avoided)",
			h.Cores, len(pool)-cfg.Reserve, len(topo), cfg.Reserve, len(h.Avoid))
	}
	locks := filepath.Join(cfg.Base, "locks")
	if err := os.MkdirAll(locks, 0o700); err != nil {
		return nil, wire.CodeProtocol, err
	}
	if err := CheckLocksDir(locks); err != nil {
		return nil, wire.CodeProtocol, err
	}
	deadline := time.Now().Add(time.Duration(h.WaitSec) * time.Second)
	notified := false
	for {
		l, code, why, err := attempt(cfg, h, topo, pool, locks)
		if err != nil {
			return nil, wire.CodeProtocol, err
		}
		if l != nil {
			return l, 0, nil
		}
		if time.Now().After(deadline) {
			return nil, code, errors.New(why)
		}
		if !notified {
			notify("waiting: " + why)
			notified = true
		}
		select {
		case <-ctx.Done():
			return nil, wire.CodeProtocol, ctx.Err()
		case <-time.After(cfg.Poll):
		}
	}
}

// attempt makes one admission decision under the machine-wide admission lock.
func attempt(cfg Config, h *wire.Hello, topo [][]int, pool []int, locks string) (*lease, int, string, error) {
	if h.MaxLoad > 0 {
		if load, err := readLoad(cfg); err == nil && load > h.MaxLoad {
			return nil, wire.CodeOverloaded, fmt.Sprintf("load %.1f is above the threshold %.1f", load, h.MaxLoad), nil
		}
	}
	adm, err := lockBlocking(filepath.Join(locks, "admission.lock"), admissionLimit)
	if errors.Is(err, errLockWait) {
		return nil, wire.CodeBusy, fmt.Sprintf("admission lock held for over %s by other admissions", admissionLimit), nil
	}
	if err != nil {
		return nil, 0, "", err
	}
	defer adm.release()

	var free []int
	held := map[int]*lock{}
	for _, c := range pool {
		k, err := tryLock(filepath.Join(locks, fmt.Sprintf("core-%d.lock", c)))
		if err != nil {
			releaseAll(held)
			return nil, 0, "", err
		}
		if k != nil {
			held[c] = k
			free = append(free, c)
		}
	}
	inUse := len(pool) - len(free)
	if inUse+h.Cores > len(pool)-cfg.Reserve {
		releaseAll(held)
		return nil, wire.CodeBusy, fmt.Sprintf("all offload slots are taken (%d of %d cores in use, %d reserved)", inUse, len(pool), cfg.Reserve), nil
	}
	busy, err := cfg.sample()
	if err != nil {
		releaseAll(held)
		return nil, 0, "", fmt.Errorf("cpu usage: %w", err)
	}
	idle := idleCores(topo, free, busy, cfg.IdleBelow)
	chosen := idle[:min(len(idle), h.Cores)]
	if len(chosen) < h.Cores {
		releaseAll(held)
		return nil, wire.CodeOverloaded, fmt.Sprintf("only %d idle physical cores, %d wanted", len(idle), h.Cores), nil
	}
	l := &lease{}
	for _, c := range chosen {
		l.locks = append(l.locks, held[c])
		delete(held, c)
		l.cores = append(l.cores, c)
		l.cpus = append(l.cpus, topo[c]...)
	}
	releaseAll(held)
	slices.Sort(l.cpus)
	return l, 0, "", nil
}

func releaseAll(m map[int]*lock) {
	for _, k := range m {
		k.release()
	}
}

// lockBlocking takes an exclusive flock, polling so it cannot hang forever.
func lockBlocking(path string, limit time.Duration) (*lock, error) {
	end := time.Now().Add(limit)
	for {
		k, err := tryLock(path)
		if err != nil {
			return nil, err
		}
		if k != nil {
			return k, nil
		}
		if time.Now().After(end) {
			return nil, fmt.Errorf("admission lock %s %w %s", path, errLockWait, limit)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// installLockName is the lock file an agent install holds (see the client's
// installLock script, which must name the same file).
const installLockName = "install.lock"

// whileIdle runs fn only while no run is live: it takes every core lock, which
// a run holds from admission to its end, under the admission lock so no
// admission is half-way. If any core is held, or a lock cannot be taken, fn is
// skipped (nil is returned: the next GC tries again). The cores stay locked
// while fn runs, so a run admitted meanwhile waits as "busy" instead of
// losing a module mid-build; the admission lock itself is released at once.
func whileIdle(cfg *Config, fn func() error) error {
	topo, err := cfg.topology()
	if err != nil {
		return nil
	}
	locks := filepath.Join(cfg.Base, "locks")
	if os.MkdirAll(locks, 0o700) != nil || CheckLocksDir(locks) != nil {
		return nil
	}
	adm, err := lockBlocking(filepath.Join(locks, "admission.lock"), 10*time.Second)
	if err != nil {
		return nil
	}
	held := map[int]*lock{}
	defer func() { releaseAll(held) }()
	for c := range topo {
		k, err := tryLock(filepath.Join(locks, fmt.Sprintf("core-%d.lock", c)))
		if err != nil || k == nil {
			adm.release()
			return nil
		}
		held[c] = k
	}
	// An agent install (`go install` on the host, run by the client over ssh)
	// uses the module cache without a core lease: it holds install.lock instead.
	inst, err := tryLock(filepath.Join(locks, installLockName))
	if err != nil || inst == nil {
		adm.release()
		return nil
	}
	held[-1] = inst
	adm.release()
	return fn()
}

// freeLine is the status line for the free space of the cache's filesystem. An
// unreadable filesystem says so: it is never shown as zero bytes.
func freeLine(cfg Config) string {
	got, err := freeOf(cfg)(cfg.Base)
	if err != nil {
		return fmt.Sprintf("free: unknown (cannot read the free space of %s: %v)\n", cfg.Base, err)
	}
	return fmt.Sprintf("free %d bytes (%.1f GiB) under %s\n", got, float64(got)/(1<<30), cfg.Base)
}

func statusText(cfg Config) string {
	topo, err := cfg.topology()
	if err != nil {
		return "topology: " + err.Error()
	}
	var b strings.Builder
	load, _ := readLoad(cfg)
	fmt.Fprintf(&b, "load1 %.2f, %d physical cores, %d reserved for others\n", load, len(topo), cfg.Reserve)
	locks := filepath.Join(cfg.Base, "locks")
	_ = os.MkdirAll(locks, 0o700) // before the free-space line: statfs needs the directory
	b.WriteString(freeLine(cfg))
	busy, serr := cfg.sample()
	if err := CheckLocksDir(locks); err != nil {
		return b.String() + "locks: " + err.Error() + "\n"
	}
	// Probing a core lock takes it for an instant: do it under the admission
	// lock so an admission in progress never sees a core falsely held.
	adm, aerr := lockBlocking(filepath.Join(locks, "admission.lock"), 10*time.Second)
	if aerr != nil {
		return b.String() + "admission: " + aerr.Error() + "\n"
	}
	defer adm.release()
	for i, cpus := range topo {
		state := "free"
		if k, err := tryLock(filepath.Join(locks, fmt.Sprintf("core-%d.lock", i))); err != nil {
			state = "?"
		} else if k == nil {
			state = "OFFLOAD"
		} else {
			k.release()
		}
		var worst float64
		for _, c := range cpus {
			worst = max(worst, busy[c])
		}
		if serr != nil {
			fmt.Fprintf(&b, "core %2d cpus %v %s\n", i, cpus, state)
		} else {
			fmt.Fprintf(&b, "core %2d cpus %v %-7s busy %3.0f%%\n", i, cpus, state, worst*100)
		}
	}
	return b.String()
}
