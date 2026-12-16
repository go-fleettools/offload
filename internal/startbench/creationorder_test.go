package startbench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCreationOrderIsAPermutation(t *testing.T) {
	for _, c := range []struct{ v, k int }{{2, 3}, {3, 4}, {5, 2}} {
		got := CreationOrder(7, c.v, c.k)
		if len(got) != c.v*c.k {
			t.Fatalf("%d pairs, want %d", len(got), c.v*c.k)
		}
		seen := map[[2]int]bool{}
		for _, p := range got {
			if p[0] < 0 || p[0] >= c.v || p[1] < 1 || p[1] > c.k || seen[p] {
				t.Fatalf("not a permutation of (variant, copy) pairs: %v", got)
			}
			seen[p] = true
		}
	}
}

func TestCreationOrderSeed(t *testing.T) {
	if !slices.Equal(CreationOrder(42, 3, 4), CreationOrder(42, 3, 4)) {
		t.Error("the same seed must give the same order")
	}
	distinct := map[string]bool{}
	baselineFirst := 0
	const seeds = 200
	for s := uint64(0); s < seeds; s++ {
		o := CreationOrder(s, 3, 3)
		distinct[fmt.Sprint(o)] = true
		if o[0][0] == 0 {
			baselineFirst++
		}
		// not the fixed copy-major order the host used to create
		fixed := true
		for n, p := range o {
			if p != [2]int{n % 3, n/3 + 1} {
				fixed = false
			}
		}
		if fixed {
			t.Errorf("seed %d gave the old fixed order", s)
		}
	}
	if len(distinct) < seeds/2 {
		t.Errorf("only %d distinct orders over %d seeds", len(distinct), seeds)
	}
	// 3 variants: the baseline is first for about a third of the seeds, never always
	if baselineFirst == 0 || baselineFirst > seeds*2/3 {
		t.Errorf("the baseline was created first for %d of %d seeds", baselineFirst, seeds)
	}
}

func TestCreationOrderInReport(t *testing.T) {
	r := synthetic(2, map[string]int{"o#1": 5, "o#2": 5, "n#1": 5, "n#2": 5})
	r.CreationOrder = []string{"n#2", "o#1", "n#1", "o#2"}
	if out := r.Render(); !strings.Contains(out, "copy creation order (rank=label, shuffled from the seed): 1=n#2, 2=o#1, 3=n#1, 4=o#2\n") {
		t.Errorf("creation ranks missing from the report:\n%s", out)
	}
	r.CreationOrder = nil
	if out := r.Render(); strings.Contains(out, "creation order") {
		t.Error("no copies, no creation order line")
	}
}

func TestCopyFileSyncs(t *testing.T) {
	d := t.TempDir()
	src := filepath.Join(d, "src")
	if err := os.WriteFile(src, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	want, err := sha256File(src)
	if err != nil {
		t.Fatal(err)
	}
	var synced []string
	old := syncFile
	defer func() { syncFile = old }()
	syncFile = func(f *os.File) error { synced = append(synced, f.Name()); return nil }
	dst := filepath.Join(d, "dst")
	if err := copyFile(src, dst, want); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(synced, []string{dst}) {
		t.Errorf("the copy was not flushed to disk before use: synced %v", synced)
	}
	boom := errors.New("disk full")
	syncFile = func(*os.File) error { return boom }
	if err := copyFile(src, filepath.Join(d, "dst2"), want); !errors.Is(err, boom) {
		t.Errorf("a failed flush must refuse the copy: %v", err)
	}
}

// expectedOrderLine is the report line of a run seeded with seed.
func expectedOrderLine(seed uint64, variants []string, copies int) string {
	var cs []string
	for i, p := range CreationOrder(seed, len(variants), copies) {
		cs = append(cs, fmt.Sprintf("%d=%s", i+1, CopyLabel(variants[p[0]], p[1])))
	}
	return "- copy creation order (rank=label, shuffled from the seed): " + strings.Join(cs, ", ")
}

func TestRunReportsEachRunsCreationOrder(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Rounds, r.cfg.Copies, r.cfg.Runs = 3, 2, 2
	seed1 := r.cfg.Seed
	seed2 := seed1 + 0x9e3779b97f4a7c15
	vs := []string{"x", "y"}
	w1, w2 := expectedOrderLine(seed1, vs, 2), expectedOrderLine(seed2, vs, 2)
	if w1 == w2 {
		t.Fatal("test precondition: the two runs' seeds must give different orders; change the seed")
	}
	if code := runSafe(t, r.cfg); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	sections := strings.Split(r.out.String(), "# startbench run ")[1:]
	if len(sections) != 2 {
		t.Fatalf("%d run sections", len(sections))
	}
	for i, want := range []string{w1, w2} {
		if !strings.Contains(sections[i], want+"\n") {
			t.Errorf("run %d: want line %q in:\n%s", i+1, want, sections[i])
		}
	}
}

func TestCheckCopies(t *testing.T) {
	for _, c := range []struct {
		v, k int
		ok   bool
	}{{2, 1, true}, {2, 64, true}, {4, 64, true}, {2, 65, false}, {5, 64, false}, {2, 1 << 62, false}, {1000, 1, false}} {
		err := CheckCopies(c.v, c.k)
		if (err == nil) != c.ok {
			t.Errorf("CheckCopies(%d, %d) = %v, want ok=%v", c.v, c.k, err, c.ok)
		}
	}
}

func TestRunRefusesTooManyCopies(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("x", a, "y", a)
	r.cfg.Copies = MaxCopies + 1
	if code := runSafe(t, r.cfg); code != ExitUsage || !strings.Contains(r.err.String(), "limit") {
		t.Fatalf("exit %d, %q", code, r.err.String())
	}
}

// TestRunRefusesTooManyCopyFiles reaches the variants x copies bound through
// Run: every variant's copies stay under MaxCopies, only the product is over
// MaxCopyFiles, so a Run that checked the per-variant bound alone would start.
func TestRunRefusesTooManyCopyFiles(t *testing.T) {
	r := newRig(t)
	a := r.script("a", "exit 0\n")
	r.specs("v1", a, "v2", a, "v3", a, "v4", a, "v5", a)
	r.cfg.Copies = MaxCopyFiles/5 + 1
	if r.cfg.Copies > MaxCopies {
		t.Fatalf("test needs copies %d <= MaxCopies %d", r.cfg.Copies, MaxCopies)
	}
	if code := runSafe(t, r.cfg); code != ExitUsage || !strings.Contains(r.err.String(), "copy files") {
		t.Fatalf("exit %d, %q", code, r.err.String())
	}
}
