package oidc

import (
	"fmt"
	"net/url"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
)

// Binding is what a provider's trust is bound to (ADR-191 §6): the
// connector's configuration, plus the JWKS location a discovery observes.
type Binding = idpbind.Binding

// ClaimMapping names how the generic connector maps an ID token's claims
// onto an account. It changes with any change to that mapping, so a
// binding made under an older mapping no longer matches.
const ClaimMapping = "oidc-claims-v1"

// ConfigBinding is the binding a provider's configuration names: its
// issuer in the bound form, its discovery location, its client and the
// claim mapping, with no JWKS observed. An issuer whose host holds a byte
// outside ASCII is refused: case and Unicode foldings of such a host do
// not match what an HTTP client dials, so no binding is made on it. A client
// id over maxProviderURL bytes makes none either: the trust record, its log
// and its audit rows copy the binding.
func ConfigBinding(issuer, clientID string) (Binding, error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return Binding{}, fmt.Errorf("oidc: issuer %q: %w", issuer, err)
	}
	for i := range len(u.Host) {
		if u.Host[i] >= 0x80 {
			return Binding{}, fmt.Errorf("oidc: issuer %q: the host holds a non-ASCII byte", issuer)
		}
	}
	if len(clientID) > maxProviderURL {
		return Binding{}, fmt.Errorf("oidc: issuer %q: the client id is %d bytes long, over %d", issuer, len(clientID), maxProviderURL)
	}
	bound := idpbind.Issuer(issuer)
	return Binding{
		Issuer:    bound,
		Discovery: idpbind.Canonical(bound + "/.well-known/openid-configuration"),
		ClientID:  clientID,
		Claims:    ClaimMapping,
	}, nil
}
