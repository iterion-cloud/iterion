package bundle

import (
	"errors"
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// forge.secret names the pin the server resolves a run's clone credential
// under: a name outside secrets.CloneCredentialNames would be pinned and
// read by nothing, so the manifest is refused at load, typed, naming the
// value and the remedy.
func TestLoadManifest_ForgeSecretOutsideTheCloneCredentialNamesIsRefused(t *testing.T) {
	body := "name: b\nschema_version: 1\nforge:\n  events: [pull_request]\n  secret: other_name\n"
	_, err := LoadManifest(writeManifestForTest(t, body))
	if !errors.Is(err, ErrForgeSecretNotCloneCredential) {
		t.Fatalf("LoadManifest(forge.secret: other_name) = %v, want ErrForgeSecretNotCloneCredential", err)
	}
	if !strings.Contains(err.Error(), "other_name") || !strings.Contains(err.Error(), "use forge_token, gitlab_token or github_token") {
		t.Fatalf("LoadManifest = %v, want the refusal naming the value and the remedy", err)
	}
}

// The witness: every clone credential name, and the empty default, load.
func TestLoadManifest_ForgeSecretAcceptsEveryCloneCredentialName(t *testing.T) {
	for _, name := range append([]string{""}, secrets.CloneCredentialNames...) {
		body := "name: b\nschema_version: 1\nforge:\n  events: [pull_request]\n"
		if name != "" {
			body += "  secret: " + name + "\n"
		}
		if _, err := LoadManifest(writeManifestForTest(t, body)); err != nil {
			t.Fatalf("forge.secret %q: %v", name, err)
		}
	}
}
