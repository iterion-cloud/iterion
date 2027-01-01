package runtime

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// processConvergence aggregates branch results according to the convergence
// node's await strategy, merges outputs into the run state, builds the
// convergence node's input from multi-edge with-mappings, and returns
// the convergence node ID for the main loop to continue execution.
//
// seeds and floor are both computed by the caller, and for the same reason:
// a template replay knows its per-item edges and evidence, whereas fan_out_all
// branches have distinct targets. seeds names the region whose output view this
// invocation replaces; floor is the settled evidence it leaves behind.
func (e *Engine) processConvergence(rs *runState, convergenceNodeID string, results []*branchResult, seeds []string, floor []store.IncomingEdge) (string, error) {
	convNode, ok := e.workflow.Nodes[convergenceNodeID]
	if !ok {
		return "", &RuntimeError{Code: ErrCodeNodeNotFound, NodeID: convergenceNodeID, Message: fmt.Sprintf("convergence node %q not found", convergenceNodeID)}
	}

	// Determine await strategy: use node's explicit setting, default to wait_all.
	strategy := nodeAwaitMode(convNode)
	if strategy == ir.AwaitNone {
		strategy = ir.AwaitWaitAll
	}

	// Collect failed branches metadata, in branch-id order: what the aggregate
	// names, quotes and carries does not depend on the order the branches'
	// goroutines finished in.
	ordered := byBranchID(results)
	var failedBranches []map[string]any
	for _, r := range ordered {
		if r.err != nil {
			failedBranches = append(failedBranches, map[string]any{
				"branch_id": r.branchID,
				"error":     rs.values.text(r.err.Error()),
			})
		}
	}

	// Apply await strategy.
	switch strategy {
	case ir.AwaitWaitAll:
		if len(failedBranches) > 0 {
			return "", failedJoin(convergenceNodeID, "wait_all", ordered)
		}
	case ir.AwaitBestEffort:
		// Proceed even with failures — failed branch metadata is exposed —
		// unless a branch's effect is undecided: what follows the join would
		// rely on a call that may already have taken effect, or read a world
		// a branch's command may still be changing.
		if amb := firstAmbiguousBranchErr(ordered); amb != nil {
			return "", &RuntimeError{
				Code:    ErrCodeAmbiguousEffect,
				Message: fmt.Sprintf("convergence at %s (best_effort): a branch's effect is undecided: %v", convergenceNodeID, amb),
				NodeID:  convergenceNodeID,
				Hint:    "check what the branch left before resuming: its call may have taken effect, or its command may still be running",
				Cause:   amb,
			}
		}
		// Nor does what follows run without the answer of a human gate.
		if err := e.heldAtGate(rs, convergenceNodeID, ordered); err != nil {
			if stop := rs.ctx.Err(); stop != nil {
				// A stop refuses the reads as well: it says nothing of a gate.
				return "", e.wrapContextErr(stop)
			}
			return "", err
		}
	}

	// This settled invocation replaces its region's output view. Otherwise a
	// failed/skipped branch leaves a previous pass's output looking current,
	// both in the join's mappings and in direct outputs.* references later.
	e.clearConvergedOutputs(rs, convergenceNodeID, seeds)
	// Merge successful branch outputs into the run state, in branch order.
	// Every branch of a fan_out_each writes the same template node ids, so
	// each id keeps the value of the last successful branch that wrote it —
	// the highest item index — whatever order the branches finished in.
	for _, r := range ordered {
		if r.err != nil {
			continue
		}
		for nodeID, output := range r.outputs {
			rs.outputs[nodeID] = output
		}
		for name, output := range r.artifacts {
			// The last branch in branch order wins, but make the overwrite
			// observable: two parallel branches publishing the same artifact
			// name would otherwise replace each other with no trace.
			if prev, ok := rs.artifacts[name]; ok && !reflect.DeepEqual(prev, output) {
				e.logger.Warn("convergence at %s: artifact %q differs across branches — branch %s replaces the earlier value; the last in branch order is kept",
					convergenceNodeID, name, r.branchID)
			}
			rs.artifacts[name] = output
			if owner := r.artifactOwners[name]; owner != "" {
				rs.artifactOwners[name] = owner
			} else {
				delete(rs.artifactOwners, name)
			}
			if revision, ok := r.artifactRevisions[name]; ok {
				rs.artifactRevisions[name] = revision
				rs.artifactOwners[name] = revision.NodeID
			} else {
				delete(rs.artifactRevisions, name)
			}
		}
		for nodeID, version := range r.artifactVersions {
			// Max-merge (not last-write-wins): every branch copies the full
			// parent version map, so a branch that never touched this node
			// still carries its pre-fan-out version. A plain assignment would
			// let a stale branch ordered after the publishing one regress the
			// counter — freezing the persisted artifacts/<node>/<v>.json
			// history on a looped fan-out. Keep the highest version reached.
			if version > rs.artifactVersions[nodeID] {
				rs.artifactVersions[nodeID] = version
			}
		}
	}

	// Add failed branches metadata to outputs so it's available via with-mappings.
	if len(failedBranches) > 0 {
		// Expose as a special output on the convergence node.
		if rs.outputs[convergenceNodeID] == nil {
			rs.outputs[convergenceNodeID] = make(map[string]any)
		}
		rs.outputs[convergenceNodeID]["_failed_branches"] = failedBranches
	}

	// Emit convergence_ready event.
	convData := map[string]any{
		"strategy": strategy.String(),
	}
	if len(failedBranches) > 0 {
		convData["failed_branches"] = failedBranches
	}
	if err := e.emit(rs.ctx, rs.runID, store.EventJoinReady, convergenceNodeID, convData); err != nil {
		e.logger.Warn("failed to emit convergence_ready: %v", err)
	}

	e.mergeJoinIncoming(rs, convergenceNodeID, results, floor)

	// Return the convergence node ID — the main loop will execute it normally.
	return convergenceNodeID, nil
}

