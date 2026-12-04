package client

import "strings"

// clean makes text the agent sent safe to print on the user's terminal: ESC,
// the other C0 controls and the C1 controls (which include the 8-bit CSI) are
// dropped, so a hostile agent cannot move the cursor, retitle the window or
// overwrite what is already printed. Newline and tab stay, so text can still
// span several lines; this is not a defence against a forged line.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, s)
}

func isControl(r rune) bool {
	if r == '\n' || r == '\t' {
		return false
	}
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}
