package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestARedeliveryDoesNotReplayAnApprovedCallOnAClaimedForce: a resume sent
// with --force dispatches an approved tool, its runner is lost, and the
// message comes back. The operator was never shown that call: the redelivery
// refuses to make it again, as it does for a resume sent without the flag.
func TestARedeliveryDoesNotReplayAnApprovedCallOnAClaimedForce(t *testing.T) {
	t.Setenv("ITERION_MODE", "local")
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprintf("force=%t", force), func(t *testing.T) {
			ctx := store.WithIdentity(context.Background(), "team-1", "u1")
			st, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			const id = "run-force"
			wf := &ir.Workflow{Name: "force_redelivered", Entry: "a",
				Nodes: map[string]ir.Node{
					"a":    &ir.AgentNode{BaseNode: ir.BaseNode{ID: "a"}, InteractionFields: ir.InteractionFields{Interaction: ir.InteractionHuman}},
					"done": &ir.DoneNode{BaseNode: ir.BaseNode{ID: "done"}},
				},
				Edges: []*ir.Edge{{From: "a", To: "done"}}}
			var calls atomic.Int32
			dispatched, release, stopped := make(chan error, 1), make(chan struct{}), make(chan struct{})
			x := execFunc(func(context.Context, ir.Node, map[string]any) (map[string]any, error) {
				switch calls.Add(1) {
				case 1:
					return nil, &model.ErrNeedsInteraction{NodeID: "a", Questions: map[string]any{"approval": "approve?"}, SessionID: "s", Backend: delegate.BackendClaw, PermissionInput: json.RawMessage(`{"tool":"bash"}`)}
				case 2:
					r, err := st.LoadRun(ctx, id)
					if err == nil && r.ToolApprovalClaim == nil {
						err = errors.New("no approval claim")
					}
					if err == nil {
						var won bool
						if won, err = store.AsToolApprovalSpender(st).SpendToolApproval(ctx, id, *r.ToolApprovalClaim); err == nil && !won {
							err = errors.New("the approval was not spent")
						}
					}
					dispatched <- err
					<-release // its runner is lost with the approved call in flight
					return nil, errors.New("lost")
				}
				return map[string]any{}, nil
			})
			work := t.TempDir()
			engine := func(opts ...runtime.EngineOption) *runtime.Engine {
				return runtime.New(wf, st, x, append([]runtime.EngineOption{runtime.WithLogger(iterlog.Nop()), runtime.WithWorkDir(work), runtime.WithSandboxOverride("none")}, opts...)...)
			}
			if err := engine().Run(ctx, id, nil); !errors.Is(err, runtime.ErrRunPaused) {
				t.Fatalf("Run: %v", err)
			}
			if err := st.UpdateRunStatus(ctx, id, store.RunStatusQueued, ""); err != nil {
				t.Fatal(err)
			}
			msg := &queue.RunMessage{RunID: id, TenantID: "team-1", OwnerID: "u1", PublishedAtRFC: time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano),
				Resume: &queue.ResumeSpec{Force: force, Answers: map[string]any{delegate.AskUserQuestionKey: "yes"}, PriorStatus: store.RunStatusPausedWaitingHuman}}
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop()}, lockLivenessOverride: true}
			deliver := func() error {
				if err := r.spendResumeIntent(ctx, msg, iterlog.Nop()); err != nil {
					return err
				}
				return engine(deliveryResumeOptions(msg.Resume, func() {})...).ResumeWithHostInputs(ctx, id, msg.Resume.Answers, nil)
			}
			go func() {
				defer close(stopped)
				if err := deliver(); calls.Load() < 2 {
					dispatched <- fmt.Errorf("the first delivery ended before the call: %w", err)
				}
			}()
			t.Cleanup(func() { close(release); <-stopped })
			select {
			case err := <-dispatched:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Minute):
				t.Fatal("the approved call was not dispatched")
			}
			doc, err := st.LoadRun(ctx, id)
			if err != nil || doc.UnresolvedToolApproval == "" || doc.Status != store.RunStatusRunning {
				t.Fatalf("not an undecided dispatch: %v %+v", err, doc)
			}
			if out := r.adoptRunningUnderLock(ctx, msg, doc, &fakeDelivery{delivered: 2}, doc.UpdatedAt.Add(10*time.Minute)); !out.proceed {
				t.Fatalf("not adopted: %+v", out)
			}
			if err := deliver(); !runtime.IsAmbiguousEffect(err) || calls.Load() != 2 {
				t.Fatalf("REPLAYED_WITHOUT_CONSENT: err=%v, a called %d times; want AMBIGUOUS_EFFECT and no call", err, calls.Load())
			}
		})
	}
}