// failedJoin is the error a join ends the run with: the verdict of the failed
// branches among ordered. waits says why the join does not go on without them.
func failedJoin(convergenceNodeID, waits string, ordered []*branchResult) error {
	// budgetFailures/otherFailures classify why the branches died. A budget
	// refusal cancels its siblings (cancelOnFirstFailure), so a fan-out killed
	// by a spent budget yields one budget error plus N cancellations — the
	// cancellations carry no verdict of their own and must not mask it.
	budgetFailures, otherFailures := 0, 0
	var firstBudgetErr error
	failed := 0
	for _, r := range ordered {
		if r.err != nil {
			failed++
		}
	}
	ordered = ownEnds(ordered)
	for _, r := range ordered {
		switch {
		case r.err == nil:
		case errors.Is(r.err, ErrBudgetExceeded):
			budgetFailures++
			if firstBudgetErr == nil {
				firstBudgetErr = r.err
			}
		case stoppedBranch(r.err):
		default:
			otherFailures++
		}
	}
	if budgetFailures > 0 && otherFailures == 0 {
		// A branch never gets the exit grace (withinBudgetGrace), so a
		// fan-out reached on a spent budget refuses every branch and
		// wait_all kills the run here. That death has to keep carrying
		// the sentinel: the cloud runner's terminal-ack carve-out
		// matches errors.Is(err, ErrBudgetExceeded), and a naked error
		// goes back to JetStream as retryable — a resume/refail loop
		// re-provisioning a sandbox to re-hit the same spent budget.
		// It is also what tells the operator to raise the cap and
		// resume rather than hunt a branch bug.
		hint := RemedyOf(firstBudgetErr).Hint
		if hint == "" {
			hint = "raise the exceeded budget dimension (--max-cost-usd / --max-tokens / --max-duration / --max-iterations) and resume; a parallel branch never receives the budget exit grace"
		}
		return &RuntimeError{
			Code:    ErrCodeBudgetExceeded,
			Message: fmt.Sprintf("convergence at %s (%s): %d of %d branch(es) refused on a spent budget: %v", convergenceNodeID, waits, budgetFailures, failed, firstBudgetErr),
			NodeID:  convergenceNodeID,
			Hint:    hint,
			// The sentinel, not firstBudgetErr: the aggregate stays its
			// own classification. Message quotes firstBudgetErr, which
			// prints the sentinel, so Error() does not print it again.
			Quotes: firstBudgetErr,
			Cause:  ErrBudgetExceeded,
		}
	}
	quoted := quotedBranchError(ordered)
	msg := fmt.Sprintf("convergence at %s (%s): %d branch(es) failed: %v",
		convergenceNodeID, waits, failed, quoted)
	// An UNDECIDED remote effect outranks the agreement rule below
	// and needs no agreement of its own: ONE branch whose mutation
	// may already have happened is enough to make the aggregate
	// unreplayable. Waiting for agreement could let a sibling's
	// different failure put the call back on the auto-resume path.
	if amb := firstAmbiguousBranchErr(ordered); amb != nil {
		return &RuntimeError{
			Code:    ErrCodeAmbiguousEffect,
			Message: msg,
			NodeID:  convergenceNodeID,
			Hint:    "check the remote system before resuming: a branch's call may have taken effect, so re-running it would duplicate it",
			// WRAPPED, because the classification asks the CHAIN
			// (IsAmbiguousEffect) and not only the code.
			Cause: amb,
		}
	}
	// A tool-contract refusal needs no agreement either: ONE branch
	// refused for what its recipe printed or for what its body reads
	// (model.ToolContractViolation) is refused the same way on every
	// replay, so a wait_all join can never pass — and the catch-all
	// below is on the auto-resume allow-list, whose resume re-enters
	// the router and re-runs every branch's side effects to learn
	// that again.
	// The aggregate quotes THAT branch — not the first that failed
	// by id, which may be a sibling's unrelated exit status — and
	// wraps it, so the refusal and its remedy are what the run's
	// error says and what errors.As finds.
	if refused := firstContractViolationBranchErr(ordered); refused != nil {
		return &RuntimeError{
			Code: ErrCodeToolFailedPermanent,
			Message: fmt.Sprintf("convergence at %s (%s): %d branch(es) failed, and the tool-node contract refused one: %v",
				convergenceNodeID, waits, failed, refused),
			NodeID: convergenceNodeID,
			Cause:  refused,
		}
	}
	// A plain error would flatten the classification at the run
	// boundary. Preserve the verdict even when it is disagreement.
	code := commonBranchFailureCode(ordered)
	if code == "" {
		code = ErrCodeExecutionFailed
	}
	// Keep an agreed loop decline or deliberate refusal. Otherwise
	// retain the first eligible cause (#1669), including provider
	// details used by the remedy for a unanimous refusal.
	cause := branchEndCause(ordered)
	if cause == nil {
		cause = rootCauseBranchErr(ordered, code)
	}
	return &RuntimeError{Code: code, NodeID: convergenceNodeID, Message: msg, Quotes: quoted, Cause: cause}
}

