//go:build clilive

package mongo

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/acp/isolated"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The first process and its container are gone when the next lease holder
// reads the durable checkpoint. Only the scripted ACP peer is in process.
func TestACPIsolatedResume(t *testing.T) {
	place := &acpPlacement{runner: acprunnertest.NewIsolatedRunner}
	t.Run("filesystem", func(t *testing.T) {
		root := t.TempDir()
		first, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		next, err := store.New(root)
		if err != nil {
			t.Fatal(err)
		}
		testACPResume(t, store.WithIdentity(t.Context(), "acp-tenant", "operator"), first, next, nil, place)
	})
	t.Run("mongo-jetstream", func(t *testing.T) {
		testACPLeaseHandoff(t, true, place)
	})
}

// Exercise the real pairs against a local scripted upstream. The assertions
// are the same ones the ordinary two-service conformance suite makes.
func TestACPIsolatedCLIHandoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bind    func(acp.Provision) acp.TurnProvider
		receipt acp.Receipt
	}{
		{"CLAUDE", acp.ClaudeProvider, acp.Receipt{Model: acprunnertest.ClaudeModel, Input: 10, Output: 3}},
		{"CODEX", acp.CodexProvider, acp.Receipt{Model: acprunnertest.CodexModel, Input: 9, Output: 5, CacheRead: 2, Thinking: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "ITERION_ACP_" + tc.name
			node, adapter, cli := acprunnertest.Binaries(t, os.Getenv(prefix+"_ADAPTER"), os.Getenv(prefix+"_CLI"))
			var released atomic.Int32
			testACPLeaseHandoff(t, true, &acpPlacement{
				runner:  acprunnertest.NewIsolatedRunner,
				receipt: tc.receipt,
				cli: func(decide func(api.CreateMessageRequest) string) *acp.TurnProvider {
					p := tc.bind(acptest.ScriptedProvision(t, node, adapter, cli, tc.receipt, &released, func(input acp.ModelInput, _ int32) string {
						req, ok := acpEmbeddedTurn(input)
						if !ok {
							t.Error("expected a single workflow transcript in the native request")
							return `{"text":"invalid transcript"}`
						}
						return decide(req)
					}))
					return &p
				},
			})
			if released.Load() != 4 {
				t.Errorf("released %d CLI processes, want four", released.Load())
			}
		})
	}
}

// Both Messages and Responses carry the iterion request as user text.
// Inspect only the fixture's JSON rather than matching words in a prompt.
func acpEmbeddedTurn(input acp.ModelInput) (api.CreateMessageRequest, bool) {
	var messages []struct {
		Role    string
		Content []struct{ Text string }
	}
	var req api.CreateMessageRequest
	if json.Unmarshal(input.Messages, &messages) != nil {
		return req, false
	}
	var found int
	for _, msg := range messages {
		if msg.Role != "user" {
			continue
		}
		for _, part := range msg.Content {
			var candidate api.CreateMessageRequest
			if json.Unmarshal([]byte(part.Text), &candidate) == nil && len(candidate.Messages) > 0 && len(candidate.Tools) > 0 {
				req = candidate
				found++
			}
		}
	}
	return req, found == 1
}

// TestACPWorkerHandoff exercises the sealed funding arm, a separate
// networkless pair for every prompt, and the real tool runner on each side
// of JetStream lease expiry. The HTTP transport is the only model double.
func TestACPWorkerHandoff(t *testing.T) {
	image := os.Getenv("ITERION_ACP_TEST_IMAGE")
	if image == "" {
		t.Skip("requires the local ACP worker image")
	}
	d := isolated.Docker{Image: image, ControlTimeout: 30 * time.Second}
	testFundedACPHandoff(t, acpBoth, acprunnertest.NewIsolatedRunner, d.Provisioner,
		func(t *testing.T, place *acpPlacement) { testACPLeaseHandoff(t, true, place) })
}

func testFundedACPHandoff(t *testing.T, phase acpHandoffPhase, runner func(*testing.T, string, string, string) sandbox.Run,
	provisioner func(context.Context) (acp.Provision, error), run func(*testing.T, *acpPlacement)) {
	t.Helper()
	for _, tc := range []struct {
		slot    secrets.Provider
		receipt acp.Receipt
	}{
		{secrets.ProviderAnthropic, acp.Receipt{Model: acprunnertest.ClaudeModel, Input: 10, Output: 3, CacheRead: 2, CacheWrite: 1}},
		{secrets.ProviderOpenAI, acp.Receipt{Model: acprunnertest.CodexModel, Input: 9, Output: 5, CacheRead: 2, Thinking: 1}},
	} {
		t.Run(tc.receipt.Model, func(t *testing.T) {
			if phase == acpKill {
				// Both decisions have to be in flight when the pod dies.
				t.Parallel()
			}
			var owners atomic.Int32
			run(t, &acpPlacement{
				phase: phase, runner: runner, receipt: tc.receipt,
				funded: func(ctx context.Context, id string, decide func(api.CreateMessageRequest) string) (context.Context, credroute.Spend) {
					provision, err := provisioner(ctx)
					if err != nil {
						t.Fatal(err)
					}
					owner := owners.Add(1)
					tenant, _ := store.TenantFromContext(ctx)
					key := "synthetic-run-key"
					creds := secrets.Credentials{AmbientRefused: true, APIKeys: map[secrets.Provider]string{tc.slot: key}, Fingerprints: map[string]string{string(tc.slot): "run-account"}}
					host := acp.Host{Provision: provision, RelayMaxCalls: 2,
						Transport: acprunnertest.Transport(func(r *http.Request) (*http.Response, error) {
							if owner != owners.Load() || (tc.slot == secrets.ProviderAnthropic && r.Header.Get("X-Api-Key") != key) ||
								(tc.slot == secrets.ProviderOpenAI && r.Header.Get("Authorization") != "Bearer "+key) {
								t.Error("incorrect launcher or vendor funding")
							}
							var payload struct{ Input, Messages json.RawMessage }
							if json.NewDecoder(r.Body).Decode(&payload) != nil {
								t.Error("invalid vendor payload")
							}
							if tc.slot == secrets.ProviderOpenAI {
								payload.Messages = payload.Input
							}
							req, ok := acpEmbeddedTurn(acp.ModelInput{Messages: payload.Messages})
							if !ok {
								t.Error("missing embedded conversation")
							}
							return acprunnertest.Response(200, acprunnertest.VendorResponse(tc.receipt.Model, decide(req))), nil
						})}
					return model.WithACPHost(secrets.WithCredentials(ctx, creds), tenant, id, host), credroute.KeySpend(creds, tc.slot)
				},
			})
			want := int32(2)
			if phase != acpBoth {
				want = 1
			}
			if owners.Load() != want {
				t.Fatal("expected a fresh host on the second runner")
			}
		})
	}
}
