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

	"github.com/iterion-cloud/iterion/pkg/runtime"
	"github.com/iterion-cloud/iterion/pkg/secrets"
)

// cloneCredentialToken returns the name of the secret this run's git
// operations authenticate with and its token, both empty when the run carries
// none. The bundle's CloneCredential — the token the server resolved itself
// and bound to the origins it may reach — is the only source: a generic
// secret is never read for git auth (a bundle carrying one under a clone
// credential name is refused at claim, refuseGenericCloneCredential).
func cloneCredentialToken(ctx context.Context) (name, token string) {
	creds, ok := secrets.CredentialsFromContext(ctx)
	if !ok {
		return "", ""
	}
	if c := creds.Clone; c != nil && strings.TrimSpace(c.Token) != "" {
		return c.Name, c.Token
	}
	return "", ""
}

// ErrCloneHostOutsideCredentialLock identifies a clone refused because the
// repository's origin is outside the clone credential's bound origins.
var ErrCloneHostOutsideCredentialLock = errors.New("clone host outside the clone credential's host lock")

// refuseCloneOutsideCredentialHosts refuses a repo-targeted run whose clone
// credential's exact origins do not include the repository URL's scheme,
// host and port. The URL comes from the launch — a trigger event, a connector
// payload, a webhook body — and the clone presents the credential to that
// origin, so a forge connection's token pinned for its repository would
// otherwise authenticate to whatever host the event named. Every launch lane
// clones here, so this is the one point that holds for all of them. No
// credential passes; an empty origin list refuses every URL.
func refuseCloneOutsideCredentialHosts(ctx context.Context, repoURL string) error {
	creds, _ := secrets.CredentialsFromContext(ctx)
	c := creds.Clone
	if c == nil || strings.TrimSpace(c.Token) == "" {
		return nil
	}
	if err := c.AllowsURL(repoURL); err != nil {
		return &runtime.RuntimeError{
			Code:    runtime.ErrCodeWorkspaceSafety,
			Message: fmt.Sprintf("this repo-targeted run's clone credential %q does not reach the repository URL (%v) — the clone was refused before git presented the credential", c.Name, err),
			Hint:    "launch the run on a repository of the forge the credential belongs to, or pin the forge credential of that repository's own connection",
			Cause:   ErrCloneHostOutsideCredentialLock,
		}
	}
	return nil
}

// refuseGenericCloneCredential refuses, at claim, a bundle that carries a
// clone credential name among its generic secrets (a publisher that still
// mounted the forge token, a mixed fleet): such a value would be mounted into
// the run, which receives its forge token as its clone credential only.
func refuseGenericCloneCredential(bundle secrets.RunBundle) error {
	if err := bundle.CheckNoGenericCloneCredential(); err != nil {
		return fmt.Errorf("runner: refusing the run's sealed bundle: %w", err)
	}
	return nil
}
