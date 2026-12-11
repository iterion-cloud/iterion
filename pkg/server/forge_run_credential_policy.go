package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// On GitHub only a GitHub App connection serves runs: its installation
// tokens are minted by iterion, short-lived and bounded to the installation.
// A PAT or OAuth connection holds a person's own long-lived token, with the
// reach of their account, and a run hands its forge credential to an agent
// whose shell can read it. New GitHub PAT and OAuth connections are refused;
// existing ones keep their server-side uses, are reported degraded, and no
// run receives their token. A GitLab OAuth connection's own token is the
// authorising person's too: it is flagged, not refused.

// githubAppRunRemedy is what a refusal of a GitHub personal token names.
const githubAppRunRemedy = "migrate to a GitHub App connection: connect GitHub in App mode (mode=app), " +
	"enable the repository on it so its runs receive the App's installation token, " +
	"and remove the personal-token connection or secret"

// gitlabOAuthRunFlagRemedy is what the GitLab OAuth flag recommends.
const gitlabOAuthRunFlagRemedy = "reconnect it posting as project bots (bot_identity=project_token) so runs receive a per-repository bot token instead"

// githubPersonalConnectRefusal refuses creating a GitHub connection of a
// mode other than the App mode. nil for any other provider or mode.
func githubPersonalConnectRefusal(provider forge.Provider, mode string) error {
	if provider != forge.ProviderGitHub {
		return nil
	}
	var kind string
	switch mode {
	case "pat":
		kind = "personal access token"
	case "oauth", "":
		kind = "OAuth"
	default:
		return nil
	}
	return fmt.Errorf("a GitHub %s connection is refused: it holds a person's own long-lived token, and on GitHub only a GitHub App connection serves runs — connect GitHub in App mode (mode=app)", kind)
}

// githubConnectionKindLabel names a GitHub connection kind in a refusal.
func githubConnectionKindLabel(k forge.Kind) string {
	switch k {
	case forge.KindPAT:
		return "personal access token"
	case forge.KindOAuthApp:
		return "OAuth"
	default:
		return string(k)
	}
}

// forgeConnectionRunRefusal refuses a connection whose token no run
// receives: a GitHub connection of any kind but the App's. The error wraps
// cloudpublisher.ErrRunForgeCredentialRefused and names the remedy.
func forgeConnectionRunRefusal(conn forge.Connection) error {
	if conn.Provider != forge.ProviderGitHub || conn.Kind == forge.KindGitHubApp {
		return nil
	}
	return fmt.Errorf("%w: forge connection %s is a GitHub %s connection, whose token is a person's own and no run receives on GitHub — %s",
		cloudpublisher.ErrRunForgeCredentialRefused, conn.ID, githubConnectionKindLabel(conn.Kind), githubAppRunRemedy)
}

// forgeConnectionRunFlag is the notice for a GitLab OAuth connection whose
// own token reaches runs (one that does not mint project bots), "" for any
// other connection.
func forgeConnectionRunFlag(conn forge.Connection) string {
	if conn.Provider != forge.ProviderGitLab || conn.Kind != forge.KindOAuthApp || conn.MintsProjectBots() {
		return ""
	}
	return fmt.Sprintf("forge connection %s is a GitLab OAuth connection: its runs receive the authorising account's own token — %s", conn.ID, gitlabOAuthRunFlagRemedy)
}

// forgeConnectionRunPosture is what the connection views report about the
// runs a connection serves: "refused" or "flagged" with the reason, "" for a
// connection that serves runs as it is.
func forgeConnectionRunPosture(conn forge.Connection) (posture, reason string) {
	if err := forgeConnectionRunRefusal(conn); err != nil {
		return "refused", err.Error()
	}
	if flag := forgeConnectionRunFlag(conn); flag != "" {
		return "flagged", flag
	}
	return "", ""
}

// forgeConnectionView is a connection as the connection views serve it: a
// connection whose token no run receives reads degraded with the reason,
// whatever its stored status says — the stored row is untouched, so its
// server-side uses and its refresh are unchanged.
type forgeConnectionView struct {
	forge.Connection
	// RunCredential is "refused" or "flagged" (forgeConnectionRunPosture),
	// absent for a connection that serves runs as it is.
	RunCredential       string `json:"run_credential,omitempty"`
	RunCredentialReason string `json:"run_credential_reason,omitempty"`
}

// viewForgeConnection derives conn's view.
func viewForgeConnection(conn forge.Connection) forgeConnectionView {
	v := forgeConnectionView{Connection: conn}
	v.RunCredential, v.RunCredentialReason = forgeConnectionRunPosture(conn)
	if v.RunCredential == "refused" && conn.Status == forge.StatusActive {
		v.Status = forge.StatusDegraded
		v.StatusReason = v.RunCredentialReason
	}
	return v
}

