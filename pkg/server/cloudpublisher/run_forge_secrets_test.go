package cloudpublisher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	iterlog "github.com/SocialGouv/iterion/pkg/log"
	"github.com/SocialGouv/iterion/pkg/runview"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// admitRunForgeSecrets installs a vetter that admits every secret, for the
// tests whose subject is not the vetting.
func admitRunForgeSecrets(p *Publisher) *Publisher {
	p.SetRunForgeSecretsVetter(func(context.Context, RunForgeSecretsRequest) ([]string, error) { return nil, nil })
	return p
}

// countingRunSecrets counts the bundles sealed into it.
type countingRunSecrets struct {
	*secrets.MemoryRunSecretsStore
	mu   sync.Mutex
	puts int
}

func (c *countingRunSecrets) Put(ctx context.Context, rec secrets.RunSecretsRecord) error {
	c.mu.Lock()
	c.puts++
	c.mu.Unlock()
	return c.MemoryRunSecretsStore.Put(ctx, rec)
}

func (c *countingRunSecrets) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.puts
}

// A run whose forge credential the vetter refuses is refused before
// anything is sealed: no bundle is stored, no clone credential is bound, no
// message is published, and the refusal keeps its identity. The vetter is
// asked about the resolved secret with its record, its value and the run's
// repository and lane.
func TestARunWhoseForgeSecretIsRefusedSealsAndPublishesNothing(t *testing.T) {
	f := newCloneLaunchFixture(t)
	counting := &countingRunSecrets{MemoryRunSecretsStore: f.runSecrets}
	f.p.runSecrets = counting
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://github.com", "https://api.github.com"))
	var got []RunForgeSecretsRequest
	f.p.SetRunForgeSecretsVetter(func(_ context.Context, req RunForgeSecretsRequest) ([]string, error) {
		got = append(got, req)
		return nil, fmt.Errorf("%w: a GitHub personal token", ErrRunForgeCredentialRefused)
	})
	err := f.launch(t, "https://github.com/acme/widgets.git", "github")
	if !errors.Is(err, ErrRunForgeCredentialRefused) {
		t.Fatalf("SubmitLaunch = %v, want ErrRunForgeCredentialRefused", err)
	}
	if n := counting.count(); n != 0 {
		t.Fatalf("a refused launch sealed %d bundle(s)", n)
	}
	if len(f.requests) != 0 {
		t.Fatalf("a refused launch bound its clone credential %d time(s)", len(f.requests))
	}
	if n := f.publishedCount(); n != 0 {
		t.Fatalf("a refused launch published %d message(s)", n)
	}
	if len(got) != 1 {
		t.Fatalf("the vetter was asked %d time(s), want 1", len(got))
	}
	req := got[0]
	if req.TenantID != "team" || req.RunID != "run-clone" || req.RepoURL != "https://github.com/acme/widgets.git" || req.ForgeProvider != "github" {
		t.Fatalf("vetter request = {tenant %q run %q repo %q provider %q}", req.TenantID, req.RunID, req.RepoURL, req.ForgeProvider)
	}
	if len(req.Secrets) != 1 || req.Secrets[0].Name != "forge_token" || req.Secrets[0].SecretID != f.secretID || req.Secrets[0].Value != cloneFixtureToken {
		t.Fatalf("vetter secrets = %d entries (first name %q), want forge_token from the resolved record with its value", len(req.Secrets), firstName(req.Secrets))
	}
}

// A publisher without a vetter refuses a run that resolved a workflow
// secret, naming the missing vetter, and seals nothing.
func TestALaunchWithoutARunForgeSecretsVetterIsRefused(t *testing.T) {
	f := newCloneLaunchFixture(t)
	counting := &countingRunSecrets{MemoryRunSecretsStore: f.runSecrets}
	f.p.runSecrets = counting
	f.p.forgeSecretVetter.Store(nil)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
	err := f.launch(t, "https://gitlab.com/acme/widgets.git", "gitlab")
	if err == nil || !strings.Contains(err.Error(), "no forge secret vetter") {
		t.Fatalf("SubmitLaunch = %v, want the missing-vetter refusal", err)
	}
	if n := counting.count(); n != 0 {
		t.Fatalf("a refused launch sealed %d bundle(s)", n)
	}
	if n := f.publishedCount(); n != 0 {
		t.Fatalf("a refused launch published %d message(s)", n)
	}
}

