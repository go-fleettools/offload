//go:build windows

package client

import "errors"

func mkfifo(string) error { return errors.New("no fifo on windows") }
