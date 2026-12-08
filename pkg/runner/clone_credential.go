// The clone credential: which secret a repo-targeted cloud run clones and
// pushes with, and which hosts it may present it to.
//
// The runner holds that token in memory and presents it only from host-side
// git commands, through their environment (runGitAuthEnv): the clone keeps
// no credential store and no credential.helper, and the agent's git reaches
// the forge through the run's git gateway. The token therefore spends no
// sink of the workspace, and its `sinks:` declaration has nothing to grant
// here.
//
// Detached from the package clause on purpose: pkg/runner's own doc lives in
// loop.go, and the generated package map reads the alphabetically FIRST
// file's package comment — a second one here would describe the whole runner
// as its clone credential (docs/references/map-packages.md).

package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/SocialGouv/iterion/pkg/runtime"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

// cloneCredentialNames is the name precedence a run's forge token is read
// by, highest first, when the bundle carries no CloneCredential. One list for
// every reader — the clone's token pick, the host-side pushes, the mid-run
// rotation's store ref and the host lock below — and the publisher's (it
// seals the clone credential from the same list), so the secret whose host
// lock is judged, the secret the rotation refreshes and the secret git
// authenticates with are the SAME secret: two independent walks over these
// names answer differently as soon as a run carries two of them.
var cloneCredentialNames = secrets.CloneCredentialNames

// cloneCredentialToken returns the name of the declared secret this run's
// git operations authenticate with and its token, both empty when the run
// carries none. The bundle's CloneCredential — the token the server bound to
// the origins it may reach — comes first; a bundle without one falls back to
// the generic secrets, by value: a run can carry a snapshot-only forge_token
// beside a ref'd gitlab_token, and it is the value git spends.
func cloneCredentialToken(ctx context.Context) (name, token string) {
	creds, ok := secrets.CredentialsFromContext(ctx)
	if !ok {
		return "", ""
	}
	if c := creds.Clone; c != nil && strings.TrimSpace(c.Token) != "" {
		return c.Name, c.Token
	}
	for _, candidate := range cloneCredentialNames {
		if tok := creds.GenericSecret(candidate); strings.TrimSpace(tok) != "" {
			return candidate, tok
		}
	}
	return "", ""
}

// ErrCloneHostOutsideCredentialLock identifies a clone refused because the
// repository's host is outside the clone credential's sealed host lock.
var ErrCloneHostOutsideCredentialLock = errors.New("clone host outside the clone credential's host lock")

// refuseCloneOutsideCredentialHosts refuses a repo-targeted run whose clone
// credential carries a sealed host lock (the bundle's GenericSecretHosts:
// the secret's own AllowedHosts, intersected with a binding's) that does not
// name the repository URL's exact host[:port]. The URL comes from the launch — a trigger
// event, a connector payload, a webhook body — and the clone presents the
// credential to that host, so a forge connection's token pinned for its
// repository would otherwise authenticate to whatever host the event named.
// Every launch lane clones here, so this is the one point that holds for
// all of them. A credential without a lock, or no credential, passes.
//
// A bundle's CloneCredential is judged on its exact origins instead: the
// repository URL's scheme, host and port must be one of them, and an empty
// list refuses every URL.
func refuseCloneOutsideCredentialHosts(ctx context.Context, repoURL string) error {
	name, tok := cloneCredentialToken(ctx)
	if name == "" || tok == "" {
		return nil
	}
	creds, _ := secrets.CredentialsFromContext(ctx)
	if c := creds.Clone; c != nil && c.Token == tok {
		if err := c.AllowsURL(repoURL); err != nil {
			return &runtime.RuntimeError{
				Code:    runtime.ErrCodeWorkspaceSafety,
				Message: fmt.Sprintf("this repo-targeted run's clone credential %q does not reach the repository URL (%v) — the clone was refused before git presented the credential", name, err),
				Hint:    "launch the run on a repository of the forge the credential belongs to, or pin the forge credential of that repository's own connection",
				Cause:   ErrCloneHostOutsideCredentialLock,
			}
		}
		return nil
	}
	hosts := creds.GenericHosts[name]
	if len(hosts) == 0 {
		return nil
	}
	// Exact host[:port] equality, the rule the server bound the lock by:
	// never secretguard's parent-domain, port-blind rule, under which a lock
	// on git.example would admit x.git.example and git.example:8443.
	host, err := secrets.RepoURLHostPort(repoURL)
	if err != nil {
		return fmt.Errorf("runner: read the host of the repository URL to check clone credential %q against its host lock: %w", name, err)
	}
	for _, h := range hosts {
		if secrets.CanonicalHostPort(h) == host {
			return nil
		}
	}
	return &runtime.RuntimeError{
		Code: runtime.ErrCodeWorkspaceSafety,
		Message: fmt.Sprintf("this repo-targeted run clones from host %q with secret %q, whose host lock [%s] does not cover that host — the clone was refused before git presented the credential",
			host, name, strings.Join(hosts, ", ")),
		Hint:  "launch the run on a repository of the forge the credential belongs to, or pin the forge credential of that repository's own connection",
		Cause: ErrCloneHostOutsideCredentialLock,
	}
}
