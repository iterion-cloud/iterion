package pluginsource

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/secure/gitproxy"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// AllowPrivateHostsEnv is the operator's escape hatch for a self-hosted forge
// on a private network: "1" lifts the public-host guard to non-strict
// (httpdial.ResolvePublicHost), at the pre-check and at the fetch's proxy
// alike; the proxy still admits the source's host alone. Honoured only when
// inherited from the operator's environment: a value a project .env planted
// does not speak for the operator.
const AllowPrivateHostsEnv = "ITERION_PLUGIN_SOURCE_ALLOW_PRIVATE"

// allowPrivateHosts reads the hatch at each fetch, as inherited.
func allowPrivateHosts() bool {
	return strings.TrimSpace(envtrust.Inherited(AllowPrivateHostsEnv)) == "1"
}

// remote is what a fetch hands git once the guard has judged the source's
// URL: the URL to fetch, and the host the fetch's proxy admits under the
// strictness the guard judged it at. An empty host is a repository of this
// host, fetched without a proxy.
type remote struct {
	url    string
	host   string
	strict bool
}

// guardRemote is the pre-check of a fetch. A source's git_url is a team's
// text, and the fetch runs on the server: its host must be public, or git
// would connect into the server's own network. It runs before the
// credential is resolved and before any git command, so a refused host is
// offered nothing and never sees a request, and the refusal says why.
//
// The host is judged through gitproxy.Resolve: a host spelled as numbers
// (curl reads it as an IPv4 address) is refused, and so is one whose
// address is not public, strict unless the operator's hatch is open. The
// connect itself is the proxy's to guard (Fetch): every git invocation of
// the fetch goes through a proxy that admits this host alone and judges its
// address again at connect time.
//
// http(s): the URL git receives is re-serialised from the parsed one
// (gitproxy.ParseHTTP), with the host lower-cased and its trailing dot cut,
// so curl names the proxy exactly the host the guard judged. A non-ASCII or
// zoned host is refused.
//
// ssh and scp-like URLs: the host is judged the same way, but git hands the
// connect to the ssh client, which honours no proxy variable: the check
// refuses a host that is not public at fetch time, and a name whose DNS
// answer changes right after the check is outside its reach. The proxy still
// carries every http(s) or ftp connect such a fetch makes.
//
// A repository of this host (a path, file://) is admitted unguarded only
// under AllowFileTransport; otherwise the URL must pass gitlib.ValidateFetchURL,
// the registration-time rule.
func (f *Fetcher) guardRemote(ctx context.Context, s PluginSource) (remote, error) {
	raw := strings.TrimSpace(s.GitURL)
	if f.AllowFileTransport && localRepository(raw) {
		return remote{url: raw}, nil
	}
	if err := gitlib.ValidateFetchURL(raw); err != nil {
		return remote{}, fmt.Errorf("pluginsource: git_url of %q: %w", s.Name, err)
	}
	if strings.IndexFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f || r == '\\' }) >= 0 {
		return remote{}, fmt.Errorf("pluginsource: git_url of %q contains a backslash, a space or a control character", s.Name)
	}
	strict := !allowPrivateHosts()

	if i := strings.Index(raw, "://"); i >= 0 {
		switch strings.ToLower(raw[:i]) {
		case "http", "https":
			u, host, err := gitproxy.ParseHTTP(raw)
			if err != nil {
				return remote{}, fmt.Errorf("pluginsource: git_url of %q: %w", s.Name, err)
			}
			if err := f.publicAddress(ctx, s.Name, host, strict); err != nil {
				return remote{}, err
			}
			return remote{url: u.String(), host: host, strict: strict}, nil
		}
	}
	host, err := sshHost(raw)
	if err != nil {
		return remote{}, fmt.Errorf("pluginsource: git_url of %q: %w", s.Name, err)
	}
	if err := f.publicAddress(ctx, s.Name, host, strict); err != nil {
		return remote{}, err
	}
	return remote{url: raw, host: strings.ToLower(strings.TrimSuffix(host, ".")), strict: strict}, nil
}

// publicAddress judges host through gitproxy.Resolve. The refusal the hatch
// lifts names it; no refusal carries the address a name resolved to, nor the
// DNS server's.
func (f *Fetcher) publicAddress(ctx context.Context, name, host string, strict bool) error {
	_, err := gitproxy.Resolve(ctx, f.resolver, host, strict)
	if errors.Is(err, httpdial.ErrNotPublic) {
		return fmt.Errorf("pluginsource: git_url host %q of %q is not a public destination: %w", host, name, remedyPrivate())
	}
	if err != nil {
		return fmt.Errorf("pluginsource: git_url host %q of %q refused: %w", host, name, err)
	}
	return nil
}

// remedyPrivate wraps httpdial.ErrNotPublic with the escape hatch. When a
// project .env planted the hatch, the refusal says so: that value does not
// speak for the operator, and re-reading it in the same file teaches the
// wrong remedy.
func remedyPrivate() error {
	if envtrust.Planted(AllowPrivateHostsEnv) {
		return fmt.Errorf("%w — %s=1 was set by a project .env, which does not speak for the operator: export it in your shell", httpdial.ErrNotPublic, AllowPrivateHostsEnv)
	}
	return fmt.Errorf("%w (self-hosted forge on a private network? the operator sets %s=1)", httpdial.ErrNotPublic, AllowPrivateHostsEnv)
}

// localRepository reports whether raw names a repository of this host: a
// file:// URL, or a path that is neither a scheme URL nor git's scp-like
// form.
func localRepository(raw string) bool {
	if i := strings.Index(raw, "://"); i >= 0 {
		return strings.EqualFold(raw[:i], "file")
	}
	return gitlib.ValidateCloneSource(raw) != nil
}

// sshHost is the host an ssh URL or git's scp-like form names, without the
// brackets of an IPv6 address or a port.
func sshHost(raw string) (string, error) {
	if strings.Contains(raw, "://") {
		return gitlib.RepoHost(raw)
	}
	// scp-like: [user@]host:path, where the host may be bracketed
	// ([::1]:path, [host:port]:path).
	rest := raw
	if at := strings.Index(rest, "@"); at >= 0 && at < strings.IndexAny(rest+":", ":[") {
		rest = rest[at+1:]
	}
	if strings.HasPrefix(rest, "[") {
		end := strings.Index(rest, "]")
		if end < 0 {
			return "", fmt.Errorf("unterminated bracket in %q", raw)
		}
		inner := rest[1:end]
		if net.ParseIP(inner) != nil {
			return inner, nil
		}
		if h, _, err := net.SplitHostPort(inner); err == nil {
			return strings.Trim(h, "[]"), nil
		}
		return inner, nil
	}
	return gitlib.RepoHost(raw)
}
