//go:build !linux

package startbench

import "errors"

func setAffinity(int) error { return errors.New("pinning needs linux") }
