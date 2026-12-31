package secretguard

import (
	"encoding/base64"
	"math"
	"strings"
	"testing"
)

func TestMaterializeForHost_Scoping(t *testing.T) {
	const real = "ghp_REAL0123456789abcdefABCDEF0123456789"
	g := New([]Secret{
		{Name: "gh", Value: real, Placeholder: "__ITERION_SECRET_gh__", Hosts: []string{"api.github.com"}},
	}, DefaultConfig())
	ph := "__ITERION_SECRET_gh__"

	// Approved host: substitute.
	if got, _ := g.MaterializeForHostWithin("Bearer "+ph, "api.github.com", math.MaxInt); got != "Bearer "+real {
		t.Errorf("approved host not materialised: %q", got)
	}
	// Unapproved host: placeholder left intact.
	if got, _ := g.MaterializeForHostWithin("Bearer "+ph, "evil.com", math.MaxInt); got != "Bearer "+ph {
		t.Errorf("unapproved host should not materialise: %q", got)
	}
}

// MaterializeForHostWithin refuses a result longer than its limit — the
// length known before the substitution allocates it — and returns its input
// untouched then; a result exactly at the limit, a value shorter than its
// placeholder, and a host the secret is not scoped to are no refusal.
func TestMaterializeForHostWithinRefusesAResultPastItsLimit(t *testing.T) {
	value := strings.Repeat("v", 100)
	g := New([]Secret{
		{Name: "a", Value: value, Placeholder: "__ITERION_SECRET_a__", Hosts: []string{"example.com"}},
		{Name: "b", Value: "short-b", Placeholder: "__ITERION_SECRET_b__"},
	}, DefaultConfig())
	in := "x" + strings.Repeat("__ITERION_SECRET_a__", 3)
	want := "x" + strings.Repeat(value, 3)
	if out, ok := g.MaterializeForHostWithin(in, "example.com", len(want)); !ok || out != want {
		t.Errorf("a result exactly at the limit: ok %v, %d bytes; want it substituted", ok, len(out))
	}
	if out, ok := g.MaterializeForHostWithin(in, "example.com", len(want)-1); ok || out != in {
		t.Errorf("a result one byte past the limit: ok %v, %d bytes; want the input back, refused", ok, len(out))
	}
	if out, ok := g.MaterializeForHostWithin(in, "evil.com", len(in)); !ok || out != in {
		t.Errorf("a host the secret is not scoped to: ok %v, %q", ok, out)
	}
	shrink := strings.Repeat("__ITERION_SECRET_b__", 4)
	if out, ok := g.MaterializeForHostWithin(shrink, "any.example", len(shrink)); !ok || out != strings.Repeat("short-b", 4) {
		t.Errorf("a value shorter than its placeholder: ok %v, %q", ok, out)
	}
	// Two substitutions, the first within the limit, the second past it
	// (whichever the guard makes first): the refusal hands back the input,
	// never a string half substituted.
	two := New([]Secret{
		{Name: "a", Value: value, Placeholder: "__ITERION_SECRET_a__"},
		{Name: "c", Value: strings.Repeat("c", 100), Placeholder: "__ITERION_SECRET_c__"},
	}, DefaultConfig())
	both := "__ITERION_SECRET_a__ __ITERION_SECRET_c__"
	if out, ok := two.MaterializeForHostWithin(both, "example.com", len(both)+80+79); ok || out != both {
		t.Errorf("the second substitution past the limit: ok %v, %q; want the input back, refused", ok, out)
	}
	// An input already past the limit, with nothing to substitute: the
	// input itself is the result the caller would hold.
	if _, ok := g.MaterializeForHostWithin("no placeholder here", "example.com", 4); ok {
		t.Error("an input already past the limit, with no placeholder, was accepted")
	}
	var none *Guard
	if _, ok := none.MaterializeForHostWithin("no guard at all", "example.com", 4); ok {
		t.Error("an input past the limit was accepted by a nil guard")
	}
	if out, ok := g.MaterializeForHostWithin(in, "example.com", math.MaxInt); !ok || out != want {
		t.Errorf("the largest limit: ok %v, %d bytes, want %d", ok, len(out), len(want))
	}
}

// A result that fits is substituted whichever order the secrets are
// declared in: one that shrinks frees room for one that grows, and the
// verdict is the result's length, not an intermediate one.
func TestMaterializeForHostWithinIsDecidedByTheResultNotTheOrder(t *testing.T) {
	grow := Secret{Name: "grow", Value: strings.Repeat("g", 300), Placeholder: "__ITERION_SECRET_grow__"}
	shrink := Secret{Name: "shrink", Value: "sh0rt", Placeholder: "__ITERION_SECRET_shrink__"}
	in := grow.Placeholder + " " + shrink.Placeholder
	want := grow.Value + " " + shrink.Value
	for _, order := range [][]Secret{{grow, shrink}, {shrink, grow}} {
		g := New(order, DefaultConfig())
		if out, ok := g.MaterializeForHostWithin(in, "any.example", len(want)); !ok || out != want {
			t.Errorf("declared %s first: ok %v, %d bytes; want the %d-byte result", order[0].Name, ok, len(out), len(want))
		}
		if out, ok := g.MaterializeForHostWithin(in, "any.example", len(want)-1); ok || out != in {
			t.Errorf("declared %s first, one byte under the result: ok %v, %d bytes; want the input back, refused", order[0].Name, ok, len(out))
		}
	}
}

