package model

import (
	"context"
	"slices"
	"sync"
)

// unprovenToolCommands holds, per run, the tool nodes of this process whose
// sandboxed command has not proven its end yet: its exec client still runs,
// or the client has gone and the sweep of the command's session is still
// proving what the command left running. Such a command may still run in
// the container whatever its node's context says.
//
// It lives here, process-wide, because the run drain that reads it is
// process-wide too: a drain that ends a run while one of these commands is
// unproven cannot call the run interrupted, which a resume would re-execute.
var unprovenToolCommands = struct {
	mu   sync.Mutex
	runs map[string]map[*unprovenToolCommand]struct{}
}{runs: map[string]map[*unprovenToolCommand]struct{}{}}

type unprovenToolCommand struct{ nodeID string }

// UnprovenToolCommands returns, sorted, the IDs of the run's tool nodes whose
// sandboxed command this process has not proven ended: its exec runs, or its
// sweep is still proving its end (ADR-127). A node holding two such commands
// is named twice. Empty when the run holds none.
func UnprovenToolCommands(runID string) []string {
	unprovenToolCommands.mu.Lock()
	defer unprovenToolCommands.mu.Unlock()
	cmds := unprovenToolCommands.runs[runID]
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

// beginUnprovenToolCommand records a sandboxed command of the node as
// unproven until the returned func is called, once its end is settled. The
// run is the one ctx carries: the trunk's identity (RunIDFromContext) or, on
// a branch, which carries no identity, its template snapshot's run.id. A ctx
// that carries neither is an executor run outside an engine: no run a drain
// could record, and nothing is recorded.
func beginUnprovenToolCommand(ctx context.Context, nodeID string) (settled func()) {
	runID := RunIDFromContext(ctx)
	if runID == "" {
		if td := TemplateDataFromContext(ctx); td != nil {
			runID = td.RunID
		}
	}
	if runID == "" {
		return func() {}
	}
	c := &unprovenToolCommand{nodeID: nodeID}
	unprovenToolCommands.mu.Lock()
	cmds := unprovenToolCommands.runs[runID]
	if cmds == nil {
		cmds = map[*unprovenToolCommand]struct{}{}
		unprovenToolCommands.runs[runID] = cmds
	}
	cmds[c] = struct{}{}
	unprovenToolCommands.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			unprovenToolCommands.mu.Lock()
			defer unprovenToolCommands.mu.Unlock()
			// The run's set outlives c: it is dropped only once empty.
			delete(cmds, c)
			if len(cmds) == 0 {
				delete(unprovenToolCommands.runs, runID)
			}
		})
	}
}
