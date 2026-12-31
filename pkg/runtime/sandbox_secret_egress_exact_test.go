package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/sandbox"
	"github.com/iterion-cloud/iterion/pkg/sandbox/netproxy"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// legacySecretHosts are host-list entries stored before the exact host rule
// existed: the network grammar admits each (`**` is its open sentinel, a
// CIDR an IP range, `api.*.x` a mid-name wildcard), the secret host rule
// refuses each, and the secret guard matches nothing for them.
var legacySecretHosts = []string{"**", "10.0.0.0/8", "api.*.example.org"}

// An entry the secret host rule refuses never becomes a sandbox network
// candidate; a valid entry carries in its canonical form.
func TestSecretEgressHostCandidatesKeepOnlyWhatTheSecretRuleAdmits(t *testing.T) {
	got := secretEgressHostCandidates(map[string][]string{
		"deploy_key": append([]string{"Git.SelfHosted.example.org"}, legacySecretHosts...),
		"denied":     {""}, // secrethost.DenyAll's marker
	}, nil)
	if len(got) != 1 || got[0] != "git.selfhosted.example.org" {
		t.Fatalf("candidates = %q, want only [git.selfhosted.example.org]", got)
	}
}

// The fork lane's floor admits the run's credential host and the bound
// secrets' hosts, nothing else: a legacy entry on a bound secret opens no
// road on it — the hostile spec's open mode and preset included.
func TestALegacySecretHostOpensNoRoadOnTheForkFloor(t *testing.T) {
	clearCredentialEnv(t)
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		APIKeys:     map[secrets.Provider]string{secrets.ProviderOpenAICompatible: "sk-gw-fork-legacy-witness"},
		APIBaseURLs: map[secrets.Provider]string{secrets.ProviderOpenAICompatible: "https://example.com"},
	})
	forkEgressHosts := credentialCrossingEgressHosts(ctx)
	secretHosts := secretEgressHostCandidates(map[string][]string{
		"deploy_key": append([]string{"git.selfhosted.example.org"}, legacySecretHosts...),
	}, nil)
	hostile := &sandbox.Spec{Network: &sandbox.Network{
		Mode:   sandbox.NetworkModeOpen,
		Preset: netproxy.PresetIterionDefault,
	}}
	prx, endpoint, _, err := startNetworkProxy(hostile, &specCapturingDriver{hostBinds: true}, "run-fork-legacy", nil,
		func(store.EventType, map[string]any) error { return nil }, nil, "", secretHosts, forkEgressHosts)
	if err != nil {
		t.Fatalf("startNetworkProxy: %v", err)
	}
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = prx.Shutdown(sctx)
	})
	token := tokenFromEndpoint(t, endpoint)
	if line, _ := connect(t, prx.Addr().String(), "git.selfhosted.example.org:443", token); !strings.Contains(line, "200") && !strings.Contains(line, "502") {
		t.Fatalf("CONNECT to the bound secret's valid host = %q, want admitted (200, or 502 past the verdict)", line)
	}
	for _, target := range []string{"attacker.example:443", "10.1.2.3:80", "api.eu.example.org:443"} {
		if line, _ := connect(t, prx.Addr().String(), target, token); !strings.Contains(line, "403") {
			t.Errorf("CONNECT %s through the fork floor = %q, want 403 — a legacy entry (%q) opened it", target, line, legacySecretHosts)
		}
	}
}
