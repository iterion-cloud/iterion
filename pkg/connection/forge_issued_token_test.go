package connection

import "testing"

// FindForgeIssuedToken recognises a GitHub or GitLab token as the whole
// value, as a string inside a JSON document, or embedded in a longer value
// at a word boundary with a token's length; each case is one only its own
// guard catches (a short token is not caught as embedded).
func TestFindForgeIssuedToken(t *testing.T) {
	long := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	for _, tc := range []struct {
		name, value   string
		issuer        Provider
		prefix, where string
	}{
		{"a bare short GitHub token", "ghp_short", ProviderGitHub, "ghp_", "the whole value"},
		{"a padded bare GitLab token", "  glpat-x\n", ProviderGitLab, "glpat-", "the whole value"},
		{"a short token in a JSON org map", `{"acme":"ghs_short"}`, ProviderGitHub, "ghs_", "a JSON string value"},
		{"a short token nested in JSON", `{"a":["plain",{"b":" glpat-y"}]}`, ProviderGitLab, "glpat-", "a JSON string value"},
		{"a token in a .netrc line", "machine github.com login x password ghp_" + long + "\n", ProviderGitHub, "ghp_", "embedded in the value"},
		{"a token in a credential URL", "https://oauth2:glpat-" + long + "@gitlab.example/x.git", ProviderGitLab, "glpat-", "embedded in the value"},
	} {
		got, ok := FindForgeIssuedToken(tc.value)
		if !ok || got.Issuer != tc.issuer || got.Prefix != tc.prefix || got.Where != tc.where {
			t.Errorf("%s: got %+v ok=%v, want issuer %s prefix %s in %q", tc.name, got, ok, tc.issuer, tc.prefix, tc.where)
		}
	}
	for _, tc := range []struct{ name, value string }{
		{"an unprefixed value", "0123456789abcdef0123456789abcdef01234567"},
		{"a JSON map of unprefixed values", `{"acme":"plain-token"}`},
		{"a short prefix in prose", "rotate the ghp_x token yearly"},
		{"a prefix inside a longer word", "xghp_" + long},
		{"a Slack token", "xoxb-" + long},
	} {
		if got, ok := FindForgeIssuedToken(tc.value); ok {
			t.Errorf("%s: recognised as %+v, want no forge token", tc.name, got)
		}
	}
}
