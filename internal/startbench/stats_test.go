package startbench

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseSpec(t *testing.T) {
	s, err := ParseSpec("new=/bin/x  -a  b")
	if err != nil || s.Label != "new" || !reflect.DeepEqual(s.Argv, []string{"/bin/x", "-a", "b"}) {
		t.Fatalf("got %+v %v", s, err)
	}
	for _, bad := range []string{"", "noequal", "=/bin/x", "a b=/x", "-a=/x", "a=", "a=   ", strings.Repeat("a", 65) + "=/x"} {
		if _, err := ParseSpec(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ParseSpec(strings.Repeat("a", 64) + "=/x"); err != nil {
		t.Errorf("64-char label refused: %v", err)
	}
}

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

func TestSummarize(t *testing.T) {
	var d []time.Duration
	for i := 10; i >= 1; i-- { // unsorted input, 1..10
		d = append(d, ms(i))
	}
	s := Summarize("x", d)
	if s.Label != "x" || s.Median != ms(5)+ms(1)/2 || s.P10 != ms(1) || s.P90 != ms(9) {
		t.Fatalf("even: %+v", s)
	}
	if d[0] != ms(10) {
		t.Fatal("input was sorted in place")
	}
	s = Summarize("y", []time.Duration{ms(3), ms(1), ms(2)})
	if s.Median != ms(2) || s.P10 != ms(1) || s.P90 != ms(3) {
		t.Fatalf("odd: %+v", s)
	}
	if s = Summarize("z", []time.Duration{ms(7)}); s.Median != ms(7) || s.P10 != ms(7) || s.P90 != ms(7) {
		t.Fatalf("one: %+v", s)
	}
	h := make([]time.Duration, 100)
	for i := range h {
		h[i] = ms(i + 1)
	}
	if s = Summarize("h", h); s.P10 != ms(10) || s.P90 != ms(90) {
		t.Fatalf("100 values: %+v", s)
	}
}

func TestSchedule(t *testing.T) {
	a := Schedule(42, 4, 400)
	if len(a) != 400 {
		t.Fatalf("%d rounds", len(a))
	}
	first := map[int]int{}
	for _, r := range a {
		if len(r) != 4 {
			t.Fatalf("round %v", r)
		}
		s := slices.Clone(r)
		slices.Sort(s)
		if !slices.Equal(s, []int{0, 1, 2, 3}) {
			t.Fatalf("not a permutation: %v", r)
		}
		first[r[0]]++
	}
	for i := 0; i < 4; i++ { // no label is always, or never, first
		if first[i] < 50 {
			t.Errorf("label %d first %d times of 400", i, first[i])
		}
	}
	if !reflect.DeepEqual(a, Schedule(42, 4, 400)) {
		t.Error("the same seed gave another order")
	}
	if reflect.DeepEqual(a, Schedule(43, 4, 400)) {
		t.Error("another seed gave the same order")
	}
}

func TestParsePair(t *testing.T) {
	p, err := ParsePair("a,b")
	if err != nil || p != (Pair{"a", "b"}) {
		t.Fatalf("%v %v", p, err)
	}
	for _, bad := range []string{"", "a", "a,", ",b", "a,a"} {
		if _, err := ParsePair(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestFindPairs(t *testing.T) {
	labels := []string{"old", "new", "twin", "other"}
	h := map[string]string{"old": "1", "new": "2", "twin": "1", "other": "3"}
	got, err := FindPairs(labels, h, nil)
	if err != nil || !reflect.DeepEqual(got, []Pair{{"old", "twin"}}) {
		t.Fatalf("same sha: %v %v", got, err)
	}
	got, err = FindPairs(labels, h, []Pair{{"other", "new"}, {"twin", "old"}})
	if err != nil || !reflect.DeepEqual(got, []Pair{{"new", "other"}, {"old", "twin"}}) {
		t.Fatalf("declared + same sha, deduplicated and ordered: %v %v", got, err)
	}
	h["twin"] = "9"
	if _, err = FindPairs(labels, h, nil); !errors.Is(err, ErrNoAA) {
		t.Fatalf("no pair: %v", err)
	}
	got, err = FindPairs(labels, h, []Pair{{"old", "new"}})
	if err != nil || len(got) != 1 {
		t.Fatalf("declared: %v %v", got, err)
	}
	for _, bad := range []Pair{{"old", "nope"}, {"nope", "old"}} {
		if _, err = FindPairs(labels, h, []Pair{bad}); err == nil || errors.Is(err, ErrNoAA) {
			t.Errorf("%v: %v", bad, err)
		}
	}
	// A missing hash is never a match: two unhashed labels are not twins.
	if _, err = FindPairs([]string{"a", "b"}, map[string]string{}, nil); !errors.Is(err, ErrNoAA) {
		t.Fatalf("empty hashes: %v", err)
	}
}

func TestFloorAndVerdict(t *testing.T) {
	m := map[string][]time.Duration{
		"a": {ms(10), ms(10), ms(10)}, "b": {ms(12), ms(12), ms(12)},
		"c": {ms(10), ms(10), ms(10)}, "d": {ms(9), ms(9), ms(9)},
	}
	// Constant samples: the null is zero, so the floor is the observed gap.
	if f := Floor(m, []Pair{{"a", "b"}, {"c", "d"}}, 1); f != ms(2) {
		t.Fatalf("floor %v", f)
	}
	if f := Floor(m, []Pair{{"b", "a"}}, 1); f != ms(2) {
		t.Fatalf("floor is not an absolute value: %v", f)
	}
	if f := Floor(m, nil, 1); f != 0 {
		t.Fatalf("floor %v", f)
	}
	if f := Floor(m, []Pair{{"a", "nope"}}, 1); f != 0 {
		t.Fatalf("a pair without samples gave floor %v", f)
	}
	// Identical twins with spread: the floor is the null's 95th percentile,
	// above zero, and the same seed replays it.
	sp := map[string][]time.Duration{
		"a": {ms(8), ms(9), ms(10), ms(11), ms(12), ms(10), ms(9), ms(13)},
		"b": {ms(8), ms(9), ms(10), ms(11), ms(12), ms(10), ms(9), ms(13)},
	}
	f1 := Floor(sp, []Pair{{"a", "b"}}, 7)
	if f1 <= 0 {
		t.Fatalf("identical twins with spread gave floor %v", f1)
	}
	if f2 := Floor(sp, []Pair{{"a", "b"}}, 7); f2 != f1 {
		t.Fatalf("same seed, floors %v and %v", f1, f2)
	}
	if !strings.Contains(FloorMethod, "bootstrap") {
		t.Fatalf("method %q", FloorMethod)
	}
	for _, c := range []struct {
		delta, floor time.Duration
		want         string
	}{
		{ms(3), ms(2), "slower"}, {-ms(3), ms(2), "faster"},
		{ms(2), ms(2), "not measurable"}, {-ms(2), ms(2), "not measurable"},
		{ms(1), ms(2), "not measurable"}, {0, 0, "not measurable"}, {1, 0, "slower"}, {-1, 0, "faster"},
	} {
		if got := Verdict(c.delta, c.floor); got != c.want {
			t.Errorf("Verdict(%v,%v)=%s want %s", c.delta, c.floor, got, c.want)
		}
	}
}

func TestParsePerf(t *testing.T) {
	ok := "# started on x\n\n1000,,cycles:u,5000,100.00,,\n2000,,cycles:k,5000,100.00,,\n7,,page-faults,5000,100.00,,\n" +
		"900,,instructions:u,5000,100.00,1.10,insn per cycle\n5,,unrelated,1,1,,\nshort,line\n"
	got, err := ParsePerf(strings.NewReader(ok))
	want := map[string]float64{"cycles:u": 1000, "cycles:k": 2000, "page-faults": 7, "instructions:u": 900}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%v %v", got, err)
	}
	hybrid := strings.Replace(ok, ",,cycles:u,", ",,cpu_core/cycles:u/,", 1)
	if got, err = ParsePerf(strings.NewReader(hybrid)); err != nil || got["cycles:u"] != 1000 {
		t.Fatalf("hybrid: %v %v", got, err)
	}
	// A captured hybrid `perf stat -x,` output: the core PMU counts, the atom
	// PMU of the same event says <not counted>; the counted line must survive,
	// whichever line comes last.
	core := "# started on Mon Dec 12 2026\n\n" +
		"1000,,cpu_core/cycles:u/,5000,100.00,,\n<not counted>,,cpu_atom/cycles:u/,0,0.00,,\n" +
		"2000,,cpu_core/cycles:k/,5000,100.00,,\n<not counted>,,cpu_atom/cycles:k/,0,0.00,,\n" +
		"7,,page-faults,5000,100.00,,\n" +
		"900,,cpu_core/instructions:u/,5000,100.00,1.10,insn per cycle\n<not counted>,,cpu_atom/instructions:u/,0,0.00,,\n"
	if got, err = ParsePerf(strings.NewReader(core)); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("hybrid, core counted: %v %v", got, err)
	}
	// The run migrated: both PMUs counted, the counters are summed.
	both := core + "300,,cpu_atom/cycles:u/,100,50.00,,\n"
	if got, err = ParsePerf(strings.NewReader(both)); err != nil || got["cycles:u"] != 1300 || got["cycles:k"] != 2000 {
		t.Fatalf("hybrid, both counted: %v %v", got, err)
	}
	// Neither PMU counted an event: unavailable, never a zero.
	none := strings.Replace(core, "1000,,cpu_core/cycles:u/", "<not counted>,,cpu_core/cycles:u/", 1)
	if got, err = ParsePerf(strings.NewReader(none)); !errors.Is(err, ErrPMU) || got != nil || !strings.Contains(err.Error(), `cycles:u is "<not counted>"`) {
		t.Fatalf("hybrid, nothing counted: %v %v", got, err)
	}
	for name, bad := range map[string]string{
		"not supported": strings.Replace(ok, "1000,,cycles:u", "<not supported>,,cycles:u", 1),
		"not counted":   strings.Replace(ok, "7,,page-faults", "<not counted>,,page-faults", 1),
		"missing":       strings.Replace(ok, "900,,instructions:u,5000,100.00,1.10,insn per cycle\n", "", 1),
		"empty":         "",
	} {
		got, err := ParsePerf(strings.NewReader(bad))
		if !errors.Is(err, ErrPMU) || got != nil {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
}

func TestMedianOf(t *testing.T) {
	v := []float64{9, 1, 5}
	if MedianOf(v) != 5 || MedianOf([]float64{1, 2, 3, 10}) != 2.5 || MedianOf([]float64{4}) != 4 {
		t.Fatal("median")
	}
	if v[0] != 9 {
		t.Fatal("input sorted in place")
	}
}

func TestAffinityMask(t *testing.T) {
	if m := affinityMask(0); !reflect.DeepEqual(m, []uint64{1}) {
		t.Fatalf("%v", m)
	}
	if m := affinityMask(5); !reflect.DeepEqual(m, []uint64{32}) {
		t.Fatalf("%v", m)
	}
	if m := affinityMask(64); !reflect.DeepEqual(m, []uint64{0, 1}) {
		t.Fatalf("%v", m)
	}
	if m := affinityMask(131); !reflect.DeepEqual(m, []uint64{0, 0, 8}) {
		t.Fatalf("%v", m)
	}
}

func TestChooseCPU(t *testing.T) {
	cpu, owned, others := chooseCPU([]int{9, 3, 11}, []int{3, 11})
	if cpu != 3 || !owned || !reflect.DeepEqual(others, []int{11}) {
		t.Fatalf("%d %v %v", cpu, owned, others)
	}
	cpu, owned, others = chooseCPU([]int{3}, []int{3, 11})
	if cpu != 3 || owned || !reflect.DeepEqual(others, []int{11}) {
		t.Fatalf("sibling not ours: %d %v %v", cpu, owned, others)
	}
	cpu, owned, others = chooseCPU([]int{5}, nil)
	if cpu != 5 || !owned || len(others) != 0 {
		t.Fatalf("%d %v %v", cpu, owned, others)
	}
}

func TestHostFiles(t *testing.T) {
	dir := t.TempDir()
	st := filepath.Join(dir, "status")
	os.WriteFile(st, []byte("Name:\tx\nCpus_allowed_list:\t2-3,6\n"), 0o644)
	got, err := allowedCPUs(st)
	if err != nil || !reflect.DeepEqual(got, []int{2, 3, 6}) {
		t.Fatalf("%v %v", got, err)
	}
	os.WriteFile(st, []byte("Name:\tx\n"), 0o644)
	if _, err = allowedCPUs(st); err == nil {
		t.Fatal("no Cpus_allowed_list accepted")
	}
	if _, err = allowedCPUs(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing file accepted")
	}
	os.MkdirAll(filepath.Join(dir, "cpu2", "topology"), 0o755)
	os.WriteFile(filepath.Join(dir, "cpu2", "topology", "thread_siblings_list"), []byte("2,10\n"), 0o644)
	if s, err := siblings(dir, 2); err != nil || !reflect.DeepEqual(s, []int{2, 10}) {
		t.Fatalf("%v %v", s, err)
	}
	if _, err := siblings(dir, 3); err == nil {
		t.Fatal("missing topology accepted")
	}
}

func TestChildEnv(t *testing.T) {
	got := childEnv([]string{"A=1", "GOMAXPROCS=64", "B=2"})
	if !reflect.DeepEqual(got, []string{"A=1", "B=2", "GOMAXPROCS=1"}) {
		t.Fatalf("%v", got)
	}
	if got := childEnv(nil); !reflect.DeepEqual(got, []string{"GOMAXPROCS=1"}) {
		t.Fatalf("%v", got)
	}
}

func TestFileValue(t *testing.T) {
	f := filepath.Join(t.TempDir(), "cpuinfo")
	os.WriteFile(f, []byte("processor\t: 0\nmodel name\t: Fancy CPU @ 3GHz\n"), 0o644)
	if v := fileValue(f, "model name"); v != "Fancy CPU @ 3GHz" {
		t.Fatal(v)
	}
	if v := fileValue(f, "nothing"); v != "unknown" {
		t.Fatal(v)
	}
	os.WriteFile(f, []byte("\n  6.8.0  \nmore\n"), 0o644)
	if v := fileValue(f, ""); v != "6.8.0" {
		t.Fatal(v)
	}
	if v := fileValue(f+"x", ""); v != "unknown" {
		t.Fatal(v)
	}
}

func TestRender(t *testing.T) {
	r := &Report{
		Host: "h1", CPUModel: "cpu-m", Kernel: "6.8", Go: "go1.27", Built: "a go1.27", Pin: "cpu 2",
		Seed: 7, Warmup: 3, Rounds: 50, Baseline: "a", Gate: 8, Load0: 0.5, Load1: 1.25,
		Labels: []string{"a", "a2", "slow", "fast", "same"},
		Pairs:  []Pair{{"a", "a2"}},
		Stats: []Stat{
			{"a", 100 * time.Microsecond, 90 * time.Microsecond, 120 * time.Microsecond},
			{"a2", 104 * time.Microsecond, 91 * time.Microsecond, 121 * time.Microsecond},
			{"slow", 150 * time.Microsecond, 1, 2},
			{"fast", 50 * time.Microsecond, 1, 2},
			{"same", 102 * time.Microsecond, 1, 2},
		},
		Samples: map[string][]time.Duration{
			"a":  slices.Repeat([]time.Duration{100 * time.Microsecond}, 50),
			"a2": slices.Repeat([]time.Duration{104 * time.Microsecond}, 50),
		},
		Nonzero: map[string]int{"slow": 2},
		PMUErr:  errors.New("PMU unavailable: perf is not installed"),
	}
	out := r.Render()
	for _, want := range []string{
		"host: h1", "cpu: cpu-m", "kernel: 6.8", "go1.27 (driver)", "built with: a go1.27", "pin: cpu 2",
		"load: 0.50 at start, 1.25 at end (gate 8.00)", "seed 7", "A/A pairs: a/a2",
		"| label | median µs | p10 | p90 | Δ vs a | verdict |",
		"| a | 100.0 | 90.0 | 120.0 | - | baseline |",
		"| a2 | 104.0 | 91.0 | 121.0 | +4.0 (+4.0%) | not measurable |",
		"| slow | 150.0 | 0.0 | 0.0 | +50.0 (+50.0%) | no verdict: 2 runs exited non-zero |",
		"| fast | 50.0 | 0.0 | 0.0 | -50.0 (-50.0%) | faster |",
		"| same | 102.0 | 0.0 | 0.0 | +2.0 (+2.0%) | not measurable |",
		"A/A floor: " + FloorMethod, "A/A floor: 4.0 µs", "a/a2 4.0",
		"Non-zero exits (no verdict for these labels): slow x2",
		"PMU unavailable (perf is not installed)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// The same table without the failure: slow gets its verdict.
	r.Nonzero = nil
	if out := r.Render(); !strings.Contains(out, "| slow | 150.0 | 0.0 | 0.0 | +50.0 (+50.0%) | slower |") {
		t.Errorf("slower missing:\n%s", out)
	}
	// A failed baseline, or a failed twin, voids every verdict.
	r.Nonzero = map[string]int{"a": 1}
	if out := r.Render(); !strings.Contains(out, "| fast | 50.0 | 0.0 | 0.0 | -50.0 (-50.0%) | no verdict: the baseline failed |") {
		t.Errorf("baseline failure:\n%s", out)
	}
	r.Nonzero = map[string]int{"a2": 1}
	if out := r.Render(); !strings.Contains(out, "| fast | 50.0 | 0.0 | 0.0 | -50.0 (-50.0%) | no verdict: an A/A twin failed (a2) |") {
		t.Errorf("twin failure:\n%s", out)
	}
	r.Nonzero = map[string]int{"slow": 2}
	if strings.Contains(out, "cycles:u") {
		t.Error("a PMU table was printed without a PMU")
	}

	r.PMUErr = nil
	r.PMU = map[string]map[string]float64{"a": {"cycles:u": 1000, "cycles:k": 2000, "page-faults": 7, "instructions:u": 900}}
	out = r.Render()
	if !strings.Contains(out, "| label | cycles:u | cycles:k | page-faults | instructions:u |") ||
		!strings.Contains(out, "| a | 1000 | 2000 | 7 | 900 |") || strings.Contains(out, "PMU unavailable") {
		t.Errorf("PMU table:\n%s", out)
	}

	r.Load1 = 9
	out = r.Render()
	if !strings.Contains(out, "INVALID RUN") || strings.Contains(out, "| label |") || !strings.Contains(out, "host: h1") {
		t.Errorf("invalid run:\n%s", out)
	}
}