// ownEnds is results without the items skipped behind a failed one: their error
// is that one's, which speaks for itself.
func ownEnds(results []*branchResult) []*branchResult {
	return slices.DeleteFunc(slices.Clone(results), func(r *branchResult) bool { return r.skipped })
}

// heldAtGate is the error of a best_effort join that may not go on: a failed
// branch leaves a human gate unanswered (gateHolds). It names what stopped the
// gate, never a failure the join tolerates: the budget, which a resume must
// raise whatever else happened, else the held branches' own failures, else the
// panic that cut them.
func (e *Engine) heldAtGate(rs *runState, convergenceNodeID string, ordered []*branchResult) error {
	cut := slices.ContainsFunc(ordered, func(r *branchResult) bool {
		return spentBudget(r.err) || ofThisRun(r.err, errBranchPanicked)
	})
	var unread error
	children := sync.OnceValues(func() (map[string][]string, error) {
		bound, err := e.boundChildren(rs)
		unread = err
		return bound, err
	})
	var held, budget, own, panicked []*branchResult
	for _, r := range ordered {
		if spentBudget(r.err) {
			budget = append(budget, r)
		} else if ofThisRun(r.err, errBranchPanicked) {
			panicked = append(panicked, r)
		}
		if r.err == nil || !e.gateHolds(rs, r, convergenceNodeID, cut, children) {
			continue
		}
		held = append(held, r)
		if !r.skipped && !stoppedBranch(r.err) && !errors.Is(r.err, errBranchPauseDeferred) {
			own = append(own, r)
		}
	}
	if len(held) == 0 {
		return nil
	}
	why := "best_effort, held by the human gate of " + held[0].branchID
	if unread != nil {
		why = fmt.Sprintf("best_effort, held: whether a subbot child waits for its human could not be read: %v", unread)
	}
	for _, verdict := range [][]*branchResult{budget, own, panicked, held} {
		if len(verdict) > 0 {
			return failedJoin(convergenceNodeID, why, verdict)
		}
	}
	return nil
}

