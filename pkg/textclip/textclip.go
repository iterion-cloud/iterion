// Package textclip cuts a string to a byte budget on a UTF-8 rune boundary,
// so a clipped excerpt stays valid UTF-8 wherever the budget falls.
package textclip

import "unicode/utf8"

// Clip returns s unchanged when it fits in maxBytes bytes. Otherwise it
// returns the longest prefix of s of at most maxBytes bytes that ends on a
// rune boundary, followed by marker. The marker is not counted in maxBytes:
// a caller bounding the whole result subtracts len(marker) itself.
//
// A budget below zero keeps no byte of s. Where s is not valid UTF-8 at the
// cut (no rune start within utf8.UTFMax-1 bytes before it), no rune of s
// straddles the cut and the prefix keeps maxBytes bytes.
func Clip(s string, maxBytes int, marker string) string {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if len(s) <= maxBytes {
		return s
	}
	return s[:runeCut(s, maxBytes)] + marker
}

// runeCut returns the largest index at most maxBytes, with maxBytes <
// len(s), at which s can be cut without splitting a rune. A rune that
// straddles maxBytes starts at most utf8.UTFMax-1 bytes before it, which
// bounds the walk back.
func runeCut(s string, maxBytes int) int {
	for cut := maxBytes; cut >= 0 && cut > maxBytes-utf8.UTFMax; cut-- {
		if utf8.RuneStart(s[cut]) {
			return cut
		}
	}
	return maxBytes
}