// RunForgeSecretsVetter is the publisher's run forge secrets vetter
// (cloudpublisher.SetRunForgeSecretsVetter).
func (s *Server) RunForgeSecretsVetter() cloudpublisher.RunForgeSecretsVetter {
	return s.vetRunForgeSecrets
}

// modelReachRemedy is what a refusal of a credential within a model's reach
// names.
const modelReachRemedy = "read or act through iterion's server-side surfaces instead of a token in the run " +
	"(the run's forge read and write capabilities, a connector action, a host-side registry login), " +
	"or declare the secret only in a workflow with no model-driven node"

// securityReadRunRemedy is what a refusal of a dependabot_tokens secret
// iterion does not maintain names.
const securityReadRunRemedy = "enable security read on a GitHub App connection so iterion maintains the team's map, " +
	"and remove any user-scoped or hand-set secret of that name"

// issuedTokenRemedy is, per issuer, what a refusal of a forge token iterion
// did not provide names.
func issuedTokenRemedy(issuer forge.Provider) string {
	if issuer == forge.ProviderGitHub {
		return githubAppRunRemedy
	}
	return "connect the forge (a forge connection) so iterion provides the run's own token, " +
		"or read through iterion's server-side surfaces, and remove the secret"
}

// managedFreeNameRemedy is what a refusal of a connection-managed secret
// resolved under a non-clone name names.
const managedFreeNameRemedy = "declare the forge credential under forge_token (or the bot's manifest forge.secret), " +
	"or act on the forge through the run's server-side forge capabilities; remove the binding or workflow secret that names the managed record under another name"

// runSecretSource names where a vetted secret's value came from.
func runSecretSource(sec cloudpublisher.RunForgeSecret) string {
	if sec.SecretID == "" {
		return "a value no record holds"
	}
	return "record " + sec.SecretID
}

// vetRunForgeSecrets refuses a run that would receive a credential of a
// kind no run receives, and flags the ones served with a notice. Each
// resolved secret, whatever its name, is judged in this order:
//   - a forge, tracker or registry credential
//     (secrets.ModelReachCredentialNames) is refused in a model-driven workflow (req.ModelDriven);
//   - dependabot_tokens is served only as the map iterion's security-read
//     flow maintains (forge.IsIterionSecurityReadSecret), resolved at team
//     tier: its values are installation tokens iterion mints;
//   - a secret a connection manages is judged by that connection: a GitHub
//     PAT or OAuth connection is refused (forgeConnectionRunRefusal); a pat
//     connection holding a token of a refused kind is refused
//     (connection.StoredPATRefusal), the value judged being the one the run
//     would receive; a GitLab OAuth connection's own token is flagged. Under
//     a clone credential name (secrets.CloneCredentialNames) it is the
//     run's forge credential iterion provides, and is served; under any
//     other name it is refused whatever its value's shape — the provenance
//     decides, since a Forgejo, GitLab OAuth or self-hosted token carries
//     no prefix a value scan would see;
//   - any other value carrying a GitHub- or GitLab-issued token
//     (connection.FindForgeIssuedToken: bare, inside a JSON document, or
//     embedded) is refused: iterion did not provide it;
//   - a hand-entered forge credential (secrets.CloneCredentialNames) is
//     refused when the run is on GitHub (a GitHub lane, or a laneless run
//     cloning a GitHub forge): no GitHub token but an App's installation
//     token reaches a run, and only an App connection's managed secret
//     carries one.
func (s *Server) vetRunForgeSecrets(ctx context.Context, req cloudpublisher.RunForgeSecretsRequest) ([]string, error) {
	var warnings []string
	for _, sec := range req.Secrets {
		if req.ModelDriven && slices.Contains(secrets.ModelReachCredentialNames, sec.Name) {
			return nil, fmt.Errorf("%w: secret %s (%s) is a forge, tracker or registry credential, and this workflow holds a node a model drives, whose shell reads every secret the run mounts; %s",
				cloudpublisher.ErrRunForgeCredentialRefused, sec.Name, runSecretSource(sec), modelReachRemedy)
		}
		if sec.Name == forge.SecurityReadSecretName {
			own, err := s.isIterionSecurityReadResolution(ctx, req.TenantID, sec)
			if err != nil {
				return nil, fmt.Errorf("vet secret %s: %w", sec.Name, err)
			}
			if !own {
				return nil, fmt.Errorf("%w: secret %s (%s, resolved at %s tier) is not the team map iterion's security-read flow maintains — only that map, resolved at team tier, reaches a run; %s",
					cloudpublisher.ErrRunForgeCredentialRefused, sec.Name, runSecretSource(sec), scopeLabel(sec.Scope), securityReadRunRemedy)
			}
			continue
		}
		owner, managed, err := s.forgeSecretOwner(ctx, req.TenantID, sec.SecretID)
		if err != nil {
			return nil, err
		}
		if managed {
			if err := forgeConnectionRunRefusal(owner); err != nil {
				return nil, fmt.Errorf("secret %s (record %s): %w", sec.Name, sec.SecretID, err)
			}
			if err := connection.StoredPATRefusal(owner, sec.Value); err != nil {
				return nil, fmt.Errorf("%w: secret %s (record %s) is the managed copy of a stored token of a refused kind: %w",
					cloudpublisher.ErrRunForgeCredentialRefused, sec.Name, sec.SecretID, err)
			}
			if sec.SecretID == owner.ManagedSecretID {
				if flag := forgeConnectionRunFlag(owner); flag != "" {
					warnings = append(warnings, fmt.Sprintf("secret %s: %s", sec.Name, flag))
				}
			}
			if !slices.Contains(secrets.CloneCredentialNames, sec.Name) {
				return nil, fmt.Errorf("%w: secret %s (record %s) is the token forge connection %s manages, resolved under a name that is no clone credential name (%s) — a connection's token reaches a run only as the run's forge credential, never under a free name; %s",
					cloudpublisher.ErrRunForgeCredentialRefused, sec.Name, sec.SecretID, owner.ID, strings.Join(secrets.CloneCredentialNames, ", "), managedFreeNameRemedy)
			}
			continue
		}
		if tok, ok := connection.FindForgeIssuedToken(sec.Value); ok {
			return nil, fmt.Errorf("%w: secret %s (%s) is carrying a %s-issued token (%s…) in %s, which iterion did not provide — a run receives only the forge credential iterion provides it; %s",
				cloudpublisher.ErrRunForgeCredentialRefused, sec.Name, runSecretSource(sec), tok.IssuerName(), tok.Prefix, tok.Where, issuedTokenRemedy(tok.Issuer))
		}
		if !slices.Contains(secrets.CloneCredentialNames, sec.Name) {
			continue
		}
		why, err := s.githubHandEnteredReason(req)
		if err != nil {
			return nil, fmt.Errorf("vet secret %s: %w", sec.Name, err)
		}
		if why != "" {
			return nil, fmt.Errorf("%w: secret %s (%s) is a hand-entered forge credential %s — on GitHub no run receives a long-lived personal token; %s",
				cloudpublisher.ErrRunForgeCredentialRefused, sec.Name, runSecretSource(sec), why, githubAppRunRemedy)
		}
	}
	return warnings, nil
}

