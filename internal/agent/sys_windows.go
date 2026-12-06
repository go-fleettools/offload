//go:build windows

package agent

import (
	"errors"
	"os"
	"syscall"
)

// The agent serves Linux hosts; these stubs only let the package, which the
// client links for its in-process mode, compile on Windows.
var errLockHeld = errors.New("lock held")

var errUnsupported = errors.New("offload agent: not supported on windows")

func groupAttr() *syscall.SysProcAttr { return nil }

func terminateGroup(int) error { return errUnsupported }

func killGroup(int) error { return errUnsupported }

func killedBy(*os.ProcessState) (int, string, bool) { return 0, "", false }

func openLockFile(path string) (*os.File, error) { return os.OpenFile(path, os.O_RDWR, 0) }

func flockNB(*os.File) error { return errUnsupported }

func openDir(path string) (*os.File, error) { return os.Open(path) }

func notADir(error) bool { return false }

type fileID struct{ dev, ino uint64 }

func fileUsage(fi os.FileInfo) (int64, fileID, bool) { return fi.Size(), fileID{}, false }
