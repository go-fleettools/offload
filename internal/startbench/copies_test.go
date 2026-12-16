package startbench

import (
	"bytes"
	"errors"
	"fmt"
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
		{"unknown word, alone", []string{"bogus"}, "not measurable"},
		{"unknown word, repeated", []string{"bogus", "bogus"}, "not measurable"},
		{"failure wins", []string{"faster", "no verdict: 3 runs exited non-zero", "faster"}, "no verdict: 3 runs exited non-zero"},
		{"failure first", []string{"no verdict: the baseline failed", "slower"}, "no verdict: the baseline failed"},
	} {
		if got := Combine(c.in); got != c.want {
			t.Errorf("%s: Combine(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

// An empty list is a value, never a panic: the test recovers, so a Combine
// that indexes an empty slice fails by an assertion, not by a crash.
func TestCombineEmptyDoesNotPanic(t *testing.T) {
	for _, in := range [][]string{nil, {}} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("Combine(%#v) panicked: %v", in, r)
				}
			}()
			if got := Combine(in); got != "not measurable" {
				t.Errorf("Combine(%#v) = %q", in, got)
			}
		}()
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
		// These two are decided by the FLOOR, not by the agreement rule: the
		// variant's own copies are A/A twins, so a copy 100 µs off its twins
		// sets a 100 µs floor that no delta clears. The agreement rule alone
		// (all copies clear the floor yet disagree in sign) cannot arise:
		// two deltas that differ by more than 2*floor would need twin gaps
		// above the floor, and the floor is never below an observed twin gap.
		// Combine's own table (TestCombine) pins the agreement rule.
		{"one copy equal to baseline, floor decides", map[string]int{"o#1": 1000, "o#2": 1000, "o#3": 1000, "n#1": 900, "n#2": 900, "n#3": 1000}, "not measurable"},
		{"one copy the other way, floor decides", map[string]int{"o#1": 1000, "o#2": 1000, "o#3": 1000, "n#1": 900, "n#2": 900, "n#3": 1100}, "not measurable"},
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
		"A/A pairs: old#1/old#2, new#1/new#2", "| new | ",
		// the verdict words themselves depend on the runner's noise (a loaded
		// CI host widens the floor past a 30 ms gap); their logic is pinned by
		// the pure tables, so only the structure is asserted here
		"## combined verdict (2 runs)", "- run 1 (seed 5): new ", "- run 2 (seed ",
		"combined vs old over 2 runs: new "} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// noise-independent: whatever the words are, the summary lines repeat the
	// per-variant table of the same report, and the combined line is Combine of
	// them
	sections := strings.Split(out, "# startbench run ")[1:]
	if len(sections) != 2 {
		t.Fatalf("%d run sections:\n%s", len(sections), out)
	}
	var perRun [][]string
	for i, sec := range sections {
		var word string
		for _, ln := range strings.Split(sec, "\n") {
			if strings.HasPrefix(ln, "| new | ") {
				cells := strings.Split(strings.Trim(ln, "| "), " | ")
				word = cells[len(cells)-1]
			}
		}
		if word == "" {
			t.Fatalf("run %d has no verdict row for new:\n%s", i+1, sec)
		}
		perRun = append(perRun, []string{word})
		var line string
		for _, ln := range strings.Split(out, "\n") {
			if strings.HasPrefix(ln, fmt.Sprintf("- run %d (seed ", i+1)) {
				line = ln
			}
		}
		if !strings.HasSuffix(line, "): new "+word) {
			t.Errorf("run %d line %q does not carry the table's verdict %q", i+1, line, word)
		}
	}
	if want := CombinedLine("old", []string{"new"}, perRun); !strings.Contains(out, "\n"+want+"\n") {
		t.Errorf("combined line is not %q:\n%s", want, out)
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

// loadOnWrite raises the fake host's load the first time the report is
// written: after run 1's end-of-run load was read (and passed), before run 2's
// start gate reads it.
type loadOnWrite struct {
	w       *bytes.Buffer
	path    string
	content string // default: a load far above the gate
	done    bool
}

func (l *loadOnWrite) Write(p []byte) (int, error) {
	if !l.done {
		l.done = true
		c := l.content
		if c == "" {
			c = "99.00 0 0 1/1 1\n"
		}
		os.WriteFile(l.path, []byte(c), 0o644)
	}
	return l.w.Write(p)
}

func TestRunLaterRunLoadUnreadable(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Runs = 2
	r.cfg.Out = &loadOnWrite{w: &r.out, path: r.path("loadavg"), content: "garbage\n"}
	if code := runSafe(t, r.cfg); code != ExitOverloaded {
		t.Fatalf("exit %d, want %d: %s", code, ExitOverloaded, r.err.String())
	}
	if !strings.Contains(r.err.String(), "cannot be read:") || strings.Contains(r.err.String(), "at the end") {
		t.Errorf("want the start gate's refusal: %q", r.err.String())
	}
	if strings.Contains(r.out.String(), "run 2/2") {
		t.Error("run 2 was measured with an unreadable load")
	}
}

func TestCopyFileFailures(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("payload"), 0o755); err != nil {
		t.Fatal(err)
	}
	const emptySHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	missing := filepath.Join(dir, "dst-missing")
	if err := copyFile(filepath.Join(dir, "nope"), missing, emptySHA); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing source: %v, want not-exist", err)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("a copy was created from a missing source")
	}

	taken := filepath.Join(dir, "taken")
	if err := os.WriteFile(taken, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, taken, emptySHA); !errors.Is(err, os.ErrExist) {
		t.Errorf("existing destination: %v, want exist", err)
	}
	if b, _ := os.ReadFile(taken); string(b) != "mine" {
		t.Errorf("an existing file was overwritten: %q", b)
	}

	if runtime.GOOS != "windows" {
		// a directory opens but cannot be read: the copy fails mid-way, and the
		// hash of nothing matches the one asked for, so only the read error can
		// refuse it
		d := filepath.Join(dir, "adir")
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
		err := copyFile(d, filepath.Join(dir, "dst-dir"), emptySHA)
		if err == nil || strings.Contains(err.Error(), "sha256") {
			t.Errorf("unreadable source: %v, want the read error", err)
		}
	}

	// wrong hash: refused
	if err := copyFile(src, filepath.Join(dir, "dst-sha"), emptySHA); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Errorf("sha mismatch: %v", err)
	}
}

