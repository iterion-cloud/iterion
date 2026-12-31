package ir

import (
	"strings"
	"testing"

	"github.com/iterion-cloud/iterion/pkg/dsl/parser/parsertest"
)

func compileSecretHosts(t *testing.T, hosts string) []Diagnostic {
	t.Helper()
	src := `
secrets:
  token:
    value: "${TOKEN_TEST}"
    hosts: ` + hosts + `
agent a:
  model: "anthropic/c"
  system: p
prompt p:
  hi
workflow w:
  entry: a
  a -> done
`
	pr := parsertest.Parse("t.bot", src)
	if len(pr.Diagnostics) > 0 {
		t.Fatalf("parser diagnostics: %+v", pr.Diagnostics)
	}
	var out []Diagnostic
	for _, d := range Compile(pr.File).Diagnostics {
		if d.Code == DiagInvalidSecretHost {
			out = append(out, d)
		}
	}
	return out
}

// The compiler reads a secret's `hosts:` by the shared host rule: an entry
// that is no host pattern is C092, naming it; an explicit subdomain wildcard,
// an exact host and an IP are accepted.
func TestSecretHostsCompileByTheHostRule(t *testing.T) {
	for _, bad := range []string{`"*.com"`, `"*"`, `"api.*.example.org"`, `"https://api.example.org"`, `"api.example.org:443"`} {
		diags := compileSecretHosts(t, "["+bad+"]")
		if len(diags) != 1 || !strings.Contains(diags[0].Message, strings.Trim(bad, `"`)) {
			t.Errorf("hosts: [%s] = %+v, want one C092 naming the entry", bad, diags)
		}
	}
	if diags := compileSecretHosts(t, `["example.org", "*.example.org", "**.cdn.example.org", "192.0.2.1"]`); len(diags) != 0 {
		t.Errorf("valid hosts refused: %+v", diags)
	}
}
