package runtime

import (
	"context"
	"errors"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// evalComputeExpr runs a single compute-node AST under a recover()
// guard so a panic in the expression evaluator (e.g. an unguarded
// type assertion in a future evalNode extension) surfaces as a
// structured error and terminates the node cleanly, instead of
// crashing the daemon mid-run. The node's ctx reaches the evaluator,
// so a cancelled or timed-out run interrupts the evaluation itself.
func evalComputeExpr(ctx context.Context, ast *expr.AST, exprCtx *expr.Context) (val any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("compute expression panicked: %v", r)
		}
	}()
	return ast.EvalContext(ctx, exprCtx)
}

// exprContext builds an expression context against the run's trunk scope
// (rs.vars / rs.outputs / rs.artifacts). For a node running inside a fan-out
// branch — which must see branch-local outputs not yet merged into rs — use
// exprContextScoped with the branch's merged scope.
func (e *Engine) exprContext(rs *runState, input map[string]any) *expr.Context {
	return e.exprContextScoped(rs, rs.scope(), input)
}

// exprContextScoped builds an expression context against an explicit
// resolveScope for vars/outputs/artifacts. loop/run namespaces still
// resolve against rs: inside a branch, runStateIterationCounters and
// loopPreviousOutputView compose the enclosing trunk snapshots with any
// branch-local loop state (C244 keeps those names disjoint). The trunk
// case (sc == rs.scope()) is behaviorally identical to the old exprContext.
func (e *Engine) exprContextScoped(rs *runState, sc resolveScope, input map[string]any) *expr.Context {
	mapResolver := func(m map[string]any) func([]string) any {
		return func(path []string) any {
			if len(path) == 0 {
				return m
			}
			return drillPath(m, path)
		}
	}
	keyedMapResolver := func(byKey map[string]map[string]any) func([]string) any {
		return func(path []string) any {
			if len(path) == 0 {
				return byKey
			}
			return drillPath(byKey[path[0]], path[1:])
		}
	}
	loopResolver := func(path []string) any {
		if len(path) < 2 {
			return nil
		}
		return e.resolveLoopPath(path, rs)
	}
	// Resolved per lookup, not snapshotted with the context: a compute
	// node's expression must see the run's consumption as of its own
	// evaluation, not as of the node's dispatch.
	runResolver := func(path []string) any {
		return resolveRunPath(rs, path)
	}
	return &expr.Context{
		// The run's value contract chooses the numeric mode, never a value:
		// an Exact run compares and computes on exact numbers.
		NumericMode: rs.values.numericMode(),
		Vars:        mapResolver(sc.vars),
		Input:       mapResolver(input),
		Outputs: func(path []string) any {
			if len(path) == 0 {
				return sc.outputs
			}
			out, fields := matchOutputNode(e.workflow, sc.outputs, path)
			if out == nil {
				return nil
			}
			return drillPath(out, fields)
		},
		Artifacts: keyedMapResolver(sc.artifacts),
		Loop:      loopResolver,
		Run:       runResolver,
	}
}

// edgeWhenHolds evaluates an edge's `when` expression. A failure is the
// edge's to skip — the selection logs it — unless the simulation says the
// expression rested on a value it invented: then the stand-in decides the
// edge, as a shaped bool would, and the pass reads the edge on both sides
// across its two biases instead of never. A failure that is the exact
// contract's refusal (whenRefusal) is no skip: the selection fails on it.
// Nor is an evaluation that ctx's end overtook (evaluationStop), whatever it
// returned: it decided nothing about the edge, so no stand-in decides it
// either — the stop is returned for the selection to stop on (whenFailed).
func (e *Engine) edgeWhenHolds(ctx context.Context, edge *ir.Edge, fromNodeID string, exprCtx *expr.Context) (bool, error) {
	ok, err := edge.Expression.EvalBoolContext(ctx, exprCtx)
	if stop := evaluationStop(ctx, err); stop != nil {
		return false, stop
	}
	if err == nil {
		return ok, nil
	}
	standIn, inconclusive := e.inconclusiveExpression(ExpressionFailure{
		NodeID: fromNodeID,
		EdgeTo: edge.To,
		Source: edge.ExpressionSrc,
		Refs:   edge.Expression.Refs(),
		Err:    err,
	})
	if !inconclusive {
		return false, err
	}
	holds, _ := standIn.(bool)
	return holds, nil
}

