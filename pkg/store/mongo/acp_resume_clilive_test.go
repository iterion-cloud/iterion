//go:build clilive

package mongo

import (
	"encoding/json"
	"os"
	"sync/atomic"
	"testing"

	"github.com/iterion-cloud/iterion/internal/acprunnertest"
	"github.com/iterion-cloud/iterion/internal/acptest"
	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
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
