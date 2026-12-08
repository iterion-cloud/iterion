package connection

import (
	"errors"
	"fmt"
	"strings"
)

// The token kinds a pat connection never holds, recognised by prefix. The
// same policy refuses them when a human pastes one (the server's connect and
// PATCH pat routes) and when a stored pat connection's token is opened for
// use (ForgeAdminToken), so a token stored before the policy is not served
// either.

// PATTokenRemedy names what a team pastes instead of a refused token.
const PATTokenRemedy = "paste a token made for iterion: on GitHub a fine-grained personal access token (github_pat_…) " +
	"limited to the repositories iterion serves, or a classic personal access token with an expiry and only the scopes " +
	"iterion needs, or connect in GitHub App mode (mode=app); on GitLab a personal, project or group access token with an expiry"

// patAppModeRemedy is the remedy for a token only the App mode renews.
const patAppModeRemedy = "connect in GitHub App mode (mode=app): iterion then mints the installation's tokens itself"

// patPersonalReach is why a per-person session token is refused.
const patPersonalReach = "a person's own session token, with their whole account's reach — it is not stored as a team credential"

// PATRefusal is a pat token refused by its shape. It names the token kind
// and its prefix, never the token.
type PATRefusal struct {
	Prefix string // the prefix that identified the token kind
	Kind   string // what the token is, e.g. "a GitHub OAuth user token"
	Why    string // why a pat connection does not hold it
	Remedy string // what to use instead
}

func (r *PATRefusal) Error() string {
	return fmt.Sprintf("this is %s (%s…): %s; %s", r.Kind, r.Prefix, r.Why, r.Remedy)
}

// refusedPATKinds are the GitHub token kinds a pat connection never holds,
// whatever its provider:
//   - gho_, an OAuth App user token (what `gh auth login` stores), and ghu_,
//     a GitHub App user-to-server token, act as the human with the reach of
//     their whole account;
//   - ghs_, a GitHub App installation token, is minted for one installation
//     and lives one hour: stored, it dies before any bot uses it, and only
//     the App mode renews it.
var refusedPATKinds = []PATRefusal{
	{Prefix: "gho_", Kind: "a GitHub OAuth user token", Why: patPersonalReach, Remedy: PATTokenRemedy},
	{Prefix: "ghu_", Kind: "a GitHub App user-to-server token", Why: patPersonalReach, Remedy: PATTokenRemedy},
	{Prefix: "ghs_", Kind: "a GitHub App installation token",
		Why:    "short-lived (one hour) and minted by the App for one installation — it is not stored as a connection token",
		Remedy: patAppModeRemedy},
}

// issuerPrefixes are, per provider that issues them, the token prefixes
// that identify a token as that forge's: GitHub's documented token prefixes
// and GitLab's (docs.gitlab.com, "Token prefixes"). Forgejo tokens carry no
// prefix. A pat connection holds only a token its own provider issued.
var issuerPrefixes = map[Provider][]string{
	ProviderGitHub: {"ghp_", "github_pat_", "gho_", "ghu_", "ghs_", "ghr_"},
	ProviderGitLab: {"glpat-", "gloas-", "gldt-", "glrt-", "glcbt-", "glptt-", "glft-", "glimt-", "glagent-", "glsoat-"},
}

// issuerNames is how a refusal names a provider.
var issuerNames = map[Provider]string{ProviderGitHub: "GitHub", ProviderGitLab: "GitLab"}

// PATPrefixRefusal refuses, by shape, a token a pat connection of provider
// must not hold: a refusedPATKinds kind, or a token another forge issued —
// iterion would present it to an instance that did not issue it. The error
// is a *PATRefusal; nil admits the token on its shape.
func PATPrefixRefusal(provider Provider, token string) error {
	for i := range refusedPATKinds {
		if strings.HasPrefix(token, refusedPATKinds[i].Prefix) {
			r := refusedPATKinds[i]
			return &r
		}
	}
	for issuer, prefixes := range issuerPrefixes {
		if issuer == provider {
			continue
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(token, prefix) {
				return &PATRefusal{
					Prefix: prefix,
					Kind:   "a " + issuerNames[issuer] + " token",
					Why:    fmt.Sprintf("issued by %s, but this connection's provider is %s — iterion would present it to an instance that did not issue it", issuerNames[issuer], provider),
					Remedy: fmt.Sprintf("paste a token the %s instance issued, or connect with provider=%s", provider, issuer),
				}
			}
		}
	}
	return nil
}

// ErrStoredPATRefused is wrapped by ForgeAdminToken when a pat connection's
// stored token is one PATPrefixRefusal refuses.
var ErrStoredPATRefused = errors.New("stored personal access token refused")

// StoredPATRefusal applies PATPrefixRefusal to a token a pat connection
// holds (its sealed token, or the managed secret that copies it), naming
// the connection and the remedy for a token already stored. nil for any
// other kind of connection, and for an admitted token.
func StoredPATRefusal(conn ForgeConnection, token string) error {
	if conn.Kind != KindPAT {
		return nil
	}
	var r *PATRefusal
	if !errors.As(PATPrefixRefusal(conn.Provider, token), &r) {
		return nil
	}
	return fmt.Errorf("%w: forge connection %s holds %s (%s…) as its personal access token: %s; "+
		"replace the token through the connection's PATCH with the field \"pat\" (%s), or reconnect in GitHub App mode (mode=app)",
		ErrStoredPATRefused, conn.ID, r.Kind, r.Prefix, r.Why, r.Remedy)
}
