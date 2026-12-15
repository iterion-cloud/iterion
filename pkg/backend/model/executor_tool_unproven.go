package model

import (
	"context"
	"slices"
	"sync"
)

// unprovenSandboxedCommands holds, per run, the nodes of this process whose
// sandboxed command has not proven its end yet: a tool node's command, or a
// claw agent node's in-container runner. Its exec client still runs, or the
// client has gone and the sweep of the command's session is still proving
// what the command left running, or the sweep ended without that proof and
// the run's executor has not closed. Such a command may still run in the
// container whatever its node's context says.
//
// It lives here, process-wide, because the run drain that reads it is
// process-wide too: a drain that ends a run while one of these commands is
// unproven cannot call the run interrupted, which a resume would re-execute.
var unprovenSandboxedCommands = struct {
	mu   sync.Mutex
	runs map[string]map[*unprovenCommand]struct{}
}{runs: map[string]map[*unprovenCommand]struct{}{}}

type unprovenCommand struct{ nodeID string }

// UnprovenSandboxedCommands returns, sorted, the IDs of the run's nodes whose
// sandboxed command this process has not proven ended: its exec runs, its
// sweep is still proving its end, or its sweep could not prove it and the
// run's executor has not closed (ADR-127). A node holding two such commands
// is named twice. Empty when the run holds none.
func UnprovenSandboxedCommands(runID string) []string {
	unprovenSandboxedCommands.mu.Lock()
	defer unprovenSandboxedCommands.mu.Unlock()
	cmds := unprovenSandboxedCommands.runs[runID]
	if len(cmds) == 0 {
		return nil
	}
	nodes := make([]string, 0, len(cmds))
	for c := range cmds {
		nodes = append(nodes, c.nodeID)
	}
	slices.Sort(nodes)
	return nodes
}

// beginUnprovenSandboxedCommand records a sandboxed command of the node as
// unproven until the returned func is called, once its end is settled. The
// run is the one ctx carries: the trunk's identity (RunIDFromContext) or, on
// a branch, which carries no identity, its template snapshot's run.id. A ctx
// that carries neither is an executor run outside an engine: no run a drain
// could record, and nothing is recorded.
func beginUnprovenSandboxedCommand(ctx context.Context, nodeID string) (settled func()) {
	runID := RunIDFromContext(ctx)
	if runID == "" {
		if td := TemplateDataFromContext(ctx); td != nil {
			runID = td.RunID
		}
	}
	if runID == "" {
		return func() {}
	}
	c := &unprovenCommand{nodeID: nodeID}
	unprovenSandboxedCommands.mu.Lock()
	cmds := unprovenSandboxedCommands.runs[runID]
	if cmds == nil {
		cmds = map[*unprovenCommand]struct{}{}
		unprovenSandboxedCommands.runs[runID] = cmds
	}
	cmds[c] = struct{}{}
	unprovenSandboxedCommands.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			unprovenSandboxedCommands.mu.Lock()
			defer unprovenSandboxedCommands.mu.Unlock()
			// The run's set outlives c: it is dropped only once empty.
			delete(cmds, c)
			if len(cmds) == 0 {
				delete(unprovenSandboxedCommands.runs, runID)
			}
		})
	}
}

// heldUnprovenCommands keeps the marks of the commands whose sweep ended
// without proving their end, until the executor closes. Between the node's
// return and its run's verdict the engine still has work to do — a fan-out
// waits for its siblings or their cancel grace — and a drain that ends the
// run meanwhile must read the command as unproven, not as interrupted.
// Every run host closes its executor once the engine has returned, its
// verdict recorded.
type heldUnprovenCommands struct {
	mu      sync.Mutex
	settled []func()
	closed  bool
}

// holdUntilClose keeps settled's mark until releaseAll. On a closed
// executor — a straggler branch past its run's end, whose verdict the engine
// has recorded as undecided — it is released at once.
func (h *heldUnprovenCommands) holdUntilClose(settled func()) {
	h.mu.Lock()
	if !h.closed {
		h.settled = append(h.settled, settled)
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	settled()
}

// releaseAll releases every held mark and every mark held later.
func (h *heldUnprovenCommands) releaseAll() {
	h.mu.Lock()
	held := h.settled
	h.settled = nil
	h.closed = true
	h.mu.Unlock()
	for _, settled := range held {
		settled()
	}
}