// gateHolds reports whether what follows the join would run without the answer
// of a human gate on failed branch r's way. Where the branch ended is what the
// fan-out noted of it (standsAt), whoever built r.
//
// A gate it ended at holds whatever ended it: nobody answered, or the branch did
// not go on with the answer. So does one a subbot child of its own waits at. A
// gate further on holds when the run cut the branch short of it — the budget
// refused the branch, or cut says the budget or a panic ended it with its
// siblings — not when the branch failed by itself.
func (e *Engine) gateHolds(rs *runState, r *branchResult, joinNodeID string, cut bool, children func() (map[string][]string, error)) bool {
	cp := rs.parallel.branch(r.branchID)
	if cp == nil || cp.Completed {
		return false
	}
	at := rs.parallel.standsAt(r.branchID)
	if at == joinNodeID {
		return false
	}
	atGate := e.asksHuman(at)
	if atGate && !r.skipped || e.childAsks(rs, r.branchID, children) {
		return true
	}
	switch {
	case spentBudget(r.err):
	case cut && ofThisRun(r.err, context.Canceled):
	case r.skipped && ofThisRun(r.err, errBranchPanicked):
	default:
		return false
	}
	return atGate || e.gateAhead(at, joinNodeID)
}

// gateAhead reports whether a gate that waits for its human can be reached past
// nodeID, short of the join. Which way the branch would have gone is not known:
// any way counts.
func (e *Engine) gateAhead(nodeID, joinNodeID string) bool {
	seen := map[string]bool{joinNodeID: true}
	for frontier := []string{nodeID}; len(frontier) > 0; frontier = frontier[1:] {
		for _, edge := range e.workflow.Edges {
			if edge == nil || edge.From != frontier[0] || seen[edge.To] {
				continue
			}
			if e.asksHuman(edge.To) {
				return true
			}
			seen[edge.To] = true
			frontier = append(frontier, edge.To)
		}
	}
	return false
}

// childAsks reports whether a subbot child the run records for branchID waits
// for its human, or was stopped while one of its own did: the branch stopped
// waiting, and nobody answered. The record keeps a child until its end is
// consumed, so it counts wherever the branch ended: a branch that a resume
// starts over can end before it is back at the child. A record that cannot be
// read is no proof that nobody asks.
func (e *Engine) childAsks(rs *runState, branchID string, children func() (map[string][]string, error)) bool {
	bound, err := children()
	if err != nil {
		e.logger.Warn("branch %s: reading its subbot children: %v; the join is held", branchID, err)
		return true
	}
	seen := map[string]bool{rs.runID: true}
	frontier := slices.Clone(bound[subbotKeySanitizer.Replace(branchID)])
	for len(frontier) > 0 {
		id := frontier[0]
		frontier = frontier[1:]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		_, child, err := store.ObserveRunFrom(rs.ctx, e.store, id)
		if store.RunAbsent(err) {
			continue
		}
		if err != nil {
			e.logger.Warn("branch %s: reading subbot child %s: %v; the join is held", branchID, id, err)
			return true
		}
		if child.Status == store.RunStatusPausedWaitingHuman {
			return true
		}
		if endedByItself(child) {
			continue
		}
		for _, grandchild := range child.SubbotChildren {
			frontier = append(frontier, grandchild)
		}
	}
	return false
}

