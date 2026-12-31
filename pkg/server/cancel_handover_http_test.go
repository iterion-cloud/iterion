package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// handOverExecutor runs every node through run, under an execution grant.
type handOverExecutor struct{ run func(node string) error }

func (handOverExecutor) ExecutionAccountingVersion() int { return model.ExecutionAccountingProtocol }

func (x handOverExecutor) Execute(_ context.Context, n ir.Node, _ map[string]any) (map[string]any, error) {
	return map[string]any{}, x.run(n.NodeID())
}

// TestAHandedOverCancelAsksOnlyForTheNodeItCut cancels a run over HTTP, in the
// middle of b or as a finishes. Once its engine has stopped, the resume route
// takes a plain resume, or asks for b alone, and the message it publishes goes
// on from there.
func TestAHandedOverCancelAsksOnlyForTheNodeItCut(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  bool
		want []string
	}{{"during b", true, []string{"a", "b", "b"}}, {"as a finishes", false, []string{"a", "b"}}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCancelReplay(t, nil)
			wf, hash, err := runview.CompileWorkflowFromSource(h.path, cancelReplaySource, "", store.RunTrustDefault)
			if err != nil {
				t.Fatal(err)
			}
			h.id = "run-handed-over"
			ctx, signal := context.WithCancelCause(context.Background())
			defer signal(nil)
			if _, err := h.st.CreateRun(ctx, h.id, "w", nil); err != nil {
				t.Fatal(err)
			}
			r := h.load(t)
			r.FilePath, r.WorkflowSource, r.WorkflowHash, r.Status = h.path, cancelReplaySource, hash, store.RunStatusQueued
			if err := h.st.SaveRun(ctx, r); err != nil {
				t.Fatal(err)
			}
			cancel := sync.OnceFunc(func() {
				if code, body := h.post(t, "cancel", "", h.srv.handleCancelRun); code != http.StatusAccepted || !h.load(t).CancelledActiveExecution {
					t.Errorf("cancel: %d %v; want a live execution revoked", code, body)
				}
				signal(runtime.ErrRunCancelled) // what the cancel subject does to the runner
			})
			var ran []string
			engine := func(opts ...runtime.EngineOption) *runtime.Engine {
				return runtime.New(wf, h.st, handOverExecutor{func(node string) error {
					if ran = append(ran, node); tc.cut && node == "b" {
						cancel()
						return context.Cause(ctx)
					}
					return nil
				}}, append(opts, runtime.WithWorkflowHash(hash), runtime.WithWorkDir(t.TempDir()))...)
			}
			err = engine(runtime.WithOnNodeFinished(func(_ context.Context, _, node string, _ map[string]any) {
				if !tc.cut && node == "a" {
					cancel()
				}
			})).Run(ctx, h.id, nil)
			if err == nil || h.load(t).Status != store.RunStatusCancelled {
				t.Fatalf("cancelled run: %v, status %s", err, h.load(t).Status)
			}
			code, body := h.resume(t, `{}`)
			if tc.cut {
				if message, _ := body["error"].(string); code != http.StatusBadRequest || body["error_code"] != ambiguousEffectErrorCode || !strings.Contains(message, `node "b"`) {
					t.Fatalf("CUT_NODE_UNASKED: %d %v; want the consent for b", code, body)
				}
				code, body = h.resume(t, `{"force":true}`)
			}
			if code != http.StatusAccepted || len(h.published) != 1 || h.published[0].Resume.Force != tc.cut {
				t.Fatalf("CONSENT_ASKED: %d %v published=%d; want the resume taken", code, body, len(h.published))
			}
			tc.cut = false
			if err := engine(runtime.WithForceResume(h.published[0].Resume.Force)).Resume(context.Background(), h.id, nil); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ran, tc.want) || h.load(t).Status != store.RunStatusFinished {
				t.Fatalf("FINISHED_NODE_REPLAYED: ran %v, want %v; status %s", ran, tc.want, h.load(t).Status)
			}
		})
	}
}
