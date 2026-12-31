package oidc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/idpbind"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// GenericConnector implements Connector against any OpenID Connect-
// compliant provider via the discovery document. It fetches the
// .well-known/openid-configuration on first use and caches it for
// discoveryTTL (so a per-flow connector pays discovery once, and a
// long-lived deployment connector refreshes endpoints/keys instead of
// caching them forever across an IdP rotation).
//
// Authentication time comes only from the verified ID token. A
// userinfo-only exchange can still identify a user for sign-in.
//
// SSRF: when constructed for a per-org (org-admin-supplied) issuer, the
// connector is handed an httpdial.SafeClient whose transport pins every dial
// to a validated public-unicast IP — so discovery AND the token/userinfo
// endpoints discovered from the doc are all guarded (second-order SSRF
// closed). When strict, the discovered endpoints are additionally required to
// be https and the doc's issuer must match the configured issuer.
type GenericConnector struct {
	name         string
	display      string
	issuerURL    string
	clientID     string
	clientSecret string
	scopes       []string
	httpClient   *http.Client
	// strict gates the extra OIDC-doc validation (https endpoints) applied to
	// org-admin-supplied issuers, and makes ID-token verification mandatory
	// (reject a token response that omits the id_token). The issuer-match +
	// (when an id_token IS present) signature checks run regardless.
	strict bool

	// jwks caches the issuer's signing keys for ID-token verification, built
	// lazily from the discovered jwks_uri (guarded by docMu for the pointer
	// init; the cache itself is concurrency-safe).
	jwks *jwksCache

	// docMu guards doc, docOK, discoveredAt — and serialises discovery
	// attempts so concurrent SSO starts only fire one HTTP request at a
	// time. We cache on success for discoveryTTL; an error is never cached
	// (so a transient boot-time failure cannot brick the connector).
	docMu        sync.Mutex
	doc          discoveryDoc
	docOK        bool
	discoveredAt time.Time
	// docObserved holds when the cached document was observed with a
	// fence; an unobserved document is fetched again at the next use.
	docObserved bool

	// observer is told of every discovery; binding is what the
	// configuration names (bindingErr when no binding can be made on the
	// issuer, which still signs in but observes nothing).
	observer   DiscoveryObserver
	binding    Binding
	bindingErr error
	// now is the connector's clock.
	now func() time.Time
}

type discoveryDoc struct {
	Issuer       string `json:"issuer"`
	AuthorizeURL string `json:"authorization_endpoint"`
	TokenURL     string `json:"token_endpoint"`
	UserInfoURL  string `json:"userinfo_endpoint"`
	JWKSURL      string `json:"jwks_uri"`
}

// discoveryTTL caps how long a successful discovery doc is reused. Bounds
// staleness after an IdP rotates endpoints/keys without requiring a restart.
const discoveryTTL = time.Hour

// maxOIDCBodyBytes caps the bytes read from any IdP response (discovery,
// token, userinfo) — a malicious or broken IdP cannot exhaust memory.
const maxOIDCBodyBytes = 1 << 20 // 1 MiB

// NewGenericConnector returns a discovery-based connector under the fixed slug
// "sso" using a plain HTTP client (back-compat: the deployment-global,
// operator-configured generic provider). Per-org Keycloak rows use
// NewGenericConnectorWithSlug with an SSRF-guarded client.
func NewGenericConnector(issuerURL, clientID, clientSecret, display string, scopes []string, observer DiscoveryObserver) *GenericConnector {
	return NewGenericConnectorWithSlug(GenericSlug, issuerURL, clientID, clientSecret, display, scopes, nil, false, observer)
}

// NewGenericConnectorWithSlug returns a discovery-based connector under the
// supplied slug. client, when non-nil, overrides the default HTTP client — the
// server passes httpdial.SafeClient(strict, …) for per-org issuers so every
// dial is SSRF-guarded. strict additionally requires discovered endpoints to
// be https (the issuer-match check runs regardless of strict).
//
// observer is told of every discovery (NoDiscoveryObserver when the process
// keeps no provider trust records); nil panics.
func NewGenericConnectorWithSlug(slug, issuerURL, clientID, clientSecret, display string, scopes []string, client *http.Client, strict bool, observer DiscoveryObserver) *GenericConnector {
	if observer == nil {
		panic("oidc: a generic connector needs a discovery observer")
	}
	if display == "" {
		display = "SSO"
	}
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}
	c := &GenericConnector{
		name:         slug,
		display:      display,
		issuerURL:    strings.TrimRight(issuerURL, "/"),
		clientID:     clientID,
		clientSecret: clientSecret,
		scopes:       scopes,
		httpClient:   policyClient(client),
		strict:       strict,
		observer:     observer,
		now:          time.Now,
	}
	c.binding, c.bindingErr = ConfigBinding(c.issuerURL, clientID)
	return c
}

