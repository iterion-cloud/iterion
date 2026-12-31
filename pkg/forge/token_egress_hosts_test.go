package forge

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/backend/secretguard"
	"github.com/iterion-cloud/iterion/pkg/connection"
	"github.com/iterion-cloud/iterion/pkg/secrets"
	"github.com/iterion-cloud/iterion/pkg/store"
)

// The managed forge token's egress lock names every host the token is
// presented to, exactly: through the real secret guard, a github.com token
// still reaches the API host its client calls (api.github.com) and no other
// github.com subdomain, and a self-hosted forge's token reaches its own host
// and none of its subdomains (pages, review apps).
func TestForgeTokenEgressHostsServeTheForgeAPIExactly(t *testing.T) {
	const tok = "ghp_forgeEgressWitness0123456789abcdef"
	const ph = "__ITERION_SECRET_forge_token__"
	guard := func(conn Connection) *secretguard.Guard {
		return secretguard.New([]secretguard.Secret{{Name: "forge_token", Value: tok, Placeholder: ph, Hosts: ForgeTokenEgressHosts(&conn)}}, secretguard.DefaultConfig())
	}

	gh := guard(Connection{Provider: ProviderGitHub})
	for _, host := range []string{"github.com", "api.github.com", "uploads.github.com"} {
		if got, _ := gh.MaterializeForHostWithin(ph, host, math.MaxInt); got != tok {
			t.Errorf("a github.com token toward %s: not substituted", host)
		}
	}
	if got, _ := gh.MaterializeForHostWithin(ph, "attacker.github.com", math.MaxInt); got != ph {
		t.Error("a github.com token was substituted toward an unlisted github.com subdomain")
	}

	gl := guard(Connection{Provider: ProviderGitLab, ForgeBaseURL: "https://gitlab.example.com"})
	if got, _ := gl.MaterializeForHostWithin(ph, "gitlab.example.com", math.MaxInt); got != tok {
		t.Error("a self-hosted forge token toward its own host: not substituted")
	}
	if got, _ := gl.MaterializeForHostWithin(ph, "pages.gitlab.example.com", math.MaxInt); got != ph {
		t.Error("a self-hosted forge token was substituted toward a subdomain of the forge")
	}
}

// A managed secret pinned to the bare forge host gains the forge's API hosts
// on its next token rewrite, and keeps the operator's own pins.
func TestRewriteManagedSecretRepinsTheEgressLock(t *testing.T) {
	sealer, err := secrets.NewAESGCMSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	s := secrets.NewMemoryGenericSecretStore()
	ctx := store.WithTenant(t.Context(), "team")
	if err := s.Create(ctx, secrets.GenericSecret{ID: "managed", TenantID: "team", AllowedHosts: []string{"github.com", "mirror.example.org"}}); err != nil {
		t.Fatal(err)
	}
	conn := Connection{Provider: ProviderGitHub}
	if err := RewriteManagedSecret(ctx, s, sealer, "managed", "ghp_rewritten0123456789", nil, ForgeTokenEgressHosts(&conn)); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Get(ctx, "managed")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"github.com", "api.github.com", "mirror.example.org"} {
		if !slices.Contains(rec.AllowedHosts, want) {
			t.Errorf("after the rewrite the lock is %v, want it to hold %s", rec.AllowedHosts, want)
		}
	}
}

// A github_app token narrowed in place re-pins the egress lock: a secret whose
// stored lock predates the API hosts gains them, the operator's pin stays.
func TestNarrowGitHubAppSecretRepinsTheEgressLock(t *testing.T) {
	o, _, sealer := newTestOrch(t)
	ctx := context.Background()
	sealed, err := connection.SealForgeOAuthTokens(sealer, "gh-narrow", "ghs_broad", "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	conn := Connection{ID: "gh-narrow", TenantID: "t1", Provider: ProviderGitHub, Kind: KindGitHubApp, InstallationID: 42, Status: StatusActive, SealedPayload: sealed}
	if err := o.Connections.Create(ctx, conn); err != nil {
		t.Fatal(err)
	}
	secID, err := o.ensureManagedSecret(ctx, &conn, "u1")
	if err != nil {
		t.Fatal(err)
	}
	legacyLock(t, o, secID, "github.com", "mirror.example.org")
	o.GitHubAppMinter = func(context.Context, Connection) (RefreshedToken, error) {
		return RefreshedToken{AccessToken: "ghs_scoped"}, nil
	}
	o.narrowGitHubAppSecret(ctx, &conn)
	assertLockHolds(t, o, secID, "api.github.com", "mirror.example.org")
}

// A project-bot rotation rewrites the token and re-pins the egress lock to
// the forge's own host.
func TestRotateProjectBotRepinsTheEgressLock(t *testing.T) {
	o, f, conn := newProjectBotOrch(t)
	f.lifetime = tenDays
	ri := age(t, o, provisionProjectBot(t, o, conn, "group/lock"), tenDays, threeDays)
	legacyLock(t, o, ri.ManagedSecretID, "mirror.example.org")
	if _, err := o.RotateDueProjectBots(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	assertLockHolds(t, o, ri.ManagedSecretID, "gitlab.example.com", "mirror.example.org")
}

func legacyLock(t *testing.T, o *Orchestrator, secID string, hosts ...string) {
	t.Helper()
	gs, err := o.Secrets.Get(context.Background(), secID)
	if err != nil {
		t.Fatal(err)
	}
	gs.AllowedHosts = hosts
	if err := o.Secrets.Update(context.Background(), gs); err != nil {
		t.Fatal(err)
	}
}

func assertLockHolds(t *testing.T, o *Orchestrator, secID string, want ...string) {
	t.Helper()
	gs, err := o.Secrets.Get(context.Background(), secID)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range want {
		if !slices.Contains(gs.AllowedHosts, h) {
			t.Errorf("after the token write the lock is %v, want it to hold %s", gs.AllowedHosts, h)
		}
	}
}

// A forge on a custom port is pinned to its host: the lock is a host list,
// and the port takes no part in the match.
func TestForgeTokenEgressHostsDropTheForgePort(t *testing.T) {
	conn := Connection{Provider: ProviderGitLab, ForgeBaseURL: "https://GitLab.corp.example:8443/"}
	if got := ForgeTokenEgressHosts(&conn); !slices.Equal(got, []string{"gitlab.corp.example"}) {
		t.Fatalf("ForgeTokenEgressHosts = %v, want [gitlab.corp.example]", got)
	}
}