// boundChildren is the children the run's record keeps for each fan-out branch,
// under the branch as a re-attach key spells it. A child of a node this workflow
// no longer has is left out.
func (e *Engine) boundChildren(rs *runState) (map[string][]string, error) {
	subbots := make(map[string]bool)
	for id, node := range e.workflow.Nodes {
		if _, ok := node.(*ir.SubbotNode); ok {
			subbots[subbotKeySanitizer.Replace(id)] = true
		}
	}
	if len(subbots) == 0 {
		return nil, nil
	}
	_, parent, err := store.ObserveRunFrom(rs.ctx, e.store, rs.runID)
	if err != nil {
		return nil, err
	}
	bound := make(map[string][]string)
	for key, id := range parent.SubbotChildren {
		if node, branch := subbotKeyOwner(key); subbots[node] {
			bound[branch] = append(bound[branch], id)
		}
	}
	return bound, nil
}

// endedByItself reports whether child finished, or failed otherwise than by a
// stop. A resume starts a fresh one in its place, so a question a child of its
// own still asks leads nowhere: held for it, the run would never pass its join.
func endedByItself(child *store.Run) bool {
	if child.Status.IsFinalSuccess() {
		return true
	}
	stopped := child.Status == store.RunStatusCancelled || child.FailureCode == store.FailureCancelled || child.FailureCode == store.FailureInterrupted
	return child.Status.IsTerminal() && !stopped
}

// clearConvergedOutputs invalidates only the forward region owned by this
// invocation, stopping before its collector and never crossing a bounded
// back-edge. Seeds come from the launched branches, not all declared router
// targets (an LLM multi-select can launch only a subset). Include untaken
// routes in that region: they produced no current value either.
//
// Run this after the branches settle, before merging their fresh results.
// Their immutable input snapshots can still supply deliberate feedback from
// the preceding pass. Published artifacts retain their separate history.
func (e *Engine) clearConvergedOutputs(rs *runState, joinNodeID string, seeds []string) {
	seen := make(map[string]bool)
	frontier := append([]string(nil), seeds...)
	for len(frontier) > 0 {
		node := frontier[len(frontier)-1]
		frontier = frontier[:len(frontier)-1]
		if node == "" || node == joinNodeID || seen[node] {
			continue
		}
		seen[node] = true
		delete(rs.outputs, node)
		for _, edge := range e.workflow.Edges {
			if edge != nil && edge.From == node && !edge.IsBoundedIteration() {
				frontier = append(frontier, edge.To)
			}
		}
	}
}

// processConvergenceTerminal handles an all-done topology (every branch ran
// to its own *ir.DoneNode and no branch failed), including an implicit
// wait_all fan whose bounded local cycle leaves no structural collector.
// Merges branch outputs/artifacts into the run state, in branch order as
// processConvergence does, and hands back the first branch's terminal node
// ID so the engine's main loop emits run_finished.
func (e *Engine) processConvergenceTerminal(rs *runState, results []*branchResult, strategy ir.AwaitMode) (string, error) {
	ordered := byBranchID(results)
	for _, r := range ordered {
		for nodeID, output := range r.outputs {
			rs.outputs[nodeID] = output
		}
		for name, output := range r.artifacts {
			rs.artifacts[name] = output
			if owner := r.artifactOwners[name]; owner != "" {
				rs.artifactOwners[name] = owner
			} else {
				delete(rs.artifactOwners, name)
			}
			if revision, ok := r.artifactRevisions[name]; ok {
				rs.artifactRevisions[name] = revision
				rs.artifactOwners[name] = revision.NodeID
			} else {
				delete(rs.artifactRevisions, name)
			}
		}
		for nodeID, version := range r.artifactVersions {
			// Max-merge (not last-write-wins): every branch copies the full
			// parent version map, so a branch that never touched this node
			// still carries its pre-fan-out version. A plain assignment would
			// let a stale branch ordered after the publishing one regress the
			// counter — freezing the persisted artifacts/<node>/<v>.json
			// history on a looped fan-out. Keep the highest version reached.
			if version > rs.artifactVersions[nodeID] {
				rs.artifactVersions[nodeID] = version
			}
		}
	}
	// Use the first branch's terminal node — the engine treats any Done
	// node as run_finished, so picking one is unambiguous, and the first in
	// branch order is the same node whichever branch delivered first.
	terminal := ordered[0].terminalNodeID
	if err := e.emit(rs.ctx, rs.runID, store.EventJoinReady, terminal, map[string]any{
		"strategy":       strategy.String(),
		"terminal_join":  true,
		"branches_total": len(results),
	}); err != nil {
		e.logger.Warn("failed to emit terminal convergence join_ready: %v", err)
	}
	return terminal, nil
}

