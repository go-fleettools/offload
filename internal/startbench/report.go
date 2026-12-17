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
	Samples                                map[string][]time.Duration // every timed round of every label
	Nonzero                                map[string]int
	Usage                                  map[string]Usage // median wait4 rusage per label; absent = n/a
	PMU                                    map[string]map[string]float64
	PMUErr                                 error
	PMUVia                                 string // how the counters were read under --pmu-sudo; "" = directly

	Variants []string // the labels given on the command line, in order
	Copies   int      // copies shipped per variant (<= 1: the labels are the variants)
	RunNo    int      // 1-based number of this run when Runs > 1
	Runs     int
	// CreationOrder lists the copies' labels in the order the host created
	// them (rank 1 first); empty without copies.
	CreationOrder []string
	NoPMU         bool // an earlier run of several: the counters are read once, in the last

	floor    time.Duration
	floorSet bool
}

// baseOf is the label a row's delta is taken from: with copies, copy k of a
// variant is compared with copy k of the baseline.
func (r *Report) baseOf(label string) string {
	if r.Copies > 1 {
		if _, k, ok := SplitCopy(label); ok {
			return CopyLabel(r.Baseline, k)
		}
	}
	return r.Baseline
}

func (r *Report) theFloor() time.Duration {
	if !r.floorSet {
		r.floor, r.floorSet = Floor(r.Samples, r.Pairs, r.Seed), true
	}
	return r.floor
}

func (r *Report) twins() map[string]bool {
	twin := map[string]bool{}
	for _, p := range r.Pairs {
		twin[p.A], twin[p.B] = true, true
	}
	return twin
}

// VariantVerdict is the one verdict of a variant against the baseline.
type VariantVerdict struct {
	Variant string
	Deltas  []time.Duration // one per copy
	Verdict string
}

// Verdicts is the verdict of every variant but the baseline: the per-copy
// verdicts combined, so a variant is faster or slower only when all its copies
// agree and each clears the A/A floor.
func (r *Report) Verdicts() []VariantVerdict {
	med := map[string]time.Duration{}
	for _, s := range r.Stats {
		med[s.Label] = s.Median
	}
	floor, twin := r.theFloor(), r.twins()
	copies := max(r.Copies, 1)
	var out []VariantVerdict
	for _, v := range r.Variants {
		if v == r.Baseline {
			continue
		}
		vv := VariantVerdict{Variant: v}
		var each []string
		for k := 1; k <= copies; k++ {
			l := v
			if r.Copies > 1 {
				l = CopyLabel(v, k)
			}
			d := med[l] - med[r.baseOf(l)]
			vv.Deltas = append(vv.Deltas, d)
			each = append(each, r.judge(l, d, floor, twin))
		}
		vv.Verdict = Combine(each)
		out = append(out, vv)
	}
	return out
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

// copyMark words the verdict of one copy so that it cannot be quoted as the
// variant's: the quotable word is the "Verdict per variant" table's alone.
func copyMark(v string) string {
	switch v {
	case "faster", "slower":
		return "this copy only: " + v
	case "not measurable":
		return "this copy only: below floor"
	}
	return v
}

// judge is the verdict of one label against the baseline. A label whose runs
// failed, a failed baseline or a failed twin measured a failure, not a
// program: no verdict is given and the reason is.
func (r *Report) judge(label string, delta, floor time.Duration, twin map[string]bool) string {
	switch {
	case r.Nonzero[label] > 0:
		return fmt.Sprintf("no verdict: %d runs exited non-zero", r.Nonzero[label])
	case r.Nonzero[r.baseOf(label)] > 0:
		return "no verdict: the baseline failed"
	}
	for _, l := range r.Labels {
		if twin[l] && r.Nonzero[l] > 0 {
			return "no verdict: an A/A twin failed (" + l + ")"
		}
	}
	return Verdict(delta, floor)
}

func us(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d)/float64(time.Microsecond)) }

