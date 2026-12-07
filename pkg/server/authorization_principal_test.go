package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/SocialGouv/iterion/pkg/auth"
	"github.com/SocialGouv/iterion/pkg/identity"
)

func TestAuthorizationPrincipalResolverLiveBoundaries(t *testing.T) {
	s, _, viewer := newBotSourceTestServer(t)
	resolve := AuthorizationPrincipalResolver(s.authSvc)
	active := auth.WithIdentity(t.Context(), viewer)
	p, err := resolve(active, "t1", viewer.UserID)
	if err != nil || !p.Member || p.Administrator {
		t.Fatalf("valid viewer %+v %v", p, err)
	}
	forged := viewer
	forged.Role = identity.RoleAdmin
	forged.IsSuperAdmin = true
	p, err = resolve(auth.WithIdentity(t.Context(), forged), "t1", viewer.UserID)
	if err != nil || p.Administrator || p.Role != "viewer" {
		t.Fatalf("trusted stale role: %+v %v", p, err)
	}
	for _, id := range []auth.Identity{{UserID: "stranger"}, {UserID: viewer.UserID, Kind: auth.KindWebhook}, {UserID: viewer.UserID, TeamPin: "foreign"}} {
		if p, err = resolve(auth.WithIdentity(t.Context(), id), "t1", viewer.UserID); err == nil {
			t.Fatalf("credential boundary accepted: %+v", p)
		}
	}
	disabled := identity.UserStatusDisabled
	if _, err = s.authStore().PatchUser(t.Context(), viewer.UserID, identity.UserPatch{Status: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err = resolve(active, "t1", viewer.UserID); err == nil {
		t.Fatal("disabled human still lends")
	}
	enabled := identity.UserStatusActive
	if _, err = s.authStore().PatchUser(t.Context(), viewer.UserID, identity.UserPatch{Status: &enabled}); err != nil {
		t.Fatal(err)
	}
	if err = s.authStore().DeleteMembership(t.Context(), viewer.UserID, "t1"); err != nil {
		t.Fatal(err)
	}
	p, err = resolve(context.Background(), "t1", viewer.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Member || p.Administrator {
		t.Fatal("detached resumed borrower retained departed membership")
	}
}
func TestPublicLaunchCredentialDelegateAliases(t *testing.T) {
	for _, field := range []string{"credential_user_id", "CredentialUserID", "credentialUserID"} {
		t.Run(field, func(t *testing.T) {
			f := newLaunchSourceFixture(t, "cloud")
			w := postLaunch(t, f.s, f.member, fmt.Sprintf(`{"bot_id":"probe-bot",%q:"forged"}`, field))
			if w.Code != 400 || len(f.cap.all()) != 0 {
				t.Fatalf("public alias accepted HTTP=%d", w.Code)
			}
		})
	}
}
