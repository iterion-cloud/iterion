package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/SocialGouv/iterion/pkg/connection"
	"github.com/SocialGouv/iterion/pkg/forge"
	"github.com/SocialGouv/iterion/pkg/secrets"
	"github.com/SocialGouv/iterion/pkg/secure/hostfold"
	"github.com/SocialGouv/iterion/pkg/store"
	"github.com/SocialGouv/iterion/pkg/webhooks"
)

// The forge credential egress chokepoint.
//
// Invariant: the server presents a forge credential only to an ORIGIN bound
// to it by data the server alone controls, and checks that on EVERY request
// it actually sends, redirects included.
//
//   - A boundForgeCredential carries the token together with the exact
//     origins it may reach. One constructor per source decides them: a
//     connection's token → the connection's immutable base; a generic
//     secret a connection or a repository integration manages (found by its
//     ManagedSecretID, never inferred from the hosts it carries) → that
//     connection's base; any other stored secret (hand-entered) → the
//     canonical SaaS origin of the LANE's provider or a host the operator
//     lists in ITERION_WEBHOOK_FORGE_HOSTS. A bot binding's admin-set hosts
//     only narrow that set, and an empty result refuses every request: "no
//     origin allowed" is never read as "unrestricted".
//   - forgeEgressClient builds the *http.Client every forge client carrying
//     such a token uses: its RoundTripper checks scheme, host and port of each
//     request against the credential's origins, and its CheckRedirect refuses
//     any origin change (an https→http downgrade is one). Go forwards a
//     custom credential header such as GitLab's PRIVATE-TOKEN across a
//     cross-domain redirect; this client never sends that hop.
//
// Origins are exact: scheme, IDNA-folded host without its trailing dot, and
// port (the scheme's default port normalised away, any other port kept). No
// suffix rule — a subdomain of a bound host is another origin.

// forgeOrigin is one exact origin a credential may be presented to.
type forgeOrigin struct {
	scheme string // "https", or "http" outside strict mode
	host   string // IDNA-folded, lower-case, no trailing dot; IPv6 without brackets
	port   string // "" for the scheme's default port
}

// hostPort renders host[:port] — the spelling an operator writes in a host
// list (ITERION_WEBHOOK_FORGE_HOSTS, a binding's allowed_hosts).
func (o forgeOrigin) hostPort() string {
	h := o.host
	if strings.Contains(h, ":") {
		h = "[" + h + "]"
	}
	if o.port == "" {
		return h
	}
	return h + ":" + o.port
}

func (o forgeOrigin) String() string { return o.scheme + "://" + o.hostPort() }

// errForgeEgressRefused is the identity of every refusal the chokepoint
// emits: a request, redirect or base URL the credential is not bound to.
var errForgeEgressRefused = errors.New("forge credential egress refused")

// parseForgeOrigin canonicalises the origin of an absolute forge URL. It
// refuses userinfo, an empty or unfoldable host, a non-numeric port, and any
// scheme but https — plain http is accepted only outside strict mode (a
// loopback-bound single-tenant server, where a forge on the operator's own
// network is legitimate).
func parseForgeOrigin(raw string, strict bool) (forgeOrigin, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return forgeOrigin{}, fmt.Errorf("forge URL %q does not parse: %w", raw, err)
	}
	return forgeOriginOfURL(u, strict)
}

func forgeOriginOfURL(u *url.URL, strict bool) (forgeOrigin, error) {
	if u == nil {
		return forgeOrigin{}, errors.New("forge URL is missing")
	}
	if u.User != nil {
		return forgeOrigin{}, fmt.Errorf("forge URL of host %q carries userinfo", u.Hostname())
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
	case "http":
		if strict {
			return forgeOrigin{}, fmt.Errorf("forge URL of host %q is plain http: this server only presents forge credentials over https", u.Hostname())
		}
	default:
		return forgeOrigin{}, fmt.Errorf("forge URL scheme %q is not http(s)", u.Scheme)
	}
	host := hostfold.Canonical(u.Hostname())
	if host == "" {
		return forgeOrigin{}, fmt.Errorf("forge URL %q has no usable host", u.Redacted())
	}
	port := u.Port()
	if port != "" {
		n, perr := strconv.Atoi(port)
		if perr != nil || n <= 0 || n > 65535 {
			return forgeOrigin{}, fmt.Errorf("forge URL of host %q has an invalid port %q", host, port)
		}
		port = strconv.Itoa(n)
		if (scheme == "https" && n == 443) || (scheme == "http" && n == 80) {
			port = ""
		}
	}
	return forgeOrigin{scheme: scheme, host: host, port: port}, nil
}

