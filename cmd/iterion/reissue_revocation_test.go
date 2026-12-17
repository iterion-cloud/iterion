package main

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/auth/oidc"
	"github.com/iterion-cloud/iterion/pkg/identity"
	iterlog "github.com/iterion-cloud/iterion/pkg/log"
	"github.com/iterion-cloud/iterion/pkg/pat"
)

// Every reconcile that installs a password ends every session, personal
// access token and SSO link of the account (ADR-190 decision 3), the
// re-issue of a pending admin's temporary password included: a token and a
// link minted while the admin was active do not stand again once the
// operator rotates the temporary password.
func TestAReissueEndsTokensAndLinksMintedBeforeIt(t *testing.T) {
	ctx := context.Background()
	const email = "root@example.org"
	mem := identity.NewMemoryStore()
	svc := newBootstrapAuth(t, mem, testKeyRing(t, "k1"))
	u, _, err := svc.CreateUserAndPersonalTeam(ctx, email, "Bootstrap admin", "the-old-password-1", true, identity.UserStatusActive)
	if err != nil {
		t.Fatal(err)
	}
	// Minted while active by whoever held the password: a token and a link.
	pats := pat.NewMemoryStore()
	_, hash, last4, fp, err := pat.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := pats.Create(ctx, pat.Token{ID: "intruder-pat", UserID: u.ID, Name: "x", TokenHash: hash, TokenLast4: last4, Fingerprint: fp, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	ext := oidc.ExternalUser{Provider: "github", Subject: "intruder-gh", Email: "intruder@example.net"}
	if err := mem.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: ext.Provider, ProviderUserID: ext.Subject, UserID: u.ID, Email: ext.Email, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	// Set pending (the console's reset or status), then a boot with no
	// declared password re-issues the temporary password.
	pending := identity.UserStatusPendingPasswordChange
	if _, err := mem.PatchUser(ctx, u.ID, identity.UserPatch{Status: &pending}); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	if err := bootstrapAdmin(ctx, bootstrapConfig(email, ""), mem, svc, bootstrapAccountRevoker{auth: svc, pats: pats}, false, iterlog.New(iterlog.LevelInfo, &logs)); err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`temp_password=(\S+)`).FindStringSubmatch(logs.String())
	if m == nil {
		t.Fatalf("no re-issued temporary password in %q", logs.String())
	}
	tok, err := pats.Get(ctx, "intruder-pat")
	if err != nil {
		t.Fatal(err)
	}
	links, _ := mem.ListOIDCLinksByUser(ctx, u.ID)
	t.Logf("after the re-issue: token revoked_at=%v, SSO links=%d", tok.RevokedAt, len(links))
	// The operator rotates the temporary password.
	if _, err := svc.ChangePasswordPending(ctx, email, m[1], "the-operator-new-password-2", "ua", "ip"); err != nil {
		t.Fatalf("rotation: %v", err)
	}
	if tok.RevokedAt == nil && tok.Usable(time.Now().UTC(), 0) {
		t.Errorf("the token minted while active is unrevoked and usable once the operator rotated")
	}
	if res, err := svc.LoginWithExternal(ctx, ext, "intruder", "203.0.113.9"); err == nil {
		t.Errorf("the SSO link minted while active signs in once the operator rotated (user %s)", res.User.ID)
	}
}
