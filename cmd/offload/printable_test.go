package main

import "testing"

func TestPrintable(t *testing.T) {
	for _, c := range [][2]string{
		{"plain text é", "plain text é"},
		{"\x1b]0;owned\x07\x1b[2J", "?]0;owned??[2J"},
		{"a\nb\tc\x7f", "a?b?c?"},
		{"\u0085next", "?next"},
	} {
		if got := printable(c[0]); got != c[1] {
			t.Errorf("printable(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}