// canonicalHostPort folds an operator-written host[:port] entry the way an
// origin's hostPort renders: IDNA-folded host, no trailing dot, port 443
// dropped. "" when the entry has no usable host.
func canonicalHostPort(entry string) string {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return ""
	}
	if strings.Contains(entry, "://") {
		if o, err := parseForgeOrigin(entry, false); err == nil {
			return o.hostPort()
		}
		return ""
	}
	host, port := entry, ""
	if h, p, err := net.SplitHostPort(entry); err == nil {
		host, port = h, p
	}
	host = hostfold.Canonical(strings.Trim(host, "[]"))
	if host == "" {
		return ""
	}
	if port == "443" {
		port = ""
	}
	return forgeOrigin{host: host, port: port}.hostPort()
}

// forgeAPIOrigins is the per-provider table of the origins a forge's WEB
// origin authorises its credential to reach: the web origin itself (git
// over https, GHE's /api/v3, GitLab's /api/v4, Forgejo's /api/v1 all live
// there) and, for github.com alone, api.github.com — the REST host
// forgegithub.APIBaseFor maps it to.
func forgeAPIOrigins(provider forge.Provider, web forgeOrigin) []forgeOrigin {
	out := []forgeOrigin{web}
	if provider == forge.ProviderGitHub && web.scheme == "https" && web.host == "github.com" && web.port == "" {
		out = append(out, forgeOrigin{scheme: "https", host: "api.github.com"})
	}
	return out
}

// boundForge is one forge instance a credential is bound to.
type boundForge struct {
	provider forge.Provider
	web      forgeOrigin
}

// forgeCredProvenance names where a credential's origin binding comes from.
type forgeCredProvenance string

const (
	// provenanceConnection: a token a connection holds (its admin token, its
	// minted installation token, a repository's minted bot), bound to the
	// connection's immutable base.
	provenanceConnection forgeCredProvenance = "connection"
	// provenanceCallerToken: a token the CALLER presents for the base it
	// names (the connect flows, a pasted admin token): it is the caller's
	// own, so the base it names is the binding.
	provenanceCallerToken forgeCredProvenance = "caller-token"
	// provenanceManagedSecret: a generic secret a connection or a repository
	// integration manages (ManagedSecretID), bound to that connection.
	provenanceManagedSecret forgeCredProvenance = "managed-secret"
	// provenanceHandEntered: any other stored secret, bound to the lane
	// provider's SaaS origin and the operator's ITERION_WEBHOOK_FORGE_HOSTS.
	provenanceHandEntered forgeCredProvenance = "hand-entered-secret"
)

// boundForgeCredential is a forge token together with the forges it may be
// presented to. Build it only through the constructors below; an empty
// forges list refuses every request, and why says what left it empty.
type boundForgeCredential struct {
	token      string
	provider   forge.Provider
	forges     []boundForge
	provenance forgeCredProvenance
	source     string // "connection <id>", "secret <id>" — never the value
	why        string // why forges is empty, when it is
}

// origins is the exact origin set the credential may reach.
func (c boundForgeCredential) origins() []forgeOrigin {
	var out []forgeOrigin
	seen := map[forgeOrigin]bool{}
	for _, f := range c.forges {
		for _, o := range forgeAPIOrigins(f.provider, f.web) {
			if !seen[o] {
				seen[o] = true
				out = append(out, o)
			}
		}
	}
	return out
}

// allowsOrigin reports whether o is one of the credential's origins.
func (c boundForgeCredential) allowsOrigin(o forgeOrigin) bool {
	for _, a := range c.origins() {
		if a == o {
			return true
		}
	}
	return false
}

// describe renders the binding for an error message (no token).
func (c boundForgeCredential) describe() string {
	var names []string
	for _, o := range c.origins() {
		names = append(names, o.String())
	}
	sort.Strings(names)
	src := c.source
	if src == "" {
		src = string(c.provenance)
	}
	if len(names) == 0 {
		if c.why != "" {
			return src + " (" + string(c.provenance) + ") may reach no origin: " + c.why
		}
		return src + " (" + string(c.provenance) + ") may reach no origin"
	}
	return src + " (" + string(c.provenance) + ") is bound to " + strings.Join(names, ", ")
}

