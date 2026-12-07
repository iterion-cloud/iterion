package store

import (
	"context"
	"errors"
)

// ObserveRunFrom is the door for a reader that is handed its context: an
// event handler's, a launch's, a tool called from inside another run. It is
// ObserveRun under the context of a fresh read of id:
//   - a run data binding or a value format intent ctx carries for ANOTHER
//     run is dropped (WithoutRunDataBinding), its tenant, identity and
//     deadline kept: the door refuses a fresh read of another run under
//     such a context, where a bare read answered;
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
// the binding and the format intent it carries for another run, and as it
// is when it carries none or carries id's own.
func freshReadContext(ctx context.Context, id string) context.Context {
	if carriesAnotherRun(ctx, id) {
		return WithoutRunDataBinding(ctx)
	}
	return ctx
}

// carriesAnotherRun reports whether ctx carries a run data binding or a
// value format intent for a run other than id.
func carriesAnotherRun(ctx context.Context, id string) bool {
	if b, ok := RunDataBindingFrom(ctx); ok && b.Header().RunID != id {
		return true
	}
	_, err := ValueFormatForWrite(ctx, id)
	return errors.Is(err, ErrValueFormatChanged)
}
