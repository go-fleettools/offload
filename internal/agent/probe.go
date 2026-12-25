package agent

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/go-fleettools/offload/internal/wire"
)

// probeLockWait bounds the wait for the admission lock. A host whose lock is
// held longer counts as having no idle core, and says so with Probe.Locked.
var probeLockWait = time.Second

// probe measures what a client needs to choose a host. What cannot be read
// about the cores counts as none idle.
func probe(cfg Config, h *wire.Hello) *wire.Probe {
	p := &wire.Probe{Reserve: cfg.Reserve, Free: -1}
	p.Load1, _ = readLoad(cfg)
	_, err := cfg.GoRoot(h.Go)
	p.Go = err == nil
	locks := filepath.Join(cfg.Base, "locks")
	made := os.MkdirAll(locks, 0o700) // before statfs, which needs the directory
	if got, err := freeOf(cfg)(cfg.Base); err == nil {
		p.Free = int64(min(got, math.MaxInt64))
	}
	topo, err := cfg.topology()
	if err != nil {
		return p
	}
	p.Cores = len(topo)
	if made != nil || CheckLocksDir(locks) != nil {
		return p
	}
	busy, serr := cfg.sample() // outside the lock: it takes a while
	p.Locked = true            // until the admission lock is taken
	adm, err := lockBlocking(filepath.Join(locks, "admission.lock"), probeLockWait)
	if err != nil {
		return p
	}
	defer adm.release()
	p.Locked = false
	var free []int
	for i := range topo {
		k, err := tryLock(filepath.Join(locks, fmt.Sprintf("core-%d.lock", i)))
		switch {
		case err != nil:
		case k == nil:
			p.Held++
		default:
			k.release()
			free = append(free, i)
		}
	}
	if serr != nil {
		p.Idle = len(free)
		return p
	}
	p.Idle = len(idleCores(topo, free, busy, cfg.IdleBelow))
	return p
}
