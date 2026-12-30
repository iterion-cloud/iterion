package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/expr"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/retrypolicy"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// special_node.go centralises the executor-less node kinds — compute, subbot,
// emit, wait. They share two things this file owns:
//
//   - execSpecialNode: the main-loop lifecycle envelope (node_started → body →
//     output → validate → [post-validate] → node_finished → checkpoint → edge
//     select), previously copy-pasted across execEmit/execWait/execCompute/
//     execSubbot (the ADR-051 "lifecycle-wrapper" follow-on).
//   - the node-specific *body* helpers (computeOutput, runSubbotNode; emitEvent
//     and awaitEvent live in events.go), each taking an explicit resolveScope so
//     the SAME body runs on the main loop (trunk scope) and inside a fan-out
//     branch (merged parent+branch scope) — the ADR-051 "unify branch/main
//     special-node dispatch" follow-on. The branch path (executeNodeForBranch)
//     calls these bodies directly; its own loop owns the branch lifecycle.

// specialNodeBody computes a node's output. It returns an error for a genuine
// execution failure (the envelope/branch aborts the node).
type specialNodeBody func() (map[string]any, error)

// execSpecialNode runs the shared started→body→validate→finished→checkpoint→edge
// envelope for an executor-less node on the main loop. kind is the node-kind
// string used in the node_started event and log messages; extraStarted adds
// node-kind-specific node_started fields (emit/wait `event`, subbot `source`).
// postValidate, when non-nil, runs AFTER schema validation and before
// node_finished — the seam compute uses to persist its published artifact only
// once the output is known valid (validate-before-persist ordering preserved).
func (e *Engine) execSpecialNode(
	rs *runState,
	nodeID, kind string,
	node ir.Node,
	extraStarted map[string]any,
	body specialNodeBody,
	postValidate func(output map[string]any) error,
) (string, error) {
	startedPayload := map[string]any{
		"kind":      kind,
		"iteration": e.currentLoopIteration(nodeID, rs.loopCounters),
	}
	if p := e.currentLoopIterationPath(nodeID, rs.loopCounters); p != "" {
		startedPayload["iteration_path"] = p
	}
	for k, v := range extraStarted {
		startedPayload[k] = v
	}
	e.markPreNodeBoundary(rs, nodeID)
	if err := e.emit(rs.ctx, rs.runID, store.EventNodeStarted, nodeID, startedPayload); err != nil {
		return "", err
	}

	output, err := body()
	// The body's span was work whatever it answered (budget.markWorked).
	rs.budget.markWorked()
	if err != nil {
		return "", err
	}

	rs.outputs[nodeID] = output

	if err := e.validateNodeOutput(rs, nodeID, node, output); err != nil {
		return "", err
	}
	if postValidate != nil {
		if err := postValidate(output); err != nil {
			return "", err
		}
	}
	if err := e.emit(rs.ctx, rs.runID, store.EventNodeFinished, nodeID, buildNodeFinishedData(e.sanitizeOutputForEvent(node, output))); err != nil {
		return "", err
	}
	if e.onNodeFinished != nil {
		e.onNodeFinished(rs.ctx, rs.runID, nodeID, output)
	}
	if err := e.saveOwnedCheckpoint(rs.ctx, rs.runID, buildCheckpoint(rs, nodeID)); err != nil {
		if errors.Is(err, errCorrectionOwnershipLost) {
			return "", err
		}
		e.logger.Error("failed to save checkpoint after %s %q: %v", kind, nodeID, err)
	}

	nextNodeID, err := e.selectEdgeRS(rs, nodeID, output)
	if err != nil {
		return "", err
	}
	rs.nodeRecovered(nodeID)
	return nextNodeID, nil
}

