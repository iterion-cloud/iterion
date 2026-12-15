//go:build linux

package model

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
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
			if got := UnprovenSandboxedCommands(runID); !slices.Equal(got, []string{"swept"}) {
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
					if len(UnprovenSandboxedCommands(runID)) == 0 {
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
			if got := UnprovenSandboxedCommands(runID); got != nil {
				t.Fatalf("a returned node left unproven commands %v", got)
			}
		})
	}
}

// A sandboxed command whose sweep ended without proving its end stays
// unproven past its node's return, until the run's executor closes: the
// engine records the undecided effect only later — a fan-out waits for its
// siblings or their cancel grace — and a drain in between must not call the
// run interrupted. A sweep that proved the end releases the command at once,
// and a closed executor, whose engine has returned, holds nothing.
func TestSandboxedToolCommandWithAnUndecidedEndStaysUnprovenUntilClose(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		sweepFails  bool
		budget      time.Duration
		closedFirst bool
		heldAfter   bool
	}{
		{"the sweep failed", true, 200 * time.Millisecond, false, true},
		{"the sweep finished", false, toolSweepBudget, false, false},
		{"the sweep failed on a closed executor", true, 200 * time.Millisecond, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			requireSetsid(t)
			dir := t.TempDir()
			heart := filepath.Join(dir, "heartbeat")
			e := newTestClawExecutor(NewRegistry(), &ir.Workflow{}, WithWorkDir(dir))
			e.sweepBudget = tc.budget
			e.SetSandbox(&execClientRun{client: "lost", dir: dir, running: heart, sweepFails: tc.sweepFails})
			if tc.closedFirst {
				if err := e.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
			}
			runID := "undecided-" + strings.ReplaceAll(tc.name, " ", "-")
			// A short heartbeat: when the sweep fails nothing stops it, and it
			// ends on its own before the temp dir goes.
			_, err := e.Execute(WithRunID(context.Background(), runID), &ir.ToolNode{
				BaseNode: ir.BaseNode{ID: "gate"},
				Command:  `i=0; while [ "$i" -lt 15 ]; do printf 't\n' >> ` + shellQuoteForTest(heart) + `; i=$((i+1)); sleep 0.1; done`,
			}, map[string]any{})
			var unknown *sandbox.ExecStatusUnknownError
			if !errors.As(err, &unknown) || unknown.AmbiguousEffect() != tc.sweepFails {
				t.Fatalf("scenario broken: want an unknown end, ambiguous = %v: %v", tc.sweepFails, err)
			}
			got := UnprovenSandboxedCommands(runID)
			if tc.heldAfter && !slices.Equal(got, []string{"gate"}) {
				t.Fatalf("a returned node whose sweep did not prove its command's end: unproven nodes %v, want [gate] until the executor closes", got)
			}
			if !tc.heldAfter && got != nil {
				t.Fatalf("a returned node left unproven commands %v", got)
			}
			if err := e.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if got := UnprovenSandboxedCommands(runID); got != nil {
				t.Fatalf("a closed executor left unproven commands %v", got)
			}
			waitHeartbeatStill(t, heart)
		})
	}
}
