package delegate

import "context"

// WithModelEffectGuard binds a provider's first potentially billable operation
// to the enclosing node. The same guard follows subagents and relay calls.
// It belongs to the host context and never crosses the wire. release undoes one
// successful arm, nil where a reservation is never undone.
func WithModelEffectGuard(ctx context.Context, arm, release func(context.Context) error) context.Context {
	return context.WithValue(ctx, modelEffectKey{}, modelEffectGuard{arm, release})
}

type modelEffectKey struct{}

type modelEffectGuard struct{ arm, release func(context.Context) error }

// ArmModelEffect must succeed before a participating provider admits inference.
// Standalone clients outside the resumable engine have no checkpoint to fence.
func ArmModelEffect(ctx context.Context) error {
	if guard, _ := ctx.Value(modelEffectKey{}).(modelEffectGuard); guard.arm != nil {
		return guard.arm(ctx)
	}
	return nil
}

// ReleaseModelEffect undoes the arm of one inference the vendor refused: it
// generated nothing, so nothing could act on it. Call it once per successful arm
// at most, and never for an outcome that is unknown.
func ReleaseModelEffect(ctx context.Context) error {
	if guard, _ := ctx.Value(modelEffectKey{}).(modelEffectGuard); guard.release != nil {
		return guard.release(ctx)
	}
	return nil
}
