package agent

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// CPUStat is one CPU's cumulative jiffies from /proc/stat (proc(5)).
type CPUStat struct{ Busy, Total uint64 }

// ParseProcStat reads the per-CPU lines ("cpuN user nice system idle iowait
// irq softirq steal ...") of /proc/stat. Busy is Total minus idle and iowait.
func ParseProcStat(r io.Reader) (map[int]CPUStat, error) {
	out := map[int]CPUStat{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 5 || !strings.HasPrefix(f[0], "cpu") || len(f[0]) == 3 {
			continue
		}
		n, err := strconv.Atoi(f[0][3:])
		if err != nil || n < 0 {
			continue
		}
		var v []uint64
		for _, s := range f[1:] {
			x, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("proc stat: %q: %w", s, err)
			}
			v = append(v, x)
		}
		// Fields 1..8 are user nice system idle iowait irq softirq steal;
		// guest times (9, 10) are already inside user and nice.
		if len(v) > 8 {
			v = v[:8]
		}
		var total uint64
		for _, x := range v {
			total += x
		}
		idle := v[3]
		if len(v) > 4 {
			idle += v[4]
		}
		out[n] = CPUStat{Busy: total - idle, Total: total}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("proc stat: no cpu lines")
	}
	return out, nil
}

// BusyFractions is the busy share of each CPU between two samples. A CPU whose
// counters did not advance counts as fully busy: "no information" must not
// read as "idle".
func BusyFractions(a, b map[int]CPUStat) map[int]float64 {
	out := make(map[int]float64, len(b))
	for n, y := range b {
		x, ok := a[n]
		if !ok || y.Total <= x.Total || y.Busy < x.Busy {
			out[n] = 1
			continue
		}
		out[n] = float64(y.Busy-x.Busy) / float64(y.Total-x.Total)
	}
	return out
}

// ParseCPUList parses a kernel cpulist such as "3,19" or "0-3,8".
func ParseCPUList(s string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return nil, fmt.Errorf("cpulist %q", s)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a || b > 1<<16 {
				return nil, fmt.Errorf("cpulist %q", s)
			}
		}
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out, nil
}

// ReadTopology groups logical CPUs into physical cores from
// cpuN/topology/thread_siblings_list under sysCPU (/sys/devices/system/cpu).
// Core index i is the i-th group by lowest CPU number.
func ReadTopology(sysCPU string) ([][]int, error) {
	seen := map[int]bool{}
	var groups [][]int
	for n := 0; ; n++ {
		b, err := readSmallFile(filepath.Join(sysCPU, fmt.Sprintf("cpu%d", n), "topology", "thread_siblings_list"))
		if err != nil {
			if n == 0 {
				return nil, err
			}
			break
		}
		if seen[n] {
			continue
		}
		g, err := ParseCPUList(string(b))
		if err != nil {
			return nil, err
		}
		sort.Ints(g)
		for _, c := range g {
			seen[c] = true
		}
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i][0] < groups[j][0] })
	return groups, nil
}

// ParseLoad1 reads the 1-minute load from /proc/loadavg.
func ParseLoad1(r io.Reader) (float64, error) {
	b, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		return 0, err
	}
	// An empty file leaves first empty, which ParseFloat refuses.
	var first string
	if f := strings.Fields(string(b)); len(f) > 0 {
		first = f[0]
	}
	return strconv.ParseFloat(first, 64)
}

// idleCores returns, from the candidate core indices, those whose every
// thread is below the busy threshold, least busy first.
func idleCores(topo [][]int, cand []int, busy map[int]float64, below float64) []int {
	type scored struct {
		core int
		load float64
	}
	var s []scored
	for _, c := range cand {
		var worst float64
		ok := true
		for _, cpu := range topo[c] {
			b, known := busy[cpu]
			if !known {
				ok = false
				break
			}
			worst = max(worst, b)
		}
		if ok && worst < below {
			s = append(s, scored{c, worst})
		}
	}
	sort.SliceStable(s, func(i, j int) bool { return s[i].load < s[j].load })
	out := make([]int, len(s))
	for i, x := range s {
		out[i] = x.core
	}
	return out
}

// lock is an exclusive flock on a file; the kernel drops it if the process dies.
type lock struct{ f *os.File }

// tryLock takes the lock file at path without blocking, creating it if it is
// missing. The file must be a regular file with one link, opened without
// following a symlink (createLockFile): the install script keeps the same
// condition, so a trim and an install always lock one inode. A file that is
// not is an error, never a lock.
func tryLock(path string) (*lock, error) {
	f, err := createLockFile(path)
	if err != nil {
		return nil, err
	}
	if err := flockNB(f); err != nil {
		f.Close()
		if errors.Is(err, errLockHeld) {
			return nil, nil
		}
		return nil, err
	}
	return &lock{f}, nil
}

func (l *lock) release() {
	if l != nil && l.f != nil {
		l.f.Close() // closing drops the flock
		l.f = nil
	}
}
