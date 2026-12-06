//go:build windows

package agent

import (
	"errors"
	"os"
)

var errNotSafe = errors.New("not a plain file of the expected kind")

func openLockFile(path string) (*os.File, error) { return os.OpenFile(path, os.O_RDWR, 0) }

func createLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

func openDir(path string) (*os.File, error) { return os.Open(path) }

func openRead(path string) (*os.File, error) { return os.Open(path) }

func notADir(error) bool { return false }
