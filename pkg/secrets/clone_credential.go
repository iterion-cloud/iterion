package secrets

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SocialGouv/iterion/pkg/secure/hostfold"
)

// CloneCredentialNames is the precedence a repo-targeted run's forge token is
// picked by, highest first: the publisher resolves these names itself, over
// the secret cascade and the launch's pins, and seals the first that resolves
// as the run's CloneCredential. No workflow declares them
// (RefuseDeclaredCloneCredentials) and no bundle carries them as generic
// secrets (CheckNoGenericCloneCredential): the token reaches git, never a
// mount.
var CloneCredentialNames = []string{"forge_token", "gitlab_token", "github_token"}

// CloneCredential is the token a repo-targeted run clones, fetches and banks
// with, together with the exact origins the server bound it to. It travels in
// its own RunBundle field, never as a generic secret: the runner presents it
// to git and to nothing else, and only for a repository URL whose origin is
// one of Origins.
type CloneCredential struct {
	// Name is the secret name the server resolved the token under
	// (forge_token, …; one of CloneCredentialNames): the name the runner's
	// mid-run rotation judges the token under.
	Name string `json:"name"`
	// Token is the plaintext forge token.
	Token string `json:"token"`
	// Origins are the exact origins (scheme://host[:port], CanonicalOrigin
	// form) the token may be presented to, as the server bound it from the
	// secret's provenance: a forge connection's base, the lane provider's SaaS
	// origin, an operator-listed host. Never empty on a sealed bundle.
	Origins []string `json:"origins"`
	// Ref is the generic-secret store record the token was read from, when
	// it was: the runner re-reads it at claim and mid-run so a short-lived
	// token (a GitHub App installation token lives an hour) stays live. The
	// record's binding does not change with its value.
	Ref string `json:"ref,omitempty"`
	// ExpiresAt, when set, is when the token stops being valid. Zero when the
	// source does not say (a stored secret records no expiry).
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// ErrCloneCredentialUnbound is the typed refusal of a clone credential that
// travels without the origins it is bound to, or with origins that are not
// in canonical form.
var ErrCloneCredentialUnbound = errors.New("secrets: a clone credential travels with the exact origins it is bound to")

// CanonicalOrigin renders the origin of an absolute http(s) URL as
// scheme://host[:port]: scheme lower-cased, host IDNA-folded without its
// trailing dot (an IPv6 literal bracketed), the scheme's default port
// dropped. It refuses userinfo, an unusable host, an invalid port and any
// other scheme — an ssh or scp-like remote has no origin a token is
// presented to.
func CanonicalOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("URL does not parse: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("URL scheme %q is not http(s): a clone credential is presented over http(s) only", u.Scheme)
	}
	if u.User != nil {
		return "", fmt.Errorf("URL of host %q carries userinfo", u.Hostname())
	}
	host := hostfold.Canonical(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("URL %q has no usable host", u.Redacted())
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if p := u.Port(); p != "" {
		n, perr := strconv.Atoi(p)
		if perr != nil || n <= 0 || n > 65535 {
			return "", fmt.Errorf("URL of host %q has an invalid port %q", host, p)
		}
		defaultPort := (scheme == "https" && n == 443) || (scheme == "http" && n == 80)
		if !defaultPort {
			host += ":" + strconv.Itoa(n)
		}
	}
	return scheme + "://" + host, nil
}

// AllowsURL reports whether rawURL's origin is one of the credential's
// origins; the error says why not.
func (c CloneCredential) AllowsURL(rawURL string) error {
	got, err := CanonicalOrigin(rawURL)
	if err != nil {
		return err
	}
	for _, o := range c.Origins {
		if o == got {
			return nil
		}
	}
	// The origins are not listed: a hand-entered secret's are the operator's
	// host list, and this error lands in team-readable rows.
	return fmt.Errorf("origin %s is not one of the %d origin(s) the clone credential is bound to", got, len(c.Origins))
}

// checkCloneCredential refuses a clone credential sealed without a token,
// without origins, or with an origin not in canonical form.
func (b RunBundle) checkCloneCredential() error {
	c := b.CloneCredential
	if c == nil {
		return nil
	}
	if strings.TrimSpace(c.Name) == "" || c.Token == "" {
		return fmt.Errorf("%w: it names no secret or carries no token", ErrCloneCredentialUnbound)
	}
	if len(c.Origins) == 0 {
		return fmt.Errorf("%w: %s carries none", ErrCloneCredentialUnbound, c.Name)
	}
	for _, o := range c.Origins {
		canon, err := CanonicalOrigin(o)
		if err != nil || canon != o {
			return fmt.Errorf("%w: %s carries origin %q, not in canonical scheme://host[:port] form", ErrCloneCredentialUnbound, c.Name, o)
		}
	}
	return nil
}

// defaultPorts are the ports a host lock entry names implicitly, by scheme.
var defaultPorts = map[string]string{"https": "443", "http": "80", "ssh": "22"}

// CanonicalHostPort folds a host lock entry (host or host:port, an IPv6
// literal bracketed when it carries a port) the way RepoURLHostPort renders
// a repository URL: IDNA-folded host without its trailing dot, port kept
// unless it is 443. "" when the entry has no usable host.
func CanonicalHostPort(entry string) string {
	entry = strings.TrimSpace(entry)
	host, port := entry, ""
	if h, p, err := net.SplitHostPort(entry); err == nil {
		host, port = h, p
	}
	return renderHostPort(host, port, "https")
}

// RepoURLHostPort is the exact host[:port] a repository URL reaches —
// http(s), ssh:// or the scp-like user@host:path — with the scheme's default
// port dropped. It is what a clone credential's host lock is compared with:
// equality, never a parent-domain or port-blind rule.
func RepoURLHostPort(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("repository URL does not parse: %w", err)
		}
		scheme := strings.ToLower(u.Scheme)
		if _, ok := defaultPorts[scheme]; !ok {
			return "", fmt.Errorf("repository URL scheme %q is not http(s) or ssh", u.Scheme)
		}
		if hp := renderHostPort(u.Hostname(), u.Port(), scheme); hp != "" {
			return hp, nil
		}
		return "", fmt.Errorf("repository URL %q has no usable host", u.Redacted())
	}
	// scp-like: [user@]host:path, no port.
	at := strings.LastIndex(raw, "@")
	rest := raw[at+1:]
	colon := strings.Index(rest, ":")
	if colon <= 0 {
		return "", fmt.Errorf("repository URL %q is neither a URL nor user@host:path", raw)
	}
	if hp := renderHostPort(rest[:colon], "", "ssh"); hp != "" {
		return hp, nil
	}
	return "", fmt.Errorf("repository URL %q has no usable host", raw)
}

func renderHostPort(host, port, scheme string) string {
	host = hostfold.Canonical(strings.Trim(host, "[]"))
	if host == "" {
		return ""
	}
	if port == defaultPorts[scheme] {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port == "" {
		return host
	}
	return host + ":" + port
}
