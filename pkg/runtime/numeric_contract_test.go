package runtime

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// numericContractBot carries one launch number through every place the
// engine handles a value: a var read from its text, a compute, a branch on
// the number (start -> above when it is past 2^53), a loop, a sub-bot child
// round trip, a human pause whose answer holds a number, and the resume
// that rebuilds the vars and reads the checkpoint back. 9007199254740993 is
// 2^53+1: binary64 holds it as 9007199254740992, so a reading that widens
// it takes the `below` edge.
const numericContractBot = `vars:
  big: json

schema num:
  n: json

schema gated:
  ok: bool
  m: json

schema settled:
  n: json
  m: json
  v: json
  above: bool

agent above:
  model: "m"
  input: num
  output: num

agent below:
  model: "m"
  input: num
  output: num

compute start:
  output: num
  expr:
    n: "vars.big"

compute spin:
  input: num
  output: num
  expr:
    n: "input.n"

subbot child:
  source: "child.bot"
  with {
    n: "{{outputs.spin.n}}"
  }
  output: num

human gate:
  interaction: human
  output: gated

compute finish:
  input: num
  output: settled
  expr:
    n: "input.n"
    m: "outputs.gate.m"
    v: "vars.big"
    above: "input.n > 9007199254740992 && outputs.gate.m > 9007199254740992"

workflow w:
  worktree: none
  sandbox: none
  entry: start
  start -> above when "n > 9007199254740992" with { n: "{{outputs.start.n}}" }
  start -> below else with { n: "{{outputs.start.n}}" }
  above -> spin with { n: "{{outputs.above.n}}" }
  below -> spin with { n: "{{outputs.below.n}}" }
  spin -> spin as again(2) with { n: "{{outputs.spin.n}}" }
  spin -> child
  child -> gate
  gate -> finish with { n: "{{outputs.child.n}}" }
  finish -> done
`

// numericContractChildBot echoes the number its parent hands it through a
// var of its own.
const numericContractChildBot = `vars:
  n: json

schema num:
  n: json

compute echo:
  output: num
  expr:
    n: "vars.n"

workflow c:
  worktree: none
  sandbox: none
  entry: echo
  echo -> done
`

// numericContractLaunch is the launch's text of the number, as `--var
// big=9007199254740993` states it, and numericContractAnswers the human
// gate's answers, as `iterion resume --answer` states them. Each run gets
// maps of its own: the engine coerces answers in place.
func numericContractLaunch() map[string]any { return map[string]any{"big": "9007199254740993"} }

func numericContractAnswers() map[string]any {
	return map[string]any{"ok": "true", "m": "9007199254740993"}
}

// numericContractTrace is what one run of numericContractBot showed: the
// input each agent was handed, the branch it took, the outputs each node
// finished with, the checkpoint the pause left in the store, and the
// child's own finished outputs. Engines fire their callbacks from branch
// goroutines, so every write holds mu.
type numericContractTrace struct {
	mu         sync.Mutex
	agentInput map[string]map[string]any
	finished   map[string]map[string]any
	child      map[string]any
	paused     *store.Run
}

func (tr *numericContractTrace) recordAgent(nodeID string, in map[string]any) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.agentInput[nodeID] = in
}

func (tr *numericContractTrace) recordFinished(_ context.Context, _, nodeID string, out map[string]any) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.finished[nodeID] = out
}

// runNumericContract launches numericContractBot on s, which births it in
// the format its policy reads, pauses it at its human gate, then resumes it
// to its end with a fresh engine, as a later process does. opts are the
// engine options every engine of the run, the child's included, is built
// with.
func runNumericContract(t *testing.T, s store.RunStore, runID string, opts []EngineOption) *numericContractTrace {
	t.Helper()
	ctx := context.Background()
	wf := enginefixture.CompileBotText(t, numericContractBot)
	childWf := enginefixture.CompileBotText(t, numericContractChildBot)
	tr := &numericContractTrace{agentInput: map[string]map[string]any{}, finished: map[string]map[string]any{}}
	exec := newStubExecutor()
	for _, id := range []string{"above", "below"} {
		exec.on(id, func(in map[string]any) (map[string]any, error) {
			tr.recordAgent(id, in)
			return map[string]any{"n": in["n"]}, nil
		})
	}
	runner := func(ctx context.Context, req SubbotRequest) (map[string]any, error) {
		out, err := runChild(ctx, s, exec, childWf, req, opts)
		tr.mu.Lock()
		defer tr.mu.Unlock()
		tr.child = out
		return out, err
	}
	engineOpts := append(slices.Clone(opts), WithSubbotRunner(runner), WithOnNodeFinished(tr.recordFinished))
	if err := New(wf, s, exec, engineOpts...).Run(ctx, runID, numericContractLaunch()); !errors.Is(err, ErrRunPaused) {
		t.Fatalf("the launch of %s = %v, want a pause at its human gate", runID, err)
	}
	// The resume enters as a host's does, through the read door: its bound
	// context is the one a protocol-1 run is read under.
	bound, paused, err := store.ObserveRun(ctx, s, runID)
	if err != nil {
		t.Fatalf("read the paused run: %v", err)
	}
	tr.paused = paused
	if err := New(wf, s, exec, engineOpts...).Resume(bound, runID, numericContractAnswers()); err != nil {
		t.Fatalf("the resume of %s: %v", runID, err)
	}
	return tr
}

