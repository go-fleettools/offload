//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package agent

import "errors"

func mkfifo(string) error { return errors.New("no mkfifo on this platform") }
