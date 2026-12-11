package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
)

// seedProvenancedSecret stores a sealed secret under name with the given
// provenance: its creator and its user scope ("" for team-scoped).
func seedProvenancedSecret(t *testing.T, s *Server, id, name, plaintext, createdBy, scopeUser string) {
	t.Helper()
	sealed, err := secrets.SealGenericSecret(s.sealer, id, []byte(plaintext))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.genericSecrets.Create(context.Background(), secrets.GenericSecret{
		ID: id, TenantID: "t1", ScopeTeamID: "t1", ScopeUserID: scopeUser, Name: name,
		SealedSecret: sealed, CreatedBy: createdBy, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

// vetSecret vets one resolved secret of a run, model-driven or not.
func vetSecret(t *testing.T, s *Server, modelDriven bool, lane string, sec cloudpublisher.RunForgeSecret) ([]string, error) {
	t.Helper()
	return s.RunForgeSecretsVetter()(context.Background(), cloudpublisher.RunForgeSecretsRequest{
		TenantID: "t1", RunID: "run-1", ForgeProvider: lane, ModelDriven: modelDriven,
		Secrets: []cloudpublisher.RunForgeSecret{sec},
	})
}

// The security-read secret the vetter trusts is the one the forge package
// names.
func TestModelReachCredentialNamesCarryTheSecurityReadSecret(t *testing.T) {
	if !slices.Contains(secrets.ModelReachCredentialNames, forge.SecurityReadSecretName) {
		t.Fatalf("secrets.ModelReachCredentialNames %v lacks %q", secrets.ModelReachCredentialNames, forge.SecurityReadSecretName)
	}
}

// A value carrying a GitHub- or GitLab-issued token reaches no run, whatever
// its name, unless iterion provides it: a hand-entered token under a
// non-forge name, a GitLab token pasted as forge_token, a JSON map of
// tokens, and an App connection's managed token bound under another name
// than a clone credential's are each refused, typed, without echoing the
// token (the last by its provenance). An unprefixed tracker or registry secret of a tool-only workflow
// is served.
func TestRunForgeSecretsVetterRefusesAForgeIssuedTokenItDidNotProvide(t *testing.T) {
	s := newEgressServer(t)
	seedGenericSecret(t, s, "sec-hand", "anything", "unused")
	seedForgeConnectionKind(t, s, "c-app", forge.ProviderGitHub, forge.KindGitHubApp, "", "sec-app", "ghs_installationtoken")
	for _, tc := range []struct {
		name, lane, issuer, token string
		sec                       cloudpublisher.RunForgeSecret
	}{
		{"a GitHub token under a non-forge name", "github", "GitHub", "ghp_slackish",
			cloudpublisher.RunForgeSecret{Name: "slack_token", SecretID: "sec-hand", Value: "ghp_slackish", Scope: "team"}},
		{"a GitLab token pasted as forge_token", "gitlab", "GitLab", "glpat-pasted",
			cloudpublisher.RunForgeSecret{Name: "forge_token", SecretID: "sec-hand", Value: "glpat-pasted", Scope: "team"}},
		{"a JSON map of tokens as tracker_token", "", "GitHub", "ghs_inmap",
			cloudpublisher.RunForgeSecret{Name: "tracker_token", SecretID: "sec-hand", Value: `{"acme":"ghs_inmap"}`, Scope: "team"}},
		{"a GitLab registry token", "", "GitLab", "glpat-registry",
			cloudpublisher.RunForgeSecret{Name: "registry_token", SecretID: "sec-hand", Value: "glpat-registry", Scope: "binding"}},
	} {
		_, err := vetSecret(t, s, false, tc.lane, tc.sec)
		if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) || !strings.Contains(err.Error(), "carrying a "+tc.issuer+"-issued token") ||
			!strings.Contains(err.Error(), "which iterion did not provide") {
			t.Fatalf("%s: err = %v, want the typed refusal of a %s-issued token iterion did not provide", tc.name, err, tc.issuer)
		}
		if strings.Contains(err.Error(), tc.token) {
			t.Fatalf("%s: the refusal echoes the token: %v", tc.name, err)
		}
	}
	// A managed token under a free name is refused by its provenance, before
	// its value is scanned (TestRunForgeSecretsVetterRefusesAManagedTokenUnderAFreeName).
	_, err := vetSecret(t, s, false, "github", cloudpublisher.RunForgeSecret{Name: "registry_token", SecretID: "sec-app", Value: "ghs_installationtoken", Scope: "binding"})
	if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) || !strings.Contains(err.Error(), "the token forge connection c-app manages") || strings.Contains(err.Error(), "ghs_installationtoken") {
		t.Fatalf("an App connection's managed token under another name: err = %v, want the typed refusal naming its connection, without the token", err)
	}
	for _, name := range []string{"tracker_token", "registry_token"} {
		if warnings, err := vetSecret(t, s, false, "", cloudpublisher.RunForgeSecret{Name: name, SecretID: "sec-hand", Value: "unprefixed-secret", Scope: "team"}); err != nil || len(warnings) != 0 {
			t.Fatalf("witness: an unprefixed %s in a tool-only workflow: warnings %v, err %v; want served", name, warnings, err)
		}
	}
}

// A forge, tracker or registry credential never reaches a workflow a model
// drives — not even iterion's own Dependabot map; the same secrets reach a
// tool-only workflow.
func TestRunForgeSecretsVetterRefusesModelReachCredentialsInAModelDrivenWorkflow(t *testing.T) {
	s := newEgressServer(t)
	seedProvenancedSecret(t, s, "sec-map", forge.SecurityReadSecretName, `{"acme":"ghs_minted"}`, "forge-security-read", "")
	seedGenericSecret(t, s, "sec-plain", "anything", "unused")
	values := map[string]cloudpublisher.RunForgeSecret{
		forge.SecurityReadSecretName: {Name: forge.SecurityReadSecretName, SecretID: "sec-map", Value: `{"acme":"ghs_minted"}`, Scope: "team"},
		"tracker_token":              {Name: "tracker_token", SecretID: "sec-plain", Value: "jira-api-token", Scope: "team"},
		"registry_token":             {Name: "registry_token", SecretID: "sec-plain", Value: "registry-robot-secret", Scope: "team"},
	}
	for _, name := range secrets.ModelReachCredentialNames {
		sec, ok := values[name]
		if !ok {
			t.Fatalf("no scenario for model-reach credential %q", name)
		}
		_, err := vetSecret(t, s, true, "", sec)
		if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) || !strings.Contains(err.Error(), "this workflow holds a node a model drives") {
			t.Fatalf("%s in a model-driven workflow: err = %v, want the typed model-reach refusal", name, err)
		}
		if warnings, err := vetSecret(t, s, false, "", sec); err != nil || len(warnings) != 0 {
			t.Fatalf("witness: %s in a tool-only workflow: warnings %v, err %v; want served", name, warnings, err)
		}
	}
}

