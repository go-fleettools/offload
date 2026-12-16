package startbench

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
)

// copyCreated, when set (tests), is called with each copy's path as soon as it
// exists, in creation order.
var copyCreated func(path string)

// syncFile flushes a finished copy to disk; a variable so a test can observe
// that copyFile calls it and propagates its error.
var syncFile = func(f *os.File) error { return f.Sync() }

// copyFile writes a byte-identical copy of src at dst (mode 0755) and refuses
// it unless its sha256 is want: a copy that differs is not a control.
func copyFile(src, dst, want string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if err == nil {
		// on disk before the timed rounds, so writeback cannot land in them
		err = syncFile(out)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("copy of %s has sha256 %s, want %s", src, got, want)
	}
	return nil
}

// copySpecs makes copies fresh, byte-identical copies of every variant's
// program under distinct names in a new directory and returns one Spec per copy
// (label "variant#k"), plus the function that removes the directory. One copy
// returns the specs untouched: the variant is its own label.
func (c *Config) copySpecs(run, copies int, hashes map[string]string) ([]Spec, func(), error) {
	if copies <= 1 {
		return c.Specs, func() {}, nil
	}
	base := c.CopyDir
	if base == "" {
		base = filepath.Dir(c.Specs[0].Argv[0])
	}
	dir, err := os.MkdirTemp(base, fmt.Sprintf("copies-r%d-", run))
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	// Created in an order drawn from the seed over every (variant, copy)
	// pair: a fixed order (copy 1 of every variant, baseline first) measured
	// a creation-rank bias (median start time falls with rank, tens of µs),
	// which then favoured whichever variant was always created later. The
	// result stays variant-major.
	out := make([]Spec, len(c.Specs)*copies)
	c.creationOrder = nil
	for _, p := range CreationOrder(c.Seed, len(c.Specs), copies) {
		i, k := p[0], p[1]
		s := c.Specs[i]
		dst := filepath.Join(dir, fmt.Sprintf("v%dc%d-%s", i, k, filepath.Base(s.Argv[0])))
		if err := copyFile(s.Argv[0], dst, hashes[s.Label]); err != nil {
			cleanup()
			return nil, nil, err
		}
		if copyCreated != nil {
			copyCreated(dst)
		}
		lbl := CopyLabel(s.Label, k)
		c.creationOrder = append(c.creationOrder, lbl)
		out[i*copies+k-1] = Spec{Label: lbl, Argv: append([]string{dst}, s.Argv[1:]...)}
	}
	return out, cleanup, nil
}

// MaxCopies and MaxCopyFiles bound --copies and variants x copies: every copy
// is a full copy of a program on the host's disk (and an extra label to run).
const (
	MaxCopies    = 64
	MaxCopyFiles = 256
)

// CheckCopies refuses a number of copies, or a number of files (variants x
// copies), above the documented bounds.
func CheckCopies(variants, copies int) error {
	if copies > MaxCopies {
		return fmt.Errorf("--copies %d is above the limit %d", copies, MaxCopies)
	}
	if variants > 0 && copies > MaxCopyFiles/variants {
		return fmt.Errorf("%d variants x %d copies is above the limit of %d copy files", variants, copies, MaxCopyFiles)
	}
	return nil
}

// CreationOrder is the order in which the copies are created: a permutation of
// every (variant index, copy number from 1) pair, drawn from seed.
func CreationOrder(seed uint64, variants, copies int) [][2]int {
	ps := make([][2]int, 0, variants*copies)
	for i := 0; i < variants; i++ {
		for k := 1; k <= copies; k++ {
			ps = append(ps, [2]int{i, k})
		}
	}
	rng := rand.New(rand.NewPCG(seed, seed^0xa0761d6478bd642f))
	rng.Shuffle(len(ps), func(a, b int) { ps[a], ps[b] = ps[b], ps[a] })
	return ps
}