// executeSpecialNodeForBranch dispatches the executor-less special node kinds
// (compute / subbot / emit / wait) inside a fan-out branch, reusing the same
// body helpers as the main loop against the branch's merged scope. It returns
// handled=false for any other node kind so the caller falls through to the
// resource-lease + executor path. When handled, done=true means the branch must
// stop with result.err set; the surrounding execBranch loop owns the
// node_started/node_finished pair and artifact publish, so this only produces,
// stores, and validates the output. emit carries no schema, so (matching the
// main loop) it is not validated.
func (e *Engine) executeSpecialNodeForBranch(ctx context.Context, rs *runState, branchID, nodeID string, node ir.Node, sc resolveScope, result *branchResult, slot *branchSlot) (output map[string]any, done, handled bool) {
	// The body's span was work whatever it answered (budget.markWorked).
	defer rs.budget.markWorked()
	// store records a successful body output on the branch and validates it,
	// returning the (output,done) the caller propagates. validate=false skips
	// the schema check (emit has no output schema).
	store := func(out map[string]any, validate bool) (map[string]any, bool, bool) {
		result.outputs[nodeID] = out
		if validate {
			if err := e.validateNodeOutput(rs, nodeID, node, out); err != nil {
				result.err = fmt.Errorf("node %q in branch %s: %w", nodeID, branchID, err)
				return nil, true, true
			}
		}
		return out, false, true
	}
	fail := func(err error) (map[string]any, bool, bool) {
		result.err = fmt.Errorf("node %q in branch %s: %w", nodeID, branchID, err)
		return nil, true, true
	}

	switch n := node.(type) {
	case *ir.EmitNode:
		return store(e.emitEvent(rs, n, sc), false)
	case *ir.WaitNode:
		// Release this branch's semaphore slot while parked so an emitting
		// sibling can acquire one and fire the event (ADR-051 slot-on-park);
		// reacquire on wake before continuing. On timeout/cancel the branch
		// returns still-released — launchBranches' defer release is a no-op.
		slot.release()
		out, err := e.awaitEvent(ctx, rs, nodeID, n)
		if err != nil {
			return fail(err)
		}
		if rerr := slot.acquire(ctx); rerr != nil {
			return fail(rerr)
		}
		return store(out, true)
	case *ir.AwaitAnswersNode:
		// Same slot-on-park discipline as WaitNode: release while parked
		// so sibling branches keep the semaphore, reacquire on wake.
		slot.release()
		out, err := e.awaitAsyncAnswers(ctx, rs, nodeID, n)
		if err != nil {
			return fail(err)
		}
		if rerr := slot.acquire(ctx); rerr != nil {
			return fail(rerr)
		}
		return store(out, true)
	case *ir.ComputeNode:
		out, err := e.computeOutput(ctx, rs, nodeID, n, sc)
		if err != nil {
			return fail(err)
		}
		return store(out, true)
	case *ir.SubbotNode:
		out, err := e.runSubbotNode(ctx, rs, nodeID, n, sc, branchID)
		if err != nil {
			return fail(err)
		}
		return store(out, true)
	}
	return nil, false, false
}