// SafeGenericClient builds the SSRF-guarded HTTP client a per-org connector
// should use. Exposed so the server can construct the client at resolve time
// without importing the transport details.
func SafeGenericClient(strict bool) *http.Client {
	return httpdial.SafeClient(strict, 10*time.Second)
}

func (c *GenericConnector) Name() string       { return c.name }
func (c *GenericConnector) Display() string    { return c.display }
func (c *GenericConnector) SupportsPKCE() bool { return true }

// discover returns the provider's document, fetching it when none is
// cached, the cached one is older than discoveryTTL or was never observed.
// A fetch reads the trust fence first (fence, when the caller already
// read it) and is observed once after validation; a fence or observe
// failure still serves the sign-in, but the document is cached unobserved.
// The fence is read outside the document lock, so a slow or failing fence
// never queues the sign-ins behind it. A connector on which no binding can
// be made has nothing to observe: its document is cached as observed.
func (c *GenericConnector) discover(ctx context.Context, fence *Fence, fenceErr error) (discoveryDoc, error) {
	if doc, ok := c.cachedDoc(); ok {
		return doc, nil
	}
	if fence == nil {
		f, err := c.observer.Fence(ctx, c.name)
		fence, fenceErr = &f, err
	}
	c.docMu.Lock()
	defer c.docMu.Unlock()
	if c.docFresh() {
		return c.doc, nil
	}
	doc, err := c.fetchDiscovery(ctx)
	if err != nil {
		return discoveryDoc{}, err
	}
	c.doc, c.docOK, c.discoveredAt = doc, true, c.now()
	c.docObserved = c.bindingErr != nil || fenceErr == nil && c.observer.Observe(ctx, *fence, c.observed(doc)) == nil
	return c.doc, nil
}

// cachedDoc is the cached document while it is fresh and observed.
func (c *GenericConnector) cachedDoc() (discoveryDoc, bool) {
	c.docMu.Lock()
	defer c.docMu.Unlock()
	return c.doc, c.docFresh()
}

// docFresh reports a cached document younger than discoveryTTL and
// observed; the caller holds docMu.
func (c *GenericConnector) docFresh() bool {
	return c.docOK && c.docObserved && c.now().Sub(c.discoveredAt) < discoveryTTL
}

// fetchDiscovery fetches and validates the provider's document, through
// the transport policy, outside every cache.
func (c *GenericConnector) fetchDiscovery(ctx context.Context) (discoveryDoc, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.issuerURL+"/.well-known/openid-configuration", nil)
	if err != nil {
		return discoveryDoc{}, fmt.Errorf("oidc/generic: build discovery req: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := send(c.httpClient, req)
	if err != nil {
		return discoveryDoc{}, fmt.Errorf("oidc/generic: discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return discoveryDoc{}, fmt.Errorf("oidc/generic: discovery %d", resp.StatusCode)
	}
	var doc discoveryDoc
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxOIDCBodyBytes)).Decode(&doc); err != nil {
		return discoveryDoc{}, fmt.Errorf("oidc/generic: decode discovery: %w", err)
	}
	if err := c.validateDiscovery(doc); err != nil {
		return discoveryDoc{}, err
	}
	return doc, nil
}

// ObserveFresh fetches the provider's document outside the cache and
// returns what it observes. It reads no fence, tells no observer and
// caches nothing: an act that carries it judges it in its own transaction.
func (c *GenericConnector) ObserveFresh(ctx context.Context) (Observation, error) {
	if c.bindingErr != nil {
		return Observation{}, c.bindingErr
	}
	doc, err := c.fetchDiscovery(ctx)
	if err != nil {
		return Observation{}, err
	}
	return c.observed(doc), nil
}

// Expire drops the cached document, so the next use discovers again.
func (c *GenericConnector) Expire() {
	c.docMu.Lock()
	defer c.docMu.Unlock()
	c.docOK = false
}

// maxProviderURL bounds a discovered endpoint and the issuer: the trust
// record's binding and its audit rows keep the JWKS location and the issuer,
// and a link's evidence copies both.
const maxProviderURL = 2048

