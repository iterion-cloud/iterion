package secrets

import (
	"errors"
	"strings"
	"testing"
)

// Every clone credential name a workflow declares is refused, typed, with
// the remedy; a workflow declaring only other names is not.
func TestRefuseDeclaredCloneCredentials(t *testing.T) {
	for _, name := range CloneCredentialNames {
		err := RefuseDeclaredCloneCredentials(map[string]bool{name: true, "api_token": true})
		if !errors.Is(err, ErrCloneCredentialDeclared) || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "remove the secret declaration") {
			t.Fatalf("declared %s: %v, want ErrCloneCredentialDeclared naming it with the remedy", name, err)
		}
	}
	if err := RefuseDeclaredCloneCredentials(map[string]bool{"api_token": true, "tracker_token": true}); err != nil {
		t.Fatalf("a workflow declaring no clone credential name: %v", err)
	}
}

// SealRunBundle refuses a bundle carrying a clone credential name in any of
// its generic secret maps: the producer side of the claim check.
func TestSealRunBundleRefusesACloneCredentialAsAGenericSecret(t *testing.T) {
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []RunBundle{
		{GenericSecrets: map[string]string{"forge_token": "v"}},
		{GenericSecretRefs: map[string]string{"gitlab_token": "id"}},
		{GenericSecretHosts: map[string][]string{"github_token": {"github.com"}}},
	} {
		if _, _, err := SealRunBundle(sealer, "team", "", "run", b); !errors.Is(err, ErrCloneCredentialAsGenericSecret) {
			t.Fatalf("SealRunBundle(%+v) = %v, want ErrCloneCredentialAsGenericSecret", b, err)
		}
	}
	if _, _, err := SealRunBundle(sealer, "team", "", "run", RunBundle{GenericSecrets: map[string]string{"api_token": "v"}}); err != nil {
		t.Fatalf("a bundle with an unrelated generic secret: %v", err)
	}
}
