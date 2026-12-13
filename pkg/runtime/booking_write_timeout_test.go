package runtime

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// The operator's bound on a booking's write: a positive Go duration is
// taken, unset keeps the default, and anything else keeps the default with a
// warning that names the variable and the value, never in silence.
func TestBookingWriteTimeoutReadsTheOperatorsValue(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want time.Duration
		warn bool
	}{
		{raw: "", want: defaultBookingWriteTimeout},
		{raw: "30s", want: 30 * time.Second},
		{raw: "1m30s", want: 90 * time.Second},
		{raw: "thirty", want: defaultBookingWriteTimeout, warn: true},
		{raw: "30", want: defaultBookingWriteTimeout, warn: true},
		{raw: "0s", want: defaultBookingWriteTimeout, warn: true},
		{raw: "-5s", want: defaultBookingWriteTimeout, warn: true},
	} {
		var w bytes.Buffer
		if got := resolveBookingWriteTimeout(c.raw, &w); got != c.want {
			t.Errorf("%q: bound %v, want %v", c.raw, got, c.want)
		}
		warned := strings.Contains(w.String(), "ITERION_BOOKING_WRITE_TIMEOUT") && strings.Contains(w.String(), c.raw)
		if warned != c.warn || (!c.warn && w.Len() != 0) {
			t.Errorf("%q: warning %q, want one: %v", c.raw, w.String(), c.warn)
		}
	}
}

// A booking's context carries the bound, whatever it is set to.
func TestABookingsContextCarriesTheBound(t *testing.T) {
	prev := bookingWriteTimeout
	bookingWriteTimeout = 42 * time.Second
	t.Cleanup(func() { bookingWriteTimeout = prev })
	before := time.Now()
	ctx, cancel := detachedBookingCtx(t.Context())
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("a booking's context has no deadline")
	}
	if got := deadline.Sub(before); got < 42*time.Second || got > 43*time.Second {
		t.Fatalf("a booking's context ends %v after it was built, want the 42 s bound", got)
	}
}
