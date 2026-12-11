package runtime

import (
	"context"
	"math"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// A crossing credential is substituted toward the exact host its egress
// table names and toward none of that host's subdomains: a gateway pair
// naming example.com does not license attacker.example.com.
func TestCredentialCrossingIsExactNotTheParentDomain(t *testing.T) {
	const key = "sk-gw-crossing-exact-host-witness"
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		APIKeys:     map[secrets.Provider]string{secrets.ProviderOpenAICompatible: key},
		APIBaseURLs: map[secrets.Provider]string{secrets.ProviderOpenAICompatible: "https://example.com/v1"},
	})
	ph := secrets.CredentialPlaceholder(key)
	if ph == "" {
		t.Fatal("the witness key derives no placeholder")
	}
	rw := composeCredentialCrossing(nil, credentialCrossings(ctx))
	if rw == nil {
		t.Fatal("no rewriter composed for a run with a crossing credential")
	}
	if got, ok := rw.MaterializeForHostWithin("Bearer "+ph, "example.com", math.MaxInt); !ok || got != "Bearer "+key {
		t.Fatalf("toward the credential's own host: %q ok=%v, want the key", got, ok)
	}
	for _, host := range []string{"api.example.com", "attacker.example.com"} {
		if got, _ := rw.MaterializeForHostWithin("Bearer "+ph, host, math.MaxInt); got != "Bearer "+ph {
			t.Errorf("toward %s, a subdomain of the credential's host, the key was substituted", host)
		}
	}
}