// computeOutput evaluates a ComputeNode's expressions deterministically against
// the given scope and returns the derived output map. Scope is explicit so the
// same evaluation runs on the main loop (trunk scope) and inside a fan-out
// branch (merged parent+branch scope). No LLM, no shell, no side effects —
// artifact persistence is the caller's concern (compute's postValidate hook).
// The ctx reaches the expression evaluator: a cancelled run interrupts an
// evaluation instead of waiting it out (#2775).
func (e *Engine) computeOutput(ctx context.Context, rs *runState, nodeID string, cn *ir.ComputeNode, sc resolveScope) (map[string]any, error) {
	nodeInput := e.buildNodeInputRS(nodeID, sc)
	output := make(map[string]any, len(cn.Exprs))
	exprCtx := e.exprContextScoped(rs, sc, nodeInput)
	for _, ce := range cn.Exprs {
		v, err := evalComputeExpr(ctx, ce.AST, exprCtx)
		if stop := evaluationStop(ctx, err); stop != nil {
			// No verdict on the expression, whatever it returned: the node is
			// computed again by the resume.
			return nil, fmt.Errorf("compute %q: field %q: %w", nodeID, ce.Key, stop)
		}
		if err != nil {
			// A simulation may know the failure rests on a value it made
			// up: the field takes the stand-in and the node goes on, so
			// the pass reads what lies past it.
			if standIn, inconclusive := e.inconclusiveExpression(ExpressionFailure{
				NodeID: nodeID,
				Field:  ce.Key,
				Source: ce.Raw,
				Refs:   ce.AST.Refs(),
				Err:    err,
			}); inconclusive {
				output[ce.Key] = standIn
				continue
			}
			// EXPRESSION_FAILED, not EXECUTION_FAILED: a compute node runs
			// no LLM and no shell, and its inputs come from a checkpoint
			// that does not move, so re-executing it reaches the same
			// verdict. That is what keeps an automatic resume from
			// re-burning a pod per attempt on it (pkg/retrypolicy).
			// The expression is quoted by excerpt, as the compiler's
			// diagnostics quote it: at the read budget's edge the text is
			// a megabyte and the failure message must not be (#2775).
			return nil, &RuntimeError{
				Code:    ErrCodeExpressionFailed,
				Message: fmt.Sprintf("compute %q: field %q expression %q: %v", nodeID, ce.Key, expr.Excerpt(ce.Raw), err),
				NodeID:  nodeID,
				Hint:    "check the compute node's expressions for type mismatches or unknown references",
			}
		}
		output[ce.Key] = v
	}
	// Normalize Go numeric/array representations for the declared schema.
	// COMPUTE conformance is mandatory (#792), independently of advisory
	// validation for nodes whose outputs have no prior mandatory check.
	if schema := e.workflow.Schemas[cn.OutputSchema]; schema != nil {
		if err := model.ConformComputeOutput(output, schema); err != nil {
			return nil, &RuntimeError{
				Code:    ErrCodeSchemaValidation,
				Message: fmt.Sprintf("compute %q: output does not conform to schema %q: %v", nodeID, cn.OutputSchema, err),
				NodeID:  nodeID,
				Hint:    "a compute output is typed by its schema: make a rounding explicit with floor(...) / round(...), or change the declared type",
			}
		}
	}
	return output, nil
}

// SubbotSpendRefusedHint is both the parent's remedy and the advice a
// reattached child's failure puts ahead of the child's own words. Custom
// runners may return a refusal without ever identifying the child.
func SubbotSpendRefusedHint(childID string) string {
	child := "the subbot child"
	if childID != "" {
		child = "child run " + childID
	}
	return "resume " + child + " first, or rewind the parent onto its subbot node, or inside a fan-out onto its router, to release that child"
}