// remedy names what an operator does to legitimately reach a refused
// origin with this kind of credential.
func (c boundForgeCredential) remedy() string {
	switch c.provenance {
	case provenanceHandEntered:
		return "connect the forge as a team integration, or have the operator list the host in ITERION_WEBHOOK_FORGE_HOSTS"
	case provenanceManagedSecret, provenanceConnection:
		return "use the connection of that forge instance"
	default:
		return "present a credential issued by that forge instance"
	}
}

// permits checks that rawURL's origin is one the credential may reach. The
// error wraps errForgeEgressRefused.
func (c boundForgeCredential) permits(rawURL string, strict bool) error {
	o, err := parseForgeOrigin(rawURL, strict)
	if err != nil {
		return fmt.Errorf("%w: %v", errForgeEgressRefused, err)
	}
	if !c.allowsOrigin(o) {
		return fmt.Errorf("%w: %s is not an origin %s — %s", errForgeEgressRefused, o, c.describe(), c.remedy())
	}
	return nil
}

// narrowToHosts keeps the forges a host list names (a bot binding's
// admin-set allowed_hosts): exact host[:port] equality against the forge's
// web origin or one of its API origins. It never adds a forge, and an empty
// result stays empty — the caller refuses.
func (c boundForgeCredential) narrowToHosts(hosts []string, what string) boundForgeCredential {
	if len(hosts) == 0 {
		return c
	}
	want := map[string]bool{}
	for _, h := range hosts {
		if hp := canonicalHostPort(h); hp != "" {
			want[hp] = true
		}
	}
	var kept []boundForge
	for _, f := range c.forges {
		for _, o := range forgeAPIOrigins(f.provider, f.web) {
			if want[o.hostPort()] {
				kept = append(kept, f)
				break
			}
		}
	}
	out := c
	out.forges = kept
	if len(kept) == 0 {
		out.why = what + " (" + strings.Join(hosts, ", ") + ") leaves none of the credential's origins"
	}
	return out
}

// forgesForBase binds provider's forge at base, or explains why it cannot.
func forgesForBase(provider forge.Provider, base string, strict bool) ([]boundForge, string) {
	o, err := parseForgeOrigin(base, strict)
	if err != nil {
		return nil, err.Error()
	}
	return []boundForge{{provider: provider, web: o}}, ""
}

// forgeCredentialForConnection binds a token a connection holds to the
// connection's base — set at creation and never PATCHed.
func forgeCredentialForConnection(conn forge.Connection, token string, strict bool) boundForgeCredential {
	forges, why := forgesForBase(conn.Provider, conn.BaseURL(), strict)
	return boundForgeCredential{
		token: token, provider: conn.Provider, forges: forges,
		provenance: provenanceConnection, source: "connection " + conn.ID, why: why,
	}
}

// forgeCredentialForCallerToken binds a token the caller presents for the
// base it names: the caller's own credential for its own forge.
func forgeCredentialForCallerToken(provider forge.Provider, base, token string, strict bool) boundForgeCredential {
	forges, why := forgesForBase(provider, connection.CanonicalBaseURL(provider, base), strict)
	return boundForgeCredential{
		token: token, provider: provider, forges: forges,
		provenance: provenanceCallerToken, source: "caller-supplied token", why: why,
	}
}

