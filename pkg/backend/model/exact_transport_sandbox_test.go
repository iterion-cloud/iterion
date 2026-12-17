package model

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
)

// The sandboxed witnesses of the exact transport (exact_transport_test.go
// holds the rest): the crossing writes under HOME and TMPDIR, which each
// test points at its own temp dirs (t.Setenv), so the file is serial
// (serialFamily).

// An Exact run's task crosses the sandbox in the exact task frame; the
// runner reads it, runs claw under the exact contract and announces it, and
// the launcher reads its result and its relayed events under it.
func TestExactRunKeepsTheFixtureThroughClawSandboxed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	for _, tc := range []struct {
		name   string
		values delegate.ValueContract
	}{{"exact", delegate.ExactValueContract()}, {"legacy", delegate.ValueContract{}}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var probe exactProbeHooks
			b := NewClawBackend(NewRegistry(), probe.hooks(), RetryPolicy{MaxAttempts: 1})
			res, err := b.Execute(context.Background(), delegate.Task{
				NodeID: "n", Model: "test/test-model", UserPrompt: "go",
				OutputSchema: json.RawMessage(exactFixtureSchema), WorkDir: dir,
				Values:  tc.values,
				Sandbox: &exactRunnerSandbox{mode: runnerOfThisTree, dir: dir},
			})
			if err != nil {
				t.Fatal(err)
			}
			received, err := os.ReadFile(filepath.Join(dir, exactDoubleProbeInput))
			if err != nil {
				t.Fatalf("the in-container probe never ran: %v", err)
			}
			if string(received) != exactFixtureToolInput {
				t.Fatalf("the in-container probe received %s, want the model's input %s byte for byte", received, exactFixtureToolInput)
			}
			relayed := probe.only(t)
			if !tc.values.Exact() {
				requireLegacyFixture(t, res.Output, "a legacy crossing's answer")
				return
			}
			requireExactFixture(t, res.Output, "the sandboxed answer")
			requireExactToolInput(t, relayed, "the relayed tool_started input")
			if !res.Values.Exact() {
				t.Fatalf("the crossing's result names the %s contract, want the runner's exact announcement", res.Values)
			}
		})
	}
}

// An image whose runner predates the exact task frame never runs an Exact
// run's task: it refuses the frame before any model call, and the launcher,
// reading no announcement, refuses the crossing typed and reads nothing it
// returned.
func TestExactRunOnAnImageWithoutTheFrameIsRefusedBeforeAnyEffect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	b := NewClawBackend(NewRegistry(), EventHooks{}, RetryPolicy{MaxAttempts: 1})
	res, err := b.Execute(context.Background(), delegate.Task{
		NodeID: "n", Model: "test/test-model", UserPrompt: "go",
		OutputSchema: json.RawMessage(exactFixtureSchema), WorkDir: dir,
		Values:  delegate.ExactValueContract(),
		Sandbox: &exactRunnerSandbox{mode: runnerPredatingTheFrame, dir: dir},
	})
	var unsupported *delegate.ErrCapabilityUnsupported
	if !errors.As(err, &unsupported) || !strings.HasPrefix(unsupported.Capability, delegate.CapabilityExactValues) {
		t.Fatalf("an image without the frame answered %v, want the typed refusal of %q", err, delegate.CapabilityExactValues)
	}
	if !strings.Contains(unsupported.Remedy, delegate.ExactTaskFrame) {
		t.Errorf("the refusal's remedy %q does not name the frame the image lacks", unsupported.Remedy)
	}
	if res.Output != nil {
		t.Errorf("the refused crossing returned output %v", res.Output)
	}
	if _, serr := os.Stat(filepath.Join(dir, exactDoubleRan)); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("the predating runner reached a model call (%v): the refusal came after an effect", serr)
	}

	// The same image serves a legacy task as it always has.
	res, err = b.Execute(context.Background(), delegate.Task{
		NodeID: "n", Model: "test/test-model", UserPrompt: "go",
		OutputSchema: json.RawMessage(exactFixtureSchema), WorkDir: dir,
		Sandbox: &exactRunnerSandbox{mode: runnerPredatingTheFrame, dir: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	requireLegacyFixture(t, res.Output, "the predating image's legacy answer")
}
