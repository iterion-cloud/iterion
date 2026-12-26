package dispatcher

import (
	"os"
	"strconv"
	"testing"
)

// Linux never assigns a PID or thread ID at or above its exclusive
// pid_max limit (at most 2^22). A smaller guess can name a live thread.
const deadMarkerPID = "4194304"

// TestIsStaleLocalMarker covers the marker-parsing rules: only host-
// matching, syntactically-valid "<host>-<pid>" markers whose PID is
// gone get swept. Anything we can't confidently interpret stays.
func TestIsStaleLocalMarker(t *testing.T) {
	livePid := os.Getpid() // guaranteed alive — we're it
	cases := []struct {
		name   string
		marker string
		host   string
		want   bool
	}{
		{"live host PID stays", "rog-" + strconv.Itoa(livePid), "rog", false},
		{"dead host PID swept", "rog-" + deadMarkerPID, "rog", true},
		{"other-host PID stays", "rog-" + deadMarkerPID, "other", false},
		{"missing PID stays", "rog-", "rog", false},
		{"non-numeric PID stays", "rog-abc", "rog", false},
		{"no dash stays", "rog", "rog", false},
		{"hostname with dashes stays", "rog-dev-" + deadMarkerPID, "rog-dev", true},
		{"pid=1 init stays", "rog-1", "rog", false},
	}
	for _, tc := range cases {
		got := isStaleLocalMarker(tc.marker, tc.host)
		if got != tc.want {
			t.Errorf("%s: isStaleLocalMarker(%q, %q) = %v, want %v", tc.name, tc.marker, tc.host, got, tc.want)
		}
	}
}
