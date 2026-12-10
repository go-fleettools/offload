package startbench

import (
	"debug/buildinfo"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Report is everything one run learned, rendered as markdown by Render.
type Report struct {
	Host, CPUModel, Kernel, Go, Pin, Built string
	Seed                                   uint64
	Warmup, Rounds                         int
	Baseline                               string
	Gate, Load0, Load1                     float64
	Labels                                 []string
	Pairs                                  []Pair
	Stats                                  []Stat
	Nonzero                                map[string]int
	PMU                                    map[string]map[string]float64
	PMUErr                                 error
}

// builtWith lists the Go toolchain that built each command's program, "-" for
// a program that is not a Go binary.
func builtWith(specs []Spec) string {
	var parts []string
	for _, s := range specs {
		v := "-"
		if bi, err := buildinfo.ReadFile(s.Argv[0]); err == nil {
			v = bi.GoVersion
		}
		parts = append(parts, s.Label+" "+v)
	}
	return strings.Join(parts, ", ")
}

func us(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d)/float64(time.Microsecond)) }

// Render writes the report. A run whose end load is above the gate is invalid:
// its header is printed, its table is not.
func (r *Report) Render() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# startbench\n\n")
	fmt.Fprintf(&b, "- host: %s\n- cpu: %s\n- kernel: %s\n", r.Host, r.CPUModel, r.Kernel)
	fmt.Fprintf(&b, "- go: %s (driver); built with: %s\n", r.Go, r.Built)
	fmt.Fprintf(&b, "- pin: %s\n", r.Pin)
	fmt.Fprintf(&b, "- load: %.2f at start, %.2f at end (gate %.2f)\n", r.Load0, r.Load1, r.Gate)
	fmt.Fprintf(&b, "- rounds: %d (+%d warm-up), order shuffled every round, seed %d\n", r.Rounds, r.Warmup, r.Seed)
	var ps []string
	for _, p := range r.Pairs {
		ps = append(ps, p.A+"/"+p.B)
	}
	fmt.Fprintf(&b, "- A/A pairs: %s\n\n", strings.Join(ps, ", "))
	if r.Load1 > r.Gate {
		fmt.Fprintf(&b, "**INVALID RUN: the load at the end (%.2f) is above the gate (%.2f); no result is reported.**\n", r.Load1, r.Gate)
		return b.String()
	}

	med := map[string]time.Duration{}
	for _, s := range r.Stats {
		med[s.Label] = s.Median
	}
	floor := Floor(med, r.Pairs)
	base := med[r.Baseline]
	b.WriteString("| label | median µs | p10 | p90 | Δ vs " + r.Baseline + " | verdict |\n|---|---:|---:|---:|---:|---|\n")
	for _, s := range r.Stats {
		delta, verdict := "-", "baseline"
		if s.Label != r.Baseline {
			d := s.Median - base
			delta = fmt.Sprintf("%+.1f (%+.1f%%)", float64(d)/float64(time.Microsecond), 100*float64(d)/float64(base))
			verdict = Verdict(d, floor)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", s.Label, us(s.Median), us(s.P10), us(s.P90), delta, verdict)
	}
	fmt.Fprintf(&b, "\nA/A floor: %s µs (largest median gap between twins:", us(floor))
	for _, p := range r.Pairs {
		fmt.Fprintf(&b, " %s/%s %s", p.A, p.B, us(abs(med[p.A]-med[p.B])))
	}
	b.WriteString("). A difference not above the floor is \"not measurable\", never a gain.\n")
	if len(r.Nonzero) > 0 {
		var ls []string
		for l := range r.Nonzero {
			ls = append(ls, l)
		}
		sort.Strings(ls)
		b.WriteString("\nNon-zero exits (still timed):")
		for _, l := range ls {
			fmt.Fprintf(&b, " %s x%d", l, r.Nonzero[l])
		}
		b.WriteString("\n")
	}

	b.WriteString("\n")
	if r.PMUErr != nil {
		fmt.Fprintf(&b, "%v (%v)\n", ErrPMU, strings.TrimPrefix(r.PMUErr.Error(), ErrPMU.Error()+": "))
		return b.String()
	}
	b.WriteString("| label | " + strings.Join(PerfEvents, " | ") + " |\n|---|" + strings.Repeat("---:|", len(PerfEvents)) + "\n")
	for _, l := range r.Labels {
		fmt.Fprintf(&b, "| %s |", l)
		for _, ev := range PerfEvents {
			fmt.Fprintf(&b, " %.0f |", r.PMU[l][ev])
		}
		b.WriteString("\n")
	}
	return b.String()
}
