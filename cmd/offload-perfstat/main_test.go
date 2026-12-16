package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func capture(t *testing.T, euid int, exe func() (string, error)) (*bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errb bytes.Buffer
	oe, og, oo, oer := executable, geteuid, stdout, stderr
	executable, geteuid, stdout, stderr = exe, func() int { return euid }, &out, &errb
	t.Cleanup(func() { executable, geteuid, stdout, stderr = oe, og, oo, oer })
	t.Setenv("SUDO_UID", "")
	t.Setenv("SUDO_GID", "")
	return &out, &errb
}

func ok() (string, error) { return "/x/offload-perfstat", nil }

func TestExecutableErrorIsRefused(t *testing.T) {
	out, errb := capture(t, 0, func() (string, error) { return "", errors.New("no exe") })
	if got := run([]string{"--", "./x"}); got != 2 {
		t.Fatalf("exit %d", got)
	}
	if !strings.Contains(errb.String(), "no exe") || out.Len() != 0 {
		t.Fatalf("stderr %q stdout %q", errb, out)
	}
}

// --drop must reach stage 2 (Drop), not stage 1 (Run): the two refuse a
// "--drop -- prog" call with different words when SUDO_UID is missing.
func TestDropIsDispatchedToStageTwo(t *testing.T) {
	out, errb := capture(t, 0, ok)
	if got := run([]string{"--drop", "--", "./x"}); got != 2 {
		t.Fatalf("exit %d", got)
	}
	if !strings.Contains(errb.String(), "SUDO_UID") || strings.Contains(errb.String(), "internal") {
		t.Fatalf("stderr %q", errb)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout %q", out)
	}
}

func TestNoDropIsStageOne(t *testing.T) {
	_, errb := capture(t, 0, ok)
	if got := run([]string{"--drop"}); got != 2 {
		t.Fatalf("exit %d", got)
	}
	if strings.Contains(errb.String(), "SUDO_UID") {
		t.Fatalf("stderr %q", errb)
	}
	errb.Reset()
	run([]string{"--", "./x"})
	if !strings.Contains(errb.String(), "SUDO_UID") {
		t.Fatalf("stage one did not read the ids: %q", errb)
	}
}

func TestNotRootIsRefused(t *testing.T) {
	out, errb := capture(t, 1000, ok)
	if got := run([]string{"--", "./x"}); got != 2 || !strings.Contains(errb.String(), "root") || out.Len() != 0 {
		t.Fatalf("exit %d stderr %q stdout %q", got, errb, out)
	}
}
