package runview

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/internal/enginefixture"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

const pendingEdgesViewBot = `schema s:
  go: bool
agent a:
  model: "m"
  output: s
agent b:
  model: "m"
agent fallback:
  model: "m"
workflow w:
  entry: a
  worktree: none
  sandbox: none
  a -> b when "outputs.a.go == true"
  a -> fallback
  b -> done
  fallback -> done
`

type goExecutor struct{}

func (goExecutor) Execute(context.Context, ir.Node, map[string]any) (map[string]any, error) {
	return map[string]any{"go": true}, nil
}

// expiring is a context that ends on its deadline when the test closes done.
type expiring struct {
	context.Context
	done chan struct{}
}

func (c expiring) Done() <-chan struct{} { return c.done }
func (c expiring) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// TestSnapshotKeepsANodeWhoseEdgesAStopLeft: a drain or the deadline lands
// while the edges of a finished node are chosen. The stop's run_failed names
// that node, which did not fail: the view shows it finished, before the resume
// and after it, since no node_started follows to clear a failure.
func TestSnapshotKeepsANodeWhoseEdgesAStopLeft(t *testing.T) {
	bg := context.Background()
	for name, start := range map[string]func() (context.Context, func()){
		"interrupt": func() (context.Context, func()) {
			ctx, cancel := context.WithCancelCause(bg)
			return ctx, func() { cancel(runtime.ErrRunInterrupted) }
		},
		"deadline": func() (context.Context, func()) {
			ctx := expiring{bg, make(chan struct{})}
			return ctx, func() { close(ctx.done) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			wf := enginefixture.CompileBotText(t, pendingEdgesViewBot)
			s := enginefixture.TmpStore(t)
			ctx, fire := start()
			if err := runtime.New(wf, s, goExecutor{}, runtime.WithOnNodeFinished(func(ctx context.Context, _, node string, _ map[string]any) {
				if node == "a" {
					fire()
					<-ctx.Done()
				}
			})).Run(ctx, "view", nil); err == nil {
				t.Fatal("the run was not stopped")
			}
			finished := func(want store.RunStatus, nodes ...string) {
				t.Helper()
				snap, err := BuildSnapshot(bg, s, "view")
				if err != nil {
					t.Fatal(err)
				}
				if snap.Run.Status != want || len(snap.Executions) != len(nodes) {
					t.Fatalf("run %s with %d executions, want %s with %v", snap.Run.Status, len(snap.Executions), want, nodes)
				}
				for i, e := range snap.Executions {
					if e.IRNodeID != nodes[i] || e.Status != ExecStatusFinished || e.Error != "" {
						t.Fatalf("FINISHED_NODE_SHOWN_FAILED: %s is %s (%q), want %s finished", e.IRNodeID, e.Status, e.Error, nodes[i])
					}
				}
			}
			finished(store.RunStatusFailedResumable, "a")
			if err := runtime.New(wf, s, goExecutor{}).Resume(bg, "view", nil); err != nil {
				t.Fatalf("resume: %v", err)
			}
			finished(store.RunStatusFinished, "a", "b", "done")
		})
	}
}
