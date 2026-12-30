package exec

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The message is cut to its budget on a rune boundary (#4466): a multi-byte
// character at the cut used to leave half of itself in the run's error text
// — invalid UTF-8, wherever that text is shown or stored.
func TestFirstLineOf_CutsOnARuneBoundary(t *testing.T) {
	// "a" then 200 × "é" (two bytes each): byte 300 is the second byte of the
	// 150th é — the cut lands inside a character.
	body := []byte("a" + strings.Repeat("é", 200))
	got := firstLineOf(body)
	if !utf8.ValidString(got) {
		t.Fatalf("the message is not valid UTF-8: %q", got)
	}
	if want := "a" + strings.Repeat("é", 149) + "…"; got != want {
		t.Fatalf("the message = %q (%d bytes), want the 299 bytes before the straddling é, then the marker", got, len(got))
	}
	// The budget is 300 bytes, and the marker follows them.
	if got, want := firstLineOf([]byte(strings.Repeat("a", 400))), strings.Repeat("a", 300)+"…"; got != want {
		t.Fatalf("400 ASCII bytes give %d bytes, want the 300 of the budget, then the marker", len(got))
	}
	// Within its budget, the body's first line is the message, untouched.
	if got := firstLineOf([]byte("  rate limited\nretry later\n")); got != "rate limited" {
		t.Fatalf("a message within its budget = %q", got)
	}
	if got := firstLineOf(nil); got != "" {
		t.Fatalf("an empty body gives %q, want no message", got)
	}
}