// inexactArithmeticHint is the remedy of an expression the run's exact numeric
// contract refuses.
const inexactArithmeticHint = "an Exact run refuses arithmetic whose exact result binary64 cannot hold: compute without the inexact step (`n * 0.8 > 5` as `n * 4 > 25`), or declare the value `float` to compute in binary64"

// whenRefusal is the selection's failure when err, the evaluation of edge's
// `when`, is the run's exact contract refusing a computation
// (expr.ErrInexactArithmetic), and nil for any other error. Such a refusal
// fails the crossing, typed: read as a false `when`, it would hand the
// crossing to a sibling or an `else` the expression never chose.
func whenRefusal(edge *ir.Edge, fromNodeID string, err error) error {
	if !errors.Is(err, expr.ErrInexactArithmetic) {
		return nil
	}
	return &RuntimeError{
		Code:    ErrCodeExpressionFailed,
		Message: fmt.Sprintf("node %q: edge to %q: `when` expression %q: %v", fromNodeID, edge.To, expr.Excerpt(edge.ExpressionSrc), err),
		NodeID:  fromNodeID,
		Hint:    inexactArithmeticHint,
		Cause:   err,
	}
}

// contextStopped reports whether err, the outcome of an evaluation made under
// ctx, is ctx's own end — an operator's cancel, a drain, the deadline — and
// not anything the evaluated text or value did.
func contextStopped(ctx context.Context, err error) bool {
	if ctx == nil || err == nil {
		return false
	}
	ctxErr := ctx.Err()
	return ctxErr != nil && errors.Is(err, ctxErr)
}

// evaluationStop is the stop of an evaluation made under ctx once ctx has
// ended, and nil while ctx is live. Whatever such an evaluation returned is no
// verdict: the evaluator samples ctx only at its entry and every 64 units of
// work, and a read nested in the evaluation can turn ctx's end into a value
// or another error — a `loop.<name>.max` resolves to 0 on any error, so
// `loop.retry.max > 0` reads false and `10 / loop.retry.max` divides by zero.
// The stop is the evaluation's error when that is ctx's end (contextStopped),
// a wrap of ctx's error otherwise.
func evaluationStop(ctx context.Context, err error) error {
	if ctx == nil || ctx.Err() == nil {
		return nil
	}
	if contextStopped(ctx, err) {
		return err
	}
	return fmt.Errorf("expr: evaluation interrupted: %w", ctx.Err())
}

// selectionStop is the selection's stop out of fromNodeID: an evaluation the
// selection made under ctx — what names it — ended because ctx did
// (contextStopped), or ctx ended under it (evaluationStop, for a `when`). The
// stop decided nothing about the crossing: read as a false `when`, an empty
// collection or a cap that cannot resolve, it would hand the crossing to a
// sibling, an `else` or a fallback the program never chose, or record the
// run's stop as the program's failure. It carries ctx's error alone under one
// wrap, which the run's stop writer reads through (simpleContextCause,
// stoppedBranch): the node loop records the cancel, the drain or the deadline
// with the checkpoint on fromNodeID.
func selectionStop(ctx context.Context, fromNodeID, what string) error {
	return fmt.Errorf("node %q: %s: the run stopped while the node's edges were chosen: %w", fromNodeID, what, ctx.Err())
}

// whenSite names edge's `when` for a selection error.
func whenSite(edge *ir.Edge) string {
	return fmt.Sprintf("edge to %q: `when` expression %q", edge.To, expr.Excerpt(edge.ExpressionSrc))
}
