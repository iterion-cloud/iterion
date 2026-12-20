package model

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/backend/acp"
	"github.com/iterion-cloud/iterion/pkg/backend/credroute"
	"github.com/iterion-cloud/iterion/pkg/backend/delegate"
	"github.com/iterion-cloud/iterion/pkg/backend/modelroute"
	"github.com/iterion-cloud/iterion/pkg/claw/pkg/api"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func acpFundsContext(t *testing.T, host acp.Host, creds secrets.Credentials) context.Context {
	t.Helper()
	ctx := store.WithLeaseIdentity(store.WithTenant(t.Context(), "team"), "team", "pool")
	ctx, err := store.WithRunValueFormat(ctx, store.RunValueFormat{RunID: "run", Format: store.ExactValueFormat})
	if err != nil {
		t.Fatal(err)
	}
	return WithACPHost(secrets.WithCredentials(ctx, creds), "team", "run", host)
}

func TestACPSealedAdmissionAndDispatchAgree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		spec string
		slot secrets.Provider
	}{{relaySpec, secrets.ProviderAnthropic}, {"acp/gpt-5.4", secrets.ProviderOpenAI}} {
		t.Run(tc.spec, func(t *testing.T) {
			node := agentWith("work", "", tc.spec)
			node.Backend = delegate.BackendClaw
			view := RouteView{Workflow: &ir.Workflow{Nodes: map[string]ir.Node{"work": node}}}
			got := EffectiveProviders(view, knownForTest)
			if !got.NarrowSafe || !slices.Equal(got.Providers, []string{string(tc.slot)}) ||
				providerOfModelSpec(tc.spec) != string(tc.slot) || servingProvider(delegate.BackendClaw, &delegate.Task{Model: tc.spec}) != string(tc.slot) ||
				legsOnAnthropicWire(delegate.BackendClaw, []credroute.Leg{{}}, tc.spec) != (tc.slot == secrets.ProviderAnthropic) {
				t.Fatal("publisher, allowlist, meter and observed event must name the same vendor")
			}
			if clawPinnedProvider(tc.spec) != "" {
				t.Fatal("a launcher key was selected for the crossing")
			}
			host := acp.Host{RelayMaxCalls: 2, Provision: func(context.Context, acp.Pair, acp.Limits) (acp.Sandbox, error) {
				t.Fatal("admission or client construction started the pair")
				return acp.Sandbox{}, nil
			}}
			r := NewRegistry()
			r.Register("acp", func(string) (api.APIClient, error) {
				t.Fatal("a funded host consulted the unsealed model cache")
				return nil, nil
			})
			for _, pinned := range []bool{false, true} {
				creds := secrets.Credentials{AmbientRefused: true, PinnedAPIKeys: map[secrets.Provider]string{tc.slot: "shared-test"}, Fingerprints: map[string]string{string(tc.slot): "test-id"}}
				channel := credroute.ChannelPinnedKey
				if !pinned {
					creds.APIKeys = map[secrets.Provider]string{tc.slot: "own-test"}
					channel = credroute.ChannelRunKey
				}
				ctx := acpFundsContext(t, host, creds)
				want := credroute.Spend{Channel: channel, Slot: string(tc.slot), Fingerprint: "test-id"}
				for _, sandboxed := range []bool{false, true} {
					call := credroute.Call{Backend: delegate.BackendClaw, Spec: tc.spec, Sandbox: credroute.Sandbox{Contained: sandboxed}}
					paid, err := credroute.Resolve(ctx, call)
					if err != nil || paid != want {
						t.Fatalf("admission chose wrong slot or refused (sandbox=%t, pinned=%t): %v", sandboxed, pinned, err)
					}
					resolved, err := resolveClawCall(ctx, r, call)
					if err != nil || resolved.spend != paid || (resolved.relay != nil) != sandboxed ||
						(resolved.client != nil) == sandboxed || len(resolved.env) != 0 || len(resolved.facts.funds) != 0 {
						t.Fatal("dispatch changed funding, placement or transmitted provider state")
					}
					call.Leg.Provider = string(tc.slot)
					if _, err := credroute.Resolve(ctx, call); err == nil {
						t.Fatal("provider hint admitted")
					}
				}
				client, err := r.ResolveWithContext(ctx, tc.spec)
				if err != nil {
					t.Fatal(err)
				}
				for _, changed := range []context.Context{
					store.WithTenant(ctx, "different"), store.WithLeaseIdentity(ctx, "team", "other"),
					credroute.WithRunTrust(ctx, store.RunTrustFork), WithProviderHint(ctx, "openai"),
					acpFundsContext(t, host, creds),
					secrets.WithCredentials(ctx, secrets.Credentials{APIKeys: map[secrets.Provider]string{tc.slot: "replacement-test"}, Fingerprints: creds.Fingerprints}),
					WithACPHost(ctx, "team", "different", host),
				} {
					p := client.(*acp.TurnProvider)
					if _, err := p.Open(changed, acp.Limits{Model: p.Model, MaxTokens: 80}); err == nil {
						t.Fatal("retained client usable across invocation or funding changes")
					}
				}
				if _, err := NewSandboxRunnerRegistry(nil).ResolveWithContext(ctx, tc.spec); err == nil {
					t.Fatal("tool container could build launcher client")
				}
			}
		})
	}
}

func TestACPFundingDoesNotConsultAmbientSources(t *testing.T) {
	t.Parallel()
	host := acp.Host{RelayMaxCalls: 1, Provision: func(context.Context, acp.Pair, acp.Limits) (acp.Sandbox, error) {
		t.Fatal("unexpected placement")
		return acp.Sandbox{}, nil
	}}
	reg := NewRegistry()
	reg.Register("acp", func(string) (api.APIClient, error) { t.Fatal("unexpected fallback"); return nil, nil })
	creds := secrets.Credentials{AmbientRefused: true, APIKeys: map[secrets.Provider]string{secrets.ProviderOpenAI: "test"}}
	ctx := acpFundsContext(t, host, creds)
	var ambient *ErrAmbientCredentialRefused
	if _, err := reg.ResolveWithContext(ctx, relaySpec); !errors.As(err, &ambient) {
		t.Fatal("missing vendor key did not yield sealed refusal")
	}
	for _, spec := range []string{"acp/gpt-5.4-mini", "acp/openai/gpt-5.4", "acp/CLAUDE-SONNET-4-6"} {
		if modelroute.Parse(spec).ACPProvider() != "" {
			t.Fatal("unknown model named a slot")
		}
		if _, err := reg.ResolveWithContext(ctx, spec); err == nil {
			t.Fatal("unqualified model admitted")
		}
	}
	for _, bad := range []context.Context{
		store.WithTenant(ctx, "different"), store.WithLeaseIdentity(ctx, "different", "pool"), credroute.WithRunTrust(ctx, store.RunTrustFork),
		WithACPHost(ctx, "team", "missing", host), WithACPHost(ctx, "team", "run", nil),
		secrets.WithCredentials(ctx, secrets.Credentials{}),
	} {
		if _, err := reg.ResolveWithContext(bad, "acp/gpt-5.4"); err == nil {
			t.Fatal("invalid funding or identity admitted")
		}
	}
}
