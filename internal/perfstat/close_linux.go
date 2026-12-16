package perfstat

import "syscall"

// closeFrom3 closes every descriptor above 2 with close_range(2): 436 on every
// Linux architecture. Where the call is missing, 3..4095 are closed one by one.
func closeFrom3() {
	if _, _, e := syscall.Syscall(436, 3, ^uintptr(0), 0); e == 0 {
		return
	}
	for fd := 3; fd < 4096; fd++ {
		_ = syscall.Close(fd)
	}
}