// runChild runs childWf as the child a sub-bot node asked for, born from its own
// launch preimage as a launcher's child is, and returns its last node's output.
func runChild(ctx context.Context, s store.RunStore, exec NodeExecutor, childWf *ir.Workflow, req SubbotRequest, opts []EngineOption) (map[string]any, error) {
	childID := req.ParentRunID + "-child"
	var mu sync.Mutex
	var last map[string]any
	childOpts := append(slices.Clone(opts),
		WithParentRunID(req.ParentRunID),
		WithParentNodeID(req.NodeID),
		WithOnNodeFinished(func(_ context.Context, _, _ string, out map[string]any) {
			mu.Lock()
			defer mu.Unlock()
			last = out
		}),
	)
	launch, err := LaunchPreimageOf(ctx, childWf, s, store.Run{ID: childID, ParentRunID: req.ParentRunID, Inputs: req.Vars, Status: store.RunStatusRunning}, childOpts...)
	if err != nil {
		return nil, fmt.Errorf("child launch preimage: %w", err)
	}
	inv, err := store.PrepareRunInvocation(model.WithoutOutputCorrectionOwnership(model.WithExecutionUsageCollector(ctx, nil)), s, store.LaunchBirthInvocation{Preimage: launch})
	if err != nil {
		return nil, fmt.Errorf("child birth: %w", err)
	}
	if err := New(childWf, s, exec, childOpts...).RunPrepared(inv.Context, childID, req.Vars, inv); err != nil {
		return nil, fmt.Errorf("child run: %w", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return last, nil
}

// numericContractOptions is the option set of every engine of the run: a
// scratch work directory, no sandbox, no logger noise.
func numericContractOptions(t *testing.T) []EngineOption {
	t.Helper()
	return []EngineOption{WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()), WithSandboxOverride("none")}
}

// TestLegacyRunKeepsItsNumericReading is the legacy half of the runtime
// numeric contract (ADR-181 P9): a run born legacy (format 1) reads its
// numbers as it always has. Its json var decodes through encoding/json, so
// 2^53+1 reaches the run as binary64 9007199254740992, the branch on it
// takes `below`, and the answer and the resume read the same float. The
// test pins that reading: the contract changes nothing for a legacy run.
func TestLegacyRunKeepsItsNumericReading(t *testing.T) {
	s := tmpStore(t)
	tr := runNumericContract(t, s, "numeric-legacy", numericContractOptions(t))
	if tr.paused.FormatVersion > int(store.LegacyValueFormat) {
		t.Fatalf("fixture: run born format %d, want legacy", tr.paused.FormatVersion)
	}
	const widened = float64(9007199254740992)
	if _, ok := tr.agentInput["above"]; ok {
		t.Fatalf("the legacy run took the edge `above`, want `below` (binary64 reads 2^53+1 as 2^53)")
	}
	if got := tr.agentInput["below"]["n"]; got != widened {
		t.Fatalf("below's input n = %T(%v), want float64 %v", got, got, widened)
	}
	if got := tr.child["n"]; got != widened {
		t.Fatalf("the child returned n = %T(%v), want float64 %v", got, got, widened)
	}
	if got := tr.paused.Checkpoint.Outputs["child"]["n"]; got != widened {
		t.Fatalf("the paused checkpoint holds child.n = %T(%v), want float64 %v", got, got, widened)
	}
	want := map[string]any{"n": widened, "m": widened, "v": widened, "above": false}
	for k, w := range want {
		if got := tr.finished["finish"][k]; got != w {
			t.Errorf("finish.%s = %T(%v), want %T(%v)", k, got, got, w, w)
		}
	}
}
