package runtime

import (
	"context"
	"errors"
	"maps"
	"sync"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// handover is what an execution keeps for the publisher's cancel that may
// revoke its grant: that cancel refuses every later write of it, its last
// checkpoint included, and handOverCheckpoint gives the run this one instead.
type handover struct {
	// cp is the checkpoint the execution stopped on, nil while the one on the
	// run's record is: it ran no node past it.
	cp *store.Checkpoint
	// cut holds the nodes under way the cancel landed on, by scope: a resume from
	// cp runs them again.
	cut map[string]string
	// undecided: a failure left an effect of its node undecided. The record of
	// that failure may be refused, and the error that says so replaces it.
	undecided bool

	// owed holds the nodes this resume runs again without a finish on record and
	// has not begun, by scope (store.Checkpoint.ReplayOwed); from is the node the
	// trunk stood at with them. Unknown nodes stay owed until the run ends.
	owed map[string]string
	from string

	// underWay holds the run states, the trunk's or a branch's, whose node
	// dispatched work and has not finished on record.
	mu       sync.Mutex
	underWay map[*runState]bool
}

// owe takes up what this resume of r runs again without a finish on record: a
// node a cancel cut, or an agent that asked its human and has no session to go
// on with, which starts over unless its pending call goes on.
func (h *handover) owe(r *store.Run) {
	h.owed = maps.Clone(owedReplay(r))
	if r.Checkpoint == nil {
		return
	}
	cp := r.Checkpoint
	h.from = cp.NodeID
	if cp.InteractionID != "" && cp.BackendName != "" && restartPin(cp).nodeID == "" && !h.blind() {
		h.owed = map[string]string{store.ReplayOwedTrunk: cp.NodeID}
	}
}

// owedReplay is what the record of r says a resume runs again without a finish
// on record. A writer that knows no Checkpoint.ReplayOwed leaves the mark alone:
// with a grant nothing was handed over, without one a node was cut.
func owedReplay(r *store.Run) map[string]string {
	if r.Checkpoint != nil && len(r.Checkpoint.ReplayOwed) != 0 {
		return r.Checkpoint.ReplayOwed
	}
	if !r.CancelledActiveExecution {
		return nil
	}
	if nodes := replayedNodes(r.Checkpoint); r.ExecutionGrantEpoch == "" && len(nodes) != 0 {
		return nodes
	}
	return map[string]string{store.ReplayOwedUnknown: ""}
}

// blind: the cancelled execution named no node, and any may be owed. mu is held.
func (h *handover) blind() bool {
	_, unknown := h.owed[store.ReplayOwedUnknown]
	return unknown
}

// owing is what a checkpoint of this execution carries on.
func (h *handover) owing() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.owed)
}

// stillOwed is cp, a checkpoint this execution writes to run id, with what it
// has yet to run again. The engine's own carry it (buildCheckpoint). One a resume
// writes back before its first node may not: an answered agent's replay is on no
// record before, nor is that of a run cancelled before its first checkpoint.
func stillOwed(ctx context.Context, id string, cp *store.Checkpoint) *store.Checkpoint {
	x := correctionExecutionFromContext(ctx)
	if x == nil || x.authority.RunID != id || cp == nil {
		return cp
	}
	owing := *cp
	owing.ReplayOwed = x.handover.owing()
	return &owing
}

// strike takes scope off what is owed, its node begun or left behind. mu is held.
func (h *handover) strike(scope string) {
	if !h.blind() {
		delete(h.owed, scope)
	}
}

// owedScope names where rs stands in store.Checkpoint.ReplayOwed.
func (rs *runState) owedScope() string {
	if rs.correctionScope == "" {
		return store.ReplayOwedTrunk
	}
	return rs.correctionScope
}

// replayedNodes are the nodes a resume from cp runs, by scope: the trunk's, or
// in a fan-out those its unfinished branches stand at. A node whose edges alone
// are pending is not run.
func replayedNodes(cp *store.Checkpoint) map[string]string {
	out := map[string]string{}
	if cp == nil || cp.Parallel == nil {
		if cp != nil && !cp.EdgesPending {
			out[store.ReplayOwedTrunk] = cp.NodeID
		}
		return out
	}
	for id, b := range cp.Parallel.Branches {
		if b != nil && !b.Completed && !b.EdgesPending {
			out[id] = b.CurrentNodeID
		}
	}
	return out
}

// execution is the grant rs runs under, nil without one.
func (rs *runState) execution() *correctionExecution {
	if rs == nil || rs.ctx == nil {
		return nil
	}
	return correctionExecutionFromContext(rs.ctx)
}

// beginNode notes that rs's node dispatches work outside the engine: a model
// or tool call, a subbot child, a review's companion or its merge.
func (rs *runState) beginNode() {
	if x := rs.execution(); x != nil {
		x.handover.mu.Lock()
		defer x.handover.mu.Unlock()
		if x.handover.underWay == nil {
			x.handover.underWay = map[*runState]bool{}
		}
		x.handover.underWay[rs] = true
		x.handover.strike(rs.owedScope())
	}
}

// endNode notes that the node rs dispatched has its result on record.
func (rs *runState) endNode() {
	if x := rs.execution(); x != nil {
		x.handover.mu.Lock()
		defer x.handover.mu.Unlock()
		delete(x.handover.underWay, rs)
	}
}