func TestCopySpecsFailureCleansUp(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "echo a\n")
	cfg := r.cfg
	cfg.Specs = []Spec{{Label: "a", Argv: []string{a}}, {Label: "b", Argv: []string{a}}}
	// the second copy's hash is wrong: the first was already made
	h, _ := sha256File(a)
	_, _, err := cfg.copySpecs(1, 2, map[string]string{"a": h, "b": "bad"})
	if err == nil {
		t.Fatal("a copy with another hash was accepted")
	}
	ents, _ := os.ReadDir(filepath.Dir(a))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "copies-") {
			t.Errorf("%s was left behind", e.Name())
		}
	}
}

func TestPairsForUnknownDeclared(t *testing.T) {
	keys := map[string]string{"x": "k", "y": "k"}
	for _, p := range []Pair{{"x", "zzz"}, {"zzz", "y"}} {
		_, err := PairsFor([]string{"x", "y"}, keys, []Pair{p}, 3)
		// the user's label, not a copy's ("zzz#1"): PairsFor checks it first
		want := "--aa " + p.A + "," + p.B + ": unknown label"
		if err == nil || err.Error() != want {
			t.Errorf("%v: %v, want %q", p, err, want)
		}
	}
}

func TestCopySpecsNoDirectory(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "echo a\n")
	cfg := r.cfg
	cfg.Specs = []Spec{{Label: "a", Argv: []string{a}}}
	cfg.CopyDir = filepath.Join(r.dir, "no", "such", "dir")
	h, _ := sha256File(a)
	// a copySpecs that ignored the failure would write its copies relative to
	// the working directory, which is the package's: never let it
	t.Chdir(t.TempDir())
	specs, cleanup, err := cfg.copySpecs(1, 2, map[string]string{"a": h})
	if err == nil || specs != nil || cleanup != nil {
		t.Fatalf("a missing copy directory: %v %v", err, specs)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("want the directory's own error: %v", err)
	}
}

func TestRunLaterRunOverloaded(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Runs = 2
	r.cfg.Out = &loadOnWrite{w: &r.out, path: r.path("loadavg")}
	code := runSafe(t, r.cfg)
	if code != ExitOverloaded {
		t.Fatalf("exit %d, want %d (the start gate, not the end gate's %d): %s", code, ExitOverloaded, ExitLoadEnd, r.err.String())
	}
	if !strings.Contains(r.err.String(), "before run 2") {
		t.Errorf("the refusal must name the run: %q", r.err.String())
	}
	if strings.Contains(r.out.String(), "run 2/2") {
		t.Error("run 2 was measured under a load above the gate")
	}
	ents, _ := os.ReadDir(r.dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), "copies-") {
			t.Errorf("%s was left behind", e.Name())
		}
	}
}

func TestCopySpecsCreationOrder(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "echo a\n")
	b := r.script("b", "echo b\n")
	r.specs("x", a, "y", b)
	ha, _ := sha256File(a)
	hb, _ := sha256File(b)
	var order []string
	copyCreated = func(p string) { order = append(order, filepath.Base(p)) }
	defer func() { copyCreated = nil }()
	got, cleanup, err := r.cfg.copySpecs(1, 3, map[string]string{"x": ha, "y": hb})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	var want []string
	for _, p := range CreationOrder(r.cfg.Seed, 2, 3) {
		want = append(want, fmt.Sprintf("v%dc%d-%s", p[0], p[1], []string{"a", "b"}[p[0]]))
	}
	if !slices.Equal(order, want) {
		t.Errorf("created %v, want the seeded order %v", order, want)
	}
	var lbls []string
	for _, p := range CreationOrder(r.cfg.Seed, 2, 3) {
		lbls = append(lbls, CopyLabel([]string{"x", "y"}[p[0]], p[1]))
	}
	if !slices.Equal(r.cfg.creationOrder, lbls) {
		t.Errorf("recorded order %v, want %v", r.cfg.creationOrder, lbls)
	}
	var labels []string
	for _, s := range got {
		labels = append(labels, s.Label)
	}
	if !slices.Equal(labels, ExpandLabels([]string{"x", "y"}, 3)) {
		t.Errorf("the specs must stay variant-major: %v", labels)
	}
}

func TestCopyMark(t *testing.T) {
	for in, want := range map[string]string{
		"faster": "this copy only: faster", "slower": "this copy only: slower",
		"not measurable":                  "this copy only: below floor",
		"no verdict: the baseline failed": "no verdict: the baseline failed",
	} {
		if got := copyMark(in); got != want {
			t.Errorf("copyMark(%q) = %q, want %q", in, got, want)
		}
	}
	r := synthetic(2, map[string]int{"o#1": 1000, "o#2": 1000, "n#1": 900, "n#2": 900})
	r.NoPMU = true
	out := r.Render()
	if !strings.Contains(out, "this copy only: faster") || !strings.Contains(out, "| n | -100.0, -100.0 | faster |") {
		t.Errorf("%s", out)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "| n#") && strings.HasSuffix(l, "| faster |") {
			t.Errorf("a copy row must not carry the bare variant word: %s", l)
		}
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
