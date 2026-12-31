package secrets

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// CloneCredentialRemedy is what a refusal of a declared clone credential
// tells its author.
const CloneCredentialRemedy = "remove the secret declaration: the server resolves and seals a repo-targeted run's clone credential itself, " +
	"from the forge connection or the forge_token pin, and never mounts it as a file or an env var; " +
	"forge reads and writes go through the run's capabilities"

// ErrCloneCredentialDeclared identifies a workflow refused because it
// declares a secret under a clone credential name (CloneCredentialNames): the
// forge token never reaches a run as a declared secret, so a declaration
// would either mount it or silently stay empty.
var ErrCloneCredentialDeclared = errors.New("workflow declares a clone credential as a secret")

// RefuseDeclaredCloneCredentials refuses a workflow whose declared secrets
// (declared, keyed by name) include any of CloneCredentialNames, whatever
// the declaration says (inline or not, file or env, optional or required).
// Every launch chokepoint calls it on the workflow it serves.
func RefuseDeclaredCloneCredentials[V any](declared map[string]V) error {
	var found []string
	for name := range declared {
		if slices.Contains(CloneCredentialNames, name) {
			found = append(found, name)
		}
	}
	if len(found) == 0 {
		return nil
	}
	sort.Strings(found)
	return fmt.Errorf("%w: it declares %s; %s", ErrCloneCredentialDeclared, strings.Join(found, ", "), CloneCredentialRemedy)
}

// ErrCloneCredentialAsGenericSecret identifies a run bundle that carries a
// clone credential name among its generic secrets: the clone credential
// travels in RunBundle.CloneCredential only, and a generic secret is
// mounted into the run.
var ErrCloneCredentialAsGenericSecret = errors.New("secrets: a clone credential travels as a generic secret")

// CheckNoGenericCloneCredential refuses a bundle whose GenericSecrets,
// GenericSecretRefs or GenericSecretHosts holds an entry under any of
// CloneCredentialNames. SealRunBundle runs it on the producer side; the
// runner runs it at claim on what it opened, so a bundle sealed by a
// publisher that still copied the token is refused rather than mounted.
func (b RunBundle) CheckNoGenericCloneCredential() error {
	for _, name := range CloneCredentialNames {
		_, inSecrets := b.GenericSecrets[name]
		_, inRefs := b.GenericSecretRefs[name]
		_, inHosts := b.GenericSecretHosts[name]
		if inSecrets || inRefs || inHosts {
			return fmt.Errorf("%w: the bundle's generic secrets carry %q — the run receives its forge token as its clone credential only, never mounted", ErrCloneCredentialAsGenericSecret, name)
		}
	}
	return nil
}