// operatorForgeHosts reads ITERION_WEBHOOK_FORGE_HOSTS — the operator's
// list of self-hosted forge hosts a hand-entered secret may reach. Read
// through envOperator: no team admin writes it.
func operatorForgeHosts() []string {
	var out []string
	for _, h := range strings.Split(envOperator("ITERION_WEBHOOK_FORGE_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// handEnteredForges is the binding of a stored secret no connection
// manages: the lane provider's canonical SaaS origin, plus each host the
// operator lists in ITERION_WEBHOOK_FORGE_HOSTS (https, and plain http
// outside strict mode). A team connection's host does NOT qualify: a team
// admin creates connections to any host.
func handEnteredForges(laneProvider forge.Provider, strict bool) []boundForge {
	var out []boundForge
	if saas := connection.DefaultBaseURL(laneProvider); saas != "" {
		if o, err := parseForgeOrigin(saas, strict); err == nil {
			out = append(out, boundForge{provider: laneProvider, web: o})
		}
	}
	schemes := []string{"https"}
	if !strict {
		schemes = append(schemes, "http")
	}
	for _, h := range operatorForgeHosts() {
		hp := canonicalHostPort(h)
		if hp == "" {
			continue
		}
		for _, sc := range schemes {
			if o, err := parseForgeOrigin(sc+"://"+hp, strict); err == nil {
				out = append(out, boundForge{provider: laneProvider, web: o})
			}
		}
	}
	return out
}

// forgeSecretOwner finds the connection that manages secretID, either as its
// own ManagedSecretID or through one of its repository integrations. ok is
// false when nothing manages it; a store failure is an error, never a
// silent "hand-entered".
func (s *Server) forgeSecretOwner(ctx context.Context, tenantID, secretID string) (forge.Connection, bool, error) {
	if s.forgeConnections == nil || secretID == "" {
		return forge.Connection{}, false, nil
	}
	tctx := store.WithTenant(ctx, tenantID)
	conns, err := s.forgeConnections.ListByTenant(tctx, tenantID)
	if err != nil {
		return forge.Connection{}, false, fmt.Errorf("list the forge connections of team %s to bind secret %s: %w", tenantID, secretID, err)
	}
	for _, c := range conns {
		if c.ManagedSecretID == secretID {
			return c, true, nil
		}
	}
	if s.forgeIntegrations == nil {
		return forge.Connection{}, false, nil
	}
	ints, err := s.forgeIntegrations.ListByTenant(tctx, tenantID)
	if err != nil {
		return forge.Connection{}, false, fmt.Errorf("list the forge integrations of team %s to bind secret %s: %w", tenantID, secretID, err)
	}
	for _, ri := range ints {
		if ri.ManagedSecretID != secretID {
			continue
		}
		for _, c := range conns {
			if c.ID == ri.ConnectionID {
				return c, true, nil
			}
		}
		// The integration names a connection this team no longer holds:
		// the secret is managed, by nothing that can bind it.
		return forge.Connection{ID: ri.ConnectionID, TenantID: tenantID}, true, nil
	}
	return forge.Connection{}, false, nil
}

// forgeCredentialForSecret binds a resolved generic secret. Provenance is
// read from the store (which connection, if any, manages the secret's id),
// never from the hosts the secret or its binding carry: a binding's hosts
// are admin-set and the security-read write unions hosts onto hand-made
// secrets. bindingHosts narrow the result.
func (s *Server) forgeCredentialForSecret(ctx context.Context, tenantID string, laneProvider forge.Provider, secretID, token string, bindingHosts []string) (boundForgeCredential, error) {
	strict := s.outboundStrict()
	owner, managed, err := s.forgeSecretOwner(ctx, tenantID, secretID)
	if err != nil {
		return boundForgeCredential{}, err
	}
	var cred boundForgeCredential
	if managed {
		cred = boundForgeCredential{token: token, provider: laneProvider, provenance: provenanceManagedSecret, source: "secret " + secretID}
		if owner.Provider == "" {
			cred.why = "the connection " + owner.ID + " that manages it no longer exists"
		} else {
			cred.forges, cred.why = forgesForBase(owner.Provider, owner.BaseURL(), strict)
		}
	} else {
		cred = boundForgeCredential{
			token: token, provider: laneProvider, provenance: provenanceHandEntered, source: "secret " + secretID,
			forges: handEnteredForges(laneProvider, strict),
		}
		if len(cred.forges) == 0 {
			cred.why = "lane provider " + string(laneProvider) + " has no canonical SaaS origin and ITERION_WEBHOOK_FORGE_HOSTS lists none"
		}
	}
	return cred.narrowToHosts(bindingHosts, "the bot binding's allowed_hosts"), nil
}

// laneForgeProvider maps a webhook lane's provider onto the forge provider
// whose SaaS origin a hand-entered secret is bound to on that lane.
func laneForgeProvider(p webhooks.Provider) forge.Provider {
	switch p {
	case webhooks.ProviderGitHub:
		return forge.ProviderGitHub
	case webhooks.ProviderForgejo:
		return forge.ProviderForgejo
	default:
		return forge.ProviderGitLab
	}
}

// resolveForgeCredential resolves the bot's forge_token for the webhook's
// tenant (per-webhook secret override first, then binding, then team
// secret) and binds it. ok is false when no forge_token resolves.
func (s *Server) resolveForgeCredential(ctx context.Context, cfg webhooks.Config, laneProvider forge.Provider, botID string) (boundForgeCredential, bool, error) {
	return s.resolveBotForgeCredential(ctx, cfg.TenantID, botID, laneProvider, cfg.SecretOverrides)
}

// resolveBotForgeCredential is the one reader of a bot's forge_token
// plaintext in this package: every caller receives it bound.
func (s *Server) resolveBotForgeCredential(ctx context.Context, tenantID, botID string, laneProvider forge.Provider, overrides map[string]string) (boundForgeCredential, bool, error) {
	if s.genericSecrets == nil || s.sealer == nil {
		return boundForgeCredential{}, false, nil
	}
	ctx = store.WithTenant(ctx, tenantID)
	res, err := secrets.ResolveGenericWithBindings(ctx, s.genericSecrets, s.botBindings, tenantID, "", botID, []string{"forge_token"}, overrides, s.sealer, s.logger)
	if err != nil {
		return boundForgeCredential{}, false, err
	}
	r, ok := res["forge_token"]
	if !ok || len(r.Plaintext) == 0 {
		return boundForgeCredential{}, false, nil
	}
	cred, err := s.forgeCredentialForSecret(ctx, tenantID, laneProvider, r.SecretID, string(r.Plaintext), r.BindingHosts)
	if err != nil {
		return boundForgeCredential{}, false, err
	}
	return cred, true, nil
}

// forgeCredentialRefusal checks cred may reach baseURL before a client is
// built for it, answering the refusal a delivery records ("" when it may).
// The client's transport enforces the same binding on every request; this
// early check gives the refusal its words.
func (s *Server) forgeCredentialRefusal(cfg webhooks.Config, cred boundForgeCredential, baseURL string) string {
	if err := cred.permits(baseURL, s.outboundStrict()); err != nil {
		if s.logger != nil {
			s.logger.Warn("webhook %s: forge_token not presented: %v", cfg.ID, err)
		}
		return err.Error()
	}
	return ""
}

// forgeEgressClient is the HTTP client a forge client carrying cred's token
// sends through. It wraps forgeHTTPClient's SSRF-guarded, counted transport
// (it does not replace it) with a per-request origin check, and refuses
// every redirect that changes origin.
func (s *Server) forgeEgressClient(cred boundForgeCredential) *http.Client {
	base := s.forgeHTTPClient()
	strict := s.outboundStrict()
	check := func(u *url.URL) error {
		o, err := forgeOriginOfURL(u, strict)
		if err != nil {
			return fmt.Errorf("%w: %v", errForgeEgressRefused, err)
		}
		if cred.allowsOrigin(o) {
			return nil
		}
		return fmt.Errorf("%w: %s is not an origin %s — %s", errForgeEgressRefused, o, cred.describe(), cred.remedy())
	}
	return &http.Client{
		Timeout:   base.Timeout,
		Transport: forgeEgressTransport{base: base.Transport, check: check},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("forge: stopped after 10 redirects")
			}
			prev, err := forgeOriginOfURL(via[len(via)-1].URL, strict)
			if err != nil {
				return fmt.Errorf("%w: %v", errForgeEgressRefused, err)
			}
			next, err := forgeOriginOfURL(req.URL, strict)
			if err != nil {
				return fmt.Errorf("%w: redirect from %s: %v", errForgeEgressRefused, prev, err)
			}
			if next != prev {
				return fmt.Errorf("%w: redirect from %s to another origin %s", errForgeEgressRefused, prev, next)
			}
			return nil
		},
	}
}

// forgeConnectionEgressClient is the egress client of the credentials a
// connection's GitHub App identity signs (the App JWT of an installation
// mint or read): bound to the connection's base like its tokens.
func (s *Server) forgeConnectionEgressClient(conn forge.Connection) *http.Client {
	return s.forgeEgressClient(forgeCredentialForConnection(conn, "", s.outboundStrict()))
}

// forgeEgressTransport refuses, before anything is sent, a request whose
// origin the credential is not bound to.
type forgeEgressTransport struct {
	base  http.RoundTripper
	check func(*url.URL) error
}

func (t forgeEgressTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.check(req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.base.RoundTrip(req)
}

// canonicalForgeBase renders a base URL's origin through the chokepoint's
// canonicalisation, shape only (the scheme policy is enforced at egress,
// where the server's strictness is known).
func canonicalForgeBase(raw string) (forgeOrigin, error) {
	return parseForgeOrigin(raw, false)
}
