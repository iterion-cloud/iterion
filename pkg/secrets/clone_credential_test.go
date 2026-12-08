package secrets

import (
	"errors"
	"testing"
)

func TestCanonicalOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://GitHub.com/acme/widgets.git": "https://github.com",
		"https://github.com.:443/a":           "https://github.com",
		"http://forge.example:80/x":           "http://forge.example",
		"https://forge.example:8443/x":        "https://forge.example:8443",
		"https://[::1]:3000/o/r.git":          "https://[::1]:3000",
	} {
		got, err := CanonicalOrigin(raw)
		if err != nil || got != want {
			t.Errorf("CanonicalOrigin(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"ssh://git@github.com/acme/w.git", "git@github.com:acme/w.git", "https://u:p@github.com/x", "https:///x", "https://h:0/x"} {
		if got, err := CanonicalOrigin(raw); err == nil {
			t.Errorf("CanonicalOrigin(%q) = %q, want a refusal", raw, got)
		}
	}
}

// A clone credential is sealed only with the exact origins it is bound to:
// none, or one not in canonical form, is refused at the seal.
func TestSealRunBundleRefusesAnUnboundCloneCredential(t *testing.T) {
	sealer, err := NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	for name, cc := range map[string]*CloneCredential{
		"no origins":          {Name: "forge_token", Token: "tok"},
		"non-canonical":       {Name: "forge_token", Token: "tok", Origins: []string{"https://GitHub.com/"}},
		"no token":            {Name: "forge_token", Origins: []string{"https://github.com"}},
		"not an http(s) host": {Name: "forge_token", Token: "tok", Origins: []string{"ssh://github.com"}},
	} {
		if _, _, err := SealRunBundle(sealer, "team", "", "run", RunBundle{CloneCredential: cc}); !errors.Is(err, ErrCloneCredentialUnbound) {
			t.Errorf("%s: SealRunBundle = %v, want ErrCloneCredentialUnbound", name, err)
		}
	}
	ok := &CloneCredential{Name: "forge_token", Token: "tok", Origins: []string{"https://github.com", "https://api.github.com"}}
	if _, _, err := SealRunBundle(sealer, "team", "", "run", RunBundle{CloneCredential: ok}); err != nil {
		t.Fatalf("a bound clone credential was refused: %v", err)
	}
}
