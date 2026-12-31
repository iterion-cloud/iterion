package cloudpublisher

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

func TestSubmitLaunchFamilyFromASealedForfaitAlone(t *testing.T) {
	for _, tc := range []struct {
		kind secrets.OAuthKind
		want string
	}{
		{secrets.OAuthKindCodex, "gpt"},
		{secrets.OAuthKindClaudeCode, "claude"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			sealer, err := secrets.NewKeyRingSealer(map[string][]byte{"default": make([]byte, 32)}, "default")
			if err != nil {
				t.Fatalf("sealer: %v", err)
			}
			st, err := store.New(t.TempDir())
			if err != nil {
				t.Fatalf("store.New: %v", err)
			}
			oauth := secrets.NewMemoryOAuthStore()
			seedOAuthKind(t, oauth, sealer, secrets.PlatformOwnerKey, tc.kind)
			p := &Publisher{
				store:        st,
				apiKeys:      secrets.NewMemoryApiKeyStore(),
				oauthForfait: oauth,
				runSecrets:   secrets.NewMemoryRunSecretsStore(),
				sealer:       sealer,
				logger:       testLogger(),
			}
			r, msg := launchTopologyRun(t, p, topologyWorkflow("llm_families"), "run-forfait-"+string(tc.kind))
			if got := msg.Vars["llm_families"]; got != tc.want {
				t.Errorf("RunMessage Vars[llm_families] = %v, want %q", got, tc.want)
			}
			if got := r.Inputs["llm_families"]; got != tc.want {
				t.Errorf("run doc Inputs[llm_families] = %v, want %q", got, tc.want)
			}
		})
	}
}