// standBranchAt notes that a branch stands at nodeID, whose finish is on record
// when finished: the join reads the node, and a hand-over or a sibling's pause
// takes the branch from there, whatever ends it. The join and the terminal nodes
// are none the branch runs: it is taken from the node that led there, its edges
// to choose, which for a fail node is the guard, as on the trunk
// (resumableFailAnchor).
func (e *Engine) standBranchAt(rs *runState, result *branchResult, nodeID, joinNodeID string, finished bool, parallel *parallelExecutionState) {
	x := rs.execution()
	var cursor *store.BranchCheckpoint
	if nodeID != joinNodeID && !ir.IsTerminalNode(e.workflow.Nodes[nodeID]) && (x != nil || e.mayPause()) {
		cursor = branchCheckpointFromState(rs, result, nodeID, false)
		cursor.EdgesPending = cursor.EdgesPending || finished
	}
	if x == nil {
		parallel.standAt(result.branchID, nodeID, cursor)
		return
	}
	x.handover.mu.Lock()
	defer x.handover.mu.Unlock()
	parallel.standAt(result.branchID, nodeID, cursor)
	if scope := rs.owedScope(); x.handover.owed[scope] != nodeID {
		x.handover.strike(scope)
	}
	if finished {
		delete(x.handover.underWay, rs)
	}
}

// mayPause reports whether a gate of the workflow pauses the run for a human.
// Without a grant, nothing else takes a branch from where it stands.
func (e *Engine) mayPause() bool {
	for id := range e.workflow.Nodes {
		if e.asksHuman(id) {
			return true
		}
	}
	return false
}

// standAt moves the trunk to nodeID. Nothing before it is under way or owed:
// neither the node it leaves nor a branch of a fan-out it joined.
func (rs *runState) standAt(nodeID string) {
	rs.at = nodeID
	if x := rs.execution(); x != nil {
		x.handover.mu.Lock()
		defer x.handover.mu.Unlock()
		clear(x.handover.underWay)
		if nodeID != x.handover.from && !x.handover.blind() {
			clear(x.handover.owed)
		}
	}
}

// keepStop keeps the checkpoint of a run state that stops: at the node the walk
// stands at, else at nodeID, the one it was to start from. It is built
// before the teardown, so it carries the budget the execution stopped with.
func (rs *runState) keepStop(nodeID string) {
	x := rs.execution()
	if x == nil {
		return
	}
	if rs.at != "" {
		nodeID = rs.at
	}
	cp := buildCheckpoint(rs, nodeID)
	x.handover.mu.Lock()
	var underWay []string
	for at := range x.handover.underWay {
		underWay = append(underWay, at.owedScope())
	}
	if rs.parallel != nil {
		cp.Parallel = rs.parallel.standing()
	}
	x.handover.mu.Unlock()
	x.handover.cp, x.handover.cut = cp, nil
	// Pending edges are those of a node that finished.
	if len(underWay) != 0 && !rs.edgesPending && (x.handover.undecided || !x.stillGranted(rs.ctx)) {
		at := replayedNodes(cp)
		x.handover.cut = make(map[string]string, len(underWay))
		for _, scope := range underWay {
			x.handover.cut[scope] = at[scope]
		}
	}
}

// stillGranted reports whether the run is this execution's yet: a node that
// ended by then ended on its own, and a cancel that comes later meets the
// teardown. A run that cannot be read is taken as cancelled.
func (x *correctionExecution) stillGranted(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
	defer cancel()
	_, r, err := store.ObserveRun(ctx, x.runs, x.authority.RunID)
	return err == nil && x.authority.Matches(r)
}

// handOverCheckpoint gives the run's record the checkpoint this entry's
// execution stopped on, when the publisher's cancel revoked its grant and
// nothing else happened to the run (store.CancelledCheckpointStore, which
// judges it): the next resume goes on from there, asking first when the cancel
// cut a node. It is the last act of Run and Resume, once nothing of the
// execution runs any more, and the one write of its run's record a revoked
// execution lands. A refusal leaves the run as the cancel did, its resume
// asking for consent to the replay since the last save.
func (e *Engine) handOverCheckpoint(ctx context.Context, err error) {
	x := correctionExecutionFromContext(ctx)
	if err == nil || x == nil || x.pausedTrunk() {
		return // a pause's own checkpoint stands: it holds the session its agent asked from
	}
	owed := map[string]string{}
	maps.Copy(owed, x.handover.owing())
	maps.Copy(owed, x.handover.cut)
	s := store.AsCancelledCheckpointStore(e.store)
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resumeParkWriteBudget)
	defer cancel()
	// Bound by its own read: an entry refused as it claims carries no binding.
	ctx, _, herr := store.ObserveRun(ctx, x.runs, x.authority.RunID)
	landed := false
	if herr == nil {
		landed, herr = s.HandOverCancelledCheckpoint(ctx, x.authority, x.handover.cp, owed)
	}
	if e.logger == nil {
		return
	}
	switch {
	case herr != nil:
		e.logger.Warn("runtime: run %s: the checkpoint of a cancelled execution could not be handed over — its resume asks for consent: %v", x.authority.RunID, herr)
	case landed:
		e.logger.Info("runtime: run %s: handed over the checkpoint the cancel stopped it on (nodes to run again: %d)", x.authority.RunID, len(owed))
	}
}

// saveFinishedNode checkpoints nodeID, whose output is recorded, before its
// edges are chosen. A save refused for the loss of the grant leaves those
// edges pending: the node finished, and a resume from here only crosses them.
func (e *Engine) saveFinishedNode(rs *runState, nodeID string) error {
	err := e.saveOwnedCheckpoint(rs.ctx, rs.runID, buildCheckpoint(rs, nodeID))
	if errors.Is(err, errCorrectionOwnershipLost) {
		rs.edgesPending = true
	}
	return err
}
