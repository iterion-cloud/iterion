package cloudpublisher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/store"
)

// CloneCredentialRequest is what the publisher asks the server to bind: the
// stored secret a repo-targeted run would clone with, as the run's secret
// resolution found it. Never the token — the binding is decided from the
// secret's provenance, not from its value.
type CloneCredentialRequest struct {
	TenantID string
	// SecretName is the declared workflow secret (forge_token, …).
	SecretName string
	// SecretID is the generic-secret record the value was read from; "" for
	// a value no record holds.
	SecretID string
	// BindingHosts is the bot binding's own allowed_hosts, which only narrow.
	BindingHosts []string
	// RepoURL is the repository URL the run clones, as the launch names it.
	RepoURL string
	// ForgeProvider is the forge provider of the lane that launched the run
	// (github, gitlab, forgejo), "" when the lane does not know one.
	ForgeProvider string
}

// CloneCredentialBinder answers the exact origins (secrets.CanonicalOrigin
// form) the server binds a clone credential to, from the secret's
// provenance: a forge connection's base for a secret a connection or a
// repository integration manages; the lane provider's SaaS origin and the
// operator's ITERION_WEBHOOK_FORGE_HOSTS entries for any other secret (every
// provider's when the lane names none). An error is a refusal or a store
// failure; an empty answer is never returned without one.
type CloneCredentialBinder func(ctx context.Context, req CloneCredentialRequest) ([]string, error)

// ErrCloneOutsideCredentialOrigins identifies a launch refused because its
// repository URL is not on an origin its forge credential is bound to.
var ErrCloneOutsideCredentialOrigins = errors.New("repository URL outside the forge credential's bound origins")

// SetCloneCredentialBinder installs the server's binder. The server is built
// after the publisher (it holds the forge connection and integration
// stores), so the binder arrives through this setter before the server
// serves; a publisher without one refuses every repo-targeted run that
// carries a forge credential.
func (p *Publisher) SetCloneCredentialBinder(b CloneCredentialBinder) {
	p.cloneBinder.Store(&b)
}

// RunCloneTokenRequest is what the publisher asks the server to mint a
// per-run clone token for: the run, the stored secret its clone credential
// resolved from, the repository it clones and what it may push there.
type RunCloneTokenRequest struct {
	TenantID string
	RunID    string
	// SecretName is the declared workflow secret (forge_token, …).
	SecretName string
	// SecretID is the generic-secret record the stored value was read from;
	// "" for a value no record holds.
	SecretID string
	// RepoURL is the repository URL the run clones.
	RepoURL string
	// GitPush is the run's sealed push allowance; nil pushes nothing.
	GitPush *secrets.GitPushAllowance
	// RepositoryWrite is the run's stored store.RunGitPush.RepositoryWrite:
	// the runner writes the repository host-side (its bank), so the token
	// needs contents write even when GitPush pushes nothing.
	RepositoryWrite bool
}

// RunCloneTokenGrant is a per-run clone token the server minted: the value
// the run clones with, when it dies, and the record (a generic-secret id) the
// runner re-reads while the server keeps it fresh.
type RunCloneTokenGrant struct {
	Token     string
	ExpiresAt time.Time
	Ref       string
}

// RunCloneTokenMinter mints the per-run clone token of req when the stored
// secret's provenance has one (a GitHub App connection's managed secret):
// minted reports whether it did. (zero, false, nil) keeps the stored value —
// a credential whose forge mints nothing per run. An error refuses the
// launch: a run whose per-run token could not be minted never falls back to
// the connection-wide one.
type RunCloneTokenMinter func(ctx context.Context, req RunCloneTokenRequest) (grant RunCloneTokenGrant, minted bool, err error)

// SetRunCloneTokenMinter installs the server's per-run clone token minter,
// before the server serves (the binder's terms).
func (p *Publisher) SetRunCloneTokenMinter(m RunCloneTokenMinter) {
	p.cloneMinter.Store(&m)
}

// cloneTarget is the repository a run clones and the lane provider it was
// launched for, as resolveAndSealCredentials receives them.
type cloneTarget struct {
	repoURL       string
	forgeProvider string
	// gitPush is the run's stored push allowance (store.Run.GitPush, as the
	// server's launch chokepoint decided it); nil pushes nothing.
	gitPush *store.RunGitPush
}

