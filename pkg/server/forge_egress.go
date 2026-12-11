package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/iterion-cloud/iterion/pkg/bundle"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/forge"
	"github.com/iterion-cloud/iterion/pkg/pluginsource"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/secure/hostfold"
	"github.com/iterion-cloud/iterion/pkg/server/cloudpublisher"
	"github.com/iterion-cloud/iterion/pkg/store"
	"github.com/iterion-cloud/iterion/pkg/trigger"
	"github.com/iterion-cloud/iterion/pkg/webhooks"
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
//     lists in ITERION_WEBHOOK_FORGE_HOSTS for that provider. A bot
//     binding's admin-set hosts only narrow that set, and an empty result
//     refuses every request: "no origin allowed" is never read as
//     "unrestricted".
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

// canonicalHostOnly is the host of an operator-written host[:port] entry
// (or origin), folded as an origin's host is — IDNA-folded, lower-case, no
// trailing dot, an IPv6 literal unbracketed — with any port dropped. "" when
// the entry has no usable host.
func canonicalHostOnly(entry string) string {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return ""
	}
	if strings.Contains(entry, "://") {
		if o, err := parseForgeOrigin(entry, false); err == nil {
			return o.host
		}
		return ""
	}
	host := entry
	if h, _, err := net.SplitHostPort(entry); err == nil {
		host = h
	}
	return hostfold.Canonical(strings.Trim(host, "[]"))
}