// validateDiscovery enforces the spec + security checks on a discovery doc:
// required endpoints present, issuer matches the configured issuer (RFC 8414 —
// prevents discovery/issuer confusion), and (strict) discovered endpoints are
// https (defence-in-depth atop the SSRF-pinned transport).
func (c *GenericConnector) validateDiscovery(doc discoveryDoc) error {
	if doc.AuthorizeURL == "" || doc.TokenURL == "" || doc.UserInfoURL == "" {
		return fmt.Errorf("oidc/generic: discovery missing endpoints")
	}
	if doc.Issuer != "" && strings.TrimRight(doc.Issuer, "/") != c.issuerURL {
		return fmt.Errorf("oidc/generic: discovery issuer mismatch")
	}
	for _, raw := range []string{c.issuerURL, doc.Issuer, doc.AuthorizeURL, doc.TokenURL, doc.UserInfoURL, doc.JWKSURL} {
		if len(raw) > maxProviderURL {
			return fmt.Errorf("oidc/generic: the issuer or a discovered endpoint is %d bytes long, over %d", len(raw), maxProviderURL)
		}
	}
	if c.strict {
		for _, raw := range []string{doc.AuthorizeURL, doc.TokenURL, doc.UserInfoURL, doc.JWKSURL} {
			if raw == "" {
				continue // jwks_uri is optional today
			}
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != "https" {
				return fmt.Errorf("oidc/generic: discovered endpoint must be https")
			}
		}
	}
	return nil
}

// AuthorizeURL formats the provider's authorization URL and makes no
// request to it: the browser's hops from the returned URL are outside the
// connector's transport policy (A1).
func (c *GenericConnector) AuthorizeURL(ctx context.Context, redirectURI, state, codeVerifier string) (string, error) {
	doc, err := c.discover(ctx, nil, nil)
	if err != nil {
		return "", err
	}
	q := url.Values{}
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", strings.Join(c.scopes, " "))
	q.Set("state", state)
	if codeVerifier != "" {
		q.Set("code_challenge", deriveS256(codeVerifier))
		q.Set("code_challenge_method", "S256")
	}
	sep := "?"
	if strings.Contains(doc.AuthorizeURL, "?") {
		sep = "&"
	}
	return doc.AuthorizeURL + sep + q.Encode(), nil
}

func (c *GenericConnector) AuthorizeFreshURL(ctx context.Context, redirectURI, state, verifier string, maximumAge time.Duration) (string, error) {
	if maximumAge <= 0 {
		return "", fmt.Errorf("oidc/generic: invalid proof age")
	}
	raw, err := c.AuthorizeURL(ctx, redirectURI, state, verifier)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("oidc/generic: invalid authorization endpoint")
	}
	q := u.Query()
	q.Set("max_age", strconv.FormatInt(int64(maximumAge/time.Second), 10))
	q.Set("prompt", "login")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// OIDC auth_time is an integer number of seconds since the Unix epoch.
// Check the range before converting and retain absence as a distinct value.
func authenticationTime(raw json.RawMessage, now time.Time) (time.Time, error) {
	if len(raw) == 0 {
		return time.Time{}, nil
	}
	var seconds int64
	if err := json.Unmarshal(raw, &seconds); err != nil || seconds <= 0 || seconds > now.Unix() {
		return time.Time{}, fmt.Errorf("oidc/generic: invalid authentication time")
	}
	return time.Unix(seconds, 0).UTC(), nil
}

// exchangeAuthTime reads the verified claim during an exchange. A
// well-formed time in our future is unusable as an assertion: the
// identity provider's clock runs ahead of ours. The sign-in proceeds
// without an asserted time, as for a provider that asserts none, so a
// timed action still refuses the proof; the claim never grants freshness.
// A malformed value still refuses the exchange.
func exchangeAuthTime(raw json.RawMessage, now time.Time) (time.Time, error) {
	at, err := authenticationTime(raw, now)
	if err == nil || len(raw) == 0 {
		return at, err
	}
	var seconds int64
	if json.Unmarshal(raw, &seconds) == nil && seconds > 0 && seconds > now.Unix() {
		return time.Time{}, nil
	}
	return time.Time{}, err
}

