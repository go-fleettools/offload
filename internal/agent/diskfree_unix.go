//go:build linux || darwin

package agent

import "syscall"

// statfsFree reads Bavail (the blocks an unprivileged user may still take; Bfree
// would count the root-reserved ones) times the block unit. The field types
// differ between linux and darwin, hence the conversions.
func statfsFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return availFromStat(uint64(st.Bavail), fragSize(&st), int64(st.Bsize))
}

// availFromStat multiplies the available block count by the block unit. On
// linux f_bavail counts f_frsize units (statfs(2)), which can differ from
// f_bsize: frsize is used when it is positive, bsize otherwise (darwin has no
// frsize and passes 0). A negative size is a corrupt answer: it is refused
// instead of wrapping to a huge unsigned one.
func availFromStat(bavail uint64, frsize, bsize int64) (uint64, error) {
	unit := bsize
	if frsize > 0 {
		unit = frsize
	}
	if unit < 0 {
		return 0, syscall.EINVAL
	}
	return availBytes(bavail, uint64(unit)), nil
}
