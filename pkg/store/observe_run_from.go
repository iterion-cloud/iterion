package store

import (
	"context"
	"errors"
)

// ObserveRunFrom is the door for a reader that is handed its context: an
// event handler's, a launch's, a tool called from inside another run. It is
// ObserveRun under the context of a fresh read of id:
//   - what ctx carries for ANOTHER run is dropped, its tenant, identity and
//     deadline kept: a binding of another run goes with the format intent
//     beside it (WithoutRunDataBinding), and the door refuses a fresh read of
//     another run under such a context, where a bare read answered;
//   - what ctx carries for id itself is kept, and the door compares it with
//     the record it reads: a successor born under the run's ID since the
//     caller bound it is refused (ErrRunDataIdentityChanged), as a load
//     bound to that context refused it.
//
// The returned context is ObserveRun's: bound to the run that was read. A
// reader that builds its own unbound context (context.Background) calls
// ObserveRun.
func ObserveRunFrom(ctx context.Context, s RunStore, id string, opts ...ObserveRunOption) (context.Context, *Run, error) {
	return ObserveRun(freshReadContext(ctx, id), s, id, opts...)
}

// freshReadContext returns the context of a fresh read of id: ctx without
// what it carries for another run, and as it is when it carries none or
// carries id's own. pkg/runner/pickup_binding.go (runReadContext) holds the
// same rule for a queue delivery, which rebinds the run it picked up from its
// own key: a change here is made there too.
func freshReadContext(ctx context.Context, id string) context.Context {
	if b, ok := RunDataBindingFrom(ctx); ok && b.Header().RunID != id {
		return WithoutRunDataBinding(ctx)
	}
	if _, err := ValueFormatForWrite(ctx, id); errors.Is(err, ErrValueFormatChanged) {
		// A format intent for another run beside a binding that is id's own
		// or absent: only the intent goes. The binding stripped with it, the
		// door would load the record unbound and serve a successor born under
		// the run's ID, which that binding refuses.
		return context.WithValue(ctx, runValueFormatKey{}, nil)
	}
	return ctx
}
