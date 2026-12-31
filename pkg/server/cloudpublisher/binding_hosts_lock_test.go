package cloudpublisher

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/model"
	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/dsl/ir"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// TestABindingNeverErasesTheSecretOwnEgressLock follows a team secret
// carrying its OWN egress lock (a managed forge token pinned to its forge
// host) through the production chain: the resolver, the publisher's
// threading into the sealed bundle, the runner's Credentials, and the
// secret guard. A binding's allowed_hosts — disjoint from the lock, spelled
// in another case, or a wildcard — narrows the lock and never replaces it:
// the value reaches only a host BOTH lists name.
func TestABindingNeverErasesTheSecretOwnEgressLock(t *testing.T) {
	const lockHost = "forgejo.example.org"
	cases := []struct {
		name         string
		bindingHosts []string
		allowed      []string // hosts the value materialises toward
		refused      []string // hosts it must never reach
	}{
		{"disjoint binding denies every host", []string{"attacker.example"},
			nil, []string{"evil.attacker.net", "attacker.example", lockHost}},
		{"binding in another case keeps the lock host", []string{"Forgejo.Example.org"},
			[]string{lockHost}, []string{"evil.attacker.net"}},
		{"wildcard binding keeps the lock host only", []string{"*.example.org"},
			[]string{lockHost}, []string{"evil.attacker.net", "other.example.org"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			key := make([]byte, 32)
			if _, err := rand.Read(key); err != nil {
				t.Fatalf("rand: %v", err)
			}
			sealer, err := secrets.NewKeyRingSealer(map[string][]byte{"default": key}, "default")
			if err != nil {
				t.Fatalf("sealer: %v", err)
			}
			// A prefixless value, like a Forgejo or GitLab OAuth token: no
			// heuristic catches it, only the host scope does.
			const val = "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c"
			genericStore := secrets.NewMemoryGenericSecretStore()
			secretID := secrets.NewGenericSecretID()
			sealed, err := secrets.SealGenericSecret(sealer, secretID, []byte(val))
			if err != nil {
				t.Fatalf("SealGenericSecret: %v", err)
			}
			if err := genericStore.Create(context.Background(), secrets.GenericSecret{
				ID: secretID, TenantID: "team", ScopeTeamID: "team", Name: "forgejo-managed",
				SealedSecret: sealed, AllowedHosts: []string{lockHost}, CreatedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatalf("generic Create: %v", err)
			}
			binding := secrets.BotSecretBinding{
				ID: "b1", TenantID: "team", BotID: "bot", SecretID: secretID,
				SecretNameForWorkflow: "deploy_key", AllowedHosts: c.bindingHosts, CreatedAt: time.Now().UTC(),
			}
			if err := binding.Validate(); err != nil {
				t.Fatalf("the binding route refuses the fixture: %v", err)
			}
			bindingStore := secrets.NewMemoryBotSecretBindingStore()
			if err := bindingStore.Create(context.Background(), binding); err != nil {
				t.Fatalf("binding Create: %v", err)
			}
			runSecrets := secrets.NewMemoryRunSecretsStore()
			p := admitRunForgeSecrets(&Publisher{genericSecrets: genericStore, botBindings: bindingStore, runSecrets: runSecrets, sealer: sealer})
			wf := &ir.Workflow{Secrets: map[string]*ir.Secret{"deploy_key": {}}}
			ctx := store.WithTenant(context.Background(), "team")
			creds, err := p.resolveAndSealCredentials(ctx, "run-1", "", "team", "", "bot", "", wf, nil, nil, model.RouteView{Workflow: wf}, nil, store.RunTrustDefault, nil, nil, nil, boundaryDerived, cloneTarget{})
			if err != nil {
				t.Fatalf("resolveAndSealCredentials: %v", err)
			}
			rec, err := runSecrets.Get(ctx, creds.secretsRef)
			if err != nil {
				t.Fatalf("RunSecrets.Get: %v", err)
			}
			bundle, err := secrets.OpenRunBundle(mustDEKSealer(t, creds.dek), rec.TenantID, "", "run-1", rec.KeyID, rec.SealedBundle)
			if err != nil {
				t.Fatalf("OpenRunBundle: %v", err)
			}
			if bundle.GenericSecrets["deploy_key"] != val {
				t.Fatalf("the bound secret was not sealed into the bundle")
			}
			// The runner's mapping (runner.injectCredentials): the bundle's
			// generic values and hosts, as sealed.
			cctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
				Generic:      bundle.GenericSecrets,
				GenericHosts: bundle.GenericSecretHosts,
			})
			g := model.BuildSecretGuard(cctx, wf, nil, nil)
			if g == nil {
				t.Fatal("BuildSecretGuard returned nil with a bound secret")
			}
			in := "Authorization: token " + secretguard.PlaceholderForName("deploy_key")
			for _, h := range c.refused {
				if out := g.MaterializeForHost(in, h); out != in {
					t.Errorf("the placeholder materialises toward %s (lock %s, binding %q, sealed hosts %q)", h, lockHost, c.bindingHosts, bundle.GenericSecretHosts["deploy_key"])
				}
				if !g.ExfiltratesTo("x="+val, h) {
					t.Errorf("the raw value toward %s is not flagged as exfiltration (sealed hosts %q)", h, bundle.GenericSecretHosts["deploy_key"])
				}
			}
			for _, h := range c.allowed {
				if out := g.MaterializeForHost(in, h); out != "Authorization: token "+val {
					t.Errorf("the placeholder does not materialise toward %s, a host both the lock and the binding name (sealed hosts %q)", h, bundle.GenericSecretHosts["deploy_key"])
				}
			}
		})
	}
}
