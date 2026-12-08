package connection

import (
	"errors"
	"fmt"
	"slices"
)

// ErrRunValueForgeToken identifies a value a run would receive — a launch
// var, an inline secret's resolved value — refused because it carries a
// GitHub- or GitLab-issued token iterion did not provide.
var ErrRunValueForgeToken = errors.New("forge-issued token in a value a run receives")

// runValueForgeTokenRemedy is what a refusal of such a value names.
const runValueForgeTokenRemedy = "a run receives only the forge credential iterion provides it: connect the forge " +
	"(a forge connection — in App mode on GitHub) so iterion hands the run its own short-lived token, " +
	"or read and write through iterion's server-side surfaces, and remove the token from the launch"

// RunValueForgeTokenRefusal refuses value when it carries a GitHub- or
// GitLab-issued token (FindForgeIssuedToken: the whole value, a string inside
// a JSON document, or embedded at a word boundary). what names the value in
// the refusal (`launch var "x"`); the refusal names the issuer, the prefix
// and where the token sits, never the token. nil admits the value.
func RunValueForgeTokenRefusal(what, value string) error {
	tok, ok := FindForgeIssuedToken(value)
	if !ok {
		return nil
	}
	return fmt.Errorf("%w: %s carries a %s-issued token (%s…) in %s, which iterion did not provide — %s",
		ErrRunValueForgeToken, what, tok.IssuerName(), tok.Prefix, tok.Where, runValueForgeTokenRemedy)
}

// RefreshedValueForgeTokenRefusal refuses fresh — the value a run's secret
// is re-read to from its store record after the launch, at claim or mid-run
// — when it carries a GitHub- or GitLab-issued token of a kind (an issuer
// prefix, ForgeIssuedTokenKinds) that admitted does not list. admitted are
// the kinds of the value the run vetter judged at the launch: the forge
// credential iterion provides keeps its kind when the server re-mints it (an
// App installation token stays ghs_), while a token of another kind — in a
// secret that carried none, or the managed copy of a token replaced by one
// of a refused kind — is a token no vetter judged. what names the secret;
// the refusal names the issuer and the prefix, never the token. nil admits
// the value.
func RefreshedValueForgeTokenRefusal(what string, admitted []string, fresh string) error {
	for _, kind := range ForgeIssuedTokenKinds(fresh) {
		if slices.Contains(admitted, kind) {
			continue
		}
		return fmt.Errorf("%w: %s, re-read from its store record after the launch, carries a %s-issued token (%s…) of a kind its launch value did not carry, which the run vetter never judged — %s",
			ErrRunValueForgeToken, what, issuerNames[issuerOfPrefix(kind)], kind, runValueForgeTokenRemedy)
	}
	return nil
}
