package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/iterion-cloud/iterion/internal/gittest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// optionContext is the execution context the engine's options state in
// TestLaunchPreimageRefusesAnExecutionContextItsOptionsContradict, written
// normalized.
func optionContext() *store.ExecutionContext {
	return &store.ExecutionContext{
		Version:       store.ExecutionContextVersion,
		Policy:        store.ContextPolicyReport,
		RunStore:      store.ContextRef{ID: "runs", Kind: "filesystem"},
		Workspace:     store.WorkspaceContext{Mode: store.WorkspaceInherited},
		LaunchSurface: "test",
	}
}

// TestLaunchPreimageRefusesAnExecutionContextItsOptionsContradict: the stamp
// keeps the execution context a run carries, so a launch stating one beside
// an engine option stating another would be born with the launch's and the
// option dropped. The preimage refuses it, naming the first differing
// sub-field, a launch sub-field or the execution one (Workspace). A launch
// stating the same context, unnormalized, is carried.
func TestLaunchPreimageRefusesAnExecutionContextItsOptionsContradict(t *testing.T) {
	ctx := context.Background()
	s := newCountingRunStore(t)
	e := New(stampWorkflow(nil), s, newStubExecutor(), WithLogger(iterlog.Nop()), WithExecutionContext(optionContext()))
	for name, tc := range map[string]struct {
		edit   func(*store.ExecutionContext)
		field  string
		launch bool
	}{
		"run store":      {edit: func(c *store.ExecutionContext) { c.RunStore = store.ContextRef{ID: "other", Kind: "mongo"} }, field: "ExecutionContext.RunStore", launch: true},
		"launch surface": {edit: func(c *store.ExecutionContext) { c.LaunchSurface = "launcher" }, field: "ExecutionContext.LaunchSurface", launch: true},
		"workspace":      {edit: func(c *store.ExecutionContext) { c.Workspace.Mode = store.WorkspaceIsolated }, field: "ExecutionContext.Workspace"},
	} {
		t.Run(name, func(t *testing.T) {
			stated := optionContext()
			tc.edit(stated)
			_, err := e.LaunchPreimage(ctx, store.Run{ID: "context", ExecutionContext: stated})
			var refusal *LaunchContradictionError
			if !errors.As(err, &refusal) || !refusal.Preimage || refusal.Field != tc.field || refusal.Launch != tc.launch {
				t.Fatalf("LaunchPreimage = %v, want the preimage's refusal naming %s (launch %v)", err, tc.field, tc.launch)
			}
		})
	}
	same := optionContext()
	same.Version = 0
	p, err := e.LaunchPreimage(ctx, store.Run{ID: "same-context", ExecutionContext: same})
	if err != nil {
		t.Fatalf("a launch stating the options' context, unnormalized: %v", err)
	}
	born, err := store.PersistLaunchBirth(ctx, s, p)
	if err != nil {
		t.Fatal(err)
	}
	if born.ExecutionContext == nil || born.ExecutionContext.RunStore != optionContext().RunStore || born.ExecutionContext.LaunchSurface != "test" {
		t.Fatalf("born context %+v, want the stated one", born.ExecutionContext)
	}
}

// TestLaunchPreimageKeepsAStatedBotOrigin: an engine with a file path in a
// git repository infers a bot origin from it. A launch stating its own
// origin is born with it, never refused on the inferred one; a launch
// stating none is born with the inferred origin.
func TestLaunchPreimageKeepsAStatedBotOrigin(t *testing.T) {
	repo := initRepoForGitChokepoint(t)
	file := filepath.Join(repo, "main.bot")
	if err := os.WriteFile(file, []byte("workflow stamp_launch:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "--", "main.bot")
	gittest.Run(t, repo, "commit", "-qm", "bot")
	head := gittest.Run(t, repo, "rev-parse", "HEAD")
	ctx := context.Background()
	s := newCountingRunStore(t)
	engine := func() *Engine {
		return New(stampWorkflow(nil), s, newStubExecutor(), WithLogger(iterlog.Nop()), WithFilePath(file))
	}

	stated := &store.BotOrigin{Kind: "git", RepoRoot: "/launcher/checkout", Commit: "c0ffee", WorkflowPath: "main.bot", Package: "main.bot"}
	p, err := engine().LaunchPreimage(ctx, store.Run{ID: "stated-origin", BotOrigin: stated})
	if err != nil {
		t.Fatalf("LaunchPreimage of a launch stating its origin, on an engine inferring another: %v", err)
	}
	born, err := store.PersistLaunchBirth(ctx, s, p)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(born.BotOrigin, stated) {
		t.Fatalf("born origin %+v, want the stated %+v", born.BotOrigin, stated)
	}

	p, err = engine().LaunchPreimage(ctx, store.Run{ID: "inferred-origin"})
	if err != nil {
		t.Fatal(err)
	}
	if born, err = store.PersistLaunchBirth(ctx, s, p); err != nil {
		t.Fatal(err)
	}
	if born.BotOrigin == nil || born.BotOrigin.Commit != head {
		t.Fatalf("born origin %+v, want the one inferred at commit %s", born.BotOrigin, head)
	}
}