// dependabot_tokens reaches a tool-only run only as the team map iterion's
// security-read flow maintains, resolved at team tier — its installation
// tokens are iterion's own. A hand-set team map, a user-tier resolution, a
// personal record and a value no record holds are each refused.
func TestRunForgeSecretsVetterServesOnlyIterionsOwnSecurityReadMap(t *testing.T) {
	s := newEgressServer(t)
	const value = `{"acme":"ghs_minted"}`
	seedProvenancedSecret(t, s, "sec-own", forge.SecurityReadSecretName, value, "forge-security-read", "")
	seedProvenancedSecret(t, s, "sec-handset", forge.SecurityReadSecretName, value, "u1", "")
	seedProvenancedSecret(t, s, "sec-personal", forge.SecurityReadSecretName, value, "forge-security-read", "u1")
	if warnings, err := vetSecret(t, s, false, "github", cloudpublisher.RunForgeSecret{Name: forge.SecurityReadSecretName, SecretID: "sec-own", Value: value, Scope: "team"}); err != nil || len(warnings) != 0 {
		t.Fatalf("witness: iterion's own map at team tier: warnings %v, err %v; want served", warnings, err)
	}
	for _, tc := range []struct {
		name string
		sec  cloudpublisher.RunForgeSecret
	}{
		{"a hand-set team map", cloudpublisher.RunForgeSecret{Name: forge.SecurityReadSecretName, SecretID: "sec-handset", Value: value, Scope: "team"}},
		{"iterion's map resolved at user tier", cloudpublisher.RunForgeSecret{Name: forge.SecurityReadSecretName, SecretID: "sec-own", Value: value, Scope: "user"}},
		{"a personal record", cloudpublisher.RunForgeSecret{Name: forge.SecurityReadSecretName, SecretID: "sec-personal", Value: value, Scope: "team"}},
		{"a value no record holds", cloudpublisher.RunForgeSecret{Name: forge.SecurityReadSecretName, Value: value, Scope: "team"}},
	} {
		_, err := vetSecret(t, s, false, "github", tc.sec)
		if !errors.Is(err, cloudpublisher.ErrRunForgeCredentialRefused) || !strings.Contains(err.Error(), "is not the team map iterion's security-read flow maintains") {
			t.Fatalf("%s: err = %v, want the typed refusal naming iterion's own map", tc.name, err)
		}
		if strings.Contains(err.Error(), "ghs_minted") {
			t.Fatalf("%s: the refusal echoes the token: %v", tc.name, err)
		}
	}
}
