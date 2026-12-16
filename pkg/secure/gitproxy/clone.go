package gitproxy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// UntrustedCloneAllowPrivateEnv is the operator's escape hatch for a
// marketplace whose submissions live on a forge of a private network: "1"
// lifts CloneUntrusted's guard to non-strict, which still admits only the
// submitted host and still resolves it at connect time. Honoured only when
// inherited from the operator's environment: a value a project .env planted
// does not speak for the operator.
const UntrustedCloneAllowPrivateEnv = "ITERION_MARKETPLACE_ALLOW_PRIVATE"

// ErrHTTPSOnly is wrapped by CloneUntrusted's refusal of a source that is not
// an https URL: an ssh connect is made by the ssh client, which the proxy
// does not reach.
var ErrHTTPSOnly = errors.New("gitproxy: a source named by someone who does not own this host is cloned over https only")

// CloneUntrusted shallow-clones a repository named by someone who does not
// own this host (a cloud marketplace submission or download) into dest,
// without links and without git's local transport
// (gitlib.ShallowCloneWithoutLinks). Before git runs, the source must be an
// https URL whose host Resolve admits: strict unless the operator's
// UntrustedCloneAllowPrivateEnv hatch is open. Every git invocation of the
// clone then goes through a proxy (Start) that admits that host alone, at
// the address the connect-time guard admits, and runs off this host's own
// git config and credentials (HostIsolation).
func CloneUntrusted(ctx context.Context, source, ref, dest string) error {
	return cloneUntrusted(ctx, nil, source, ref, dest)
}

// cloneUntrusted is CloneUntrusted through res, nil being the system
// resolver.
func cloneUntrusted(ctx context.Context, res httpdial.HostResolver, source, ref, dest string) error {
	raw := strings.TrimSpace(source)
	if err := gitlib.ValidateCloneSource(raw); err != nil {
		return err
	}
	if i := strings.Index(raw, "://"); i < 0 || !strings.EqualFold(raw[:i], "https") {
		return fmt.Errorf("%w: %q is not an https:// URL", ErrHTTPSOnly, source)
	}
	u, host, err := ParseHTTP(raw)
	if err != nil {
		return err
	}
	strict := strings.TrimSpace(envtrust.Inherited(UntrustedCloneAllowPrivateEnv)) != "1"
	if _, err := Resolve(ctx, res, host, strict); err != nil {
		if errors.Is(err, httpdial.ErrNotPublic) {
			return fmt.Errorf("gitproxy: host %q is not a public destination: %w (a forge on a private network? the operator sets %s=1)", host, httpdial.ErrNotPublic, UntrustedCloneAllowPrivateEnv)
		}
		return err
	}
	endpoint, stop, err := Start(host, Options{Strict: strict, Resolver: res})
	if err != nil {
		return err
	}
	defer stop()
	isolation, cleanup, err := HostIsolation()
	if err != nil {
		return err
	}
	defer cleanup()
	// untrustedEnv comes after the isolation, whose GIT_CONFIG_COUNT=0 would
	// otherwise end its list.
	env := append(append(isolation, untrustedEnv()...), Env(endpoint)...)
	return gitlib.ShallowCloneWithoutLinks(ctx, u.String(), ref, dest, env...)
}

// untrustedEnv is the git config of an untrusted clone: no HTTP redirect is
// followed (http.followRedirects=false, as command-line config every git
// invocation reads). HostIsolation keeps the clone off this host's own
// config and credentials.
func untrustedEnv() []string {
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.followRedirects",
		"GIT_CONFIG_VALUE_0=false",
	}
}
