package startbench

import (
	"fmt"
	"math"
	"strings"
)

// Usage is one run's resource usage from wait4: counts, never times. maxrss is
// deliberately absent: Go's os/exec starts the child with CLONE_VFORK|CLONE_VM
// and at exec the kernel folds the shared parent mm's high-water mark into the
// child's, so ru_maxrss is max(driver, child), not the child's.
type Usage struct {
	Minflt, Majflt, Nvcsw, Nivcsw float64
}

// UsageFields names the columns of the usage table, in order.
var UsageFields = []string{"minflt", "majflt", "nvcsw", "nivcsw"}

func (u Usage) fields() []float64 {
	return []float64{u.Minflt, u.Majflt, u.Nvcsw, u.Nivcsw}
}

// MedianUsage is the per-field median of the runs; ok is false for no runs.
func MedianUsage(runs []Usage) (Usage, bool) {
	if len(runs) == 0 {
		return Usage{}, false
	}
	var col [4][]float64
	for _, r := range runs {
		for i, v := range r.fields() {
			col[i] = append(col[i], v)
		}
	}
	return Usage{MedianOf(col[0]), MedianOf(col[1]), MedianOf(col[2]), MedianOf(col[3])}, true
}

// usageCell is one cell: the value and its signed difference from the
// baseline, never "-0".
func usageCell(v, base float64) string {
	d := math.Round(v - base)
	if d == 0 {
		return fmt.Sprintf("%.0f (+0)", v)
	}
	return fmt.Sprintf("%.0f (%+.0f)", v, d)
}

// renderUsage writes the usage table: the median of each field per label and
// its difference from the baseline. A label with no usage reads n/a.
func (r *Report) renderUsage(b *strings.Builder) {
	b.WriteString("Resource usage of the child from wait4 (getrusage): COUNTS, not times; median of the timed rounds, Δ against " + r.Baseline + ".\n\n")
	b.WriteString("| label | " + strings.Join(UsageFields, " | ") + " |\n|---|" + strings.Repeat("---:|", len(UsageFields)) + "\n")
	for _, l := range r.Labels {
		bl := r.baseOf(l)
		base, baseOK := r.Usage[bl]
		u, ok := r.Usage[l]
		fmt.Fprintf(b, "| %s |", l)
		for i, v := range u.fields() {
			switch {
			case !ok:
				b.WriteString(" n/a |")
			case l == bl:
				fmt.Fprintf(b, " %.0f |", v)
			case !baseOK:
				fmt.Fprintf(b, " %.0f (Δ n/a) |", v)
			default:
				fmt.Fprintf(b, " %s |", usageCell(v, base.fields()[i]))
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("\nmaxrss is not reported: the child is started with vfork semantics, so wait4's ru_maxrss inherits the driver's peak and is not the child's.\n\n")
}
