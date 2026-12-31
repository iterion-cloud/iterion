package oidc

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/iterion-cloud/iterion/pkg/textclip"
)

// ErrRedirectDowngrade refuses a redirect from an https request to a
// plaintext URL, before the redirected request is written.
var ErrRedirectDowngrade = errors.New("oidc: a redirect from https to plaintext is refused")

// maxRedirects is Go's own redirect limit, kept when the caller sets no
// policy.
const maxRedirects = 10

// defaultConnectorTimeout bounds every request of a connector's default
// client.
const defaultConnectorTimeout = 10 * time.Second

// transportPolicy is the redirect policy of every connector client: the
// caller's policy first (an SSRF-guarded client stops at the first
// redirect), else Go's ten-hop limit; then a hop whose preceding request
// was https and whose URL is not is refused (ErrRedirectDowngrade). A
// followed chain is therefore plaintext, then https to its end (T5): an
// https chain never returns to plaintext, whatever the origin's scheme, so
// a token request's client_secret is never re-sent in plaintext. The
// predicate reads only its arguments and keeps no state, so concurrent
// chains on one client never see each other.
//
// It judges the hops of the requests made through the connector's client:
// discovery, JWKS, token and userinfo. The browser's hops from the
// authorization URL the connector formats are outside it (A1: the browser
// reaches the advertised https authorization endpoint over TLS).
func transportPolicy(caller func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if caller != nil {
			if err := caller(req, via); err != nil {
				return err
			}
		} else if len(via) >= maxRedirects {
			return fmt.Errorf("oidc: stopped after %d redirects", maxRedirects)
		}
		if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return ErrRedirectDowngrade
		}
		return nil
	}
}

// policyClient is a shallow copy of client, or of a default client when
// nil, whose redirects follow transportPolicy. The caller's client is never
// mutated.
func policyClient(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: defaultConnectorTimeout}
	}
	c := *client
	c.CheckRedirect = transportPolicy(client.CheckRedirect)
	return &c
}

// maxShown bounds the URL a failure repeats.
const maxShown = 200

// errBadLocation stands for the client's own error, which quotes the whole
// Location.
var errBadLocation = errors.New("oidc: a redirect names no valid URL")

// send is client.Do for every request of a connector. Its failure names the
// URL that failed without its query, and at a bounded length: after a redirect
// that URL is the provider's Location, which may carry a code or a token, and
// callers log the failure.
func send(client *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := client.Do(req)
	var failed *url.Error
	if !errors.As(err, &failed) {
		return resp, err
	}
	at, cause := req.URL, failed.Err
	if u, perr := url.Parse(failed.URL); perr == nil {
		at = u
	}
	if strings.HasPrefix(cause.Error(), "failed to parse Location header") {
		cause = errBadLocation
	}
	shown := url.URL{Scheme: at.Scheme, Host: at.Host, Path: at.Path}
	return resp, &url.Error{Op: failed.Op, URL: textclip.Clip(shown.String(), maxShown, "…"), Err: cause}
}
