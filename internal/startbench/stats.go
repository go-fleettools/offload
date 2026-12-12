// Package startbench measures the start-up wall time of several commands,
// interleaved on one pinned core, with a mandatory A/A control. The measuring
// half runs on the offload host (offload startbench-run); the statistics, the
// A/A rule and the report are plain functions so they can be tested alone.
package startbench

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Exit statuses of the measurement. 64..79 are offload's own (see internal/wire).
const (
	ExitUsage      = 64 // bad arguments
	ExitOverloaded = 72 // load above the gate at the start (same as wire.CodeOverloaded)
	ExitNoAA       = 78 // no A/A pair: nothing is reported
	ExitLoadEnd    = 79 // load above the gate at the end: the run is invalid
)

// ErrNoAA is returned when no pair of labels is an A/A control.
var ErrNoAA = errors.New("no A/A control: give two labels that run the same binary (same sha256), or declare a pair with --aa a,b")

var labelRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)

// Spec is one command to time: a label and its argv (Argv[0] is the program).
type Spec struct {
	Label string
	Argv  []string
}

// ParseSpec reads `label=path arg arg`; arguments are split on white space.
func ParseSpec(s string) (Spec, error) {
	label, rest, ok := strings.Cut(s, "=")
	if !ok || !labelRE.MatchString(label) {
		return Spec{}, fmt.Errorf("command %q: want label=path [args...] with a label of letters, digits, . _ + -", s)
	}
	argv := strings.Fields(rest)
	if len(argv) == 0 {
		return Spec{}, fmt.Errorf("command %q: no program after '='", s)
	}
	return Spec{Label: label, Argv: argv}, nil
}

// Stat is the summary of one label's rounds.
type Stat struct {
	Label            string
	Median, P10, P90 time.Duration
}

// Summarize sorts a copy of d; the percentiles are nearest rank and the median
// of an even count is the mean of the two middle values. d must not be empty.
func Summarize(label string, d []time.Duration) Stat {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	at := func(p int) time.Duration { return s[max(0, (n*p+99)/100-1)] }
	return Stat{Label: label, Median: (s[(n-1)/2] + s[n/2]) / 2, P10: at(10), P90: at(90)}
}

// Schedule is the execution order of every round (warm-up included): each
// round is a seeded shuffle of 0..n-1, so no label always runs first or right
// after the same neighbour, and the same seed replays the same order.
func Schedule(seed uint64, n, rounds int) [][]int {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	out := make([][]int, rounds)
	for r := range out {
		out[r] = rng.Perm(n)
	}
	return out
}

// Pair is two labels that must measure the same.
type Pair struct{ A, B string }

// ParsePair reads "a,b".
func ParsePair(s string) (Pair, error) {
	a, b, ok := strings.Cut(s, ",")
	if !ok || a == "" || b == "" || a == b {
		return Pair{}, fmt.Errorf("--aa %q: want two different labels, a,b", s)
	}
	return Pair{a, b}, nil
}

// FindPairs returns the A/A controls: every two labels with the same sha256,
// plus the declared pairs. hashes maps a label to its binary's hex sha256 and
// labels fixes the order. A declared pair naming an unknown label is an error;
// no pair at all is ErrNoAA.
func FindPairs(labels []string, hashes map[string]string, declared []Pair) ([]Pair, error) {
	known := map[string]bool{}
	for _, l := range labels {
		known[l] = true
	}
	var out []Pair
	seen := map[Pair]bool{}
	add := func(p Pair) {
		if p.A > p.B {
			p.A, p.B = p.B, p.A
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range declared {
		if !known[p.A] || !known[p.B] {
			return nil, fmt.Errorf("--aa %s,%s: unknown label", p.A, p.B)
		}
		add(p)
	}
	for i, a := range labels {
		for _, b := range labels[i+1:] {
			if hashes[a] != "" && hashes[a] == hashes[b] {
				add(Pair{a, b})
			}
		}
	}
	if len(out) == 0 {
		return nil, ErrNoAA
	}
	return out, nil
}

// NullDraws is the number of bootstrap draws behind the A/A floor.
const NullDraws = 1000

// FloorMethod describes the floor in the report.
const FloorMethod = "95th percentile of |median difference| over 1000 seeded bootstrap draws from each A/A pair's pooled rounds, never below the observed twin gap"

// medianOf sorts s in place and returns its median.
func medianOf(s []time.Duration) time.Duration {
	slices.Sort(s)
	n := len(s)
	return (s[(n-1)/2] + s[n/2]) / 2
}

// nullGap is the 95th percentile (nearest rank) of the median difference of
// two samples of the sizes of a and b drawn with replacement from their pool:
// what two runs of one and the same program differ by, 19 times out of 20.
func nullGap(a, b []time.Duration, seed uint64) time.Duration {
	pool := append(append([]time.Duration(nil), a...), b...)
	rng := rand.New(rand.NewPCG(seed, seed^0xd1b54a32d192ed03))
	da, db := make([]time.Duration, len(a)), make([]time.Duration, len(b))
	gaps := make([]time.Duration, NullDraws)
	for i := range gaps {
		for j := range da {
			da[j] = pool[rng.IntN(len(pool))]
		}
		for j := range db {
			db[j] = pool[rng.IntN(len(pool))]
		}
		gaps[i] = abs(medianOf(da) - medianOf(db))
	}
	slices.Sort(gaps)
	return gaps[(NullDraws*95+99)/100-1]
}

// Floor is the smallest median difference that this host, this core and this
// run can tell from nothing. For every A/A pair it is the 95th percentile of
// the null distribution of the median difference (nullGap, seeded by the run
// seed so a replay gives the same answer), and never below the gap the twins
// really showed; the floor is the largest over the pairs.
func Floor(samples map[string][]time.Duration, pairs []Pair, seed uint64) time.Duration {
	var f time.Duration
	for k, p := range pairs {
		a, b := samples[p.A], samples[p.B]
		if len(a) == 0 || len(b) == 0 {
			continue
		}
		observed := abs(medianOf(slices.Clone(a)) - medianOf(slices.Clone(b)))
		f = max(f, observed, nullGap(a, b, seed+uint64(k)))
	}
	return f
}

func abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Verdict judges a median difference against the A/A floor: a difference that
// is not larger than the floor is "not measurable", never a gain.
func Verdict(delta, floor time.Duration) string {
	switch {
	case abs(delta) <= floor:
		return "not measurable"
	case delta < 0:
		return "faster"
	default:
		return "slower"
	}
}
