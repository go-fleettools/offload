//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package client

import "errors"

func mkfifo(string) error { return errors.New("no mkfifo on this platform") }