// isIterionSecurityReadResolution reports whether sec is the team's
// dependabot_tokens map iterion maintains, resolved at team tier: a
// user-scoped secret of that name outranks the team's at resolution, and a
// hand-set one holds a person's tokens.
func (s *Server) isIterionSecurityReadResolution(ctx context.Context, tenantID string, sec cloudpublisher.RunForgeSecret) (bool, error) {
	if sec.Scope != "team" || sec.SecretID == "" {
		return false, nil
	}
	if s.genericSecrets == nil {
		return false, fmt.Errorf("no generic secret store is wired to read record %s's provenance", sec.SecretID)
	}
	rec, err := s.genericSecrets.Get(store.WithTenant(ctx, tenantID), sec.SecretID)
	if err != nil {
		return false, fmt.Errorf("read record %s's provenance: %w", sec.SecretID, err)
	}
	return forge.IsIterionSecurityReadSecret(rec, tenantID), nil
}

// scopeLabel names a resolution tier in a refusal.
func scopeLabel(scope string) string {
	if scope == "" {
		return "no"
	}
	return scope
}

// githubHandEnteredReason says why a hand-entered forge credential is a
// GitHub personal token for req's run, "" when it is not: the lane is
// GitHub's, or a laneless run clones a repository on a GitHub forge
// (github.com, or an operator-listed GitHub host). A value carrying a
// forge's token prefix is refused before (connection.FindForgeIssuedToken).
func (s *Server) githubHandEnteredReason(req cloudpublisher.RunForgeSecretsRequest) (string, error) {
	switch forge.Provider(req.ForgeProvider) {
	case forge.ProviderGitHub:
		return "on a GitHub lane", nil
	case "":
	default:
		return "", nil
	}
	if strings.TrimSpace(req.RepoURL) == "" {
		return "", nil
	}
	strict := s.outboundStrict()
	repoOrigin, err := parseForgeOrigin(req.RepoURL, strict)
	if err != nil {
		// Not a forge origin at all: the clone credential binder refuses
		// the launch with that cause.
		return "", nil
	}
	cred, err := forgeCredentialForHandEnteredSecret("", "", strict, forge.ProviderGitHub)
	if err != nil {
		return "", err
	}
	if !cred.allowsOrigin(repoOrigin) {
		return "", nil
	}
	return "cloning a repository on a GitHub forge", nil
}