// findConvergencePoint elects the downstream node where the router's branches
// reconverge — a node declaring `await:`, or one reached by several distinct
// predecessors INSIDE the fan-out (a predecessor outside it, such as a
// condition router that also reaches a fan-out target directly, is not a
// reconvergence). Terminal nodes (done/fail) can be convergence points when
// multiple branches target them directly. Computed before branches start so
// that each branch knows where to stop; the election is shared with the
// compiler (ir.ExecBranchConvergencePoint) so C243/C244 see the same node.
func (e *Engine) findConvergencePoint(routerNodeID string, fanEdges []*ir.Edge) string {
	return ir.ExecBranchConvergencePoint(e.workflow, routerNodeID, fanEdges)
}

// ---------------------------------------------------------------------------
// Output copy helpers
// ---------------------------------------------------------------------------

// mergeOutputs creates a merged view of parent and branch outputs.
// Branch outputs take precedence over parent outputs.
func mergeOutputs(parent, branch map[string]map[string]any) map[string]map[string]any {
	merged := make(map[string]map[string]any, len(parent)+len(branch))
	for k, v := range parent {
		merged[k] = v
	}
	for k, v := range branch {
		merged[k] = v
	}
	return merged
}

// copyOutputs creates a deep copy of the outputs map so that concurrent
// branches cannot mutate shared parent state. Naive two-level copying
// (the previous implementation) left nested maps and slices aliased
// between branches: a fan-out where two branches both received an
// upstream output containing a nested map would race on that map's
// internal hashtable.
func copyOutputs(src map[string]map[string]any) map[string]map[string]any {
	dst := make(map[string]map[string]any, len(src))
	for k, v := range src {
		inner := make(map[string]any, len(v))
		for ik, iv := range v {
			inner[ik] = deepCopyValue(iv)
		}
		dst[k] = inner
	}
	return dst
}

// deepCopyValue recursively copies a value tree of the shapes produced
// by JSON unmarshalling (map[string]interface{}, []interface{}, plus
// scalars). Other concrete types pass through unchanged — the runtime
// only stores JSON-shaped values in node outputs, so this covers the
// real cases without paying the cost of reflection-based cloning.
func deepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = deepCopyValue(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = deepCopyValue(val)
		}
		return out
	default:
		return v
	}
}

// firstAmbiguousBranchErr returns the first branch failure that declares its
// remote effect UNDECIDED, or nil.
//
// Unlike the agreement rule below it takes the FIRST match rather than a
// unanimous one: the question it answers is "may anything here already have
// happened", and one branch saying yes settles it.
func firstAmbiguousBranchErr(results []*branchResult) error {
	for _, r := range results {
		if r == nil || r.err == nil || r.skipped {
			continue
		}
		if IsAmbiguousEffect(r.err) {
			return r.err
		}
	}
	return nil
}

// firstContractViolationBranchErr returns the error of the first branch a
// tool-contract refusal ended, nil when none was. Which branch is not the
// fact read from it — that one exists is.
func firstContractViolationBranchErr(results []*branchResult) error {
	for _, r := range results {
		if r == nil || r.err == nil {
			continue
		}
		var violation model.ToolContractViolation
		if errors.As(r.err, &violation) {
			return r.err
		}
	}
	return nil
}

