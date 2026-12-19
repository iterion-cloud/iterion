package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	"github.com/iterion-cloud/iterion/pkg/internal/acptest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Rebuild the executor from a fresh pod's configuration. The same run ID
// must see that pod's provider. A different tenant, or a pod with no
// bindings, must never inherit a previous executor's launchers.
func TestRunnerACPProvidersPerDelivery(t *testing.T) {
	root := t.TempDir()
	var prompts atomic.Int32
	for _, tc := range []struct {
		name, run, tenant, reply string
		resume, configured       bool
	}{
		{"launch", "run-a", "team-a", "first", false, true},
		{"replacement", "run-a", "team-a", "second", true, true},
		{"unserved tenant", "run-b", "team-b", "", false, true},
		{"unconfigured replacement", "run-a", "team-a", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.New(root)
			if err != nil {
				t.Fatal(err)
			}
			r := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), Logger: iterlog.Nop()}}
			msg := &queue.RunMessage{RunID: tc.run, TenantID: tc.tenant, WorkflowName: "wf"}
			if tc.resume {
				msg.Resume = &queue.ResumeSpec{}
			}
			ctx := preparedRunnerFixture(t, store.WithTenant(t.Context(), tc.tenant), r, tc.run)
			ctx = store.WithLeaseIdentity(ctx, tc.tenant, "")
			resolutions := 0
			if tc.configured {
				r.cfg.ACPProvidersFor = func(tenantID, runID string) ([]acp.TurnProvider, error) {
					resolutions++
					if tenantID != tc.tenant || runID != tc.run {
						t.Error("wrong run or tenant given to ACP resolver")
						return nil, nil
					}
					if tenantID != "team-a" {
						return nil, nil
					}
					p := acptest.Provider(t, func(api.CreateMessageRequest) string {
						prompts.Add(1)
						return `{"text":"` + tc.reply + `"}`
					})
					return []acp.TurnProvider{*p}, nil
				}
			}
			wf := runnerACPWorkflow(t)
			before := prompts.Load()
			exec, _, err := r.buildExecutor(ctx, msg, wf, t.TempDir(), iterlog.Nop(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeExecutor(exec)
			if resolutions != 0 || prompts.Load() != before {
				t.Fatalf("build: resolutions=%d prompts=%d", resolutions, prompts.Load()-before)
			}
			// The registry must retain only the verified identifiers.
			msg.TenantID, msg.RunID = "changed", "changed"
			out, err := exec.Execute(ctx, wf.Nodes["work"], nil)
			if tc.configured && resolutions != 1 {
				t.Fatalf("resolutions=%d, want one", resolutions)
			}
			if tc.reply == "" {
				var unsupported *delegate.ErrCapabilityUnsupported
				if !errors.As(err, &unsupported) || prompts.Load() != before {
					t.Fatalf("unbound model: prompts=%d err=%v", prompts.Load()-before, err)
				}
			} else if err != nil || out["text"] != tc.reply || prompts.Load() != before+1 {
				t.Fatalf("bound model: prompts=%d err=%v", prompts.Load()-before, err)
			}
		})
	}
}

