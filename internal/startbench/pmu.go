package startbench

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
)

// PerfEvents are the counters read per label (perf-stat(1) -e).
var PerfEvents = []string{"cycles:u", "cycles:k", "page-faults", "instructions:u"}

// ErrPMU means the counters cannot be read: perf is absent, the host has no
// PMU (a virtual machine often has none) or the kernel refuses.
var ErrPMU = errors.New("PMU unavailable")

// ParsePerf reads the machine-readable output of `perf stat -x,`
// ("value,unit,event,runtime,percent,..."). Every event of PerfEvents must be
// there with a number; a missing event or a "<not supported>" / "<not
// counted>" value is ErrPMU, so a counter that did not count is never a zero.
func ParsePerf(r io.Reader) (map[string]float64, error) {
	got := map[string]float64{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 3 {
			continue
		}
		ev := eventOf(f[2])
		if ev == "" {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(f[0]), 64)
		if err != nil {
			return nil, fmt.Errorf("%w: %s is %q", ErrPMU, ev, f[0])
		}
		got[ev] = v
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	for _, ev := range PerfEvents {
		if _, ok := got[ev]; !ok {
			return nil, fmt.Errorf("%w: no %s line", ErrPMU, ev)
		}
	}
	return got, nil
}

// eventOf names the wanted event a perf column holds, or "". Hybrid CPUs print
// "cpu_core/cycles:u/"; the wanted name is found inside it.
func eventOf(col string) string {
	for _, ev := range PerfEvents {
		if col == ev || strings.Contains(col, "/"+ev+"/") {
			return ev
		}
	}
	return ""
}

// MedianOf is the median of v (not empty), sorting a copy.
func MedianOf(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	return (s[(n-1)/2] + s[n/2]) / 2
}
