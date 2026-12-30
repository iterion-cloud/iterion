package server

import (
	"strings"
	"testing"
)

// The sample is cut on a rune boundary (#4466): a multi-byte character at the
// cut used to leave half of itself for the caller's %q to escape — a shape
// read as a hostname, a scheme, an RFC 7239 element, shown as a stray \x..
func TestLogSampleCutsOnARuneBoundary(t *testing.T) {
	// "a" then 100 × "é": byte 64 is the second byte of the 32nd é.
	if got, want := logSample("a"+strings.Repeat("é", 100)), "a"+strings.Repeat("é", 31)+"..."; got != want {
		t.Fatalf("logSample = %q (%d bytes), want the 63 bytes before the straddling é, then the marker", got, len(got))
	}
	if got, want := logSample(strings.Repeat("y", 100)), strings.Repeat("y", 64)+"..."; got != want {
		t.Fatalf("logSample of 100 ASCII bytes = %q, want the 64 of the bound, then the marker", got)
	}
	if got := logSample("short"); got != "short" {
		t.Fatalf("logSample of a short value = %q", got)
	}
}
