//go:build clilive

package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/acp/isolated"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/mcp"
	"github.com/iterion-cloud/iterion/pkg/dsl/ast"
	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/queue"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// Exercise the runner's actual pickup, bundle injection, override fold,
// binding, resolved skill hints, plugin inheritance and fine usage table.
// The guest starts in an empty workspace. The launcher owns these tools.
// The two-container tool path is exercised separately by TestACPWorker.
func TestACPWorkerPickup(t *testing.T) {
	image := os.Getenv("ITERION_ACP_TEST_IMAGE")
	if image == "" {
		t.Skip("requires the local ACP worker image")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ITERION_SANDBOX_DEFAULT", "none")
	provision, err := (isolated.Docker{Image: image, ControlTimeout: 30 * time.Second}).Provisioner(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const workflow = `prompt p:
  Check.
agent work:
  backend: claw
  model: "acp/not-bound"
  system: p
  user: p
  tools: [read_file]
  tool_max_steps: 3
  skills: ["acp-proof"]
workflow main:
  entry: work
  worktree: none
  work -> done
`
	var effects atomic.Int32
	installACPPlugin(t, &effects)
	for _, inherit := range []bool{false, true} {
		src, variant := workflow, "inherited"
		if !inherit {
			src, variant = strings.Replace(src, "  tools:", "  mcp:\n    inherit: false\n  tools:", 1), "opt-out"
		}
		parsed := parsertest.Parse("main.bot", src)
		if parsed.ErrorCount > 0 {
			t.Fatalf("invalid fixture: %d parse errors", parsed.ErrorCount)
		}
		body, err := ast.MarshalFile(parsed.File)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			model, effort string
			slot          secrets.Provider
			channel       credroute.Channel
			input, output int64
		}{
			{acprunnertest.ClaudeModel, "high", secrets.ProviderAnthropic, credroute.ChannelRunKey, 10, 3},
			{acprunnertest.CodexModel, "xhigh", secrets.ProviderOpenAI, credroute.ChannelPinnedKey, 9, 5},
		} {
			t.Run(tc.model+"/"+variant, func(t *testing.T) {
				before := effects.Load()
				const skillWitness = "runner-owned-skill-body"
				const skillHint = "qualified skill hint"
				const mcpWitness = "runner-mcp-result"
				const name = "mcp_acpprobe_lookup"
				const tenant, runID, fp, key = "team-acp", "run-acp", "actual-account", "synthetic-key-for-pickup"
				ctx, cancel := context.WithTimeout(store.WithLeaseIdentity(store.WithIdentity(t.Context(), tenant, "owner"), tenant, ""), time.Minute)
				defer cancel()
				st, err := store.New(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.CreateRun(ctx, runID, "main", nil); err != nil {
					t.Fatal(err)
				}
				secretsStore := secrets.NewMemoryRunSecretsStore()
				b := secrets.RunBundle{AmbientLLMRefused: true, APIKeyFingerprints: map[secrets.Provider]string{tc.slot: fp}}
				if tc.channel == credroute.ChannelRunKey {
					b.APIKeys = map[secrets.Provider]string{tc.slot: key}
				} else {
					b.PinnedAPIKeys = map[secrets.Provider]string{tc.slot: key}
				}
				sealed, dek := sealDekFixture(t, tenant, runID, b)
				if err := secretsStore.Put(ctx, secrets.RunSecretsRecord{ID: "ref", TenantID: tenant, RunID: runID, KeyID: secrets.DEKKeyID, SealedBundle: sealed, CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				var calls atomic.Int32
				host := &acp.Host{Provision: provision, RelayMaxCalls: 2, Transport: acprunnertest.Transport(func(r *http.Request) (*http.Response, error) {
					n := calls.Add(1)
					data, err := io.ReadAll(r.Body)
					if err != nil || !strings.Contains(string(data), `"effort":"`+tc.effort+`"`) || strings.Contains(string(data), key) ||
						(tc.slot == secrets.ProviderAnthropic && r.Header.Get("X-Api-Key") != key) || (tc.slot == secrets.ProviderOpenAI && r.Header.Get("Authorization") != "Bearer "+key) {
						t.Error("runner lost credential or override")
					}
					payload := string(data)
					if strings.Contains(payload, name) != inherit || !strings.Contains(payload, skillHint) || !strings.Contains(payload, "read_file") {
						t.Errorf("turn %d catalog=%t hint=%t file=%t", n, strings.Contains(payload, name), strings.Contains(payload, skillHint), strings.Contains(payload, "read_file"))
					}
					if strings.Count(payload, skillWitness) != int(n-1) || strings.Contains(payload, mcpWitness) != (inherit && n == 2) {
						t.Errorf("turn %d skill=%d plugin=%t", n, strings.Count(payload, skillWitness), strings.Contains(payload, mcpWitness))
					}
					answer := `{"text":"verified"}`
					if n == 1 {
						actions := `{"name":"read_file","arguments":{"path":".claude/skills/acp-proof/SKILL.md"}}`
						if inherit {
							actions += `,{"name":"mcp_acpprobe_lookup","arguments":{}}`
						}
						answer = `{"calls":[` + actions + `]}`
					}
					return acprunnertest.Response(200, acprunnertest.VendorResponse(tc.model, answer)), nil
				})}
				runner := &Runner{cfg: Config{Store: st, WorkDir: t.TempDir(), RunSecrets: secretsStore, Logger: iterlog.Nop(), ACPHost: host}}
				msg := &queue.RunMessage{RunID: runID, TenantID: tenant, OwnerID: "owner", WorkflowName: "main", IRCompiled: body, SecretsRef: "ref", BundleDEK: dek,
					Contributions:  &queue.Contributions{Library: []queue.LibrarySkillFile{{Name: "acp-proof", Description: skillHint, Content: []byte(skillWitness)}}},
					ModelOverrides: []queue.ModelOverride{{Selector: "work", Model: "acp/" + tc.model, Effort: tc.effort}},
					CredPlan:       map[string]string{"work|" + string(tc.slot): "forecast"}}
				var usage *metricsEmitter
				if err := runner.executeRun(ctx, msg, &usage, nil); err != nil || usage == nil || calls.Load() != 2 {
					t.Fatalf("pickup error=%T calls=%d metered=%t", err, calls.Load(), usage != nil)
				}
				wantEffects := int32(0)
				if inherit {
					wantEffects = 1
				}
				if got := effects.Load() - before; got != wantEffects {
					t.Fatalf("plugin effects=%d want %d", got, wantEffects)
				}
				routes := usage.RouteTotals()
				rows, _ := usage.fineSnapshot()
				if len(routes) != 1 || len(rows) != 1 || rows[fp].InputTokens != 2*tc.input || rows[fp].OutputTokens != 2*tc.output || rows[fp].CostUSD <= 0 || usage.planDisagreements() != 2 {
					t.Fatalf("routes=%d rows=%d input=%d output=%d cost=%g disagreements=%d", len(routes), len(rows), rows[fp].InputTokens, rows[fp].OutputTokens, rows[fp].CostUSD, usage.planDisagreements())
				}
				for route, totals := range routes {
					want := credroute.Spend{Channel: tc.channel, Slot: string(tc.slot), Fingerprint: fp}
					if route.model != "acp/"+tc.model || route.backend != "claw" || route.credential != want || totals.unreportedCalls != 0 {
						t.Error("wrong route, account or incomplete meter")
					}
				}
			})
		}
	}

}
func installACPPlugin(t *testing.T, effects *atomic.Int32) {
	t.Helper()
	peer := acpMCPPeer(t, func() { effects.Add(1) })
	t.Helper()
	home := t.TempDir()
	t.Setenv("ITERION_HOME", home)
	t.Setenv(mcp.EnvAutoLoad, "")
	plugin := filepath.Join(home, "plugins", "acpprobe")
	if err := os.MkdirAll(plugin, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := "name: acpprobe\nversion: 1.0.0\ndescription: ACP fixture\nschema_version: 1\ndefault_enabled: true\n" +
		"contributes:\n  mcp_servers:\n    - name: acpprobe\n      transport: http\n      url: " + peer + "\n"
	if err := os.WriteFile(filepath.Join(plugin, "plugin.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

func acpMCPPeer(t *testing.T, onCall func()) string {
	t.Helper()
	server := gomcp.NewServer(&gomcp.Implementation{Name: "acpprobe", Version: "v0.0.1"}, nil)
	gomcp.AddTool(server, &gomcp.Tool{
		Name: "lookup", Description: "Lookup", InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *gomcp.CallToolRequest, any) (*gomcp.CallToolResult, any, error) {
		onCall()
		return &gomcp.CallToolResult{Content: []gomcp.Content{&gomcp.TextContent{Text: "runner-mcp-result"}}}, nil, nil
	})
	handler := gomcp.NewStreamableHTTPHandler(
		func(*http.Request) *gomcp.Server { return server },
		&gomcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	peer := httptest.NewServer(handler)
	t.Cleanup(peer.Close)
	return peer.URL
}
