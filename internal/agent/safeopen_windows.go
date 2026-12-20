//go:build windows

package agent

import (
	"errors"
	"os"
)

var errNotSafe = errors.New("not a plain file of the expected kind")

// CheckLocksDir accepts anything: the agent takes no lock on Windows (flockNB
// is unsupported), so it never reaches a lock directory.
func CheckLocksDir(string) error { return nil }

func openLockFile(path string) (*os.File, error) { return os.OpenFile(path, os.O_RDWR, 0) }

func createLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

// closeDir does nothing: a Windows mode has no group or other write bit.
func closeDir(string) error { return nil }

func openDir(path string) (*os.File, error) { return os.Open(path) }

// makeRemovable clears the read-only attribute of a directory.
func makeRemovable(_, path string) {
	if f, err := os.Open(path); err == nil {
		_ = f.Chmod(0o700)
		f.Close()
	}
}

func openRead(path string) (*os.File, error) { return os.Open(path) }

func openReadInfo(path string) (*os.File, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func notADir(error) bool { return false }
