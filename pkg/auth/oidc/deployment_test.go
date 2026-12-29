package oidc

import (
	"slices"
	"testing"
)

// TestDeploymentSlugsCoverRegistry: every deployment-level connector the
// server can register (cmd/iterion's OIDC registry) is named by
// DeploymentSlugs, and nothing else is.
func TestDeploymentSlugsCoverRegistry(t *testing.T) {
	registered := []string{
		NewGoogleConnector("client", "secret", "Google").Name(),
		NewGitHubConnector("client", "secret", "GitHub").Name(),
		NewGenericConnector("https://idp.example", "client", "secret", "SSO", nil, NoDiscoveryObserver).Name(),
	}
	slices.Sort(registered)
	if got := DeploymentSlugs(); !slices.Equal(got, registered) {
		t.Fatalf("DeploymentSlugs() = %v, the registrable connectors are %v", got, registered)
	}
	a := DeploymentSlugs()
	a[0] = "changed"
	if DeploymentSlugs()[0] == "changed" {
		t.Fatal("DeploymentSlugs shares its backing array")
	}
}
