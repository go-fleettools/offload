package startbench

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The read errors must reach the caller as themselves, not as a later,
// different failure.
func TestReadErrorsAreReported(t *testing.T) {
	d := t.TempDir()
	missing := filepath.Join(d, "nope")
	if _, err := readLoad(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("readLoad: %v", err)
	}
	if _, err := allowedCPUs(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("allowedCPUs: %v", err)
	}
	if _, err := siblings(d, 3); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("siblings: %v", err)
	}
}

func TestScannerErrorsAreReported(t *testing.T) {
	long := strings.Repeat("x", 1<<20)
	status := filepath.Join(t.TempDir(), "status")
	if err := os.WriteFile(status, []byte(long+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := allowedCPUs(status); !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("allowedCPUs: %v", err)
	}
	if _, err := ParsePerf(strings.NewReader(long + "\n")); !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("ParsePerf: %v", err)
	}
}
