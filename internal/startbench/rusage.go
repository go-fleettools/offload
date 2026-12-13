package startbench

import (
	"fmt"
	"strings"
)

// Usage is one run's resource usage from wait4: counts (and a size), never
// times.
type Usage struct {
	Minflt, Majflt, MaxRSS, Nvcsw, Nivcsw float64
}

// UsageFields names the columns of the usage table, in order.
var UsageFields = []string{"minflt", "majflt", "maxrss KiB", "nvcsw", "nivcsw"}

func (u Usage) fields() []float64 {
	return []float64{u.Minflt, u.Majflt, u.MaxRSS, u.Nvcsw, u.Nivcsw}
}

// MedianUsage is the per-field median of the runs; ok is false for no runs.
func MedianUsage(runs []Usage) (Usage, bool) {
	if len(runs) == 0 {
		return Usage{}, false
	}
	var col [5][]float64
	for _, r := range runs {
		for i, v := range r.fields() {
			col[i] = append(col[i], v)
		}
	}
	return Usage{MedianOf(col[0]), MedianOf(col[1]), MedianOf(col[2]), MedianOf(col[3]), MedianOf(col[4])}, true
}

// renderUsage writes the usage table: the median of each field per label and
// its difference from the baseline. A label with no usage reads n/a.
func (r *Report) renderUsage(b *strings.Builder) {
	b.WriteString("Resource usage of the child from wait4 (getrusage): COUNTS (and maxrss in KiB), not times; median of the timed rounds, Δ against " + r.Baseline + ".\n\n")
	b.WriteString("| label | " + strings.Join(UsageFields, " | ") + " |\n|---|" + strings.Repeat("---:|", len(UsageFields)) + "\n")
	base, baseOK := r.Usage[r.Baseline]
	for _, l := range r.Labels {
		u, ok := r.Usage[l]
		fmt.Fprintf(b, "| %s |", l)
		for i, v := range u.fields() {
			switch {
			case !ok:
				b.WriteString(" n/a |")
			case l == r.Baseline:
				fmt.Fprintf(b, " %.0f |", v)
			case !baseOK:
				fmt.Fprintf(b, " %.0f (Δ n/a) |", v)
			default:
				fmt.Fprintf(b, " %.0f (%+.0f) |", v, v-base.fields()[i])
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
}