// runSubbotNode resolves a SubbotNode's `with:` mappings against the given
// scope, acquires its `needs:` resource leases (surfacing the leased instance id
// to the child as `_lease_<resource>`), invokes the host-supplied SubbotRunner,
// and returns the child's terminal output. Leases are released when this returns
// (the resource isn't used by the downstream validate/checkpoint steps). Scope
// is explicit so a subbot resolves its inputs correctly on the main loop and
// inside a fan-out branch alike. branchID is "" on the main loop and the
// fan-out branch id inside a branch — it feeds the ReattachKey so concurrent
// branches of the same subbot node don't collide on the parent's re-attach map.
func (e *Engine) runSubbotNode(ctx context.Context, rs *runState, nodeID string, sn *ir.SubbotNode, sc resolveScope, branchID string) (map[string]any, error) {
	if e.subbotRunner == nil {
		return nil, &RuntimeError{
			Code:    ErrCodeExecutionFailed,
			Message: fmt.Sprintf("subbot %q: no SubbotRunner is wired", nodeID),
			NodeID:  nodeID,
			Hint:    "subbot nodes need the CLI/studio runtime that can compile + run a child .bot; the bare engine can't (import cycle with runview)",
		}
	}

	// Resolve the child's input vars from the `with:` mappings.
	vars := make(map[string]any, len(sn.With))
	for _, dm := range sn.With {
		vars[dm.Key] = e.resolveMapping(dm, sc)
	}

	// Acquire resource leases for the duration of the child run; surface the
	// leased instance id so the child can pick e.g. its worktree index.
	release, leases, lerr := e.acquireResources(ctx, rs, sn.Needs)
	if lerr != nil {
		return nil, lerr
	}
	defer release()
	for res, id := range leases {
		vars["_lease_"+res] = id
	}

	key := e.subbotReattachKey(nodeID, rs.loopCounters, branchID)
	childCtx, err := e.subbotCorrectionContext(ctx, rs, nodeID, key)
	if err != nil {
		return nil, err
	}
	// Keep the identity local to this invocation, including in a fan-out.
	// A later store read could see a replacement binding or a stopped ctx.
	var childID string
	output, err := e.subbotRunner(childCtx, SubbotRequest{
		OnChildCreated: func(id string) { childID = id },
		OnChildAttached: func(childRunID string) error {
			childID = childRunID
			return e.emitBranch(ctx, rs.runID, branchID, store.EventSubbotAttached, nodeID, map[string]any{"child_run_id": childRunID})
		},
		Source:      sn.Source,
		Vars:        vars,
		ParentRunID: rs.runID,
		NodeID:      nodeID,
		ReattachKey: key,
		WorkDir:     e.workDir,
		// The author's assertion that the child writes no shared workspace:
		// the runner hands it to the child engine, which then keeps its own
		// worktree rather than working in this run's tree.
		Isolated: sn.Isolated,
		// The child's landing intent: the host arms the child engine's own
		// finalization with it, and the child's run doc records it for the
		// instance-side landing (cloud plane) and the resume replay.
		AutoMerge:     sn.AutoMerge,
		MergeInto:     sn.MergeInto,
		MergeStrategy: sn.MergeStrategy,
		// The child executes where THIS run executes.
		ParentSandbox: e.activeShare,
	})
	if err != nil {
		// The parent's context has ended by the time the child's verdict is
		// read: the node was stopped, as a trunk node is at the same
		// boundary (engine_exec's post-execution ctx check), whatever the
		// child's words — its engine's ErrRunCancelled / ErrRunInterrupted
		// for an operator cancel or a drain, its own TIMEOUT RuntimeError
		// for the parent's deadline, or a failure of its own that the
		// cancel landed just after. The node reports the parent's context
		// error (SubbotStoppedError), which the run-level handler settles
		// as the parent's cancellation, interruption or timeout, keeping
		// the child's words in the record. Two verdicts stay the node's: an
		// undecided remote effect, and a failure no resume can change
		// (retrypolicy.IsDeterministic), which the cancel must not turn
		// into a resumable or operator-cancelled record.
		if ctxErr := ctx.Err(); ctxErr != nil && !IsAmbiguousEffect(err) &&
			(childStopped(err) || !retrypolicy.IsDeterministic(nodeFailureCode(err))) {
			return nil, &SubbotStoppedError{NodeID: nodeID, Source: sn.Source, Cause: context.Cause(ctx), Child: err, ctxErr: ctxErr}
		}
		// A child that refused a spend ran on a figure no counter held, the
		// parent's included: the refusal is latched on this run, as a node's
		// own is, because the joins, the fan-out settles and the transition
		// writers read the latch, not the code a child's error carries. The
		// refusal is read by its sentinel, which errors.Is finds in every
		// member of a join — a child engine's error puts its resource
		// cleanup's failure ahead of its own end, so the first code the
		// error carries can be the cleanup's — and by its code, the only
		// mark a failure rebuilt from the child's record carries.
		if errors.Is(err, errSpendRefused) || nodeFailureCode(err) == ErrCodeSpendRefused {
			cause := fmt.Errorf("subbot %q (source %q): %w", nodeID, sn.Source, err)
			return nil, rs.refuse(nodeID, fmt.Sprintf("node %q", nodeID), SubbotSpendRefusedHint(childID), cause)
		}
		hint := ""
		if nodeFailureCode(err) == ErrCodeBudgetExceeded {
			hint = fmt.Sprintf("increase the CHILD bot %q budget, then resume; raising the parent budget does not change the child cap", sn.Source)
		}
		return nil, &RuntimeError{
			Hint:    hint,
			Code:    nodeFailureCode(err),
			Message: fmt.Sprintf("subbot %q (source %q): %v", nodeID, sn.Source, err),
			NodeID:  nodeID,
			Cause:   &childEnd{err},
		}
	}
	if output == nil {
		output = map[string]any{}
	}
	return output, nil
}

