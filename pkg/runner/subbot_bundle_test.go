package runner

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestPodSubbotBundleResourceScope(t *testing.T) {
	for _, kind := range subbottest.BundleKinds() {
		t.Run(kind, func(t *testing.T) {
			f := subbottest.New(t, kind)
			r, st := subbotTestRunner(t)
			wf, hash, b, err := runview.CompileWorkflowPath(f.Parent, "", store.RunTrustDefault)
			if err != nil {
				t.Fatal(err)
			}
			msg := &queue.RunMessage{RunID: "parent"}
			ex := model.NewClawExecutor(model.NewRegistry(), wf, model.WithWorkDir(f.Workspace))
			defer func() { _ = ex.Close() }()
			eng := runtime.New(wf, st, ex, runtime.WithFilePath(f.Parent), runtime.WithWorkflowHash(hash), runtime.WithBundle(b), runtime.WithWorkDir(f.Workspace), runtime.WithSandboxOverride("none"), runtime.WithSubbotRunner(r.subbotRunnerFor(msg, filepath.Dir(f.Parent), f.Workspace, iterlog.Nop())))
			ctx := context.Background()
			if err := eng.Run(ctx, msg.RunID, nil); err != nil {
				t.Fatal(err)
			}
			f.Assert(t, ctx, st, msg.RunID, runview.CompileBundleWorkflow, runview.SubbotChildBotIdentity)
		})
	}
}
