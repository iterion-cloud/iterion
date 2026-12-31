package cloudpublisher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// CloneCredentialRequest is what the publisher asks the server to bind: the
// stored secret a repo-targeted run would clone with, as the run's secret
// resolution found it. Never the token — the binding is decided from the
// secret's provenance, not from its value.
type CloneCredentialRequest struct {
	TenantID string
	// SecretName is the clone credential name the server resolved
	// (secrets.CloneCredentialNames).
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
	// SecretName is the clone credential name the server resolved
	// (secrets.CloneCredentialNames).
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

// ErrWriteRunWithoutCloneCredential identifies a repo-targeted launch refused
// because its stored push allowance writes the repository (a push mode other
// than none, or RepositoryWrite) and no clone credential resolves for it. The
// refusal also wraps secrets.ErrRequiredSecretUnresolved.
var ErrWriteRunWithoutCloneCredential = errors.New("a run that writes its repository resolved no clone credential")

// writeRunRemedy is what ErrWriteRunWithoutCloneCredential tells the operator.
const writeRunRemedy = "connect the forge (a forge connection) or pin forge_token for this bot"

// runWrites reports whether a stored push allowance writes the repository.
func runWrites(gp *store.RunGitPush) bool {
	if gp == nil {
		return false
	}
	return (gp.Mode != "" && gp.Mode != string(secrets.GitPushNone)) || gp.RepositoryWrite
}

// resolveCloneCredential resolves a trusted repo-targeted run's clone
// credential itself: secrets.CloneCredentialNames in precedence order, over
// the cascade every workflow secret walks (the launch's pins, the bot's
// bindings, the owner's and the team's records), whatever the workflow
// declares. It returns the first name that resolves a value, "" when none
// does. A name of higher precedence whose candidate could not be read (the
// binding or pin that answers it exists, secrets.ResolveGenericWithBindingsReport)
// refuses the launch, writing or not: the run goes neither anonymously nor
// with a lower name's credential in its place (#3857), and the refusal is not
// secrets.ErrRequiredSecretUnresolved, so an automatic resume is retried. A
// run that names no repository resolves none; a run that writes its
// repository and resolves none is refused (ErrWriteRunWithoutCloneCredential),
// any other clones anonymously.
func (p *Publisher) resolveCloneCredential(ctx context.Context, runID, tenantID, ownerID, botID string, secretOverrides map[string]string, target cloneTarget) (string, secrets.GenericResolution, error) {
	repoURL := strings.TrimSpace(target.repoURL)
	if repoURL == "" {
		return "", secrets.GenericResolution{}, nil
	}
	if p.genericSecrets != nil {
		resolved, unreadable, err := secrets.ResolveGenericWithBindingsReport(ctx, p.genericSecrets, p.botBindings, tenantID, ownerID, botID, secrets.CloneCredentialNames, secretOverrides, p.sealer, p.credentialUses(), p.logger)
		if err != nil {
			return "", secrets.GenericResolution{}, fmt.Errorf("cloudpublisher: run %s: resolve its clone credential: %w", runID, err)
		}
		for _, name := range secrets.CloneCredentialNames {
			if r, ok := resolved[name]; ok && strings.TrimSpace(string(r.Plaintext)) != "" {
				return name, r, nil
			}
			if rerr, ok := unreadable[name]; ok {
				return "", secrets.GenericResolution{}, fmt.Errorf("cloudpublisher: run %s clones %s and its clone credential %q could not be read — the binding or pin that answers it exists, and neither an anonymous clone nor a lower credential stands in for it: %w", runID, repoURL, name, rerr)
			}
		}
	}
	if !runWrites(target.gitPush) {
		return "", secrets.GenericResolution{}, nil
	}
	// Also secrets.ErrRequiredSecretUnresolved: nothing resolves, so an
	// automatic resume ends here and waits for an operator, as a required
	// secret that resolves to nothing does.
	return "", secrets.GenericResolution{}, fmt.Errorf("cloudpublisher: run %s writes %s (push mode %q, repository write %v) and no clone credential resolves for it (%s): %w (%w); %s",
		runID, repoURL, target.gitPush.Mode, target.gitPush.RepositoryWrite, strings.Join(secrets.CloneCredentialNames, ", "), ErrWriteRunWithoutCloneCredential, secrets.ErrRequiredSecretUnresolved, writeRunRemedy)
}

// sealCloneCredential binds the clone credential of a repo-targeted run
// (name, resolved by resolveCloneCredential) to the origins its provenance
// allows, refuses the launch when the run's repository URL is on none of
// them, and seals it in the bundle's own CloneCredential field — never among
// its generic secrets. A run that names no repository is left untouched.
func (p *Publisher) sealCloneCredential(ctx context.Context, runID, tenantID string, target cloneTarget, bundle *secrets.RunBundle, name string, r secrets.GenericResolution) error {
	repoURL := strings.TrimSpace(target.repoURL)
	if repoURL == "" || name == "" {
		return nil
	}
	bp := p.cloneBinder.Load()
	if bp == nil || *bp == nil {
		return fmt.Errorf("cloudpublisher: run %s clones %s with %q, and this publisher has no clone credential binder to decide which origins that credential may reach — refusing rather than sealing an unbound forge credential", runID, repoURL, name)
	}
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
		Token:   string(r.Plaintext),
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
