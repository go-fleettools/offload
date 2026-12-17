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
	if st.Bsize < 0 {
		return 0, syscall.EINVAL
	}
	return availBytes(uint64(st.Bavail), uint64(st.Bsize)), nil
}
