package connection

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrInvalidForgeBaseURL is wrapped by every ParseForgeBaseURL refusal.
var ErrInvalidForgeBaseURL = errors.New("invalid forge_base_url")

// ParseForgeBaseURL is the one gate a caller-supplied forge base URL passes
// before anything stores it — a connection, an OAuth app, a connect or
// manifest flow's pending state. It answers the value in CanonicalBaseURL's
// form (empty → the provider's SaaS host, https assumed without a scheme, no
// trailing slash), or refuses, wrapping ErrInvalidForgeBaseURL, a base that
// carries:
//   - credentials (user[:password]@): a base is displayed and audited, never
//     a secret's home;
//   - a query or a fragment, even an empty `?` or `#`: every API path iterion
//     calls is appended to the base, and a query swallows it — the request
//     then reaches the instance's root, not the endpoint the policy reasons
//     about;
//   - a scheme other than http or https, or no host.
//
// A path stays allowed: a GitLab served under a sub-path is a real instance.
// Readers of an already-stored base keep CanonicalBaseURL. The refusal never
// echoes the value, which may hold a credential.
func ParseForgeBaseURL(p Provider, raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return CanonicalBaseURL(p, raw), nil
	}
	if strings.Contains(s, "?") {
		return "", fmt.Errorf("%w: forge_base_url must not carry a query (…?…) — iterion appends the API path to the base, and a query would swallow it", ErrInvalidForgeBaseURL)
	}
	if strings.Contains(s, "#") {
		return "", fmt.Errorf("%w: forge_base_url must not carry a fragment (…#…) — iterion appends the API path to the base, and a fragment would swallow it", ErrInvalidForgeBaseURL)
	}
	withScheme := s
	if !strings.Contains(withScheme, "://") {
		withScheme = "https://" + withScheme
	}
	u, err := url.Parse(withScheme)
	if err != nil {
		return "", fmt.Errorf("%w: forge_base_url is not a URL", ErrInvalidForgeBaseURL)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: forge_base_url must not carry credentials (user:password@host) — the base is displayed and audited; the token goes in its own field", ErrInvalidForgeBaseURL)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", fmt.Errorf("%w: forge_base_url must be an http(s) URL (got scheme %q)", ErrInvalidForgeBaseURL, u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("%w: forge_base_url has no host", ErrInvalidForgeBaseURL)
	}
	return CanonicalBaseURL(p, raw), nil
}
