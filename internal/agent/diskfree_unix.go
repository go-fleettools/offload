//go:build linux || darwin

package agent

import "syscall"

// statfsFree reads Bavail (the blocks an unprivileged user may still take; Bfree
// would count the root-reserved ones) times Bsize. The field types differ
// between linux and darwin, hence the conversions.
func statfsFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return availFromStat(uint64(st.Bavail), int64(st.Bsize))
}

// availFromStat refuses a negative block size (a corrupt answer) instead of
// letting it wrap to a huge unsigned one.
func availFromStat(bavail uint64, bsize int64) (uint64, error) {
	if bsize < 0 {
		return 0, syscall.EINVAL
	}
	return availBytes(bavail, uint64(bsize)), nil
}