// childEnd is the end of a subbot's child inside the error of its node: the
// sentinels under it speak of the child, not of this run.
type childEnd struct{ error }

func (c *childEnd) Unwrap() error { return c.error }

// ofThisRun reports whether err carries end, and not by a subbot's child: that
// one speaks of the child's own end, and the branch that waited on it failed by
// itself.
func ofThisRun(err, end error) bool {
	var child *childEnd
	return errors.Is(err, end) && !errors.As(err, &child)
}

// spentBudget reports whether this run's budget ended a branch: no raise of this
// run's cap answers a cap a child reached.
func spentBudget(err error) bool { return ofThisRun(err, ErrBudgetExceeded) }

// childReachedItsCap reports whether a subbot's child ended on its own budget.
// The code says so where an end read from the child's record has no sentinel.
func childReachedItsCap(err error) bool {
	var child *childEnd
	return errors.As(err, &child) && nodeFailureCode(child) == ErrCodeBudgetExceeded
}

// childStopped reports a child run's error that says the child was stopped
// rather than failed: the child engine's cancellation or interruption
// sentinel, a bare context error from a runner that never reached the
// engine, or a parked child's end reconstructed from its record
// (runview.subbotChildFailure), which carries the child's CANCELLED or
// INTERRUPTED failure code and no sentinel. CANCELLED is deterministic to
// retrypolicy — an operator's decision no resume revisits — so the code is
// read here, not left to the deterministic test.
func childStopped(err error) bool {
	if errors.Is(err, ErrRunCancelled) || errors.Is(err, ErrRunInterrupted) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	code := nodeFailureCode(err)
	return code == ErrCodeCancelled || code == store.FailureInterrupted
}

// subbotReattachKey builds the stable, unique key identifying one execution of
// a subbot node: node id, plus the loop-iteration path (disambiguates loop
// iterations across resume) and the fan-out branch id (disambiguates
// concurrent branches of the same node). The result is sanitized to a
// Mongo-safe field name ('.' and '$' → '_') because it becomes a map key on
// the parent run doc. Empty node id (never expected) yields "" → re-attach
// disabled for that call.
func (e *Engine) subbotReattachKey(nodeID string, loopCounters map[string]int, branchID string) string {
	if nodeID == "" {
		return ""
	}
	key := nodeID
	if p := e.currentLoopIterationPath(nodeID, loopCounters); p != "" {
		key += "@" + p
	}
	if branchID != "" {
		key += "#" + branchID
	}
	return subbotKeySanitizer.Replace(key)
}

// subbotKeyOwner returns the subbot node and the fan-out branch a re-attach key
// names, both as the key spells them (subbotKeySanitizer).
func subbotKeyOwner(key string) (nodeID, branchID string) {
	nodeID, branchID, _ = strings.Cut(key, "#")
	nodeID, _, _ = strings.Cut(nodeID, "@")
	return nodeID, branchID
}

// subbotKeySanitizer strips the two characters Mongo forbids in a field name
// so the re-attach key is a valid map key on both store backends.
var subbotKeySanitizer = strings.NewReplacer(".", "_", "$", "_")
