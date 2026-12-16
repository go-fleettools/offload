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
	os.WriteFile(src, []byte("payload"), 0o644)
	want, _ := sha256File(src)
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
