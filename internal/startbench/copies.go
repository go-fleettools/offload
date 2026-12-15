package startbench

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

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
	var out []Spec
	for i, s := range c.Specs {
		for k := 1; k <= copies; k++ {
			dst := filepath.Join(dir, fmt.Sprintf("v%dc%d-%s", i, k, filepath.Base(s.Argv[0])))
			if err := copyFile(s.Argv[0], dst, hashes[s.Label]); err != nil {
				cleanup()
				return nil, nil, err
			}
			out = append(out, Spec{Label: CopyLabel(s.Label, k), Argv: append([]string{dst}, s.Argv[1:]...)})
		}
	}
	return out, cleanup, nil
}
