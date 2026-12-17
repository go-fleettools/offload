//go:build !linux

package perfstat

import "os"

// closeFrom3 closes 3..4095 one by one (the wrapper only ships on Linux; this
// keeps the package building and testable elsewhere).
func closeFrom3() {
	for fd := 3; fd < 4096; fd++ {
		if f := os.NewFile(uintptr(fd), ""); f != nil {
			_ = f.Close()
		}
	}
}
