//go:build !linux && !darwin

package agent

import "errors"

// statfsFree is not implemented here: the agent serves Linux hosts, and an
// unreadable filesystem never refuses a run.
func statfsFree(string) (uint64, error) {
	return 0, errors.New("free space is not readable on this platform")
}
