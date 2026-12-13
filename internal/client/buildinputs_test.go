package client

import "testing"

// TestBuildResultRefusesEveryGoFiletype pins the names `go help filetype`
// lists (the go command compiles or links them from a package directory) and
// BSDmakefile, which bmake reads. With -o dir/ a hostile agent picks the name,
// so none may be a build result.
func TestBuildResultRefusesEveryGoFiletype(t *testing.T) {
	names := []string{
		"zz.c", "zz.h", "zz.cc", "zz.cpp", "zz.cxx", "zz.hh", "zz.hpp", "zz.hxx",
		"zz.m", "zz.s", "zz.S", "zz.sx", "zz.swig", "zz.swigcxx", "zz.syso",
		"BSDmakefile",
	}
	if len(names) != 16 {
		t.Fatalf("the table holds %d names, want 16", len(names))
	}
	for _, n := range names {
		if buildResultName(n) {
			t.Errorf("buildResultName(%q) = true, want false", n)
		}
		if !buildInputName(n) {
			t.Errorf("buildInputName(%q) = false, want true", n)
		}
	}
}
