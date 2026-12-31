package runtime

import (
	"context"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// A run is SERVED by the route its gate keeps under its run's contract
// (ADR-181 P9c): the production executor over stand-in backends, so each
// node's dispatch really walks the chain its gate builds after the engine
// pushed the run's vars with their contract (pushExecutorVars).

// unavailableBackend stands for the node's own route as a legacy run's
// dispatch meets it: unavailable (delegate.ErrModelUnavailable, a default
// `on:` trigger), so the dispatch walks on to a `fallbacks:` route. An Exact
// run's task on claude_code is refused typed before it reaches it.
type unavailableBackend struct{}

func (unavailableBackend) Execute(context.Context, delegate.Task) (delegate.Result, error) {
	return delegate.Result{}, &delegate.ErrModelUnavailable{Provider: delegate.BackendClaudeCode, Model: "claude-opus-5"}
}

// carryingBackend stands for a backend that carries an Exact run's values
// (claw's two paths): it serves every task and counts them.
type carryingBackend struct {
	mu    sync.Mutex
	calls int
}

func (b *carryingBackend) Execute(context.Context, delegate.Task) (delegate.Result, error) {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	return delegate.Result{Output: map[string]any{"served": true}}, nil
}

func (*carryingBackend) CarriesExactValues() bool { return true }

// calls is how many tasks the backend was handed.
func (b *carryingBackend) Calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

// runRouteGateServed runs routeGateBot on s with n given as its `--var`
// text, through the production executor over stand-in backends: the node's
// own route answers (or, in an Exact run, is refused before it runs), and
// each `fallbacks:` route's backend serves and counts. It returns the run as
// stored and the two routes' backends, `at_most` (claw) then `past` (codex).
func runRouteGateServed(t *testing.T, s store.RunStore, runID string) (*store.Run, *carryingBackend, *carryingBackend) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	wf := enginefixture.CompileBotText(t, routeGateBot)
	atMost, past := &carryingBackend{}, &carryingBackend{}
	backends := delegate.NewRegistry()
	backends.Register(delegate.BackendClaudeCode, unavailableBackend{})
	backends.Register(delegate.BackendClaw, atMost)
	backends.Register(delegate.BackendCodex, past)
	exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(backends))
	ctx := context.Background()
	if err := New(wf, s, exec, numericContractOptions(t)...).Run(ctx, runID, map[string]any{"n": "9007199254740993"}); err != nil {
		t.Fatalf("the run %s: %v", runID, err)
	}
	_, run, err := store.ObserveRun(ctx, s, runID)
	if err != nil {
		t.Fatalf("read the run %s: %v", runID, err)
	}
	if run.Status != store.RunStatusFinished {
		t.Fatalf("fixture: the run %s ended %s, want finished: the node was served by no route", runID, run.Status)
	}
	return run, atMost, past
}

// A legacy run is served by `at_most` (claw): its vars read n's text as
// binary64 2^53, the engine pushes them under the legacy contract, and the
// node's dispatch keeps the route the gate holds there, as on main.
func TestALegacyRunIsServedByTheRouteItsGateKeepsInTheLegacyMode(t *testing.T) {
	run, atMost, past := runRouteGateServed(t, tmpStore(t), "route-gate-served-legacy")
	if run.FormatVersion > int(store.LegacyValueFormat) {
		t.Fatalf("fixture: run born format %d, want legacy", run.FormatVersion)
	}
	if atMost.Calls() != 1 || past.Calls() != 0 {
		t.Errorf("a legacy run's node was handed to `at_most` (claw) %d time(s) and to `past` (codex) %d time(s), want 1 and 0: binary64 reads 9007199254740993 as 2^53, so `at_most` holds", atMost.Calls(), past.Calls())
	}
}
