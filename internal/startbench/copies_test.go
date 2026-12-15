package startbench

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCombine(t *testing.T) {
	for _, c := range []struct {
		name string
		in   []string
		want string
	}{
		{"all faster", []string{"faster", "faster", "faster"}, "faster"},
		{"all slower", []string{"slower", "slower"}, "slower"},
		{"one alone faster", []string{"faster"}, "faster"},
		{"one alone slower", []string{"slower"}, "slower"},
		{"sign disagrees", []string{"faster", "slower", "faster"}, "not measurable"},
		{"last copy below floor", []string{"faster", "faster", "not measurable"}, "not measurable"},
		{"first copy below floor", []string{"not measurable", "slower", "slower"}, "not measurable"},
		{"all below floor", []string{"not measurable", "not measurable"}, "not measurable"},
		{"empty", nil, "not measurable"},
		{"failure wins", []string{"faster", "no verdict: 3 runs exited non-zero", "faster"}, "no verdict: 3 runs exited non-zero"},
		{"failure first", []string{"no verdict: the baseline failed", "slower"}, "no verdict: the baseline failed"},
	} {
		if got := Combine(c.in); got != c.want {
			t.Errorf("%s: Combine(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestSigned(t *testing.T) {
	for _, c := range []struct {
		v    float64
		prec int
		want string
	}{
		{-0.04, 1, "+0.0"}, {-0.4, 0, "+0"}, {0.4, 0, "+0"}, {0, 1, "+0.0"},
		{-0.06, 1, "-0.1"}, {-0.5, 0, "-1"}, {12.34, 1, "+12.3"}, {-3.7, 1, "-3.7"}, {0.05, 1, "+0.1"},
	} {
		if got := Signed(c.v, c.prec); got != c.want {
			t.Errorf("Signed(%v,%d) = %q, want %q", c.v, c.prec, got, c.want)
		}
	}
}

func TestCopyLabel(t *testing.T) {
	if got := CopyLabel("new", 2); got != "new#2" {
		t.Fatal(got)
	}
	for _, c := range []struct {
		in   string
		v    string
		k    int
		want bool
	}{
		{"new#2", "new", 2, true}, {"a.b-c#10", "a.b-c", 10, true},
		{"new", "", 0, false}, {"#1", "", 0, false}, {"new#0", "", 0, false}, {"new#", "", 0, false},
		{"new#x", "", 0, false}, {"new#01", "", 0, false}, {"new#-1", "", 0, false},
	} {
		v, k, ok := SplitCopy(c.in)
		if v != c.v || k != c.k || ok != c.want {
			t.Errorf("SplitCopy(%q) = %q,%d,%v", c.in, v, k, ok)
		}
	}
	if _, err := ParseSpec("a#1=./x"); err == nil {
		t.Error("a user label cannot hold a '#': it would collide with a copy's")
	}
}

func TestPairKey(t *testing.T) {
	if PairKey("h", []string{"--help"}) == PairKey("h", []string{"--version"}) {
		t.Error("other arguments, same key")
	}
	if PairKey("h", []string{"a", "b"}) == PairKey("h", []string{"a b"}) {
		t.Error("argument boundaries are lost")
	}
	if PairKey("h", nil) != PairKey("h", []string{}) {
		t.Error("no arguments differ")
	}
	if PairKey("h", []string{"x"}) != PairKey("h", []string{"x"}) {
		t.Error("equal inputs, different keys")
	}
	if PairKey("g", []string{"x"}) == PairKey("h", []string{"x"}) {
		t.Error("other program, same key")
	}
	if PairKey("", []string{"x"}) != "" {
		t.Error("an unreadable hash must never pair")
	}
}

func TestExpandLabels(t *testing.T) {
	v := []string{"a", "b"}
	if got := ExpandLabels(v, 1); !slices.Equal(got, v) {
		t.Error(got)
	}
	if got := ExpandLabels(v, 0); !slices.Equal(got, v) {
		t.Error(got)
	}
	want := []string{"a#1", "a#2", "a#3", "b#1", "b#2", "b#3"}
	if got := ExpandLabels(v, 3); !slices.Equal(got, want) {
		t.Error(got)
	}
	_ = ExpandLabels(v, 1)[0]
	e := ExpandLabels(v, 1)
	e[0] = "z"
	if v[0] != "a" {
		t.Error("the result aliases its input")
	}
}

func TestPairsFor(t *testing.T) {
	keys := map[string]string{"a": PairKey("h", []string{"--help"}), "b": PairKey("h", []string{"--version"}), "c": PairKey("g", nil)}
	// same sha256, different arguments: no pair
	if _, err := PairsFor([]string{"a", "b"}, keys, nil, 1); !errors.Is(err, ErrNoAA) {
		t.Errorf("--help/--version must not pair: %v", err)
	}
	// copies are controls of one another
	got, err := PairsFor([]string{"a", "c"}, keys, nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []Pair{{"a#1", "a#2"}, {"a#1", "a#3"}, {"a#2", "a#3"}, {"c#1", "c#2"}, {"c#1", "c#3"}, {"c#2", "c#3"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	// a single copy keeps the old rule
	if _, err := PairsFor([]string{"a", "c"}, keys, nil, 1); !errors.Is(err, ErrNoAA) {
		t.Error(err)
	}
	// a declared pair covers copy k with copy k
	got, err = PairsFor([]string{"a", "c"}, keys, []Pair{{"a", "c"}}, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []Pair{{"a#1", "c#1"}, {"a#2", "c#2"}} {
		if !slices.Contains(got, p) {
			t.Errorf("declared %v missing from %v", p, got)
		}
	}
	if slices.Contains(got, Pair{"a#1", "c#2"}) {
		t.Errorf("a declared pair crossed copies: %v", got)
	}
	if _, err := PairsFor([]string{"a", "c"}, keys, []Pair{{"a", "nope"}}, 2); err == nil || errors.Is(err, ErrNoAA) {
		t.Errorf("unknown declared label: %v", err)
	}
	if _, err := PairsFor([]string{"a", "c"}, keys, []Pair{{"a#1", "c#1"}}, 2); err == nil {
		t.Error("a declared pair names variants, not copies")
	}
	// twins by sha256 and arguments across variants pair copy against copy too
	k2 := map[string]string{"x": PairKey("h", nil), "y": PairKey("h", nil)}
	got, err = PairsFor([]string{"x", "y"}, k2, nil, 2)
	if err != nil || !slices.Contains(got, Pair{"x#1", "y#2"}) {
		t.Errorf("%v %v", got, err)
	}
}

func TestRunLineAndCombinedLine(t *testing.T) {
	if got, want := RunLine(2, 7, []string{"new", "old"}, []string{"faster", "not measurable"}),
		"run 2 (seed 7): new faster, old not measurable"; got != want {
		t.Errorf("%q", got)
	}
	got := CombinedLine("base", []string{"new", "old", "same", "mixed"}, [][]string{
		{"faster", "slower", "not measurable", "faster"},
		{"faster", "slower", "not measurable", "slower"},
		{"faster", "slower", "not measurable", "faster"},
	})
	want := "combined vs base over 3 runs: new faster (3/3 runs agree), old slower (3/3 runs agree), " +
		"same not measurable (every run), mixed not measurable (runs disagree)"
	if got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
	got = CombinedLine("b", []string{"v"}, [][]string{{"faster"}, {"not measurable"}})
	if got != "combined vs b over 2 runs: v not measurable (runs disagree)" {
		t.Error(got)
	}
	got = CombinedLine("b", []string{"v"}, [][]string{{"no verdict: the baseline failed"}, {"faster"}})
	if !strings.Contains(got, "v no verdict: the baseline failed") {
		t.Error(got)
	}
}

func TestCopyFile(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "src")
	os.WriteFile(src, []byte("payload"), 0o644)
	want, err := sha256File(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(d, "dst")
	if err := copyFile(src, dst, want); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "payload" {
		t.Errorf("copy holds %q", b)
	}
	if st, _ := os.Stat(dst); runtime.GOOS != "windows" && st.Mode().Perm() != 0o755 {
		t.Errorf("mode %v: a copy must be runnable", st.Mode())
	}
	if err := copyFile(src, dst, want); err == nil {
		t.Error("an existing destination must not be overwritten")
	}
	if err := copyFile(src, filepath.Join(d, "dst2"), "not-the-hash"); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Errorf("a copy that differs from the program must be refused: %v", err)
	}
	if err := copyFile(filepath.Join(d, "missing"), filepath.Join(d, "dst3"), want); err == nil {
		t.Error("missing source")
	}
	if err := copyFile(src, filepath.Join(d, "nodir", "x"), want); err == nil {
		t.Error("unwritable destination")
	}
}

func TestCopySpecs(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "echo a\n")
	r.specs("x", a, "y", a)
	r.cfg.Specs[1].Argv = append(r.cfg.Specs[1].Argv, "--flag")
	h, _ := sha256File(a)
	hashes := map[string]string{"x": h, "y": h}
	// one copy: the specs untouched, nothing made
	got, cleanup, err := r.cfg.copySpecs(1, 1, hashes)
	if err != nil || !slices.Equal(got[0].Argv, []string{a}) || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	cleanup()
	got, cleanup, err = r.cfg.copySpecs(1, 3, hashes)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 {
		t.Fatalf("%d specs", len(got))
	}
	seen := map[string]bool{}
	for _, s := range got {
		if seen[s.Argv[0]] {
			t.Errorf("two copies share the name %s", s.Argv[0])
		}
		seen[s.Argv[0]] = true
		if s.Argv[0] == a {
			t.Error("a copy is the original")
		}
		if sum, err := sha256File(s.Argv[0]); err != nil || sum != h {
			t.Errorf("%s: %v %v", s.Label, sum, err)
		}
	}
	if got[0].Label != "x#1" || got[5].Label != "y#3" || !slices.Equal(got[3].Argv[1:], []string{"--flag"}) {
		t.Errorf("%v", got)
	}
	dir := filepath.Dir(got[0].Argv[0])
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the copies were not removed")
	}
	// a hash that is not the program's refuses the copy and leaves nothing behind
	before, _ := os.ReadDir(r.dir)
	if _, _, err := r.cfg.copySpecs(1, 2, map[string]string{"x": "bad", "y": h}); err == nil {
		t.Error("a differing copy was accepted")
	}
	if after, _ := os.ReadDir(r.dir); len(after) != len(before) {
		t.Error("a refused copy left its directory")
	}
	r.cfg.CopyDir = filepath.Join(r.dir, "missing-dir")
	if _, _, err := r.cfg.copySpecs(1, 2, hashes); err == nil {
		t.Error("an unusable copy directory must fail")
	}
}

// synthetic builds a Report whose labels are constant-time samples.
func synthetic(copies int, ms map[string]int) *Report {
	r := &Report{Baseline: "o", Variants: []string{"o", "n"}, Copies: copies, Samples: map[string][]time.Duration{}, Nonzero: map[string]int{}}
	r.Labels = ExpandLabels(r.Variants, copies)
	for _, l := range r.Labels {
		d := make([]time.Duration, 9)
		for i := range d {
			d[i] = time.Duration(ms[l]) * time.Microsecond
		}
		r.Samples[l] = d
		r.Stats = append(r.Stats, Summarize(l, d))
	}
	r.Pairs, _ = PairsFor(r.Variants, map[string]string{"o": "ko", "n": "kn"}, nil, copies)
	return r
}

func TestVerdictsCombineCopies(t *testing.T) {
	for _, c := range []struct {
		name string
		us   map[string]int
		want string
	}{
		{"all faster, floor 0", map[string]int{"o#1": 1000, "o#2": 1000, "o#3": 1000, "n#1": 900, "n#2": 900, "n#3": 900}, "faster"},
		{"all slower", map[string]int{"o#1": 1000, "o#2": 1000, "o#3": 1000, "n#1": 1100, "n#2": 1100, "n#3": 1100}, "slower"},
		{"one copy equal to baseline", map[string]int{"o#1": 1000, "o#2": 1000, "o#3": 1000, "n#1": 900, "n#2": 900, "n#3": 1000}, "not measurable"},
		{"one copy the other way", map[string]int{"o#1": 1000, "o#2": 1000, "o#3": 1000, "n#1": 900, "n#2": 900, "n#3": 1100}, "not measurable"},
		// the baseline's own copies differ by 50 µs: that is the floor, and -40 is under it
		{"one copy under the per-file floor", map[string]int{"o#1": 1000, "o#2": 1050, "o#3": 1000, "n#1": 960, "n#2": 900, "n#3": 900}, "not measurable"},
		{"all clear the per-file floor", map[string]int{"o#1": 1000, "o#2": 1050, "o#3": 1000, "n#1": 900, "n#2": 950, "n#3": 900}, "faster"},
	} {
		r := synthetic(3, c.us)
		v := r.Verdicts()
		if len(v) != 1 || v[0].Variant != "n" || v[0].Verdict != c.want || len(v[0].Deltas) != 3 {
			t.Errorf("%s: %+v, want %s", c.name, v, c.want)
		}
	}
	// a failed copy of the baseline voids the verdict
	r := synthetic(2, map[string]int{"o#1": 1000, "o#2": 1000, "n#1": 900, "n#2": 900})
	r.Nonzero["o#2"] = 1
	if v := r.Verdicts()[0].Verdict; !strings.HasPrefix(v, "no verdict") {
		t.Errorf("failed baseline copy: %q", v)
	}
	// a single copy keeps the plain labels
	r = synthetic(1, map[string]int{"o": 1000, "n": 900})
	if v := r.Verdicts(); len(v) != 1 || v[0].Verdict != "faster" || len(v[0].Deltas) != 1 {
		t.Errorf("%+v", v)
	}
}

func TestRenderCopies(t *testing.T) {
	r := synthetic(2, map[string]int{"o#1": 1000, "o#2": 1000, "n#1": 900, "n#2": 900})
	r.NoPMU = true
	r.Runs, r.RunNo = 3, 2
	out := r.Render()
	for _, want := range []string{"# startbench run 2/3", "| n#1 |", "-100.0 (-10.0%)", "| variant | Δ µs per copy | verdict |", "| n | -100.0, -100.0 | faster |",
		"2 byte-identical copies"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "perf stat") || strings.Contains(out, "PMU") || strings.Contains(out, "instructions:u") {
		t.Errorf("an earlier run prints no counters:\n%s", out)
	}
	// no "-0.0": a sub-resolution gap prints as +0.0
	r = synthetic(1, map[string]int{"o": 1000, "n": 1000})
	r.Stats[1].Median -= 10 * time.Nanosecond
	r.NoPMU = true
	if out := r.Render(); strings.Contains(out, "-0.0") || !strings.Contains(out, "+0.0 (+0.0%)") {
		t.Errorf("%s", out)
	}
	if strings.Contains(r.Render(), "Verdict per variant") {
		t.Error("one copy prints no per-variant table")
	}
}

func TestRunCopiesAndRuns(t *testing.T) {
	r := newRig(t)
	fast := r.script("fast", "exit 0\n")
	slow := r.script("slow", "sleep 0.03\n")
	r.specs("old", fast, "new", slow)
	r.cfg.Rounds, r.cfg.Copies, r.cfg.Runs = 5, 2, 2
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{"# startbench run 1/2", "# startbench run 2/2", "| old#1 |", "| old#2 |", "| new#2 |",
		"A/A pairs: old#1/old#2, new#1/new#2", "| new | ", "slower |",
		"## combined verdict (2 runs)", "- run 1 (seed 5): new slower", "- run 2 (seed ",
		"combined vs old over 2 runs: new slower (2/2 runs agree)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// the counters are read once, after the last run
	if n := strings.Count(out, "PMU unavailable"); n != 1 {
		t.Errorf("%d PMU tables or notices, want 1", n)
	}
	// the two runs use two seeds, the first being --seed
	if !strings.Contains(out, "seed 5\n") || strings.Count(out, "seed 5\n") != 1 {
		t.Errorf("seeds:\n%s", out)
	}
	// every run's copies are gone
	ents, _ := os.ReadDir(r.dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "copies-") {
			t.Errorf("%s was left behind", e.Name())
		}
	}
}

func TestRunNoControlWithOneCopy(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.cfg.Specs = []Spec{{Label: "x", Argv: []string{a, "--help"}}, {Label: "y", Argv: []string{a, "--version"}}}
	r.cfg.Copies = 1
	if code := runSafe(t, r.cfg); code != ExitNoAA {
		t.Fatalf("exit %d: same sha256 with other arguments is not a control", code)
	}
	r.cfg.Copies = 2
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: copies are the control", code)
	}
}

func TestRunLaterRunOverloaded(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Runs = 2
	r.cfg.Perf = r.script("perf-none", "exit 1\n")
	// the load file turns bad once the first run has started
	r.cfg.Specs[0] = Spec{Label: "x", Argv: []string{r.script("bump", "echo 99.0 0 0 1/1 1 > "+r.path("loadavg")+"\n")}}
	r.cfg.Specs[1] = Spec{Label: "y", Argv: []string{r.cfg.Specs[0].Argv[0]}}
	code := runSafe(t, r.cfg)
	if code != ExitLoadEnd {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
}

func TestRunCopiesCopyDirFails(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Copies = 2
	r.cfg.CopyDir = r.path("absent")
	if code := runSafe(t, r.cfg); code != 1 {
		t.Fatalf("exit %d", code)
	}
}
