package runtime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
)

func TestExecutorDurationBoundsOnlyCorrection(t *testing.T) {
	for _, correction := range []bool{false, true} {
		t.Run(map[bool]string{false: "valid business call", true: "correction expiry"}[correction], func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("TMPDIR", t.TempDir())
			// Setup and the business call cannot spend the budget while the
			// runner is busy. Time advances when the correction blocks.
			synctest.Test(t, func(t *testing.T) {
				wf := validationWorkflow()
				node := wf.Nodes["my_agent"].(*ir.AgentNode)
				node.Backend = delegate.BackendClaudeCode
				wf.Schemas["MySchema"].Fields[0].EnumValues = []string{"pass"}
				calls := 0
				initialBounded := false
				var correctionErr error
				reg := delegate.NewRegistry()
				reg.Register(delegate.BackendClaudeCode, adverseBackendFunc(func(ctx context.Context, _ delegate.Task) (delegate.Result, error) {
					calls++
					_, bounded := ctx.Deadline()
					if calls == 1 {
						initialBounded = bounded
						verdict := "pass"
						if correction {
							verdict = "wrong"
						}
						return delegate.Result{Output: map[string]any{"summary": verdict, "score": 1}, Tokens: 1}, nil
					}
					if !bounded {
						return delegate.Result{}, errors.New("correction lacks deadline")
					}
					<-ctx.Done()
					correctionErr = ctx.Err()
					return delegate.Result{Tokens: 1}, ctx.Err()
				}))
				st := tmpStore(t)
				ctx := context.Background()
				if _, err := st.CreateRun(ctx, "duration", wf.Name, nil); err != nil {
					t.Fatal(err)
				}
				exec := model.NewClawExecutor(model.NewRegistry(), wf, model.WithBackendRegistry(reg), model.WithRetryPolicy(model.RetryPolicy{MaxAttempts: 1}))
				eng := New(wf, st, exec, WithLogger(iterlog.Nop()), WithWorkDir(t.TempDir()))
				const limit = 100 * time.Millisecond
				start := time.Now()
				rs := &runState{ctx: ctx, runID: "duration", budget: newSharedBudget(&ir.Budget{MaxDuration: limit.String()}, nil)}
				_, err := eng.executeWithResources(ctx, rs, node, nil)
				if initialBounded {
					t.Error("business call acquired correction deadline")
				}
				if correction {
					if elapsed := time.Since(start); elapsed != limit {
						t.Errorf("correction expired after %s of virtual time, want %s", elapsed, limit)
					}
					var rt *RuntimeError
					if calls != 2 || !errors.Is(correctionErr, context.DeadlineExceeded) || !errors.As(err, &rt) || rt.Code != ErrCodeBudgetExceeded {
						t.Fatalf("calls=%d correction=%v err=%v, want one correction stopped by its deadline and BUDGET_EXCEEDED", calls, correctionErr, err)
					}
				} else if calls != 1 || err != nil {
					t.Fatalf("calls=%d err=%v, want one successful business call", calls, err)
				}
			})
		})
	}
}
