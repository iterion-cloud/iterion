package runner

import (
	"context"
	"fmt"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The server's run vetter judges a run's secrets once, on the values it
// seals at the launch. Every later re-read of a secret's store record — the
// claim-time refresh of a redelivered bundle, the mid-run refresh of a file
// secret (in the pod or in the sandbox), the refresh of the clone's
// credential — hands the run a value the vetter never saw. Each of those
// re-reads goes through refreshJudge.refused before the value reaches the
// run: a GitHub- or GitLab-issued token of a kind the launch value did not
// carry (connection.RefreshedValueForgeTokenRefusal) is not delivered, the
// run keeps the value it holds, and the refusal is logged and recorded on
// the run's timeline (store.EventSecretRefreshRefused).

// Refresh stages, as a refusal names them.
const (
	refreshStageClaim         = "claim"
	refreshStageFile          = "file"
	refreshStageSandboxFile   = "sandbox_file"
	refreshStageGitCredential = "git_credential"
)

// refreshJudge holds what a refresh of one run's secrets may deliver.
type refreshJudge struct {
	runID    string
	tenantID string
	ownerID  string
	// admitted maps a secret name to the forge token kinds
	// (connection.ForgeIssuedTokenKinds) of the value the run holds for it —
	// the vetted launch value, or a refresh this judge admitted, whose kinds
	// are among the launch value's. A name it does not hold admits no forge
	// token.
	admitted map[string][]string
}

// newRefreshJudge builds the judge of a run's refreshes from values, the
// secret values the run holds (name → value). It keeps their token kinds
// only, never the values.
func newRefreshJudge(runID, tenantID, ownerID string, values map[string]string) *refreshJudge {
	j := &refreshJudge{runID: runID, tenantID: tenantID, ownerID: ownerID, admitted: map[string][]string{}}
	for name, value := range values {
		if kinds := connection.ForgeIssuedTokenKinds(value); len(kinds) > 0 {
			j.admitted[name] = kinds
		}
	}
	return j
}

// runRefreshJudge is the judge of the generic secrets the run in ctx
// holds (secrets.Credentials.Generic).
func runRefreshJudge(ctx context.Context, runID, tenantID, ownerID string) *refreshJudge {
	creds, _ := secrets.CredentialsFromContext(ctx)
	return newRefreshJudge(runID, tenantID, ownerID, creds.Generic)
}

// cloneRefreshJudge is the judge of the clone's credential the run in ctx
// holds (cloneCredentialToken), under the name the refresh judges it by.
func cloneRefreshJudge(ctx context.Context, runID, tenantID, ownerID string) (*refreshJudge, string) {
	name, tok := cloneCredentialToken(ctx)
	return newRefreshJudge(runID, tenantID, ownerID, map[string]string{name: tok}), name
}

// refused reports whether fresh, re-read for secret name at stage, must
// not reach the run. A refusal is logged and recorded on the run's
// timeline; it names the secret, the issuer and the token's prefix, never
// the value. A nil judge admits no forge token.
func (r *Runner) refused(ctx context.Context, j *refreshJudge, stage, name string, fresh []byte) bool {
	var admitted []string
	if j != nil {
		admitted = j.admitted[name]
	}
	err := connection.RefreshedValueForgeTokenRefusal(fmt.Sprintf("secret %q", name), admitted, string(fresh))
	if err == nil {
		return false
	}
	runID := ""
	if j != nil {
		runID = j.runID
	}
	r.cfg.Logger.Warn("runner: run %s: refresh of secret %q (%s) refused, the run keeps the value it holds: %v", runID, name, stage, err)
	if j == nil || j.runID == "" || r.cfg.Store == nil {
		r.cfg.Logger.Warn("runner: run %s: refusal of the %s refresh of secret %q not recorded on the run's timeline: no run or store to record it on", runID, stage, name)
		return true
	}
	evCtx := store.WithIdentity(context.WithoutCancel(ctx), j.tenantID, j.ownerID)
	data := map[string]any{"secret": name, "stage": stage, "reason": err.Error()}
	if _, aerr := r.cfg.Store.AppendEvent(evCtx, j.runID, store.Event{Type: store.EventSecretRefreshRefused, Data: data}); aerr != nil {
		r.cfg.Logger.Warn("runner: run %s: could not record %s: %v", j.runID, store.EventSecretRefreshRefused, aerr)
	}
	return true
}
