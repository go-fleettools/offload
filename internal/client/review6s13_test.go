package client

import "testing"

// TestReview6s13Fortran: go/build files .f .F .for .f90 as FFiles
// (go/build/build.go:1095); cmd/go refuses them in a pure-Go package
// (load/pkg.go:2129) and compiles them with gfortran in a cgo package
// (work/exec.go:2973). They are files the go command reads from a package
// directory, so -o dir/ must not plant them.
func TestReview6s13Fortran(t *testing.T) {
	for _, n := range []string{"zz.f", "zz.F", "zz.for", "zz.f90"} {
		if buildResultName(n) {
			t.Errorf("buildResultName(%q) = true, want false", n)
		}
	}
}
