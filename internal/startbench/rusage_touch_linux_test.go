//go:build linux

package startbench

import "syscall"

// touchPages touches n fresh 4 KiB pages. The region is mmapped and marked
// MADV_NOHUGEPAGE first, so THP=always cannot fold 512 of them into one fault.
func touchPages(n int) {
	b, err := syscall.Mmap(-1, 0, n*4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(err)
	}
	if err := syscall.Madvise(b, 15); err != nil { // MADV_NOHUGEPAGE
		panic(err)
	}
	for i := 0; i < len(b); i += 4096 {
		b[i] = 1
	}
}
