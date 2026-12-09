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
// stating the same context unnormalized, or one beside no option, is born
// with its normalized form: the first execution normalizes the context it
// reconciles, and a launch sub-field must not move after the birth.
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
	for name, tc := range map[string]struct {
		e      *Engine
		edit   func(*store.ExecutionContext)
		policy store.ContextPolicy
	}{
		"beside the option": {e: e, edit: func(c *store.ExecutionContext) { c.Version = 0 }, policy: store.ContextPolicyReport},
		"no option": {
			e:      New(stampWorkflow(nil), s, newStubExecutor(), WithLogger(iterlog.Nop())),
			edit:   func(c *store.ExecutionContext) { c.Version, c.Policy = 0, "" },
			policy: store.ContextPolicyLegacy,
		},
	} {
		t.Run("unnormalized, "+name, func(t *testing.T) {
			stated := optionContext()
			tc.edit(stated)
			p, err := tc.e.LaunchPreimage(ctx, store.Run{ID: "unnormalized-context", ExecutionContext: stated})
			if err != nil {
				t.Fatalf("a launch stating the options' context, unnormalized: %v", err)
			}
			born, err := store.PersistLaunchBirth(ctx, newCountingRunStore(t), p)
			if err != nil {
				t.Fatal(err)
			}
			got := born.ExecutionContext
			if got == nil || got.Version != store.ExecutionContextVersion || got.Policy != tc.policy || got.RunStore != optionContext().RunStore || got.LaunchSurface != "test" {
				t.Fatalf("born context %+v, want the stated one normalized: version %d, policy %q", got, store.ExecutionContextVersion, tc.policy)
			}
			if stated.Version != 0 {
				t.Fatalf("the launch's own context reads version %d, want it left as stated", stated.Version)
			}
		})
	}
}

// TestLaunchPreimageKeepsAStatedBotOrigin: an engine with a file path in a
// git repository infers a bot origin from it. A launch stating its own
// origin is born with it, never refused on the inferred one; a launch
// stating none is born with the inferred origin. The inference is no option
// of the engine: on one engine reused, a launch stating none and then one
// stating its own origin are both built.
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

	reused := engine()
	if _, err := reused.LaunchPreimage(ctx, store.Run{ID: "reused-inferred"}); err != nil {
		t.Fatal(err)
	}
	p, err = reused.LaunchPreimage(ctx, store.Run{ID: "reused-stated", BotOrigin: stated})
	if err != nil {
		t.Fatalf("LaunchPreimage of a launch stating its origin, on an engine that built a launch stating none before: %v", err)
	}
	if born, err = store.PersistLaunchBirth(ctx, s, p); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(born.BotOrigin, stated) {
		t.Fatalf("born origin %+v on a reused engine, want the stated %+v", born.BotOrigin, stated)
	}
}