// byBranchID is results in branch order (branchIDLess), nil results dropped:
// the order every reader of a fan-out's results takes — the merge, the
// collector elected, the terminal handed back, and what the aggregate names,
// quotes and carries — so none of them depends on the order the branches'
// goroutines finished in.
func byBranchID(results []*branchResult) []*branchResult {
	ordered := make([]*branchResult, 0, len(results))
	for _, r := range results {
		if r != nil {
			ordered = append(ordered, r)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool { return branchIDLess(ordered[i].branchID, ordered[j].branchID) })
	return ordered
}

// branchIDLess orders branch ids by stem, an id without an index before the
// indexed ids of its stem, indexed ids by their parsed index, and the id's
// bytes last, which makes the order total. A fan_out_each's items therefore
// come in item order — branch_<router>_2 before branch_<router>_10 — where a
// byte-wise comparison put item 10 first. The id is persisted
// (store.BranchCheckpoint.BranchID) and public (`_failed_branches[].branch_id`),
// so it is parsed as written, never re-padded. A fan_out_all id names its
// target (branch_<router>_<target>): targets of one stem numbered past ten
// (`review_2`, `review_10`) come in number order too, every other target in
// byte order.
func branchIDLess(a, b string) bool {
	stemA, indexA, indexedA := branchIndex(a)
	stemB, indexB, indexedB := branchIndex(b)
	switch {
	case stemA != stemB:
		return stemA < stemB
	case indexedA != indexedB:
		return !indexedA
	case indexA != indexB:
		return indexA < indexB
	}
	return a < b
}

// branchIndex splits a branch id into its stem — everything up to its last
// underscore — and the decimal index after it. An id whose last segment is
// not all digits, or does not fit an int, has no index: its stem is the
// whole id.
func branchIndex(id string) (stem string, index int, indexed bool) {
	cut := strings.LastIndexByte(id, '_')
	digits := id[cut+1:]
	if cut < 0 || digits == "" || strings.TrimLeft(digits, "0123456789") != "" {
		return id, 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil {
		return id, 0, false
	}
	return id[:cut+1], n, true
}

// quotedBranchError is the branch error a wait_all failure quotes: the first
// of ordered that failed by itself — the siblings its failure stopped carry
// no verdict of their own (stoppedBranch). When every branch was stopped, a
// deadline is quoted before a cancellation: a node that ran out its own
// timeout cancels its siblings, and its deadline is what happened.
func quotedBranchError(ordered []*branchResult) error {
	var deadline, cancelled error
	for _, r := range ordered {
		switch {
		case r.err == nil:
		case !stoppedBranch(r.err):
			return r.err
		case errors.Is(r.err, context.Canceled) || errors.Is(r.err, ErrRunCancelled):
			if cancelled == nil {
				cancelled = r.err
			}
		case deadline == nil:
			deadline = r.err
		}
	}
	if deadline != nil {
		return deadline
	}
	return cancelled
}

// rootCauseBranchErr keeps the first independent cause in branch order
// (#1669). Never attach a branch's own runtime code, loop decline or
// run-level sentinel: that could let one branch decide a mixed outcome.
func rootCauseBranchErr(ordered []*branchResult, code ErrorCode) error {
	for _, r := range ordered {
		if r.err == nil || stoppedBranch(r.err) {
			continue
		}
		if !classifiesBranchErr(r.err) {
			return r.err
		}
		// A subbot wraps its provider error in a RuntimeError. Keep just
		// the provider's explanation when it matches the agreed verdict.
		if IsProviderRefusalCode(code) || code == ErrCodeUsageLimitBlocked {
			if provider := providerCauseForCode(r.err, code); provider != nil {
				return provider
			}
		}
	}
	return nil
}

// classifiesBranchErr says the error's chain carries a signal a reader of
// the run's end classifies on — a typed code, a loop decline, a run-level
// sentinel (ErrBudgetExceeded for the runner's ack carve-out, ErrRunPaused
// and ErrRunPausedOperator for the pause detections, ErrServerDraining and
// ErrUsageCapped for the launch/quota refusals, ErrRunInterrupted for the
// redelivery, ErrDeliberateFailure for the fail-node read, a deferred pause
// marker subordinate to the elected sibling's fate). The last five are not
// reachable from a branch TODAY — the guard is not defending a path the
// current code can take, it is defending the invariant against the future
// one: the day a branch failure can wrap one, the aggregate must still not
// answer for it. Only a failure free of all of these — a store refusing a
// write, an executor's plain error — may be wrapped as the aggregate's
// cause without changing what the run's end answers to.
func classifiesBranchErr(err error) bool {
	if errors.Is(err, ErrBudgetExceeded) || errors.Is(err, ErrRunPaused) ||
		errors.Is(err, ErrRunPausedOperator) || errors.Is(err, ErrServerDraining) ||
		errors.Is(err, ErrUsageCapped) ||
		errors.Is(err, ErrRunInterrupted) || errors.Is(err, ErrDeliberateFailure) ||
		errors.Is(err, errBranchPauseDeferred) {
		return true
	}
	var rt *RuntimeError
	if errors.As(err, &rt) {
		return true
	}
	var d *LoopDeclined
	return errors.As(err, &d)
}

// stoppedBranch says a branch ended because the fan-out was stopped — a
// sibling's failure cancelling it, the run cancelled, a deadline — not by
// a failure of its own. The aggregate reads its code and its cause from
// the branches that failed by themselves: a stopped sibling neither
// launders a typed code into EXECUTION_FAILED nor decides, by finishing
// first or last, what the run's end carries.
func stoppedBranch(err error) bool {
	// An undecided effect is never a branch that merely stopped, whatever it
	// wraps: what it may have done must reach the join's classification.
	if IsAmbiguousEffect(err) {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrRunCancelled)
}

// branchEndCause is what a reader of the run's end asks the chain for —
// the loop decline a death followed, or the sentinel of a deliberate fail
// — when every branch that failed by itself carries the same one: a
// disagreement (one branch's decline beside another's own dead end) is no
// cause, never a guess. Read in branch-id order, so the loop named is the
// same whatever finished first. Nothing else of a branch's chain is
// exposed: the aggregate stays its own classification.
func branchEndCause(results []*branchResult) error {
	var cause error
	for _, r := range byBranchID(results) {
		if r.err == nil || stoppedBranch(r.err) {
			continue
		}
		var this error
		var d *LoopDeclined
		switch {
		case errors.As(r.err, &d) && d != nil:
			this = d
		case errors.Is(r.err, ErrDeliberateFailure):
			this = ErrDeliberateFailure
		default:
			return nil
		}
		if cause == nil {
			cause = this
		} else if !sameEndCause(cause, this) {
			return nil
		}
	}
	return cause
}

// sameEndCause says two branch ends read alike: two declines that are both
// a ceiling's or both the program's (CeilingReason), or two refusals.
func sameEndCause(a, b error) bool {
	da, aok := a.(*LoopDeclined)
	db, bok := b.(*LoopDeclined)
	if aok || bok {
		return aok && bok && da.Ceiling() == db.Ceiling()
	}
	return a == b
}

// commonBranchFailureCode returns a specific code only when every
// independently failed branch agrees. Classify the whole error as on the
// trunk: an executor may return a provider error directly, or a chain whose
// first RuntimeError belongs to just one of its routes.
func commonBranchFailureCode(results []*branchResult) ErrorCode {
	var code ErrorCode
	for _, r := range results {
		if r == nil || r.err == nil || stoppedBranch(r.err) {
			continue
		}
		branchCode := ClassifyError(r.err)
		if branchCode == "" || branchCode == ErrCodeExecutionFailed {
			return ""
		}
		if code == "" {
			code = branchCode
		} else if code != branchCode {
			return ""
		}
	}
	return code
}
