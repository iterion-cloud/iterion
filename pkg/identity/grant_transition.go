package identity

import (
	"context"
	"sync/atomic"

	"github.com/iterion-cloud/iterion/pkg/internal/credentialtx"
)

// GrantTransition surrounds the actual writer, including direct writes
// from outside the auth service. Both images belong to one transaction.
type GrantTransition func(ctx context.Context, user, org, team string, write func(context.Context) error) error

type grantTransitions struct {
	fn atomic.Pointer[GrantTransition]
}

func (g *grantTransitions) SetGrantTransition(fn GrantTransition) { g.fn.Store(&fn) }

func (g *grantTransitions) around(ctx context.Context, start func(context.Context, func(context.Context) error) error, user, org, team string, write func(context.Context) error) error {
	run := func(tx context.Context) error {
		if hook := g.fn.Load(); hook != nil && *hook != nil {
			return (*hook)(tx, user, org, team, write)
		}
		return write(tx)
	}
	if credentialtx.InTransaction(ctx) {
		return run(ctx)
	}
	return start(ctx, run)
}
