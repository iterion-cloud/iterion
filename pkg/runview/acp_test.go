package runview

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"github.com/iterion-cloud/iterion/pkg/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestBuildExecutor_ACPBindingsBelongToOneRun(t *testing.T) {
	var calls atomic.Int32
	p := acptest.Provider(t, func(api.CreateMessageRequest) string { calls.Add(1); return `{"text":"selected"}` })
	if bindACPProviders(model.NewRegistry(), []acp.TurnProvider{*p, *p}, nil) == nil || bindACPProviders(model.NewRegistry(), []acp.TurnProvider{{Model: "test-model"}}, nil) == nil {
		t.Fatal("duplicate or incomplete ACP binding admitted")
	}
	for _, bound := range []bool{true, false} {
		wf := ir.Compile(parsertest.Parse("acp.bot", `prompt p:
  Check.
agent work:
  backend: claw
  model: "acp/test-model"
  system: p
  user: p
  tools: []
workflow w:
  entry: work
  worktree: none
  work -> done
`).File)
		if wf.HasErrors() {
			t.Fatal(wf.Diagnostics)
		}
		root := t.TempDir()
		runs, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		spec := preparedExecutorFixture(t, ExecutorSpec{RunID: "acp", Workflow: wf.Workflow, Store: runs, StoreDir: root, WorkDir: t.TempDir()})
		if bound {
			spec.ACPProviders = []acp.TurnProvider{*p}
		}
		exec, err := BuildExecutor(spec)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = exec.Close() })
		out, err := exec.Execute(spec.Ctx, wf.Workflow.Nodes["work"], nil)
		if bound && (err != nil || out["text"] != "selected") {
			t.Fatalf("bound: %v", err)
		}
		var unsupported *delegate.ErrCapabilityUnsupported
		if !bound && !errors.As(err, &unsupported) {
			t.Fatalf("unbound: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("provider calls=%d", calls.Load())
		}
	}
}

func TestACPResolverOnceAcrossModels(t *testing.T) {
	t.Parallel()
	p := acptest.Provider(t, func(api.CreateMessageRequest) string {
		t.Error("registry lookup launched an agent")
		return ""
	})
	q := *p
	q.Model = "second-model"
	var calls atomic.Int32
	reg := model.NewRegistry()
	if err := bindACPProviders(reg, nil, func() ([]acp.TurnProvider, error) {
		calls.Add(1)
		return []acp.TurnProvider{*p, q}, nil
	}); err != nil || calls.Load() != 0 {
		t.Fatalf("registration: calls=%d err=%v", calls.Load(), err)
	}
	var wg sync.WaitGroup
	for _, id := range []string{p.Model, q.Model} {
		wg.Go(func() {
			client, err := reg.Resolve("acp/" + id)
			got, ok := client.(*acp.TurnProvider)
			if err != nil || !ok || got.Model != id {
				t.Errorf("lookup %q: client=%T err=%v", id, client, err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("resolved this run %d times", calls.Load())
	}
}

func TestACPInvalidHostBindingNeverPublishesAPrefix(t *testing.T) {
	t.Parallel()
	p := acptest.Provider(t, func(api.CreateMessageRequest) string { return "" })
	reg := model.NewRegistry()
	if err := bindACPProviders(reg, nil, func() ([]acp.TurnProvider, error) {
		return []acp.TurnProvider{*p, *p}, nil
	}); err != nil {
		t.Fatal(err)
	}
	var unsupported *delegate.ErrCapabilityUnsupported
	if _, err := reg.Resolve("acp/" + p.Model); !errors.As(err, &unsupported) {
		t.Fatalf("duplicate host binding: %v", err)
	}
}
