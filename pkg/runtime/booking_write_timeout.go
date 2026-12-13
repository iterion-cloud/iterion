package runtime

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/iterion-cloud/iterion/internal/envtrust"
)

// defaultBookingWriteTimeout is the bound a spend booking's write gets when
// the operator sets none.
const defaultBookingWriteTimeout = 5 * time.Second

// bookingWriteTimeout bounds the cancellation-free write a spend booking
// persists through (detachedBookingCtx): a store that never answers cannot
// hold a node's accounting forever. A booking that times out fails its node
// as a store error does. A package var so tests can widen it; operators tune
// it via ITERION_BOOKING_WRITE_TIMEOUT (a Go duration, e.g. "30s") when their
// store answers slower than that under load.
var bookingWriteTimeout = resolveBookingWriteTimeout(envtrust.Inherited("ITERION_BOOKING_WRITE_TIMEOUT"), os.Stderr)

// resolveBookingWriteTimeout reads the operator's value: a positive Go
// duration, or the default with a warning on w, never a silent fallback.
func resolveBookingWriteTimeout(raw string, w io.Writer) time.Duration {
	if raw == "" {
		return defaultBookingWriteTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		fmt.Fprintf(w, "iterion: ITERION_BOOKING_WRITE_TIMEOUT=%q is not a positive Go duration — using the default %s\n", raw, defaultBookingWriteTimeout)
		return defaultBookingWriteTimeout
	}
	return d
}
