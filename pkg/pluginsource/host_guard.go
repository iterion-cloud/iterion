package pluginsource

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/iterion-cloud/iterion/internal/envtrust"
	gitlib "github.com/iterion-cloud/iterion/pkg/git"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// AllowPrivateHostsEnv is the operator's escape hatch for a self-hosted forge
// on a private network: "1" lifts the public-host guard to non-strict
// (httpdial.ResolvePublicHost), which still resolves and pins the address.
// Honoured only when inherited from the operator's environment: a value a
// project .env planted does not speak for the operator.
const AllowPrivateHostsEnv = "ITERION_PLUGIN_SOURCE_ALLOW_PRIVATE"

// allowPrivateHosts reads the hatch at each fetch, as inherited.
func allowPrivateHosts() bool {
	return strings.TrimSpace(envtrust.Inherited(AllowPrivateHostsEnv)) == "1"
}

// remote is what a fetch hands git once the guard has judged the source's
// URL: the URL to fetch and the config that pins git's HTTP connect to the
// address the guard checked.
type remote struct {
	url    string
	config []string
}

// guardRemote is the public-host guard of a fetch. A source's git_url is a
// team's text, and the fetch runs on the server: its host must be public, or
// git would connect into the server's own network. It runs before the
// credential is resolved and before any git command, so a refused host is
// offered nothing and never sees a request.
//
// http(s): the host is resolved once through httpdial, and every git
// invocation of the fetch carries http.curloptResolve for host:port, so curl
// connects to that address and never looks the name up again; a DNS answer
// that changes between the check and the connect is not consulted. The URL
// git receives is re-serialised from the parsed one, with the host
// lower-cased and its trailing dot cut, so curl matches the pin on exactly
// the host the guard judged. A non-ASCII host is refused: curl would look up
// its punycode form, which the pin does not name.
//
// ssh and scp-like URLs: the host is resolved and judged the same way, but
// git hands the connect to the ssh client, which resolves the name itself,
// so the address cannot be pinned there. The check refuses a host that is
// not public at fetch time; a name whose DNS answer changes right after the
// check is outside its reach.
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

	if i := strings.Index(raw, "://"); i >= 0 {
		switch strings.ToLower(raw[:i]) {
		case "http", "https":
			return f.guardHTTP(ctx, s.Name, raw)
		}
	}
	host, err := sshHost(raw)
	if err != nil {
		return remote{}, fmt.Errorf("pluginsource: git_url of %q: %w", s.Name, err)
	}
	if _, err := f.publicAddress(ctx, s.Name, host); err != nil {
		return remote{}, err
	}
	return remote{url: raw}, nil
}

// guardHTTP judges an http(s) URL's host and pins git's connect to the
// address it judged.
func (f *Fetcher) guardHTTP(ctx context.Context, name, raw string) (remote, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return remote{}, fmt.Errorf("pluginsource: git_url of %q: %w", name, err)
	}
	host := u.Hostname()
	for _, r := range host {
		if r > 0x7e || r == '%' {
			return remote{}, fmt.Errorf("pluginsource: git_url host %q of %q must be ASCII (punycode for an internationalised name) and carry no zone", host, name)
		}
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	port := u.Port()
	if port == "" {
		port = "443"
		if strings.EqualFold(u.Scheme, "http") {
			port = "80"
		}
	}
	ip, err := f.publicAddress(ctx, name, host)
	if err != nil {
		return remote{}, err
	}

	literal := net.ParseIP(host) != nil
	switch {
	case u.Port() != "":
		u.Host = net.JoinHostPort(host, u.Port())
	case literal && strings.Contains(host, ":"):
		u.Host = "[" + host + "]"
	default:
		u.Host = host
	}
	r := remote{url: u.String()}
	// A literal host is the address itself: curl resolves nothing for it.
	if !literal {
		addr := ip.String()
		if ip.To4() == nil {
			addr = "[" + addr + "]"
		}
		r.config = []string{"-c", "http.curloptResolve=" + host + ":" + port + ":" + addr}
	}
	return r, nil
}

// publicAddress resolves host through the guard: strict unless the
// operator's hatch is open. The refusal the hatch lifts names it, and never
// carries the address a name resolved to.
func (f *Fetcher) publicAddress(ctx context.Context, name, host string) (net.IP, error) {
	res := f.resolver
	if res == nil {
		res = net.DefaultResolver
	}
	ip, err := httpdial.ResolvePublicHostWith(ctx, res, host, !allowPrivateHosts())
	if errors.Is(err, httpdial.ErrNotPublic) {
		return nil, fmt.Errorf("pluginsource: git_url host %q of %q is not a public destination: %w", host, name, remedyPrivate())
	}
	if err != nil {
		return nil, fmt.Errorf("pluginsource: git_url host %q of %q refused: %w", host, name, err)
	}
	return ip, nil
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
