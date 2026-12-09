package tree

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/go-fleettools/offload/internal/wire"
)

// Each limit is tested on both sides of its boundary with an error value, so a
// mutant that moves the comparison by one is refused by an assertion, never by
// a crash.

func goodEntry(path string, size int64) wire.Entry {
	return wire.Entry{Path: path, Mode: 0o644, Size: size, Hash: strings.Repeat("ab", 32)}
}

func TestCleanRelPathLengthBoundary(t *testing.T) {
	// 4096 bytes exactly: 16 components of 255 bytes and a separator each, minus the last.
	comp := strings.Repeat("a", MaxName)
	p := strings.Repeat(comp+"/", 15) + strings.Repeat("a", 200) + "/" + strings.Repeat("a", MaxPath-15*(MaxName+1)-201)
	if len(p) != MaxPath {
		t.Fatalf("fixture is %d bytes", len(p))
	}
	if _, err := CleanRel(p); err != nil {
		t.Errorf("%d bytes refused: %v", MaxPath, err)
	}
	if _, err := CleanRel(p + "a"); !errors.Is(err, ErrPath) {
		t.Errorf("%d bytes: %v", MaxPath+1, err)
	}
}

func TestValidateManifestEntryCountBoundary(t *testing.T) {
	m := make([]wire.Entry, MaxEntries)
	for i := range m {
		m[i] = goodEntry(fmt.Sprintf("f%d", i), 0)
	}
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("%d entries refused: %v", MaxEntries, err)
	}
	m = append(m, goodEntry("extra", 0))
	if err := ValidateManifest(m); !errors.Is(err, ErrLimit) {
		t.Errorf("%d entries: %v", len(m), err)
	}
}

func TestValidateManifestFileSizeBoundary(t *testing.T) {
	if err := ValidateManifest([]wire.Entry{goodEntry("a", int64(MaxFile))}); err != nil {
		t.Errorf("MaxFile refused: %v", err)
	}
	if err := ValidateManifest([]wire.Entry{goodEntry("a", 0)}); err != nil {
		t.Errorf("empty file refused: %v", err)
	}
	for _, size := range []int64{int64(MaxFile) + 1, -1} {
		if err := ValidateManifest([]wire.Entry{goodEntry("a", size)}); !errors.Is(err, ErrLimit) {
			t.Errorf("size %d: %v", size, err)
		}
	}
}

func TestValidateManifestTotalBoundary(t *testing.T) {
	var m []wire.Entry
	left := int64(MaxTotal)
	for i := 0; left > 0; i++ {
		n := min(left, int64(MaxFile))
		m = append(m, goodEntry(fmt.Sprintf("f%d", i), n))
		left -= n
	}
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("a total of exactly MaxTotal refused: %v", err)
	}
	m = append(m, goodEntry("one-more", 1))
	if err := ValidateManifest(m); !errors.Is(err, ErrLimit) {
		t.Errorf("MaxTotal+1: %v", err)
	}
}

func tarOf(t *testing.T, sizes ...int) *bytes.Reader {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for i, n := range sizes {
		h := &tar.Header{Name: fmt.Sprintf("r%d", i), Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(n)}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(make([]byte, n)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b.Bytes())
}

func TestExtractTarByteBoundary(t *testing.T) {
	// A single file of exactly maxBytes, then maxBytes+1.
	if _, err := ExtractTar(tarOf(t, 10), t.TempDir(), 5, 10, nil); err != nil {
		t.Errorf("size == maxBytes refused: %v", err)
	}
	if _, err := ExtractTar(tarOf(t, 11), t.TempDir(), 5, 10, nil); !errors.Is(err, ErrLimit) {
		t.Errorf("maxBytes+1: %v", err)
	}
	// The running total counts: 5+5 fits, 5+6 does not.
	if _, err := ExtractTar(tarOf(t, 5, 5), t.TempDir(), 5, 10, nil); err != nil {
		t.Errorf("total == maxBytes refused: %v", err)
	}
	if _, err := ExtractTar(tarOf(t, 5, 6), t.TempDir(), 5, 10, nil); !errors.Is(err, ErrLimit) {
		t.Errorf("total over maxBytes: %v", err)
	}
	// An empty file fits a zero budget.
	if _, err := ExtractTar(tarOf(t, 0), t.TempDir(), 5, 0, nil); err != nil {
		t.Errorf("empty file with maxBytes 0 refused: %v", err)
	}
}

// Directory entries write nothing and are no file, yet a stream of them is
// refused at entryBound, on both sides of the boundary.
func TestExtractTarEntryBoundary(t *testing.T) {
	dirs := func(n int) *bytes.Reader {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		for i := 0; i < n; i++ {
			if err := w.WriteHeader(&tar.Header{Name: fmt.Sprintf("d%d/", i), Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return bytes.NewReader(b.Bytes())
	}
	max := entryBound(2)
	if _, err := ExtractTar(dirs(max), t.TempDir(), 2, 100, nil); err != nil {
		t.Errorf("%d entries refused: %v", max, err)
	}
	if _, err := ExtractTar(dirs(max+1), t.TempDir(), 2, 100, nil); !errors.Is(err, ErrLimit) {
		t.Errorf("%d entries: %v", max+1, err)
	}
}

func TestExtractTarFileCountBoundary(t *testing.T) {
	if got, err := ExtractTar(tarOf(t, 1, 1), t.TempDir(), 2, 100, nil); err != nil || len(got) != 2 {
		t.Errorf("maxFiles files: %v %v", got, err)
	}
	if _, err := ExtractTar(tarOf(t, 1, 1, 1), t.TempDir(), 2, 100, nil); !errors.Is(err, ErrLimit) {
		t.Errorf("maxFiles+1: %v", err)
	}
	if _, err := ExtractTar(tarOf(t, 1), t.TempDir(), 0, 100, nil); !errors.Is(err, ErrLimit) {
		t.Errorf("maxFiles 0: %v", err)
	}
}

func TestSafeCreateRefusesWhenTheTruncateFails(t *testing.T) {
	boom := errors.New("truncate failed")
	truncate = func(*os.File) error { return boom }
	t.Cleanup(func() { truncate = func(f *os.File) error { return f.Truncate(0) } })
	f, err := SafeCreate(t.TempDir(), "a", 0o644)
	if !errors.Is(err, boom) || f != nil {
		t.Errorf("SafeCreate = %v, %v; want the truncate error and no file", f, err)
	}
}

func TestExtractTarRefusesACorruptHeaderWithAnError(t *testing.T) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if err := w.WriteHeader(&tar.Header{Name: "ok", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil { // the entry is complete; no end-of-archive blocks
		t.Fatal(err)
	}
	b.Write(bytes.Repeat([]byte{'x'}, 512)) // a block that is no header
	var got []string
	var err error
	func() {
		// Without the guard the code reads a nil header; the recover turns that
		// crash into an assertion about the value.
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("a corrupt header crashed the extractor: %v", r)
				err = tar.ErrHeader
			}
		}()
		got, err = ExtractTar(&b, t.TempDir(), 5, 100, nil)
	}()
	if t.Failed() {
		return
	}
	if !errors.Is(err, tar.ErrHeader) {
		t.Fatalf("a corrupt header gave %v, want tar.ErrHeader", err)
	}
	if len(got) != 1 || got[0] != "ok" {
		t.Errorf("the entry before the corruption: %v", got)
	}
}
