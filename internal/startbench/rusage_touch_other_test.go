//go:build !linux

package startbench

func touchPages(n int) {
	b := make([]byte, n*4096)
	for i := 0; i < len(b); i += 4096 {
		b[i] = 1
	}
	sink = b
}
