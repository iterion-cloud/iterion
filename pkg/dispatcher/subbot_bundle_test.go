package dispatcher

import (
	"context"
	"testing"

	"github.com/iterion-cloud/iterion/internal/subbottest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/runview"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestDispatchSubbotBundleResourceScope(t *testing.T) {
	for _, kind := range subbottest.BundleKinds() {
		t.Run(kind, func(t *testing.T) {
			f := subbottest.New(t, kind)
			t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
			r, err := NewEngineRunner(f.Parent, iterlog.Nop())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			ctx := context.Background()
			if err := r.Dispatch(ctx, DispatchSpec{RunID: "parent", WorkspacePath: f.Workspace, StoreDir: f.Store, Issue: &IssueRef{ID: "native:parent", Identifier: "parent", Title: "bundle scope"}}); err != nil {
				t.Fatal(err)
			}
			st, err := store.New(f.Store)
			if err != nil {
				t.Fatal(err)
			}
			f.Assert(t, ctx, st, "parent", runview.CompileBundleWorkflow, runview.SubbotChildBotIdentity)
		})
	}
}
