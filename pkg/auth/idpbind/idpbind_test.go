package idpbind

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func sample() Binding {
	return Binding{Issuer: "https://idp.example", Discovery: "https://idp.example/.well-known/openid-configuration",
		JWKS: "https://idp.example/keys", ClientID: "client", Claims: "oidc-claims-v1", JWKSObserved: true}
}

func TestBindingDigest(t *testing.T) {
	t.Run("Format", func(t *testing.T) {
		d := sample().Digest()
		if !strings.HasPrefix(d, "sha384:") || len(d) != len("sha384:")+96 {
			t.Fatalf("digest %q is not sha384:<96 hex>", d)
		}
		if sample().Digest() != d {
			t.Fatal("the digest is not a function of the binding")
		}
	})
	t.Run("UnboundHasNone", func(t *testing.T) {
		if d := (Binding{}).Digest(); d != "" {
			t.Fatalf("an unbound binding digests to %q", d)
		}
	})
	t.Run("EveryComponentCovered", func(t *testing.T) {
		base := sample()
		for name, edit := range map[string]func(*Binding){
			"Issuer":    func(b *Binding) { b.Issuer += "x" },
			"Discovery": func(b *Binding) { b.Discovery += "x" },
			"JWKS":      func(b *Binding) { b.JWKS += "x" },
			"ClientID":  func(b *Binding) { b.ClientID += "x" },
			"Claims":    func(b *Binding) { b.Claims += "x" },
		} {
			b := base
			edit(&b)
			if b.Digest() == base.Digest() {
				t.Errorf("%s is not covered by the digest", name)
			}
		}
	})
	t.Run("ComponentsLengthPrefixed", func(t *testing.T) {
		a := Binding{Issuer: "ab", Discovery: "c"}
		b := Binding{Issuer: "a", Discovery: "bc"}
		if a.Digest() == b.Digest() {
			t.Fatal("moving a byte between two components keeps the digest")
		}
	})
	t.Run("ObservedBitCovered", func(t *testing.T) {
		observed := Binding{Issuer: "https://idp.example", ClientID: "c", JWKSObserved: true}
		unobserved := observed
		unobserved.JWKSObserved = false
		if observed.Digest() == unobserved.Digest() {
			t.Fatal("an absent jwks_uri observed digests like a JWKS never observed")
		}
	})
	t.Run("ConfigClearsObserved", func(t *testing.T) {
		c := sample().Config()
		if c.JWKS != "" || c.JWKSObserved {
			t.Fatalf("Config kept the observed part: %+v", c)
		}
		want := sample()
		want.JWKS, want.JWKSObserved = "", false
		if c != want {
			t.Fatalf("Config changed a configured component: %+v", c)
		}
		if c.Digest() == sample().Digest() {
			t.Fatal("a Config-only binding digests like the observed one")
		}
	})
}

func TestBindingCanonical(t *testing.T) {
	for _, tc := range []struct{ raw, canonical, issuer string }{
		{"https://idp.example", "https://idp.example", "https://idp.example"},
		{"HTTPS://IdP.Example/Tenant/", "https://idp.example/Tenant/", "https://idp.example/Tenant"},
		{"https://idp.example:443/", "https://idp.example/", "https://idp.example"},
		{"http://idp.example:80/x", "http://idp.example/x", "http://idp.example/x"},
		{"https://idp.example:8443/x", "https://idp.example:8443/x", "https://idp.example:8443/x"},
		{"http://idp.example:443/x", "http://idp.example:443/x", "http://idp.example:443/x"},
		{"https://idp.example/A%2fB?Q=1#F", "https://idp.example/A%2fB?Q=1#F", "https://idp.example/A%2fB?Q=1#F"},
		{"https://idp.example?q=A", "https://idp.example?q=A", "https://idp.example?q=A"},
		{"https://idp.example//", "https://idp.example//", "https://idp.example"},
		{"accounts.google.com", "accounts.google.com", "accounts.google.com"},
		{"Accounts.Google.com/", "Accounts.Google.com/", "Accounts.Google.com"},
		{"", "", ""},
		{"HTTPS://Alice@IdP.Example:443/X", "https://Alice@idp.example/X", "https://Alice@idp.example/X"},
		{"https://[FE80::1%25LO]:443/", "https://[fe80::1%25LO]/", "https://[fe80::1%25LO]"},
		{"https://[FE80::1%25LO]EXAMPLE[BAR]:443/x", "https://[fe80::1%25LO]example[bar]/x", "https://[fe80::1%25LO]example[bar]/x"},
		{"https://LOGIN.corp-\u0130dp.com/", "https://login.corp-\u0130dp.com/", "https://login.corp-\u0130dp.com"},
	} {
		if got := Canonical(tc.raw); got != tc.canonical {
			t.Errorf("Canonical(%q) = %q, want %q", tc.raw, got, tc.canonical)
		}
		if got := Issuer(tc.raw); got != tc.issuer {
			t.Errorf("Issuer(%q) = %q, want %q", tc.raw, got, tc.issuer)
		}
	}
}

// TestCanonicalKeepsDistinctURLsApart: the bound form folds only what
// names the same place (ASCII case of scheme and host, the default port),
// never userinfo, and never a Unicode case mapping that lowers a distinct
// host onto ASCII (U+0130 lowers to "i"; Go's client dials an xn-- label).
func TestCanonicalKeepsDistinctURLsApart(t *testing.T) {
	for _, pair := range [][2]string{
		{"https://Alice@idp.example", "https://alice@idp.example"},
		{"https://user:Pass@idp.example/", "https://user:pass@idp.example/"},
		{"https://login.corp-idp.com", "https://login.corp-\u0130dp.com"},
		{"https://stra\u00dfe.example", "https://stra\u1e9ee.example"},
		{"https://[fe80::1%25lo]", "https://[fe80::1%25LO]"},
		{"https://[FE80::1%25lo]:8443/x", "https://[fe80::1%25LO]:8443/x"},
	} {
		if Canonical(pair[0]) == Canonical(pair[1]) || Issuer(pair[0]) == Issuer(pair[1]) {
			t.Errorf("%q and %q share the bound form %q", pair[0], pair[1], Issuer(pair[0]))
		}
	}
}

// TestIdPBindIsALeaf: the package imports the standard library only, so mfa
// can carry a binding without the connector's dependencies.
func TestIdPBindIsALeaf(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no source to scan: %v", err)
	}
	fset := token.NewFileSet()
	scanned := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %s: idpbind must import the standard library only", name, path)
			}
		}
	}
	if scanned == 0 {
		t.Fatal("scanned no production file")
	}
}