// sealCloneCredential binds the clone credential of a repo-targeted run
// (the first of secrets.CloneCredentialNames the walk resolved a value for)
// to the origins its provenance allows, refuses the launch when the run's
// repository URL is on none of them, and seals it in the bundle's own
// CloneCredential field. A run that names no repository, or resolved no
// clone credential, is left untouched.
func (p *Publisher) sealCloneCredential(ctx context.Context, runID, tenantID string, target cloneTarget, bundle *secrets.RunBundle, resolved map[string]secrets.GenericResolution) error {
	repoURL := strings.TrimSpace(target.repoURL)
	if repoURL == "" {
		return nil
	}
	name := ""
	for _, candidate := range secrets.CloneCredentialNames {
		if strings.TrimSpace(bundle.GenericSecrets[candidate]) != "" {
			name = candidate
			break
		}
	}
	if name == "" {
		return nil
	}
	bp := p.cloneBinder.Load()
	if bp == nil || *bp == nil {
		return fmt.Errorf("cloudpublisher: run %s clones %s with %q, and this publisher has no clone credential binder to decide which origins that credential may reach — refusing rather than sealing an unbound forge credential", runID, repoURL, name)
	}
	r := resolved[name]
	origins, err := (*bp)(ctx, CloneCredentialRequest{
		TenantID:      tenantID,
		SecretName:    name,
		SecretID:      r.SecretID,
		BindingHosts:  r.BindingHosts,
		RepoURL:       repoURL,
		ForgeProvider: target.forgeProvider,
	})
	if err != nil {
		return fmt.Errorf("cloudpublisher: run %s: bind clone credential %q: %w", runID, name, err)
	}
	if len(origins) == 0 {
		return fmt.Errorf("cloudpublisher: run %s: clone credential %q is bound to no origin", runID, name)
	}
	cc := &secrets.CloneCredential{
		Name:    name,
		Token:   bundle.GenericSecrets[name],
		Origins: append([]string(nil), origins...),
		Ref:     r.SecretID,
	}
	if err := cc.AllowsURL(repoURL); err != nil {
		return fmt.Errorf("cloudpublisher: run %s clones with %q, and its repository URL is refused: %v — launch on a repository of the forge the credential belongs to, or pin that repository's own connection credential: %w", runID, name, err, ErrCloneOutsideCredentialOrigins)
	}
	// A forge that mints per-run tokens gives the run its own, narrowed to
	// its repository and its push allowance, in place of the stored
	// connection-wide value. Same provenance, so the same origins.
	if mp := p.cloneMinter.Load(); mp != nil && *mp != nil {
		grant, minted, err := (*mp)(ctx, RunCloneTokenRequest{
			TenantID:   tenantID,
			RunID:      runID,
			SecretName: name,
			SecretID:   r.SecretID,
			RepoURL:    repoURL,
			GitPush:    secrets.GitPushFromRun(target.gitPush),
			// Read from the stored allowance the launch decided from the
			// served manifest and workflow, never from launch vars.
			RepositoryWrite: target.gitPush != nil && target.gitPush.RepositoryWrite,
		})
		if err != nil {
			return fmt.Errorf("cloudpublisher: run %s: mint its own clone token for %q: %w", runID, name, err)
		}
		if minted {
			if strings.TrimSpace(grant.Token) == "" || grant.Ref == "" {
				return fmt.Errorf("cloudpublisher: run %s: the per-run clone token minted for %q came back without its value or its record", runID, name)
			}
			cc.Token = grant.Token
			cc.Ref = grant.Ref
			cc.ExpiresAt = grant.ExpiresAt
		}
	}
	bundle.CloneCredential = cc
	return nil
}

// sealGitPush places the run's stored push allowance beside the clone
// credential it governs; SealRunBundle refuses a malformed one. A run with no
// clone credential, or no stored allowance, seals none: nothing it could
// push with, or nothing it may push.
func sealGitPush(target cloneTarget, bundle *secrets.RunBundle) {
	if bundle.CloneCredential == nil || target.gitPush == nil {
		return
	}
	bundle.GitPush = secrets.GitPushFromRun(target.gitPush)
}