func (c *GenericConnector) ExchangeCode(ctx context.Context, code, redirectURI, codeVerifier string) (ExternalUser, error) {
	// The trust generation is read before anything is verified: the
	// evidence carries this generation, never a later one.
	fence, fenceErr := c.observer.Fence(ctx, c.name)
	doc, err := c.discover(ctx, &fence, fenceErr)
	if err != nil {
		return ExternalUser{}, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", c.clientID)
	form.Set("client_secret", c.clientSecret)
	if codeVerifier != "" {
		form.Set("code_verifier", codeVerifier)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return ExternalUser{}, fmt.Errorf("oidc/generic: build token req: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := send(c.httpClient, req)
	if err != nil {
		return ExternalUser{}, fmt.Errorf("oidc/generic: exchange: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return ExternalUser{}, fmt.Errorf("oidc/generic: token endpoint %d", resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
		ExpiresIn   int    `json:"expires_in"`
		TokenType   string `json:"token_type"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxOIDCBodyBytes)).Decode(&tok); err != nil {
		return ExternalUser{}, fmt.Errorf("oidc/generic: decode token: %w", err)
	}
	if tok.AccessToken == "" {
		return ExternalUser{}, fmt.Errorf("oidc/generic: empty access token")
	}

	// Verify the ID token signature + iss/aud/exp against the issuer's JWKS —
	// the cryptographic trust anchor that the token response is genuinely from
	// the configured issuer's keys (defence-in-depth atop the https + SSRF +
	// discovery-issuer-match guards). Required in strict mode (org-admin-
	// supplied issuers); best-effort (verify-if-present) otherwise.
	var verifiedSub string
	var authenticated time.Time
	var proof *IDProof
	if tok.IDToken != "" && doc.JWKSURL != "" {
		c.docMu.Lock()
		// A cache follows the document's JWKS location: a re-discovery that
		// moves it builds a new one.
		if jwksURL := idpbind.Canonical(doc.JWKSURL); c.jwks == nil || c.jwks.url != jwksURL {
			c.jwks = newJWKSCache(jwksURL, c.httpClient)
		}
		cache := c.jwks
		c.docMu.Unlock()
		expectedIss := doc.Issuer
		if expectedIss == "" {
			expectedIss = c.issuerURL
		}
		claims, key, verr := verifyIDToken(ctx, cache, tok.IDToken, expectedIss, c.clientID)
		if verr != nil {
			return ExternalUser{}, verr
		}
		verifiedSub = claims.Subject
		authenticated, err = exchangeAuthTime(claims.AuthTime, time.Now())
		if err != nil {
			return ExternalUser{}, err
		}
		amr, amrMalformed := parseAMR(claims.AMR)
		acr, acrMalformed := parseACR(claims.ACR)
		if acrMalformed {
			amr = nil
		}
		// A verified token's generation cannot be read again afterwards:
		// without it the exchange fails, retryably.
		if fenceErr != nil {
			return ExternalUser{}, fmt.Errorf("oidc/generic: trust generation of %s: %w", c.name, fenceErr)
		}
		binding := c.binding
		if c.bindingErr == nil {
			binding.JWKS, binding.JWKSObserved = cache.url, true
		}
		proof = &IDProof{Issuer: claims.Issuer, Subject: claims.Subject, AuthTime: authenticated, AMR: amr, AMRMalformed: amrMalformed || acrMalformed, ACR: acr, Key: key,
			Binding: binding, ExchangeHTTPS: advertisedHTTPS(doc), Generation: TrustGeneration{Key: fence.Key, Epoch: fence.Epoch}}
	} else if c.strict {
		return ExternalUser{}, fmt.Errorf("oidc/generic: issuer returned no id_token")
	}

	uReq, err := http.NewRequestWithContext(ctx, http.MethodGet, doc.UserInfoURL, nil)
	if err != nil {
		return ExternalUser{}, fmt.Errorf("oidc/generic: build userinfo req: %w", err)
	}
	uReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	uReq.Header.Set("Accept", "application/json")
	uResp, err := send(c.httpClient, uReq)
	if err != nil {
		return ExternalUser{}, fmt.Errorf("oidc/generic: userinfo: %w", err)
	}
	defer uResp.Body.Close()
	if uResp.StatusCode/100 != 2 {
		return ExternalUser{}, fmt.Errorf("oidc/generic: userinfo %d", uResp.StatusCode)
	}
	var info struct {
		Sub               string `json:"sub"`
		Email             string `json:"email"`
		EmailVerified     bool   `json:"email_verified"`
		Name              string `json:"name"`
		PreferredUsername string `json:"preferred_username"`
	}
	if err := json.NewDecoder(io.LimitReader(uResp.Body, maxOIDCBodyBytes)).Decode(&info); err != nil {
		return ExternalUser{}, fmt.Errorf("oidc/generic: decode userinfo: %w", err)
	}
	if verifiedSub != "" && info.Sub != verifiedSub {
		// The userinfo subject must match the verified ID-token subject — else
		// the two halves of the response describe different users (token
		// substitution).
		return ExternalUser{}, fmt.Errorf("oidc/generic: userinfo subject mismatch")
	}
	if info.Email == "" {
		return ExternalUser{}, ErrEmailMissing
	}
	if !info.EmailVerified {
		// Reject unverified emails so an adversary who can register the
		// address at the IdP before the owner verifies it cannot claim
		// the iterion account associated with that email.
		return ExternalUser{}, ErrEmailNotVerified
	}
	name := info.Name
	if name == "" {
		name = info.PreferredUsername
	}
	return ExternalUser{
		Provider: c.Name(),
		Subject:  info.Sub,
		AuthTime: authenticated,
		Email:    info.Email,
		Name:     name,
		Proof:    proof,
	}, nil
}