// A vetter's warning is logged against the run, and the run launches.
func TestARunForgeSecretWarningIsLoggedAndTheRunLaunches(t *testing.T) {
	f := newCloneLaunchFixture(t)
	var buf bytes.Buffer
	f.p.logger = iterlog.New(iterlog.LevelInfo, &buf)
	f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
	f.p.SetRunForgeSecretsVetter(func(context.Context, RunForgeSecretsRequest) ([]string, error) {
		return []string{"secret forge_token: flagged-gitlab-oauth"}, nil
	})
	if err := f.launch(t, "https://gitlab.com/acme/widgets.git", "gitlab"); err != nil {
		t.Fatalf("SubmitLaunch with a flagged credential: %v", err)
	}
	if n := f.publishedCount(); n != 1 {
		t.Fatalf("published %d message(s), want 1", n)
	}
	if !strings.Contains(buf.String(), "run run-clone: secret forge_token: flagged-gitlab-oauth") {
		t.Fatalf("the flag was not logged against the run; log:\n%s", buf.String())
	}
}

func firstName(s []RunForgeSecret) string {
	if len(s) == 0 {
		return ""
	}
	return s[0].Name
}

// The vetter is told whether a model drives the launched workflow (a node a
// model drives may hold a shell) and the tier each secret resolved at: an
// agent node makes the request model-driven, a tool-only workflow does not.
func TestTheRunForgeSecretsVetterIsToldWhetherAModelDrivesTheWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		node  ir.Node
		model bool
	}{
		{"an agent node", &ir.AgentNode{BaseNode: ir.BaseNode{ID: "agent"}}, true},
		{"a tool node only", &ir.ToolNode{BaseNode: ir.BaseNode{ID: "tool"}}, false},
	} {
		f := newCloneLaunchFixture(t)
		f.p.SetCloneCredentialBinder(f.recordingBinder("https://gitlab.com"))
		var got []RunForgeSecretsRequest
		f.p.SetRunForgeSecretsVetter(func(_ context.Context, req RunForgeSecretsRequest) ([]string, error) {
			got = append(got, req)
			return nil, ErrRunForgeCredentialRefused
		})
		wf := &ir.Workflow{Name: "review", Secrets: map[string]*ir.Secret{"forge_token": {}},
			Nodes: map[string]ir.Node{tc.node.NodeID(): tc.node}}
		_, err := f.p.SubmitLaunch(store.WithIdentity(context.Background(), "team", "webhook:user"), "run-clone", runview.LaunchSpec{
			FilePath: "review.bot", Source: "workflow review:\n  start -> done\n",
			RepoURL: "https://gitlab.com/acme/widgets.git", RepoRef: "main", BotID: "review-pr", CloneForgeProvider: "gitlab",
		}, wf, &runview.CompiledSource{Hash: "hash"})
		if !errors.Is(err, ErrRunForgeCredentialRefused) || len(got) != 1 {
			t.Fatalf("%s: SubmitLaunch = %v after %d vetter call(s), want the vetter's refusal after one", tc.name, err, len(got))
		}
		if got[0].ModelDriven != tc.model {
			t.Fatalf("%s: vetter request ModelDriven = %v, want %v", tc.name, got[0].ModelDriven, tc.model)
		}
		if len(got[0].Secrets) != 1 || got[0].Secrets[0].Scope != "team" {
			t.Fatalf("%s: vetter secrets = %+v, want forge_token resolved at team tier", tc.name, got[0].Secrets)
		}
	}
}
