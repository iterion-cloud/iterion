package bots

import (
	"testing"

	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// TestCampaignAndItsChildDeclareNoCloneCredential holds campaign and the
// modernize child its run_lot starts to the server-sealed clone credential:
// neither declares one. The server seals campaign's run's clone credential
// itself, and the child runs on the credentials sealed for campaign, so a
// declaration on either side would only be refused at launch.
func TestCampaignAndItsChildDeclareNoCloneCredential(t *testing.T) {
	t.Parallel()
	for _, bot := range []string{"campaign", "modernize"} {
		wf := compileBot(t, bot)
		if wf == nil {
			t.Fatalf("%s did not compile", bot)
		}
		for _, name := range secrets.CloneCredentialNames {
			if _, ok := wf.Secrets[name]; ok {
				t.Errorf("%s declares %s: the server seals the run's clone credential itself and refuses the declaration", bot, name)
			}
		}
	}
}
