//go:build !linux

package startbench

import "os"

// usageOf: the fields are read from Linux's struct rusage only; elsewhere the
// report says n/a rather than a zero it did not measure.
func usageOf(*os.ProcessState) (Usage, bool) { return Usage{}, false }
