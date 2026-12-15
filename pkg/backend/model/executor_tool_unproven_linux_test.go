//go:build linux

package model

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
)

// A sandboxed command is unproven, under the run its node's context names,
// from its start until its end is settled — after a cancel, until its sweep
// has ended — so that a drain ending the run meanwhile does not call it
// interrupted (runview's markDrained). A branch's context names its run by
// its template snapshot alone: it carries no run identity.
func TestSandboxedToolCommandIsUnprovenUntilItsSweepEnds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ctx  func(context.Context, string) context.Context
	}{
		{"trunk", WithRunID},
		{"branch", func(ctx context.Context, runID string) context.Context {
			return WithTemplateData(ctx, &TemplateData{RunID: runID})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireSetsid(t)
			dir := t.TempDir()
			heart := filepath.Join(dir, "heartbeat")
			e := newTestClawExecutor(NewRegistry(), &ir.Workflow{}, WithWorkDir(dir))
			// The sweep's program runs at once; its exec ends sweepDelay
			// after its start, which follows the cancel.
			const sweepDelay = 5 * time.Second
			e.sweepBudgetOnCancel = time.Second
			e.SetSandbox(&execClientRun{client: "waits", dir: dir, running: heart, sweepDelay: sweepDelay})
			runID := "unproven-" + tc.name
			ctx, cancel := context.WithCancel(tc.ctx(context.Background(), runID))
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := e.Execute(ctx, &ir.ToolNode{BaseNode: ir.BaseNode{ID: "swept"}, Command: grandchildRecipe(heart)}, map[string]any{})
				done <- err
			}()
			waitForHeartbeat(t, heart)
			if got := UnprovenToolCommands(runID); !slices.Equal(got, []string{"swept"}) {
				t.Fatalf("a running sandboxed command of run %s: unproven nodes %v, want [swept]", runID, got)
			}
			cancel()
			cancelled := time.Now()
			var settledAt time.Time
			returned := false
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			ceiling := time.NewTimer(cancelReturnCeiling)
			defer ceiling.Stop()
			for settledAt.IsZero() {
				select {
				case <-done:
					// settled() runs before Execute returns: a return the
					// ticker did not see first settled the command too.
					returned = true
					settledAt = time.Now()
				case <-tick.C:
					if len(UnprovenToolCommands(runID)) == 0 {
						settledAt = time.Now()
					}
				case <-ceiling.C:
					t.Fatalf("the command stayed unproven %s past its cancel", cancelReturnCeiling)
				}
			}
			if early := settledAt.Sub(cancelled); early < sweepDelay {
				t.Fatalf("the command was settled %s after its cancel, before its sweep of at least %s ended", early, sweepDelay)
			}
			if !returned {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("Execute did not return within 10s of its command's settling")
				}
			}
			if got := UnprovenToolCommands(runID); got != nil {
				t.Fatalf("a returned node left unproven commands %v", got)
			}
		})
	}
}
