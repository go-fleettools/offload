package startbench

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// copyCreated, when set (tests), is called with each copy's path as soon as it
// exists, in creation order.
var copyCreated func(path string)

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
		err = out.Sync()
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
	// Created interleaved: copy 1 of every variant, then copy 2 of every
	// variant, so any bias tied to creation order (writeback, disk placement,
	// inode adjacency) is spread over the variants and lands in the floor
	// instead of being shared within one variant. The result stays
	// variant-major.
	out := make([]Spec, len(c.Specs)*copies)
	for k := 1; k <= copies; k++ {
		for i, s := range c.Specs {
			dst := filepath.Join(dir, fmt.Sprintf("v%dc%d-%s", i, k, filepath.Base(s.Argv[0])))
			if err := copyFile(s.Argv[0], dst, hashes[s.Label]); err != nil {
				cleanup()
				return nil, nil, err
			}
			if copyCreated != nil {
				copyCreated(dst)
			}
			out[i*copies+k-1] = Spec{Label: CopyLabel(s.Label, k), Argv: append([]string{dst}, s.Argv[1:]...)}
		}
	}
	return out, cleanup, nil
}
