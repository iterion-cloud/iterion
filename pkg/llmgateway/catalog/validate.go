package catalog

import (
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/iterion-cloud/iterion/pkg/llmgateway/ledger"
	"github.com/iterion-cloud/iterion/pkg/secure/httpdial"
)

// The bounds of a count of tokens and of a price per million tokens. Input and
// Output at MaxCount and MaxPrice cost ledger.MaxHeld, the most the ledger
// settles, and their products stay inside an int64.
const (
	MaxCount               = 100_000_000
	MaxPrice ledger.Micros = 5_000_000_000 // €5,000
)

var (
	// An id becomes a part of a ledger.HolderID, where ':' and '/' separate:
	// without them no two owners share a holder.
	idShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// A public name may carry a family ("mistral/small") and a tag (":free"). It
	// has no capital: iterion's price feeds make no difference between two cases.
	modelShape    = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,127}$`)
	upstreamShape = regexp.MustCompile(`^[!-~]{1,256}$`)
	effortShape   = regexp.MustCompile(`^[a-z]{1,32}$`)
	digestShape   = regexp.MustCompile(`^[0-9a-f]{96}$`)
	hostShape     = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$`)
	pathShape     = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)*$`)
	last4Shape    = regexp.MustCompile(`^[!-~]{0,4}$`)
)

// invalidError is an ErrInvalid that says what Validate did.
type invalidError struct{ error }

func (invalidError) Is(target error) bool { return target == ErrInvalid }
func (e invalidError) Unwrap() error      { return e.error }

func checkShape(field, value string, shape *regexp.Regexp) error {
	if !shape.MatchString(value) {
		return fmt.Errorf("catalog: %s %q does not match %s", field, value, shape)
	}
	return nil
}

// checkLabel accepts a text shown to people.
func checkLabel(field, value string) error {
	if !utf8.ValidString(value) || len(value) > 128 || strings.TrimSpace(value) != value || strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf("catalog: %s: at most 128 bytes of printable text, without space around it", field)
	}
	return nil
}

func checkCount(field string, n, least int) error {
	if n < least || n > MaxCount {
		return fmt.Errorf("catalog: %s %d is outside %d..%d", field, n, least, MaxCount)
	}
	return nil
}

// parseBase reads a base URL and returns it in canonical form: scheme and host
// in lower case, no default port, no final slash. A refusal does not quote the
// URL, which may carry a password.
func parseBase(raw string) (*url.URL, error) {
	refuse := func(why string) (*url.URL, error) {
		return nil, fmt.Errorf("catalog: provider base_url: %s", why)
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Opaque != "":
		return refuse("not a URL")
	case u.Scheme != "https" && u.Scheme != "http":
		return refuse("neither https nor http")
	case u.User != nil:
		return refuse("carries a user or a password")
	case strings.ContainsAny(raw, "?#"):
		return refuse("carries a query or a fragment")
	}
	host := strings.ToLower(u.Hostname())
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
		if host = ip.String(); ip.Is6() {
			host = "[" + host + "]"
		}
	} else if !hostShape.MatchString(host) {
		return refuse("the host is neither a name nor an address")
	}
	if p := u.Port(); p != "" && p != map[string]string{"https": "443", "http": "80"}[u.Scheme] {
		host += ":" + p
	}
	p := strings.TrimSuffix(u.Path, "/")
	if u.RawPath != "" || !pathShape.MatchString(p) || p != "" && path.Clean(p) != p {
		return refuse("the path is not plain segments")
	}
	return &url.URL{Scheme: u.Scheme, Host: host, Path: p}, nil
}

// endpoint is the chat completions address of a base URL, the same for every
// spelling of one address, and "" for what is not a base URL.
func endpoint(baseURL string) string {
	u, err := parseBase(baseURL)
	if err != nil {
		return ""
	}
	if !strings.HasSuffix(u.Path, "/v1") {
		u.Path += "/v1"
	}
	u.Path += "/chat/completions"
	return u.String()
}

// Endpoint is the full chat completions URL, "" when BaseURL is not valid.
func (p Provider) Endpoint() string { return endpoint(p.BaseURL) }

// Validate names the first field that is wrong. The key travels in the clear
// over http, which only a loopback host may use.
func (p Provider) Validate() error { return p.validate(false) }

// validate also accepts http to a private host when privateHTTP is set.
func (p Provider) validate(privateHTTP bool) error {
	if err := checkShape("provider id", p.ID, idShape); err != nil {
		return err
	}
	if err := checkLabel("provider name", p.Name); err != nil {
		return err
	}
	u, err := parseBase(p.BaseURL)
	if err != nil {
		return err
	}
	if loopback, private := reach(u.Hostname()); u.Scheme == "http" && !loopback && (!privateHTTP || !private) {
		return fmt.Errorf("catalog: provider base_url: http, where this host needs https")
	}
	if p.Enabled && len(p.Sealed) == 0 {
		return fmt.Errorf("catalog: provider sealed: an enabled provider needs its key")
	}
	if !last4Shape.MatchString(p.Last4) {
		return fmt.Errorf("catalog: provider last4: more than four characters, or not printable")
	}
	for i, org := range p.Orgs {
		if err := checkShape("provider orgs", org, idShape); err != nil {
			return err
		}
		if slices.Contains(p.Orgs[:i], org) {
			return fmt.Errorf("catalog: provider orgs: %q twice", org)
		}
	}
	return nil
}

// reach says whether host is this machine, and whether it is a private address
// or a name no public host carries. A link-local address is neither: a cloud
// serves its metadata there.
func reach(host string) (loopback, private bool) {
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		return ip.IsLoopback(), ip.IsPrivate()
	}
	return host == "localhost", httpdial.ReservedName(host)
}

// Validate names the first field that is wrong.
func (m Model) Validate() error {
	if err := checkShape("model name", m.Name, modelShape); err != nil {
		return err
	}
	if len(m.Targets) == 0 {
		return fmt.Errorf("catalog: model targets: none")
	}
	for i, t := range m.Targets {
		if err := t.validate(fmt.Sprintf("model targets[%d].", i)); err != nil {
			return err
		}
	}
	return nil
}

func (t Target) validate(at string) error {
	if err := checkShape(at+"provider", t.Provider, idShape); err != nil {
		return err
	}
	if err := checkShape(at+"upstream", t.Upstream, upstreamShape); err != nil {
		return err
	}
	if err := checkCount(at+"window", t.Window, 1); err != nil {
		return err
	}
	if t.MaxOutput <= 0 || t.MaxOutput >= t.Window {
		return fmt.Errorf("catalog: %smax_output %d is not between 0 and the window, %d, both excluded", at, t.MaxOutput, t.Window)
	}
	if t.Output != MaxTokens && t.Output != MaxCompletionTokens {
		return fmt.Errorf("catalog: %soutput_field %q is neither %s nor %s", at, t.Output, MaxTokens, MaxCompletionTokens)
	}
	for i, e := range t.Efforts {
		if err := checkShape(at+"efforts", e, effortShape); err != nil {
			return err
		}
		if slices.Contains(t.Efforts[:i], e) {
			return fmt.Errorf("catalog: %sefforts: %q twice", at, e)
		}
	}
	if t.Images != ImagesRefused && t.Images != ImagesInWindow {
		return fmt.Errorf("catalog: %simages %q is neither empty nor %s", at, t.Images, ImagesInWindow)
	}
	if err := checkCount(at+"allowance.base", t.Allowance.Base, 0); err != nil {
		return err
	}
	if err := checkCount(at+"allowance.per_item", t.Allowance.PerItem, 0); err != nil {
		return err
	}
	for _, p := range []struct {
		meter string
		price *ledger.Micros
	}{{"input", t.Prices.Input}, {"cached", t.Prices.Cached}, {"output", t.Prices.Output}} {
		if p.price != nil && (*p.price < 0 || *p.price > MaxPrice) {
			return fmt.Errorf("catalog: %sprices.%s %d is outside 0..%d", at, p.meter, *p.price, MaxPrice)
		}
	}
	// A usage may leave out how much of the input was cached. It then counts as
	// none, which must be the dearer reading.
	if t.Prices.Input != nil && t.Prices.Cached != nil && *t.Prices.Cached > *t.Prices.Input {
		return fmt.Errorf("catalog: %sprices.cached %d is above the input's %d", at, *t.Prices.Cached, *t.Prices.Input)
	}
	if t.Certified != "" {
		return checkShape(at+"certified", t.Certified, digestShape)
	}
	return nil
}

// The bounds of a rate, in millionths of a dollar for one euro: far enough for any
// year, near enough to refuse a rate written the other way round or in dollars.
const (
	MinRate ledger.Micros = 500_000
	MaxRate ledger.Micros = 2_000_000
)

// Validate names the first field that is wrong.
func (r Rate) Validate() error {
	if r.USD < MinRate || r.USD > MaxRate {
		return fmt.Errorf("catalog: rate usd %d is outside %d..%d, in millionths of a dollar for one euro", r.USD, MinRate, MaxRate)
	}
	if r.At.IsZero() {
		return fmt.Errorf("catalog: rate at: missing")
	}
	return nil
}

// Validate names the first field that is wrong.
func (c Certification) Validate() error {
	if err := checkShape("certification model", c.Model, modelShape); err != nil {
		return err
	}
	if err := checkShape("certification digest", c.Digest, digestShape); err != nil {
		return err
	}
	if c.Token == "" || c.Lease.IsZero() || c.Started.IsZero() {
		return fmt.Errorf("catalog: certification: without a token, a lease or a start")
	}
	if !slices.Contains([]string{CertificationRuns, CertificationPassed, CertificationFailed, CertificationInterrupted}, c.State) {
		return fmt.Errorf("catalog: certification state %q", c.State)
	}
	return nil
}

// Validate names the first field that is wrong.
func (k Key) Validate() error {
	if err := checkShape("key id", k.ID, idShape); err != nil {
		return err
	}
	if err := checkLabel("key name", k.Name); err != nil {
		return err
	}
	if n := len(k.Digests); n < 1 || n > 2 {
		return fmt.Errorf("catalog: key digests: %d, one or two expected", n)
	}
	for i, d := range k.Digests {
		if err := checkShape("key digests", d.Sum, digestShape); err != nil {
			return err
		}
		// The unique index compares keys with each other, not a key with itself.
		if i > 0 && d.Sum == k.Digests[0].Sum {
			return fmt.Errorf("catalog: key digests: the same secret twice")
		}
	}
	if k.Request != "" {
		if err := checkShape("key request", k.Request, idShape); err != nil {
			return err
		}
	}
	if !last4Shape.MatchString(k.Last4) {
		return fmt.Errorf("catalog: key last4: more than four characters, or not printable")
	}
	for _, owner := range []struct {
		field, id string
		optional  bool
	}{{"org", k.Org, false}, {"team", k.Team, false}, {"member", k.Member, true}, {"bot", k.Bot, true}} {
		if owner.id == "" && owner.optional {
			continue
		}
		if err := checkShape("key "+owner.field, owner.id, idShape); err != nil {
			return err
		}
	}
	if k.Member != "" && k.Bot != "" {
		return fmt.Errorf("catalog: key bot: a key with a member has no bot")
	}
	if (k.Disabled != nil && k.Disabled.At.IsZero()) || (k.Revoked != nil && k.Revoked.At.IsZero()) {
		return fmt.Errorf("catalog: key: stopped at no time")
	}
	if k.Created.IsZero() {
		return fmt.Errorf("catalog: key created: missing")
	}
	return nil
}
