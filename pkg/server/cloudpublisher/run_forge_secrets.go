package cloudpublisher

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// ErrRunForgeCredentialRefused identifies a launch refused because a forge
// credential it resolved is of a kind no run receives: a GitHub personal
// token (a PAT or OAuth connection's managed copy, or a hand-entered token
// on a GitHub lane), or a stored personal access token of a refused kind.
// The remedy is a GitHub App connection.
var ErrRunForgeCredentialRefused = errors.New("forge credential refused for runs")

// RunForgeSecret is one resolved workflow secret the run would receive.
type RunForgeSecret struct {
	// Name is the declared workflow secret (forge_token, …).
	Name string
	// SecretID is the generic-secret record the value was read from; "" for
	// a value no record holds.
	SecretID string
	// Value is the plaintext the run would receive. The vetter judges a
	// token's kind by its shape; it never logs or returns it.
	Value string
}

// RunForgeSecretsRequest is what the publisher asks the server to vet: every
// workflow secret a run resolved, with the lane and the repository that
// decide which forge a credential among them serves.
type RunForgeSecretsRequest struct {
	TenantID string
	RunID    string
	// RepoURL is the repository URL the run clones, "" for a run that
	// names none.
	RepoURL string
	// ForgeProvider is the forge provider of the lane that launched the run
	// (github, gitlab, forgejo), "" when the lane does not know one.
	ForgeProvider string
	// Secrets are the resolved secrets, sorted by name.
	Secrets []RunForgeSecret
}

// RunForgeSecretsVetter decides, from each secret's provenance and kind,
// whether a run may receive its resolved secrets. An error refuses the
// launch (ErrRunForgeCredentialRefused for a refused credential kind);
// warnings are launch-time notices for a credential that is served but
// flagged.
type RunForgeSecretsVetter func(ctx context.Context, req RunForgeSecretsRequest) (warnings []string, err error)

// SetRunForgeSecretsVetter installs the server's vetter, before the server
// serves (the clone credential binder's terms). A publisher without one
// refuses every run that resolved a workflow secret.
func (p *Publisher) SetRunForgeSecretsVetter(v RunForgeSecretsVetter) {
	p.forgeSecretVetter.Store(&v)
}

// vetRunForgeSecrets asks the server's vetter about every secret the bundle
// carries, before any of them is sealed: a refusal stops the launch, a
// warning is logged against the run.
func (p *Publisher) vetRunForgeSecrets(ctx context.Context, runID, tenantID string, target cloneTarget, generic map[string]string, refs map[string]string) error {
	if len(generic) == 0 {
		return nil
	}
	req := RunForgeSecretsRequest{
		TenantID:      tenantID,
		RunID:         runID,
		RepoURL:       target.repoURL,
		ForgeProvider: target.forgeProvider,
	}
	for name, value := range generic {
		req.Secrets = append(req.Secrets, RunForgeSecret{Name: name, SecretID: refs[name], Value: value})
	}
	sort.Slice(req.Secrets, func(i, j int) bool { return req.Secrets[i].Name < req.Secrets[j].Name })
	vp := p.forgeSecretVetter.Load()
	if vp == nil || *vp == nil {
		return fmt.Errorf("cloudpublisher: run %s resolved %d workflow secret(s), and this publisher has no forge secret vetter to decide whether a run may receive them — refusing rather than sealing an unvetted forge credential", runID, len(req.Secrets))
	}
	warnings, err := (*vp)(ctx, req)
	if err != nil {
		return fmt.Errorf("cloudpublisher: run %s: %w", runID, err)
	}
	if p.logger != nil {
		for _, w := range warnings {
			p.logger.Warn("cloudpublisher: run %s: %s", runID, w)
		}
	}
	return nil
}
