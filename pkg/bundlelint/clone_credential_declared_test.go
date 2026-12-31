package bundlelint_test

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/bundlelint"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// Every clone credential name a workflow declares is an ERROR, whatever the
// declaration's form and whether or not the bot is forge-active: the server
// refuses the launch, so validation must not pass it as a mere warning.
func TestADeclaredCloneCredentialIsAnError(t *testing.T) {
	for _, name := range secrets.CloneCredentialNames {
		for _, as := range []string{"file", "env"} {
			for _, m := range []*bundle.Manifest{
				{Name: "b", Forge: &bundle.ForgeRequirements{Events: []string{bundle.ForgeEventPullRequest}}},
				{Name: "b"},
			} {
				diags := bundlelint.CheckConsistency(bundlelint.Input{Manifest: m, Workflow: wf("b", nil, map[string]string{name: as}, nil)})
				var found *bundlelint.Diag
				for i := range diags {
					if diags[i].Code == bundlelint.DiagCloneCredentialDeclared {
						found = &diags[i]
					}
				}
				if found == nil {
					t.Fatalf("secret %q as %s (forge block %v): no %s diagnostic in %+v", name, as, m.Forge != nil, bundlelint.DiagCloneCredentialDeclared, diags)
				}
				if found.Severity != bundlelint.SeverityError || found.Field != "secrets."+name {
					t.Fatalf("secret %q as %s: diagnostic = %+v, want an error on field secrets.%s", name, as, *found, name)
				}
			}
		}
	}
}
