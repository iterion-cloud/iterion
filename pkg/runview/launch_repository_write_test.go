package runview

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// gitPushCapturingPublisher records the push allowance a launch was
// published with.
type gitPushCapturingPublisher struct {
	trustCapturingPublisher
	mu       sync.Mutex
	launched bool
	gitPush  *store.RunGitPush
}

func (p *gitPushCapturingPublisher) SubmitLaunch(_ context.Context, _ string, spec LaunchSpec, _ *ir.Workflow, _ *CompiledSource) (LaunchSubmission, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.launched = true
	if spec.GitPush != nil {
		gp := *spec.GitPush
		p.gitPush = &gp
	}
	return LaunchSubmission{QueuePosition: 1}, nil
}

// launchPublishedGitPush launches a one-workflow bot whose workflow block
// carries worktreeLine (empty: no `worktree:` field) under the given spec
// fields, and returns the allowance the publisher received.
func launchPublishedGitPush(t *testing.T, worktreeLine string, gp *store.RunGitPush, trust, admitted store.RunTrust) *store.RunGitPush {
	t.Helper()
	dir := t.TempDir()
	src := "\nworkflow repo_write:\n  entry: done\n"
	if worktreeLine != "" {
		src += "  " + worktreeLine + "\n"
	}
	botPath := filepath.Join(dir, "repo_write.bot")
	if err := os.WriteFile(botPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	pub := &gitPushCapturingPublisher{}
	svc, err := NewService(dir, WithLogger(iterlog.Nop()), WithLaunchPublisher(pub))
	if err != nil {
		t.Fatal(err)
	}
	var sent *store.RunGitPush
	if gp != nil {
		c := *gp
		sent = &c
	}
	spec := LaunchSpec{FilePath: botPath, GitPush: sent, Trust: trust, Admitted: &GateAdmission{Trust: admitted}}
	if _, err := svc.Launch(context.Background(), spec); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if !pub.launched {
		t.Fatal("the launch was not published")
	}
	if gp != nil && *sent != *gp {
		t.Fatalf("the caller's allowance was mutated: %+v, sent %+v", *sent, *gp)
	}
	return pub.gitPush
}

// A trusted run of a workflow that declares `worktree: auto` commits in
// stride and its runner banks those commits host-side, so its stored
// allowance gains RepositoryWrite, read off the workflow the launch
// compiled. The auto default of an unset field, `worktree: none`, an
// untrusted run and a launch without
// a repository (no allowance) do not.
func TestLaunch_AWorkflowDeclaringWorktreeAutoWritesTheRepository(t *testing.T) {
	none := &store.RunGitPush{Mode: "none", DefaultBranch: "main"}
	trusted, fork := store.RunTrustDefault, store.RunTrustFork
	for _, c := range []struct {
		name      string
		worktree  string
		gp        *store.RunGitPush
		trust     store.RunTrust
		admitted  store.RunTrust
		wantWrite bool
		wantNil   bool
	}{
		{name: "declares auto, trusted", worktree: "worktree: auto", gp: none, trust: trusted, admitted: trusted, wantWrite: true},
		{name: "no worktree field", worktree: "", gp: none, trust: trusted, admitted: trusted},
		{name: "declares none", worktree: "worktree: none", gp: none, trust: trusted, admitted: trusted},
		{name: "declares auto, untrusted run", worktree: "worktree: auto", gp: none, trust: fork, admitted: fork},
		{name: "declares auto, no repository", worktree: "worktree: auto", gp: nil, trust: trusted, admitted: trusted, wantNil: true},
		{name: "manifest write kept without a worktree", worktree: "", gp: &store.RunGitPush{Mode: "none", RepositoryWrite: true}, trust: trusted, admitted: trusted, wantWrite: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := launchPublishedGitPush(t, c.worktree, c.gp, c.trust, c.admitted)
			if c.wantNil {
				if got != nil {
					t.Fatalf("published allowance = %+v, want none for a launch without a repository", *got)
				}
				return
			}
			if got == nil {
				t.Fatal("published no allowance")
			}
			if got.RepositoryWrite != c.wantWrite {
				t.Errorf("published RepositoryWrite = %v, want %v (allowance %+v)", got.RepositoryWrite, c.wantWrite, *got)
			}
			want := *c.gp
			want.RepositoryWrite = c.wantWrite
			if *got != want {
				t.Errorf("published allowance = %+v, want %+v: only RepositoryWrite may change", *got, want)
			}
		})
	}
}
