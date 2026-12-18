package agent

import (
	"fmt"
	"math/bits"
	"os"
	"strings"

	"github.com/go-fleettools/offload/internal/wire"
)

// DefaultMinFree is the free space the agent requires on the filesystem of the
// state directory before it starts a run. A live run directory may grow to
// DefaultRunDirMax (4 GiB, a soft cap) and the build cache grows beside it, so
// the floor sits just above that cap: 5 GiB. The hosts measured in
// go-fleettools/offload#9 (20 GiB root disk) were void at 0 to 1.1 GiB free
// and healthy at 11 to 12 GiB, so the floor separates the two.
const DefaultMinFree int64 = 5 << 30

// maxMinFree bounds Hello.MinFree: no filesystem has a petabyte free, and a
// request for more is a mistake, not a floor.
const maxMinFree = 1 << 50

// freeBytes is the space an unprivileged user can still allocate on the
// filesystem holding path (statfs(2), following symlinks); tests replace it
// through Config.Free.
var freeBytes = statfsFree

// availBytes multiplies the available block count by the block size without
// wrapping: a product above MaxUint64 saturates.
func availBytes(bavail, bsize uint64) uint64 {
	hi, lo := bits.Mul64(bavail, bsize)
	if hi != 0 {
		return ^uint64(0)
	}
	return lo
}

// floorFor is the floor a request asks for: 0 means the agent default (a
// client older than this field), a negative value switches the check off.
func floorFor(h *wire.Hello) (floor int64, on bool) {
	switch {
	case h.MinFree < 0:
		return 0, false
	case h.MinFree == 0:
		return DefaultMinFree, true
	}
	return h.MinFree, true
}

// freeOf is the free-space reader of cfg: the injected one, else statfs.
func freeOf(cfg Config) func(string) (uint64, error) {
	if cfg.Free != nil {
		return cfg.Free
	}
	return freeBytes
}

// gcFreeBound sets the build cache bound of the GC: when the free space falls
// under twice the request's floor, the oldest build cache entries are removed
// until it is back above. The floor alone would leave the next run one build
// from a refusal, so the target keeps one more floor of headroom; the floor,
// and so the target, is --min-free-gb. A request with the check off (negative
// floor) switches the bound off too.
func gcFreeBound(cfg Config, h *wire.Hello) func(*GCPolicy) {
	return func(p *GCPolicy) {
		if floor, on := floorFor(h); on {
			// The cache is shared by every client of the host, so one request's
			// floor must not drive the trim past what the agent itself defaults
			// to: a --min-free-gb of 2^50 is refused, it must not empty the cache.
			p.Free, p.FreeTarget = freeOf(cfg), 2*min(floor, DefaultMinFree)
		}
	}
}

// checkFree refuses a run when the filesystem holding cfg.Base has less than
// the floor free. A filesystem that cannot be read does not refuse: the check
// is a guard against a known failure, not a new way to fail.
func checkFree(cfg Config, h *wire.Hello) *refusal {
	floor, on := floorFor(h)
	if !on {
		return nil
	}
	got, err := freeOf(cfg)(cfg.Base)
	if err != nil {
		if cfg.Warn != nil {
			cfg.Warn(fmt.Sprintf("offload: free-disk check skipped: cannot read the free space of %s: %v\n", cfg.Base, err))
		}
		return nil
	}
	if got >= uint64(floor) {
		return nil
	}
	host := "unknown host"
	hn := cfg.Hostname
	if hn == nil {
		hn = os.Hostname
	}
	if name, err := hn(); err == nil && name != "" {
		host = strings.Map(func(r rune) rune {
			if r < ' ' || r == 0x7f {
				return '?'
			}
			return r
		}, name)
	}
	return &refusal{wire.CodeDisk, fmt.Sprintf(
		"host %s has %d bytes free (%.1f GiB) under %s, below the floor of %d bytes (%.1f GiB); no run was started, pick another host or free space (--min-free-gb sets the floor)",
		host, got, float64(got)/(1<<30), cfg.Base, floor, float64(floor)/(1<<30))}
}