func TestExfiltratesTo_Gate(t *testing.T) {
	const real = "ghp_REAL0123456789abcdefABCDEF0123456789"
	g := New([]Secret{
		{Name: "gh", Value: real, Placeholder: "__ITERION_SECRET_gh__", Hosts: []string{"github.com"}},
	}, DefaultConfig())

	// Real value to an unapproved host → exfiltration.
	if !g.ExfiltratesTo("Authorization: Bearer "+real, "evil.com") {
		t.Error("real value to unapproved host should be flagged")
	}
	// The approved host itself is not flagged.
	if g.ExfiltratesTo("Bearer "+real, "github.com") {
		t.Error("approved host must not be flagged")
	}
	// base64-encoded value to an unapproved host → still caught.
	enc := base64.StdEncoding.EncodeToString([]byte(real))
	if !g.ExfiltratesTo("blob="+enc, "evil.com") {
		t.Error("base64-encoded value should be caught by DLP")
	}
}

func TestHostScoping_UnrestrictedSecret(t *testing.T) {
	const real = "sk-MODELKEY-0123456789abcdefABCDEF"
	// Empty Hosts = unrestricted (e.g. the model API key).
	g := New([]Secret{
		{Name: "model", Value: real, Placeholder: "__ITERION_SECRET_model__"},
	}, DefaultConfig())

	// Materialises anywhere; never flagged as exfiltration.
	if got, _ := g.MaterializeForHostWithin("__ITERION_SECRET_model__", "anything.example", math.MaxInt); !strings.Contains(got, real) {
		t.Errorf("unrestricted secret should materialise anywhere: %q", got)
	}
	if g.ExfiltratesTo(real, "anything.example") {
		t.Error("unrestricted secret must never be flagged as exfiltration")
	}
}

// A secret scoped to a domain reaches that host and none of its subdomains:
// a subdomain may be served by someone other than the credential's owner
// (user pages, review apps). The real value toward the subdomain is
// exfiltration, and its placeholder stays a placeholder there.
func TestHostScopeIsExactNotTheParentDomain(t *testing.T) {
	const real = "tok_SCOPED0123456789abcdefABCDEF0123"
	const ph = "__ITERION_SECRET_tok__"
	g := New([]Secret{{Name: "tok", Value: real, Placeholder: ph, Hosts: []string{"example.org"}}}, DefaultConfig())

	if got, _ := g.MaterializeForHostWithin("Bearer "+ph, "example.org", math.MaxInt); got != "Bearer "+real {
		t.Fatalf("the scoped host itself: %q, want the value", got)
	}
	if got, _ := g.MaterializeForHostWithin("Bearer "+ph, "api.example.org", math.MaxInt); got != "Bearer "+ph {
		t.Errorf("a subdomain of the scoped host was handed the value: %q", got)
	}
	if !g.ExfiltratesTo("Bearer "+real, "attacker.example.org") {
		t.Error("the real value toward a subdomain of the scoped host was not flagged as exfiltration")
	}
}

// An explicit `*.` entry opens one subdomain label, never the apex, and a
// host that merely contains the domain is no subdomain of it.
func TestHostScopeWildcardOpensSubdomainsOnly(t *testing.T) {
	const real = "tok_WILDCARD0123456789abcdefABCDEF01"
	const ph = "__ITERION_SECRET_tok__"
	g := New([]Secret{{Name: "tok", Value: real, Placeholder: ph, Hosts: []string{"*.example.org"}}}, DefaultConfig())

	if got, _ := g.MaterializeForHostWithin(ph, "a.example.org", math.MaxInt); got != real {
		t.Errorf("a.example.org under *.example.org: %q, want the value", got)
	}
	for _, host := range []string{"example.org", "a.example.org.evil", "aexample.org"} {
		if got, _ := g.MaterializeForHostWithin(ph, host, math.MaxInt); got != ph {
			t.Errorf("%s under *.example.org was handed the value", host)
		}
		if !g.ExfiltratesTo(real, host) {
			t.Errorf("the real value toward %s under *.example.org was not flagged", host)
		}
	}
}

// TestAPlaceholderThatSpellsAValueLeaves lets a request carry the placeholder of
// a secret whose name holds the value of another, and nothing else that spells
// that value.
func TestAPlaceholderThatSpellsAValueLeaves(t *testing.T) {
	g := New([]Secret{
		{Name: "env", Value: "staging", Hosts: []string{"deploy.example"}},
		{Name: "tail", Value: "en__-", Hosts: []string{"deploy.example"}},
		{Name: "head", Value: "-__IT", Hosts: []string{"deploy.example"}},
		{Name: "end", Value: "ken__", Hosts: []string{"deploy.example"}},
		{Name: "twice", Value: "1__1__", Hosts: []string{"deploy.example"}},
		{Name: "a1__1", Value: "tok-5b7d19ee", Placeholder: "__ITERION_SECRET_a1__1__"},
		{Name: "staging_token", Value: "tok-9f2c71aa", Hosts: []string{"api.example"}},
	}, DefaultConfig())
	ph := PlaceholderForName("staging_token")
	for in, refused := range map[string]bool{
		ph:                                 false,
		ph + ph[2:]:                        false,
		redactOnlyPlaceholder(ph):          false,
		ph + " on staging":                 true,
		"__ITERION_SECRET_staging_other__": true,
		ph + "-":                           true,
		"-" + ph:                           true,
		"__ITERION_SECRET_a1__1__":         false,
		"__ITERION_SECRET_a1__1__1__":      true,
	} {
		if got := g.ExfiltratesTo(in, "model.example"); got != refused {
			t.Errorf("%q is refused: %t, want %t", in, got, refused)
		}
		if g.ExfiltratesTo(in, "deploy.example") {
			t.Errorf("%q is refused by the host of its value", in)
		}
	}
}
