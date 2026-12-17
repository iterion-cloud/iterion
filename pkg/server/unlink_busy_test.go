package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/iterion-cloud/iterion/pkg/identity"
)

// An SSO unlink waits for the account's credential-change claim: a claim
// another change holds past the wait answers 409 credential_change_busy, as
// every credential route does, never a 500 identity failure.
func TestAnUnlinkUnderAHeldClaimAnswersBusy(t *testing.T) {
	f := newDerivationFixture(t)
	ctx := context.Background()
	uid := f.user.User.ID
	if err := f.ids.UpsertOIDCLink(ctx, identity.OIDCLink{Provider: "github", ProviderUserID: "gh-1", UserID: uid, Email: "u1@example.com", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	// Another credential change of the account holds the claim (a bootstrap
	// reconcile's grant, an admin reset, a password change on another pod).
	if ok, err := f.sessions.ClaimCredentialChange(ctx, uid, "other-holder", time.Minute); err != nil || !ok {
		t.Fatalf("hold the claim: ok=%v err=%v", ok, err)
	}
	start := time.Now()
	code, _, body := f.call(t, http.MethodDelete, "/api/me/sso/links/github/gh-1", f.user.AccessToken, "")
	t.Logf("unlink under a held claim answered %d after %s: %s", code, time.Since(start).Round(time.Second), body)
	if code != http.StatusConflict || !contains(body, "credential_change_busy") {
		t.Errorf("unlink while another credential change holds the claim: %d %s, want 409 credential_change_busy", code, body)
	}
}