// Render writes the report. A run whose end load is above the gate is invalid:
// its header is printed, its table is not.
func (r *Report) Render() string {
	var b strings.Builder
	if r.Runs > 1 {
		fmt.Fprintf(&b, "# startbench run %d/%d\n\n", r.RunNo, r.Runs)
	} else {
		fmt.Fprintf(&b, "# startbench\n\n")
	}
	fmt.Fprintf(&b, "- host: %s\n- cpu: %s\n- kernel: %s\n", r.Host, r.CPUModel, r.Kernel)
	fmt.Fprintf(&b, "- go: %s (driver); built with: %s\n", r.Go, r.Built)
	fmt.Fprintf(&b, "- pin: %s\n", r.Pin)
	fmt.Fprintf(&b, "- load: %.2f at start, %.2f at end (gate %.2f)\n", r.Load0, r.Load1, r.Gate)
	fmt.Fprintf(&b, "- rounds: %d (+%d warm-up), order shuffled every round, seed %d\n", r.Rounds, r.Warmup, r.Seed)
	if len(r.CreationOrder) > 0 {
		var cs []string
		for i, l := range r.CreationOrder {
			cs = append(cs, fmt.Sprintf("%d=%s", i+1, l))
		}
		fmt.Fprintf(&b, "- copy creation order (rank=label, shuffled from the seed): %s\n", strings.Join(cs, ", "))
	}
	fmt.Fprintf(&b, "- A/A floor: %s\n", FloorMethod)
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
	floor, twin := r.theFloor(), r.twins()
	b.WriteString("| label | median µs | p10 | p90 | Δ vs " + r.Baseline + " | verdict |\n|---|---:|---:|---:|---:|---|\n")
	for _, s := range r.Stats {
		delta, verdict := "-", "baseline"
		if bl := r.baseOf(s.Label); s.Label != bl {
			base := med[bl]
			d := s.Median - base
			delta = fmt.Sprintf("%s (%s%%)", Signed(float64(d)/float64(time.Microsecond), 1), Signed(100*float64(d)/float64(base), 1))
			verdict = r.judge(s.Label, d, floor, twin)
			if r.Copies > 1 {
				verdict = copyMark(verdict)
			}
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", s.Label, us(s.Median), us(s.P10), us(s.P90), delta, verdict)
	}
	fmt.Fprintf(&b, "\nA/A floor: %s µs (%s; observed twin gaps:", us(floor), FloorMethod)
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
		b.WriteString("\nNon-zero exits (no verdict for these labels):")
		for _, l := range ls {
			fmt.Fprintf(&b, " %s x%d", l, r.Nonzero[l])
		}
		b.WriteString("\n")
	}

	if r.Copies > 1 {
		fmt.Fprintf(&b, "\nVerdict per variant: each ran as %d byte-identical copies, copy k against copy k of %s; faster or slower only when ALL copies agree in sign and each clears the floor, otherwise \"not measurable\".\n\n", r.Copies, r.Baseline)
		b.WriteString("| variant | Δ µs per copy | verdict |\n|---|---|---|\n")
		for _, v := range r.Verdicts() {
			var ds []string
			for _, d := range v.Deltas {
				ds = append(ds, Signed(float64(d)/float64(time.Microsecond), 1))
			}
			fmt.Fprintf(&b, "| %s | %s | %s |\n", v.Variant, strings.Join(ds, ", "), v.Verdict)
		}
	}

	b.WriteString("\n")
	r.renderUsage(&b)
	if r.NoPMU {
		return b.String()
	}
	if r.PMUErr != nil {
		fmt.Fprintf(&b, "%v (%v)\n", ErrPMU, strings.TrimPrefix(r.PMUErr.Error(), ErrPMU.Error()+": "))
		return b.String()
	}
	if r.PMUVia != "" {
		fmt.Fprintf(&b, "PMU: %s\n\n", r.PMUVia)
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