func TestRunnerACPRequiresAdmittedTenant(t *testing.T) {
	const tenant = "team-a"
	for _, tc := range []struct {
		name, stored, message, scope, lease string
	}{
		{"missing record tenant", "", tenant, tenant, tenant},
		{"missing message tenant", tenant, "", tenant, tenant},
		{"missing context tenant", tenant, tenant, "", tenant},
		{"missing lease tenant", tenant, tenant, tenant, ""},
		{"all absent", "", "", "", ""},
		{"blank", " ", " ", " ", " "},
		{"record mismatch", "other", tenant, tenant, tenant},
		{"message mismatch", tenant, "other", tenant, tenant},
		{"scope mismatch", tenant, tenant, "other", tenant},
		{"lease mismatch", tenant, tenant, tenant, "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop(), ACPProvidersFor: func(string, string) ([]acp.TurnProvider, error) {
				t.Error("resolver called without a verified tenant")
				return nil, nil
			}}}
			msg := &queue.RunMessage{RunID: "run", TenantID: tc.message, Resume: &queue.ResumeSpec{}}
			preparedRunnerFixture(t, store.WithTenant(t.Context(), tc.stored), r, msg.RunID)
			ctx := preparedRunnerFixture(t, store.WithTenant(t.Context(), tc.scope), r, msg.RunID)
			ctx = store.WithLeaseIdentity(ctx, tc.lease, "")
			wf := runnerACPWorkflow(t)
			exec, _, err := r.buildExecutor(ctx, msg, wf, t.TempDir(), iterlog.Nop(), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeExecutor(exec)
			_, err = exec.Execute(ctx, wf.Nodes["work"], nil)
			var unsupported *delegate.ErrCapabilityUnsupported
			if !errors.As(err, &unsupported) || unsupported.Backend != "acp" {
				t.Fatalf("unverified ACP identity: %v", err)
			}
		})
	}
}

func runnerACPWorkflow(t *testing.T) *ir.Workflow {
	t.Helper()
	wf := ir.Compile(parsertest.Parse("acp.bot", `prompt p:
  Check.
agent work:
  backend: claw
  model: "acp/test-model"
  system: p
  user: p
  tools: []
workflow wf:
  entry: work
  worktree: none
  work -> done
`).File)
	if wf.HasErrors() {
		t.Fatal(wf.Diagnostics)
	}
	return wf.Workflow
}

// A runner can host workflows with no ACP node at all. Their own tools
// must still work when this pod's ACP configuration is unavailable.
func TestRunnerACPResolverFailureIsLocalToACP(t *testing.T) {
	const detail = "private-resolver-detail"
	for _, tc := range []struct {
		name                       string
		acpNode, admitted, invalid bool
	}{
		{"ordinary tool", false, true, false},
		{"ordinary tool without ACP identity", false, false, false},
		{"resolver unavailable", true, true, false},
		{"invalid provider", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			r := &Runner{cfg: Config{Store: st, Logger: iterlog.Nop(), ACPProvidersFor: func(string, string) ([]acp.TurnProvider, error) {
				calls++
				if tc.invalid {
					return []acp.TurnProvider{{Model: detail}}, nil
				}
				return nil, errors.New(detail)
			}}}
			msg := &queue.RunMessage{RunID: "run", TenantID: "team"}
			ctx := preparedRunnerFixture(t, store.WithTenant(t.Context(), msg.TenantID), r, msg.RunID)
			if tc.admitted {
				ctx = store.WithLeaseIdentity(ctx, msg.TenantID, "")
			}
			dir := t.TempDir()
			wf := &ir.Workflow{Name: "wf", Nodes: map[string]ir.Node{
				"work": &ir.ToolNode{BaseNode: ir.BaseNode{ID: "work"}, Command: "read_file"},
			}}
			if tc.acpNode {
				wf = runnerACPWorkflow(t)
			} else if err := os.WriteFile(filepath.Join(dir, "note"), []byte("read locally"), 0o600); err != nil {
				t.Fatal(err)
			}
			exec, _, err := r.buildExecutor(ctx, msg, wf, dir, iterlog.Nop(), nil, nil)
			if err != nil || calls != 0 {
				t.Fatalf("build consulted the ACP resolver: calls=%d err=%v", calls, err)
			}
			defer closeExecutor(exec)
			out, err := exec.Execute(ctx, wf.Nodes["work"], map[string]any{"path": "note"})
			if !tc.acpNode {
				if calls != 0 || err != nil || out["result"] != "read locally" {
					t.Fatalf("ordinary tool: calls=%d err=%v", calls, err)
				}
				return
			}
			var unsupported *delegate.ErrCapabilityUnsupported
			if calls != 1 || !errors.As(err, &unsupported) || unsupported.Backend != "acp" || strings.Contains(err.Error(), detail) {
				t.Fatal("ACP resolution should fail privately on the first ACP dispatch")
			}
		})
	}
}
