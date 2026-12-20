package delegate

import "context"

// WithModelEffectGuard binds a provider's first potentially billable operation
// to the enclosing node. The same guard follows subagents and relay calls.
// It belongs to the host context and never crosses the wire.
func WithModelEffectGuard(ctx context.Context, arm func(context.Context) error) context.Context {
	return context.WithValue(ctx, modelEffectKey{}, arm)
}

type modelEffectKey struct{}

// ArmModelEffect must succeed before a participating provider admits inference.
// Standalone clients outside the resumable engine have no checkpoint to fence.
func ArmModelEffect(ctx context.Context) error {
	if arm, _ := ctx.Value(modelEffectKey{}).(func(context.Context) error); arm != nil {
		return arm(ctx)
	}
	return nil
}
