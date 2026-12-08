package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/SocialGouv/iterion/pkg/forge"
)

// A token a human pastes into a pat connection becomes a TEAM credential:
// every bot of the team acts with it. The policy below admits only a token
// made for that purpose — never a person's own session token, never a token
// that outlives its purpose, never one that can administer more than
// iterion's work needs.

// patTokenRemedy names what a team pastes instead of a refused token.
const patTokenRemedy = "paste a token made for iterion: on GitHub a fine-grained personal access token (github_pat_…) " +
	"limited to the repositories iterion serves, or a classic personal access token with an expiry and only the scopes " +
	"iterion needs, or connect in GitHub App mode (mode=app); on GitLab a personal, project or group access token with an expiry"

// personalReach is why a per-person session token is refused.
const personalReach = "a person's own session token, with their whole account's reach — it is not stored as a team credential"

// refusedTokenPrefixes are the GitHub token kinds a pat connection never
// stores, recognised by prefix, each with why and what to do instead:
//   - gho_, an OAuth App user token (what `gh auth login` stores), and ghu_,
//     a GitHub App user-to-server token, act as the human with the reach of
//     their whole account;
//   - ghs_, a GitHub App installation token, is minted for one installation
//     and lives one hour: stored, it dies before any bot uses it, and only
//     the App mode renews it.
var refusedTokenPrefixes = []struct{ prefix, kind, why, remedy string }{
	{"gho_", "a GitHub OAuth user token", personalReach, patTokenRemedy},
	{"ghu_", "a GitHub App user-to-server token", personalReach, patTokenRemedy},
	{"ghs_", "a GitHub App installation token", "short-lived (one hour) and minted by the App for one installation — it is not stored as a connection token",
		"connect in GitHub App mode (mode=app): iterion then mints the installation's tokens itself"},
}

// pastedTokenPrefixRefusal refuses a pasted token by its shape, before it
// leaves iterion. The message names the token kind and never the token.
func pastedTokenPrefixRefusal(token string) error {
	for _, p := range refusedTokenPrefixes {
		if strings.HasPrefix(token, p.prefix) {
			return fmt.Errorf("this is %s (%s…): %s; %s", p.kind, p.prefix, p.why, p.remedy)
		}
	}
	return nil
}

// patAllowedScopes is, per provider, every scope a pasted token may carry:
// what iterion's work needs (repository contents, pull requests, hooks,
// statuses, workflows, board projects, the account read) and nothing that
// administers an organisation, deletes a repository, manages keys,
// packages or runners, or acts as an instance administrator. A scope
// outside the list refuses the token.
var patAllowedScopes = map[forge.Provider][]string{
	forge.ProviderGitHub: {
		"repo", "public_repo", "repo:status", "repo_deployment", "repo:invite", "security_events",
		"admin:repo_hook", "write:repo_hook", "read:repo_hook",
		"workflow", "read:org", "read:user", "user:email",
		"read:discussion", "write:discussion", "read:packages", "read:project", "project",
	},
	forge.ProviderGitLab: {
		"api", "read_api", "read_user", "read_repository", "write_repository", "self_rotate",
	},
}

// pastedTokenFactsRefusal is the scope and expiry policy for a pasted token,
// judged on what the forge answered about it. facts is nil when the
// provider's client cannot describe its token (Forgejo: no introspection
// endpoint and no token expiry): such a token is admitted on its prefix
// alone.
func pastedTokenFactsRefusal(provider forge.Provider, token string, facts *forge.TokenFacts) error {
	if facts == nil {
		return nil
	}
	if facts.Inactive {
		return fmt.Errorf("%s reports this token revoked or inactive; %s", provider, patTokenRemedy)
	}
	if provider == forge.ProviderGitHub && strings.HasPrefix(token, "ghp_") && !facts.ScopesReported {
		return fmt.Errorf("github reported no scopes for this classic token, so its reach cannot be checked; %s", patTokenRemedy)
	}
	if facts.ScopesReported {
		var extra []string
		for _, sc := range facts.Scopes {
			if !slices.Contains(patAllowedScopes[provider], sc) {
				extra = append(extra, sc)
			}
		}
		if len(extra) > 0 {
			return fmt.Errorf("this token carries scopes iterion does not need (%s) — a team credential holds only what its bots use: %s; %s",
				strings.Join(extra, ", "), strings.Join(patAllowedScopes[provider], ", "), patTokenRemedy)
		}
	}
	if facts.ExpiresAt == nil {
		return fmt.Errorf("this token never expires — a stored team credential must; %s", patTokenRemedy)
	}
	return nil
}

// vetPastedForgeToken asks the forge about a pasted token that already
// passed WhoAmI and applies pastedTokenFactsRefusal. It writes the refusal
// and answers false when the token must not be stored.
func (s *Server) vetPastedForgeToken(w http.ResponseWriter, r *http.Request, provider forge.Provider, admin forge.Admin, token string) bool {
	var facts *forge.TokenFacts
	if inspector, ok := admin.(forge.TokenInspector); ok {
		got, err := inspector.InspectToken(r.Context())
		switch {
		case errors.Is(err, forge.ErrTokenNotInspectable):
			httpError(w, http.StatusBadRequest, "%v; %s", err, patTokenRemedy)
			return false
		case errors.Is(err, forge.ErrUnauthorized), errors.Is(err, forge.ErrForbidden):
			httpError(w, http.StatusBadRequest, "%s refused to describe this token (%v); %s", provider, err, patTokenRemedy)
			return false
		case err != nil:
			if !writeForgeUpstreamError(w, err, "could not read the token's scopes and expiry from %s: %v", provider, err) {
				httpError(w, http.StatusBadGateway, "could not read the token's scopes and expiry from %s: %v", provider, err)
			}
			return false
		}
		facts = &got
	}
	if err := pastedTokenFactsRefusal(provider, token, facts); err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return false
	}
	return true
}
