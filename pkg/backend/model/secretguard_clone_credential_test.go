package model

import (
	"context"
	"strings"
	"testing"

	"github.com/SocialGouv/iterion/pkg/dsl/ir"
	"github.com/SocialGouv/iterion/pkg/secrets"
)

// The run's clone credential is registered on the run's secret guard,
// redaction-only: the token git presents host-side never crosses a sink
// verbatim (a git error echoing it into a run event or the run log), and no
// placeholder, file, env var or materialisation is ever produced for it —
// the workflow declares no secret and the guard holds nothing else.
func TestBuildSecretGuard_RedactsTheCloneCredentialOnly(t *testing.T) {
	t.Parallel()
	const token = "glpat-clone-credential-0123456789abcdef"
	ctx := secrets.WithCredentials(context.Background(), secrets.Credentials{
		Clone: &secrets.CloneCredential{Name: "forge_token", Token: token, Origins: []string{"https://gitlab.example"}},
	})
	g := BuildSecretGuard(ctx, &ir.Workflow{Name: "w"}, nil, nil)
	if g == nil {
		t.Fatal("a run carrying a clone credential built no secret guard")
	}
	event := "fatal: unable to access 'https://oauth2:" + token + "@gitlab.example/o/r.git/'"
	// Unmaterialize answers from the KNOWN secrets alone: the token-shape
	// heuristic cannot stand in for the registration here.
	if got := g.Unmaterialize(event); strings.Contains(got, token) {
		t.Fatalf("the clone credential is not a known secret of the run's guard: %q", got)
	}
	if got := g.Redact(event); strings.Contains(got, token) {
		t.Fatalf("the clone credential crossed the guard verbatim: %q", got)
	}
	for _, s := range g.Secrets() {
		if s.Value != token {
			continue
		}
		if !s.RedactOnly || s.EnvOnly || s.FilePath != "" || s.Env != "" || len(s.Hosts) != 0 {
			t.Fatalf("the clone credential is registered as %+v, want redaction only", s)
		}
	}
	if g.Materializes() {
		t.Fatal("a guard holding only the clone credential materialises something")
	}
}