// connectionOnHost reports whether a connection's base names host: both
// sides folded by canonicalHostPort, so a base stored as https://host:443,
// with a trailing dot or in another case is the host a delivery names.
func connectionOnHost(baseURL, host string) bool {
	want := canonicalHostPort(host)
	return want != "" && canonicalHostPort(baseURL) == want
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

// describe renders the binding for an error message: the credential's
// source and provenance, and what kind of origin it reaches — never the
// origins themselves. A refusal lands in team-readable delivery rows and API
// bodies, and a hand-entered secret's origins are the operator's host list
// (every customer's forge on a shared deployment). No token either.
func (c boundForgeCredential) describe() string {
	src := c.source
	if src == "" {
		src = string(c.provenance)
	}
	head := src + " (" + string(c.provenance) + ")"
	if len(c.forges) == 0 {
		if c.why != "" {
			return head + " may reach no origin: " + c.why
		}
		return head + " may reach no origin"
	}
	switch c.provenance {
	case provenanceHandEntered:
		return head + ", which reaches only its lane's SaaS origin and an operator-listed host"
	case provenanceManagedSecret:
		return head + ", which reaches only the forge of the connection that manages it"
	case provenanceConnection:
		return head + ", which reaches only its connection's forge"
	default:
		return head + ", which reaches only the forge it was presented for"
	}
}

// remedy names what an operator does to legitimately reach the refused
// origin with this kind of credential. For a hand-entered secret it spells
// the exact ITERION_WEBHOOK_FORGE_HOSTS entry that admits refused — and
// only that entry: the caller chose the refused origin, so naming it
// discloses nothing, while the list's content stays out of the
// team-readable refusal.
func (c boundForgeCredential) remedy(refused forgeOrigin) string {
	switch c.provenance {
	case provenanceHandEntered:
		return "connect the forge as a team integration, or have the operator add the entry " +
			operatorForgeHostEntry(c.provider, refused.hostPort()) + " to ITERION_WEBHOOK_FORGE_HOSTS"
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
		return fmt.Errorf("%w: %s is not an origin of %s — %s", errForgeEgressRefused, o, c.describe(), c.remedy(o))
	}
	return nil
}

// narrowToHosts keeps the forges a host list names (a bot binding's
// admin-set allowed_hosts): exact equality of the canonical HOST
// (canonicalHostOnly) against the forge's web origin or one of its API
// origins, whatever port either names. A binding entry names a host, never a
// port (the binding write refuses host:port), so a forge served on a custom
// port is narrowed by its host; the port stays the credential's own, bound
// from its connection or the operator's list. It never adds a forge, and an
// empty result stays empty — the caller refuses.
func (c boundForgeCredential) narrowToHosts(hosts []string, what string) boundForgeCredential {
	if len(hosts) == 0 {
		return c
	}
	want := map[string]bool{}
	for _, h := range hosts {
		if host := canonicalHostOnly(h); host != "" {
			want[host] = true
		}
	}
	var kept []boundForge
	for _, f := range c.forges {
		for _, o := range forgeAPIOrigins(f.provider, f.web) {
			if want[o.host] {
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

// operatorForgeHost is one entry of ITERION_WEBHOOK_FORGE_HOSTS: a
// self-hosted forge host, scoped to the provider it runs.
type operatorForgeHost struct {
	provider forge.Provider
	hostPort string // canonicalHostPort form
}

// operatorForgeHostsSyntax names the accepted entry shape in every refusal.
const operatorForgeHostsSyntax = "comma-separated <provider>:<host[:port]> entries, provider one of github, gitlab, forgejo (e.g. gitlab:gitlab.corp.example,forgejo:git.example:8443)"

// operatorForgeHostEntry spells the ITERION_WEBHOOK_FORGE_HOSTS entry that
// admits hostPort (canonicalHostPort form) for provider, in the grammar
// parseOperatorForgeHosts accepts. A credential that cannot know its lane's
// provider (no single provider) gets the placeholder with its choices.
func operatorForgeHostEntry(provider forge.Provider, hostPort string) string {
	switch provider {
	case forge.ProviderGitHub, forge.ProviderGitLab, forge.ProviderForgejo:
		return string(provider) + ":" + hostPort
	default:
		return "<provider>:" + hostPort + " (<provider> one of github, gitlab, forgejo: the forge kind it runs)"
	}
}

// parseOperatorForgeHosts parses ITERION_WEBHOOK_FORGE_HOSTS. Every entry
// names its provider: a host listed for one forge kind never binds a
// credential, nor admits a delivery, on another kind's lane. An entry
// without a provider is an error, never read as "every provider".
func parseOperatorForgeHosts(raw string) ([]operatorForgeHost, error) {
	var out []operatorForgeHost
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		prefix, rest, ok := strings.Cut(entry, ":")
		var provider forge.Provider
		switch strings.ToLower(strings.TrimSpace(prefix)) {
		case "github":
			provider = forge.ProviderGitHub
		case "gitlab":
			provider = forge.ProviderGitLab
		case "forgejo":
			provider = forge.ProviderForgejo
		default:
			ok = false
		}
		if !ok {
			return nil, fmt.Errorf("ITERION_WEBHOOK_FORGE_HOSTS entry %q names no forge provider: the variable takes %s", entry, operatorForgeHostsSyntax)
		}
		rest = strings.TrimSpace(rest)
		hp := canonicalHostPort(rest)
		if hp == "" || strings.ContainsAny(rest, "/@") {
			return nil, fmt.Errorf("ITERION_WEBHOOK_FORGE_HOSTS entry %q has no usable host[:port]: the variable takes %s", entry, operatorForgeHostsSyntax)
		}
		out = append(out, operatorForgeHost{provider: provider, hostPort: hp})
	}
	return out, nil
}

// operatorForgeHosts reads ITERION_WEBHOOK_FORGE_HOSTS — the operator's
// list of self-hosted forge hosts — and keeps provider's entries. Read
// through envOperator: no team admin writes it. A malformed list is an
// error; the server refuses to start on one (validateOperatorForgeHosts).
func operatorForgeHosts(provider forge.Provider) ([]string, error) {
	all, err := parseOperatorForgeHosts(envOperator("ITERION_WEBHOOK_FORGE_HOSTS"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, h := range all {
		if h.provider == provider {
			out = append(out, h.hostPort)
		}
	}
	return out, nil
}

// operatorForgeHostsConfigured reports whether ITERION_WEBHOOK_FORGE_HOSTS
// lists anything at all, of any provider.
func operatorForgeHostsConfigured() bool {
	return strings.TrimSpace(strings.ReplaceAll(envOperator("ITERION_WEBHOOK_FORGE_HOSTS"), ",", "")) != ""
}

// validateOperatorForgeHosts is the boot check of ITERION_WEBHOOK_FORGE_HOSTS.
func validateOperatorForgeHosts() error {
	_, err := parseOperatorForgeHosts(envOperator("ITERION_WEBHOOK_FORGE_HOSTS"))
	return err
}

// handEnteredForges is the binding of a stored secret no connection
// manages: the lane provider's canonical SaaS origin, plus each host the
// operator lists in ITERION_WEBHOOK_FORGE_HOSTS FOR THAT PROVIDER (https,
// and plain http outside strict mode). A team connection's host does NOT
// qualify: a team admin creates connections to any host.
func handEnteredForges(laneProvider forge.Provider, strict bool) ([]boundForge, error) {
	var out []boundForge
	if saas := connection.DefaultBaseURL(laneProvider); saas != "" {
		if o, err := parseForgeOrigin(saas, strict); err == nil {
			out = append(out, boundForge{provider: laneProvider, web: o})
		}
	}
	hosts, err := operatorForgeHosts(laneProvider)
	if err != nil {
		return nil, err
	}
	schemes := []string{"https"}
	if !strict {
		schemes = append(schemes, "http")
	}
	for _, hp := range hosts {
		for _, sc := range schemes {
			if o, err := parseForgeOrigin(sc+"://"+hp, strict); err == nil {
				out = append(out, boundForge{provider: laneProvider, web: o})
			}
		}
	}
	return out, nil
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

// forgeCredentialForManagedSecret binds a generic secret owner manages (as
// forgeSecretOwner found it) to owner's base. An owner without a provider is
// a connection the team no longer holds: the credential reaches nothing. A
// pat connection's managed secret is a copy of its token, so a token the
// pasted-token policy refuses reaches nothing either: the same
// connection.StoredPATRefusal connection.ForgeAdminToken applies to the
// connection's own copy.
func forgeCredentialForManagedSecret(owner forge.Connection, laneProvider forge.Provider, secretID, token string, strict bool) boundForgeCredential {
	cred := boundForgeCredential{token: token, provider: laneProvider, provenance: provenanceManagedSecret, source: "secret " + secretID}
	if owner.Provider == "" {
		cred.why = "the connection " + owner.ID + " that manages it no longer exists"
		return cred
	}
	if err := connection.StoredPATRefusal(owner, token); err != nil {
		cred.why = "it is a copy of its connection's token — " + err.Error()
		return cred
	}
	cred.forges, cred.why = forgesForBase(owner.Provider, owner.BaseURL(), strict)
	return cred
}

// forgeCredentialForHandEnteredSecret binds a stored secret no connection
// manages to the SaaS origin of each provider and the operator's
// ITERION_WEBHOOK_FORGE_HOSTS entries for it. A webhook lane names its one
// provider; only a caller that cannot know the lane names several.
func forgeCredentialForHandEnteredSecret(secretID, token string, strict bool, providers ...forge.Provider) (boundForgeCredential, error) {
	cred := boundForgeCredential{token: token, provenance: provenanceHandEntered, source: "secret " + secretID}
	if len(providers) == 1 {
		cred.provider = providers[0]
	}
	var names []string
	for _, p := range providers {
		forges, err := handEnteredForges(p, strict)
		if err != nil {
			return boundForgeCredential{}, err
		}
		cred.forges = append(cred.forges, forges...)
		names = append(names, string(p))
	}
	if len(cred.forges) == 0 {
		cred.why = "provider " + strings.Join(names, ", ") + " has no canonical SaaS origin and ITERION_WEBHOOK_FORGE_HOSTS lists none of its hosts"
	}
	return cred, nil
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
		cred = forgeCredentialForManagedSecret(owner, laneProvider, secretID, token, strict)
	} else if cred, err = forgeCredentialForHandEnteredSecret(secretID, token, strict, laneProvider); err != nil {
		return boundForgeCredential{}, err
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
	// The use is committed once the token is bound to a forge: a token the
	// binding refuses (no owning connection, a refused pasted token) reaches
	// nothing, so it records nothing.
	pending, err := secrets.NewPendingUses(s.credentialUses())
	if err != nil {
		return boundForgeCredential{}, false, err
	}
	res, err := secrets.ResolveGenericWithBindings(ctx, s.genericSecrets, s.botBindings, tenantID, "", botID, []string{"forge_token"}, overrides, s.sealer, pending, s.logger)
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
	if len(cred.forges) > 0 {
		pending.Commit(ctx)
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
		return fmt.Errorf("%w: %s is not an origin of %s — %s", errForgeEgressRefused, o, cred.describe(), cred.remedy(o))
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

// Write-time judgment of secret_overrides.
//
// A secret_overrides pin is judged when it is WRITTEN by the rule the
// chokepoint applies when a credential is presented, so a pin that could
// never be presented is a 400 naming its remedy instead of a refusal the
// operator only meets in a delivery log. The judgment reads provenance the
// way forgeCredentialForSecret does (who manages the secret's id), never
// the secret's name: an admin renames a hand-entered secret at will, which
// is also why a managed secret is never renamed (refuseManagedSecretGesture).
//
//   - A managed secret (a forge connection's token, or a repository
//     integration's minted bot token) is accepted only under a forge-secret
//     name of the lane's bots, only while its connection exists, and only on
//     a lane that connection serves: a webhook of the connection's provider
//     whose forge_base_url, when pinned, is one of the connection's
//     origins; a trigger subscription naming a repository the connection
//     integrates.
//   - A hand-entered secret under a forge-secret name on a pinned forge
//     webhook must be bound to the pin: the lane provider's SaaS origin or a
//     host ITERION_WEBHOOK_FORGE_HOSTS lists for that provider. Under any
//     other name, or on a lane without a pin, it keeps its alias: the server
//     presents it to no forge but through the egress client, which binds it
//     the same way.

// errForgeBindingCheck marks a judgment that could not be made (a store
// read failed): a server fault, never the caller's 400.
var errForgeBindingCheck = errors.New("forge credential binding could not be checked")

// secretOverrideStatus is the HTTP status a validateSecretOverrides error
// answers.
func secretOverrideStatus(err error) int {
	if errors.Is(err, errForgeBindingCheck) {
		return http.StatusInternalServerError
	}
	return http.StatusBadRequest
}

// secretOverrideLane is what a secret_overrides pin is judged against: the
// lane that will spend it.
type secretOverrideLane struct {
	// kind names the lane in a refusal ("webhook", "trigger subscription").
	kind string
	// forgeNames are the names the server resolves the lane's bots' clone
	// credential under: forge_token and each bot's manifest forge.secret —
	// always among secrets.CloneCredentialNames, since a manifest naming
	// another is refused at load (bundle.ErrForgeSecretNotCloneCredential).
	forgeNames []string
	// provider is a webhook lane's forge provider; "" on a webhook lane that
	// talks to no forge (generic, connector) and on a trigger lane.
	provider forge.Provider
	// pin is a webhook's forge_base_url ("" when unpinned).
	pin string
	// repo is a trigger subscription's repository; byRepo says the lane's
	// forge is known through it (a trigger lane has no pin and no provider).
	repo   string
	byRepo bool
}

// forgeSecretNamesFor is forge_token plus the manifest forge.secret of each
// bot, as the team that owns the lane resolves it: a subset of
// secrets.CloneCredentialNames. A bot whose manifest does not resolve
// contributes the default name only.
func (s *Server) forgeSecretNamesFor(ctx context.Context, tenantID string, botIDs ...string) []string {
	seen := map[string]bool{bundle.DefaultForgeSecretName: true}
	names := []string{bundle.DefaultForgeSecretName}
	for _, id := range botIDs {
		if strings.TrimSpace(id) == "" {
			continue
		}
		var fr *bundle.ForgeRequirements
		if m := s.botManifestFor(ctx, tenantID, id); m != nil {
			fr = m.Forge
		}
		if n := fr.SecretName(); !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// webhookOverrideLane is the lane a webhook's pins are judged against. The
// bots named are the config's bot_ids and default_bot_id; a wildcard
// webhook names no bot, so only forge_token qualifies there.
func (s *Server) webhookOverrideLane(ctx context.Context, cfg webhooks.Config) secretOverrideLane {
	lane := secretOverrideLane{
		kind:       "webhook",
		forgeNames: s.forgeSecretNamesFor(ctx, cfg.TenantID, append([]string{cfg.DefaultBotID}, cfg.BotIDs...)...),
		pin:        strings.TrimSpace(cfg.ForgeBaseURL),
	}
	switch cfg.Provider {
	case webhooks.ProviderGitHub, webhooks.ProviderGitLab, webhooks.ProviderForgejo:
		lane.provider = laneForgeProvider(cfg.Provider)
	}
	return lane
}

// triggerOverrideLane is the lane a trigger subscription's pins are judged
// against: its bot, and the repository it names.
func (s *Server) triggerOverrideLane(ctx context.Context, sub trigger.Subscription) secretOverrideLane {
	return secretOverrideLane{
		kind:       "trigger subscription",
		forgeNames: s.forgeSecretNamesFor(ctx, sub.TenantID, sub.BotID),
		repo:       strings.TrimSpace(sub.Repo),
		byRepo:     true,
	}
}

// judgeSecretOverrideBinding judges one pin (name → secretID) of tenantID
// against lane; nil admits it.
func (s *Server) judgeSecretOverrideBinding(ctx context.Context, tenantID, name, secretID string, lane secretOverrideLane) error {
	owner, managed, err := s.forgeSecretOwner(ctx, tenantID, secretID)
	if err != nil {
		return fmt.Errorf("%w: secret_overrides[%s]: %v", errForgeBindingCheck, name, err)
	}
	isForgeName := slices.Contains(lane.forgeNames, name)
	if !managed {
		if !isForgeName || lane.provider == "" || lane.pin == "" {
			return nil
		}
		return s.judgeOverridePin(name, secretID, owner, managed, lane)
	}
	if !isForgeName {
		return fmt.Errorf("secret_overrides[%s]: secret %q is the managed token of forge connection %s, accepted only under a forge-secret name of this %s's bots (%s) — pin it under one of those names, or pin a secret of your own here",
			name, secretID, owner.ID, lane.kind, strings.Join(lane.forgeNames, ", "))
	}
	if owner.Provider == "" {
		return fmt.Errorf("secret_overrides[%s]: secret %q is managed by forge connection %s, which no longer exists — pin the managed secret of a live connection, or clear the pin", name, secretID, owner.ID)
	}
	if lane.byRepo {
		served, err := s.connectionServesRepo(ctx, tenantID, owner, secretID, lane.repo)
		if err != nil {
			return fmt.Errorf("%w: secret_overrides[%s]: %v", errForgeBindingCheck, name, err)
		}
		if !served {
			repo := lane.repo
			if repo == "" {
				repo = "no repository"
			}
			return fmt.Errorf("secret_overrides[%s]: secret %q is managed by forge connection %s, which does not serve this %s's repository (%s) — name a repository that connection integrates, or pin a secret of that repository's own connection",
				name, secretID, owner.ID, lane.kind, repo)
		}
		return nil
	}
	if lane.provider == "" {
		return fmt.Errorf("secret_overrides[%s]: secret %q is managed by forge connection %s, and this %s talks to no forge — a forge connection's token is pinned on a webhook of its own forge only", name, secretID, owner.ID, lane.kind)
	}
	if owner.Provider != lane.provider {
		return fmt.Errorf("secret_overrides[%s]: secret %q is managed by %s connection %s, and this is a %s %s — pin it on a webhook of that forge, or pin that forge's own connection secret here",
			name, secretID, owner.Provider, owner.ID, lane.provider, lane.kind)
	}
	if lane.pin == "" {
		return nil
	}
	return s.judgeOverridePin(name, secretID, owner, managed, lane)
}

// judgeOverridePin asks the chokepoint whether the secret, bound by the
// constructor a delivery binds it with (owner and managed as
// forgeSecretOwner found them), may be presented to the webhook's pin: a
// managed secret reaches its connection's forge, a hand-entered one the
// lane provider's SaaS origin and that provider's ITERION_WEBHOOK_FORGE_HOSTS
// entries.
func (s *Server) judgeOverridePin(name, secretID string, owner forge.Connection, managed bool, lane secretOverrideLane) error {
	strict := s.outboundStrict()
	var cred boundForgeCredential
	if managed {
		cred = forgeCredentialForManagedSecret(owner, lane.provider, secretID, "", strict)
	} else {
		var err error
		if cred, err = forgeCredentialForHandEnteredSecret(secretID, "", strict, lane.provider); err != nil {
			return fmt.Errorf("%w: secret_overrides[%s]: %v", errForgeBindingCheck, name, err)
		}
	}
	o, err := parseForgeOrigin(lane.pin, strict)
	if err != nil {
		return fmt.Errorf("secret_overrides[%s]: forge_base_url: %v", name, err)
	}
	if !cred.allowsOrigin(o) {
		return fmt.Errorf("secret_overrides[%s]: forge_base_url %s is not an origin of %s — %s", name, o, cred.describe(), cred.remedy(o))
	}
	return nil
}

// connectionServesRepo reports whether conn serves repo through secretID.
// The connection's own managed secret serves every live integration of the
// connection — the orchestrator stamps it on each of them, so no single row
// is "its" integration. Any other managed secret (a repository's minted
// project-bot token) serves only the live integration it belongs to.
func (s *Server) connectionServesRepo(ctx context.Context, tenantID string, conn forge.Connection, secretID, repo string) (bool, error) {
	if repo == "" || secretID == "" || s.forgeIntegrations == nil {
		return false, nil
	}
	ints, err := s.forgeIntegrations.ListByTenant(store.WithTenant(ctx, tenantID), tenantID)
	if err != nil {
		return false, fmt.Errorf("list the forge integrations of team %s: %w", tenantID, err)
	}
	connectionSecret := secretID == conn.ManagedSecretID
	for _, ri := range ints {
		if ri.ConnectionID != conn.ID || ri.Retired || !strings.EqualFold(ri.RepoFullName, repo) {
			continue
		}
		if connectionSecret || ri.ManagedSecretID == secretID {
			return true, nil
		}
	}
	return false, nil
}

// refuseManagedSecretGesture refuses a generic-secrets API gesture
// (renaming, rewriting, deleting) on a secret a forge connection or a
// repository integration manages: its name is what the orchestrator's pins,
// the bot bindings and the by-name readers read, its value is the
// connection's token, and its lifetime is the connection's — each changes
// through the connection only. The error wraps errManagedSecretEdit (409) or
// errForgeBindingCheck (500); nil when no connection manages the secret.
func (s *Server) refuseManagedSecretGesture(ctx context.Context, rec secrets.GenericSecret, gesture string) error {
	owner, managed, err := s.forgeSecretOwner(ctx, rec.ScopeTeamID, rec.ID)
	if err != nil {
		return fmt.Errorf("%w: %v", errForgeBindingCheck, err)
	}
	if !managed {
		return nil
	}
	remedy := "replace the token through the connection (PATCH /api/teams/{id}/forge/connections/" + owner.ID + " with \"pat\"); a repository's minted bot token is rotated by iterion"
	if gesture == "deleted" {
		remedy = "disconnect the connection (DELETE /api/teams/{id}/forge/connections/" + owner.ID + "), or disable the repository's bots, which removes the token it manages"
	}
	return fmt.Errorf("%w: secret %s is managed by forge connection %s and is not %s through the secrets API — %s",
		errManagedSecretEdit, rec.ID, owner.ID, gesture, remedy)
}

// errManagedSecretEdit marks a refused gesture on a managed secret.
var errManagedSecretEdit = errors.New("managed forge secret")

// managedSecretGestureStatus is the HTTP status of a
// refuseManagedSecretGesture error.
func managedSecretGestureStatus(err error) int {
	if errors.Is(err, errForgeBindingCheck) {
		return http.StatusInternalServerError
	}
	return http.StatusConflict
}

// errPluginSourceSecretRefused marks a plugin-source or context-binding read
// credential the server refuses to present to the source's git_url: a 400
// at write time, a failed fetch at launch.
var errPluginSourceSecretRefused = errors.New("plugin source read credential refused")

// pluginSourceSecretStatus is the HTTP status of a bindPluginSourceSecret
// error: the caller's choice is refused (400), anything else is the
// server's failure to check it (500).
func pluginSourceSecretStatus(err error) int {
	if errors.Is(err, errPluginSourceSecretRefused) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// bindPluginSourceSecret binds the read credential a plugin source or a
// context binding names (secretID, in team tenantID) to the origins it may
// reach, and checks gitURL's origin is one of them. The fetcher hands the
// value to git for an admin-chosen URL, so the secret is judged like any
// other stored forge credential: it must be a team-scoped secret of the team
// (never a member's personal one); a secret a forge connection or a
// repository integration manages reaches only that connection's forge; any
// other secret reaches the SaaS origin of the forge its URL names and the
// operator's ITERION_WEBHOOK_FORGE_HOSTS entries. With open set it returns
// the plaintext — only after the origin check passed.
func (s *Server) bindPluginSourceSecret(ctx context.Context, tenantID, secretID, gitURL string, open bool) (string, error) {
	if s.genericSecrets == nil {
		return "", fmt.Errorf("plugin source read credential %s: this server has no secret store to read it from", secretID)
	}
	rec, err := s.genericSecrets.Get(store.WithTenant(ctx, tenantID), secretID)
	if errors.Is(err, secrets.ErrGenericSecretNotFound) {
		return "", fmt.Errorf("%w: secret %s is not a secret of team %s", errPluginSourceSecretRefused, secretID, tenantID)
	}
	if err != nil {
		return "", fmt.Errorf("read plugin source read credential %s of team %s: %w", secretID, tenantID, err)
	}
	if rec.ScopeTeamID != tenantID || rec.ScopeUserID != "" {
		return "", fmt.Errorf("%w: secret %s is not a team-scoped secret of team %s — a plugin source or a context binding is team policy and reads a team secret, never a member's personal one", errPluginSourceSecretRefused, secretID, tenantID)
	}
	strict := s.outboundStrict()
	owner, managed, err := s.forgeSecretOwner(ctx, tenantID, secretID)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errForgeBindingCheck, err)
	}
	var cred boundForgeCredential
	if managed {
		cred = forgeCredentialForManagedSecret(owner, owner.Provider, secretID, "", strict)
	} else if cred, err = forgeCredentialForHandEnteredSecret(secretID, "", strict, forge.ProviderGitHub, forge.ProviderGitLab, forge.ProviderForgejo); err != nil {
		return "", fmt.Errorf("%w: %v", errForgeBindingCheck, err)
	}
	if err := cred.permits(gitURL, strict); err != nil {
		return "", fmt.Errorf("%w: git_url: %v", errPluginSourceSecretRefused, err)
	}
	if !open {
		return "", nil
	}
	if s.sealer == nil {
		return "", fmt.Errorf("plugin source read credential %s: this server has no sealer to open it", secretID)
	}
	plain, err := secrets.UseGenericSecret(ctx, s.credentialUses(), s.sealer, rec)
	if err != nil {
		return "", fmt.Errorf("open plugin source read credential %s: %w", secretID, err)
	}
	return string(plain), nil
}

// pluginSourceCredential is the CredentialFor of the server's plugin-source
// fetcher, which the plugin sources and the context bindings share: the
// source's secret, bound to its git_url's origin before git receives it.
func (s *Server) pluginSourceCredential(ctx context.Context, src pluginsource.PluginSource) (string, error) {
	if src.SecretID == "" {
		return "", nil
	}
	return s.bindPluginSourceSecret(ctx, src.TenantID, src.SecretID, src.GitURL, true)
}

// installPluginSourceCredential makes f read its credentials through
// pluginSourceCredential: every fetch this server and the launch-time
// resolver sharing f perform presents a secret only to an origin bound to
// it. It replaces whatever CredentialFor f carried.
func (s *Server) installPluginSourceCredential(f *pluginsource.Fetcher) *pluginsource.Fetcher {
	if f != nil {
		f.CredentialFor = s.pluginSourceCredential
	}
	return f
}

// triggerRepoURL is the clone URL a trigger launch whose plan pins secrets
// clones with. A pinned managed secret of a forge connection clones from
// that connection's instance — forge.CloneURLFor(base, repo) — whatever URL
// the event carried: a custom emit, a connector payload or a forge event
// names the URL, and the runner presents the pinned token to its host. The
// connection must still serve the plan's repository, and two pins of
// different connections are refused (no single instance to clone from).
// A plan without a managed pin keeps the event's URL.
//
// The provider is the pinned connection's, empty when no managed pin names
// one.
func (s *Server) triggerRepoURL(ctx context.Context, plan trigger.LaunchPlan) (string, forge.Provider, error) {
	names := make([]string, 0, len(plan.SecretOverrides))
	for name := range plan.SecretOverrides {
		names = append(names, name)
	}
	sort.Strings(names)
	var owner forge.Connection
	pinnedName := ""
	for _, name := range names {
		secretID := plan.SecretOverrides[name]
		conn, managed, err := s.forgeSecretOwner(ctx, plan.TenantID, secretID)
		if err != nil {
			return "", "", fmt.Errorf("bind secret_overrides[%s] of bot %s: %w", name, plan.BotID, err)
		}
		if !managed {
			continue
		}
		if conn.Provider == "" {
			return "", "", fmt.Errorf("secret_overrides[%s]: secret %q is managed by forge connection %s, which no longer exists — the launch has no forge instance to clone from", name, secretID, conn.ID)
		}
		if pinnedName != "" && conn.ID != owner.ID {
			return "", "", fmt.Errorf("secret_overrides[%s] and [%s] pin the managed secrets of two forge connections (%s, %s) — the launch clones from one instance only", pinnedName, name, owner.ID, conn.ID)
		}
		served, err := s.connectionServesRepo(ctx, plan.TenantID, conn, secretID, plan.Repo)
		if err != nil {
			return "", "", fmt.Errorf("bind secret_overrides[%s] of bot %s: %w", name, plan.BotID, err)
		}
		if !served {
			return "", "", fmt.Errorf("secret_overrides[%s]: secret %q is managed by forge connection %s, which does not serve repository %q — the launch is refused rather than cloning with that connection's token", name, secretID, conn.ID, plan.Repo)
		}
		owner, pinnedName = conn, name
	}
	if pinnedName == "" {
		return plan.RepoURL, "", nil
	}
	return forge.CloneURLFor(owner.BaseURL(), plan.Repo), owner.Provider, nil
}

// webhookCloneForgeProvider is the forge provider a webhook lane's clone
// credential is bound under ("" for a lane that names no forge: generic,
// connector).
func webhookCloneForgeProvider(p webhooks.Provider) string {
	switch p {
	case webhooks.ProviderGitHub, webhooks.ProviderGitLab, webhooks.ProviderForgejo:
		return string(laneForgeProvider(p))
	}
	return ""
}

// CloneCredentialBinder is the publisher's clone credential binder
// (cloudpublisher.SetCloneCredentialBinder): the run's clone credential bound
// by the constructors every server-side presentation of the same secret
// uses, so a run carries its forge token toward exactly the origins the
// server would present it to itself.
func (s *Server) CloneCredentialBinder() cloudpublisher.CloneCredentialBinder {
	return s.bindCloneCredential
}

// bindCloneCredential binds req's secret by its provenance — a secret a
// connection or a repository integration manages reaches that connection's
// forge; any other reaches the lane provider's SaaS origin and the
// operator's ITERION_WEBHOOK_FORGE_HOSTS entries for it (every provider's
// when the lane names none) — narrowed by the bot binding's hosts, and
// answers the origins in secrets.CanonicalOrigin form. An empty binding is
// a refusal naming its cause.
func (s *Server) bindCloneCredential(ctx context.Context, req cloudpublisher.CloneCredentialRequest) ([]string, error) {
	strict := s.outboundStrict()
	// The origin the run would present the credential to: what an empty
	// binding refuses.
	repoOrigin, err := parseForgeOrigin(req.RepoURL, strict)
	if err != nil {
		return nil, fmt.Errorf("%w: clone credential %s: repository URL: %v", errForgeEgressRefused, req.SecretName, err)
	}
	owner, managed, err := s.forgeSecretOwner(ctx, req.TenantID, req.SecretID)
	if err != nil {
		return nil, err
	}
	source := req.SecretID
	if source == "" {
		source = "(value of " + req.SecretName + ")"
	}
	var cred boundForgeCredential
	if managed {
		cred = forgeCredentialForManagedSecret(owner, owner.Provider, source, "", strict)
	} else {
		providers := []forge.Provider{forge.ProviderGitHub, forge.ProviderGitLab, forge.ProviderForgejo}
		switch p := forge.Provider(req.ForgeProvider); p {
		case "":
		case forge.ProviderGitHub, forge.ProviderGitLab, forge.ProviderForgejo:
			providers = []forge.Provider{p}
		default:
			return nil, fmt.Errorf("clone credential %s: lane forge provider %q is not github, gitlab or forgejo", req.SecretName, req.ForgeProvider)
		}
		if cred, err = forgeCredentialForHandEnteredSecret(source, "", strict, providers...); err != nil {
			return nil, err
		}
	}
	cred = cred.narrowToHosts(req.BindingHosts, "the bot binding's allowed_hosts")
	origins := cred.origins()
	if len(origins) == 0 {
		return nil, fmt.Errorf("%w: clone credential %s cannot reach %s: %s — %s", errForgeEgressRefused, req.SecretName, repoOrigin, cred.describe(), cred.remedy(repoOrigin))
	}
	out := make([]string, 0, len(origins))
	for _, o := range origins {
		canon, err := secrets.CanonicalOrigin(o.String())
		if err != nil {
			return nil, fmt.Errorf("clone credential %s: origin %s does not render canonically: %w", req.SecretName, o, err)
		}
		out = append(out, canon)
	}
	return out, nil
}
