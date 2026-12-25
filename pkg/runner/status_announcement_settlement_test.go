package runner

import (
	"errors"
	"fmt"
	"testing"

	runtime "github.com/iterion-cloud/iterion/pkg/runtime"
)

// The runtime tests prove a landed pause returns this class even when event
// append fails. The settlement boundary must keep that class on the ack path.
func TestLandedPauseAnnouncementFailureAcks(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		nak  bool
	}{
		{"human pause", fmt.Errorf("%w: event append unavailable", runtime.ErrRunPaused), false},
		{"operator pause", fmt.Errorf("%w: event append unavailable", runtime.ErrRunPausedOperator), false},
		{"unclassified append failure", errors.New("event append unavailable"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := classifyExecResult(tc.err, "landed-pause")
			if got := isNakAction(out.action); got != tc.nak {
				t.Fatalf("PAUSE_SETTLEMENT_CLASS: nak=%t, want %t (status=%s)", got, tc.nak, out.finalStatus)
			}
		})
	}
}
